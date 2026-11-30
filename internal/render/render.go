// Package render turns Alertmanager notifications into Telegram HTML messages.
package render

import (
	"bytes"
	"embed"
	"fmt"
	"html/template"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/trungdlp/alertmanager-telegram-bot/internal/alertmanager"
	"github.com/trungdlp/alertmanager-telegram-bot/internal/config"
)

//go:embed templates/*.tmpl
var defaultTemplates embed.FS

// MaxParts caps how many Telegram messages one notification may produce.
const MaxParts = 5

// pageMarkerReserve is the room kept for the "<i>(i/N)</i> " page marker.
const pageMarkerReserve = 16

// Data is the template context for header and footer.
type Data struct {
	Instance          string
	Instances         []string
	Destination       string
	Status            string
	Receiver          string
	GroupKey          string
	GroupLabels       alertmanager.KV
	CommonLabels      alertmanager.KV
	CommonAnnotations alertmanager.KV
	ExternalURL       string
	Alerts            []alertmanager.Alert
	Firing            []alertmanager.Alert
	Resolved          []alertmanager.Alert
	TruncatedAlerts   int
}

// GroupLabelsExceptAlertname returns group labels without alertname, sorted.
func (d Data) GroupLabelsExceptAlertname() []alertmanager.Pair {
	var out []alertmanager.Pair
	for _, p := range d.GroupLabels.SortedPairs() {
		if p.Name != "alertname" {
			out = append(out, p)
		}
	}
	return out
}

// Renderer renders notifications with html/template.
type Renderer struct {
	tmpl       *template.Template
	loc        *time.Location
	timeFormat string
	now        func() time.Time
}

// New parses the embedded templates and, if dir is set, every *.tmpl file in dir
// (which may override embedded definitions).
func New(dir string, loc *time.Location, timeFormat string) (*Renderer, error) {
	r := &Renderer{loc: loc, timeFormat: timeFormat, now: time.Now}
	if r.loc == nil {
		r.loc = time.UTC
	}
	if r.timeFormat == "" {
		r.timeFormat = "2006-01-02 15:04:05 MST"
	}
	t := template.New("root").Funcs(r.funcs())
	t, err := t.ParseFS(defaultTemplates, "templates/*.tmpl")
	if err != nil {
		return nil, fmt.Errorf("parse default templates: %w", err)
	}
	if dir != "" {
		files, err := filepath.Glob(filepath.Join(dir, "*.tmpl"))
		if err != nil {
			return nil, err
		}
		sort.Strings(files)
		for _, f := range files {
			b, err := os.ReadFile(f)
			if err != nil {
				return nil, fmt.Errorf("read template %s: %w", f, err)
			}
			if _, err := t.New(filepath.Base(f)).Parse(string(b)); err != nil {
				return nil, fmt.Errorf("parse template %s: %w", f, err)
			}
		}
	}
	r.tmpl = t
	return r, nil
}

// SetClock overrides the clock (tests).
func (r *Renderer) SetClock(now func() time.Time) { r.now = now }

// HasTemplate reports whether a template set exists.
func (r *Renderer) HasTemplate(name string) bool {
	return r.tmpl.Lookup(name+".header") != nil && r.tmpl.Lookup(name+".alert") != nil
}

func (r *Renderer) funcs() template.FuncMap {
	return template.FuncMap{
		"upper": strings.ToUpper,
		"lower": strings.ToLower,
		"title": func(s string) string {
			r, size := utf8.DecodeRuneInString(s)
			if size == 0 {
				return s
			}
			return strings.ToUpper(string(r)) + s[size:]
		},
		"join":       strings.Join,
		"formatTime": r.formatTime,
		"since": func(t time.Time) string {
			if t.IsZero() {
				return "?"
			}
			return config.FormatDuration(r.now().Sub(t))
		},
		"duration": func(a, b time.Time) string {
			if a.IsZero() || b.IsZero() {
				return "?"
			}
			return config.FormatDuration(b.Sub(a))
		},
		"labelsExcept": func(kv alertmanager.KV, names ...string) []alertmanager.Pair {
			skip := map[string]bool{}
			for _, n := range names {
				skip[n] = true
			}
			var out []alertmanager.Pair
			for _, p := range kv.SortedPairs() {
				if !skip[p.Name] {
					out = append(out, p)
				}
			}
			return out
		},
		"sortedPairs": func(kv alertmanager.KV) []alertmanager.Pair { return kv.SortedPairs() },
		"truncate": func(n int, s string) string {
			if utf8.RuneCountInString(s) <= n {
				return s
			}
			rs := []rune(s)
			return string(rs[:n]) + "…"
		},
		"severityEmoji": SeverityEmoji,
		// safeURL returns u when it is an absolute http(s) URL, else "" (so templates can skip the link).
		"safeURL": func(u string) string {
			if IsSafeURL(u) {
				return u
			}
			return ""
		},
	}
}

func (r *Renderer) formatTime(t time.Time) string {
	if t.IsZero() {
		return "?"
	}
	return t.In(r.loc).Format(r.timeFormat)
}

// FormatTime formats t in the configured zone and layout.
func (r *Renderer) FormatTime(t time.Time) string { return r.formatTime(t) }

// SeverityEmoji maps common severities to an emoji.
func SeverityEmoji(sev string) string {
	switch strings.ToLower(sev) {
	case "critical", "page", "emergency", "fatal":
		return "🔴"
	case "error", "high", "major":
		return "🟠"
	case "warning", "warn", "medium", "minor":
		return "🟡"
	case "info", "informational", "low", "none":
		return "🔵"
	default:
		return "⚪"
	}
}

func (r *Renderer) exec(name string, data any) (string, error) {
	var buf bytes.Buffer
	if r.tmpl.Lookup(name) == nil {
		return "", nil
	}
	if err := r.tmpl.ExecuteTemplate(&buf, name, data); err != nil {
		return "", err
	}
	return strings.TrimSpace(buf.String()), nil
}

// Message renders a notification into one or more Telegram messages.
func (r *Renderer) Message(set string, d Data) ([]string, error) {
	if !r.HasTemplate(set) {
		return nil, fmt.Errorf("template set %q is not defined", set)
	}
	header, err := r.exec(set+".header", d)
	if err != nil {
		return nil, fmt.Errorf("render header: %w", err)
	}
	// Firing alerts first, then resolved ones.
	alerts := append(append([]alertmanager.Alert{}, d.Firing...), d.Resolved...)
	chunks := make([]string, 0, len(alerts))
	for _, a := range alerts {
		c, err := r.exec(set+".alert", a)
		if err != nil {
			return nil, fmt.Errorf("render alert: %w", err)
		}
		chunks = append(chunks, c)
	}
	footer, err := r.exec(set+".footer", d)
	if err != nil {
		return nil, fmt.Errorf("render footer: %w", err)
	}
	// Leave room for the "(i/N) " page marker added below.
	limit := MaxMessageLength - pageMarkerReserve
	parts, omitted := Split(header, chunks, footer, limit, MaxParts)
	if omitted > 0 && len(parts) > 0 {
		note := fmt.Sprintf("\n\n<i>… %d more alerts not shown. Open Alertmanager for the full list.</i>", omitted)
		last := parts[len(parts)-1]
		parts[len(parts)-1] = TruncateHTML(last, limit-UTF16Len(note)) + note
	}
	if len(parts) == 0 {
		parts = []string{"(empty notification)"}
	}
	if len(parts) > 1 {
		for i := range parts {
			parts[i] = fmt.Sprintf("<i>(%d/%d)</i> ", i+1, len(parts)) + parts[i]
		}
	}
	return parts, nil
}

// Details renders the details view of all alerts in a notification, truncated to one message.
func (r *Renderer) Details(set string, alerts []alertmanager.Alert) (string, error) {
	name := set + ".details"
	if r.tmpl.Lookup(name) == nil {
		name = "default.details"
	}
	var chunks []string
	for _, a := range alerts {
		c, err := r.exec(name, a)
		if err != nil {
			return "", fmt.Errorf("render details: %w", err)
		}
		chunks = append(chunks, c)
	}
	return TruncateHTML(strings.Join(chunks, "\n\n"), MaxMessageLength), nil
}

// Escape escapes text for Telegram HTML.
func Escape(s string) string { return template.HTMLEscapeString(s) }
