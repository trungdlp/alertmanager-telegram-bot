package alertmanager

import "testing"

func TestParseMatcher(t *testing.T) {
	cases := []struct {
		in, want string
	}{
		{`severity="critical"`, `severity="critical"`},
		{`severity=critical`, `severity="critical"`},
		{`job=~"api.*"`, `job=~"api.*"`},
		{`env!=prod`, `env!="prod"`},
		{`env!~"dev|test"`, `env!~"dev|test"`},
		{` name = "with space" `, `name="with space"`},
		{`q="a\"b"`, `q="a\"b"`},
	}
	for _, c := range cases {
		m, err := ParseMatcher(c.in)
		if err != nil {
			t.Fatalf("%s: %v", c.in, err)
		}
		if m.String() != c.want {
			t.Errorf("%s => %s, want %s", c.in, m, c.want)
		}
	}
	for _, bad := range []string{"", "nooperator", `="x"`, `9bad="x"`, `a=~"("`, `a=b c`, `a="unterminated`} {
		if _, err := ParseMatcher(bad); err == nil {
			t.Errorf("expected error for %q", bad)
		}
	}
}

func TestParseMatchers(t *testing.T) {
	for _, in := range []string{
		`{alertname="X", job="y"}`, `alertname="X" job="y"`, `alertname="X",job="y"`, `alertname = "X" job = y`,
	} {
		ms, err := ParseMatchers(in)
		if err != nil {
			t.Fatalf("%s: %v", in, err)
		}
		if ms.String() != `{alertname="X", job="y"}` {
			t.Errorf("%s => %s", in, ms)
		}
	}
	ms, err := ParseMatchers(`msg="a, b c"`)
	if err != nil || len(ms) != 1 || ms[0].Value != "a, b c" {
		t.Fatalf("quoted separators: %v %v", ms, err)
	}
}

func TestMatcherSemantics(t *testing.T) {
	labels := KV{"a": "1", "b": "two"}
	must := func(s string) Matcher {
		m, err := ParseMatcher(s)
		if err != nil {
			t.Fatal(err)
		}
		return m
	}
	if !must(`a="1"`).Matches(labels) || must(`a="2"`).Matches(labels) {
		t.Fatal("equality")
	}
	if !must(`b=~"t.*"`).Matches(labels) || must(`b=~"t"`).Matches(labels) {
		t.Fatal("regex anchored")
	}
	if !must(`c!="x"`).Matches(labels) || !must(`c!="x"`).MatchesEmpty() {
		t.Fatal("negative matches missing label")
	}
	if !must(`c=""`).MatchesEmpty() || must(`a="1"`).MatchesEmpty() {
		t.Fatal("empty")
	}
}

func TestSameSet(t *testing.T) {
	a, _ := ParseMatchers(`a="1" b="2"`)
	b, _ := ParseMatchers(`b="2" a="1"`)
	c, _ := ParseMatchers(`a="1" b=~"2"`)
	if !a.SameSet(b) || a.SameSet(c) {
		t.Fatal("SameSet")
	}
	// isEqual omitted in API JSON means equality.
	d := Matchers{{Name: "a", Value: "1"}, {Name: "b", Value: "2"}}
	if !a.SameSet(d) {
		t.Fatal("nil IsEqual should equal explicit true")
	}
}

func TestFromLabelsSorted(t *testing.T) {
	ms := FromLabels(KV{"z": "1", "a": "2"})
	if ms[0].Name != "a" || ms[1].Name != "z" || !ms[0].Equal() || ms[0].IsRegex {
		t.Fatalf("%v", ms)
	}
}

func TestNormalizeKeepsAlertmanagerPayloads(t *testing.T) {
	m := WebhookMessage{Status: "resolved", GroupKey: "g", CommonLabels: KV{"a": "1"},
		Alerts: []Alert{{Status: "resolved", Labels: KV{"a": "1"}, Fingerprint: "fp"}}}
	m.Normalize()
	if m.GroupKey != "g" || m.Alerts[0].Fingerprint != "fp" || m.Alerts[0].Status != "resolved" {
		t.Fatalf("%+v", m)
	}
	var e WebhookMessage
	e.Normalize()
	if e.Status != "firing" || e.GroupKey == "" {
		t.Fatalf("%+v", e)
	}
	// Deterministic group key so dedup and resolved matching still work.
	a := WebhookMessage{CommonLabels: KV{"alertname": "X"}}
	b := WebhookMessage{CommonLabels: KV{"alertname": "X"}}
	a.Normalize()
	b.Normalize()
	if a.GroupKey != b.GroupKey {
		t.Fatal("group key must be deterministic")
	}
}

func TestOnlyReceivers(t *testing.T) {
	noop := map[string]bool{"null": true}
	cases := []struct {
		recv []string
		want bool
	}{
		{[]string{"null"}, true},
		{[]string{"null", "telegram"}, false},
		{[]string{"telegram"}, false},
		{nil, false}, // unknown routing is never hidden
	}
	for _, c := range cases {
		a := GettableAlert{}
		for _, r := range c.recv {
			a.Receivers = append(a.Receivers, Receiver{Name: r})
		}
		if got := a.OnlyReceivers(noop); got != c.want {
			t.Errorf("%v: got %v", c.recv, got)
		}
	}
}
