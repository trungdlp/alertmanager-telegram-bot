package bot

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/go-telegram/bot/models"

	"github.com/trungdlp/alertmanager-telegram-bot/internal/alertmanager"
	"github.com/trungdlp/alertmanager-telegram-bot/internal/auth"
	"github.com/trungdlp/alertmanager-telegram-bot/internal/config"
	"github.com/trungdlp/alertmanager-telegram-bot/internal/render"
	"github.com/trungdlp/alertmanager-telegram-bot/internal/silence"
	"github.com/trungdlp/alertmanager-telegram-bot/internal/store"
	"github.com/trungdlp/alertmanager-telegram-bot/internal/version"
)

const (
	pageSize       = 8
	commandTimeout = 30 * time.Second
	listTokenTTL   = 24 * time.Hour
)

const helpText = `<b>Alertmanager Telegram bot</b>

<b>Buttons on alerts</b>
🔕 <i>duration</i>: create a real Alertmanager silence for the alert(s)
🔕 Custom…: reply with any duration (e.g. 90m, 2h30m, 3d)
👀 Ack: mark as seen (does NOT stop notifications)
🔔 Unsilence: expire the silence created for this alert
ℹ️ Details: toggle full labels and annotations

<b>Commands</b>
/alerts [--instance name] [--all] [matchers]: active alerts (--all includes alerts routed only to no-op receivers such as Watchdog)
/silences [--instance name]: active silences
/silence &lt;duration&gt; &lt;matchers&gt; [-- reason]: create a silence
   e.g. <code>/silence 2h alertname="HighCPU" instance="db1" -- maintenance</code>
/unsilence &lt;silence id&gt;: expire any silence (admin)
/status: Alertmanager and bot status
/whoami: your user ID, chat ID and role
/version: bot version`

func (h *Handler) handleCommand(ctx context.Context, msg *models.Message, cmd, args string) {
	ctx, cancel := context.WithTimeout(ctx, commandTimeout)
	defer cancel()
	a := actorOf(msg.From)
	result := "ok"
	defer func() { h.metrics.Commands.WithLabelValues(cmd, result).Inc() }()
	var err error
	switch cmd {
	case "start", "help":
		_, err = h.reply(ctx, msg, helpText, nil)
	case "whoami":
		err = h.cmdWhoami(ctx, msg, a)
	case "version":
		_, err = h.reply(ctx, msg, render.Escape(version.String()), nil)
	case "status":
		err = h.cmdStatus(ctx, msg, a)
	case "alerts":
		err = h.cmdList(ctx, msg, a, "alerts", args)
	case "silences":
		err = h.cmdList(ctx, msg, a, "silences", args)
	case "silence":
		err = h.cmdSilence(ctx, msg, a, args)
	case "unsilence":
		err = h.cmdUnsilence(ctx, msg, a, args)
	default:
		cmd = "unknown"
		return
	}
	if err != nil {
		result = "error"
		_, _ = h.reply(ctx, msg, "❌ "+render.Escape(userError(err)), nil)
	}
}

func (h *Handler) cmdWhoami(ctx context.Context, msg *models.Message, a silence.Actor) error {
	var b strings.Builder
	fmt.Fprintf(&b, "User ID: <code>%d</code>\nChat ID: <code>%d</code> (%s)\n", a.ID, msg.Chat.ID, render.Escape(string(msg.Chat.Type)))
	if msg.IsTopicMessage {
		fmt.Fprintf(&b, "Topic ID: <code>%d</code>\n", msg.MessageThreadID)
	}
	for _, inst := range h.cfg.InstanceNames() {
		role := h.rbac.Role(a.ID, inst)
		if role == "" {
			role = "none"
		}
		fmt.Fprintf(&b, "Role on %s: <b>%s</b>\n", render.Escape(inst), role)
	}
	if !h.rbac.ChatAllowed(msg.Chat.ID, msg.Chat.Type == models.ChatTypePrivate) {
		b.WriteString("<i>This chat is not in the allowlist.</i>")
	}
	_, err := h.reply(ctx, msg, b.String(), nil)
	return err
}

// parseFlags consumes leading --instance/-i flags and returns the rest of the
// arguments unchanged (quoted values keep their spacing).
func parseFlags(args string) (instance, rest string) {
	rest = strings.TrimSpace(args)
	for {
		switch {
		case strings.HasPrefix(rest, "--instance="):
			f, r, _ := strings.Cut(rest, " ")
			instance, rest = strings.TrimPrefix(f, "--instance="), strings.TrimSpace(r)
		case strings.HasPrefix(rest, "--instance ") || strings.HasPrefix(rest, "-i "):
			_, r, _ := strings.Cut(rest, " ")
			r = strings.TrimSpace(r)
			v, r2, _ := strings.Cut(r, " ")
			instance, rest = v, strings.TrimSpace(r2)
		default:
			return instance, rest
		}
	}
}

func (h *Handler) cmdStatus(ctx context.Context, msg *models.Message, a silence.Actor) error {
	var b strings.Builder
	b.WriteString("<b>Status</b>\n")
	shown := 0
	for _, inst := range h.cfg.InstanceNames() {
		if !h.rbac.Can(a.ID, inst, auth.PermView) {
			continue
		}
		shown++
		client, err := h.svc.Client(inst)
		if err != nil {
			continue
		}
		st, err := client.Status(ctx)
		h.svc.Observe(inst, "status", err)
		if err != nil {
			fmt.Fprintf(&b, "🔴 <b>%s</b>: %s\n", render.Escape(inst), render.Escape(userError(err)))
			continue
		}
		fmt.Fprintf(&b, "🟢 <b>%s</b>: Alertmanager %s, cluster %s (%d peers), up since %s\n", render.Escape(inst),
			render.Escape(st.VersionInfo.Version), render.Escape(st.Cluster.Status), len(st.Cluster.Peers),
			render.Escape(h.disp.Renderer.FormatTime(st.Uptime)))
	}
	if shown == 0 {
		return fmt.Errorf("you have no role on any Alertmanager instance (your user id: %d)", a.ID)
	}
	tracked, _ := h.store.ActiveSilences(ctx)
	fmt.Fprintf(&b, "\n<b>Bot</b>: %s, up %s, queue %d, tracked silences %d, Telegram mode %s",
		render.Escape(version.Version), config.FormatDuration(time.Since(h.started)), h.disp.Depth(), len(tracked),
		render.Escape(h.cfg.Telegram.Mode))
	_, err := h.reply(ctx, msg, b.String(), nil)
	return err
}

// listState is stored in page tokens.
type listState struct {
	List     string `json:"l"`
	Instance string `json:"i"`
	Filter   string `json:"f,omitempty"`
	All      bool   `json:"a,omitempty"`
}

func (h *Handler) cmdList(ctx context.Context, msg *models.Message, a silence.Actor, list, args string) error {
	instFlag, rest := parseFlags(args)
	all := false
	if list == "alerts" {
		if r, ok := strings.CutPrefix(rest, "--all"); ok && (r == "" || r[0] == ' ') {
			all, rest = true, strings.TrimSpace(r)
			// Allow "--all --instance x" as well as "--instance x --all".
			if inst, r2 := parseFlags(rest); inst != "" {
				instFlag, rest = inst, r2
			}
		}
		if rest != "" {
			if _, err := alertmanager.ParseMatchers(rest); err != nil {
				return err
			}
		}
	}
	st := listState{List: list, Instance: instFlag, Filter: rest, All: all}
	if st.Instance == "" && len(h.cfg.Alertmanagers) == 1 {
		st.Instance = h.cfg.Alertmanagers[0].Name
	}
	if st.Instance != "" {
		if _, ok := h.cfg.Instance(st.Instance); !ok {
			_, err := h.resolveInstance(st.Instance)
			return err
		}
		if !h.rbac.Can(a.ID, st.Instance, auth.PermView) {
			return fmt.Errorf("you are not allowed to view %s (your user id: %d)", st.Instance, a.ID)
		}
	}
	raw, _ := json.Marshal(st)
	tok, err := h.newToken(ctx, store.TokenPage, st.Instance, msg.Chat.ID, string(raw), listTokenTTL, 0)
	if err != nil {
		return err
	}
	if st.Instance == "" {
		// Several instances: let the user pick one.
		var row []models.InlineKeyboardButton
		var rows [][]models.InlineKeyboardButton
		for i, name := range h.cfg.InstanceNames() {
			row = append(row, models.InlineKeyboardButton{Text: name, CallbackData: render.CallbackData(tok, render.OpSelect, strconv.Itoa(i))})
			if len(row) == 3 {
				rows = append(rows, row)
				row = nil
			}
		}
		if len(row) > 0 {
			rows = append(rows, row)
		}
		_, err := h.reply(ctx, msg, "Choose an Alertmanager instance:", &models.InlineKeyboardMarkup{InlineKeyboard: rows})
		return err
	}
	text, kb, err := h.renderPage(ctx, st, tok, 0)
	if err != nil {
		return err
	}
	_, err = h.reply(ctx, msg, text, kb)
	return err
}

func (h *Handler) pageAction(ctx context.Context, msg *models.Message, tok *store.Token, a silence.Actor, op, arg string) cbResult {
	var st listState
	if err := json.Unmarshal([]byte(tok.Data), &st); err != nil {
		return fail("Corrupted list, run the command again.")
	}
	page := 0
	switch op {
	case render.OpSelect:
		i, err := strconv.Atoi(arg)
		names := h.cfg.InstanceNames()
		if err != nil || i < 0 || i >= len(names) {
			return fail("Unknown instance.")
		}
		st.Instance = names[i]
		raw, _ := json.Marshal(st)
		ntok, err := h.newToken(ctx, store.TokenPage, st.Instance, msg.Chat.ID, string(raw), listTokenTTL, 0)
		if err != nil {
			return fail("Internal error, please retry.")
		}
		tok = &store.Token{Token: ntok, Instance: st.Instance}
	case render.OpPage:
		p, err := strconv.Atoi(arg)
		if err != nil || p < 0 || p > 10000 {
			return fail("Invalid page.")
		}
		page = p
	default:
		return fail("Unknown action.")
	}
	if st.Instance == "" {
		return fail("Choose an instance first.")
	}
	if !h.rbac.Can(a.ID, st.Instance, auth.PermView) {
		return h.deny(ctx, st.Instance, a, "view")
	}
	text, kb, err := h.renderPage(ctx, st, tok.Token, page)
	if err != nil {
		return fail("Alertmanager error: %s", userError(err))
	}
	if kb == nil {
		kb = render.EmptyKeyboard()
	}
	_ = h.editText(ctx, msg.Chat.ID, msg.ID, text, kb)
	return ok("")
}

func pager(token string, page, pages int) *models.InlineKeyboardMarkup {
	var row []models.InlineKeyboardButton
	if page > 0 {
		row = append(row, models.InlineKeyboardButton{Text: "◀️ Prev", CallbackData: render.CallbackData(token, render.OpPage, strconv.Itoa(page-1))})
	}
	row = append(row, models.InlineKeyboardButton{Text: "🔄", CallbackData: render.CallbackData(token, render.OpPage, strconv.Itoa(page))})
	if page < pages-1 {
		row = append(row, models.InlineKeyboardButton{Text: "Next ▶️", CallbackData: render.CallbackData(token, render.OpPage, strconv.Itoa(page+1))})
	}
	return &models.InlineKeyboardMarkup{InlineKeyboard: [][]models.InlineKeyboardButton{row}}
}

func clampPage(page, total int) (int, int) {
	pages := (total + pageSize - 1) / pageSize
	if pages == 0 {
		pages = 1
	}
	if page >= pages {
		page = pages - 1
	}
	return page, pages
}

func (h *Handler) renderPage(ctx context.Context, st listState, token string, page int) (string, *models.InlineKeyboardMarkup, error) {
	client, err := h.svc.Client(st.Instance)
	if err != nil {
		return "", nil, err
	}
	var b strings.Builder
	switch st.List {
	case "alerts":
		filter, _ := alertmanager.ParseMatchers(st.Filter)
		alerts, err := client.ListAlerts(ctx, true, true, true, filter)
		if err != nil {
			return "", nil, err
		}
		hidden := 0
		if !st.All && len(h.cfg.Commands.HiddenReceivers) > 0 {
			noop := map[string]bool{}
			for _, r := range h.cfg.Commands.HiddenReceivers {
				noop[r] = true
			}
			shown := alerts[:0]
			for _, al := range alerts {
				if al.OnlyReceivers(noop) {
					hidden++
					continue
				}
				shown = append(shown, al)
			}
			alerts = shown
		}
		sort.Slice(alerts, func(i, j int) bool { return alerts[i].StartsAt.After(alerts[j].StartsAt) })
		page, pages := clampPage(page, len(alerts))
		fmt.Fprintf(&b, "<b>Active alerts</b> on %s: %d (page %d/%d)\n", render.Escape(st.Instance), len(alerts), page+1, pages)
		if hidden > 0 {
			fmt.Fprintf(&b, "<i>%d routed only to no-op receivers hidden; /alerts --all shows them.</i>\n", hidden)
		}
		if st.Filter != "" {
			fmt.Fprintf(&b, "Filter: <code>%s</code>\n", render.Escape(st.Filter))
		}
		end := min((page+1)*pageSize, len(alerts))
		var keys []store.AckKey
		for i := page * pageSize; i < end; i++ {
			keys = append(keys, store.NewAckKey(alerts[i].Fingerprint, alerts[i].StartsAt))
		}
		acks, err := h.store.Acks(ctx, st.Instance, keys)
		if err != nil {
			h.log.Warn("load acknowledgements", "err", err)
		}
		for i := page * pageSize; i < end; i++ {
			al := alerts[i]
			state := ""
			switch {
			case len(al.Status.SilencedBy) > 0:
				state = " 🔕 silenced"
			case len(al.Status.InhibitedBy) > 0:
				state = " 🔇 inhibited"
			}
			if ack, ok := acks[store.NewAckKey(al.Fingerprint, al.StartsAt)]; ok {
				state += " 👀 acked by " + render.Escape(ack.By)
			}
			fmt.Fprintf(&b, "\n%s <b>%s</b>%s\n", render.SeverityEmoji(al.Labels["severity"]), render.Escape(al.Labels["alertname"]), state)
			if s := al.Annotations["summary"]; s != "" {
				fmt.Fprintf(&b, "%s\n", render.Escape(truncateRunes(s, 200)))
			}
			var pairs []string
			for _, p := range al.Labels.SortedPairs() {
				if p.Name != "alertname" {
					pairs = append(pairs, p.Name+"="+p.Value)
				}
			}
			fmt.Fprintf(&b, "<code>%s</code>\nSince %s\n", render.Escape(truncateRunes(strings.Join(pairs, " "), 300)),
				render.Escape(h.disp.Renderer.FormatTime(al.StartsAt)))
		}
		if len(alerts) == 0 {
			b.WriteString("\nNo active alerts. 🎉")
		}
		return render.TruncateHTML(b.String(), render.MaxMessageLength), pager(token, page, pages), nil

	case "silences":
		all, err := client.ListSilences(ctx, nil)
		if err != nil {
			return "", nil, err
		}
		var sils []alertmanager.Silence
		for _, s := range all {
			if s.State() == alertmanager.SilenceActive || s.State() == alertmanager.SilencePending {
				sils = append(sils, s)
			}
		}
		sort.Slice(sils, func(i, j int) bool { return sils[i].EndsAt.Before(sils[j].EndsAt) })
		page, pages := clampPage(page, len(sils))
		fmt.Fprintf(&b, "<b>Silences</b> on %s: %d (page %d/%d)\n", render.Escape(st.Instance), len(sils), page+1, pages)
		end := min((page+1)*pageSize, len(sils))
		for i := page * pageSize; i < end; i++ {
			s := sils[i]
			fmt.Fprintf(&b, "\n🔕 <code>%s</code>%s\n<code>%s</code>\nUntil %s by %s\n", render.Escape(s.ID),
				map[bool]string{true: " (pending)", false: ""}[s.State() == alertmanager.SilencePending],
				render.Escape(truncateRunes(s.Matchers.String(), 400)), render.Escape(h.disp.Renderer.FormatTime(s.EndsAt)),
				render.Escape(truncateRunes(s.CreatedBy, 80)))
			if s.Comment != "" {
				fmt.Fprintf(&b, "<i>%s</i>\n", render.Escape(truncateRunes(s.Comment, 200)))
			}
		}
		if len(sils) == 0 {
			b.WriteString("\nNo active silences.")
		} else {
			b.WriteString("\nExpire one with /unsilence &lt;id&gt;")
		}
		return render.TruncateHTML(b.String(), render.MaxMessageLength), pager(token, page, pages), nil
	}
	return "", nil, fmt.Errorf("unknown list %q", st.List)
}

func truncateRunes(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n]) + "…"
}

func (h *Handler) cmdSilence(ctx context.Context, msg *models.Message, a silence.Actor, args string) error {
	instFlag, rest := parseFlags(args)
	rest, reason := splitReason(rest)
	fields := strings.Fields(rest)
	if len(fields) < 2 {
		return fmt.Errorf(`usage: /silence <duration> <matchers> [-- reason], e.g. /silence 2h alertname="X" job="y"`)
	}
	inst, err := h.resolveInstance(instFlag)
	if err != nil {
		return err
	}
	if !h.rbac.Can(a.ID, inst, auth.PermSilence) {
		h.svc.AuditLog(ctx, "silence_command", inst, a, "denied")
		return fmt.Errorf("you are not allowed to silence on %s (your user id: %d)", inst, a.ID)
	}
	dur, err := config.ParseDuration(fields[0])
	if err != nil {
		return err
	}
	ms, err := alertmanager.ParseMatchers(strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(rest), fields[0])))
	if err != nil {
		return err
	}
	plan, err := h.svc.NewPlan(inst, ms, dur, false, nil)
	if err != nil {
		return err
	}
	raw, _ := json.Marshal(commandSilence{Matchers: plan.Matchers, Duration: config.FormatDuration(dur), Reason: reason})
	tok, err := h.newToken(ctx, store.TokenCommand, inst, msg.Chat.ID, string(raw), 15*time.Minute, 0)
	if err != nil {
		return err
	}
	text := confirmText(plan, a)
	if reason != "" {
		text += "\nReason: " + render.Escape(reason)
	}
	_, err = h.reply(ctx, msg, text, render.ConfirmKeyboard(tok, render.OpConfirmCommand, "", "Silence "+config.FormatDuration(dur)))
	return err
}

// splitReason splits "matchers -- reason" at the first " -- " outside double quotes.
func splitReason(s string) (string, string) {
	inQuote, escaped := false, false
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case escaped:
			escaped = false
		case c == '\\' && inQuote:
			escaped = true
		case c == '"':
			inQuote = !inQuote
		case !inQuote && strings.HasPrefix(s[i:], " --") && (i+3 == len(s) || s[i+3] == ' '):
			return strings.TrimSpace(s[:i]), strings.TrimSpace(s[min(i+4, len(s)):])
		}
	}
	return strings.TrimSpace(s), ""
}

func (h *Handler) cmdUnsilence(ctx context.Context, msg *models.Message, a silence.Actor, args string) error {
	instFlag, rest := parseFlags(args)
	id := strings.TrimSpace(rest)
	if id == "" || strings.ContainsAny(id, " /?#") || len(id) > 64 {
		return fmt.Errorf("usage: /unsilence <silence id> (see /silences)")
	}
	inst, err := h.resolveInstance(instFlag)
	if err != nil {
		return err
	}
	if !h.rbac.Can(a.ID, inst, auth.PermExpire) {
		h.svc.AuditLog(ctx, "silence_expire", inst, a, "denied", "silence_id", id)
		return fmt.Errorf("expiring arbitrary silences requires the admin role on %s (your user id: %d)", inst, a.ID)
	}
	client, err := h.svc.Client(inst)
	if err != nil {
		return err
	}
	s, err := client.GetSilence(ctx, id)
	if err != nil {
		return err
	}
	if s.State() == alertmanager.SilenceExpired {
		return fmt.Errorf("silence %s is already expired", id)
	}
	tok, err := h.newToken(ctx, store.TokenSilence, inst, msg.Chat.ID, s.ID, 15*time.Minute, 0)
	if err != nil {
		return err
	}
	text := fmt.Sprintf("⚠️ <b>Expire silence</b> <code>%s</code> on %s?\n<code>%s</code>\nCreated by %s, ends %s",
		render.Escape(s.ID), render.Escape(inst), render.Escape(s.Matchers.String()), render.Escape(s.CreatedBy),
		render.Escape(h.disp.Renderer.FormatTime(s.EndsAt)))
	if s.Comment != "" {
		text += "\n<i>" + render.Escape(truncateRunes(s.Comment, 300)) + "</i>"
	}
	_, err = h.reply(ctx, msg, text, render.ConfirmKeyboard(tok, render.OpExpire, "", "Expire"))
	return err
}
