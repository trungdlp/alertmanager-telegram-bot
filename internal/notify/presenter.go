// Package notify routes Alertmanager notifications to Telegram destinations and
// keeps delivered messages up to date.
package notify

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"log/slog"
	"time"

	"github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"

	"github.com/trungdlp/alertmanager-telegram-bot/internal/alertmanager"
	"github.com/trungdlp/alertmanager-telegram-bot/internal/config"
	"github.com/trungdlp/alertmanager-telegram-bot/internal/render"
	"github.com/trungdlp/alertmanager-telegram-bot/internal/store"
	"github.com/trungdlp/alertmanager-telegram-bot/internal/telegram"
)

// Presenter renders stored messages (text, status block, keyboard) and edits them.
type Presenter struct {
	Cfg      *config.Config
	Renderer *render.Renderer
	Store    *store.Store
	Sender   *telegram.Sender
	Log      *slog.Logger
}

// NewToken returns a random 12-character URL-safe token (72 bits).
func NewToken() string {
	b := make([]byte, 9)
	if _, err := rand.Read(b); err != nil {
		panic(err) // crypto/rand never fails on supported platforms
	}
	return base64.RawURLEncoding.EncodeToString(b)
}

// Payload decodes the stored webhook message.
func Payload(m *store.Message) (*alertmanager.WebhookMessage, error) {
	var wm alertmanager.WebhookMessage
	if err := json.Unmarshal([]byte(m.Payload), &wm); err != nil {
		return nil, fmt.Errorf("decode stored payload: %w", err)
	}
	return &wm, nil
}

// DataFor builds template data for a webhook message.
func (p *Presenter) DataFor(instance, destination string, wm *alertmanager.WebhookMessage) render.Data {
	ext := wm.ExternalURL
	if am, ok := p.Cfg.Instance(instance); ok && am.ExternalURL != "" {
		ext = am.ExternalURL
	}
	return render.Data{
		Instance: instance, Instances: p.Cfg.InstanceNames(), Destination: destination, Status: wm.Status,
		Receiver: wm.Receiver, GroupKey: wm.GroupKey, GroupLabels: wm.GroupLabels, CommonLabels: wm.CommonLabels,
		CommonAnnotations: wm.CommonAnnotations, ExternalURL: ext, Alerts: wm.Alerts, Firing: wm.Firing(),
		Resolved: wm.Resolved(), TruncatedAlerts: wm.TruncatedAlerts,
	}
}

// AckKeys returns the ack keys (fingerprint + startsAt) of alerts.
func AckKeys(alerts []alertmanager.Alert) []store.AckKey {
	keys := make([]store.AckKey, 0, len(alerts))
	for _, a := range alerts {
		keys = append(keys, store.NewAckKey(a.Fingerprint, a.StartsAt))
	}
	return keys
}

// CarriedAck returns the acknowledgement covering every given alert, if all of
// them were acknowledged in an earlier notification of the same firing episode.
// The most recent acknowledgement is reported.
func (p *Presenter) CarriedAck(ctx context.Context, instance string, alerts []alertmanager.Alert) (store.Ack, bool) {
	if len(alerts) == 0 {
		return store.Ack{}, false
	}
	keys := AckKeys(alerts)
	acks, err := p.Store.Acks(ctx, instance, keys)
	if err != nil {
		p.Log.Warn("load acknowledgements", "err", err)
		return store.Ack{}, false
	}
	var latest store.Ack
	for _, k := range keys {
		a, ok := acks[k]
		if !ok {
			return store.Ack{}, false
		}
		if a.At.After(latest.At) {
			latest = a
		}
	}
	return latest, true
}

// State loads the dynamic status of a message.
func (p *Presenter) State(ctx context.Context, m *store.Message) (render.State, bool, error) {
	st := render.State{AckBy: m.AckBy, AckAt: m.AckAt, Resolved: !m.ResolvedAt.IsZero()}
	sils, err := p.Store.SilencesForMessage(ctx, m.ID, false)
	if err != nil {
		return st, false, err
	}
	silenced := false
	// Show at most the 3 most recent silences.
	if len(sils) > 3 {
		sils = sils[len(sils)-3:]
	}
	for _, s := range sils {
		expired := s.State == alertmanager.SilenceExpired
		if !expired {
			silenced = true
		}
		st.Silences = append(st.Silences, render.SilenceInfo{ID: s.ID, Actor: s.Actor, EndsAt: s.EndsAt, Expired: expired})
	}
	return st, silenced, nil
}

// Keyboard builds the inline keyboard for a stored message.
func (p *Presenter) Keyboard(m *store.Message, wm *alertmanager.WebhookMessage, silenced bool) *models.InlineKeyboardMarkup {
	if !m.HasKeyboard {
		return nil
	}
	dest, _ := p.Cfg.Destination(m.Destination)
	actions := p.Cfg.EffectiveActions(dest)
	firing := m.Status == alertmanager.StatusFiring && len(wm.Firing()) > 0
	ext := wm.ExternalURL
	if am, ok := p.Cfg.Instance(m.Instance); ok && am.ExternalURL != "" {
		ext = am.ExternalURL
	}
	filter := alertmanager.FromLabels(wm.GroupLabels)
	if len(wm.Firing()) == 1 {
		filter = alertmanager.FromLabels(wm.Firing()[0].Labels)
	}
	return render.NotificationKeyboard(render.KeyboardOptions{
		Token: m.Token, Actions: actions, Firing: firing, Silenced: silenced, Details: m.Details,
		AMURL:      render.AlertmanagerURL(ext, filter),
		GrafanaURL: render.FirstAnnotation(wm.CommonAnnotations, wm.Alerts, p.Cfg.Links.GrafanaAnnotations),
		RunbookURL: render.FirstAnnotation(wm.CommonAnnotations, wm.Alerts, p.Cfg.Links.RunbookAnnotations),
	})
}

// Text returns the full text for the keyboard-bearing part of a stored message.
func (p *Presenter) Text(ctx context.Context, m *store.Message, wm *alertmanager.WebhookMessage) (string, bool, error) {
	st, silenced, err := p.State(ctx, m)
	if err != nil {
		return "", false, err
	}
	base := m.BaseText
	if m.Details {
		dest, _ := p.Cfg.Destination(m.Destination)
		set := "default"
		if dest != nil {
			set = dest.Template
		}
		d, err := p.Renderer.Details(set, wm.Alerts)
		if err != nil {
			return "", false, err
		}
		base = d
	}
	return render.Compose(base, p.Renderer.StatusBlock(st)), silenced, nil
}

// Refresh re-renders a stored message and edits it in Telegram.
func (p *Presenter) Refresh(ctx context.Context, m *store.Message) error {
	wm, err := Payload(m)
	if err != nil {
		return err
	}
	text, silenced, err := p.Text(ctx, m, wm)
	if err != nil {
		return err
	}
	kb := p.Keyboard(m, wm, silenced)
	params := &bot.EditMessageTextParams{
		ChatID: m.ChatID, MessageID: m.MessageID, Text: text, ParseMode: models.ParseModeHTML,
		LinkPreviewOptions: noPreview(),
	}
	if kb != nil {
		params.ReplyMarkup = kb
	} else {
		params.ReplyMarkup = render.EmptyKeyboard()
	}
	err = p.Sender.Edit(ctx, params)
	if telegram.IsInvalidButtonURL(err) && kb != nil {
		params.ReplyMarkup = render.WithoutURLButtons(kb)
		err = p.Sender.Edit(ctx, params)
	}
	if telegram.IsMessageGone(err) {
		p.Log.Info("message no longer editable; dropping keyboard state", "message_ref", m.ID)
		m.HasKeyboard = false
		_ = p.Store.UpdateMessage(ctx, m)
		return nil
	}
	return err
}

func noPreview() *models.LinkPreviewOptions {
	t := true
	return &models.LinkPreviewOptions{IsDisabled: &t}
}

// tokenTTL returns the callback token TTL.
func (p *Presenter) tokenTTL() time.Duration { return p.Cfg.Callbacks.TTL.D() }
