package render

import (
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/trungdlp/alertmanager-telegram-bot/internal/alertmanager"
	"github.com/trungdlp/alertmanager-telegram-bot/internal/config"
)

var update = flag.Bool("update", false, "update golden files")

func loadFixture(t testing.TB, name string) *alertmanager.WebhookMessage {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("..", "..", "testdata", name))
	if err != nil {
		t.Fatal(err)
	}
	var m alertmanager.WebhookMessage
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatal(err)
	}
	return &m
}

func data(m *alertmanager.WebhookMessage) Data {
	return Data{Instance: "prod", Instances: []string{"prod"}, Status: m.Status, Receiver: m.Receiver, GroupKey: m.GroupKey,
		GroupLabels: m.GroupLabels, CommonLabels: m.CommonLabels, CommonAnnotations: m.CommonAnnotations,
		ExternalURL: m.ExternalURL, Alerts: m.Alerts, Firing: m.Firing(), Resolved: m.Resolved(), TruncatedAlerts: m.TruncatedAlerts}
}

func newRenderer(t testing.TB) *Renderer {
	t.Helper()
	r, err := New("", time.UTC, "")
	if err != nil {
		t.Fatal(err)
	}
	r.SetClock(func() time.Time { return time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC) })
	return r
}

func TestGolden(t *testing.T) {
	r := newRenderer(t)
	for _, name := range []string{"firing", "resolved", "grouped", "malicious"} {
		for _, set := range []string{"default", "compact", "classic"} {
			t.Run(name+"_"+set, func(t *testing.T) {
				parts, err := r.Message(set, data(loadFixture(t, name+".json")))
				if err != nil {
					t.Fatal(err)
				}
				got := strings.Join(parts, "\n-----8<-----\n")
				golden := filepath.Join("testdata", name+"."+set+".golden")
				if *update {
					_ = os.MkdirAll("testdata", 0o755)
					if err := os.WriteFile(golden, []byte(got), 0o644); err != nil {
						t.Fatal(err)
					}
				}
				want, err := os.ReadFile(golden)
				if err != nil {
					t.Fatalf("missing golden (run go test -update): %v", err)
				}
				if got != string(want) {
					t.Errorf("mismatch for %s\n--- got ---\n%s\n--- want ---\n%s", golden, got, want)
				}
			})
		}
	}
}

// allowedTags is the Telegram HTML subset the templates may emit.
var allowedTags = map[string]bool{"b": true, "i": true, "u": true, "s": true, "a": true, "code": true, "pre": true,
	"blockquote": true, "tg-spoiler": true}

// checkHTML verifies tags are balanced, allowed and that no raw '<' or '&' leaks.
func checkHTML(t *testing.T, s string) {
	t.Helper()
	var stack []string
	rest := s
	for rest != "" {
		tk := nextToken(rest)
		rest = rest[len(tk.text):]
		switch {
		case tk.isTag:
			if !allowedTags[tk.tag] {
				t.Fatalf("disallowed tag %q in %q", tk.text, s)
			}
			if tk.closing {
				if len(stack) == 0 || stack[len(stack)-1] != tk.tag {
					t.Fatalf("unbalanced %q in %q", tk.text, s)
				}
				stack = stack[:len(stack)-1]
			} else {
				stack = append(stack, tk.tag)
			}
		case tk.text == "<" || tk.text == ">":
			t.Fatalf("raw %q in %q", tk.text, s)
		case tk.text == "&":
			t.Fatalf("raw & in %q", s)
		}
	}
	if len(stack) != 0 {
		t.Fatalf("unclosed %v in %q", stack, s)
	}
}

func TestEscapingMalicious(t *testing.T) {
	r := newRenderer(t)
	m := loadFixture(t, "malicious.json")
	parts, err := r.Message("default", data(m))
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range parts {
		checkHTML(t, p)
		if strings.Contains(p, "javascript:") || strings.Contains(p, "<script") || strings.Contains(p, `href="http://phish"`) {
			t.Fatalf("unsafe content: %s", p)
		}
	}
	d, err := r.Details("default", m.Alerts)
	if err != nil {
		t.Fatal(err)
	}
	checkHTML(t, d)
	kb := NotificationKeyboard(KeyboardOptions{Token: "t", Actions: config.Actions{Buttons: []string{config.ButtonGrafana, config.ButtonRunbook}},
		GrafanaURL: m.Alerts[0].Annotations["grafana_url"], RunbookURL: m.CommonAnnotations["runbook_url"]})
	if kb != nil {
		t.Fatalf("javascript: URLs must not become buttons: %+v", kb)
	}
}

func TestTruncateHTML(t *testing.T) {
	in := "<b>bold <i>italic &amp; more</i></b> tail"
	for limit := 1; limit < UTF16Len(in)+3; limit++ {
		out := TruncateHTML(in, limit)
		if UTF16Len(out) > limit && UTF16Len(in) > limit {
			t.Fatalf("limit %d: %q is %d long", limit, out, UTF16Len(out))
		}
		checkHTML(t, out)
	}
	if TruncateHTML(in, 1000) != in {
		t.Fatal("short input must be unchanged")
	}
	emoji := strings.Repeat("🔥", 10) // 2 UTF-16 units each
	if out := TruncateHTML(emoji, 9); UTF16Len(out) > 9 {
		t.Fatalf("utf16: %q", out)
	}
}

func TestSplitOnAlertBoundaries(t *testing.T) {
	chunk := func(i int) string { return fmt.Sprintf("<b>alert %d</b> %s", i, strings.Repeat("x", 900)) }
	var chunks []string
	for i := 0; i < 12; i++ {
		chunks = append(chunks, chunk(i))
	}
	parts, omitted := Split("<b>header</b>", chunks, "footer", MaxMessageLength, 10)
	if omitted != 0 {
		t.Fatalf("omitted %d", omitted)
	}
	joined := strings.Join(parts, "")
	for i := 0; i < 12; i++ {
		if strings.Count(joined, fmt.Sprintf("<b>alert %d</b>", i)) != 1 {
			t.Fatalf("alert %d split or lost", i)
		}
	}
	for _, p := range parts {
		if UTF16Len(p) > MaxMessageLength {
			t.Fatalf("part too long: %d", UTF16Len(p))
		}
		checkHTML(t, p)
	}
	if !strings.HasPrefix(parts[0], "<b>header</b>") || !strings.HasSuffix(parts[len(parts)-1], "footer") {
		t.Fatal("header/footer placement")
	}
	// Cap on parts.
	parts, omitted = Split("h", chunks, "", MaxMessageLength, 2)
	if len(parts) != 2 || omitted == 0 {
		t.Fatalf("cap: %d parts, %d omitted", len(parts), omitted)
	}
	// One oversized chunk gets truncated.
	parts, _ = Split("", []string{"<code>" + strings.Repeat("y", 10000) + "</code>"}, "", MaxMessageLength, 5)
	if len(parts) != 1 || UTF16Len(parts[0]) > MaxMessageLength {
		t.Fatal("oversized chunk")
	}
	checkHTML(t, parts[0])
}

func TestHugeNotification(t *testing.T) {
	r := newRenderer(t)
	m := loadFixture(t, "firing.json")
	base := m.Alerts[0]
	m.Alerts = nil
	for i := 0; i < 300; i++ {
		a := base
		a.Labels = alertmanager.KV{"alertname": "HighCPU", "instance": fmt.Sprintf("host-%03d", i), "severity": "warning"}
		a.Annotations = alertmanager.KV{"description": strings.Repeat("long text ", 100)}
		a.Fingerprint = fmt.Sprintf("%016d", i)
		m.Alerts = append(m.Alerts, a)
	}
	parts, err := r.Message("default", data(m))
	if err != nil {
		t.Fatal(err)
	}
	if len(parts) != MaxParts {
		t.Fatalf("parts = %d", len(parts))
	}
	for _, p := range parts {
		if UTF16Len(p) > MaxMessageLength {
			t.Fatal("too long")
		}
		checkHTML(t, p)
	}
	if !strings.Contains(parts[len(parts)-1], "more alerts not shown") {
		t.Fatal("missing omitted note")
	}
	for i, p := range parts {
		if !strings.HasPrefix(p, fmt.Sprintf("<i>(%d/%d)</i> ", i+1, len(parts))) {
			t.Fatalf("part %d lacks page marker: %.40q", i, p)
		}
	}
}

func TestCustomTemplateDir(t *testing.T) {
	dir := t.TempDir()
	_ = os.WriteFile(filepath.Join(dir, "x.tmpl"), []byte(`{{ define "default.header" }}CUSTOM {{ .Status }}{{ end }}{{ define "mine.header" }}M{{ end }}{{ define "mine.alert" }}{{ index .Labels "alertname" }}{{ end }}`), 0o600)
	r, err := New(dir, time.UTC, "")
	if err != nil {
		t.Fatal(err)
	}
	parts, _ := r.Message("default", data(loadFixture(t, "firing.json")))
	if !strings.HasPrefix(parts[0], "CUSTOM firing") {
		t.Fatalf("override not applied: %s", parts[0])
	}
	if !r.HasTemplate("mine") || r.HasTemplate("nope") {
		t.Fatal("HasTemplate")
	}
	_ = os.WriteFile(filepath.Join(dir, "bad.tmpl"), []byte(`{{ define "x" }}{{ .Unclosed `), 0o600)
	if _, err := New(dir, time.UTC, ""); err == nil {
		t.Fatal("expected parse error")
	}
}

func TestCallbackData(t *testing.T) {
	d := CallbackData("AbCdEfGhIjKl", OpSilence, "1d2h30m")
	if len(d) > 64 {
		t.Fatalf("too long: %d", len(d))
	}
	tok, op, arg, err := ParseCallbackData(d)
	if err != nil || tok != "AbCdEfGhIjKl" || op != OpSilence || arg != "1d2h30m" {
		t.Fatal(tok, op, arg, err)
	}
	for _, bad := range []string{"", "v2:a:b", "v1::s", "v1:a", "garbage"} {
		if _, _, _, err := ParseCallbackData(bad); err == nil {
			t.Errorf("expected error for %q", bad)
		}
	}
}

func TestKeyboardLayout(t *testing.T) {
	acts := config.Actions{SilenceDurations: []config.Duration{config.Duration(15 * time.Minute), config.Duration(time.Hour),
		config.Duration(4 * time.Hour), config.Duration(24 * time.Hour), config.Duration(48 * time.Hour)},
		Buttons: []string{config.ButtonSilence, config.ButtonCustomSilence, config.ButtonAck, config.ButtonUnsilence,
			config.ButtonDetails, config.ButtonAlertmanager, config.ButtonRunbook}}
	kb := NotificationKeyboard(KeyboardOptions{Token: "tok", Actions: acts, Firing: true, Silenced: true,
		AMURL: "https://am/#/alerts", RunbookURL: "https://rb"})
	if len(kb.InlineKeyboard) != 4 || len(kb.InlineKeyboard[0]) != 4 || len(kb.InlineKeyboard[1]) != 1 {
		t.Fatalf("layout: %+v", kb.InlineKeyboard)
	}
	for _, row := range kb.InlineKeyboard {
		for _, b := range row {
			if len(b.CallbackData) > 64 {
				t.Fatalf("callback data too long: %s", b.CallbackData)
			}
		}
	}
	// Resolved: no action buttons except details and links.
	kb = NotificationKeyboard(KeyboardOptions{Token: "tok", Actions: acts, Firing: false})
	for _, row := range kb.InlineKeyboard {
		for _, b := range row {
			if strings.Contains(b.CallbackData, ":s:") || strings.Contains(b.CallbackData, ":a") {
				t.Fatalf("unexpected button %s", b.Text)
			}
		}
	}
}

func TestStatusBlockAndCompose(t *testing.T) {
	r := newRenderer(t)
	st := r.StatusBlock(State{AckBy: "<evil>", AckAt: time.Date(2026, 11, 30, 10, 0, 0, 0, time.UTC),
		Silences: []SilenceInfo{{ID: "0123456789", Actor: "@op", EndsAt: time.Date(2026, 11, 30, 11, 0, 0, 0, time.UTC)}}})
	if !strings.Contains(st, "&lt;evil&gt;") || !strings.Contains(st, "NOT suppressed") || !strings.Contains(st, "01234567") {
		t.Fatalf("status: %s", st)
	}
	long := strings.Repeat("<b>x</b>", 2000)
	out := Compose(long, st)
	if UTF16Len(out) > MaxMessageLength || !strings.HasSuffix(out, st) {
		t.Fatal("compose")
	}
	checkHTML(t, out)
}

func BenchmarkRender(b *testing.B) {
	r := newRenderer(b)
	d := data(loadFixture(b, "grouped.json"))
	b.ReportAllocs()
	for b.Loop() {
		if _, err := r.Message("default", d); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkSplit(b *testing.B) {
	var chunks []string
	for i := 0; i < 100; i++ {
		chunks = append(chunks, fmt.Sprintf("<b>alert %d</b> <code>%s</code>", i, strings.Repeat("v", 200)))
	}
	b.ReportAllocs()
	for b.Loop() {
		Split("header", chunks, "footer", MaxMessageLength, MaxParts)
	}
}
