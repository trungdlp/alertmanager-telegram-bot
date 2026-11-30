// Package integration runs the bot end to end against a fake Telegram Bot API
// and a fake Alertmanager.
package integration

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	tgbot "github.com/go-telegram/bot"

	"github.com/trungdlp/alertmanager-telegram-bot/internal/alertmanager"
	"github.com/trungdlp/alertmanager-telegram-bot/internal/auth"
	"github.com/trungdlp/alertmanager-telegram-bot/internal/bot"
	"github.com/trungdlp/alertmanager-telegram-bot/internal/config"
	"github.com/trungdlp/alertmanager-telegram-bot/internal/metrics"
	"github.com/trungdlp/alertmanager-telegram-bot/internal/notify"
	"github.com/trungdlp/alertmanager-telegram-bot/internal/render"
	"github.com/trungdlp/alertmanager-telegram-bot/internal/retry"
	"github.com/trungdlp/alertmanager-telegram-bot/internal/server"
	"github.com/trungdlp/alertmanager-telegram-bot/internal/silence"
	"github.com/trungdlp/alertmanager-telegram-bot/internal/store"
	"github.com/trungdlp/alertmanager-telegram-bot/internal/telegram"
	"github.com/trungdlp/alertmanager-telegram-bot/internal/testutil"
)

const (
	chatOps    = int64(-1001)
	chatOther  = int64(-2002)
	userAdmin  = int64(1)
	userOp     = int64(2)
	userViewer = int64(3)
	userNobody = int64(4)
	hookToken  = "hook-secret"
)

type env struct {
	t       *testing.T
	cfg     *config.Config
	tg      *testutil.FakeTelegram
	am      *testutil.FakeAM
	st      *store.Store
	disp    *notify.Dispatcher
	handler *bot.Handler
	http    *httptest.Server
	cbSeq   atomic.Int64
	logs    *bytes.Buffer
}

// newEnv builds the application like main does, with fakes. mutate may adjust the config
// before validation.
func newEnv(t *testing.T, mutate func(*config.Config)) *env {
	t.Helper()
	tg := testutil.NewFakeTelegram()
	am := testutil.NewFakeAM()
	t.Cleanup(tg.Close)
	t.Cleanup(am.Close)

	users := `"1": admin, "2": operator, "3": viewer`
	for i := 100; i < 140; i++ {
		users += `, "` + itoa(int64(i)) + `": operator`
	}
	yaml := `
telegram: {token: "` + tg.Token + `", api_url: "` + tg.Server.URL + `", retry: {max_attempts: 3, initial_backoff: 10ms, max_backoff: 50ms},
  rate_limit: {global_per_second: 1000, per_chat_per_second: 1000, per_group_per_minute: 60000}}
server: {webhook_auth: {bearer_token: ` + hookToken + `}, max_body_bytes: 256KiB}
alertmanagers:
  - name: prod
    url: ` + am.Server.URL + `
    external_url: https://am.example.com
    default_destinations: [ops]
destinations:
  - {name: ops, chat_id: -1001}
storage: {path: ` + filepath.Join(t.TempDir(), "state.db") + `}
notifications: {workers: 2, queue_size: 100}
callbacks: {user_rate_per_minute: 600}
logging: {level: debug}
rbac: {users: {` + users + `}}
`
	p := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(p, []byte(yaml), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(p)
	if err != nil {
		t.Fatal(err)
	}
	if mutate != nil {
		mutate(cfg)
		if err := cfg.Validate(); err != nil {
			t.Fatal(err)
		}
	}

	logs := &bytes.Buffer{}
	log := slog.New(slog.NewJSONHandler(&syncWriter{w: logs}, &slog.HandlerOptions{Level: slog.LevelDebug}))
	st, err := store.Open(cfg.Storage.Path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	renderer, err := render.New("", time.UTC, cfg.Templates.TimeFormat)
	if err != nil {
		t.Fatal(err)
	}
	m := metrics.New()
	b, err := tgbot.New(tg.Token, tgbot.WithServerURL(tg.Server.URL), tgbot.WithSkipGetMe())
	if err != nil {
		t.Fatal(err)
	}
	sender := telegram.NewSender(b, telegram.Limits{GlobalPerSecond: 1000, PerChatPerSecond: 1000, PerGroupPerMinute: 60000},
		retry.Policy{MaxAttempts: 3, InitialBackoff: 10 * time.Millisecond, MaxBackoff: 50 * time.Millisecond}, log, m)
	sender.OnMigrate = func(from, to int64) { _ = st.MigrateChat(context.Background(), from, to) }
	clients := map[string]silence.AMClient{}
	for _, inst := range cfg.Alertmanagers {
		c, err := alertmanager.NewClient(alertmanager.ClientOptions{URL: inst.URL})
		if err != nil {
			t.Fatal(err)
		}
		clients[inst.Name] = c
	}
	pres := &notify.Presenter{Cfg: cfg, Renderer: renderer, Store: st, Sender: sender, Log: log}
	disp := notify.NewDispatcher(pres, m)
	svc := silence.New(cfg, clients, st, m, log, log.With("logger", "audit"))
	h := bot.New(bot.Deps{Config: cfg, RBAC: auth.New(cfg), Silences: svc, Dispatcher: disp, Store: st, Sender: sender, Metrics: m, Log: log})
	h.SetUsername("am_test_bot")
	ctx, cancel := context.WithCancel(context.Background())
	disp.Start(ctx)
	t.Cleanup(func() {
		sctx, c := context.WithTimeout(context.Background(), 5*time.Second)
		defer c()
		_ = disp.Stop(sctx)
		cancel()
	})
	srv := &server.Server{Cfg: cfg, Queue: disp, Store: st, Metrics: m, Log: log, TelegramReady: func() bool { return true }}
	hs := httptest.NewServer(srv.Handler())
	t.Cleanup(hs.Close)
	return &env{t: t, cfg: cfg, tg: tg, am: am, st: st, disp: disp, handler: h, http: hs, logs: logs}
}

type syncWriter struct {
	mu sync.Mutex
	w  io.Writer
}

func (s *syncWriter) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.w.Write(p)
}

func itoa(i int64) string { return strconv.FormatInt(i, 10) }

func fixture(t *testing.T, name string) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("..", "..", "testdata", name))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// post sends a webhook and returns the status code.
func (e *env) post(path string, body []byte, token string) int {
	e.t.Helper()
	req, _ := http.NewRequest(http.MethodPost, e.http.URL+path, bytes.NewReader(body))
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		e.t.Fatal(err)
	}
	_ = resp.Body.Close()
	return resp.StatusCode
}

// press simulates a user pressing a callback button and returns the callback answer.
func (e *env) press(user, chat int64, messageID int, data string) testutil.TGCall {
	e.t.Helper()
	id := "cb" + itoa(e.cbSeq.Add(1))
	before := len(e.tg.Calls("answerCallbackQuery"))
	e.handler.Handle(context.Background(), testutil.CallbackUpdate(id, user, chat, messageID, data))
	answers := e.tg.Calls("answerCallbackQuery")
	if len(answers) <= before {
		return testutil.TGCall{}
	}
	return answers[len(answers)-1]
}

// say simulates a user sending a text message.
func (e *env) say(user, chat int64, text string, replyTo int) {
	e.handler.Handle(context.Background(), testutil.TextUpdate(user, chat, int(e.cbSeq.Add(1))+5000, text, replyTo))
}

// button finds a button whose text contains label in the call's inline keyboard.
func button(t *testing.T, c testutil.TGCall, label string) string {
	t.Helper()
	kb := c.Keyboard()
	if kb == nil {
		t.Fatalf("no keyboard in %s call: %v", c.Method, c.Params)
	}
	for _, row := range kb.InlineKeyboard {
		for _, b := range row {
			if strings.Contains(b.Text, label) {
				if b.CallbackData != "" {
					return b.CallbackData
				}
				return b.URL
			}
		}
	}
	t.Fatalf("button %q not found in %+v", label, kb.InlineKeyboard)
	return ""
}

func hasButton(c testutil.TGCall, label string) bool {
	kb := c.Keyboard()
	if kb == nil {
		return false
	}
	for _, row := range kb.InlineKeyboard {
		for _, b := range row {
			if strings.Contains(b.Text, label) {
				return true
			}
		}
	}
	return false
}

// deliver posts a fixture and waits for n new sendMessage calls.
func (e *env) deliver(name string, n int) []testutil.TGCall {
	e.t.Helper()
	before := len(e.tg.Calls("sendMessage"))
	if code := e.post("/webhook/prod", fixture(e.t, name), hookToken); code != http.StatusAccepted {
		e.t.Fatalf("webhook status %d", code)
	}
	calls := e.tg.WaitFor("sendMessage", before+n, 5*time.Second)
	if len(calls) < before+n {
		e.t.Fatalf("expected %d new messages, got %d; logs:\n%s", n, len(calls)-before, e.logs.String())
	}
	// The token row is written right after Telegram returns; wait for it like a real
	// user would (they cannot press a button before the message reaches them).
	for _, c := range calls[before:] {
		e.waitToken(c)
	}
	return calls[before:]
}

func (e *env) waitToken(c testutil.TGCall) {
	kb := c.Keyboard()
	if kb == nil {
		return
	}
	for _, row := range kb.InlineKeyboard {
		for _, b := range row {
			if b.CallbackData == "" {
				continue
			}
			tok, _, _, err := render.ParseCallbackData(b.CallbackData)
			if err != nil {
				continue
			}
			deadline := time.Now().Add(2 * time.Second)
			for time.Now().Before(deadline) {
				if _, err := e.st.GetToken(context.Background(), tok); err == nil {
					return
				}
				time.Sleep(2 * time.Millisecond)
			}
			e.t.Fatalf("token %s never stored", tok)
		}
	}
}

func lastEdit(e *env) testutil.TGCall {
	e.t.Helper()
	edits := e.tg.Calls("editMessageText")
	if len(edits) == 0 {
		e.t.Fatal("no edits")
	}
	return edits[len(edits)-1]
}
