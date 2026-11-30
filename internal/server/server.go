// Package server exposes the HTTP endpoints: Alertmanager webhooks, the
// optional Telegram webhook, health, readiness and metrics.
package server

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/prometheus/client_golang/prometheus/promhttp"

	"github.com/trungdlp/alertmanager-telegram-bot/internal/alertmanager"
	"github.com/trungdlp/alertmanager-telegram-bot/internal/config"
	"github.com/trungdlp/alertmanager-telegram-bot/internal/metrics"
	"github.com/trungdlp/alertmanager-telegram-bot/internal/notify"
)

// Enqueuer accepts notifications.
type Enqueuer interface {
	Enqueue(notify.Job) error
}

// Pinger checks a dependency.
type Pinger interface {
	Ping(ctx context.Context) error
}

// TelegramWebhookPath is where Telegram delivers updates in webhook mode.
const TelegramWebhookPath = "/telegram/webhook"

// Server holds HTTP handler dependencies.
type Server struct {
	Cfg             *config.Config
	Queue           Enqueuer
	Store           Pinger
	Metrics         *metrics.Metrics
	Log             *slog.Logger
	TelegramReady   func() bool
	TelegramWebhook http.Handler // nil in polling mode
}

// Handler builds the HTTP mux.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /webhook", s.handleWebhook)
	mux.HandleFunc("POST /webhook/{instance}", s.handleWebhook)
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("ok\n"))
	})
	mux.HandleFunc("GET /readyz", s.handleReady)
	if s.Cfg.Metrics.IsEnabled() {
		mux.Handle("GET "+s.Cfg.Metrics.Path, promhttp.HandlerFor(s.Metrics.Registry, promhttp.HandlerOpts{}))
	}
	if s.TelegramWebhook != nil {
		mux.HandleFunc("POST "+TelegramWebhookPath, s.handleTelegram)
	}
	return securityHeaders(mux)
}

func securityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Cache-Control", "no-store")
		next.ServeHTTP(w, r)
	})
}

// NewHTTPServer returns an http.Server with configured timeouts.
func (s *Server) NewHTTPServer() *http.Server {
	return &http.Server{
		Addr:              s.Cfg.Server.ListenAddress,
		Handler:           s.Handler(),
		ReadTimeout:       s.Cfg.Server.ReadTimeout.D(),
		ReadHeaderTimeout: 5 * time.Second,
		WriteTimeout:      s.Cfg.Server.WriteTimeout.D(),
		IdleTimeout:       s.Cfg.Server.IdleTimeout.D(),
		MaxHeaderBytes:    64 << 10,
	}
}

func httpError(w http.ResponseWriter, code int, msg string) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.WriteHeader(code)
	_, _ = fmt.Fprintln(w, msg)
}

func (s *Server) resolveInstance(name string) (string, bool) {
	if name != "" {
		_, ok := s.Cfg.Instance(name)
		return name, ok
	}
	if len(s.Cfg.Alertmanagers) == 1 {
		return s.Cfg.Alertmanagers[0].Name, true
	}
	if _, ok := s.Cfg.Instance(config.DefaultInstanceName); ok {
		return config.DefaultInstanceName, true
	}
	return "", false
}

func secureEqual(a, b string) bool {
	return subtle.ConstantTimeCompare([]byte(a), []byte(b)) == 1
}

// Authorized checks webhook credentials in constant time.
func Authorized(r *http.Request, wa config.WebhookAuth) bool {
	if !wa.Configured() {
		return true
	}
	if wa.BearerToken != "" {
		h := r.Header.Get("Authorization")
		if tok, ok := strings.CutPrefix(h, "Bearer "); ok && secureEqual(tok, wa.BearerToken.Value()) {
			return true
		}
	}
	if wa.BasicAuth != nil && wa.BasicAuth.Username != "" {
		u, p, ok := r.BasicAuth()
		// Evaluate both comparisons to avoid leaking which one failed.
		uok := secureEqual(u, wa.BasicAuth.Username)
		pok := secureEqual(p, wa.BasicAuth.Password.Value())
		if ok && uok && pok {
			return true
		}
	}
	return false
}

func (s *Server) handleWebhook(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	inst, found := s.resolveInstance(r.PathValue("instance"))
	label := inst
	if !found {
		label = "unknown"
	}
	status := "accepted"
	defer func() {
		s.Metrics.WebhooksReceived.WithLabelValues(label, status).Inc()
		s.Metrics.WebhookDuration.WithLabelValues(label).Observe(time.Since(start).Seconds())
	}()
	if !found {
		status = "unknown_instance"
		httpError(w, http.StatusNotFound, "unknown alertmanager instance; use /webhook/<name>")
		return
	}
	if !Authorized(r, s.Cfg.EffectiveWebhookAuth(inst)) {
		status = "unauthorized"
		w.Header().Set("WWW-Authenticate", `Bearer realm="alertmanager-telegram-bot"`)
		httpError(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, int64(s.Cfg.Server.MaxBodyBytes))
	var msg alertmanager.WebhookMessage
	dec := json.NewDecoder(r.Body)
	if err := dec.Decode(&msg); err != nil {
		var mbe *http.MaxBytesError
		if errors.As(err, &mbe) {
			status = "too_large"
			httpError(w, http.StatusRequestEntityTooLarge, "payload too large")
			return
		}
		status = "bad_request"
		httpError(w, http.StatusBadRequest, "invalid JSON payload")
		return
	}
	msg.Normalize()
	if err := validate(&msg); err != nil {
		status = "bad_request"
		httpError(w, http.StatusBadRequest, err.Error())
		return
	}
	job := notify.Job{Instance: inst, Msg: &msg}
	var done chan error
	if s.Cfg.Notifications.SyncDelivery {
		done = make(chan error, 1)
		job.Done = done
	}
	if err := s.Queue.Enqueue(job); err != nil {
		status = "rejected"
		s.Log.Warn("webhook rejected", "instance", inst, "err", err)
		w.Header().Set("Retry-After", "10")
		httpError(w, http.StatusServiceUnavailable, err.Error())
		return
	}
	if done == nil {
		w.WriteHeader(http.StatusAccepted)
		return
	}
	timer := time.NewTimer(s.Cfg.Notifications.SyncTimeout.D())
	defer timer.Stop()
	select {
	case err := <-done:
		if err != nil {
			status = "delivery_failed"
			httpError(w, http.StatusBadGateway, "delivery failed")
			return
		}
		status = "delivered"
		w.WriteHeader(http.StatusOK)
	case <-timer.C:
		// Delivery continues in the background; a retry is deduplicated.
		status = "delivery_timeout"
		httpError(w, http.StatusGatewayTimeout, "delivery still in progress")
	case <-r.Context().Done():
		status = "client_gone"
	}
}

func validate(m *alertmanager.WebhookMessage) error {
	if m.Status != alertmanager.StatusFiring && m.Status != alertmanager.StatusResolved {
		return fmt.Errorf("invalid status %q", m.Status)
	}
	if len(m.Alerts) == 0 {
		return errors.New("no alerts in payload")
	}
	if m.GroupKey == "" {
		return errors.New("missing groupKey")
	}
	for i, a := range m.Alerts {
		if a.Status != alertmanager.StatusFiring && a.Status != alertmanager.StatusResolved {
			return fmt.Errorf("alert %d: invalid status %q", i, a.Status)
		}
		if a.Fingerprint == "" {
			return fmt.Errorf("alert %d: missing fingerprint", i)
		}
	}
	return nil
}

func (s *Server) handleReady(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
	defer cancel()
	if err := s.Store.Ping(ctx); err != nil {
		httpError(w, http.StatusServiceUnavailable, "storage not ready")
		return
	}
	if s.TelegramReady != nil && !s.TelegramReady() {
		httpError(w, http.StatusServiceUnavailable, "telegram not ready")
		return
	}
	_, _ = w.Write([]byte("ready\n"))
}

func (s *Server) handleTelegram(w http.ResponseWriter, r *http.Request) {
	secret := s.Cfg.Telegram.Webhook.SecretToken.Value()
	if secret == "" || !secureEqual(r.Header.Get("X-Telegram-Bot-Api-Secret-Token"), secret) {
		httpError(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, int64(s.Cfg.Server.MaxBodyBytes))
	s.TelegramWebhook.ServeHTTP(w, r)
}
