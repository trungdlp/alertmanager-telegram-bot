package integration

import (
	"strings"
	"testing"
	"time"

	"github.com/trungdlp/alertmanager-telegram-bot/internal/alertmanager"
	"github.com/trungdlp/alertmanager-telegram-bot/internal/config"
)

func lastSent(e *env) string {
	msgs := e.tg.Calls("sendMessage")
	if len(msgs) == 0 {
		return ""
	}
	return msgs[len(msgs)-1].Params["text"]
}

func TestCommandsBasic(t *testing.T) {
	e := newEnv(t, nil)
	e.say(userOp, chatOps, "/help@am_test_bot", 0)
	if !strings.Contains(lastSent(e), "Commands") {
		t.Fatal("help")
	}
	n := len(e.tg.Calls("sendMessage"))
	e.say(userOp, chatOps, "/help@other_bot", 0)
	if len(e.tg.Calls("sendMessage")) != n {
		t.Fatal("command for another bot must be ignored")
	}
	e.say(userViewer, chatOps, "/whoami", 0)
	if s := lastSent(e); !strings.Contains(s, "User ID: <code>3</code>") || !strings.Contains(s, "viewer") {
		t.Fatalf("whoami: %s", s)
	}
	// Unknown private chat: only /start and /whoami answer.
	e.say(9999, 9999, "/whoami", 0)
	if s := lastSent(e); !strings.Contains(s, "not in the allowlist") {
		t.Fatalf("private whoami: %s", s)
	}
	n = len(e.tg.Calls("sendMessage"))
	e.say(9999, 9999, "/alerts", 0)
	e.say(userAdmin, -777, "/alerts", 0)
	if len(e.tg.Calls("sendMessage")) != n {
		t.Fatal("commands from unknown chats must be ignored")
	}
	e.say(userViewer, chatOps, "/status", 0)
	if s := lastSent(e); !strings.Contains(s, "prod") || !strings.Contains(s, "0.28.0") {
		t.Fatalf("status: %s", s)
	}
	e.say(userNobody, chatOps, "/status", 0)
	if s := lastSent(e); !strings.Contains(s, "no role") {
		t.Fatalf("status nobody: %s", s)
	}
	e.say(userOp, chatOps, "/version", 0)
	if !strings.Contains(lastSent(e), "alertmanager-telegram-bot") {
		t.Fatal("version")
	}
}

func TestAlertsAndSilencesPagination(t *testing.T) {
	e := newEnv(t, nil)
	now := time.Now()
	for i := 0; i < 20; i++ {
		e.am.Alerts = append(e.am.Alerts, alertmanager.GettableAlert{
			Labels:      alertmanager.KV{"alertname": "A<b>", "instance": itoa(int64(i)), "severity": "critical"},
			Annotations: alertmanager.KV{"summary": "sum & more"}, StartsAt: now.Add(-time.Duration(i) * time.Minute),
			Fingerprint: itoa(int64(i)),
		})
		e.am.AddSilence(alertmanager.Silence{Matchers: alertmanager.FromLabels(alertmanager.KV{"alertname": "A", "instance": itoa(int64(i))}),
			StartsAt: now, EndsAt: now.Add(time.Hour), CreatedBy: "x", Comment: "c"})
	}
	e.say(userViewer, chatOps, "/alerts", 0)
	msgs := e.tg.Calls("sendMessage")
	list := msgs[len(msgs)-1]
	if s := list.Params["text"]; !strings.Contains(s, "20 (page 1/3)") || !strings.Contains(s, "A&lt;b&gt;") {
		t.Fatalf("alerts: %s", s)
	}
	e.press(userViewer, chatOps, 999, button(t, list, "Next"))
	if s := lastEdit(e).Params["text"]; !strings.Contains(s, "page 2/3") {
		t.Fatalf("page 2: %s", s)
	}
	e.press(userNobody, chatOps, 999, button(t, list, "Next"))
	if strings.Contains(lastEdit(e).Params["text"], "page 2/3") && len(e.tg.Calls("editMessageText")) > 1 {
		// nobody must not get a new page rendered
		t.Fatal("pagination must check permissions")
	}
	e.say(userViewer, chatOps, "/silences", 0)
	if s := lastSent(e); !strings.Contains(s, "Silences</b> on prod: 20") {
		t.Fatalf("silences: %s", s)
	}
	e.say(userViewer, chatOps, `/alerts instance="3"`, 0)
	if s := lastSent(e); !strings.Contains(s, "Filter") {
		t.Fatalf("filter: %s", s)
	}
	e.say(userViewer, chatOps, `/alerts bad matcher`, 0)
	if s := lastSent(e); !strings.Contains(s, "❌") {
		t.Fatalf("bad filter: %s", s)
	}
}

func TestSilenceAndUnsilenceCommands(t *testing.T) {
	e := newEnv(t, nil)
	e.say(userViewer, chatOps, `/silence 2h alertname="X" job="y"`, 0)
	if !strings.Contains(lastSent(e), "not allowed") {
		t.Fatal("viewer must be denied")
	}
	e.say(userOp, chatOps, `/silence 2h alertname=~".*"`, 0)
	if !strings.Contains(lastSent(e), "any value") {
		t.Fatalf("unsafe matcher: %s", lastSent(e))
	}
	e.say(userOp, chatOps, `/silence 30d alertname="X" job="y"`, 0)
	if !strings.Contains(lastSent(e), "exceeds") {
		t.Fatal("max duration")
	}
	e.say(userOp, chatOps, `/silence 2h alertname="X" job="y" -- planned maintenance`, 0)
	msgs := e.tg.Calls("sendMessage")
	confirm := msgs[len(msgs)-1]
	if !strings.Contains(confirm.Params["text"], "Confirm silence") || !strings.Contains(confirm.Params["text"], "planned maintenance") {
		t.Fatalf("confirm: %s", confirm.Params["text"])
	}
	if len(e.am.Silences()) != 0 {
		t.Fatal("must wait for confirmation")
	}
	ans := e.press(userOp, chatOps, 900, button(t, confirm, "Silence 2h"))
	act := e.am.Active()
	if len(act) != 1 || !strings.Contains(act[0].Comment, "planned maintenance") || ans.Params["show_alert"] == "true" {
		t.Fatalf("silence command: %+v %v", act, ans.Params)
	}
	id := act[0].ID

	e.say(userOp, chatOps, "/unsilence "+id, 0)
	if !strings.Contains(lastSent(e), "admin") {
		t.Fatal("operator must not expire arbitrary silences")
	}
	e.say(userAdmin, chatOps, "/unsilence "+id, 0)
	msgs = e.tg.Calls("sendMessage")
	confirm = msgs[len(msgs)-1]
	if !strings.Contains(confirm.Params["text"], "Expire silence") {
		t.Fatalf("unsilence confirm: %s", confirm.Params["text"])
	}
	ans = e.press(userOp, chatOps, 901, button(t, confirm, "Expire"))
	if !strings.Contains(ans.Params["text"], "not allowed") || len(e.am.Active()) != 1 {
		t.Fatal("confirmation must re-check permission")
	}
	e.press(userAdmin, chatOps, 901, button(t, confirm, "Expire"))
	if len(e.am.Active()) != 0 {
		t.Fatal("silence not expired")
	}
	e.say(userAdmin, chatOps, "/unsilence "+id, 0)
	if !strings.Contains(lastSent(e), "already expired") {
		t.Fatal("already expired")
	}
	e.say(userAdmin, chatOps, "/unsilence does-not-exist", 0)
	if !strings.Contains(lastSent(e), "404") {
		t.Fatalf("missing: %s", lastSent(e))
	}
}

func TestMultiInstance(t *testing.T) {
	e := newEnv(t, func(c *config.Config) {
		second := c.Alertmanagers[0]
		second.Name = "staging"
		second.RBAC = &config.RBAC{Users: map[string]string{"2": "viewer"}}
		c.Alertmanagers = append(c.Alertmanagers, second)
	})
	e.say(userOp, chatOps, `/silence 2h alertname="X" job="y"`, 0)
	if !strings.Contains(lastSent(e), "--instance") {
		t.Fatalf("must require --instance: %s", lastSent(e))
	}
	e.say(userOp, chatOps, `/silence --instance staging 2h alertname="X" job="y"`, 0)
	if !strings.Contains(lastSent(e), "not allowed") {
		t.Fatalf("per-instance override: %s", lastSent(e))
	}
	e.say(userOp, chatOps, "/alerts", 0)
	msgs := e.tg.Calls("sendMessage")
	sel := msgs[len(msgs)-1]
	if !strings.Contains(sel.Params["text"], "Choose") {
		t.Fatalf("selector: %s", sel.Params["text"])
	}
	e.press(userOp, chatOps, 950, button(t, sel, "staging"))
	if s := lastEdit(e).Params["text"]; !strings.Contains(s, "on staging") {
		t.Fatalf("selected: %s", s)
	}
	// Webhook to the second instance works and buttons are bound to it.
	if code := e.post("/webhook/staging", fixture(t, "firing.json"), hookToken); code != 202 {
		t.Fatal(code)
	}
	if code := e.post("/webhook", fixture(t, "firing.json"), hookToken); code != 404 {
		t.Fatalf("ambiguous /webhook must 404, got %d", code)
	}
}

func TestReviewFixes(t *testing.T) {
	e := newEnv(t, nil)
	// /whoami answers in a group that is not configured yet.
	e.say(userNobody, -4242, "/whoami", 0)
	if s := lastSent(e); !strings.Contains(s, "-4242") || !strings.Contains(s, "not in the allowlist") {
		t.Fatalf("whoami in unknown group: %s", s)
	}
	// Quoted values keep their spacing and " -- " inside a value is not the reason separator.
	e.say(userOp, chatOps, `/silence 2h alertname="A  B" msg="x -- y" -- real reason`, 0)
	msgs := e.tg.Calls("sendMessage")
	confirm := msgs[len(msgs)-1]
	if !strings.Contains(confirm.Params["text"], "A  B") || !strings.Contains(confirm.Params["text"], "Reason: real reason") {
		t.Fatalf("parse: %s", confirm.Params["text"])
	}
	// A viewer cannot cancel someone else's confirmation.
	ans := e.press(userViewer, chatOps, 800, button(t, confirm, "Cancel"))
	if !strings.Contains(ans.Params["text"], "not allowed") {
		t.Fatalf("viewer cancel: %v", ans.Params)
	}
	e.press(userOp, chatOps, 800, button(t, confirm, "Silence 2h"))
	act := e.am.Active()
	if len(act) != 1 || act[0].Matchers.String() != `{alertname="A  B", msg="x -- y"}` {
		t.Fatalf("silence: %+v", act)
	}
}

func TestResolvedNewModeRetiresFiringMessage(t *testing.T) {
	e := newEnv(t, func(c *config.Config) { c.Destinations[0].ResolvedMode = config.ResolvedNew })
	sent := e.deliver("firing.json", 1)[0]
	e.deliver("resolved.json", 1)
	edits := e.tg.WaitFor("editMessageText", 1, 2*time.Second)
	if len(edits) != 1 || hasButton(edits[0], "1h") || !strings.Contains(edits[0].Params["text"], "Resolved") {
		t.Fatalf("firing message not retired: %+v", edits)
	}
	ans := e.press(userOp, chatOps, 101, button(t, sent, "🔕 1h"))
	if !strings.Contains(ans.Params["text"], "Nothing is firing") && ans.Params["show_alert"] != "true" {
		t.Fatalf("stale button acted: %v", ans.Params)
	}
	if len(e.am.Silences()) != 0 {
		t.Fatal("stale button created a silence")
	}
}

func TestAlertsHidesNoopReceivers(t *testing.T) {
	e := newEnv(t, nil)
	now := time.Now()
	recv := func(names ...string) []alertmanager.Receiver {
		var out []alertmanager.Receiver
		for _, n := range names {
			out = append(out, alertmanager.Receiver{Name: n})
		}
		return out
	}
	e.am.Alerts = []alertmanager.GettableAlert{
		{Labels: alertmanager.KV{"alertname": "Watchdog"}, StartsAt: now, Fingerprint: "1", Receivers: recv("null")},
		{Labels: alertmanager.KV{"alertname": "HighCPU"}, StartsAt: now, Fingerprint: "2", Receivers: recv("telegram")},
		{Labels: alertmanager.KV{"alertname": "Mixed"}, StartsAt: now, Fingerprint: "3", Receivers: recv("null", "urgent")},
	}
	e.say(userViewer, chatOps, "/alerts", 0)
	s := lastSent(e)
	if strings.Contains(s, "Watchdog") || !strings.Contains(s, "HighCPU") || !strings.Contains(s, "Mixed") ||
		!strings.Contains(s, "on prod: 2") || !strings.Contains(s, "1 routed only to no-op receivers hidden") {
		t.Fatalf("/alerts: %s", s)
	}
	// Pagination keeps the filter.
	msgs := e.tg.Calls("sendMessage")
	e.press(userViewer, chatOps, 990, button(t, msgs[len(msgs)-1], "🔄"))
	if strings.Contains(lastEdit(e).Params["text"], "Watchdog") {
		t.Fatal("refresh must keep hiding")
	}
	for _, cmd := range []string{"/alerts --all", "/alerts --all --instance prod", "/alerts --instance prod --all"} {
		e.say(userViewer, chatOps, cmd, 0)
		if s := lastSent(e); !strings.Contains(s, "Watchdog") || !strings.Contains(s, "on prod: 3") || strings.Contains(s, "hidden") {
			t.Fatalf("%s: %s", cmd, s)
		}
	}
	// Disabled hiding shows everything.
	e2 := newEnv(t, func(c *config.Config) { c.Commands.HiddenReceivers = []string{} })
	e2.am.Alerts = e.am.Alerts
	e2.say(userViewer, chatOps, "/alerts", 0)
	if !strings.Contains(lastSent(e2), "Watchdog") {
		t.Fatal("hidden_receivers: [] must show all alerts")
	}
}
