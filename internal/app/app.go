// Package app wires every layer together (repositories -> services ->
// handlers / background workers) and runs them until the context is
// cancelled.
package app

import (
	"context"
	"fmt"
	"log/slog"
	"net/url"
	"os"
	"time"

	"golang.org/x/sync/errgroup"

	"github.com/Octanium91/home-bot-go/internal/config"
	"github.com/Octanium91/home-bot-go/internal/domain"
	"github.com/Octanium91/home-bot-go/internal/gemini"
	"github.com/Octanium91/home-bot-go/internal/i18n"
	"github.com/Octanium91/home-bot-go/internal/inverter/discovery"
	"github.com/Octanium91/home-bot-go/internal/inverter/driver"
	"github.com/Octanium91/home-bot-go/internal/inverter/monitor"
	"github.com/Octanium91/home-bot-go/internal/journal"
	"github.com/Octanium91/home-bot-go/internal/ocr"
	"github.com/Octanium91/home-bot-go/internal/ollama"
	"github.com/Octanium91/home-bot-go/internal/repository/postgres"
	"github.com/Octanium91/home-bot-go/internal/scheduler"
	"github.com/Octanium91/home-bot-go/internal/service"
	"github.com/Octanium91/home-bot-go/internal/telegram"
)

// Run builds the dependency graph and blocks until ctx is cancelled or a
// component fails.
func Run(ctx context.Context, cfg *config.Config) error {
	logger := newLogger(cfg.LogLevel)
	slog.SetDefault(logger)

	// --- Persistence -------------------------------------------------------
	pool, err := postgres.Connect(ctx, cfg.DatabaseURL)
	if err != nil {
		return fmt.Errorf("connect database: %w", err)
	}
	defer pool.Close()

	if err := postgres.Migrate(ctx, pool); err != nil {
		return fmt.Errorf("migrate database: %w", err)
	}
	repos := postgres.NewRepositories(pool)

	// --- Cross-cutting -----------------------------------------------------
	tr, err := i18n.New()
	if err != nil {
		return fmt.Errorf("load translations: %w", err)
	}

	// --- Inverter integration ---------------------------------------------
	scanner := discovery.New(discovery.Config{
		Subnets:     cfg.ScanSubnets,
		Ports:       cfg.ScanPorts,
		Timeout:     cfg.ScanTimeout,
		Concurrency: cfg.ScanConcurrency,
		Logger:      logger,
	})
	var open domain.DriverFactory = driver.Open

	mon := monitor.New(repos, tr, open, domain.MonitorConfig{
		PollInterval:      cfg.InverterPollInterval,
		ProlongedDuration: cfg.InverterProlongedDuration,
	}, logger)

	// --- Services ----------------------------------------------------------
	home := service.NewHome(repos, cfg.DefaultTimezone)
	rent := service.NewRent(repos)
	meters := service.NewMeters(repos)
	bills := service.NewBills(repos)
	reports := service.NewReports(repos)
	inverters := service.NewInverters(repos, scanner, open)
	photos := service.NewPhotos(repos, meters, bills)

	// --- Telegram ----------------------------------------------------------
	// Telegram's time, which the wall clock is checked against before the
	// history is dated or pruned by it (the host's time sync has run 17
	// months ahead for hours).
	serverTime := &domain.ServerTime{}
	mon.SetServerTime(serverTime)
	bot, err := telegram.New(cfg, telegram.Deps{
		Repos:      repos,
		Translator: tr,
		Home:       home,
		Rent:       rent,
		Meters:     meters,
		Bills:      bills,
		Reports:    reports,
		Inverters:  inverters,
		Monitor:    mon,
		Photos:     photos,
		Readers:    readerFactory{ollamaTimeout: cfg.OllamaTimeout},
		ServerTime: serverTime,
		Logger:     logger,
	})
	if err != nil {
		return fmt.Errorf("create telegram bot: %w", err)
	}
	// The bot is the notification channel for background workers.
	mon.SetNotifier(bot)

	sched := scheduler.New(repos, tr, bot, logger)

	// Before the workers start, so that the monitor has not replaced the
	// inverter readings yet: a downtime since the last heartbeat is recorded
	// together with them, to be reported once Telegram answers.
	bot.RecordStartup(ctx)

	// --- Run ---------------------------------------------------------------
	g, gctx := errgroup.WithContext(ctx)
	g.Go(func() error { return bot.Run(gctx) })
	g.Go(func() error { return mon.Run(gctx) })
	g.Go(func() error { return sched.Run(gctx) })
	g.Go(func() error { return journal.NewPruner(repos.Journal, serverTime, logger).Run(gctx) })

	logger.Info("home bot started",
		"ollama_url", redactURL(cfg.OllamaURL),
		"scan_subnets", cfg.ScanSubnets,
		"poll_interval", cfg.InverterPollInterval,
	)
	return g.Wait()
}

// redactURL hides a password in a URL before it is logged.
func redactURL(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return "<invalid URL>"
	}
	return u.Redacted()
}

// readerFactory creates the photo readers: a local Ollama server and the
// Gemini API.
type readerFactory struct {
	ollamaTimeout time.Duration
}

// Ollama implements telegram.ReaderFactory.
func (f readerFactory) Ollama(url, model string) ocr.Reader {
	return ollama.New(url, model, f.ollamaTimeout)
}

// Gemini implements telegram.ReaderFactory.
func (f readerFactory) Gemini(key, model string) ocr.Reader {
	return gemini.New(key, model, 0)
}

func newLogger(level string) *slog.Logger {
	var lvl slog.Level
	switch level {
	case "debug":
		lvl = slog.LevelDebug
	case "warn":
		lvl = slog.LevelWarn
	case "error":
		lvl = slog.LevelError
	default:
		lvl = slog.LevelInfo
	}
	return slog.New(slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{Level: lvl}))
}
