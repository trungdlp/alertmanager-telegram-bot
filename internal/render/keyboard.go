package render

import (
	"fmt"
	"net/url"
	"strings"
	"time"

	"github.com/go-telegram/bot/models"

	"github.com/trungdlp/alertmanager-telegram-bot/internal/alertmanager"
	"github.com/trungdlp/alertmanager-telegram-bot/internal/config"
)

// CallbackPrefix versions the callback data format.
const CallbackPrefix = "v1"

// Callback operations.
const (
	OpSilence        = "s"  // s:<duration>
	OpCustomSilence  = "sc" // prompt for a duration
	OpConfirmSilence = "cs" // cs:<duration>
	OpAck            = "a"
	OpUnsilence      = "u"
	OpDetails        = "d"
	OpCancel         = "x"
	OpExpire         = "e"  // confirm expiring a silence (silence token)
	OpPage           = "p"  // p:<page>
	OpSelect         = "i"  // i:<instance index>
	OpConfirmCommand = "cc" // confirm a /silence command
)

// CallbackData builds "v1:<token>:<op>[:<arg>]".
func CallbackData(token, op string, arg ...string) string {
	parts := append([]string{CallbackPrefix, token, op}, arg...)
	return strings.Join(parts, ":")
}

// ParseCallbackData parses callback data built by CallbackData.
func ParseCallbackData(data string) (token, op, arg string, err error) {
	parts := strings.SplitN(data, ":", 4)
	if len(parts) < 3 || parts[0] != CallbackPrefix || parts[1] == "" || parts[2] == "" {
		return "", "", "", fmt.Errorf("malformed callback data")
	}
	if len(parts) == 4 {
		arg = parts[3]
	}
	return parts[1], parts[2], arg, nil
}

// KeyboardOptions describes the keyboard for a notification.
type KeyboardOptions struct {
	Token      string
	Actions    config.Actions
	Firing     bool
	Silenced   bool
	Details    bool
	AMURL      string
	GrafanaURL string
	RunbookURL string
}

// NotificationKeyboard builds the inline keyboard for a notification message.
func NotificationKeyboard(o KeyboardOptions) *models.InlineKeyboardMarkup {
	var rows [][]models.InlineKeyboardButton
	a := o.Actions
	if o.Firing && a.Has(config.ButtonSilence) && len(a.SilenceDurations) > 0 {
		var row []models.InlineKeyboardButton
		for _, d := range a.SilenceDurations {
			ds := config.FormatDuration(d.D())
			row = append(row, models.InlineKeyboardButton{Text: "🔕 " + ds, CallbackData: CallbackData(o.Token, OpSilence, ds)})
			if len(row) == 4 {
				rows = append(rows, row)
				row = nil
			}
		}
		if len(row) > 0 {
			rows = append(rows, row)
		}
	}
	var row []models.InlineKeyboardButton
	if o.Firing && a.Has(config.ButtonCustomSilence) {
		row = append(row, models.InlineKeyboardButton{Text: "🔕 Custom…", CallbackData: CallbackData(o.Token, OpCustomSilence)})
	}
	if o.Firing && a.Has(config.ButtonAck) {
		row = append(row, models.InlineKeyboardButton{Text: "👀 Ack", CallbackData: CallbackData(o.Token, OpAck)})
	}
	if o.Silenced && a.Has(config.ButtonUnsilence) {
		row = append(row, models.InlineKeyboardButton{Text: "🔔 Unsilence", CallbackData: CallbackData(o.Token, OpUnsilence)})
	}
	if a.Has(config.ButtonDetails) {
		label := "ℹ️ Details"
		if o.Details {
			label = "ℹ️ Summary"
		}
		row = append(row, models.InlineKeyboardButton{Text: label, CallbackData: CallbackData(o.Token, OpDetails)})
	}
	if len(row) > 0 {
		rows = append(rows, row)
	}
	row = nil
	addURL := func(button, label, u string) {
		if a.Has(button) && IsSafeURL(u) {
			row = append(row, models.InlineKeyboardButton{Text: label, URL: u})
		}
	}
	addURL(config.ButtonAlertmanager, "🔗 Alertmanager", o.AMURL)
	addURL(config.ButtonGrafana, "📈 Grafana", o.GrafanaURL)
	addURL(config.ButtonRunbook, "📖 Runbook", o.RunbookURL)
	if len(row) > 0 {
		rows = append(rows, row)
	}
	if len(rows) == 0 {
		return nil
	}
	return &models.InlineKeyboardMarkup{InlineKeyboard: rows}
}

// WithoutURLButtons returns a copy of kb without URL buttons (Telegram rejects URLs
// it considers invalid, such as hosts without a public domain).
func WithoutURLButtons(kb *models.InlineKeyboardMarkup) *models.InlineKeyboardMarkup {
	if kb == nil {
		return nil
	}
	var rows [][]models.InlineKeyboardButton
	for _, row := range kb.InlineKeyboard {
		var r []models.InlineKeyboardButton
		for _, b := range row {
			if b.URL == "" {
				r = append(r, b)
			}
		}
		if len(r) > 0 {
			rows = append(rows, r)
		}
	}
	return &models.InlineKeyboardMarkup{InlineKeyboard: rows}
}

// ConfirmKeyboard builds Confirm/Cancel buttons.
func ConfirmKeyboard(token, confirmOp, arg, confirmLabel string) *models.InlineKeyboardMarkup {
	confirm := CallbackData(token, confirmOp)
	if arg != "" {
		confirm = CallbackData(token, confirmOp, arg)
	}
	return &models.InlineKeyboardMarkup{InlineKeyboard: [][]models.InlineKeyboardButton{{
		{Text: "✅ " + confirmLabel, CallbackData: confirm},
		{Text: "✖️ Cancel", CallbackData: CallbackData(token, OpCancel)},
	}}}
}

// EmptyKeyboard removes an inline keyboard when used in an edit.
func EmptyKeyboard() *models.InlineKeyboardMarkup {
	return &models.InlineKeyboardMarkup{InlineKeyboard: [][]models.InlineKeyboardButton{}}
}

// IsSafeURL reports whether u is an absolute http(s) URL acceptable for a URL button.
func IsSafeURL(u string) bool {
	if u == "" || len(u) > 2048 {
		return false
	}
	p, err := url.Parse(u)
	return err == nil && (p.Scheme == "http" || p.Scheme == "https") && p.Host != ""
}

// AlertmanagerURL builds a link to the Alertmanager UI filtered by matchers.
func AlertmanagerURL(externalURL string, ms alertmanager.Matchers) string {
	if externalURL == "" {
		return ""
	}
	if len(ms) == 0 {
		return externalURL + "/#/alerts"
	}
	return externalURL + "/#/alerts?filter=" + url.QueryEscape(ms.String())
}

// FirstAnnotation returns the first non-empty annotation among names, looking at
// common annotations first and then each alert.
func FirstAnnotation(common alertmanager.KV, alerts []alertmanager.Alert, names []string) string {
	for _, n := range names {
		if v := common[n]; v != "" {
			return v
		}
	}
	for _, a := range alerts {
		for _, n := range names {
			if v := a.Annotations[n]; v != "" {
				return v
			}
		}
	}
	return ""
}

// SilenceInfo describes a silence shown in a message status block.
type SilenceInfo struct {
	ID      string
	Actor   string
	EndsAt  time.Time
	Expired bool
}

// State is the dynamic status shown under a notification.
type State struct {
	AckBy    string
	AckAt    time.Time
	Silences []SilenceInfo
	Resolved bool
}

// StatusBlock renders the status lines appended to a notification.
func (r *Renderer) StatusBlock(st State) string {
	var lines []string
	for _, s := range st.Silences {
		if s.Expired {
			lines = append(lines, fmt.Sprintf("🔔 Silence <code>%s</code> by %s has ended.", Escape(shortID(s.ID)), Escape(s.Actor)))
			continue
		}
		lines = append(lines, fmt.Sprintf("🔕 Silenced by %s until %s (<code>%s</code>)", Escape(s.Actor),
			Escape(r.formatTime(s.EndsAt)), Escape(shortID(s.ID))))
	}
	if st.AckBy != "" {
		lines = append(lines, fmt.Sprintf("👀 Acknowledged by %s at %s. <i>Alertmanager notifications are NOT suppressed.</i>",
			Escape(st.AckBy), Escape(r.formatTime(st.AckAt))))
	}
	if st.Resolved {
		lines = append(lines, "✅ Resolved")
	}
	return strings.Join(lines, "\n")
}

// Compose appends a status block to base, truncating base so the result fits one message.
func Compose(base, status string) string {
	if status == "" {
		return TruncateHTML(base, MaxMessageLength)
	}
	sep := "\n\n"
	return TruncateHTML(base, MaxMessageLength-UTF16Len(status)-len(sep)) + sep + status
}

func shortID(id string) string {
	if len(id) > 8 {
		return id[:8]
	}
	return id
}
