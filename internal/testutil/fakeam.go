// Package testutil provides in-memory fakes of the Telegram Bot API and the
// Alertmanager API v2 for tests.
package testutil

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/trungdlp/alertmanager-telegram-bot/internal/alertmanager"
)

// FakeAM is an in-memory Alertmanager API v2 honoring silence semantics.
type FakeAM struct {
	Server *httptest.Server

	mu       sync.Mutex
	silences map[string]*alertmanager.Silence
	expired  map[string]bool
	Alerts   []alertmanager.GettableAlert
	Now      func() time.Time
	// FailWith makes every request fail with this status when non-zero.
	FailWith int
	Posts    int
	// RequireBearer, when set, rejects requests without this bearer token.
	RequireBearer string
	Calls         []string
}

// NewFakeAM starts a fake Alertmanager.
func NewFakeAM() *FakeAM {
	f := &FakeAM{silences: map[string]*alertmanager.Silence{}, expired: map[string]bool{}, Now: time.Now}
	f.Server = httptest.NewServer(http.HandlerFunc(f.serve))
	return f
}

// Close stops the server.
func (f *FakeAM) Close() { f.Server.Close() }

func newID() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	h := hex.EncodeToString(b)
	return h[:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:]
}

func (f *FakeAM) state(s *alertmanager.Silence) string {
	now := f.Now()
	switch {
	case f.expired[s.ID] || !s.EndsAt.After(now):
		return alertmanager.SilenceExpired
	case s.StartsAt.After(now):
		return alertmanager.SilencePending
	default:
		return alertmanager.SilenceActive
	}
}

func (f *FakeAM) view(s *alertmanager.Silence) alertmanager.Silence {
	c := *s
	c.Status = &alertmanager.SilenceStatus{State: f.state(s)}
	return c
}

// Silences returns all silences with their computed state.
func (f *FakeAM) Silences() []alertmanager.Silence {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []alertmanager.Silence
	for _, s := range f.silences {
		out = append(out, f.view(s))
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

// Active returns active silences.
func (f *FakeAM) Active() []alertmanager.Silence {
	var out []alertmanager.Silence
	for _, s := range f.Silences() {
		if s.State() == alertmanager.SilenceActive {
			out = append(out, s)
		}
	}
	return out
}

// AddSilence inserts a silence directly and returns its ID.
func (f *FakeAM) AddSilence(s alertmanager.Silence) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	if s.ID == "" {
		s.ID = newID()
	}
	f.silences[s.ID] = &s
	return s.ID
}

// ExpireExternally expires a silence as if done in the Alertmanager UI.
func (f *FakeAM) ExpireExternally(id string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.expired[id] = true
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func (f *FakeAM) serve(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.Calls = append(f.Calls, r.Method+" "+r.URL.Path)
	if f.RequireBearer != "" && r.Header.Get("Authorization") != "Bearer "+f.RequireBearer {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	if f.FailWith != 0 {
		http.Error(w, "injected failure", f.FailWith)
		return
	}
	switch {
	case r.Method == http.MethodGet && r.URL.Path == "/api/v2/silences":
		out := []alertmanager.Silence{}
		for _, s := range f.silences {
			out = append(out, f.view(s))
		}
		writeJSON(w, 200, out)
	case r.Method == http.MethodPost && r.URL.Path == "/api/v2/silences":
		var s alertmanager.Silence
		if err := json.NewDecoder(r.Body).Decode(&s); err != nil {
			http.Error(w, err.Error(), 400)
			return
		}
		if len(s.Matchers) == 0 {
			http.Error(w, "silence must have at least one matcher", 400)
			return
		}
		if !s.EndsAt.After(s.StartsAt) {
			http.Error(w, "end time must not be before start time", 400)
			return
		}
		f.Posts++
		if s.ID != "" {
			old, ok := f.silences[s.ID]
			if !ok {
				http.Error(w, "silence not found", 404)
				return
			}
			if f.state(old) != alertmanager.SilenceExpired && old.Matchers.SameSet(s.Matchers) {
				old.EndsAt = s.EndsAt
				old.Comment = s.Comment
				writeJSON(w, 200, map[string]string{"silenceID": old.ID})
				return
			}
			f.expired[old.ID] = true
		}
		s.ID = newID()
		s.UpdatedAt = f.Now()
		f.silences[s.ID] = &s
		writeJSON(w, 200, map[string]string{"silenceID": s.ID})
	case strings.HasPrefix(r.URL.Path, "/api/v2/silence/"):
		id := strings.TrimPrefix(r.URL.Path, "/api/v2/silence/")
		s, ok := f.silences[id]
		if !ok {
			http.Error(w, "silence not found", 404)
			return
		}
		if r.Method == http.MethodDelete {
			if f.state(s) == alertmanager.SilenceExpired {
				http.Error(w, "silence "+id+" already expired", 500)
				return
			}
			f.expired[id] = true
			w.WriteHeader(200)
			return
		}
		writeJSON(w, 200, f.view(s))
	case r.Method == http.MethodGet && r.URL.Path == "/api/v2/alerts":
		out := f.Alerts
		if out == nil {
			out = []alertmanager.GettableAlert{}
		}
		writeJSON(w, 200, out)
	case r.Method == http.MethodGet && r.URL.Path == "/api/v2/status":
		writeJSON(w, 200, map[string]any{
			"cluster":     map[string]any{"status": "ready", "peers": []any{}},
			"versionInfo": map[string]any{"version": "0.28.0", "revision": "x"},
			"uptime":      f.Now().Add(-time.Hour),
		})
	default:
		http.NotFound(w, r)
	}
}
