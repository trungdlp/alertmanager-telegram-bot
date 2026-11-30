// Package config loads, defaults and validates the bot configuration.
package config

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"go.yaml.in/yaml/v3"
)

// Config is the root configuration.
type Config struct {
	Server        Server                  `yaml:"server"`
	Telegram      Telegram                `yaml:"telegram"`
	Timezone      string                  `yaml:"timezone"`
	Templates     Templates               `yaml:"templates"`
	Links         Links                   `yaml:"links"`
	Actions       Actions                 `yaml:"actions"`
	SilencePolicy SilencePolicy           `yaml:"silence_policy"`
	RBAC          RBAC                    `yaml:"rbac"`
	Alertmanagers []Alertmanager          `yaml:"alertmanagers"`
	Destinations  []Destination           `yaml:"destinations"`
	Notifications Notifications           `yaml:"notifications"`
	Storage       Storage                 `yaml:"storage"`
	Callbacks     Callbacks               `yaml:"callbacks"`
	Commands      Commands                `yaml:"commands"`
	Reconcile     Reconcile               `yaml:"reconcile"`
	Logging       Logging                 `yaml:"logging"`
	Metrics       Metrics                 `yaml:"metrics"`
	location      *time.Location          `yaml:"-"`
	destByName    map[string]*Destination `yaml:"-"`
}

// Server configures the HTTP listener.
type Server struct {
	ListenAddress string      `yaml:"listen_address"`
	ReadTimeout   Duration    `yaml:"read_timeout"`
	WriteTimeout  Duration    `yaml:"write_timeout"`
	IdleTimeout   Duration    `yaml:"idle_timeout"`
	MaxBodyBytes  ByteSize    `yaml:"max_body_bytes"`
	WebhookAuth   WebhookAuth `yaml:"webhook_auth"`
}

// WebhookAuth protects the Alertmanager webhook endpoint.
type WebhookAuth struct {
	// Disabled explicitly turns authentication off (useful as a per-instance
	// override for in-cluster producers that cannot send credentials).
	Disabled        bool       `yaml:"disabled"`
	BearerToken     Secret     `yaml:"bearer_token"`
	BearerTokenFile string     `yaml:"bearer_token_file"`
	BasicAuth       *BasicAuth `yaml:"basic_auth"`
}

// Configured reports whether any authentication is set.
func (w WebhookAuth) Configured() bool {
	if w.Disabled {
		return false
	}
	return w.BearerToken != "" || (w.BasicAuth != nil && w.BasicAuth.Username != "")
}

// BasicAuth holds HTTP basic credentials.
type BasicAuth struct {
	Username     string `yaml:"username"`
	Password     Secret `yaml:"password"`
	PasswordFile string `yaml:"password_file"`
}

// Telegram configures the Bot API connection.
type Telegram struct {
	Token     Secret          `yaml:"token"`
	TokenFile string          `yaml:"token_file"`
	APIURL    string          `yaml:"api_url"`
	Mode      string          `yaml:"mode"`
	Webhook   TelegramWebhook `yaml:"webhook"`
	RateLimit RateLimit       `yaml:"rate_limit"`
	Retry     Retry           `yaml:"retry"`
	Timeout   Duration        `yaml:"timeout"`
	// IPv4Only makes Bot API connections use IPv4 only.
	IPv4Only bool `yaml:"ipv4_only"`
}

// TelegramWebhook configures update delivery through a webhook.
type TelegramWebhook struct {
	URL             string `yaml:"url"`
	SecretToken     Secret `yaml:"secret_token"`
	SecretTokenFile string `yaml:"secret_token_file"`
}

// RateLimit configures outgoing Telegram request pacing.
type RateLimit struct {
	GlobalPerSecond   float64 `yaml:"global_per_second"`
	PerChatPerSecond  float64 `yaml:"per_chat_per_second"`
	PerGroupPerMinute float64 `yaml:"per_group_per_minute"`
}

// Retry configures retries with exponential backoff.
type Retry struct {
	MaxAttempts    int      `yaml:"max_attempts"`
	InitialBackoff Duration `yaml:"initial_backoff"`
	MaxBackoff     Duration `yaml:"max_backoff"`
}

// Templates configures message templates.
type Templates struct {
	Dir        string `yaml:"dir"`
	TimeFormat string `yaml:"time_format"`
}

// Links configures which annotations produce link buttons.
type Links struct {
	GrafanaAnnotations []string `yaml:"grafana_annotations"`
	RunbookAnnotations []string `yaml:"runbook_annotations"`
}

// Button names.
const (
	ButtonSilence       = "silence"
	ButtonCustomSilence = "custom_silence"
	ButtonAck           = "ack"
	ButtonUnsilence     = "unsilence"
	ButtonDetails       = "details"
	ButtonAlertmanager  = "alertmanager"
	ButtonGrafana       = "grafana"
	ButtonRunbook       = "runbook"
)

var validButtons = map[string]bool{
	ButtonSilence: true, ButtonCustomSilence: true, ButtonAck: true, ButtonUnsilence: true,
	ButtonDetails: true, ButtonAlertmanager: true, ButtonGrafana: true, ButtonRunbook: true,
}

// Actions configures inline keyboard buttons.
type Actions struct {
	SilenceDurations []Duration `yaml:"silence_durations"`
	Buttons          []string   `yaml:"buttons"`
}

// Has reports whether a button is enabled.
func (a Actions) Has(button string) bool {
	for _, b := range a.Buttons {
		if b == button {
			return true
		}
	}
	return false
}

// Matcher modes.
const (
	MatcherModeExact  = "exact"
	MatcherModeLabels = "labels"
)

// SilencePolicy controls how silences are built and which need confirmation.
type SilencePolicy struct {
	MatcherMode       string    `yaml:"matcher_mode"`
	Labels            []string  `yaml:"labels"`
	MinMatchers       int       `yaml:"min_matchers"`
	MaxDuration       Duration  `yaml:"max_duration"`
	ConfirmSeverities []string  `yaml:"confirm_severities"`
	ConfirmGroup      *bool     `yaml:"confirm_group"`
	ConfirmAbove      *Duration `yaml:"confirm_above"`
	CommentTemplate   string    `yaml:"comment_template"`
}

// RBAC maps Telegram user IDs to roles and lists allowed chats.
type RBAC struct {
	Users map[string]string `yaml:"users"`
	Chats []int64           `yaml:"chats"`
}

// Alertmanager describes one Alertmanager instance.
type Alertmanager struct {
	Name                string         `yaml:"name"`
	URL                 string         `yaml:"url"`
	ExternalURL         string         `yaml:"external_url"`
	Timeout             Duration       `yaml:"timeout"`
	Auth                ClientAuth     `yaml:"auth"`
	TLS                 TLS            `yaml:"tls"`
	WebhookAuth         *WebhookAuth   `yaml:"webhook_auth"`
	DefaultDestinations []string       `yaml:"default_destinations"`
	Routes              []Route        `yaml:"routes"`
	SilencePolicy       *SilencePolicy `yaml:"silence_policy"`
	RBAC                *RBAC          `yaml:"rbac"`
}

// ClientAuth configures credentials used to call the Alertmanager API.
type ClientAuth struct {
	BasicAuth       *BasicAuth `yaml:"basic_auth"`
	BearerToken     Secret     `yaml:"bearer_token"`
	BearerTokenFile string     `yaml:"bearer_token_file"`
}

// TLS configures the Alertmanager API client TLS settings.
type TLS struct {
	CAFile             string `yaml:"ca_file"`
	CertFile           string `yaml:"cert_file"`
	KeyFile            string `yaml:"key_file"`
	ServerName         string `yaml:"server_name"`
	InsecureSkipVerify bool   `yaml:"insecure_skip_verify"`
}

// Route sends matching notifications to destinations.
type Route struct {
	Receiver     string   `yaml:"receiver"`
	Matchers     []string `yaml:"matchers"`
	Destinations []string `yaml:"destinations"`
	Continue     bool     `yaml:"continue"`
}

// Resolved modes.
const (
	ResolvedReply = "reply"
	ResolvedEdit  = "edit"
	ResolvedNew   = "new"
)

// Destination is a Telegram chat (optionally a forum topic).
type Destination struct {
	Name     string `yaml:"name"`
	ChatID   int64  `yaml:"chat_id"`
	TopicID  int    `yaml:"topic_id"`
	Template string `yaml:"template"`
	Silent   bool   `yaml:"silent"`
	// SilentResolved sends resolved notifications without sound (default true).
	SilentResolved *bool  `yaml:"silent_resolved"`
	ResolvedMode   string `yaml:"resolved_mode"`
	SendResolved   *bool  `yaml:"send_resolved"`
	// SkipResolvedIfSilenced retires the firing message in place instead of
	// sending a resolved notification when the bot created a silence from it (default true).
	SkipResolvedIfSilenced *bool    `yaml:"skip_resolved_if_silenced"`
	Actions                *Actions `yaml:"actions"`
}

// ResolvedSilent reports whether resolved notifications are sent without sound.
func (d *Destination) ResolvedSilent() bool {
	return d.Silent || d.SilentResolved == nil || *d.SilentResolved
}

// Notifications configures the delivery pipeline.
type Notifications struct {
	DedupWindow Duration `yaml:"dedup_window"`
	QueueSize   int      `yaml:"queue_size"`
	Workers     int      `yaml:"workers"`
	// SyncDelivery makes the webhook wait for delivery and return 5xx on failure,
	// so Alertmanager retries instead of the notification being dropped.
	SyncDelivery bool     `yaml:"sync_delivery"`
	SyncTimeout  Duration `yaml:"sync_timeout"`
}

// Storage configures the SQLite state database.
type Storage struct {
	Path      string   `yaml:"path"`
	Retention Duration `yaml:"retention"`
}

// Callbacks configures inline button tokens.
type Callbacks struct {
	TTL            Duration `yaml:"ttl"`
	UserRatePerMin int      `yaml:"user_rate_per_minute"`
}

// Commands configures bot commands.
type Commands struct {
	// HiddenReceivers lists no-op receivers. /alerts hides alerts routed only to
	// them (for example Watchdog sent to "null"); /alerts --all shows everything.
	HiddenReceivers []string `yaml:"hidden_receivers"`
}

// Reconcile configures the silence reconciler.
type Reconcile struct {
	Interval Duration `yaml:"interval"`
}

// Logging configures slog.
type Logging struct {
	Level  string `yaml:"level"`
	Format string `yaml:"format"`
}

// Metrics configures the Prometheus endpoint.
type Metrics struct {
	Enabled *bool  `yaml:"enabled"`
	Path    string `yaml:"path"`
}

// IsEnabled reports whether metrics are served.
func (m Metrics) IsEnabled() bool { return m.Enabled == nil || *m.Enabled }

// Location returns the configured display timezone.
func (c *Config) Location() *time.Location {
	if c.location == nil {
		return time.UTC
	}
	return c.location
}

// Destination returns a destination by name.
func (c *Config) Destination(name string) (*Destination, bool) {
	d, ok := c.destByName[name]
	return d, ok
}

// Instance returns an Alertmanager instance by name.
func (c *Config) Instance(name string) (*Alertmanager, bool) {
	for i := range c.Alertmanagers {
		if c.Alertmanagers[i].Name == name {
			return &c.Alertmanagers[i], true
		}
	}
	return nil, false
}

// InstanceNames lists configured instance names in order.
func (c *Config) InstanceNames() []string {
	out := make([]string, 0, len(c.Alertmanagers))
	for _, a := range c.Alertmanagers {
		out = append(out, a.Name)
	}
	return out
}

// EffectiveSilencePolicy returns the instance policy merged over the global one.
func (c *Config) EffectiveSilencePolicy(instance string) SilencePolicy {
	p := c.SilencePolicy
	am, ok := c.Instance(instance)
	if !ok || am.SilencePolicy == nil {
		return p
	}
	o := am.SilencePolicy
	if o.MatcherMode != "" {
		p.MatcherMode = o.MatcherMode
	}
	if o.Labels != nil {
		p.Labels = o.Labels
	}
	if o.MinMatchers != 0 {
		p.MinMatchers = o.MinMatchers
	}
	if o.MaxDuration != 0 {
		p.MaxDuration = o.MaxDuration
	}
	if o.ConfirmSeverities != nil {
		p.ConfirmSeverities = o.ConfirmSeverities
	}
	if o.ConfirmGroup != nil {
		p.ConfirmGroup = o.ConfirmGroup
	}
	if o.ConfirmAbove != nil {
		p.ConfirmAbove = o.ConfirmAbove
	}
	if o.CommentTemplate != "" {
		p.CommentTemplate = o.CommentTemplate
	}
	return p
}

// EffectiveWebhookAuth returns the webhook auth for an instance.
func (c *Config) EffectiveWebhookAuth(instance string) WebhookAuth {
	if am, ok := c.Instance(instance); ok && am.WebhookAuth != nil {
		return *am.WebhookAuth
	}
	return c.Server.WebhookAuth
}

// EffectiveActions returns destination actions or the global ones.
func (c *Config) EffectiveActions(d *Destination) Actions {
	if d != nil && d.Actions != nil {
		a := *d.Actions
		if a.SilenceDurations == nil {
			a.SilenceDurations = c.Actions.SilenceDurations
		}
		if a.Buttons == nil {
			a.Buttons = c.Actions.Buttons
		}
		return a
	}
	return c.Actions
}

// Load reads a YAML file (optional when path is empty), applies env overrides,
// resolves *_file secrets, fills defaults and validates.
func Load(path string) (*Config, error) {
	return load(path, os.Getenv)
}

func load(path string, getenv func(string) string) (*Config, error) {
	cfg := &Config{}
	if path != "" {
		raw, err := os.ReadFile(path)
		if err != nil {
			return nil, fmt.Errorf("read config: %w", err)
		}
		dec := yaml.NewDecoder(bytes.NewReader(raw))
		dec.KnownFields(true)
		if err := dec.Decode(cfg); err != nil && !errors.Is(err, io.EOF) {
			return nil, fmt.Errorf("parse config %s: %w", path, err)
		}
	}
	if err := applyEnv(cfg, getenv); err != nil {
		return nil, err
	}
	if err := resolveSecrets(cfg); err != nil {
		return nil, err
	}
	applyDefaults(cfg)
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	return cfg, nil
}

func readSecretFile(path string) (Secret, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("read secret file: %w", err)
	}
	return Secret(strings.TrimSpace(string(b))), nil
}

func resolveSecrets(c *Config) error {
	var errs []error
	res := func(dst *Secret, file, what string) {
		if file == "" {
			return
		}
		if *dst != "" {
			errs = append(errs, fmt.Errorf("%s: set either the value or the _file variant, not both", what))
			return
		}
		v, err := readSecretFile(file)
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", what, err))
			return
		}
		*dst = v
	}
	resBasic := func(b *BasicAuth, what string) {
		if b != nil {
			res(&b.Password, b.PasswordFile, what+".basic_auth.password_file")
		}
	}
	resWebhook := func(w *WebhookAuth, what string) {
		if w == nil {
			return
		}
		res(&w.BearerToken, w.BearerTokenFile, what+".bearer_token_file")
		resBasic(w.BasicAuth, what)
	}
	res(&c.Telegram.Token, c.Telegram.TokenFile, "telegram.token_file")
	res(&c.Telegram.Webhook.SecretToken, c.Telegram.Webhook.SecretTokenFile, "telegram.webhook.secret_token_file")
	resWebhook(&c.Server.WebhookAuth, "server.webhook_auth")
	for i := range c.Alertmanagers {
		am := &c.Alertmanagers[i]
		p := fmt.Sprintf("alertmanagers[%s]", am.Name)
		res(&am.Auth.BearerToken, am.Auth.BearerTokenFile, p+".auth.bearer_token_file")
		resBasic(am.Auth.BasicAuth, p+".auth")
		resWebhook(am.WebhookAuth, p+".webhook_auth")
	}
	return errors.Join(errs...)
}
