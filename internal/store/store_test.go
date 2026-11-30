package store

import (
	"context"
	"errors"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

func open(t *testing.T) *Store {
	t.Helper()
	s, err := Open(filepath.Join(t.TempDir(), "sub", "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

func TestMigrationsIdempotent(t *testing.T) {
	p := filepath.Join(t.TempDir(), "state.db")
	s, err := Open(p)
	if err != nil {
		t.Fatal(err)
	}
	_ = s.Close()
	s, err = Open(p)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if err := s.Ping(context.Background()); err != nil {
		t.Fatal(err)
	}
	var mode string
	_ = s.db.QueryRow("PRAGMA journal_mode").Scan(&mode)
	if mode != "wal" {
		t.Fatalf("journal_mode %s", mode)
	}
}

func TestRefuseDowngrade(t *testing.T) {
	p := filepath.Join(t.TempDir(), "state.db")
	s, _ := Open(p)
	_, _ = s.db.Exec("UPDATE schema_version SET version = 999")
	_ = s.Close()
	if _, err := Open(p); err == nil {
		t.Fatal("expected downgrade refusal")
	}
}

func TestMessagesAndTokens(t *testing.T) {
	s := open(t)
	ctx := context.Background()
	m := &Message{Instance: "a", Destination: "d", ChatID: -1, MessageID: 5, FirstMessageID: 4, GroupKey: "g",
		Status: "firing", Payload: "{}", BaseText: "x", Token: "tok", HasKeyboard: true}
	if err := s.InsertMessage(ctx, m); err != nil || m.ID == 0 {
		t.Fatal(err)
	}
	m.AckBy, m.AckAt = "@u", time.Now()
	if err := s.UpdateMessage(ctx, m); err != nil {
		t.Fatal(err)
	}
	got, err := s.LastMessageForGroup(ctx, "a", "d", "g")
	if err != nil || got.ID != m.ID || got.AckBy != "@u" || got.AckAt.IsZero() || !got.HasKeyboard {
		t.Fatalf("%+v %v", got, err)
	}
	if _, err := s.LastMessageForGroup(ctx, "a", "d", "other"); !errors.Is(err, ErrNotFound) {
		t.Fatal("expected not found")
	}
	now := time.Now()
	if err := s.InsertToken(ctx, &Token{Token: "t1", Kind: TokenMessage, Instance: "a", ChatID: -1, MessageRef: m.ID, ExpiresAt: now.Add(time.Hour)}); err != nil {
		t.Fatal(err)
	}
	if err := s.InsertToken(ctx, &Token{Token: "t2", Kind: TokenMessage, Instance: "a", ChatID: -1, ExpiresAt: now.Add(-time.Second)}); err != nil {
		t.Fatal(err)
	}
	if tok, err := s.GetToken(ctx, "t1"); err != nil || tok.MessageRef != m.ID {
		t.Fatalf("%+v %v", tok, err)
	}
	if _, err := s.GetToken(ctx, "t2"); !errors.Is(err, ErrNotFound) {
		t.Fatal("expired token must be not found")
	}
	if err := s.MigrateChat(ctx, -1, -100); err != nil {
		t.Fatal(err)
	}
	if tok, _ := s.GetToken(ctx, "t1"); tok.ChatID != -100 {
		t.Fatal("token chat not migrated")
	}
}

func TestDedupClaim(t *testing.T) {
	s := open(t)
	ctx := context.Background()
	now := time.Now()
	s.SetClock(func() time.Time { return now })
	ok, _ := s.ClaimDedup(ctx, "k", time.Minute)
	again, _ := s.ClaimDedup(ctx, "k", time.Minute)
	if !ok || again {
		t.Fatal("claim semantics")
	}
	now = now.Add(2 * time.Minute)
	if ok, _ := s.ClaimDedup(ctx, "k", time.Minute); !ok {
		t.Fatal("expired claim must be reclaimable")
	}
	_ = s.ReleaseDedup(ctx, "k")
	if ok, _ := s.ClaimDedup(ctx, "k", time.Minute); !ok {
		t.Fatal("released claim must be reclaimable")
	}
}

func TestDedupConcurrent(t *testing.T) {
	s := open(t)
	var wg sync.WaitGroup
	var mu sync.Mutex
	wins := 0
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ok, err := s.ClaimDedup(context.Background(), "same", time.Minute)
			if err != nil {
				t.Error(err)
			}
			if ok {
				mu.Lock()
				wins++
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	if wins != 1 {
		t.Fatalf("wins = %d", wins)
	}
}

func TestSilencesAndCallbacks(t *testing.T) {
	s := open(t)
	ctx := context.Background()
	sl := &Silence{Instance: "a", ID: "s1", MessageRef: 1, Matchers: "[]", StartsAt: time.Now(), EndsAt: time.Now().Add(time.Hour), Actor: "@u", State: "active"}
	if err := s.UpsertSilence(ctx, sl); err != nil {
		t.Fatal(err)
	}
	// Upsert with message_ref 0 keeps the original link.
	sl2 := *sl
	sl2.MessageRef = 0
	sl2.EndsAt = time.Now().Add(2 * time.Hour)
	if err := s.UpsertSilence(ctx, &sl2); err != nil {
		t.Fatal(err)
	}
	got, _ := s.SilencesForMessage(ctx, 1, true)
	if len(got) != 1 || got[0].EndsAt.Before(time.Now().Add(90*time.Minute)) {
		t.Fatalf("%+v", got)
	}
	_ = s.SetSilenceState(ctx, "a", "s1", "expired", time.Now())
	if got, _ := s.SilencesForMessage(ctx, 1, true); len(got) != 0 {
		t.Fatal("expired must be filtered")
	}
	if act, _ := s.ActiveSilences(ctx); len(act) != 0 {
		t.Fatal("active")
	}
	first, _ := s.MarkCallbackProcessed(ctx, "cb1")
	second, _ := s.MarkCallbackProcessed(ctx, "cb1")
	if !first || second {
		t.Fatal("callback replay detection")
	}
}

func TestPendingAndCleanup(t *testing.T) {
	s := open(t)
	ctx := context.Background()
	now := time.Now()
	s.SetClock(func() time.Time { return now })
	_ = s.SetPending(ctx, &Pending{ChatID: 1, UserID: 2, Token: "t", Op: "silence", PromptMessageID: 9, ExpiresAt: now.Add(time.Minute)})
	if p, err := s.GetPending(ctx, 1, 2); err != nil || p.PromptMessageID != 9 {
		t.Fatal(err)
	}
	m := &Message{Instance: "a", Destination: "d", ChatID: 1, MessageID: 1, GroupKey: "g", Status: "firing", Payload: "{}", Token: "x"}
	_ = s.InsertMessage(ctx, m)
	now = now.Add(48 * time.Hour)
	if _, err := s.GetPending(ctx, 1, 2); !errors.Is(err, ErrNotFound) {
		t.Fatal("pending must expire")
	}
	n, err := s.Cleanup(ctx, 24*time.Hour)
	if err != nil || n < 2 {
		t.Fatalf("cleanup removed %d: %v", n, err)
	}
	if _, err := s.GetMessage(ctx, m.ID); !errors.Is(err, ErrNotFound) {
		t.Fatal("old message must be removed")
	}
}

func TestAcks(t *testing.T) {
	s := open(t)
	ctx := context.Background()
	t0 := time.Date(2026, 11, 30, 10, 0, 0, 0, time.UTC)
	k1, k2 := NewAckKey("fp1", t0), NewAckKey("fp2", t0)
	if err := s.SaveAcks(ctx, "a", []AckKey{k1}, "@first", t0.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	// A second ack of the same episode keeps the first one.
	_ = s.SaveAcks(ctx, "a", []AckKey{k1, k2}, "@second", t0.Add(2*time.Minute))
	got, err := s.Acks(ctx, "a", []AckKey{k1, k2, NewAckKey("fp1", t0.Add(time.Hour))})
	if err != nil || len(got) != 2 || got[k1].By != "@first" || got[k2].By != "@second" {
		t.Fatalf("%+v %v", got, err)
	}
	// The same instant in another location is the same key.
	if _, ok := got[NewAckKey("fp1", t0.In(time.FixedZone("x", 7*3600)))]; !ok {
		t.Fatal("key must not depend on location")
	}
	if other, _ := s.Acks(ctx, "b", []AckKey{k1}); len(other) != 0 {
		t.Fatal("acks are per instance")
	}
}
