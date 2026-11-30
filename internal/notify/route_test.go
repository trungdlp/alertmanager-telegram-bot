package notify

import (
	"testing"
	"time"

	"github.com/trungdlp/alertmanager-telegram-bot/internal/alertmanager"
	"github.com/trungdlp/alertmanager-telegram-bot/internal/config"
)

func TestRoute(t *testing.T) {
	cfg := &config.Config{
		Alertmanagers: []config.Alertmanager{{Name: "p", DefaultDestinations: []string{"ops"}, Routes: []config.Route{
			{Matchers: []string{`severity="critical"`}, Destinations: []string{"oncall"}, Continue: true},
			{Receiver: "db", Matchers: []string{`team=~"db|storage"`}, Destinations: []string{"db", "oncall"}},
			{Matchers: []string{`team="web"`}, Destinations: []string{"web"}},
		}}},
		Destinations: []config.Destination{{Name: "ops", ChatID: 1}, {Name: "oncall", ChatID: 2}, {Name: "db", ChatID: 3}, {Name: "web", ChatID: 4}},
	}
	b := true
	cfg.SilencePolicy.ConfirmGroup = &b
	if err := cfg.Validate(); err == nil {
		t.Log("validate ran") // populates destination index; admin error expected
	}
	names := func(wm *alertmanager.WebhookMessage) []string {
		var out []string
		for _, d := range Route(cfg, "p", wm) {
			out = append(out, d.Name)
		}
		return out
	}
	cases := []struct {
		recv   string
		labels alertmanager.KV
		want   []string
	}{
		{"x", alertmanager.KV{"severity": "warning"}, []string{"ops"}},
		{"x", alertmanager.KV{"severity": "critical", "team": "web"}, []string{"oncall", "web"}},
		{"db", alertmanager.KV{"severity": "critical", "team": "db"}, []string{"oncall", "db"}},
		{"other", alertmanager.KV{"team": "db"}, []string{"ops"}},
	}
	for _, c := range cases {
		got := names(&alertmanager.WebhookMessage{Receiver: c.recv, CommonLabels: c.labels})
		if len(got) != len(c.want) {
			t.Fatalf("%v: got %v want %v", c.labels, got, c.want)
		}
		for i := range got {
			if got[i] != c.want[i] {
				t.Fatalf("%v: got %v want %v", c.labels, got, c.want)
			}
		}
	}
	if Route(cfg, "unknown", &alertmanager.WebhookMessage{}) != nil {
		t.Fatal("unknown instance")
	}
}

func TestDedupKey(t *testing.T) {
	t0 := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	mk := func(status string, fps ...string) *alertmanager.WebhookMessage {
		wm := &alertmanager.WebhookMessage{Receiver: "r", GroupKey: "g", Status: status}
		for _, f := range fps {
			wm.Alerts = append(wm.Alerts, alertmanager.Alert{Fingerprint: f, Status: status, StartsAt: t0})
		}
		return wm
	}
	a := DedupKey("i", "d", mk("firing", "1", "2"))
	if a != DedupKey("i", "d", mk("firing", "2", "1")) {
		t.Fatal("order must not matter")
	}
	if a == DedupKey("i", "d", mk("resolved", "1", "2")) || a == DedupKey("i", "d2", mk("firing", "1", "2")) ||
		a == DedupKey("i", "d", mk("firing", "1")) {
		t.Fatal("must differ")
	}
}

func TestNewToken(t *testing.T) {
	seen := map[string]bool{}
	for i := 0; i < 1000; i++ {
		tok := NewToken()
		if len(tok) != 12 || seen[tok] {
			t.Fatalf("bad token %q", tok)
		}
		seen[tok] = true
	}
}
