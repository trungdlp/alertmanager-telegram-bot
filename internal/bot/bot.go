// Package bot handles Telegram updates: commands, inline buttons and replies.
package bot

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	tgbot "github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"
	"golang.org/x/time/rate"

	"github.com/trungdlp/alertmanager-telegram-bot/internal/auth"
	"github.com/trungdlp/alertmanager-telegram-bot/internal/config"
	"github.com/trungdlp/alertmanager-telegram-bot/internal/metrics"
	"github.com/trungdlp/alertmanager-telegram-bot/internal/notify"
	"github.com/trungdlp/alertmanager-telegram-bot/internal/silence"
	"github.com/trungdlp/alertmanager-telegram-bot/internal/store"
	"github.com/trungdlp/alertmanager-telegram-bot/internal/telegram"
)

// pendingTTL bounds how long a custom-duration prompt waits for a reply.
const pendingTTL = 5 * time.Minute

// Handler processes Telegram updates.
type Handler struct {
	cfg      *config.Config
	rbac     *auth.RBAC
	svc      *silence.Service
	disp     *notify.Dispatcher
	store    *store.Store
	sender   *telegram.Sender
	metrics  *metrics.Metrics
	log      *slog.Logger
	username string
	started  time.Time

	limMu    sync.Mutex
	limiters map[int64]*rate.Limiter
}

// Deps groups Handler dependencies.
type Deps struct {
	Config     *config.Config
	RBAC       *auth.RBAC
	Silences   *silence.Service
	Dispatcher *notify.Dispatcher
	Store      *store.Store
	Sender     *telegram.Sender
	Metrics    *metrics.Metrics
	Log        *slog.Logger
}

// New builds a Handler.
func New(d Deps) *Handler {
	return &Handler{cfg: d.Config, rbac: d.RBAC, svc: d.Silences, disp: d.Dispatcher, store: d.Store, sender: d.Sender,
		metrics: d.Metrics, log: d.Log, started: time.Now(), limiters: map[int64]*rate.Limiter{}}
}

// SetUsername sets the bot username (used to accept /cmd@username in groups).
func (h *Handler) SetUsername(u string) { h.username = u }

// Commands lists the bot commands for setMyCommands.
func Commands() []models.BotCommand {
	return []models.BotCommand{
		{Command: "alerts", Description: "List active alerts"},
		{Command: "silences", Description: "List active silences"},
		{Command: "silence", Description: "Create a silence: /silence 2h alertname=\"X\" job=\"y\" -- reason"},
		{Command: "unsilence", Description: "Expire a silence: /unsilence <id>"},
		{Command: "status", Description: "Alertmanager and bot status"},
		{Command: "whoami", Description: "Show your Telegram IDs and role"},
		{Command: "help", Description: "Show help"},
		{Command: "version", Description: "Show bot version"},
	}
}

// HandleUpdate is a go-telegram/bot handler (use with bot.WithDefaultHandler).
func (h *Handler) HandleUpdate(ctx context.Context, _ *tgbot.Bot, upd *models.Update) {
	h.Handle(ctx, upd)
}

// Handle processes one update.
func (h *Handler) Handle(ctx context.Context, upd *models.Update) {
	defer func() {
		if r := recover(); r != nil {
			h.log.Error("panic while handling update", "panic", r, "update_id", upd.ID)
		}
	}()
	switch {
	case upd.CallbackQuery != nil:
		h.handleCallback(ctx, upd.CallbackQuery)
	case upd.Message != nil:
		h.handleMessage(ctx, upd.Message)
	}
}

func actorOf(u *models.User) silence.Actor {
	if u == nil {
		return silence.Actor{}
	}
	name := strings.TrimSpace(u.FirstName + " " + u.LastName)
	return silence.Actor{ID: u.ID, Username: u.Username, Name: name}
}

func (h *Handler) allowAction(userID int64) bool {
	h.limMu.Lock()
	defer h.limMu.Unlock()
	if !h.rbac.KnownUser(userID) {
		userID = 0 // users without a role share one limiter so the map stays bounded
	}
	l, ok := h.limiters[userID]
	if !ok {
		per := h.cfg.Callbacks.UserRatePerMin
		l = rate.NewLimiter(rate.Limit(float64(per)/60), max(5, per/2))
		h.limiters[userID] = l
	}
	return l.Allow()
}

func (h *Handler) handleMessage(ctx context.Context, msg *models.Message) {
	if msg.From == nil || msg.From.IsBot {
		return
	}
	private := msg.Chat.Type == models.ChatTypePrivate
	text := strings.TrimSpace(msg.Text)
	if strings.HasPrefix(text, "/") {
		cmd, args, ok := h.parseCommand(text)
		if !ok {
			return
		}
		// /whoami works in any chat (and /start in private chats) so users can find
		// the user and chat IDs needed for the config. They reveal nothing else.
		if !(cmd == "whoami" || (private && cmd == "start")) && !h.rbac.ChatAllowed(msg.Chat.ID, private) {
			h.log.Debug("ignoring command from chat not in allowlist", "chat_id", msg.Chat.ID, "command", cmd)
			return
		}
		if !h.allowAction(msg.From.ID) {
			h.log.Debug("command rate limited", "user_id", msg.From.ID)
			return
		}
		h.handleCommand(ctx, msg, cmd, args)
		return
	}
	if !h.rbac.ChatAllowed(msg.Chat.ID, private) {
		return
	}
	h.handlePendingInput(ctx, msg, private)
}

// parseCommand splits "/cmd@bot args" and drops commands addressed to other bots.
func (h *Handler) parseCommand(text string) (string, string, bool) {
	first, rest, _ := strings.Cut(text, " ")
	if i := strings.IndexAny(first, "\n"); i >= 0 {
		rest = first[i+1:] + " " + rest
		first = first[:i]
	}
	name := strings.TrimPrefix(first, "/")
	if n, target, found := strings.Cut(name, "@"); found {
		if h.username != "" && !strings.EqualFold(target, h.username) {
			return "", "", false
		}
		name = n
	}
	return strings.ToLower(name), strings.TrimSpace(rest), name != ""
}

// reply sends an HTML message to the chat of msg, in the same topic, as a reply.
func (h *Handler) reply(ctx context.Context, msg *models.Message, text string, kb models.ReplyMarkup) (*models.Message, error) {
	p := &tgbot.SendMessageParams{
		ChatID: msg.Chat.ID, Text: text, ParseMode: models.ParseModeHTML, ReplyMarkup: kb,
		ReplyParameters:    &models.ReplyParameters{MessageID: msg.ID, AllowSendingWithoutReply: true},
		LinkPreviewOptions: noPreview(),
	}
	if msg.IsTopicMessage {
		p.MessageThreadID = msg.MessageThreadID
	}
	m, err := h.sender.Send(ctx, p)
	if err != nil {
		h.log.Error("send reply", "err", err, "chat_id", msg.Chat.ID)
	}
	return m, err
}

func noPreview() *models.LinkPreviewOptions {
	t := true
	return &models.LinkPreviewOptions{IsDisabled: &t}
}

// editText edits a message (used for confirmation and list messages).
func (h *Handler) editText(ctx context.Context, chatID int64, messageID int, text string, kb *models.InlineKeyboardMarkup) error {
	p := &tgbot.EditMessageTextParams{ChatID: chatID, MessageID: messageID, Text: text, ParseMode: models.ParseModeHTML,
		LinkPreviewOptions: noPreview()}
	if kb != nil {
		p.ReplyMarkup = kb
	}
	err := h.sender.Edit(ctx, p)
	if err != nil {
		h.log.Warn("edit message", "err", err, "chat_id", chatID, "message_id", messageID)
	}
	return err
}

// userError formats an error for display, never exposing internal details beyond the message.
func userError(err error) string {
	if errors.Is(err, context.DeadlineExceeded) {
		return "Alertmanager did not respond in time. Nothing was changed."
	}
	return truncateRunes(err.Error(), 180)
}

// resolveInstance picks the instance from --instance or the single configured one.
func (h *Handler) resolveInstance(flag string) (string, error) {
	if flag != "" {
		if _, ok := h.cfg.Instance(flag); !ok {
			return "", fmt.Errorf("unknown instance %q (configured: %s)", flag, strings.Join(h.cfg.InstanceNames(), ", "))
		}
		return flag, nil
	}
	if names := h.cfg.InstanceNames(); len(names) == 1 {
		return names[0], nil
	}
	return "", fmt.Errorf("more than one Alertmanager is configured; add --instance <name> (one of: %s)", strings.Join(h.cfg.InstanceNames(), ", "))
}
