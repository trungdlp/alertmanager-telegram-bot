package main

import (
	"bytes"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/trungdlp/alertmanager-telegram-bot/internal/testutil"
)

type lockedBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

// TestSmoke runs the real binary wiring against fake Telegram and Alertmanager servers.
func TestSmoke(t *testing.T) {
	if testing.Short() {
		t.Skip("smoke test")
	}
	tg := testutil.NewFakeTelegram()
	defer tg.Close()
	am := testutil.NewFakeAM()
	defer am.Close()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := l.Addr().String()
	_ = l.Close()

	dir := t.TempDir()
	cfg := filepath.Join(dir, "c.yaml")
	_ = os.WriteFile(cfg, []byte(`
server: {listen_address: "`+addr+`", webhook_auth: {bearer_token: hook}}
telegram: {token: "`+tg.Token+`", api_url: "`+tg.Server.URL+`"}
alertmanagers: [{name: prod, url: "`+am.Server.URL+`", external_url: "https://am.example.com", default_destinations: [ops]}]
destinations: [{name: ops, chat_id: -100}]
rbac: {users: {"1": admin}}
storage: {path: "`+filepath.Join(dir, "state.db")+`"}
logging: {format: text, level: debug}
`), 0o600)

	logs := &lockedBuffer{}
	done := make(chan error, 1)
	go func() { done <- run([]string{"-config", cfg}, io.Discard, logs) }()

	base := "http://" + addr
	deadline := time.Now().Add(10 * time.Second)
	for {
		resp, err := http.Get(base + "/readyz")
		if err == nil {
			_ = resp.Body.Close()
			if resp.StatusCode == 200 {
				break
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("never ready; logs:\n%s", logs.String())
		}
		time.Sleep(50 * time.Millisecond)
	}
	for _, m := range []string{"getMe", "setMyCommands", "deleteWebhook"} {
		if len(tg.Calls(m)) == 0 {
			t.Errorf("%s not called", m)
		}
	}
	body, _ := os.ReadFile(filepath.Join("..", "..", "testdata", "firing.json"))
	req, _ := http.NewRequest("POST", base+"/webhook/prod", bytes.NewReader(body))
	req.Header.Set("Authorization", "Bearer hook")
	resp, err := http.DefaultClient.Do(req)
	if err != nil || resp.StatusCode != 202 {
		t.Fatalf("webhook: %v %v", resp, err)
	}
	_ = resp.Body.Close()
	if calls := tg.WaitFor("sendMessage", 1, 5*time.Second); len(calls) != 1 {
		t.Fatalf("no message delivered; logs:\n%s", logs.String())
	}

	if err := syscall.Kill(os.Getpid(), syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("did not shut down")
	}
	out := logs.String()
	if strings.Contains(out, tg.Token) || strings.Contains(out, "TEST-TOKEN") {
		t.Fatal("bot token leaked into logs")
	}
	if !strings.Contains(out, "stopped") {
		t.Fatalf("no clean shutdown:\n%s", out)
	}
	if strings.Contains(out, "webhook endpoint has no authentication") {
		t.Fatal("configured bearer auth must not warn")
	}
}

// TestBadTokenExits verifies a permanently rejected token stops the process.
func TestBadTokenExits(t *testing.T) {
	tg := testutil.NewFakeTelegram()
	defer tg.Close()
	tg.Fail("getMe", testutil.TGResponse{Code: 401, Description: "Unauthorized"})
	dir := t.TempDir()
	cfg := filepath.Join(dir, "c.yaml")
	_ = os.WriteFile(cfg, []byte(`
server: {listen_address: "127.0.0.1:0"}
telegram: {token: "`+tg.Token+`", api_url: "`+tg.Server.URL+`"}
alertmanagers: [{name: prod, url: "http://127.0.0.1:1", default_destinations: [ops]}]
destinations: [{name: ops, chat_id: -100}]
rbac: {users: {"1": admin}}
storage: {path: "`+filepath.Join(dir, "state.db")+`"}
`), 0o600)
	done := make(chan error, 1)
	go func() { done <- run([]string{"-config", cfg}, io.Discard, io.Discard) }()
	select {
	case err := <-done:
		if err == nil || !strings.Contains(err.Error(), "token") {
			t.Fatalf("expected token error, got %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("process kept running with a bad token")
	}
}

// TestDisabledWebhookAuthDoesNotWarn checks an explicit webhook_auth.disabled is
// logged at info level, not as a warning.
func TestDisabledWebhookAuthDoesNotWarn(t *testing.T) {
	tg := testutil.NewFakeTelegram()
	defer tg.Close()
	tg.Fail("getMe", testutil.TGResponse{Code: 401, Description: "Unauthorized"}) // exit right after startup
	dir := t.TempDir()
	cfg := filepath.Join(dir, "c.yaml")
	_ = os.WriteFile(cfg, []byte(`
server: {listen_address: "127.0.0.1:0", webhook_auth: {disabled: true}}
telegram: {token: "`+tg.Token+`", api_url: "`+tg.Server.URL+`"}
alertmanagers: [{name: prod, url: "http://127.0.0.1:1", default_destinations: [ops]}]
destinations: [{name: ops, chat_id: -100}]
rbac: {users: {"1": admin}}
storage: {path: "`+filepath.Join(dir, "state.db")+`"}
`), 0o600)
	logs := &lockedBuffer{}
	_ = run([]string{"-config", cfg}, io.Discard, logs)
	out := logs.String()
	if strings.Contains(out, "webhook endpoint has no authentication") || !strings.Contains(out, "webhook authentication disabled by config") {
		t.Fatalf("unexpected logs:\n%s", out)
	}
}

// TestMissingWebhookAuthWarns checks a forgotten webhook_auth still warns.
func TestMissingWebhookAuthWarns(t *testing.T) {
	tg := testutil.NewFakeTelegram()
	defer tg.Close()
	tg.Fail("getMe", testutil.TGResponse{Code: 401, Description: "Unauthorized"})
	dir := t.TempDir()
	cfg := filepath.Join(dir, "c.yaml")
	_ = os.WriteFile(cfg, []byte(`
server: {listen_address: "127.0.0.1:0"}
telegram: {token: "`+tg.Token+`", api_url: "`+tg.Server.URL+`"}
alertmanagers: [{name: prod, url: "http://127.0.0.1:1", default_destinations: [ops]}]
destinations: [{name: ops, chat_id: -100}]
rbac: {users: {"1": admin}}
storage: {path: "`+filepath.Join(dir, "state.db")+`"}
`), 0o600)
	logs := &lockedBuffer{}
	_ = run([]string{"-config", cfg}, io.Discard, logs)
	if !strings.Contains(logs.String(), "webhook endpoint has no authentication") {
		t.Fatalf("missing auth must warn:\n%s", logs.String())
	}
}
