package integration

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/trungdlp/alertmanager-telegram-bot/internal/alertmanager"
	"github.com/trungdlp/alertmanager-telegram-bot/internal/config"
	"github.com/trungdlp/alertmanager-telegram-bot/internal/testutil"
)

func TestSilenceUnsilenceResolveFlow(t *testing.T) {
	off := false
	e := newEnv(t, func(c *config.Config) { c.Destinations[0].SkipResolvedIfSilenced = &off })
	sent := e.deliver("firing.json", 1)[0]
	if sent.Int("chat_id") != chatOps || !strings.Contains(sent.Params["text"], "HighCPU") || sent.Params["parse_mode"] != "HTML" {
		t.Fatalf("unexpected message: %v", sent.Params)
	}
	if !strings.HasPrefix(button(t, sent, "Runbook"), "https://runbooks.example.com") ||
		!strings.HasPrefix(button(t, sent, "Alertmanager"), "https://am.example.com/#/alerts?filter=") {
		t.Fatal("link buttons")
	}
	if hasButton(sent, "Unsilence") {
		t.Fatal("unsilence must not show before a silence exists")
	}
	msgID := int(sent.Int("message_id"))
	if msgID == 0 {
		// The fake returns the ID in the response, not the request; read it from the edit target later.
		msgID = 101
	}

	ans := e.press(userOp, chatOps, msgID, button(t, sent, "🔕 1h"))
	if ans.Params["show_alert"] == "true" {
		t.Fatalf("silence failed: %v\n%s", ans.Params, e.logs.String())
	}
	act := e.am.Active()
	if len(act) != 1 {
		t.Fatalf("expected 1 active silence, got %d", len(act))
	}
	want := `{alertname="HighCPU", instance="db1:9100", job="node", severity="warning"}`
	if act[0].Matchers.String() != want {
		t.Fatalf("matchers %s", act[0].Matchers)
	}
	if d := time.Until(act[0].EndsAt); d < 59*time.Minute || d > 61*time.Minute {
		t.Fatalf("duration %v", d)
	}
	edit := lastEdit(e)
	if !strings.Contains(edit.Params["text"], "Silenced by @user2") || !hasButton(edit, "Unsilence") {
		t.Fatalf("edit after silence: %v", edit.Params)
	}

	// Unsilence from the button.
	ans = e.press(userOp, chatOps, msgID, button(t, edit, "Unsilence"))
	if !strings.Contains(ans.Params["text"], "Expired 1") {
		t.Fatalf("unsilence answer: %v", ans.Params)
	}
	if len(e.am.Active()) != 0 {
		t.Fatal("silence not expired in Alertmanager")
	}
	edit = lastEdit(e)
	if !strings.Contains(edit.Params["text"], "has ended") || hasButton(edit, "Unsilence") {
		t.Fatalf("edit after unsilence: %v", edit.Params["text"])
	}

	// Resolve: a reply is sent and the firing message loses its keyboard.
	edits := len(e.tg.Calls("editMessageText"))
	res := e.deliver("resolved.json", 1)[0]
	if !strings.Contains(res.Params["text"], "RESOLVED") || !strings.Contains(res.Params["reply_parameters"], fmt.Sprint(msgID)) {
		t.Fatalf("resolved message: %v", res.Params)
	}
	if res.Keyboard() != nil {
		t.Fatal("resolved message must not have buttons")
	}
	e.tg.WaitFor("editMessageText", edits+1, 2*time.Second)
	edit = lastEdit(e)
	if !strings.Contains(edit.Params["text"], "✅ Resolved") || hasButton(edit, "1h") {
		t.Fatalf("firing message after resolve: %v", edit.Params)
	}
}

func TestResolvedEditMode(t *testing.T) {
	e := newEnv(t, func(c *config.Config) { c.Destinations[0].ResolvedMode = config.ResolvedEdit })
	e.deliver("firing.json", 1)
	e.post("/webhook/prod", fixture(t, "resolved.json"), hookToken)
	edits := e.tg.WaitFor("editMessageText", 1, 3*time.Second)
	if len(edits) != 1 || !strings.Contains(edits[0].Params["text"], "RESOLVED") {
		t.Fatalf("edit mode: %+v", edits)
	}
	if n := len(e.tg.Calls("sendMessage")); n != 1 {
		t.Fatalf("edit mode must not send a new message, sent %d", n)
	}
}

func TestSkipResolvedIfSilenced(t *testing.T) {
	e := newEnv(t, nil) // skip_resolved_if_silenced defaults to true
	sent := e.deliver("firing.json", 1)[0]
	if ans := e.press(userOp, chatOps, 101, button(t, sent, "🔕 1h")); ans.Params["show_alert"] == "true" {
		t.Fatalf("silence failed: %v", ans.Params)
	}
	// The silence ends before the group resolves; it still counts.
	e.press(userOp, chatOps, 101, button(t, lastEdit(e), "Unsilence"))
	edits := len(e.tg.Calls("editMessageText"))
	e.post("/webhook/prod", fixture(t, "resolved.json"), hookToken)
	calls := e.tg.WaitFor("editMessageText", edits+1, 3*time.Second)
	if len(calls) != edits+1 {
		t.Fatalf("expected the firing message to be retired, edits %d", len(calls)-edits)
	}
	if edit := lastEdit(e); !strings.Contains(edit.Params["text"], "✅ Resolved") || hasButton(edit, "1h") {
		t.Fatalf("firing message after resolve: %v", edit.Params)
	}
	if n := len(e.tg.Calls("sendMessage")); n != 1 {
		t.Fatalf("no resolved message may be sent, sent %d", n-1)
	}

	// Without a silence the resolved notification is delivered as usual.
	e2 := newEnv(t, nil)
	e2.deliver("firing.json", 1)
	if res := e2.deliver("resolved.json", 1)[0]; !strings.Contains(res.Params["text"], "RESOLVED") {
		t.Fatalf("resolved message: %v", res.Params)
	}
}

func TestPermissionsAndForgedCallbacks(t *testing.T) {
	e := newEnv(t, nil)
	sent := e.deliver("firing.json", 1)[0]
	data := button(t, sent, "🔕 1h")

	ans := e.press(userViewer, chatOps, 101, data)
	if ans.Params["show_alert"] != "true" || !strings.Contains(ans.Params["text"], "not allowed") {
		t.Fatalf("viewer: %v", ans.Params)
	}
	ans = e.press(userNobody, chatOps, 101, data)
	if !strings.Contains(ans.Params["text"], "not allowed") {
		t.Fatalf("nobody: %v", ans.Params)
	}
	ans = e.press(userAdmin, chatOps, 101, "v1:AAAAAAAAAAAA:s:1h")
	if !strings.Contains(ans.Params["text"], "expired") {
		t.Fatalf("forged token: %v", ans.Params)
	}
	ans = e.press(userAdmin, chatOps, 101, "garbage")
	if !strings.Contains(ans.Params["text"], "Unknown") {
		t.Fatalf("garbage: %v", ans.Params)
	}
	// A valid token replayed in another (allowed) chat.
	e.cfg.RBAC.Chats = append(e.cfg.RBAC.Chats, chatOther)
	e2 := newEnv(t, func(c *config.Config) { c.RBAC.Chats = []int64{chatOther} })
	sent2 := e2.deliver("firing.json", 1)[0]
	ans = e2.press(userAdmin, chatOther, 101, button(t, sent2, "🔕 1h"))
	if !strings.Contains(ans.Params["text"], "does not belong") {
		t.Fatalf("chat mismatch: %v", ans.Params)
	}
	// Unknown chat: rejected before token lookup.
	ans = e.press(userAdmin, -9999, 101, data)
	if !strings.Contains(ans.Params["text"], "not allowed") {
		t.Fatalf("unknown chat: %v", ans.Params)
	}
	if n := len(e.am.Silences()) + len(e2.am.Silences()); n != 0 {
		t.Fatalf("no silence may be created, got %d", n)
	}
	// Replaying the same callback query ID is ignored.
	before := len(e.tg.Calls("answerCallbackQuery"))
	u := testutil.CallbackUpdate("dup", userAdmin, chatOps, 101, button(t, sent, "Ack"))
	e.handler.Handle(t.Context(), u)
	e.handler.Handle(t.Context(), u)
	if got := len(e.tg.Calls("answerCallbackQuery")) - before; got != 1 {
		t.Fatalf("replayed callback answered %d times", got)
	}
}

func TestConfirmationFlowForGroupAndCritical(t *testing.T) {
	e := newEnv(t, nil)
	sent := e.deliver("grouped.json", 1)[0]
	ans := e.press(userOp, chatOps, 101, button(t, sent, "🔕 1h"))
	if !strings.Contains(ans.Params["text"], "confirm") {
		t.Fatalf("expected confirmation: %v", ans.Params)
	}
	if len(e.am.Silences()) != 0 {
		t.Fatal("silence created before confirmation")
	}
	confirm := e.tg.Calls("sendMessage")
	cmsg := confirm[len(confirm)-1]
	text := cmsg.Params["text"]
	if !strings.Contains(text, `alertname=&#34;DiskFull&#34;`) || !strings.Contains(text, "every alert in the group") ||
		!strings.Contains(text, "severity critical") {
		t.Fatalf("confirmation text: %s", text)
	}
	data := button(t, cmsg, "Silence 1h")
	ans = e.press(userOp, chatOps, 555, data)
	if ans.Params["show_alert"] == "true" {
		t.Fatalf("confirm failed: %v", ans.Params)
	}
	act := e.am.Active()
	if len(act) != 1 || act[0].Matchers.String() != `{alertname="DiskFull", job="node", severity="critical"}` {
		t.Fatalf("group silence: %+v", act)
	}
	// Confirmation buttons are single use.
	ans = e.press(userOp, chatOps, 555, data)
	if !strings.Contains(ans.Params["text"], "expired") {
		t.Fatalf("second confirm: %v", ans.Params)
	}
	// Cancel path on a fresh confirmation.
	e.press(userOp, chatOps, 101, button(t, sent, "🔕 4h"))
	confirm = e.tg.Calls("sendMessage")
	ans = e.press(userOp, chatOps, 556, button(t, confirm[len(confirm)-1], "Cancel"))
	if !strings.Contains(ans.Params["text"], "Cancelled") {
		t.Fatalf("cancel: %v", ans.Params)
	}
	if e.am.Posts != 1 {
		t.Fatalf("posts = %d", e.am.Posts)
	}
}

func TestConcurrentCallbacksCreateOneSilence(t *testing.T) {
	e := newEnv(t, nil)
	sent := e.deliver("firing.json", 1)[0]
	data := button(t, sent, "🔕 1h")
	var wg sync.WaitGroup
	for i := 0; i < 30; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			e.press(int64(100+i), chatOps, 101, data)
		}(i)
	}
	wg.Wait()
	if n := len(e.am.Silences()); n != 1 {
		t.Fatalf("expected exactly one silence, got %d", n)
	}
}

func TestCustomDurationAckAndDetails(t *testing.T) {
	e := newEnv(t, nil)
	sent := e.deliver("firing.json", 1)[0]

	e.press(userOp, chatOps, 101, button(t, sent, "Custom"))
	msgs := e.tg.Calls("sendMessage")
	prompt := msgs[len(msgs)-1]
	if !strings.Contains(prompt.Params["reply_markup"], "force_reply") {
		t.Fatalf("prompt: %v", prompt.Params)
	}
	promptID := 100 + len(e.tg.Calls("")) // not exact; find via fake response ordering below
	_ = promptID
	// The fake assigns increasing IDs; look up the pending prompt ID from the store instead.
	p, err := e.st.GetPending(t.Context(), chatOps, userOp)
	if err != nil {
		t.Fatal(err)
	}
	e.say(userOp, chatOps, "abc", p.PromptMessageID)
	if len(e.am.Silences()) != 0 {
		t.Fatal("invalid duration must not silence")
	}
	e.say(userViewer, chatOps, "1h", p.PromptMessageID) // other user's reply is ignored
	e.say(userOp, chatOps, "1h30m", 0)                  // not a reply in a group: ignored
	if len(e.am.Silences()) != 0 {
		t.Fatal("unexpected silence")
	}
	e.say(userOp, chatOps, "1h30m", p.PromptMessageID)
	act := e.am.Active()
	if len(act) != 1 {
		t.Fatalf("custom silence missing; logs:\n%s", e.logs.String())
	}
	if d := time.Until(act[0].EndsAt); d < 89*time.Minute || d > 91*time.Minute {
		t.Fatalf("custom duration %v", d)
	}

	ans := e.press(userOp, chatOps, 101, button(t, sent, "Ack"))
	if !strings.Contains(ans.Params["text"], "NOT suppressed") {
		t.Fatalf("ack: %v", ans.Params)
	}
	if !strings.Contains(lastEdit(e).Params["text"], "Acknowledged by @user2") {
		t.Fatal("ack not shown")
	}
	e.press(userViewer, chatOps, 101, button(t, sent, "Details"))
	edit := lastEdit(e)
	if !strings.Contains(edit.Params["text"], "Annotations") || !hasButton(edit, "Summary") {
		t.Fatalf("details: %v", edit.Params["text"])
	}
}

func TestDedupAndWebhookValidation(t *testing.T) {
	e := newEnv(t, nil)
	body := fixture(t, "firing.json")
	e.deliver("firing.json", 1)
	if code := e.post("/webhook/prod", body, hookToken); code != http.StatusAccepted {
		t.Fatal(code)
	}
	time.Sleep(200 * time.Millisecond)
	if n := len(e.tg.Calls("sendMessage")); n != 1 {
		t.Fatalf("duplicate delivered: %d messages", n)
	}
	cases := []struct {
		path, token string
		body        []byte
		want        int
	}{
		{"/webhook/prod", "", body, 401},
		{"/webhook/prod", "wrong", body, 401},
		{"/webhook/nope", hookToken, body, 404},
		{"/webhook", hookToken, body, 202},
		{"/webhook/prod", hookToken, []byte("{not json"), 400},
		{"/webhook/prod", hookToken, []byte(`{"status":"firing","alerts":[]}`), 400},
		{"/webhook/prod", hookToken, bytes.Repeat([]byte(" "), 300<<10), 413},
	}
	for _, c := range cases {
		if got := e.post(c.path, c.body, c.token); got != c.want {
			t.Errorf("%s token=%q: got %d want %d", c.path, c.token, got, c.want)
		}
	}
	for _, path := range []string{"/healthz", "/readyz", "/metrics"} {
		resp, err := http.Get(e.http.URL + path)
		if err != nil || resp.StatusCode != 200 {
			t.Fatalf("%s: %v %v", path, resp.StatusCode, err)
		}
		_ = resp.Body.Close()
	}
}

func TestHugeNotificationSplit(t *testing.T) {
	e := newEnv(t, nil)
	var wm alertmanager.WebhookMessage
	_ = json.Unmarshal(fixture(t, "firing.json"), &wm)
	base := wm.Alerts[0]
	wm.Alerts = nil
	for i := 0; i < 60; i++ {
		a := base
		a.Labels = alertmanager.KV{"alertname": "HighCPU", "instance": fmt.Sprintf("host-%02d", i), "job": "node"}
		a.Annotations = alertmanager.KV{"description": strings.Repeat("very long description ", 20)}
		a.Fingerprint = fmt.Sprintf("%016d", i)
		wm.Alerts = append(wm.Alerts, a)
	}
	wm.CommonLabels = alertmanager.KV{"alertname": "HighCPU", "job": "node"}
	body, _ := json.Marshal(wm)
	if code := e.post("/webhook/prod", body, hookToken); code != 202 {
		t.Fatal(code)
	}
	time.Sleep(500 * time.Millisecond)
	calls := e.tg.Calls("sendMessage")
	if len(calls) < 2 {
		t.Fatalf("expected split, got %d", len(calls))
	}
	for i, c := range calls {
		if (c.Keyboard() != nil) != (i == len(calls)-1) {
			t.Fatalf("keyboard must be on the last part only (part %d)", i)
		}
	}
}

func TestTelegram429StillDelivers(t *testing.T) {
	e := newEnv(t, nil)
	e.tg.Fail("sendMessage", testutil.TGResponse{Code: 429, Description: "Too Many Requests", RetryAfter: 1})
	e.post("/webhook/prod", fixture(t, "firing.json"), hookToken)
	if calls := e.tg.WaitFor("sendMessage", 2, 5*time.Second); len(calls) != 2 {
		t.Fatalf("expected a retry, got %d calls", len(calls))
	}
}

func TestReconcileExternalExpiry(t *testing.T) {
	e := newEnv(t, nil)
	sent := e.deliver("firing.json", 1)[0]
	e.press(userOp, chatOps, 101, button(t, sent, "🔕 1h"))
	id := e.am.Active()[0].ID
	e.am.ExpireExternally(id)
	edits := len(e.tg.Calls("editMessageText"))
	e.handler.Reconcile(t.Context())
	all := e.tg.Calls("editMessageText")
	if len(all) != edits+1 || !strings.Contains(all[len(all)-1].Params["text"], "has ended") {
		t.Fatalf("reconcile did not update message: %d edits", len(all)-edits)
	}
}

func TestAlertmanagerDownIsReported(t *testing.T) {
	e := newEnv(t, nil)
	sent := e.deliver("firing.json", 1)[0]
	e.am.FailWith = 503
	ans := e.press(userOp, chatOps, 101, button(t, sent, "🔕 1h"))
	if ans.Params["show_alert"] != "true" || !strings.Contains(ans.Params["text"], "503") {
		t.Fatalf("expected verbatim error: %v", ans.Params)
	}
	if strings.Contains(lastEditText(e), "Silenced") {
		t.Fatal("must not claim a silence")
	}
}

func lastEditText(e *env) string {
	edits := e.tg.Calls("editMessageText")
	if len(edits) == 0 {
		return ""
	}
	return edits[len(edits)-1].Params["text"]
}

func TestForumTopicDestination(t *testing.T) {
	e := newEnv(t, func(c *config.Config) { c.Destinations[0].TopicID = 42 })
	sent := e.deliver("firing.json", 1)[0]
	if sent.Int("message_thread_id") != 42 {
		t.Fatalf("message_thread_id = %q", sent.Params["message_thread_id"])
	}
}

func TestNotificationSound(t *testing.T) {
	e := newEnv(t, nil)
	firing := e.deliver("firing.json", 1)[0]
	resolved := e.deliver("resolved.json", 1)[0]
	if firing.Params["disable_notification"] == "true" || resolved.Params["disable_notification"] != "true" {
		t.Fatalf("default: firing audible, resolved silent; got %q / %q",
			firing.Params["disable_notification"], resolved.Params["disable_notification"])
	}
	f := false
	e = newEnv(t, func(c *config.Config) { c.Destinations[0].SilentResolved = &f })
	e.deliver("firing.json", 1)
	if r := e.deliver("resolved.json", 1)[0]; r.Params["disable_notification"] == "true" {
		t.Fatal("silent_resolved: false must be audible")
	}
	e = newEnv(t, func(c *config.Config) { c.Destinations[0].Silent = true })
	if r := e.deliver("firing.json", 1)[0]; r.Params["disable_notification"] != "true" {
		t.Fatal("silent destination")
	}
}

func TestSyncDeliveryLetsAlertmanagerRetry(t *testing.T) {
	e := newEnv(t, func(c *config.Config) {
		c.Notifications.SyncDelivery = true
		c.Server.WriteTimeout = config.Duration(40 * time.Second)
	})
	body := fixture(t, "firing.json")
	// Permanent Telegram error: the webhook reports failure so Alertmanager retries.
	e.tg.Fail("sendMessage", testutil.TGResponse{Code: 400, Description: "Bad Request: chat not found"})
	if code := e.post("/webhook/prod", body, hookToken); code != http.StatusBadGateway {
		t.Fatalf("failed delivery: got %d", code)
	}
	// The retry is not deduplicated away and is delivered.
	if code := e.post("/webhook/prod", body, hookToken); code != http.StatusOK {
		t.Fatalf("retry: got %d", code)
	}
	// A later duplicate is acknowledged without sending again.
	if code := e.post("/webhook/prod", body, hookToken); code != http.StatusOK {
		t.Fatalf("duplicate: got %d", code)
	}
	if n := len(e.tg.Calls("sendMessage")); n != 2 {
		t.Fatalf("sendMessage calls = %d, want 2 (one failed, one delivered)", n)
	}
}

func TestAckCarriesOverRepeatsAndShowsInAlerts(t *testing.T) {
	e := newEnv(t, func(c *config.Config) { c.Notifications.DedupWindow = config.Duration(time.Millisecond) })
	sent := e.deliver("firing.json", 1)[0]
	e.press(userOp, chatOps, 101, button(t, sent, "Ack"))

	time.Sleep(5 * time.Millisecond) // let the dedup window pass
	repeat := e.deliver("firing.json", 1)[0]
	if !strings.Contains(repeat.Params["text"], "Acknowledged by @user2") {
		t.Fatalf("repeat lost the ack: %s", repeat.Params["text"])
	}
	// Pressing Ack on the repeat reports the existing ack.
	ans := e.press(userAdmin, chatOps, 102, button(t, repeat, "Ack"))
	if !strings.Contains(ans.Params["text"], "Already acknowledged by @user2") {
		t.Fatalf("second ack: %v", ans.Params)
	}

	// A new firing episode (different startsAt) is not acknowledged.
	var wm alertmanager.WebhookMessage
	_ = json.Unmarshal(fixture(t, "firing.json"), &wm)
	wm.Alerts[0].StartsAt = wm.Alerts[0].StartsAt.Add(time.Hour)
	body, _ := json.Marshal(wm)
	before := len(e.tg.Calls("sendMessage"))
	time.Sleep(5 * time.Millisecond)
	if code := e.post("/webhook/prod", body, hookToken); code != 202 {
		t.Fatal(code)
	}
	fresh := e.tg.WaitFor("sendMessage", before+1, 3*time.Second)
	if strings.Contains(fresh[len(fresh)-1].Params["text"], "Acknowledged") {
		t.Fatal("ack must not carry over to a new firing episode")
	}

	// /alerts shows the ack for the acknowledged episode only.
	e.am.Alerts = []alertmanager.GettableAlert{
		{Labels: wm.Alerts[0].Labels, StartsAt: wm.Alerts[0].StartsAt.Add(-time.Hour), Fingerprint: wm.Alerts[0].Fingerprint},
		{Labels: alertmanager.KV{"alertname": "Other"}, StartsAt: wm.Alerts[0].StartsAt, Fingerprint: "ffff"},
	}
	e.say(userViewer, chatOps, "/alerts", 0)
	if s := lastSent(e); strings.Count(s, "acked by @user2") != 1 {
		t.Fatalf("/alerts: %s", s)
	}
}
