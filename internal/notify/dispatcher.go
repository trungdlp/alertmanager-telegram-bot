package notify

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"

	"github.com/trungdlp/alertmanager-telegram-bot/internal/alertmanager"
	"github.com/trungdlp/alertmanager-telegram-bot/internal/config"
	"github.com/trungdlp/alertmanager-telegram-bot/internal/metrics"
	"github.com/trungdlp/alertmanager-telegram-bot/internal/render"
	"github.com/trungdlp/alertmanager-telegram-bot/internal/silence"
	"github.com/trungdlp/alertmanager-telegram-bot/internal/store"
	"github.com/trungdlp/alertmanager-telegram-bot/internal/telegram"
)

// ErrQueueFull is returned when the queue cannot accept more work.
var ErrQueueFull = errors.New("notification queue is full")

// ErrStopped is returned after Stop.
var ErrStopped = errors.New("dispatcher stopped")

// Job is one webhook notification for an instance.
type Job struct {
	Instance string
	Msg      *alertmanager.WebhookMessage
	// Done, when set, receives the delivery result (nil on success). It must be buffered.
	Done chan<- error
}

// Dispatcher queues notifications and delivers them with a fixed worker pool.
// Jobs are sharded by group key so updates for the same group stay ordered.
type Dispatcher struct {
	*Presenter
	metrics *metrics.Metrics
	queues  []chan Job
	mu      sync.RWMutex
	stopped bool
	wg      sync.WaitGroup
	depth   atomic.Int64
	locks   silence.KeyedMutex // per group: resolved edits vs. button edits
}

// NewDispatcher builds a dispatcher.
func NewDispatcher(p *Presenter, m *metrics.Metrics) *Dispatcher {
	n := p.Cfg.Notifications.Workers
	per := p.Cfg.Notifications.QueueSize / n
	if per < 1 {
		per = 1
	}
	d := &Dispatcher{Presenter: p, metrics: m}
	for i := 0; i < n; i++ {
		d.queues = append(d.queues, make(chan Job, per))
	}
	m.QueueCapacity.Set(float64(per * n))
	return d
}

// Depth returns the number of queued jobs.
func (d *Dispatcher) Depth() int64 { return d.depth.Load() }

// Enqueue adds a job without blocking.
func (d *Dispatcher) Enqueue(j Job) error {
	d.mu.RLock()
	defer d.mu.RUnlock()
	if d.stopped {
		return ErrStopped
	}
	h := fnv.New32a()
	_, _ = h.Write([]byte(j.Instance + "\x00" + j.Msg.GroupKey))
	q := d.queues[int(h.Sum32())%len(d.queues)]
	select {
	case q <- j:
		d.metrics.QueueDepth.Set(float64(d.depth.Add(1)))
		return nil
	default:
		return ErrQueueFull
	}
}

// Start launches the workers. They exit when Stop closes the queues.
func (d *Dispatcher) Start(ctx context.Context) {
	for _, q := range d.queues {
		d.wg.Add(1)
		go func(q chan Job) {
			defer d.wg.Done()
			for j := range q {
				d.metrics.QueueDepth.Set(float64(d.depth.Add(-1)))
				err := d.Process(ctx, j)
				if j.Done != nil {
					j.Done <- err
				}
			}
		}(q)
	}
}

// Stop stops accepting jobs and waits for queued jobs to drain or ctx to end.
func (d *Dispatcher) Stop(ctx context.Context) error {
	d.mu.Lock()
	if !d.stopped {
		d.stopped = true
		for _, q := range d.queues {
			close(q)
		}
	}
	d.mu.Unlock()
	done := make(chan struct{})
	go func() { d.wg.Wait(); close(done) }()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return fmt.Errorf("dispatcher drain: %d notifications not delivered: %w", d.depth.Load(), ctx.Err())
	}
}

// LockGroup serializes edits of messages that belong to the same group and
// returns the unlock function.
func (d *Dispatcher) LockGroup(key string) func() { return d.locks.Lock(key) }

// Route returns the destinations for a notification.
func Route(cfg *config.Config, instance string, wm *alertmanager.WebhookMessage) []*config.Destination {
	am, ok := cfg.Instance(instance)
	if !ok {
		return nil
	}
	var names []string
	matched := false
	for _, r := range am.Routes {
		if r.Receiver != "" && r.Receiver != wm.Receiver {
			continue
		}
		ms := make(alertmanager.Matchers, 0, len(r.Matchers))
		for _, s := range r.Matchers {
			m, err := alertmanager.ParseMatcher(s) // validated at load
			if err == nil {
				ms = append(ms, m)
			}
		}
		if !ms.Matches(wm.CommonLabels) {
			continue
		}
		matched = true
		names = append(names, r.Destinations...)
		if !r.Continue {
			break
		}
	}
	if !matched {
		names = am.DefaultDestinations
	}
	seen := map[string]bool{}
	var out []*config.Destination
	for _, n := range names {
		if seen[n] {
			continue
		}
		seen[n] = true
		if d, ok := cfg.Destination(n); ok {
			out = append(out, d)
		}
	}
	return out
}

// DedupKey identifies a notification for duplicate suppression.
func DedupKey(instance, destination string, wm *alertmanager.WebhookMessage) string {
	h := sha256.New()
	fmt.Fprintf(h, "%s\x00%s\x00%s\x00%s\x00%s\x00", instance, destination, wm.Receiver, wm.GroupKey, wm.Status)
	parts := make([]string, 0, len(wm.Alerts))
	for _, a := range wm.Alerts {
		p := a.Fingerprint + "|" + a.Status + "|" + a.StartsAt.UTC().Format(time.RFC3339Nano)
		if a.Status == alertmanager.StatusResolved {
			p += "|" + a.EndsAt.UTC().Format(time.RFC3339Nano)
		}
		parts = append(parts, p)
	}
	sort.Strings(parts)
	for _, p := range parts {
		fmt.Fprintf(h, "%s\x00", p)
	}
	return hex.EncodeToString(h.Sum(nil))
}

// Process delivers a job to all routed destinations.
// It returns the joined delivery errors; destinations that succeeded are not
// resent on a retry because their dedup claim is kept.
func (d *Dispatcher) Process(ctx context.Context, j Job) error {
	dests := Route(d.Cfg, j.Instance, j.Msg)
	if len(dests) == 0 {
		d.Log.Warn("notification matched no destination", "instance", j.Instance, "receiver", j.Msg.Receiver)
		return nil
	}
	var errs []error
	for _, dest := range dests {
		if err := d.deliver(ctx, j.Instance, dest, j.Msg); err != nil {
			d.metrics.NotificationsFailed.WithLabelValues(j.Instance).Inc()
			d.Log.Error("delivery failed", "instance", j.Instance, "destination", dest.Name, "group_key", j.Msg.GroupKey, "err", err)
			errs = append(errs, fmt.Errorf("%s: %w", dest.Name, err))
		}
	}
	return errors.Join(errs...)
}

func (d *Dispatcher) deliver(ctx context.Context, instance string, dest *config.Destination, wm *alertmanager.WebhookMessage) error {
	resolved := wm.Status == alertmanager.StatusResolved
	if resolved && dest.SendResolved != nil && !*dest.SendResolved {
		return nil
	}
	key := DedupKey(instance, dest.Name, wm)
	claimed, err := d.Store.ClaimDedup(ctx, key, d.Cfg.Notifications.DedupWindow.D())
	if err != nil {
		return fmt.Errorf("dedup: %w", err)
	}
	if !claimed {
		d.metrics.NotificationsDeduped.WithLabelValues(instance).Inc()
		d.Log.Debug("duplicate notification suppressed", "instance", instance, "destination", dest.Name)
		return nil
	}
	defer d.LockGroup(instance + "|" + dest.Name + "|" + wm.GroupKey)()
	if resolved {
		err = d.deliverResolved(ctx, instance, dest, wm)
	} else {
		err = d.deliverFiring(ctx, instance, dest, wm)
	}
	if err != nil {
		// Let a webhook retry (or the next repeat) try again.
		_ = d.Store.ReleaseDedup(context.WithoutCancel(ctx), key)
		return err
	}
	d.metrics.NotificationsSent.WithLabelValues(instance).Inc()
	return nil
}

func (d *Dispatcher) renderParts(instance string, dest *config.Destination, wm *alertmanager.WebhookMessage) ([]string, error) {
	return d.Renderer.Message(dest.Template, d.DataFor(instance, dest.Name, wm))
}

// sendParts sends rendered parts, putting the keyboard on the last one.
func (d *Dispatcher) sendParts(ctx context.Context, dest *config.Destination, parts []string, kb models.ReplyMarkup, replyTo int, silent bool) (first, last int, err error) {
	for i, text := range parts {
		p := &bot.SendMessageParams{
			ChatID: dest.ChatID, MessageThreadID: dest.TopicID, Text: text, ParseMode: models.ParseModeHTML,
			DisableNotification: silent || i > 0, LinkPreviewOptions: noPreview(),
		}
		if i == 0 && replyTo != 0 {
			p.ReplyParameters = &models.ReplyParameters{MessageID: replyTo, AllowSendingWithoutReply: true}
		}
		if i == len(parts)-1 && kb != nil {
			p.ReplyMarkup = kb
		}
		msg, err := d.Sender.Send(ctx, p)
		if err != nil && telegram.IsInvalidButtonURL(err) {
			if ikb, ok := p.ReplyMarkup.(*models.InlineKeyboardMarkup); ok {
				d.Log.Warn("telegram rejected a link button; sending without links. Set alertmanagers[].external_url to a public URL",
					"err", err)
				p.ReplyMarkup = render.WithoutURLButtons(ikb)
				msg, err = d.Sender.Send(ctx, p)
			}
		}
		if err != nil {
			return first, last, err
		}
		if i == 0 {
			first = msg.ID
		}
		last = msg.ID
	}
	return first, last, nil
}

func (d *Dispatcher) deliverFiring(ctx context.Context, instance string, dest *config.Destination, wm *alertmanager.WebhookMessage) error {
	parts, err := d.renderParts(instance, dest, wm)
	if err != nil {
		return err
	}
	payload, err := json.Marshal(wm)
	if err != nil {
		return err
	}
	m := &store.Message{
		Instance: instance, Destination: dest.Name, ChatID: dest.ChatID, TopicID: dest.TopicID, GroupKey: wm.GroupKey,
		Status: wm.Status, Payload: string(payload), BaseText: parts[len(parts)-1], Token: NewToken(), HasKeyboard: true,
	}
	// Repeat notifications keep an acknowledgement given earlier in the same episode.
	if ack, ok := d.CarriedAck(ctx, instance, wm.Firing()); ok {
		m.AckBy, m.AckAt = ack.By, ack.At
		send := append([]string(nil), parts...)
		send[len(send)-1] = render.Compose(m.BaseText, d.Renderer.StatusBlock(render.State{AckBy: ack.By, AckAt: ack.At}))
		parts = send
	}
	kb := d.Keyboard(m, wm, false)
	var markup models.ReplyMarkup
	if kb != nil {
		markup = kb
	}
	first, last, err := d.sendParts(ctx, dest, parts, markup, 0, dest.Silent)
	if err != nil {
		return err
	}
	m.FirstMessageID, m.MessageID = first, last
	m.ChatID = d.Sender.ResolveChat(dest.ChatID)
	return d.save(ctx, m)
}

func (d *Dispatcher) save(ctx context.Context, m *store.Message) error {
	ctx = context.WithoutCancel(ctx) // the message is already in Telegram; persist it even during shutdown
	if err := d.Store.InsertMessage(ctx, m); err != nil {
		return fmt.Errorf("store message: %w", err)
	}
	if m.HasKeyboard {
		now := time.Now()
		if err := d.Store.InsertToken(ctx, &store.Token{Token: m.Token, Kind: store.TokenMessage, Instance: m.Instance,
			ChatID: m.ChatID, MessageRef: m.ID, CreatedAt: now, ExpiresAt: now.Add(d.tokenTTL())}); err != nil {
			return fmt.Errorf("store token: %w", err)
		}
	}
	return nil
}

func (d *Dispatcher) deliverResolved(ctx context.Context, instance string, dest *config.Destination, wm *alertmanager.WebhookMessage) error {
	prev, err := d.Store.LastMessageForGroup(ctx, instance, dest.Name, wm.GroupKey)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return err
	}
	if prev != nil && prev.Status != alertmanager.StatusFiring {
		prev = nil
	}
	now := time.Now()
	if prev != nil && (dest.SkipResolvedIfSilenced == nil || *dest.SkipResolvedIfSilenced) {
		sils, err := d.Store.SilencesForMessage(ctx, prev.ID, false)
		if err != nil {
			return err
		}
		if len(sils) > 0 {
			// The chat already decided to silence this group: mark it resolved without a new message.
			prev.Status = alertmanager.StatusResolved
			prev.ResolvedAt = now
			prev.HasKeyboard = false
			if err := d.Refresh(ctx, prev); err != nil {
				d.Log.Warn("could not update firing message after resolve", "err", err, "message_ref", prev.ID)
			}
			return d.Store.UpdateMessage(context.WithoutCancel(ctx), prev)
		}
	}
	parts, err := d.renderParts(instance, dest, wm)
	if err != nil {
		return err
	}
	payload, err := json.Marshal(wm)
	if err != nil {
		return err
	}
	mode := dest.ResolvedMode
	if prev == nil {
		mode = config.ResolvedNew
	}
	switch mode {
	case config.ResolvedEdit:
		prev.Status = alertmanager.StatusResolved
		prev.ResolvedAt = now
		prev.Payload = string(payload)
		prev.BaseText = render.TruncateHTML(joinParts(parts), render.MaxMessageLength)
		prev.HasKeyboard = false
		prev.Details = false
		if err := d.Refresh(ctx, prev); err != nil {
			return err
		}
		return d.Store.UpdateMessage(context.WithoutCancel(ctx), prev)
	case config.ResolvedReply:
		first, last, err := d.sendParts(ctx, dest, parts, nil, prev.MessageID, dest.ResolvedSilent())
		if err != nil {
			return err
		}
		prev.Status = alertmanager.StatusResolved
		prev.ResolvedAt = now
		prev.HasKeyboard = false
		if err := d.Refresh(ctx, prev); err != nil {
			d.Log.Warn("could not update firing message after resolve", "err", err, "message_ref", prev.ID)
		}
		if err := d.Store.UpdateMessage(context.WithoutCancel(ctx), prev); err != nil {
			return err
		}
		return d.save(ctx, &store.Message{Instance: instance, Destination: dest.Name, ChatID: d.Sender.ResolveChat(dest.ChatID),
			TopicID: dest.TopicID, FirstMessageID: first, MessageID: last, GroupKey: wm.GroupKey, Status: wm.Status,
			Payload: string(payload), BaseText: parts[len(parts)-1], Token: NewToken(), ResolvedAt: now})
	default:
		first, last, err := d.sendParts(ctx, dest, parts, nil, 0, dest.ResolvedSilent())
		if err != nil {
			return err
		}
		if prev != nil {
			// Retire the firing message so its buttons no longer act on stale alerts.
			prev.Status = alertmanager.StatusResolved
			prev.ResolvedAt = now
			prev.HasKeyboard = false
			if err := d.Refresh(ctx, prev); err != nil {
				d.Log.Warn("could not update firing message after resolve", "err", err, "message_ref", prev.ID)
			}
			if err := d.Store.UpdateMessage(context.WithoutCancel(ctx), prev); err != nil {
				return err
			}
		}
		return d.save(ctx, &store.Message{Instance: instance, Destination: dest.Name, ChatID: d.Sender.ResolveChat(dest.ChatID),
			TopicID: dest.TopicID, FirstMessageID: first, MessageID: last, GroupKey: wm.GroupKey, Status: wm.Status,
			Payload: string(payload), BaseText: parts[len(parts)-1], Token: NewToken(), ResolvedAt: now})
	}
}

func joinParts(parts []string) string {
	out := ""
	for i, p := range parts {
		if i > 0 {
			out += "\n\n"
		}
		out += p
	}
	return out
}
