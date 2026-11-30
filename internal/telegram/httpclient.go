package telegram

import (
	"context"
	"net"
	"net/http"
	"time"
)

// NewHTTPClient returns the HTTP client used for the Bot API. With ipv4Only it
// never dials IPv6, for clusters whose IPv6 egress is broken or slow.
func NewHTTPClient(timeout time.Duration, ipv4Only bool) *http.Client {
	tr := http.DefaultTransport.(*http.Transport).Clone()
	if ipv4Only {
		d := &net.Dialer{Timeout: 30 * time.Second, KeepAlive: 30 * time.Second}
		tr.DialContext = func(ctx context.Context, _, addr string) (net.Conn, error) {
			return d.DialContext(ctx, "tcp4", addr)
		}
	}
	return &http.Client{Timeout: timeout, Transport: tr}
}
