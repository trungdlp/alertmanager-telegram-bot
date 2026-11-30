package alertmanager

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"
)

// ClientOptions configures a Client.
type ClientOptions struct {
	URL                string
	Timeout            time.Duration
	BasicUser          string
	BasicPassword      string
	BearerToken        string
	CAFile             string
	CertFile           string
	KeyFile            string
	ServerName         string
	InsecureSkipVerify bool
	UserAgent          string
	// Transport overrides the HTTP transport (tests).
	Transport http.RoundTripper
}

// Client talks to the Alertmanager API v2.
type Client struct {
	base  *url.URL
	http  *http.Client
	opts  ClientOptions
	agent string
}

// APIError is a non-2xx response from Alertmanager.
type APIError struct {
	StatusCode int
	Body       string
	Op         string
}

func (e *APIError) Error() string {
	body := strings.TrimSpace(e.Body)
	if r := []rune(body); len(r) > 300 {
		body = string(r[:300]) + "..."
	}
	if body == "" {
		body = http.StatusText(e.StatusCode)
	}
	return fmt.Sprintf("alertmanager %s: HTTP %d: %s", e.Op, e.StatusCode, body)
}

// IsNotFound reports whether err is a 404 from Alertmanager.
func IsNotFound(err error) bool {
	var ae *APIError
	return errors.As(err, &ae) && ae.StatusCode == http.StatusNotFound
}

// NewClient builds a client. The URL is the Alertmanager base URL (e.g. http://am:9093 or
// https://host/alertmanager when served under a path prefix).
func NewClient(o ClientOptions) (*Client, error) {
	u, err := url.Parse(strings.TrimRight(o.URL, "/"))
	if err != nil || u.Scheme == "" || u.Host == "" {
		return nil, fmt.Errorf("invalid alertmanager url %q", o.URL)
	}
	if o.Timeout <= 0 {
		o.Timeout = 10 * time.Second
	}
	rt := o.Transport
	if rt == nil {
		tlsCfg, err := buildTLS(o)
		if err != nil {
			return nil, err
		}
		tr := http.DefaultTransport.(*http.Transport).Clone()
		tr.TLSClientConfig = tlsCfg
		tr.MaxIdleConnsPerHost = 4
		rt = tr
	}
	agent := o.UserAgent
	if agent == "" {
		agent = "alertmanager-telegram-bot"
	}
	return &Client{base: u, http: &http.Client{Timeout: o.Timeout, Transport: rt}, opts: o, agent: agent}, nil
}

func buildTLS(o ClientOptions) (*tls.Config, error) {
	cfg := &tls.Config{MinVersion: tls.VersionTLS12, ServerName: o.ServerName, InsecureSkipVerify: o.InsecureSkipVerify} //nolint:gosec // opt-in, warned at startup
	if o.CAFile != "" {
		pem, err := os.ReadFile(o.CAFile)
		if err != nil {
			return nil, fmt.Errorf("read ca_file: %w", err)
		}
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM(pem) {
			return nil, fmt.Errorf("ca_file %s contains no certificates", o.CAFile)
		}
		cfg.RootCAs = pool
	}
	if o.CertFile != "" || o.KeyFile != "" {
		cert, err := tls.LoadX509KeyPair(o.CertFile, o.KeyFile)
		if err != nil {
			return nil, fmt.Errorf("load client certificate: %w", err)
		}
		cfg.Certificates = []tls.Certificate{cert}
	}
	return cfg, nil
}

// BaseURL returns the configured API base URL.
func (c *Client) BaseURL() string { return c.base.String() }

func (c *Client) do(ctx context.Context, op, method, path string, query url.Values, in, out any) error {
	u := *c.base
	u.Path = strings.TrimRight(u.Path, "/") + path
	if query != nil {
		u.RawQuery = query.Encode()
	}
	var body io.Reader
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return err
		}
		body = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, u.String(), body)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", c.agent)
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	switch {
	case c.opts.BearerToken != "":
		req.Header.Set("Authorization", "Bearer "+c.opts.BearerToken)
	case c.opts.BasicUser != "":
		req.SetBasicAuth(c.opts.BasicUser, c.opts.BasicPassword)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return fmt.Errorf("alertmanager %s: %w", op, err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 32<<20))
	if err != nil {
		return fmt.Errorf("alertmanager %s: read body: %w", op, err)
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return &APIError{StatusCode: resp.StatusCode, Body: string(raw), Op: op}
	}
	if out != nil && len(raw) > 0 {
		if err := json.Unmarshal(raw, out); err != nil {
			return fmt.Errorf("alertmanager %s: decode response: %w", op, err)
		}
	}
	return nil
}

// ListSilences returns all silences, optionally filtered by matchers.
func (c *Client) ListSilences(ctx context.Context, filter Matchers) ([]Silence, error) {
	q := url.Values{}
	for _, m := range filter {
		q.Add("filter", m.String())
	}
	var out []Silence
	err := c.do(ctx, "list_silences", http.MethodGet, "/api/v2/silences", q, nil, &out)
	return out, err
}

// GetSilence fetches one silence.
func (c *Client) GetSilence(ctx context.Context, id string) (*Silence, error) {
	var out Silence
	if err := c.do(ctx, "get_silence", http.MethodGet, "/api/v2/silence/"+url.PathEscape(id), nil, nil, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// PostSilence creates a silence (or updates it when ID is set) and returns its ID.
func (c *Client) PostSilence(ctx context.Context, s Silence) (string, error) {
	s.Status = nil
	s.UpdatedAt = time.Time{}
	var out struct {
		SilenceID string `json:"silenceID"`
	}
	if err := c.do(ctx, "post_silence", http.MethodPost, "/api/v2/silences", nil, postable(s), &out); err != nil {
		return "", err
	}
	if out.SilenceID == "" {
		return "", errors.New("alertmanager post_silence: empty silenceID in response")
	}
	return out.SilenceID, nil
}

// postable strips read-only fields.
func postable(s Silence) map[string]any {
	m := map[string]any{
		"matchers":  s.Matchers,
		"startsAt":  s.StartsAt.UTC().Format(time.RFC3339Nano),
		"endsAt":    s.EndsAt.UTC().Format(time.RFC3339Nano),
		"createdBy": s.CreatedBy,
		"comment":   s.Comment,
	}
	if s.ID != "" {
		m["id"] = s.ID
	}
	return m
}

// ExpireSilence expires a silence.
func (c *Client) ExpireSilence(ctx context.Context, id string) error {
	return c.do(ctx, "expire_silence", http.MethodDelete, "/api/v2/silence/"+url.PathEscape(id), nil, nil, nil)
}

// ListAlerts returns alerts. Filters map to API query parameters.
func (c *Client) ListAlerts(ctx context.Context, active, silenced, inhibited bool, filter Matchers) ([]GettableAlert, error) {
	q := url.Values{}
	q.Set("active", fmt.Sprint(active))
	q.Set("silenced", fmt.Sprint(silenced))
	q.Set("inhibited", fmt.Sprint(inhibited))
	for _, m := range filter {
		q.Add("filter", m.String())
	}
	var out []GettableAlert
	err := c.do(ctx, "list_alerts", http.MethodGet, "/api/v2/alerts", q, nil, &out)
	return out, err
}

// Status returns the Alertmanager status.
func (c *Client) Status(ctx context.Context) (*Status, error) {
	var out Status
	if err := c.do(ctx, "status", http.MethodGet, "/api/v2/status", nil, nil, &out); err != nil {
		return nil, err
	}
	return &out, nil
}
