package bot

import (
	"context"
	"time"
)

// Reconcile syncs tracked silences with Alertmanager and refreshes the messages
// whose silences expired or changed (including silences expired outside the bot).
func (h *Handler) Reconcile(ctx context.Context) {
	h.svc.Probe(ctx)
	changes, err := h.svc.Reconcile(ctx)
	if err != nil {
		h.log.Warn("silence reconciliation incomplete", "err", err)
	}
	refreshed := map[int64]bool{}
	for _, c := range changes {
		ref := c.Silence.MessageRef
		if ref == 0 || refreshed[ref] {
			continue
		}
		refreshed[ref] = true
		m, err := h.store.GetMessage(ctx, ref)
		if err != nil {
			continue
		}
		unlock := h.disp.LockGroup(h.groupLockKey(m))
		if m, err = h.store.GetMessage(ctx, ref); err == nil {
			if err := h.disp.Refresh(ctx, m); err != nil {
				h.log.Warn("refresh message after silence change", "err", err, "message_ref", ref)
			}
		}
		unlock()
	}
	if len(changes) > 0 {
		h.log.Info("silence reconciliation", "changed", len(changes), "messages_updated", len(refreshed))
	}
}

// RunReconciler reconciles immediately and then every interval until ctx is done.
func (h *Handler) RunReconciler(ctx context.Context, interval time.Duration) {
	h.Reconcile(ctx)
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			h.Reconcile(ctx)
		}
	}
}
