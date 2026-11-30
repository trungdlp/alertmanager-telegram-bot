package config

import (
	"bytes"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func env(m map[string]string) func(string) string { return func(k string) string { return m[k] } }

func writeFile(t *testing.T, name, content string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestEnvOnlyMinimal(t *testing.T) {
	cfg, err := load("", env(map[string]string{
		"AMTG_TELEGRAM_TOKEN":   "1:abc",
		"AMTG_ALERTMANAGER_URL": "http://am:9093/",
		"AMTG_CHAT_ID":          "-100123",
		"AMTG_ADMIN_USER_IDS":   "42, 43",
		"AMTG_WEBHOOK_TOKEN":    "hook",
		"AMTG_LOG_LEVEL":        "debug",
		"AMTG_STORAGE_PATH":     "/tmp/x.db",
	}))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Telegram.Token.Value() != "1:abc" {
		t.Fatal("token")
	}
	am, ok := cfg.Instance(DefaultInstanceName)
	if !ok || am.URL != "http://am:9093" || am.ExternalURL != "http://am:9093" {
		t.Fatalf("instance: %+v", am)
	}
	if d, ok := cfg.Destination("default"); !ok || d.ChatID != -100123 || d.ResolvedMode != ResolvedReply ||
		d.SkipResolvedIfSilenced == nil || !*d.SkipResolvedIfSilenced {
		t.Fatalf("destination: %+v", d)
	}
	if cfg.RBAC.Users["42"] != RoleAdmin || cfg.RBAC.Users["43"] != RoleAdmin {
		t.Fatalf("admins: %v", cfg.RBAC.Users)
	}
	if cfg.Server.WebhookAuth.BearerToken.Value() != "hook" || cfg.Logging.Level != "debug" || cfg.Storage.Path != "/tmp/x.db" {
		t.Fatal("overrides not applied")
	}
	if cfg.Notifications.DedupWindow.D() != 5*time.Minute || cfg.Callbacks.TTL.D() != 7*24*time.Hour {
		t.Fatal("defaults not applied")
	}
}

func TestFileSecretsAndYAML(t *testing.T) {
	tok := writeFile(t, "tok", "  1:file-token\n")
	pw := writeFile(t, "pw", "s3cret\n")
	p := writeFile(t, "c.yaml", fmt.Sprintf(`
telegram:
  token_file: %s
alertmanagers:
  - name: prod
    url: https://am.example.com
    auth:
      basic_auth: {username: bot, password_file: %s}
    default_destinations: [ops]
    routes:
      - matchers: ['severity="critical"']
        destinations: [ops]
destinations:
  - name: ops
    chat_id: -1
    topic_id: 7
rbac:
  users: {"1": admin}
silence_policy:
  max_duration: 3d
`, tok, pw))
	cfg, err := load(p, env(nil))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Telegram.Token.Value() != "1:file-token" {
		t.Fatalf("token %q", cfg.Telegram.Token.Value())
	}
	if cfg.Alertmanagers[0].Auth.BasicAuth.Password.Value() != "s3cret" {
		t.Fatal("password file")
	}
	if cfg.SilencePolicy.MaxDuration.D() != 72*time.Hour {
		t.Fatal("day duration")
	}
}

func TestValidationAggregatesErrors(t *testing.T) {
	p := writeFile(t, "c.yaml", `
telegram:
  mode: webhook
alertmanagers:
  - name: "Bad Name"
    url: ftp://x
    default_destinations: [missing]
    routes:
      - matchers: ['bad matcher']
        destinations: [nope]
destinations:
  - name: ops
    resolved_mode: sideways
rbac:
  users: {"abc": root}
actions:
  buttons: [explode]
`)
	_, err := load(p, env(nil))
	if err == nil {
		t.Fatal("expected error")
	}
	for _, want := range []string{
		"telegram.token", "telegram.webhook.url", "secret_token", "name must be", "url must be an http(s) URL",
		"unknown destination \"missing\"", "invalid matcher", "unknown destination \"nope\"", "chat_id is required",
		"resolved_mode", "not a numeric Telegram user id", "unknown role", "unknown button", "at least one admin",
	} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("missing %q in:\n%v", want, err)
		}
	}
}

func TestUnknownFieldRejected(t *testing.T) {
	p := writeFile(t, "c.yaml", "telegram:\n  tokn: x\n")
	if _, err := load(p, env(nil)); err == nil || !strings.Contains(err.Error(), "tokn") {
		t.Fatalf("expected unknown field error, got %v", err)
	}
}

func TestSecretBothValueAndFile(t *testing.T) {
	f := writeFile(t, "tok", "x")
	p := writeFile(t, "c.yaml", "telegram:\n  token: a\n  token_file: "+f+"\n")
	if _, err := load(p, env(nil)); err == nil || !strings.Contains(err.Error(), "not both") {
		t.Fatalf("got %v", err)
	}
}

func TestEffectivePolicyOverride(t *testing.T) {
	cfg, err := load(writeFile(t, "c.yaml", `
telegram: {token: "1:a"}
alertmanagers:
  - name: a
    url: http://a
    default_destinations: [d]
    silence_policy: {max_duration: 1h, min_matchers: 3}
  - name: b
    url: http://b
    default_destinations: [d]
destinations: [{name: d, chat_id: 1}]
rbac: {users: {"1": admin}}
`), env(nil))
	if err != nil {
		t.Fatal(err)
	}
	a := cfg.EffectiveSilencePolicy("a")
	b := cfg.EffectiveSilencePolicy("b")
	if a.MaxDuration.D() != time.Hour || a.MinMatchers != 3 || a.MatcherMode != MatcherModeExact {
		t.Fatalf("a: %+v", a)
	}
	if b.MaxDuration.D() != 7*24*time.Hour || b.MinMatchers != 2 {
		t.Fatalf("b: %+v", b)
	}
}

func TestAlertmanagerURLEnvWithMultipleInstances(t *testing.T) {
	p := writeFile(t, "c.yaml", `
alertmanagers:
  - {name: a, url: "http://a"}
  - {name: b, url: "http://b"}
`)
	_, err := load(p, env(map[string]string{"AMTG_ALERTMANAGER_URL": "http://c"}))
	if err == nil || !strings.Contains(err.Error(), "more than one") {
		t.Fatalf("got %v", err)
	}
}

func TestParseDuration(t *testing.T) {
	cases := map[string]time.Duration{
		"90m": 90 * time.Minute, "2h30m": 150 * time.Minute, "3d": 72 * time.Hour, "1w": 168 * time.Hour,
		"1d12h": 36 * time.Hour, "15M": 15 * time.Minute, "0": 0,
	}
	for in, want := range cases {
		got, err := ParseDuration(in)
		if err != nil || got != want {
			t.Errorf("ParseDuration(%q) = %v, %v; want %v", in, got, err, want)
		}
	}
	if d, err := ParseDuration(" 15m "); err != nil || d != 15*time.Minute {
		t.Errorf("surrounding spaces: %v %v", d, err)
	}
	for _, bad := range []string{"", "-1h", "1.5h", "h", "1y", "10 m", "abc"} {
		if _, err := ParseDuration(bad); err == nil {
			t.Errorf("ParseDuration(%q) should fail", bad)
		}
	}
}

func TestFormatDuration(t *testing.T) {
	cases := map[time.Duration]string{
		15 * time.Minute: "15m", time.Hour: "1h", 24 * time.Hour: "1d", 26*time.Hour + 30*time.Minute: "1d2h30m",
		30 * time.Second: "30s", 0: "0m",
	}
	for in, want := range cases {
		if got := FormatDuration(in); got != want {
			t.Errorf("FormatDuration(%v) = %q, want %q", in, got, want)
		}
	}
}

func TestByteSize(t *testing.T) {
	for in, want := range map[string]int64{"1MiB": 1 << 20, "512KiB": 512 << 10, "2048": 2048, "1MB": 1000000} {
		got, err := ParseByteSize(in)
		if err != nil || got != want {
			t.Errorf("%s: %d %v", in, got, err)
		}
	}
}

func TestSecretRedaction(t *testing.T) {
	s := Secret("super-secret-token")
	var buf bytes.Buffer
	log := slog.New(slog.NewJSONHandler(&buf, nil))
	log.Info("x", "token", s)
	out := buf.String() + fmt.Sprintf("%v %s %+v %#v", s, s, struct{ T Secret }{s}, s)
	if strings.Contains(out, "super-secret-token") {
		t.Fatalf("secret leaked: %s", out)
	}
	if s.Value() != "super-secret-token" {
		t.Fatal("value")
	}
}

func TestExampleConfigsValid(t *testing.T) {
	for _, f := range []string{"../../examples/config.yaml", "../../examples/config.minimal.yaml"} {
		raw, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		// Replace file-based secrets with inline values so the example loads anywhere.
		s := strings.ReplaceAll(string(raw), "token_file: /secrets/telegram-token", `token: "1:x"`)
		s = strings.ReplaceAll(s, "bearer_token_file: /secrets/webhook-token", "bearer_token: x")
		if _, err := load(writeFile(t, "c.yaml", s), env(nil)); err != nil {
			t.Errorf("%s: %v", f, err)
		}
	}
}

func TestExternalURLEnv(t *testing.T) {
	cfg, err := load("", env(map[string]string{
		"AMTG_TELEGRAM_TOKEN": "1:a", "AMTG_ALERTMANAGER_URL": "http://am:9093",
		"AMTG_ALERTMANAGER_EXTERNAL_URL": "https://am.example.com/", "AMTG_CHAT_ID": "-1", "AMTG_ADMIN_USER_IDS": "1",
	}))
	if err != nil || cfg.Alertmanagers[0].ExternalURL != "https://am.example.com" {
		t.Fatalf("%v %+v", err, cfg)
	}
}

func TestTopicIDEnv(t *testing.T) {
	base := map[string]string{"AMTG_TELEGRAM_TOKEN": "1:a", "AMTG_ALERTMANAGER_URL": "http://am:9093",
		"AMTG_CHAT_ID": "-1001", "AMTG_ADMIN_USER_IDS": "1", "AMTG_TOPIC_ID": "42"}
	cfg, err := load("", env(base))
	if err != nil {
		t.Fatal(err)
	}
	if d, _ := cfg.Destination("default"); d.TopicID != 42 {
		t.Fatalf("topic %d", d.TopicID)
	}
	base["AMTG_TOPIC_ID"] = "x"
	if _, err := load("", env(base)); err == nil {
		t.Fatal("expected invalid topic error")
	}
	delete(base, "AMTG_CHAT_ID")
	base["AMTG_TOPIC_ID"] = "42"
	if _, err := load("", env(base)); err == nil || !strings.Contains(err.Error(), "AMTG_TOPIC_ID requires") {
		t.Fatalf("expected missing destination error, got %v", err)
	}
}

func TestSyncDeliveryTimeouts(t *testing.T) {
	base := "telegram: {token: \"1:a\"}\nalertmanagers: [{name: a, url: \"http://a\", default_destinations: [d]}]\ndestinations: [{name: d, chat_id: 1}]\nrbac: {users: {\"1\": admin}}\n"
	cfg, err := load(writeFile(t, "c.yaml", base+"notifications: {sync_delivery: true}\n"), env(nil))
	if err != nil || cfg.Server.WriteTimeout.D() != 35*time.Second {
		t.Fatalf("derived write timeout: %v %v", cfg, err)
	}
	_, err = load(writeFile(t, "c.yaml", base+"notifications: {sync_delivery: true}\nserver: {write_timeout: 10s}\n"), env(nil))
	if err == nil || !strings.Contains(err.Error(), "write_timeout") {
		t.Fatalf("expected write_timeout error, got %v", err)
	}
}

func TestConfirmAboveZeroDisables(t *testing.T) {
	cfg, err := load(writeFile(t, "c.yaml", `
telegram: {token: "1:a"}
alertmanagers: [{name: a, url: "http://a", default_destinations: [d]}]
destinations: [{name: d, chat_id: 1}]
rbac: {users: {"1": admin}}
silence_policy: {confirm_above: 0}
`), env(nil))
	if err != nil || cfg.SilencePolicy.ConfirmAbove == nil || *cfg.SilencePolicy.ConfirmAbove != 0 {
		t.Fatalf("%v", err)
	}
}

func TestHiddenReceiversDefault(t *testing.T) {
	base := "telegram: {token: \"1:a\"}\nalertmanagers: [{name: a, url: \"http://a\", default_destinations: [d]}]\ndestinations: [{name: d, chat_id: 1}]\nrbac: {users: {\"1\": admin}}\n"
	cfg, err := load(writeFile(t, "c.yaml", base), env(nil))
	if err != nil || len(cfg.Commands.HiddenReceivers) != 1 || cfg.Commands.HiddenReceivers[0] != "null" {
		t.Fatalf("default: %v %v", cfg.Commands, err)
	}
	cfg, err = load(writeFile(t, "c.yaml", base+"commands: {hidden_receivers: []}\n"), env(nil))
	if err != nil || cfg.Commands.HiddenReceivers == nil || len(cfg.Commands.HiddenReceivers) != 0 {
		t.Fatalf("explicit empty list must disable hiding: %v %v", cfg.Commands, err)
	}
}
