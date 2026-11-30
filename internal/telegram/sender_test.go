package telegram

import (
	"context"
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/go-telegram/bot"

	"github.com/trungdlp/alertmanager-telegram-bot/internal/metrics"
	"github.com/trungdlp/alertmanager-telegram-bot/internal/retry"
	"github.com/trungdlp/alertmanager-telegram-bot/internal/testutil"
)

func newSender(t *testing.T, fake *testutil.FakeTelegram, limits Limits) *Sender {
	t.Helper()
	b, err := bot.New(fake.Token, bot.WithServerURL(fake.Server.URL), bot.WithSkipGetMe())
	if err != nil {
		t.Fatal(err)
	}
	return NewSender(b, limits, retry.Policy{MaxAttempts: 3, InitialBackoff: 10 * time.Millisecond, MaxBackoff: 20 * time.Millisecond},
		slog.New(slog.NewTextHandler(io.Discard, nil)), metrics.New())
}

func TestSendAndRetryOn429(t *testing.T) {
	fake := testutil.NewFakeTelegram()
	defer fake.Close()
	fake.Fail("sendMessage", testutil.TGResponse{Code: 429, Description: "Too Many Requests: retry after 1", RetryAfter: 1})
	s := newSender(t, fake, Limits{GlobalPerSecond: 100, PerChatPerSecond: 100, PerGroupPerMinute: 6000})
	start := time.Now()
	msg, err := s.Send(context.Background(), &bot.SendMessageParams{ChatID: int64(-5), Text: "hi"})
	if err != nil {
		t.Fatal(err)
	}
	if time.Since(start) < time.Second {
		t.Fatal("retry_after not honored")
	}
	if msg.ID == 0 || len(fake.Calls("sendMessage")) != 2 {
		t.Fatalf("calls: %d", len(fake.Calls("sendMessage")))
	}
}

func TestNoRetryOn400(t *testing.T) {
	fake := testutil.NewFakeTelegram()
	defer fake.Close()
	fake.Fail("sendMessage", testutil.TGResponse{Code: 400, Description: "Bad Request: chat not found"})
	s := newSender(t, fake, Limits{})
	if _, err := s.Send(context.Background(), &bot.SendMessageParams{ChatID: int64(1), Text: "x"}); err == nil {
		t.Fatal("expected error")
	}
	if n := len(fake.Calls("sendMessage")); n != 1 {
		t.Fatalf("400 retried %d times", n)
	}
}

func TestRetryOn5xx(t *testing.T) {
	fake := testutil.NewFakeTelegram()
	defer fake.Close()
	fake.Fail("sendMessage", testutil.TGResponse{Code: 502, Description: "Bad Gateway"})
	s := newSender(t, fake, Limits{})
	if _, err := s.Send(context.Background(), &bot.SendMessageParams{ChatID: int64(1), Text: "x"}); err != nil {
		t.Fatal(err)
	}
	if n := len(fake.Calls("sendMessage")); n != 2 {
		t.Fatalf("calls %d", n)
	}
}

func TestChatMigration(t *testing.T) {
	fake := testutil.NewFakeTelegram()
	defer fake.Close()
	fake.Fail("sendMessage", testutil.TGResponse{Code: 400, Description: "Bad Request: group chat was upgraded to a supergroup chat", MigrateTo: -1009})
	s := newSender(t, fake, Limits{})
	var from, to int64
	s.OnMigrate = func(f, tt int64) { from, to = f, tt }
	if _, err := s.Send(context.Background(), &bot.SendMessageParams{ChatID: int64(-9), Text: "x"}); err != nil {
		t.Fatal(err)
	}
	calls := fake.Calls("sendMessage")
	if len(calls) != 2 || calls[1].Int("chat_id") != -1009 || from != -9 || to != -1009 {
		t.Fatalf("migration: %+v from %d to %d", calls, from, to)
	}
	if s.ResolveChat(-9) != -1009 {
		t.Fatal("mapping not remembered")
	}
}

func TestEditNotModifiedIsSuccess(t *testing.T) {
	fake := testutil.NewFakeTelegram()
	defer fake.Close()
	fake.Fail("editMessageText", testutil.TGResponse{Code: 400, Description: "Bad Request: message is not modified"})
	s := newSender(t, fake, Limits{})
	if err := s.Edit(context.Background(), &bot.EditMessageTextParams{ChatID: int64(1), MessageID: 1, Text: "x"}); err != nil {
		t.Fatal(err)
	}
}

func TestPerChatRateLimit(t *testing.T) {
	fake := testutil.NewFakeTelegram()
	defer fake.Close()
	s := newSender(t, fake, Limits{GlobalPerSecond: 1000, PerChatPerSecond: 10, PerGroupPerMinute: 1200})
	start := time.Now()
	for i := 0; i < 4; i++ {
		if _, err := s.Send(context.Background(), &bot.SendMessageParams{ChatID: int64(7), Text: "x"}); err != nil {
			t.Fatal(err)
		}
	}
	// 10/s with burst 1: 4 sends take at least ~300ms.
	if el := time.Since(start); el < 250*time.Millisecond {
		t.Fatalf("not rate limited: %v", el)
	}
}

func TestErrorClassifiers(t *testing.T) {
	if !IsInvalidButtonURL(errString("Bad Request: BUTTON_URL_INVALID")) || IsInvalidButtonURL(nil) {
		t.Fatal("button url")
	}
	if !IsMessageGone(errString("Bad Request: message to edit not found")) {
		t.Fatal("gone")
	}
}

type errString string

func (e errString) Error() string { return string(e) }
