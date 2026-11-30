package silence

import (
	"context"
	"io"
	"log/slog"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/trungdlp/alertmanager-telegram-bot/internal/alertmanager"
	"github.com/trungdlp/alertmanager-telegram-bot/internal/config"
	"github.com/trungdlp/alertmanager-telegram-bot/internal/metrics"
	"github.com/trungdlp/alertmanager-telegram-bot/internal/store"
	"github.com/trungdlp/alertmanager-telegram-bot/internal/testutil"
)

func setup(t *testing.T, mutate func(*config.Config)) (*Service, *testutil.FakeAM, *store.Store) {
	t.Helper()
	am := testutil.NewFakeAM()
	t.Cleanup(am.Close)
	b := true
	above := config.Duration(24 * time.Hour)
	cfg := &config.Config{
		SilencePolicy: config.SilencePolicy{MatcherMode: config.MatcherModeExact, MinMatchers: 2,
			MaxDuration: config.Duration(7 * 24 * time.Hour), ConfirmSeverities: []string{"critical"}, ConfirmGroup: &b,
			ConfirmAbove: &above, CommentTemplate: config.DefaultCommentTemplate},
		Alertmanagers: []config.Alertmanager{{Name: "prod", URL: am.Server.URL}},
	}
	if mutate != nil {
		mutate(cfg)
	}
	client, err := alertmanager.NewClient(alertmanager.ClientOptions{URL: am.Server.URL})
	if err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(filepath.Join(t.TempDir(), "s.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	return New(cfg, map[string]AMClient{"prod": client}, st, metrics.New(), log, log), am, st
}

var actor = Actor{ID: 7, Username: "alice"}

func alert(labels map[string]string) alertmanager.Alert {
	return alertmanager.Alert{Status: "firing", Labels: labels, Fingerprint: "f"}
}

func TestMatchersForPolicies(t *testing.T) {
	svc, _, _ := setup(t, nil)
	one := Target{Alerts: []alertmanager.Alert{alert(map[string]string{"alertname": "A", "instance": "x", "empty": ""})}}
	ms, group := svc.MatchersFor("prod", one)
	if group || ms.String() != `{alertname="A", instance="x"}` {
		t.Fatalf("exact: %s group=%v", ms, group)
	}
	multi := Target{Alerts: []alertmanager.Alert{
		alert(map[string]string{"alertname": "A", "job": "j", "instance": "1"}),
		alert(map[string]string{"alertname": "A", "job": "j", "instance": "2"}),
	}}
	ms, group = svc.MatchersFor("prod", multi)
	if !group || ms.String() != `{alertname="A", job="j"}` {
		t.Fatalf("group: %s", ms)
	}
	svc, _, _ = setup(t, func(c *config.Config) {
		c.SilencePolicy.MatcherMode = config.MatcherModeLabels
		c.SilencePolicy.Labels = []string{"alertname", "instance", "missing"}
	})
	ms, _ = svc.MatchersFor("prod", one)
	if ms.String() != `{alertname="A", instance="x"}` {
		t.Fatalf("labels mode: %s", ms)
	}
}

func TestCheckSafety(t *testing.T) {
	bad := []string{``, `a=""`, `a!="x"`, `a=~""`, `a=~".*"`, `a=~".+"`, `a=~"(.*)"`, `a!="x" b!~"y"`}
	for _, s := range bad {
		ms, _ := alertmanager.ParseMatchers(s)
		if err := CheckSafety(ms); err == nil {
			t.Errorf("%q should be rejected", s)
		}
	}
	ok, _ := alertmanager.ParseMatchers(`alertname="A" env!="dev" job=~"api|web"`)
	if err := CheckSafety(ok); err != nil {
		t.Fatal(err)
	}
}

func TestPlanConfirmationReasons(t *testing.T) {
	svc, _, _ := setup(t, nil)
	two := Target{Alerts: []alertmanager.Alert{alert(map[string]string{"alertname": "A", "instance": "x", "severity": "warning"})}}
	p, err := svc.PlanForTarget("prod", two, time.Hour)
	if err != nil || p.NeedsConfirmation() {
		t.Fatalf("plain plan: %+v %v", p, err)
	}
	crit := Target{Alerts: []alertmanager.Alert{alert(map[string]string{"alertname": "A", "instance": "x", "severity": "critical"})}}
	p, _ = svc.PlanForTarget("prod", crit, 48*time.Hour)
	if len(p.ConfirmReasons) != 2 {
		t.Fatalf("reasons: %v", p.ConfirmReasons)
	}
	few := Target{Alerts: []alertmanager.Alert{alert(map[string]string{"alertname": "A"})}}
	if p, _ = svc.PlanForTarget("prod", few, time.Hour); !p.NeedsConfirmation() {
		t.Fatal("min_matchers should require confirmation")
	}
	if _, err := svc.PlanForTarget("prod", two, 8*24*time.Hour); err == nil || !strings.Contains(err.Error(), "exceeds") {
		t.Fatalf("max duration: %v", err)
	}
	if _, err := svc.PlanForTarget("prod", two, 30*time.Second); err == nil {
		t.Fatal("min duration")
	}
	if _, err := svc.PlanForTarget("nope", two, time.Hour); err == nil {
		t.Fatal("unknown instance")
	}
	if _, err := svc.PlanForTarget("prod", Target{Alerts: []alertmanager.Alert{alert(map[string]string{})}}, time.Hour); err == nil {
		t.Fatal("empty matchers must be rejected")
	}
}

func TestApplyCreateExistingExtend(t *testing.T) {
	svc, am, st := setup(t, nil)
	ctx := context.Background()
	tgt := Target{Alerts: []alertmanager.Alert{alert(map[string]string{"alertname": "A", "instance": "x"})}}
	p, _ := svc.PlanForTarget("prod", tgt, time.Hour)
	r1, err := svc.Apply(ctx, p, actor, 11)
	if err != nil || r1.Existing || r1.Extended {
		t.Fatalf("create: %+v %v", r1, err)
	}
	act := am.Active()
	if len(act) != 1 || !strings.Contains(act[0].CreatedBy, "@alice") || !strings.Contains(act[0].Comment, "@alice") {
		t.Fatalf("silence: %+v", act)
	}
	// Same request again: no new silence.
	r2, _ := svc.Apply(ctx, p, actor, 11)
	if !r2.Existing || r2.ID != r1.ID || am.Posts != 1 {
		t.Fatalf("existing: %+v posts=%d", r2, am.Posts)
	}
	// Longer request: extend in place.
	p4, _ := svc.PlanForTarget("prod", tgt, 4*time.Hour)
	r3, _ := svc.Apply(ctx, p4, actor, 11)
	if !r3.Extended || r3.ID != r1.ID || len(am.Active()) != 1 {
		t.Fatalf("extend: %+v", r3)
	}
	tracked, _ := st.SilencesForMessage(ctx, 11, true)
	if len(tracked) != 1 || tracked[0].EndsAt.Before(time.Now().Add(3*time.Hour)) {
		t.Fatalf("tracked: %+v", tracked)
	}
}

func TestApplyConcurrentSingleSilence(t *testing.T) {
	svc, am, _ := setup(t, nil)
	tgt := Target{Alerts: []alertmanager.Alert{alert(map[string]string{"alertname": "A", "instance": "x"})}}
	p, _ := svc.PlanForTarget("prod", tgt, time.Hour)
	var wg sync.WaitGroup
	for i := 0; i < 25; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := svc.Apply(context.Background(), p, actor, 1); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	if n := len(am.Silences()); n != 1 {
		t.Fatalf("%d silences created", n)
	}
}

func TestUnsilenceOnlyExact(t *testing.T) {
	svc, am, _ := setup(t, nil)
	ctx := context.Background()
	now := time.Now()
	exact := alertmanager.FromLabels(alertmanager.KV{"alertname": "A", "instance": "x"})
	broad := alertmanager.FromLabels(alertmanager.KV{"alertname": "A"})
	idExact := am.AddSilence(alertmanager.Silence{Matchers: exact, StartsAt: now, EndsAt: now.Add(time.Hour)})
	idBroad := am.AddSilence(alertmanager.Silence{Matchers: broad, StartsAt: now, EndsAt: now.Add(time.Hour)})
	ids, err := svc.Unsilence(ctx, "prod", 99, exact, actor)
	if err != nil || len(ids) != 1 || ids[0] != idExact {
		t.Fatalf("%v %v", ids, err)
	}
	for _, s := range am.Silences() {
		if s.ID == idBroad && s.State() != alertmanager.SilenceActive {
			t.Fatal("broad silence must not be touched")
		}
	}
	// Second call: nothing left.
	if ids, _ := svc.Unsilence(ctx, "prod", 99, exact, actor); len(ids) != 0 {
		t.Fatal("idempotent")
	}
}

func TestAlertmanagerErrorsSurface(t *testing.T) {
	svc, am, _ := setup(t, nil)
	am.FailWith = 503
	tgt := Target{Alerts: []alertmanager.Alert{alert(map[string]string{"alertname": "A", "instance": "x"})}}
	p, _ := svc.PlanForTarget("prod", tgt, time.Hour)
	_, err := svc.Apply(context.Background(), p, actor, 1)
	if err == nil || !strings.Contains(err.Error(), "503") || !strings.Contains(err.Error(), "injected failure") {
		t.Fatalf("got %v", err)
	}
}

func TestReconcile(t *testing.T) {
	svc, am, st := setup(t, nil)
	ctx := context.Background()
	tgt := Target{Alerts: []alertmanager.Alert{alert(map[string]string{"alertname": "A", "instance": "x"})}}
	p, _ := svc.PlanForTarget("prod", tgt, time.Hour)
	r, _ := svc.Apply(ctx, p, actor, 5)
	if ch, err := svc.Reconcile(ctx); err != nil || len(ch) != 0 {
		t.Fatalf("no change expected: %v %v", ch, err)
	}
	am.ExpireExternally(r.ID)
	ch, err := svc.Reconcile(ctx)
	if err != nil || len(ch) != 1 || !ch[0].Expired || ch[0].Silence.MessageRef != 5 {
		t.Fatalf("%+v %v", ch, err)
	}
	if act, _ := st.ActiveSilences(ctx); len(act) != 0 {
		t.Fatal("should be marked expired")
	}
}

func TestCommentTemplate(t *testing.T) {
	svc, am, _ := setup(t, func(c *config.Config) {
		c.SilencePolicy.CommentTemplate = "{{ .Actor }}|{{ .Duration }}|{{ .Reason }}|{{ .Instance }}"
	})
	ms, _ := alertmanager.ParseMatchers(`alertname="A" instance="x"`)
	p, _ := svc.NewPlan("prod", ms, 90*time.Minute, false, nil)
	p.Reason = "maint"
	if _, err := svc.Apply(context.Background(), p, actor, 0); err != nil {
		t.Fatal(err)
	}
	if c := am.Active()[0].Comment; c != "@alice|1h30m|maint|prod" {
		t.Fatalf("comment %q", c)
	}
}
