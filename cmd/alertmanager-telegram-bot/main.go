// Command alertmanager-telegram-bot delivers Prometheus Alertmanager
// notifications to Telegram and manages Alertmanager silences from Telegram.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	tgbot "github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"

	"github.com/trungdlp/alertmanager-telegram-bot/internal/alertmanager"
	"github.com/trungdlp/alertmanager-telegram-bot/internal/auth"
	"github.com/trungdlp/alertmanager-telegram-bot/internal/bot"
	"github.com/trungdlp/alertmanager-telegram-bot/internal/config"
	"github.com/trungdlp/alertmanager-telegram-bot/internal/metrics"
	"github.com/trungdlp/alertmanager-telegram-bot/internal/notify"
	"github.com/trungdlp/alertmanager-telegram-bot/internal/render"
	"github.com/trungdlp/alertmanager-telegram-bot/internal/retry"
	"github.com/trungdlp/alertmanager-telegram-bot/internal/server"
	"github.com/trungdlp/alertmanager-telegram-bot/internal/silence"
	"github.com/trungdlp/alertmanager-telegram-bot/internal/store"
	"github.com/trungdlp/alertmanager-telegram-bot/internal/telegram"
	"github.com/trungdlp/alertmanager-telegram-bot/internal/version"
)

func main() {
	if err := run(os.Args[1:], os.Stdout, os.Stderr); err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
}

func run(args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("alertmanager-telegram-bot", flag.ContinueOnError)
	fs.SetOutput(stderr)
	configPath := fs.String("config", os.Getenv("AMTG_CONFIG"), "path to the YAML config file (env AMTG_CONFIG); optional when AMTG_* env vars are set")
	showVersion := fs.Bool("version", false, "print version and exit")
	checkConfig := fs.Bool("check-config", false, "validate the configuration and templates, then exit")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *showVersion {
		fmt.Fprintln(stdout, version.String())
		return nil
	}

	cfg, err := config.Load(*configPath)
	if err != nil {
		return fmt.Errorf("invalid configuration:\n%w", err)
	}
	renderer, err := render.New(cfg.Templates.Dir, cfg.Location(), cfg.Templates.TimeFormat)
	if err != nil {
		return err
	}
	for _, d := range cfg.Destinations {
		if !renderer.HasTemplate(d.Template) {
			return fmt.Errorf("destination %s: template set %q not found (define %[2]s.header and %[2]s.alert)", d.Name, d.Template)
		}
	}
	clients := map[string]silence.AMClient{}
	for _, am := range cfg.Alertmanagers {
		c, err := newAMClient(am)
		if err != nil {
			return fmt.Errorf("alertmanager %s: %w", am.Name, err)
		}
		clients[am.Name] = c
	}
	if *checkConfig {
		fmt.Fprintf(stdout, "configuration OK: %d alertmanager(s), %d destination(s), telegram mode %s\n",
			len(cfg.Alertmanagers), len(cfg.Destinations), cfg.Telegram.Mode)
		return nil
	}

	// Logs go to stdout: many log viewers mark every stderr line as an error.
	log := newLogger(cfg.Logging, stdout)
	slog.SetDefault(log)
	audit := log.With("logger", "audit")
	warnings(cfg, log)

	st, err := store.Open(cfg.Storage.Path)
	if err != nil {
		return fmt.Errorf("open storage: %w", err)
	}
	defer st.Close()

	m := metrics.New()
	for _, am := range cfg.Alertmanagers {
		m.AlertmanagerUp.WithLabelValues(am.Name).Set(0)
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	// botCtx outlives ctx so in-flight deliveries can finish during shutdown.
	botCtx, cancelBot := context.WithCancel(context.Background())
	defer cancelBot()

	var handler *bot.Handler
	pollTimeout := 50 * time.Second
	opts := []tgbot.Option{
		tgbot.WithSkipGetMe(),
		tgbot.WithServerURL(strings.TrimRight(cfg.Telegram.APIURL, "/")),
		tgbot.WithHTTPClient(pollTimeout, telegram.NewHTTPClient(pollTimeout+15*time.Second, cfg.Telegram.IPv4Only)),
		tgbot.WithDefaultHandler(func(ctx context.Context, b *tgbot.Bot, u *models.Update) { handler.HandleUpdate(ctx, b, u) }),
		tgbot.WithErrorsHandler(func(err error) { log.Warn("telegram client error", "err", err) }),
		tgbot.WithAllowedUpdates(tgbot.AllowedUpdates{"message", "callback_query"}),
		tgbot.WithWorkers(4),
	}
	if cfg.Telegram.Mode == "webhook" {
		opts = append(opts, tgbot.WithWebhookSecretToken(cfg.Telegram.Webhook.SecretToken.Value()))
	}
	tg, err := tgbot.New(cfg.Telegram.Token.Value(), opts...)
	if err != nil {
		return fmt.Errorf("telegram client: %w", err)
	}

	sender := telegram.NewSender(tg, telegram.Limits{
		GlobalPerSecond:   cfg.Telegram.RateLimit.GlobalPerSecond,
		PerChatPerSecond:  cfg.Telegram.RateLimit.PerChatPerSecond,
		PerGroupPerMinute: cfg.Telegram.RateLimit.PerGroupPerMinute,
	}, retry.Policy{
		MaxAttempts:    cfg.Telegram.Retry.MaxAttempts,
		InitialBackoff: cfg.Telegram.Retry.InitialBackoff.D(),
		MaxBackoff:     cfg.Telegram.Retry.MaxBackoff.D(),
	}, log, m)
	sender.Timeout = cfg.Telegram.Timeout.D()
	rbac := auth.New(cfg)
	sender.OnMigrate = func(from, to int64) {
		rbac.MigrateChat(from, to)
		if err := st.MigrateChat(context.Background(), from, to); err != nil {
			log.Error("migrate chat in storage", "err", err)
		}
	}

	presenter := &notify.Presenter{Cfg: cfg, Renderer: renderer, Store: st, Sender: sender, Log: log}
	disp := notify.NewDispatcher(presenter, m)
	svc := silence.New(cfg, clients, st, m, log, audit)
	handler = bot.New(bot.Deps{Config: cfg, RBAC: rbac, Silences: svc, Dispatcher: disp, Store: st,
		Sender: sender, Metrics: m, Log: log})

	var telegramReady atomic.Bool
	srv := &server.Server{Cfg: cfg, Queue: disp, Store: st, Metrics: m, Log: log, TelegramReady: telegramReady.Load}
	if cfg.Telegram.Mode == "webhook" {
		srv.TelegramWebhook = tg.WebhookHandler()
	}
	httpSrv := srv.NewHTTPServer()

	var wg sync.WaitGroup
	disp.Start(botCtx)
	fatal := make(chan error, 1)

	// Telegram startup: identify the bot, register commands, then start receiving updates.
	wg.Add(1)
	go func() {
		defer wg.Done()
		if err := initTelegram(botCtx, tg, cfg, handler, log); err != nil {
			if botCtx.Err() == nil {
				fatal <- err
			}
			return
		}
		telegramReady.Store(true)
		if cfg.Telegram.Mode == "webhook" {
			tg.StartWebhook(botCtx)
		} else {
			tg.Start(botCtx)
		}
	}()

	wg.Add(2)
	go func() { defer wg.Done(); handler.RunReconciler(botCtx, cfg.Reconcile.Interval.D()) }()
	go func() { defer wg.Done(); runCleanup(botCtx, st, cfg.Storage.Retention.D(), log) }()

	srvErr := make(chan error, 1)
	go func() {
		log.Info("starting", "version", version.Version, "listen", cfg.Server.ListenAddress,
			"instances", cfg.InstanceNames(), "telegram_mode", cfg.Telegram.Mode)
		if err := httpSrv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			srvErr <- err
		}
		close(srvErr)
	}()

	select {
	case <-ctx.Done():
		log.Info("shutting down")
	case err := <-srvErr:
		if err != nil {
			cancelBot()
			return fmt.Errorf("http server: %w", err)
		}
	case err := <-fatal:
		log.Error("telegram initialization failed", "err", err)
		_ = httpSrv.Close()
		_ = disp.Stop(context.Background())
		cancelBot()
		wg.Wait()
		return err
	}

	shutdownCtx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
	defer cancel()
	if err := httpSrv.Shutdown(shutdownCtx); err != nil {
		log.Warn("http shutdown", "err", err)
	}
	if err := disp.Stop(shutdownCtx); err != nil {
		log.Error("queue not fully drained", "err", err)
	}
	cancelBot()
	wg.Wait()
	log.Info("stopped")
	return nil
}

func newAMClient(am config.Alertmanager) (*alertmanager.Client, error) {
	o := alertmanager.ClientOptions{
		URL: am.URL, Timeout: am.Timeout.D(), BearerToken: am.Auth.BearerToken.Value(),
		CAFile: am.TLS.CAFile, CertFile: am.TLS.CertFile, KeyFile: am.TLS.KeyFile, ServerName: am.TLS.ServerName,
		InsecureSkipVerify: am.TLS.InsecureSkipVerify, UserAgent: "alertmanager-telegram-bot/" + version.Version,
	}
	if am.Auth.BasicAuth != nil {
		o.BasicUser, o.BasicPassword = am.Auth.BasicAuth.Username, am.Auth.BasicAuth.Password.Value()
	}
	return alertmanager.NewClient(o)
}

func newLogger(c config.Logging, w io.Writer) *slog.Logger {
	var lvl slog.Level
	_ = lvl.UnmarshalText([]byte(c.Level))
	opts := &slog.HandlerOptions{Level: lvl}
	if c.Format == "text" {
		return slog.New(slog.NewTextHandler(w, opts))
	}
	return slog.New(slog.NewJSONHandler(w, opts))
}

func warnings(cfg *config.Config, log *slog.Logger) {
	for _, am := range cfg.Alertmanagers {
		if am.TLS.InsecureSkipVerify {
			log.Warn("TLS certificate verification is disabled for this Alertmanager", "instance", am.Name)
		}
		wa := cfg.EffectiveWebhookAuth(am.Name)
		switch {
		case wa.Disabled:
			log.Info("webhook authentication disabled by config", "instance", am.Name)
		case !wa.Configured():
			log.Warn("webhook endpoint has no authentication; anyone who can reach it can post notifications", "instance", am.Name)
		}
	}
}

// initTelegram retries getMe until it succeeds, then registers commands and the webhook.
// It returns an error only for permanent failures (bad token, setWebhook rejected).
func initTelegram(ctx context.Context, tg *tgbot.Bot, cfg *config.Config, h *bot.Handler, log *slog.Logger) error {
	policy := retry.Policy{MaxAttempts: 1 << 30, InitialBackoff: 2 * time.Second, MaxBackoff: time.Minute}
	err := retry.Do(ctx, policy, func(int) error {
		cctx, cancel := context.WithTimeout(ctx, 15*time.Second)
		defer cancel()
		me, err := tg.GetMe(cctx)
		if err != nil {
			if errors.Is(err, tgbot.ErrorUnauthorized) {
				return retry.Permanent(err)
			}
			return err
		}
		h.SetUsername(me.Username)
		log.Info("connected to telegram", "bot", me.Username, "bot_id", me.ID)
		return nil
	}, func(_ int, err error, wait time.Duration) {
		log.Warn("telegram getMe failed, retrying", "err", err, "wait", wait)
	})
	if err != nil {
		return fmt.Errorf("telegram getMe failed (check the bot token): %w", err)
	}
	cctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	if _, err := tg.SetMyCommands(cctx, &tgbot.SetMyCommandsParams{Commands: bot.Commands()}); err != nil {
		log.Warn("setMyCommands failed", "err", err)
	}
	if cfg.Telegram.Mode == "webhook" {
		if _, err := tg.SetWebhook(cctx, &tgbot.SetWebhookParams{URL: cfg.Telegram.Webhook.URL,
			SecretToken: cfg.Telegram.Webhook.SecretToken.Value(), AllowedUpdates: []string{"message", "callback_query"}}); err != nil {
			return fmt.Errorf("telegram setWebhook failed: %w", err)
		}
	} else if _, err := tg.DeleteWebhook(cctx, &tgbot.DeleteWebhookParams{}); err != nil {
		log.Warn("deleteWebhook failed; polling may conflict with a configured webhook", "err", err)
	}
	return nil
}

func runCleanup(ctx context.Context, st *store.Store, retention time.Duration, log *slog.Logger) {
	t := time.NewTicker(time.Hour)
	defer t.Stop()
	for {
		n, err := st.Cleanup(ctx, retention)
		if err != nil && ctx.Err() == nil {
			log.Warn("storage cleanup", "err", err)
		} else if n > 0 {
			log.Debug("storage cleanup", "deleted_rows", n)
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}
