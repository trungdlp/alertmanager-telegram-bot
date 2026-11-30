package telegram

import (
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestIPv4Only(t *testing.T) {
	l, err := net.Listen("tcp6", "[::1]:0")
	if err != nil {
		t.Skip("no IPv6 loopback")
	}
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {}))
	srv.Listener = l
	srv.Start()
	defer srv.Close()
	if resp, err := NewHTTPClient(2*time.Second, false).Get(srv.URL); err != nil {
		t.Fatalf("default client must reach IPv6: %v", err)
	} else {
		_ = resp.Body.Close()
	}
	if resp, err := NewHTTPClient(2*time.Second, true).Get(srv.URL); err == nil {
		_ = resp.Body.Close()
		t.Fatal("ipv4_only client must not dial IPv6")
	}
}
