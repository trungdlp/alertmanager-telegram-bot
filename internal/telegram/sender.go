// Package telegram wraps the Bot API client with rate limiting, retries and
// chat migration handling.
package telegram

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"
	"golang.org/x/time/rate"

	"github.com/trungdlp/alertmanager-telegram-bot/internal/metrics"
	"github.com/trungdlp/alertmanager-telegram-bot/internal/retry"
)

// API is the subset of *bot.Bot used by the application.
type API interface {
	SendMessage(ctx context.Context, params *bot.SendMessageParams) (*models.Message, error)
	EditMessageText(ctx context.Context, params *bot.EditMessageTextParams) (*models.Message, error)
	EditMessageReplyMarkup(ctx context.Context, params *bot.EditMessageReplyMarkupParams) (*models.Message, error)
	AnswerCallbackQuery(ctx context.Context, params *bot.AnswerCallbackQueryParams) (bool, error)
}

var _ API = (*bot.Bot)(nil)

// Limits configures pacing.
type Limits struct {
	GlobalPerSecond   float64
	PerChatPerSecond  float64
	PerGroupPerMinute float64
}

// Sender sends and edits messages with rate limiting and retries.
type Sender struct {
	api     API
	limits  Limits
	global  *rate.Limiter
	policy  retry.Policy
	log     *slog.Logger
	metrics *metrics.Metrics

	mu       sync.Mutex
	perChat  map[int64]*rate.Limiter
	migrated map[int64]int64

	// OnMigrate is called when Telegram reports a group was upgraded to a supergroup.
	OnMigrate func(from, to int64)
	// Timeout bounds each individual API attempt (0 = no extra bound).
	Timeout time.Duration
}

// NewSender builds a Sender.
func NewSender(api API, limits Limits, policy retry.Policy, log *slog.Logger, m *metrics.Metrics) *Sender {
	if limits.GlobalPerSecond <= 0 {
		limits.GlobalPerSecond = 25
	}
	if limits.PerChatPerSecond <= 0 {
		limits.PerChatPerSecond = 1
	}
	if limits.PerGroupPerMinute <= 0 {
		limits.PerGroupPerMinute = 20
	}
	return &Sender{
		api:      api,
		limits:   limits,
		global:   rate.NewLimiter(rate.Limit(limits.GlobalPerSecond), max(1, int(limits.GlobalPerSecond))),
		policy:   policy,
		log:      log,
		metrics:  m,
		perChat:  map[int64]*rate.Limiter{},
		migrated: map[int64]int64{},
	}
}

func (s *Sender) chatLimiter(chatID int64) *rate.Limiter {
	s.mu.Lock()
	defer s.mu.Unlock()
	l, ok := s.perChat[chatID]
	if !ok {
		if chatID < 0 { // groups, supergroups and channels
			l = rate.NewLimiter(rate.Limit(s.limits.PerGroupPerMinute/60), 3)
		} else {
			l = rate.NewLimiter(rate.Limit(s.limits.PerChatPerSecond), 1)
		}
		s.perChat[chatID] = l
	}
	return l
}

// ResolveChat returns the current chat ID, following known migrations.
func (s *Sender) ResolveChat(chatID int64) int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := 0; i < 3; i++ {
		to, ok := s.migrated[chatID]
		if !ok {
			break
		}
		chatID = to
	}
	return chatID
}

func (s *Sender) wait(ctx context.Context, chatID int64) error {
	if err := s.global.Wait(ctx); err != nil {
		return err
	}
	return s.chatLimiter(chatID).Wait(ctx)
}

// IsNotModified reports Telegram's "message is not modified" error.
func IsNotModified(err error) bool {
	return err != nil && strings.Contains(err.Error(), "message is not modified")
}

// IsInvalidButtonURL reports Telegram rejecting a URL button.
func IsInvalidButtonURL(err error) bool {
	if err == nil {
		return false
	}
	e := strings.ToLower(err.Error())
	return strings.Contains(e, "button_url_invalid") || strings.Contains(e, "wrong http url") ||
		strings.Contains(e, "wrong url host") || strings.Contains(e, "unsupported url protocol")
}

// IsMessageGone reports errors meaning the target message no longer exists or cannot be edited.
func IsMessageGone(err error) bool {
	if err == nil {
		return false
	}
	e := err.Error()
	return strings.Contains(e, "message to edit not found") || strings.Contains(e, "message can't be edited") ||
		strings.Contains(e, "MESSAGE_ID_INVALID")
}

func codeClass(err error) string {
	switch {
	case bot.IsTooManyRequestsError(err):
		return "429"
	case bot.IsMigrateError(err), errors.Is(err, bot.ErrorBadRequest):
		return "400"
	case errors.Is(err, bot.ErrorUnauthorized):
		return "401"
	case errors.Is(err, bot.ErrorForbidden):
		return "403"
	case errors.Is(err, bot.ErrorNotFound):
		return "404"
	case errors.Is(err, bot.ErrorConflict):
		return "409"
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		return "timeout"
	case strings.Contains(err.Error(), "error response from telegram"):
		return "5xx"
	default:
		return "network"
	}
}

// classify maps a Bot API error to a retry decision.
func classify(err error) error {
	var tmr *bot.TooManyRequestsError
	if errors.As(err, &tmr) {
		return &retry.AfterError{Err: err, After: time.Duration(tmr.RetryAfter)*time.Second + 100*time.Millisecond}
	}
	if errors.Is(err, bot.ErrorBadRequest) || errors.Is(err, bot.ErrorForbidden) ||
		errors.Is(err, bot.ErrorUnauthorized) || errors.Is(err, bot.ErrorNotFound) || errors.Is(err, bot.ErrorConflict) {
		return retry.Permanent(err)
	}
	if errors.Is(err, context.Canceled) {
		return retry.Permanent(err)
	}
	return err
}

// call runs fn with pacing, retries and migration handling. fn receives the chat ID to use.
func (s *Sender) call(ctx context.Context, method string, chatID int64, fn func(ctx context.Context, chatID int64) error) error {
	migrations := 0
	return retry.Do(ctx, s.policy, func(int) error {
		for {
			cid := s.ResolveChat(chatID)
			if err := s.wait(ctx, cid); err != nil {
				return retry.Permanent(err)
			}
			s.metrics.TelegramRequests.WithLabelValues(method).Inc()
			err := s.attempt(ctx, cid, fn)
			if err == nil || IsNotModified(err) {
				return nil
			}
			s.metrics.TelegramAPIErrors.WithLabelValues(method, codeClass(err)).Inc()
			var me *bot.MigrateError
			if errors.As(err, &me) && me.MigrateToChatID != 0 && migrations < 2 {
				migrations++
				to := int64(me.MigrateToChatID)
				s.mu.Lock()
				s.migrated[cid] = to
				s.mu.Unlock()
				s.log.Warn("telegram chat was migrated to a supergroup; update chat_id in your config",
					"old_chat_id", cid, "new_chat_id", to)
				if s.OnMigrate != nil {
					s.OnMigrate(cid, to)
				}
				continue
			}
			return classify(err)
		}
	}, func(attempt int, err error, wait time.Duration) {
		s.metrics.Retries.WithLabelValues("telegram").Inc()
		s.log.Warn("telegram request failed, retrying", "method", method, "attempt", attempt, "wait", wait, "err", err)
	})
}

func (s *Sender) attempt(ctx context.Context, cid int64, fn func(ctx context.Context, chatID int64) error) error {
	if s.Timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, s.Timeout)
		defer cancel()
	}
	return fn(ctx, cid)
}

// Send sends a message. ChatID must be an int64.
func (s *Sender) Send(ctx context.Context, p *bot.SendMessageParams) (*models.Message, error) {
	chatID, ok := p.ChatID.(int64)
	if !ok {
		return nil, fmt.Errorf("chat id must be int64")
	}
	var msg *models.Message
	err := s.call(ctx, "sendMessage", chatID, func(ctx context.Context, cid int64) error {
		cp := *p
		cp.ChatID = cid
		m, err := s.api.SendMessage(ctx, &cp)
		if err == nil {
			msg = m
		}
		return err
	})
	if err != nil {
		return nil, err
	}
	if msg == nil {
		return nil, errors.New("sendMessage returned no message")
	}
	return msg, nil
}

// Edit edits a message's text (and keyboard). "Not modified" is treated as success.
func (s *Sender) Edit(ctx context.Context, p *bot.EditMessageTextParams) error {
	chatID, ok := p.ChatID.(int64)
	if !ok {
		return fmt.Errorf("chat id must be int64")
	}
	return s.call(ctx, "editMessageText", chatID, func(ctx context.Context, cid int64) error {
		cp := *p
		cp.ChatID = cid
		_, err := s.api.EditMessageText(ctx, &cp)
		return err
	})
}

// EditMarkup edits a message's inline keyboard.
func (s *Sender) EditMarkup(ctx context.Context, p *bot.EditMessageReplyMarkupParams) error {
	chatID, ok := p.ChatID.(int64)
	if !ok {
		return fmt.Errorf("chat id must be int64")
	}
	return s.call(ctx, "editMessageReplyMarkup", chatID, func(ctx context.Context, cid int64) error {
		cp := *p
		cp.ChatID = cid
		_, err := s.api.EditMessageReplyMarkup(ctx, &cp)
		return err
	})
}

// Answer answers a callback query. It is not rate limited (Telegram expects a fast answer)
// and is attempted once; failures are logged only.
func (s *Sender) Answer(ctx context.Context, id, text string, alert bool) {
	if len([]rune(text)) > 200 {
		text = string([]rune(text)[:199]) + "…"
	}
	s.metrics.TelegramRequests.WithLabelValues("answerCallbackQuery").Inc()
	if _, err := s.api.AnswerCallbackQuery(ctx, &bot.AnswerCallbackQueryParams{CallbackQueryID: id, Text: text, ShowAlert: alert}); err != nil {
		s.metrics.TelegramAPIErrors.WithLabelValues("answerCallbackQuery", codeClass(err)).Inc()
		s.log.Debug("answerCallbackQuery failed", "err", err)
	}
}
