package bot

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/go-telegram/bot/models"

	"github.com/trungdlp/alertmanager-telegram-bot/internal/alertmanager"
	"github.com/trungdlp/alertmanager-telegram-bot/internal/auth"
	"github.com/trungdlp/alertmanager-telegram-bot/internal/config"
	"github.com/trungdlp/alertmanager-telegram-bot/internal/notify"
	"github.com/trungdlp/alertmanager-telegram-bot/internal/render"
	"github.com/trungdlp/alertmanager-telegram-bot/internal/silence"
	"github.com/trungdlp/alertmanager-telegram-bot/internal/store"
)

// callbackTimeout bounds the work for one button press.
const callbackTimeout = 30 * time.Second

// cbResult is what the user sees after pressing a button.
type cbResult struct {
	text  string
	alert bool
}

func ok(format string, a ...any) cbResult { return cbResult{text: fmt.Sprintf(format, a...)} }
func fail(format string, a ...any) cbResult {
	return cbResult{text: fmt.Sprintf(format, a...), alert: true}
}

func opName(op string) string {
	switch op {
	case render.OpSilence, render.OpConfirmSilence:
		return "silence"
	case render.OpCustomSilence:
		return "custom_silence"
	case render.OpAck:
		return "ack"
	case render.OpUnsilence:
		return "unsilence"
	case render.OpDetails:
		return "details"
	case render.OpCancel:
		return "cancel"
	case render.OpExpire:
		return "expire"
	case render.OpPage, render.OpSelect:
		return "page"
	case render.OpConfirmCommand:
		return "silence_command"
	default:
		return "unknown"
	}
}

func (h *Handler) handleCallback(ctx context.Context, cq *models.CallbackQuery) {
	start := time.Now()
	ctx, cancel := context.WithTimeout(ctx, callbackTimeout)
	defer cancel()

	_, op, _, perr := render.ParseCallbackData(cq.Data)
	action := opName(op)
	res := h.callback(ctx, cq)
	if perr != nil {
		action = "invalid"
	}
	result := "ok"
	if res.alert {
		result = "error"
	}
	h.metrics.Callbacks.WithLabelValues(action, result).Inc()
	h.metrics.CallbackDuration.WithLabelValues(action).Observe(time.Since(start).Seconds())
	if res.text != "-" {
		h.sender.Answer(context.WithoutCancel(ctx), cq.ID, res.text, res.alert)
	}
}

func (h *Handler) callback(ctx context.Context, cq *models.CallbackQuery) cbResult {
	if cq.Message.Message == nil {
		return fail("This message is too old to act on.")
	}
	msg := cq.Message.Message
	first, err := h.store.MarkCallbackProcessed(ctx, cq.ID)
	if err != nil {
		h.log.Error("record callback", "err", err)
		return fail("Internal error, please retry.")
	}
	if !first {
		return cbResult{text: "-"} // replay of an already handled callback query
	}
	private := msg.Chat.Type == models.ChatTypePrivate
	if !h.rbac.ChatAllowed(msg.Chat.ID, private) {
		h.log.Warn("callback from chat not in allowlist", "chat_id", msg.Chat.ID, "user_id", cq.From.ID)
		return fail("This chat is not allowed to use this bot.")
	}
	if !h.allowAction(cq.From.ID) {
		return fail("Too many actions, slow down and retry in a few seconds.")
	}
	token, op, arg, err := render.ParseCallbackData(cq.Data)
	if err != nil {
		return fail("Unknown button.")
	}
	tok, err := h.store.GetToken(ctx, token)
	if errors.Is(err, store.ErrNotFound) {
		return fail("This button has expired. Use /alerts or the Alertmanager UI.")
	}
	if err != nil {
		h.log.Error("load token", "err", err)
		return fail("Internal error, please retry.")
	}
	if tok.ChatID != msg.Chat.ID && h.sender.ResolveChat(tok.ChatID) != msg.Chat.ID {
		h.log.Warn("callback token used in a different chat", "token_chat", tok.ChatID, "chat_id", msg.Chat.ID, "user_id", cq.From.ID)
		return fail("This button does not belong to this chat.")
	}
	actor := actorOf(&cq.From)
	switch tok.Kind {
	case store.TokenMessage:
		return h.messageAction(ctx, msg, tok, actor, op, arg)
	case store.TokenSilence:
		return h.silenceTokenAction(ctx, msg, tok, actor, op)
	case store.TokenCommand:
		return h.commandTokenAction(ctx, msg, tok, actor, op)
	case store.TokenConfirm:
		return h.confirmAction(ctx, msg, tok, actor, op)
	case store.TokenPage:
		return h.pageAction(ctx, msg, tok, actor, op, arg)
	}
	return fail("Unknown button.")
}

func (h *Handler) deny(ctx context.Context, instance string, a silence.Actor, action string) cbResult {
	h.svc.AuditLog(ctx, action, instance, a, "denied")
	return fail("You are not allowed to %s on %s. Ask an admin (your user id: %d).", strings.ReplaceAll(action, "_", " "), instance, a.ID)
}

// loadMessage loads the notification bound to a token.
func (h *Handler) loadMessage(ctx context.Context, tok *store.Token) (*store.Message, *alertmanager.WebhookMessage, error) {
	m, err := h.store.GetMessage(ctx, tok.MessageRef)
	if err != nil {
		return nil, nil, err
	}
	wm, err := notify.Payload(m)
	if err != nil {
		return nil, nil, err
	}
	return m, wm, nil
}

func (h *Handler) groupLockKey(m *store.Message) string {
	return m.Instance + "|" + m.Destination + "|" + m.GroupKey
}

func (h *Handler) messageAction(ctx context.Context, cbMsg *models.Message, tok *store.Token, a silence.Actor, op, arg string) cbResult {
	inst := tok.Instance
	m, _, err := h.loadMessage(ctx, tok)
	if err != nil {
		return fail("This notification is no longer available.")
	}
	defer h.disp.LockGroup(h.groupLockKey(m))()
	// Reload under the lock: a resolved notification may have changed it.
	m, wm, err := h.loadMessage(ctx, tok)
	if err != nil {
		return fail("This notification is no longer available.")
	}
	// Buttons left on a resolved notification must not act on stale alerts.
	if m.Status != alertmanager.StatusFiring && (op == render.OpSilence || op == render.OpCustomSilence || op == render.OpAck) {
		return fail("This alert group has resolved. Nothing to do.")
	}

	switch op {
	case render.OpDetails:
		if !h.rbac.Can(a.ID, inst, auth.PermView) {
			return h.deny(ctx, inst, a, "view")
		}
		m.Details = !m.Details
		if err := h.store.UpdateMessage(ctx, m); err != nil {
			return fail("Internal error, please retry.")
		}
		if err := h.disp.Refresh(ctx, m); err != nil {
			return fail("Could not update the message: %s", userError(err))
		}
		return ok("")

	case render.OpAck:
		if !h.rbac.Can(a.ID, inst, auth.PermAck) {
			return h.deny(ctx, inst, a, "ack")
		}
		if m.AckBy != "" {
			return ok("Already acknowledged by %s.", m.AckBy)
		}
		m.AckBy, m.AckAt = a.Display(), time.Now()
		if err := h.store.UpdateMessage(ctx, m); err != nil {
			return fail("Internal error, please retry.")
		}
		// Remember the ack per alert episode so repeat notifications and /alerts show it.
		if err := h.store.SaveAcks(ctx, inst, notify.AckKeys(wm.Firing()), m.AckBy, m.AckAt); err != nil {
			h.log.Warn("store acknowledgements", "err", err)
		}
		h.svc.AuditLog(ctx, "ack", inst, a, "ok", "message_ref", m.ID)
		if err := h.disp.Refresh(ctx, m); err != nil {
			h.log.Warn("refresh after ack", "err", err)
		}
		return ok("Acknowledged. Alertmanager notifications are NOT suppressed; silence to stop them.")

	case render.OpSilence:
		if !h.rbac.Can(a.ID, inst, auth.PermSilence) {
			return h.deny(ctx, inst, a, "silence")
		}
		dur, err := config.ParseDuration(arg)
		if err != nil {
			return fail("Invalid duration.")
		}
		_, res := h.silenceMessage(ctx, cbMsg, m, wm, a, dur, false)
		return res

	case render.OpCustomSilence:
		if !h.rbac.Can(a.ID, inst, auth.PermSilence) {
			return h.deny(ctx, inst, a, "silence")
		}
		if len(wm.Firing()) == 0 {
			return fail("Nothing is firing in this notification.")
		}
		prompt, err := h.reply(ctx, cbMsg, fmt.Sprintf("%s, reply to this message with a silence duration (e.g. <code>90m</code>, <code>2h30m</code>, <code>3d</code>). Max %s.",
			render.Escape(a.Display()), config.FormatDuration(h.cfg.EffectiveSilencePolicy(inst).MaxDuration.D())),
			&models.ForceReply{ForceReply: true, Selective: true, InputFieldPlaceholder: "e.g. 2h30m"})
		if err != nil {
			return fail("Could not send the prompt: %s", userError(err))
		}
		if err := h.store.SetPending(ctx, &store.Pending{ChatID: cbMsg.Chat.ID, UserID: a.ID, Token: tok.Token, Op: "silence",
			PromptMessageID: prompt.ID, ExpiresAt: time.Now().Add(pendingTTL)}); err != nil {
			return fail("Internal error, please retry.")
		}
		return ok("Reply with a duration.")

	case render.OpUnsilence:
		if !h.rbac.Can(a.ID, inst, auth.PermSilence) {
			return h.deny(ctx, inst, a, "unsilence")
		}
		exact, _ := h.svc.MatchersFor(inst, silence.Target{Alerts: firingOrAll(wm), CommonLabels: wm.CommonLabels})
		ids, err := h.svc.Unsilence(ctx, inst, m.ID, exact, a)
		if len(ids) > 0 {
			if rerr := h.disp.Refresh(ctx, m); rerr != nil {
				h.log.Warn("refresh after unsilence", "err", rerr)
			}
		}
		if err != nil {
			return fail("Alertmanager error: %s", userError(err))
		}
		if len(ids) == 0 {
			_ = h.disp.Refresh(ctx, m)
			return ok("No matching active silence found.")
		}
		return ok("Expired %d silence(s).", len(ids))

	}
	return fail("Unknown action.")
}

func firingOrAll(wm *alertmanager.WebhookMessage) []alertmanager.Alert {
	if f := wm.Firing(); len(f) > 0 {
		return f
	}
	return wm.Alerts
}

// silenceMessage runs the silence flow for a notification. It returns the text for a
// confirmation/outcome message and the callback answer. When confirmation is needed and
// not yet given, it posts a confirmation message.
func (h *Handler) silenceMessage(ctx context.Context, where *models.Message, m *store.Message, wm *alertmanager.WebhookMessage,
	a silence.Actor, dur time.Duration, confirmed bool) (string, cbResult) {
	inst := m.Instance
	firing := wm.Firing()
	if m.Status != alertmanager.StatusFiring || len(firing) == 0 {
		return "Nothing is firing in this notification.", fail("Nothing is firing in this notification.")
	}
	plan, err := h.svc.PlanForTarget(inst, silence.Target{Alerts: firing, CommonLabels: wm.CommonLabels}, dur)
	if err != nil {
		h.svc.AuditLog(ctx, "silence_create", inst, a, "rejected", "error", err.Error())
		return "❌ " + render.Escape(userError(err)), fail("Not silenced: %s", userError(err))
	}
	if plan.NeedsConfirmation() && !confirmed {
		ttl := 15 * time.Minute
		ctok, err := h.newToken(ctx, store.TokenConfirm, inst, where.Chat.ID, config.FormatDuration(dur), ttl, m.ID)
		if err != nil {
			return "", fail("Internal error, please retry.")
		}
		_, err = h.reply(ctx, where, confirmText(plan, a), render.ConfirmKeyboard(ctok, render.OpConfirmSilence, "", "Silence "+config.FormatDuration(dur)))
		if err != nil {
			return "", fail("Could not ask for confirmation: %s", userError(err))
		}
		return "", ok("Please confirm the silence.")
	}
	res, err := h.svc.Apply(ctx, plan, a, m.ID)
	if err != nil {
		return "❌ Alertmanager error: " + render.Escape(userError(err)), fail("Alertmanager error: %s", userError(err))
	}
	if rerr := h.disp.Refresh(ctx, m); rerr != nil {
		h.log.Warn("refresh after silence", "err", rerr)
	}
	until := h.disp.Renderer.FormatTime(res.EndsAt)
	switch {
	case res.Existing:
		return fmt.Sprintf("🔕 Already silenced until %s (<code>%s</code>).", render.Escape(until), render.Escape(res.ID)),
			ok("Already silenced until %s.", until)
	case res.Extended:
		return fmt.Sprintf("🔕 Silence extended by %s until %s (<code>%s</code>).", render.Escape(a.Display()), render.Escape(until), render.Escape(res.ID)),
			ok("Silence extended until %s.", until)
	default:
		return fmt.Sprintf("🔕 Silenced by %s until %s (<code>%s</code>).", render.Escape(a.Display()), render.Escape(until), render.Escape(res.ID)),
			ok("Silenced until %s.", until)
	}
}

func confirmText(p *silence.Plan, a silence.Actor) string {
	var b strings.Builder
	fmt.Fprintf(&b, "⚠️ <b>Confirm silence</b> requested by %s\n", render.Escape(a.Display()))
	fmt.Fprintf(&b, "Instance: <b>%s</b>\nDuration: <b>%s</b>\n", render.Escape(p.Instance), config.FormatDuration(p.Duration))
	fmt.Fprintf(&b, "Matchers:\n<code>%s</code>\n", render.Escape(p.Matchers.String()))
	if len(p.ConfirmReasons) > 0 {
		fmt.Fprintf(&b, "Why confirm: %s", render.Escape(strings.Join(p.ConfirmReasons, "; ")))
	}
	return b.String()
}

func (h *Handler) handlePendingInput(ctx context.Context, msg *models.Message, private bool) {
	p, err := h.store.GetPending(ctx, msg.Chat.ID, msg.From.ID)
	if err != nil {
		return
	}
	if !private && (msg.ReplyToMessage == nil || msg.ReplyToMessage.ID != p.PromptMessageID) {
		return
	}
	a := actorOf(msg.From)
	dur, err := config.ParseDuration(msg.Text)
	if err != nil {
		_, _ = h.reply(ctx, msg, "❌ "+render.Escape(err.Error())+". Reply again to the prompt.", nil)
		return
	}
	_ = h.store.DeletePending(ctx, msg.Chat.ID, msg.From.ID)
	tok, err := h.store.GetToken(ctx, p.Token)
	if err != nil {
		_, _ = h.reply(ctx, msg, "This notification has expired.", nil)
		return
	}
	if !h.rbac.Can(a.ID, tok.Instance, auth.PermSilence) {
		h.svc.AuditLog(ctx, "silence", tok.Instance, a, "denied")
		_, _ = h.reply(ctx, msg, "You are not allowed to silence on "+render.Escape(tok.Instance)+".", nil)
		return
	}
	ctx, cancel := context.WithTimeout(ctx, callbackTimeout)
	defer cancel()
	m, _, err := h.loadMessage(ctx, tok)
	if err != nil {
		_, _ = h.reply(ctx, msg, "This notification is no longer available.", nil)
		return
	}
	defer h.disp.LockGroup(h.groupLockKey(m))()
	m, wm, err := h.loadMessage(ctx, tok)
	if err != nil {
		return
	}
	text, _ := h.silenceMessage(ctx, msg, m, wm, a, dur, false)
	if text != "" {
		_, _ = h.reply(ctx, msg, text, nil)
	}
}

// confirmAction handles the single-use confirmation of a notification silence.
func (h *Handler) confirmAction(ctx context.Context, msg *models.Message, tok *store.Token, a silence.Actor, op string) cbResult {
	if op == render.OpCancel {
		if !h.rbac.Can(a.ID, tok.Instance, auth.PermSilence) {
			return h.deny(ctx, tok.Instance, a, "cancel")
		}
		_ = h.store.DeleteToken(ctx, tok.Token)
		_ = h.editText(ctx, msg.Chat.ID, msg.ID, fmt.Sprintf("✖️ Cancelled by %s.", render.Escape(a.Display())), render.EmptyKeyboard())
		return ok("Cancelled.")
	}
	if op != render.OpConfirmSilence {
		return fail("Unknown action.")
	}
	if !h.rbac.Can(a.ID, tok.Instance, auth.PermSilence) {
		return h.deny(ctx, tok.Instance, a, "silence")
	}
	dur, err := config.ParseDuration(tok.Data)
	if err != nil {
		return fail("Invalid duration.")
	}
	m, _, err := h.loadMessage(ctx, tok)
	if err != nil {
		return fail("This notification is no longer available.")
	}
	defer h.disp.LockGroup(h.groupLockKey(m))()
	m, wm, err := h.loadMessage(ctx, tok)
	if err != nil {
		return fail("This notification is no longer available.")
	}
	// Single use: a second press (or a replay) finds no token.
	if err := h.store.DeleteToken(ctx, tok.Token); err != nil {
		return fail("Internal error, please retry.")
	}
	text, res := h.silenceMessage(ctx, msg, m, wm, a, dur, true)
	_ = h.editText(ctx, msg.Chat.ID, msg.ID, text, render.EmptyKeyboard())
	return res
}

// silenceTokenAction handles the confirmation of /unsilence <id>.
func (h *Handler) silenceTokenAction(ctx context.Context, msg *models.Message, tok *store.Token, a silence.Actor, op string) cbResult {
	switch op {
	case render.OpCancel:
		if !h.rbac.Can(a.ID, tok.Instance, auth.PermExpire) {
			return h.deny(ctx, tok.Instance, a, "cancel")
		}
		_ = h.store.DeleteToken(ctx, tok.Token)
		_ = h.editText(ctx, msg.Chat.ID, msg.ID, fmt.Sprintf("✖️ Cancelled by %s.", render.Escape(a.Display())), render.EmptyKeyboard())
		return ok("Cancelled.")
	case render.OpExpire:
		if !h.rbac.Can(a.ID, tok.Instance, auth.PermExpire) {
			return h.deny(ctx, tok.Instance, a, "expire")
		}
		id := tok.Data
		if err := h.svc.Expire(ctx, tok.Instance, id, a); err != nil {
			return fail("Alertmanager error: %s", userError(err))
		}
		_ = h.store.DeleteToken(ctx, tok.Token)
		_ = h.editText(ctx, msg.Chat.ID, msg.ID, fmt.Sprintf("🔔 Silence <code>%s</code> expired by %s.", render.Escape(id), render.Escape(a.Display())), render.EmptyKeyboard())
		return ok("Silence expired.")
	}
	return fail("Unknown action.")
}

type commandSilence struct {
	Matchers alertmanager.Matchers `json:"m"`
	Duration string                `json:"d"`
	Reason   string                `json:"r"`
}

// commandTokenAction handles the confirmation of /silence.
func (h *Handler) commandTokenAction(ctx context.Context, msg *models.Message, tok *store.Token, a silence.Actor, op string) cbResult {
	switch op {
	case render.OpCancel:
		if !h.rbac.Can(a.ID, tok.Instance, auth.PermSilence) {
			return h.deny(ctx, tok.Instance, a, "cancel")
		}
		_ = h.store.DeleteToken(ctx, tok.Token)
		_ = h.editText(ctx, msg.Chat.ID, msg.ID, fmt.Sprintf("✖️ Cancelled by %s.", render.Escape(a.Display())), render.EmptyKeyboard())
		return ok("Cancelled.")
	case render.OpConfirmCommand:
		if !h.rbac.Can(a.ID, tok.Instance, auth.PermSilence) {
			return h.deny(ctx, tok.Instance, a, "silence")
		}
		var cs commandSilence
		if err := json.Unmarshal([]byte(tok.Data), &cs); err != nil {
			return fail("Corrupted request, run the command again.")
		}
		dur, err := config.ParseDuration(cs.Duration)
		if err != nil {
			return fail("Invalid duration.")
		}
		plan, err := h.svc.NewPlan(tok.Instance, cs.Matchers, dur, false, nil)
		if err != nil {
			return fail("Not silenced: %s", userError(err))
		}
		plan.Reason = cs.Reason
		res, err := h.svc.Apply(ctx, plan, a, 0)
		if err != nil {
			return fail("Alertmanager error: %s", userError(err))
		}
		_ = h.store.DeleteToken(ctx, tok.Token)
		verb := "Silenced"
		if res.Existing {
			verb = "Already silenced"
		} else if res.Extended {
			verb = "Silence extended"
		}
		_ = h.editText(ctx, msg.Chat.ID, msg.ID, fmt.Sprintf("🔕 %s by %s until %s\n<code>%s</code>\nID: <code>%s</code>",
			verb, render.Escape(a.Display()), render.Escape(h.disp.Renderer.FormatTime(res.EndsAt)),
			render.Escape(plan.Matchers.String()), render.Escape(res.ID)), render.EmptyKeyboard())
		return ok("%s.", verb)
	}
	return fail("Unknown action.")
}

// newToken stores a token for a non-notification message.
func (h *Handler) newToken(ctx context.Context, kind, instance string, chatID int64, data string, ttl time.Duration, messageRef int64) (string, error) {
	t := &store.Token{Token: notify.NewToken(), Kind: kind, Instance: instance, ChatID: chatID, Data: data,
		MessageRef: messageRef, ExpiresAt: time.Now().Add(ttl)}
	if err := h.store.InsertToken(ctx, t); err != nil {
		return "", err
	}
	return t.Token, nil
}
