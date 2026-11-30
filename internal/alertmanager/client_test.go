package alertmanager

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestClientSilenceRoundTrip(t *testing.T) {
	var gotAuth, gotUA string
	var posted map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth, gotUA = r.Header.Get("Authorization"), r.Header.Get("User-Agent")
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/prefix/api/v2/silences":
			_ = json.NewDecoder(r.Body).Decode(&posted)
			_, _ = w.Write([]byte(`{"silenceID":"abc"}`))
		case r.Method == http.MethodGet && r.URL.Path == "/prefix/api/v2/silences":
			if r.URL.Query()["filter"][0] != `alertname="X"` {
				t.Errorf("filter %v", r.URL.Query())
			}
			_, _ = w.Write([]byte(`[{"id":"abc","matchers":[{"name":"alertname","value":"X","isRegex":false}],"startsAt":"2026-01-01T00:00:00Z","endsAt":"2026-01-01T01:00:00Z","createdBy":"me","comment":"c","status":{"state":"active"}}]`))
		case r.Method == http.MethodDelete && r.URL.Path == "/prefix/api/v2/silence/abc":
			w.WriteHeader(200)
		case r.URL.Path == "/prefix/api/v2/silence/missing":
			http.Error(w, "silence not found", 404)
		default:
			http.Error(w, "unexpected "+r.URL.Path, 500)
		}
	}))
	defer srv.Close()
	c, err := NewClient(ClientOptions{URL: srv.URL + "/prefix/", BearerToken: "tok", UserAgent: "ua"})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	id, err := c.PostSilence(ctx, Silence{Matchers: Matchers{NewEqual("alertname", "X")}, StartsAt: time.Now(),
		EndsAt: time.Now().Add(time.Hour), CreatedBy: "me", Comment: "c", Status: &SilenceStatus{State: "active"}})
	if err != nil || id != "abc" {
		t.Fatalf("post: %v %v", id, err)
	}
	if gotAuth != "Bearer tok" || gotUA != "ua" {
		t.Fatalf("headers %q %q", gotAuth, gotUA)
	}
	if _, has := posted["status"]; has {
		t.Fatal("read-only status sent")
	}
	if _, has := posted["id"]; has {
		t.Fatal("empty id sent")
	}
	list, err := c.ListSilences(ctx, Matchers{NewEqual("alertname", "X")})
	if err != nil || len(list) != 1 || list[0].State() != SilenceActive || !list[0].Matchers[0].Equal() {
		t.Fatalf("list: %+v %v", list, err)
	}
	if err := c.ExpireSilence(ctx, "abc"); err != nil {
		t.Fatal(err)
	}
	_, err = c.GetSilence(ctx, "missing")
	if !IsNotFound(err) || !strings.Contains(err.Error(), "silence not found") {
		t.Fatalf("expected verbatim 404, got %v", err)
	}
}

func TestClientBasicAuthAndErrors(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		u, p, ok := r.BasicAuth()
		if !ok || u != "u" || p != "p" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		http.Error(w, strings.Repeat("x", 1000), 500)
	}))
	defer srv.Close()
	c, _ := NewClient(ClientOptions{URL: srv.URL, BasicUser: "u", BasicPassword: "p"})
	_, err := c.Status(context.Background())
	var ae *APIError
	if err == nil || !errors.As(err, &ae) || ae.StatusCode != 500 || len(err.Error()) > 400 {
		t.Fatalf("got %v", err)
	}
	c2, _ := NewClient(ClientOptions{URL: srv.URL})
	if _, err := c2.Status(context.Background()); err == nil || !strings.Contains(err.Error(), fmt.Sprint(http.StatusUnauthorized)) {
		t.Fatalf("got %v", err)
	}
}

func TestClientTLS(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"versionInfo":{"version":"0.28.0"}}`))
	}))
	defer srv.Close()
	c, _ := NewClient(ClientOptions{URL: srv.URL})
	if _, err := c.Status(context.Background()); err == nil {
		t.Fatal("expected certificate error")
	}
	c, _ = NewClient(ClientOptions{URL: srv.URL, InsecureSkipVerify: true})
	st, err := c.Status(context.Background())
	if err != nil || st.VersionInfo.Version != "0.28.0" {
		t.Fatalf("%v %v", st, err)
	}
	// Custom transport hook (used by tests) also works.
	c, _ = NewClient(ClientOptions{URL: srv.URL, Transport: &http.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true}}}) //nolint:gosec
	if _, err := c.Status(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, err := NewClient(ClientOptions{URL: "not a url"}); err == nil {
		t.Fatal("expected url error")
	}
	if _, err := NewClient(ClientOptions{URL: srv.URL, CAFile: "/nonexistent"}); err == nil {
		t.Fatal("expected ca error")
	}
}

func TestClientTimeout(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(300 * time.Millisecond)
	}))
	defer srv.Close()
	c, _ := NewClient(ClientOptions{URL: srv.URL, Timeout: 50 * time.Millisecond})
	if _, err := c.Status(context.Background()); err == nil {
		t.Fatal("expected timeout")
	}
}
