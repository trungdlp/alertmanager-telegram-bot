// Package silence creates, extends, expires and reconciles Alertmanager silences
// according to the configured safety policy.
package silence

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"regexp"
	"slices"
	"strings"
	"sync"
	"text/template"
	"time"

	"github.com/trungdlp/alertmanager-telegram-bot/internal/alertmanager"
	"github.com/trungdlp/alertmanager-telegram-bot/internal/config"
	"github.com/trungdlp/alertmanager-telegram-bot/internal/metrics"
	"github.com/trungdlp/alertmanager-telegram-bot/internal/store"
)

// AMClient is the Alertmanager API used by the service.
type AMClient interface {
	ListSilences(ctx context.Context, filter alertmanager.Matchers) ([]alertmanager.Silence, error)
	GetSilence(ctx context.Context, id string) (*alertmanager.Silence, error)
	PostSilence(ctx context.Context, s alertmanager.Silence) (string, error)
	ExpireSilence(ctx context.Context, id string) error
	ListAlerts(ctx context.Context, active, silenced, inhibited bool, filter alertmanager.Matchers) ([]alertmanager.GettableAlert, error)
	Status(ctx context.Context) (*alertmanager.Status, error)
}

var _ AMClient = (*alertmanager.Client)(nil)

// Actor is the Telegram user performing an action.
type Actor struct {
	ID       int64
	Username string
	Name     string
}

// Display returns a human readable name.
func (a Actor) Display() string {
	switch {
	case a.Username != "":
		return "@" + a.Username
	case a.Name != "":
		return a.Name
	default:
		return fmt.Sprintf("user %d", a.ID)
	}
}

// CreatedBy returns the value stored in the silence createdBy field.
func (a Actor) CreatedBy() string {
	return fmt.Sprintf("%s (telegram:%d)", a.Display(), a.ID)
}

// Target is what a silence should cover.
type Target struct {
	Alerts       []alertmanager.Alert // firing alerts of the notification
	CommonLabels alertmanager.KV
}

// Plan is a validated silence request.
type Plan struct {
	Instance       string
	Matchers       alertmanager.Matchers
	Duration       time.Duration
	Group          bool
	ConfirmReasons []string
	Reason         string
	Alertname      string
}

// NeedsConfirmation reports whether the user must confirm the plan.
func (p *Plan) NeedsConfirmation() bool { return len(p.ConfirmReasons) > 0 }

// Result is the outcome of a silence request.
type Result struct {
	ID       string
	EndsAt   time.Time
	Existing bool // an equivalent silence already covered the request
	Extended bool // an equivalent silence was extended
}

// Errors returned to users.
var (
	ErrUnknownInstance = errors.New("unknown alertmanager instance")
	ErrNoMatchers      = errors.New("refusing to create a silence without matchers")
)

// Service implements silence operations.
type Service struct {
	cfg     *config.Config
	clients map[string]AMClient
	store   *store.Store
	metrics *metrics.Metrics
	log     *slog.Logger
	audit   *slog.Logger
	now     func() time.Time
	locks   KeyedMutex
}

// New builds a Service.
func New(cfg *config.Config, clients map[string]AMClient, st *store.Store, m *metrics.Metrics, log, audit *slog.Logger) *Service {
	return &Service{cfg: cfg, clients: clients, store: st, metrics: m, log: log, audit: audit, now: time.Now}
}

// SetClock overrides the clock (tests).
func (s *Service) SetClock(now func() time.Time) { s.now = now }

// Client returns the Alertmanager client for an instance.
func (s *Service) Client(instance string) (AMClient, error) {
	c, ok := s.clients[instance]
	if !ok {
		return nil, fmt.Errorf("%w %q", ErrUnknownInstance, instance)
	}
	return c, nil
}

func (s *Service) observe(instance, op string, err error) {
	if err != nil && !alertmanager.IsNotFound(err) {
		s.metrics.AlertmanagerAPIErrors.WithLabelValues(instance, op).Inc()
		s.metrics.AlertmanagerUp.WithLabelValues(instance).Set(0)
		return
	}
	s.metrics.AlertmanagerUp.WithLabelValues(instance).Set(1)
}

// Probe checks every Alertmanager's status endpoint and updates amtg_alertmanager_up.
func (s *Service) Probe(ctx context.Context) {
	for name, c := range s.clients {
		_, err := c.Status(ctx)
		s.observe(name, "status", err)
		if err != nil {
			s.log.Warn("alertmanager unreachable", "alertmanager", name, "err", err)
		}
	}
}

// Observe records the outcome of an Alertmanager call made outside the service.
func (s *Service) Observe(instance, op string, err error) { s.observe(instance, op, err) }

// MatchersFor builds the matchers that silence the target under the instance policy.
// A single alert uses its own labels; several alerts use the labels they share.
func (s *Service) MatchersFor(instance string, t Target) (alertmanager.Matchers, bool) {
	pol := s.cfg.EffectiveSilencePolicy(instance)
	var labels alertmanager.KV
	group := false
	switch {
	case len(t.Alerts) == 1:
		labels = t.Alerts[0].Labels
	default:
		labels, group = t.CommonLabels, true
		if len(labels) == 0 && len(t.Alerts) > 0 {
			labels = commonLabels(t.Alerts)
		}
	}
	if pol.MatcherMode == config.MatcherModeLabels {
		sub := alertmanager.KV{}
		for _, l := range pol.Labels {
			if v, ok := labels[l]; ok && v != "" {
				sub[l] = v
			}
		}
		labels = sub
	}
	// Alertmanager drops empty labels; an equality matcher on "" would match everything.
	clean := alertmanager.KV{}
	for k, v := range labels {
		if v != "" {
			clean[k] = v
		}
	}
	return alertmanager.FromLabels(clean), group
}

func commonLabels(alerts []alertmanager.Alert) alertmanager.KV {
	out := alertmanager.KV{}
	for k, v := range alerts[0].Labels {
		out[k] = v
	}
	for _, a := range alerts[1:] {
		for k, v := range out {
			if a.Labels[k] != v {
				delete(out, k)
			}
		}
	}
	return out
}

var matchAll = regexp.MustCompile(`^\s*\(?\s*\.[*+]\s*\)?\s*$`)

// CheckSafety rejects matcher sets that could silence everything: empty sets,
// positive matchers that match a missing label (a="", a=~".*"), match-anything
// regexes, and sets without any positive matcher. Negative matchers are allowed
// alongside positive ones.
func CheckSafety(ms alertmanager.Matchers) error {
	if len(ms) == 0 {
		return ErrNoMatchers
	}
	positive := false
	for _, m := range ms {
		if m.IsRegex && m.Equal() && matchAll.MatchString(m.Value) {
			return fmt.Errorf("matcher %s matches any value; refusing", m)
		}
		if m.Equal() && m.MatchesEmpty() {
			return fmt.Errorf("matcher %s matches alerts without that label; refusing", m)
		}
		if m.Equal() {
			positive = true
		}
	}
	if !positive {
		return errors.New("at least one positive (= or =~) matcher is required")
	}
	return nil
}

// NewPlan validates a request and determines whether it needs confirmation.
func (s *Service) NewPlan(instance string, ms alertmanager.Matchers, dur time.Duration, group bool, severities []string) (*Plan, error) {
	if _, err := s.Client(instance); err != nil {
		return nil, err
	}
	pol := s.cfg.EffectiveSilencePolicy(instance)
	if dur < time.Minute {
		return nil, errors.New("duration must be at least 1m")
	}
	if dur > pol.MaxDuration.D() {
		return nil, fmt.Errorf("duration %s exceeds the maximum of %s", config.FormatDuration(dur), config.FormatDuration(pol.MaxDuration.D()))
	}
	if err := CheckSafety(ms); err != nil {
		return nil, err
	}
	p := &Plan{Instance: instance, Matchers: ms.Sorted(), Duration: dur, Group: group}
	for _, m := range ms {
		if m.Name == "alertname" && !m.IsRegex && m.Equal() {
			p.Alertname = m.Value
		}
	}
	if group && pol.ConfirmGroup != nil && *pol.ConfirmGroup {
		p.ConfirmReasons = append(p.ConfirmReasons, "covers every alert in the group")
	}
	if len(ms) < pol.MinMatchers {
		p.ConfirmReasons = append(p.ConfirmReasons, fmt.Sprintf("only %d matcher(s), policy minimum is %d", len(ms), pol.MinMatchers))
	}
	for _, sev := range severities {
		if slices.Contains(pol.ConfirmSeverities, sev) {
			p.ConfirmReasons = append(p.ConfirmReasons, fmt.Sprintf("severity %s", sev))
			break
		}
	}
	if pol.ConfirmAbove != nil && *pol.ConfirmAbove > 0 && dur > pol.ConfirmAbove.D() {
		p.ConfirmReasons = append(p.ConfirmReasons, fmt.Sprintf("longer than %s", config.FormatDuration(pol.ConfirmAbove.D())))
	}
	return p, nil
}

// PlanForTarget builds a plan for a notification target.
func (s *Service) PlanForTarget(instance string, t Target, dur time.Duration) (*Plan, error) {
	ms, group := s.MatchersFor(instance, t)
	var sev []string
	for _, a := range t.Alerts {
		if v := a.Labels["severity"]; v != "" {
			sev = append(sev, v)
		}
	}
	return s.NewPlan(instance, ms, dur, group, sev)
}

func (s *Service) comment(p *Plan, a Actor) string {
	pol := s.cfg.EffectiveSilencePolicy(p.Instance)
	t, err := template.New("c").Option("missingkey=zero").Parse(pol.CommentTemplate)
	if err != nil {
		t = template.Must(template.New("c").Parse(config.DefaultCommentTemplate))
	}
	var b strings.Builder
	data := map[string]any{
		"Actor": a.Display(), "ActorID": a.ID, "Duration": config.FormatDuration(p.Duration),
		"Reason": p.Reason, "Instance": p.Instance, "Alertname": p.Alertname, "Matchers": p.Matchers.String(),
	}
	if err := t.Execute(&b, data); err != nil || strings.TrimSpace(b.String()) == "" {
		return fmt.Sprintf("Silenced from Telegram by %s for %s", a.Display(), config.FormatDuration(p.Duration))
	}
	return b.String()
}

// extendTolerance treats silences ending within this window of the requested end as equivalent.
const extendTolerance = time.Minute

// Apply creates the silence, or reuses/extends an equivalent active one.
func (s *Service) Apply(ctx context.Context, p *Plan, a Actor, messageRef int64) (*Result, error) {
	client, err := s.Client(p.Instance)
	if err != nil {
		return nil, err
	}
	if err := CheckSafety(p.Matchers); err != nil {
		return nil, err
	}
	unlock := s.locks.Lock(p.Instance + "|" + p.Matchers.Key())
	defer unlock()

	now := s.now()
	want := now.Add(p.Duration)
	existing, err := client.ListSilences(ctx, nil)
	s.observe(p.Instance, "list_silences", err)
	if err != nil {
		return nil, err
	}
	var res *Result
	for _, ex := range existing {
		st := ex.State()
		if st != alertmanager.SilenceActive && st != alertmanager.SilencePending {
			continue
		}
		if !ex.Matchers.SameSet(p.Matchers) {
			continue
		}
		if !ex.EndsAt.Before(want.Add(-extendTolerance)) {
			res = &Result{ID: ex.ID, EndsAt: ex.EndsAt, Existing: true}
			break
		}
		upd := ex
		upd.EndsAt = want
		upd.Comment = strings.TrimSpace(ex.Comment + " | extended by " + a.Display())
		newID, err := client.PostSilence(ctx, upd)
		s.observe(p.Instance, "post_silence", err)
		if err != nil {
			s.auditLog(ctx, "silence_extend", p.Instance, a, ex.ID, "error", err, "matchers", p.Matchers.String())
			return nil, err
		}
		if newID != ex.ID {
			_ = s.store.ReplaceSilenceID(ctx, p.Instance, ex.ID, newID)
		}
		res = &Result{ID: newID, EndsAt: want, Extended: true}
		break
	}
	if res == nil {
		sl := alertmanager.Silence{Matchers: p.Matchers, StartsAt: now, EndsAt: want, CreatedBy: a.CreatedBy(), Comment: s.comment(p, a)}
		id, err := client.PostSilence(ctx, sl)
		s.observe(p.Instance, "post_silence", err)
		if err != nil {
			s.auditLog(ctx, "silence_create", p.Instance, a, "", "error", err, "matchers", p.Matchers.String())
			return nil, err
		}
		res = &Result{ID: id, EndsAt: want}
	}
	raw, _ := json.Marshal(p.Matchers)
	if err := s.store.UpsertSilence(ctx, &store.Silence{Instance: p.Instance, ID: res.ID, MessageRef: messageRef,
		Matchers: string(raw), StartsAt: now, EndsAt: res.EndsAt, Actor: a.Display(), State: alertmanager.SilenceActive}); err != nil {
		s.log.Error("track silence", "err", err, "silence_id", res.ID)
	}
	if !res.Existing {
		s.metrics.SilencesCreated.WithLabelValues(p.Instance).Inc()
	}
	action := "silence_create"
	switch {
	case res.Existing:
		action = "silence_existing"
	case res.Extended:
		action = "silence_extend"
	}
	s.auditLog(ctx, action, p.Instance, a, res.ID, "ok", nil, "matchers", p.Matchers.String(),
		"ends_at", res.EndsAt.UTC().Format(time.RFC3339), "duration", config.FormatDuration(p.Duration))
	return res, nil
}

// Unsilence expires silences tracked for a message plus active silences whose
// matchers equal exact. Broader silences are never touched.
func (s *Service) Unsilence(ctx context.Context, instance string, messageRef int64, exact alertmanager.Matchers, a Actor) ([]string, error) {
	client, err := s.Client(instance)
	if err != nil {
		return nil, err
	}
	ids := map[string]bool{}
	tracked, err := s.store.SilencesForMessage(ctx, messageRef, true)
	if err != nil {
		return nil, err
	}
	for _, t := range tracked {
		if t.Instance == instance {
			ids[t.ID] = true
		}
	}
	if len(exact) > 0 {
		all, err := client.ListSilences(ctx, nil)
		s.observe(instance, "list_silences", err)
		if err != nil {
			return nil, err
		}
		for _, sl := range all {
			if (sl.State() == alertmanager.SilenceActive || sl.State() == alertmanager.SilencePending) && sl.Matchers.SameSet(exact) {
				ids[sl.ID] = true
			}
		}
	}
	var expired []string
	var errs []error
	for _, id := range slices.Sorted(maps.Keys(ids)) {
		if err := s.expire(ctx, client, instance, id); err != nil {
			errs = append(errs, err)
			continue
		}
		expired = append(expired, id)
	}
	for _, id := range expired {
		s.auditLog(ctx, "silence_expire", instance, a, id, "ok", nil, "source", "unsilence_button")
	}
	if len(errs) > 0 {
		s.auditLog(ctx, "silence_expire", instance, a, "", "error", errors.Join(errs...), "source", "unsilence_button")
	}
	return expired, errors.Join(errs...)
}

func (s *Service) expire(ctx context.Context, client AMClient, instance, id string) error {
	err := client.ExpireSilence(ctx, id)
	s.observe(instance, "expire_silence", err)
	if err != nil && !alertmanager.IsNotFound(err) && !isAlreadyExpired(err) {
		return err
	}
	if err == nil {
		s.metrics.SilencesExpired.WithLabelValues(instance).Inc()
	}
	if serr := s.store.SetSilenceState(ctx, instance, id, alertmanager.SilenceExpired, s.now()); serr != nil {
		s.log.Error("update tracked silence", "err", serr)
	}
	return nil
}

func isAlreadyExpired(err error) bool {
	return err != nil && strings.Contains(err.Error(), "already expired")
}

// Expire expires one silence by ID (the /unsilence command).
func (s *Service) Expire(ctx context.Context, instance, id string, a Actor) error {
	client, err := s.Client(instance)
	if err != nil {
		return err
	}
	if err := s.expire(ctx, client, instance, id); err != nil {
		s.auditLog(ctx, "silence_expire", instance, a, id, "error", err, "source", "command")
		return err
	}
	s.auditLog(ctx, "silence_expire", instance, a, id, "ok", nil, "source", "command")
	return nil
}

// Change describes a tracked silence whose state changed during reconciliation.
type Change struct {
	Silence store.Silence
	Expired bool
}

// Reconcile compares tracked silences with Alertmanager and returns those that
// expired or changed end time since the last run.
func (s *Service) Reconcile(ctx context.Context) ([]Change, error) {
	tracked, err := s.store.ActiveSilences(ctx)
	if err != nil {
		return nil, err
	}
	var changes []Change
	var errs []error
	for _, t := range tracked {
		client, ok := s.clients[t.Instance]
		if !ok {
			continue
		}
		sl, err := client.GetSilence(ctx, t.ID)
		s.observe(t.Instance, "get_silence", err)
		if err != nil && !alertmanager.IsNotFound(err) {
			errs = append(errs, fmt.Errorf("%s/%s: %w", t.Instance, t.ID, err))
			continue
		}
		now := s.now()
		switch {
		case err != nil || sl.State() == alertmanager.SilenceExpired || (!sl.EndsAt.IsZero() && !sl.EndsAt.After(now)):
			end := now
			if sl != nil && !sl.EndsAt.IsZero() {
				end = sl.EndsAt
			}
			if err := s.store.SetSilenceState(ctx, t.Instance, t.ID, alertmanager.SilenceExpired, end); err != nil {
				errs = append(errs, err)
				continue
			}
			t.State, t.EndsAt = alertmanager.SilenceExpired, end
			changes = append(changes, Change{Silence: t, Expired: true})
		case !sl.EndsAt.Equal(t.EndsAt) && sl.EndsAt.Sub(t.EndsAt).Abs() > time.Second:
			if err := s.store.SetSilenceState(ctx, t.Instance, t.ID, sl.State(), sl.EndsAt); err != nil {
				errs = append(errs, err)
				continue
			}
			t.EndsAt = sl.EndsAt
			changes = append(changes, Change{Silence: t})
		}
	}
	return changes, errors.Join(errs...)
}

func (s *Service) auditLog(ctx context.Context, action, instance string, a Actor, silenceID, result string, err error, kv ...any) {
	args := []any{"audit", true, "action", action, "instance", instance, "actor", a.Display(), "actor_id", a.ID,
		"silence_id", silenceID, "result", result}
	if err != nil {
		args = append(args, "error", err.Error())
	}
	args = append(args, kv...)
	s.audit.InfoContext(ctx, "audit", args...)
}

// AuditLog records an audit event for actions outside the service (ack, denials).
func (s *Service) AuditLog(ctx context.Context, action, instance string, a Actor, result string, kv ...any) {
	s.auditLog(ctx, action, instance, a, "", result, nil, kv...)
}

// KeyedMutex serializes work per key.
type KeyedMutex struct {
	mu sync.Mutex
	m  map[string]*keyedEntry
}

type keyedEntry struct {
	mu   sync.Mutex
	refs int
}

// Lock acquires the lock for key and returns the unlock function.
func (k *KeyedMutex) Lock(key string) func() {
	k.mu.Lock()
	if k.m == nil {
		k.m = map[string]*keyedEntry{}
	}
	e, ok := k.m[key]
	if !ok {
		e = &keyedEntry{}
		k.m[key] = e
	}
	e.refs++
	k.mu.Unlock()
	e.mu.Lock()
	return func() {
		e.mu.Unlock()
		k.mu.Lock()
		e.refs--
		if e.refs == 0 {
			delete(k.m, key)
		}
		k.mu.Unlock()
	}
}
