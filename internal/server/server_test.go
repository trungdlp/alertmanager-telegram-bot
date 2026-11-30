package server

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/trungdlp/alertmanager-telegram-bot/internal/config"
	"github.com/trungdlp/alertmanager-telegram-bot/internal/metrics"
	"github.com/trungdlp/alertmanager-telegram-bot/internal/notify"
)

type fakeQueue struct {
	err  error
	jobs []notify.Job
}

func (f *fakeQueue) Enqueue(j notify.Job) error {
	if f.err != nil {
		return f.err
	}
	f.jobs = append(f.jobs, j)
	return nil
}

type fakePinger struct{ err error }

func (f fakePinger) Ping(context.Context) error { return f.err }

const payload = `{"version":"4","groupKey":"g","status":"firing","receiver":"r","alerts":[{"status":"firing","labels":{"alertname":"A"},"fingerprint":"f"}]}`

func newServer(q *fakeQueue, ready bool, mutate func(*config.Config)) (*Server, http.Handler) {
	cfg := &config.Config{
		Server:        config.Server{MaxBodyBytes: 1 << 20},
		Alertmanagers: []config.Alertmanager{{Name: "a"}, {Name: "b", WebhookAuth: &config.WebhookAuth{BasicAuth: &config.BasicAuth{Username: "u", Password: "p"}}}},
		Metrics:       config.Metrics{Path: "/metrics"},
	}
	cfg.Server.WebhookAuth.BearerToken = "tok"
	if mutate != nil {
		mutate(cfg)
	}
	s := &Server{Cfg: cfg, Queue: q, Store: fakePinger{}, Metrics: metrics.New(), Log: slog.New(slog.NewTextHandler(io.Discard, nil)),
		TelegramReady: func() bool { return ready }}
	h := s.Handler()
	return s, h
}

func do(h http.Handler, method, path, body string, hdr map[string]string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	return rr
}

func TestWebhookAuthPerInstance(t *testing.T) {
	q := &fakeQueue{}
	_, h := newServer(q, true, nil)
	bearer := map[string]string{"Authorization": "Bearer tok"}
	if rr := do(h, "POST", "/webhook/a", payload, bearer); rr.Code != 202 {
		t.Fatalf("bearer: %d", rr.Code)
	}
	if rr := do(h, "POST", "/webhook/b", payload, bearer); rr.Code != 401 {
		t.Fatalf("instance override must replace global auth: %d", rr.Code)
	}
	req := httptest.NewRequest("POST", "/webhook/b", strings.NewReader(payload))
	req.SetBasicAuth("u", "p")
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	if rr.Code != 202 || len(q.jobs) != 2 || q.jobs[1].Instance != "b" {
		t.Fatalf("basic: %d %+v", rr.Code, q.jobs)
	}
	if rr := do(h, "POST", "/webhook", payload, bearer); rr.Code != 404 {
		t.Fatalf("ambiguous default: %d", rr.Code)
	}
	if rr := do(h, "GET", "/webhook/a", "", bearer); rr.Code != 405 {
		t.Fatalf("method: %d", rr.Code)
	}
}

func TestQueueFull(t *testing.T) {
	_, h := newServer(&fakeQueue{err: notify.ErrQueueFull}, true, nil)
	rr := do(h, "POST", "/webhook/a", payload, map[string]string{"Authorization": "Bearer tok"})
	if rr.Code != 503 || rr.Header().Get("Retry-After") == "" {
		t.Fatalf("got %d", rr.Code)
	}
}

func TestReadiness(t *testing.T) {
	_, h := newServer(&fakeQueue{}, false, nil)
	if rr := do(h, "GET", "/readyz", "", nil); rr.Code != 503 {
		t.Fatalf("not ready: %d", rr.Code)
	}
	s, _ := newServer(&fakeQueue{}, true, nil)
	s.Store = fakePinger{err: errors.New("down")}
	if rr := do(s.Handler(), "GET", "/readyz", "", nil); rr.Code != 503 {
		t.Fatalf("store down: %d", rr.Code)
	}
	s.Store = fakePinger{}
	if rr := do(s.Handler(), "GET", "/readyz", "", nil); rr.Code != 200 {
		t.Fatalf("ready: %d", rr.Code)
	}
	if rr := do(s.Handler(), "GET", "/metrics", "", nil); rr.Code != 200 || !strings.Contains(rr.Body.String(), "amtg_build_info") {
		t.Fatalf("metrics: %d", rr.Code)
	}
}

func TestMetricsDisabled(t *testing.T) {
	f := false
	_, h := newServer(&fakeQueue{}, true, func(c *config.Config) { c.Metrics.Enabled = &f })
	if rr := do(h, "GET", "/metrics", "", nil); rr.Code != 404 {
		t.Fatalf("got %d", rr.Code)
	}
}

func TestTelegramWebhookSecret(t *testing.T) {
	var hit bool
	s, _ := newServer(&fakeQueue{}, true, func(c *config.Config) { c.Telegram.Webhook.SecretToken = "shh" })
	s.TelegramWebhook = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { hit = true })
	h := s.Handler()
	if rr := do(h, "POST", TelegramWebhookPath, "{}", nil); rr.Code != 401 || hit {
		t.Fatalf("missing secret: %d", rr.Code)
	}
	if rr := do(h, "POST", TelegramWebhookPath, "{}", map[string]string{"X-Telegram-Bot-Api-Secret-Token": "nope"}); rr.Code != 401 || hit {
		t.Fatal("wrong secret")
	}
	do(h, "POST", TelegramWebhookPath, "{}", map[string]string{"X-Telegram-Bot-Api-Secret-Token": "shh"})
	if !hit {
		t.Fatal("valid secret not forwarded")
	}
}

func TestMinimalPayloadAndDisabledAuth(t *testing.T) {
	q := &fakeQueue{}
	_, h := newServer(q, true, func(c *config.Config) {
		c.Alertmanagers = append(c.Alertmanagers, config.Alertmanager{Name: "scripts", WebhookAuth: &config.WebhookAuth{Disabled: true}})
	})
	// Shape posted by in-cluster scripts: no groupKey, fingerprints or per-alert status.
	body := `{"status":"firing","commonLabels":{"alertname":"X","instance":"svc"},"alerts":[{"labels":{"severity":"warning"},"annotations":{"summary":"a"}},{"labels":{"severity":"warning"},"annotations":{"summary":"b"}}]}`
	if rr := do(h, "POST", "/webhook/scripts", body, nil); rr.Code != 202 {
		t.Fatalf("got %d: %s", rr.Code, rr.Body)
	}
	if rr := do(h, "POST", "/webhook/a", body, nil); rr.Code != 401 {
		t.Fatalf("other instances keep auth: %d", rr.Code)
	}
	m := q.jobs[0].Msg
	if m.GroupKey == "" || m.Alerts[0].Status != "firing" || m.Alerts[0].Labels["alertname"] != "X" ||
		m.Alerts[0].Fingerprint == "" || m.Alerts[0].Fingerprint == m.Alerts[1].Fingerprint {
		t.Fatalf("not normalized: %+v", m)
	}
}

func TestPayloadValidation(t *testing.T) {
	_, h := newServer(&fakeQueue{}, true, nil)
	auth := map[string]string{"Authorization": "Bearer tok"}
	for _, body := range []string{
		`{"status":"weird","groupKey":"g","alerts":[{"status":"firing","fingerprint":"f"}]}`,
		`{"status":"firing","groupKey":"g","alerts":[]}`,
	} {
		if rr := do(h, "POST", "/webhook/a", body, auth); rr.Code != 400 {
			t.Errorf("%s: %d", body, rr.Code)
		}
	}
}
