// Package alertmanager contains the webhook payload types, label matchers and
// a small client for the Alertmanager API v2.
package alertmanager

import (
	"crypto/sha256"
	"encoding/hex"
	"sort"
	"time"
)

// KV is a label or annotation set.
type KV map[string]string

// SortedKeys returns the keys in lexical order.
func (kv KV) SortedKeys() []string {
	keys := make([]string, 0, len(kv))
	for k := range kv {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// Pair is a single key/value.
type Pair struct {
	Name  string
	Value string
}

// SortedPairs returns key/value pairs sorted by key.
func (kv KV) SortedPairs() []Pair {
	out := make([]Pair, 0, len(kv))
	for _, k := range kv.SortedKeys() {
		out = append(out, Pair{Name: k, Value: kv[k]})
	}
	return out
}

// Alert status values.
const (
	StatusFiring   = "firing"
	StatusResolved = "resolved"
)

// Alert is one alert inside a webhook notification.
type Alert struct {
	Status       string    `json:"status"`
	Labels       KV        `json:"labels"`
	Annotations  KV        `json:"annotations"`
	StartsAt     time.Time `json:"startsAt"`
	EndsAt       time.Time `json:"endsAt"`
	GeneratorURL string    `json:"generatorURL"`
	Fingerprint  string    `json:"fingerprint"`
}

// WebhookMessage is the Alertmanager webhook payload (version 4).
type WebhookMessage struct {
	Version           string  `json:"version"`
	GroupKey          string  `json:"groupKey"`
	TruncatedAlerts   int     `json:"truncatedAlerts"`
	Status            string  `json:"status"`
	Receiver          string  `json:"receiver"`
	GroupLabels       KV      `json:"groupLabels"`
	CommonLabels      KV      `json:"commonLabels"`
	CommonAnnotations KV      `json:"commonAnnotations"`
	ExternalURL       string  `json:"externalURL"`
	Alerts            []Alert `json:"alerts"`
}

// Firing returns the firing alerts.
func (m *WebhookMessage) Firing() []Alert { return m.byStatus(StatusFiring) }

// Resolved returns the resolved alerts.
func (m *WebhookMessage) Resolved() []Alert { return m.byStatus(StatusResolved) }

func (m *WebhookMessage) byStatus(s string) []Alert {
	var out []Alert
	for _, a := range m.Alerts {
		if a.Status == s {
			out = append(out, a)
		}
	}
	return out
}

// Silence is an Alertmanager API v2 silence (GettableSilence/PostableSilence).
type Silence struct {
	ID        string         `json:"id,omitempty"`
	Matchers  Matchers       `json:"matchers"`
	StartsAt  time.Time      `json:"startsAt"`
	EndsAt    time.Time      `json:"endsAt"`
	CreatedBy string         `json:"createdBy"`
	Comment   string         `json:"comment"`
	UpdatedAt time.Time      `json:"updatedAt,omitempty"`
	Status    *SilenceStatus `json:"status,omitempty"`
}

// Silence states.
const (
	SilenceActive  = "active"
	SilencePending = "pending"
	SilenceExpired = "expired"
)

// SilenceStatus holds the silence state.
type SilenceStatus struct {
	State string `json:"state"`
}

// State returns the silence state or "" when unknown.
func (s *Silence) State() string {
	if s.Status == nil {
		return ""
	}
	return s.Status.State
}

// GettableAlert is an alert returned by GET /api/v2/alerts.
type GettableAlert struct {
	Labels       KV          `json:"labels"`
	Annotations  KV          `json:"annotations"`
	StartsAt     time.Time   `json:"startsAt"`
	EndsAt       time.Time   `json:"endsAt"`
	UpdatedAt    time.Time   `json:"updatedAt"`
	GeneratorURL string      `json:"generatorURL"`
	Fingerprint  string      `json:"fingerprint"`
	Status       AlertStatus `json:"status"`
	Receivers    []Receiver  `json:"receivers"`
}

// Receiver is an Alertmanager receiver reference.
type Receiver struct {
	Name string `json:"name"`
}

// OnlyReceivers reports whether the alert is routed exclusively to receivers in
// the set. Alerts without receiver information are never matched.
func (a GettableAlert) OnlyReceivers(set map[string]bool) bool {
	if len(a.Receivers) == 0 {
		return false
	}
	for _, r := range a.Receivers {
		if !set[r.Name] {
			return false
		}
	}
	return true
}

// AlertStatus is the API alert status.
type AlertStatus struct {
	State       string   `json:"state"`
	SilencedBy  []string `json:"silencedBy"`
	InhibitedBy []string `json:"inhibitedBy"`
}

// Status is the subset of GET /api/v2/status we display.
type Status struct {
	Cluster struct {
		Status string `json:"status"`
		Peers  []struct {
			Name    string `json:"name"`
			Address string `json:"address"`
		} `json:"peers"`
	} `json:"cluster"`
	VersionInfo struct {
		Version  string `json:"version"`
		Revision string `json:"revision"`
	} `json:"versionInfo"`
	Uptime time.Time `json:"uptime"`
}

// Normalize fills fields that Alertmanager always sends but simpler producers
// (scripts posting "Alertmanager-like" JSON) often omit:
//   - status defaults to "firing"; an alert without status inherits the message status
//   - commonLabels missing from an alert's labels are copied into it
//   - a missing fingerprint is derived from the alert's labels and annotations
//   - a missing groupKey is derived from commonLabels (or groupLabels)
//
// Alertmanager payloads are left unchanged.
func (m *WebhookMessage) Normalize() {
	if m.Status == "" {
		m.Status = StatusFiring
	}
	for i := range m.Alerts {
		a := &m.Alerts[i]
		if a.Status == "" {
			a.Status = m.Status
		}
		if a.Labels == nil {
			a.Labels = KV{}
		}
		for k, v := range m.CommonLabels {
			if _, ok := a.Labels[k]; !ok {
				a.Labels[k] = v
			}
		}
		if a.Fingerprint == "" {
			a.Fingerprint = hashKV("fp", a.Labels, a.Annotations)[:16]
		}
	}
	if m.GroupKey == "" {
		src := m.GroupLabels
		if len(src) == 0 {
			src = m.CommonLabels
		}
		m.GroupKey = "{}:" + hashKV("gk", src, nil)
	}
}

func hashKV(prefix string, a, b KV) string {
	h := sha256.New()
	h.Write([]byte(prefix))
	for _, kv := range []KV{a, b} {
		h.Write([]byte{0})
		for _, p := range kv.SortedPairs() {
			h.Write([]byte(p.Name + "\x00" + p.Value + "\x00"))
		}
	}
	return hex.EncodeToString(h.Sum(nil))
}
