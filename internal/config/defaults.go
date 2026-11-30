package config

import (
	"errors"
	"fmt"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/trungdlp/alertmanager-telegram-bot/internal/alertmanager"
)

// DefaultCommentTemplate is used when silence_policy.comment_template is empty.
const DefaultCommentTemplate = `Silenced from Telegram by {{ .Actor }} for {{ .Duration }}{{ if .Reason }}: {{ .Reason }}{{ end }}`

// DefaultInstanceName is used when the instance comes from AMTG_ALERTMANAGER_URL.
const DefaultInstanceName = "default"

func applyEnv(c *Config, getenv func(string) string) error {
	var errs []error
	if v := getenv("AMTG_TELEGRAM_TOKEN"); v != "" {
		c.Telegram.Token = Secret(v)
		c.Telegram.TokenFile = ""
	}
	if v := getenv("AMTG_LOG_LEVEL"); v != "" {
		c.Logging.Level = v
	}
	if v := getenv("AMTG_LISTEN_ADDRESS"); v != "" {
		c.Server.ListenAddress = v
	}
	if v := getenv("AMTG_STORAGE_PATH"); v != "" {
		c.Storage.Path = v
	}
	if v := getenv("AMTG_WEBHOOK_TOKEN"); v != "" {
		c.Server.WebhookAuth.BearerToken = Secret(v)
		c.Server.WebhookAuth.BearerTokenFile = ""
	}
	if v := getenv("AMTG_ALERTMANAGER_URL"); v != "" {
		switch len(c.Alertmanagers) {
		case 0:
			c.Alertmanagers = []Alertmanager{{Name: DefaultInstanceName, URL: v}}
		case 1:
			c.Alertmanagers[0].URL = v
		default:
			errs = append(errs, errors.New("AMTG_ALERTMANAGER_URL cannot be used with more than one configured alertmanager"))
		}
	}
	if v := getenv("AMTG_ALERTMANAGER_EXTERNAL_URL"); v != "" {
		if len(c.Alertmanagers) == 1 {
			c.Alertmanagers[0].ExternalURL = v
		} else {
			errs = append(errs, errors.New("AMTG_ALERTMANAGER_EXTERNAL_URL requires exactly one configured alertmanager"))
		}
	}
	if v := getenv("AMTG_CHAT_ID"); v != "" {
		id, err := strconv.ParseInt(strings.TrimSpace(v), 10, 64)
		if err != nil {
			errs = append(errs, fmt.Errorf("AMTG_CHAT_ID: %w", err))
		} else {
			found := false
			for i := range c.Destinations {
				if c.Destinations[i].Name == "default" {
					c.Destinations[i].ChatID = id
					found = true
				}
			}
			if !found {
				c.Destinations = append(c.Destinations, Destination{Name: "default", ChatID: id})
			}
			for i := range c.Alertmanagers {
				if len(c.Alertmanagers[i].DefaultDestinations) == 0 {
					c.Alertmanagers[i].DefaultDestinations = []string{"default"}
				}
			}
		}
	}
	if v := getenv("AMTG_TOPIC_ID"); v != "" {
		topic, err := strconv.Atoi(strings.TrimSpace(v))
		found := false
		for i := range c.Destinations {
			if c.Destinations[i].Name == "default" {
				c.Destinations[i].TopicID = topic
				found = true
			}
		}
		switch {
		case err != nil:
			errs = append(errs, fmt.Errorf("AMTG_TOPIC_ID: %w", err))
		case !found:
			errs = append(errs, errors.New("AMTG_TOPIC_ID requires AMTG_CHAT_ID or a destination named default"))
		}
	}
	if v := getenv("AMTG_ADMIN_USER_IDS"); v != "" {
		if c.RBAC.Users == nil {
			c.RBAC.Users = map[string]string{}
		}
		for _, id := range strings.Split(v, ",") {
			id = strings.TrimSpace(id)
			if id == "" {
				continue
			}
			if _, err := strconv.ParseInt(id, 10, 64); err != nil {
				errs = append(errs, fmt.Errorf("AMTG_ADMIN_USER_IDS: invalid user id %q", id))
				continue
			}
			c.RBAC.Users[id] = RoleAdmin
		}
	}
	return errors.Join(errs...)
}

func applyDefaults(c *Config) {
	s := &c.Server
	if s.ListenAddress == "" {
		s.ListenAddress = ":8080"
	}
	if s.ReadTimeout == 0 {
		s.ReadTimeout = Duration(10 * time.Second)
	}
	if c.Notifications.SyncTimeout == 0 {
		c.Notifications.SyncTimeout = Duration(30 * time.Second)
	}
	if s.WriteTimeout == 0 {
		s.WriteTimeout = Duration(10 * time.Second)
		if c.Notifications.SyncDelivery {
			s.WriteTimeout = c.Notifications.SyncTimeout + Duration(5*time.Second)
		}
	}
	if s.IdleTimeout == 0 {
		s.IdleTimeout = Duration(60 * time.Second)
	}
	if s.MaxBodyBytes == 0 {
		s.MaxBodyBytes = 1 << 20
	}
	t := &c.Telegram
	if t.Mode == "" {
		t.Mode = "polling"
	}
	if t.APIURL == "" {
		t.APIURL = "https://api.telegram.org"
	}
	if t.Timeout == 0 {
		t.Timeout = Duration(30 * time.Second)
	}
	if t.RateLimit.GlobalPerSecond == 0 {
		t.RateLimit.GlobalPerSecond = 25
	}
	if t.RateLimit.PerChatPerSecond == 0 {
		t.RateLimit.PerChatPerSecond = 1
	}
	if t.RateLimit.PerGroupPerMinute == 0 {
		t.RateLimit.PerGroupPerMinute = 20
	}
	if t.Retry.MaxAttempts == 0 {
		t.Retry.MaxAttempts = 5
	}
	if t.Retry.InitialBackoff == 0 {
		t.Retry.InitialBackoff = Duration(time.Second)
	}
	if t.Retry.MaxBackoff == 0 {
		t.Retry.MaxBackoff = Duration(30 * time.Second)
	}
	if c.Timezone == "" {
		c.Timezone = "UTC"
	}
	if c.Templates.TimeFormat == "" {
		c.Templates.TimeFormat = "2006-01-02 15:04:05 MST"
	}
	if c.Links.GrafanaAnnotations == nil {
		c.Links.GrafanaAnnotations = []string{"grafana_url", "dashboard_url", "dashboard"}
	}
	if c.Links.RunbookAnnotations == nil {
		c.Links.RunbookAnnotations = []string{"runbook_url", "runbook"}
	}
	if c.Actions.SilenceDurations == nil {
		for _, d := range []time.Duration{15 * time.Minute, time.Hour, 4 * time.Hour, 24 * time.Hour} {
			c.Actions.SilenceDurations = append(c.Actions.SilenceDurations, Duration(d))
		}
	}
	if c.Actions.Buttons == nil {
		c.Actions.Buttons = []string{ButtonSilence, ButtonCustomSilence, ButtonAck, ButtonUnsilence, ButtonDetails, ButtonAlertmanager, ButtonGrafana, ButtonRunbook}
	}
	p := &c.SilencePolicy
	if p.MatcherMode == "" {
		p.MatcherMode = MatcherModeExact
	}
	if p.MinMatchers == 0 {
		p.MinMatchers = 2
	}
	if p.MaxDuration == 0 {
		p.MaxDuration = Duration(7 * 24 * time.Hour)
	}
	if p.ConfirmSeverities == nil {
		p.ConfirmSeverities = []string{"critical"}
	}
	if p.ConfirmGroup == nil {
		b := true
		p.ConfirmGroup = &b
	}
	if p.ConfirmAbove == nil { // 0 disables the check
		d := Duration(24 * time.Hour)
		p.ConfirmAbove = &d
	}
	if p.CommentTemplate == "" {
		p.CommentTemplate = DefaultCommentTemplate
	}
	for i := range c.Alertmanagers {
		am := &c.Alertmanagers[i]
		if am.Timeout == 0 {
			am.Timeout = Duration(10 * time.Second)
		}
		if am.ExternalURL == "" {
			am.ExternalURL = am.URL
		}
		am.URL = strings.TrimRight(am.URL, "/")
		am.ExternalURL = strings.TrimRight(am.ExternalURL, "/")
	}
	n := &c.Notifications
	if n.DedupWindow == 0 {
		n.DedupWindow = Duration(5 * time.Minute)
	}
	if n.QueueSize == 0 {
		n.QueueSize = 1000
	}
	if n.Workers == 0 {
		n.Workers = 4
	}
	for i := range c.Destinations {
		d := &c.Destinations[i]
		if d.ResolvedMode == "" {
			d.ResolvedMode = ResolvedReply
		}
		if d.Template == "" {
			d.Template = "default"
		}
		if d.SilentResolved == nil {
			b := true
			d.SilentResolved = &b
		}
		if d.SendResolved == nil {
			b := true
			d.SendResolved = &b
		}
		if d.SkipResolvedIfSilenced == nil {
			b := true
			d.SkipResolvedIfSilenced = &b
		}
	}
	if c.Storage.Path == "" {
		c.Storage.Path = "data/state.db"
	}
	if c.Storage.Retention == 0 {
		c.Storage.Retention = Duration(30 * 24 * time.Hour)
	}
	if c.Callbacks.TTL == 0 {
		c.Callbacks.TTL = Duration(7 * 24 * time.Hour)
	}
	if c.Callbacks.UserRatePerMin == 0 {
		c.Callbacks.UserRatePerMin = 30
	}
	if c.Commands.HiddenReceivers == nil {
		c.Commands.HiddenReceivers = []string{"null"}
	}
	if c.Reconcile.Interval == 0 {
		c.Reconcile.Interval = Duration(time.Minute)
	}
	if c.Logging.Level == "" {
		c.Logging.Level = "info"
	}
	if c.Logging.Format == "" {
		c.Logging.Format = "json"
	}
	if c.Metrics.Path == "" {
		c.Metrics.Path = "/metrics"
	}
}

// Roles.
const (
	RoleViewer   = "viewer"
	RoleOperator = "operator"
	RoleAdmin    = "admin"
)

var validRoles = map[string]bool{RoleViewer: true, RoleOperator: true, RoleAdmin: true}

var instanceNameRE = func(s string) bool {
	if s == "" || len(s) > 32 {
		return false
	}
	for _, r := range s {
		if !(r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '-' || r == '_') {
			return false
		}
	}
	return true
}

// Validate checks the configuration and returns all problems at once.
func (c *Config) Validate() error {
	var errs []error
	add := func(format string, a ...any) { errs = append(errs, fmt.Errorf(format, a...)) }

	if c.Telegram.Token == "" {
		add("telegram.token (or token_file / AMTG_TELEGRAM_TOKEN) is required")
	}
	switch c.Telegram.Mode {
	case "polling":
	case "webhook":
		if c.Telegram.Webhook.URL == "" {
			add("telegram.webhook.url is required in webhook mode")
		} else if u, err := url.Parse(c.Telegram.Webhook.URL); err != nil || u.Scheme != "https" {
			add("telegram.webhook.url must be an https URL")
		}
		if c.Telegram.Webhook.SecretToken == "" {
			add("telegram.webhook.secret_token (or secret_token_file) is required in webhook mode")
		}
	default:
		add("telegram.mode must be polling or webhook, got %q", c.Telegram.Mode)
	}
	if c.Telegram.Retry.MaxAttempts < 1 {
		add("telegram.retry.max_attempts must be >= 1")
	}
	loc, err := time.LoadLocation(c.Timezone)
	if err != nil {
		add("timezone: %v", err)
	} else {
		c.location = loc
	}
	if err := validateBasic(c.Server.WebhookAuth.BasicAuth, "server.webhook_auth"); err != nil {
		errs = append(errs, err)
	}

	c.destByName = map[string]*Destination{}
	for i := range c.Destinations {
		d := &c.Destinations[i]
		if d.Name == "" {
			add("destinations[%d]: name is required", i)
			continue
		}
		if _, dup := c.destByName[d.Name]; dup {
			add("destinations: duplicate name %q", d.Name)
		}
		c.destByName[d.Name] = d
		if d.ChatID == 0 {
			add("destinations[%s]: chat_id is required", d.Name)
		}
		if d.TopicID < 0 {
			add("destinations[%s]: topic_id must be positive", d.Name)
		}
		switch d.ResolvedMode {
		case ResolvedReply, ResolvedEdit, ResolvedNew:
		default:
			add("destinations[%s]: resolved_mode must be reply, edit or new", d.Name)
		}
		if d.Actions != nil {
			errs = append(errs, validateActions(*d.Actions, "destinations["+d.Name+"].actions")...)
		}
	}
	errs = append(errs, validateActions(c.Actions, "actions")...)
	errs = append(errs, validatePolicy(c.SilencePolicy, "silence_policy")...)
	errs = append(errs, validateRBAC(c.RBAC, "rbac")...)

	if len(c.Alertmanagers) == 0 {
		add("at least one alertmanager is required (alertmanagers[] or AMTG_ALERTMANAGER_URL)")
	}
	seen := map[string]bool{}
	for i := range c.Alertmanagers {
		am := &c.Alertmanagers[i]
		p := fmt.Sprintf("alertmanagers[%d]", i)
		if !instanceNameRE(am.Name) {
			add("%s: name must be 1-32 chars of [a-z0-9_-], got %q", p, am.Name)
		}
		if seen[am.Name] {
			add("%s: duplicate name %q", p, am.Name)
		}
		seen[am.Name] = true
		for _, f := range []struct{ name, v string }{{"url", am.URL}, {"external_url", am.ExternalURL}} {
			u, err := url.Parse(f.v)
			if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
				add("%s: %s must be an http(s) URL, got %q", p, f.name, f.v)
			}
		}
		if am.TLS.InsecureSkipVerify && strings.HasPrefix(am.URL, "http://") {
			add("%s: tls.insecure_skip_verify has no effect on an http URL", p)
		}
		if (am.TLS.CertFile == "") != (am.TLS.KeyFile == "") {
			add("%s: tls.cert_file and tls.key_file must be set together", p)
		}
		if am.Auth.BasicAuth != nil && am.Auth.BearerToken != "" {
			add("%s: auth: set basic_auth or bearer_token, not both", p)
		}
		if err := validateBasic(am.Auth.BasicAuth, p+".auth"); err != nil {
			errs = append(errs, err)
		}
		if am.WebhookAuth != nil {
			if err := validateBasic(am.WebhookAuth.BasicAuth, p+".webhook_auth"); err != nil {
				errs = append(errs, err)
			}
		}
		if len(am.DefaultDestinations) == 0 && len(am.Routes) == 0 {
			add("%s: no default_destinations and no routes; notifications would go nowhere", p)
		}
		for _, d := range am.DefaultDestinations {
			if _, ok := c.destByName[d]; !ok {
				add("%s.default_destinations: unknown destination %q", p, d)
			}
		}
		for j, r := range am.Routes {
			rp := fmt.Sprintf("%s.routes[%d]", p, j)
			if len(r.Destinations) == 0 {
				add("%s: destinations is required", rp)
			}
			for _, d := range r.Destinations {
				if _, ok := c.destByName[d]; !ok {
					add("%s: unknown destination %q", rp, d)
				}
			}
			for _, m := range r.Matchers {
				if _, err := alertmanager.ParseMatcher(m); err != nil {
					add("%s: %v", rp, err)
				}
			}
		}
		if am.SilencePolicy != nil {
			errs = append(errs, validatePolicy(c.EffectiveSilencePolicy(am.Name), p+".silence_policy")...)
		}
		if am.RBAC != nil {
			errs = append(errs, validateRBAC(*am.RBAC, p+".rbac")...)
		}
	}

	if !c.hasAdmin() {
		add("rbac: at least one admin user is required (rbac.users or AMTG_ADMIN_USER_IDS)")
	}
	if c.Notifications.Workers < 1 || c.Notifications.Workers > 64 {
		add("notifications.workers must be between 1 and 64")
	}
	if c.Notifications.SyncDelivery && c.Server.WriteTimeout <= c.Notifications.SyncTimeout {
		add("server.write_timeout must be longer than notifications.sync_timeout when sync_delivery is enabled")
	}
	if c.Notifications.QueueSize < 1 {
		add("notifications.queue_size must be >= 1")
	}
	if c.Callbacks.TTL.D() < time.Minute {
		add("callbacks.ttl must be at least 1m")
	}
	switch strings.ToLower(c.Logging.Level) {
	case "debug", "info", "warn", "error":
	default:
		add("logging.level must be debug, info, warn or error")
	}
	switch c.Logging.Format {
	case "json", "text":
	default:
		add("logging.format must be json or text")
	}
	if !strings.HasPrefix(c.Metrics.Path, "/") {
		add("metrics.path must start with /")
	}
	return errors.Join(errs...)
}

func (c *Config) hasAdmin() bool {
	for _, r := range c.RBAC.Users {
		if r == RoleAdmin {
			return true
		}
	}
	for _, am := range c.Alertmanagers {
		if am.RBAC == nil {
			continue
		}
		for _, r := range am.RBAC.Users {
			if r == RoleAdmin {
				return true
			}
		}
	}
	return false
}

func validateBasic(b *BasicAuth, p string) error {
	if b == nil {
		return nil
	}
	if b.Username == "" || b.Password == "" {
		return fmt.Errorf("%s.basic_auth: username and password (or password_file) are required", p)
	}
	return nil
}

func validateActions(a Actions, p string) []error {
	var errs []error
	for _, b := range a.Buttons {
		if !validButtons[b] {
			errs = append(errs, fmt.Errorf("%s.buttons: unknown button %q", p, b))
		}
	}
	if len(a.SilenceDurations) > 8 {
		errs = append(errs, fmt.Errorf("%s.silence_durations: at most 8 entries", p))
	}
	for _, d := range a.SilenceDurations {
		if d.D() < time.Minute {
			errs = append(errs, fmt.Errorf("%s.silence_durations: %s is shorter than 1m", p, d))
		}
	}
	return errs
}

func validatePolicy(sp SilencePolicy, p string) []error {
	var errs []error
	switch sp.MatcherMode {
	case MatcherModeExact:
	case MatcherModeLabels:
		if len(sp.Labels) == 0 {
			errs = append(errs, fmt.Errorf("%s: labels is required when matcher_mode is labels", p))
		}
	default:
		errs = append(errs, fmt.Errorf("%s: matcher_mode must be exact or labels", p))
	}
	if sp.MinMatchers < 1 {
		errs = append(errs, fmt.Errorf("%s: min_matchers must be >= 1", p))
	}
	if sp.MaxDuration.D() < time.Minute {
		errs = append(errs, fmt.Errorf("%s: max_duration must be >= 1m", p))
	}
	return errs
}

func validateRBAC(r RBAC, p string) []error {
	var errs []error
	for id, role := range r.Users {
		if _, err := strconv.ParseInt(id, 10, 64); err != nil {
			errs = append(errs, fmt.Errorf("%s.users: %q is not a numeric Telegram user id", p, id))
		}
		if !validRoles[role] {
			errs = append(errs, fmt.Errorf("%s.users[%s]: unknown role %q (viewer, operator, admin)", p, id, role))
		}
	}
	return errs
}
