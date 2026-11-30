package retry

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestBackoffBounds(t *testing.T) {
	p := Policy{MaxAttempts: 10, InitialBackoff: 100 * time.Millisecond, MaxBackoff: time.Second}
	for n := 1; n < 20; n++ {
		d := p.Backoff(n)
		if d < 50*time.Millisecond || d > time.Second {
			t.Fatalf("attempt %d: %v", n, d)
		}
	}
}

func TestDo(t *testing.T) {
	p := Policy{MaxAttempts: 3, InitialBackoff: time.Millisecond, MaxBackoff: time.Millisecond}
	calls := 0
	err := Do(context.Background(), p, func(int) error { calls++; return errors.New("x") }, nil)
	if err == nil || calls != 3 {
		t.Fatalf("calls %d err %v", calls, err)
	}
	calls = 0
	perm := errors.New("perm")
	err = Do(context.Background(), p, func(int) error { calls++; return Permanent(perm) }, nil)
	if !errors.Is(err, perm) || calls != 1 || IsPermanent(err) {
		t.Fatalf("permanent: calls %d err %v", calls, err)
	}
	calls = 0
	err = Do(context.Background(), p, func(int) error {
		calls++
		if calls < 2 {
			return errors.New("transient")
		}
		return nil
	}, nil)
	if err != nil || calls != 2 {
		t.Fatal(err)
	}
}

func TestRetryAfterHonored(t *testing.T) {
	p := Policy{MaxAttempts: 2, InitialBackoff: time.Hour, MaxBackoff: time.Hour}
	var waited time.Duration
	start := time.Now()
	_ = Do(context.Background(), p, func(int) error {
		return &AfterError{Err: errors.New("429"), After: 20 * time.Millisecond}
	}, func(_ int, _ error, w time.Duration) { waited = w })
	if waited != 20*time.Millisecond || time.Since(start) > time.Second {
		t.Fatalf("waited %v", waited)
	}
}

func TestContextCancel(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	p := Policy{MaxAttempts: 5, InitialBackoff: time.Second, MaxBackoff: time.Second}
	err := Do(ctx, p, func(int) error { return errors.New("x") }, nil)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("got %v", err)
	}
}
