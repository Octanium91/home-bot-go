// Package app wires every layer together (repositories -> services ->
// handlers / background workers) and runs them until the context is
// cancelled.
package app

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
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
	"github.com/Octanium91/home-bot-go/internal/setup"
	"github.com/Octanium91/home-bot-go/internal/telegram"
)

// setupRetry is how often a stored database that cannot be reached is tried
// again while the set-up asks the owner for another one.
const setupRetry = time.Minute

// errRestart ends a run of the bot whose settings were changed in
// /settings: Run starts it again with them.
var errRestart = errors.New("app: restart with the changed settings")

// Run serves until ctx is cancelled. While there is no database that
// answers, the set-up asks for one over Telegram (internal/setup); then the
// bot runs, and a change of its settings in /settings starts it again with
// them. The Telegram updates handled go from one to the next, so none is
// handled twice. Telegram's time (domain.ServerTime) stays known across.
func Run(ctx context.Context, token string, store *config.Store) error {
	tr, err := i18n.New()
	if err != nil {
		return fmt.Errorf("load translations: %w", err)
	}
	serverTime := &domain.ServerTime{}
	var last int64
	for {
		cfg := store.Get()
		cfg.TelegramToken = token
		logger := newLogger(cfg.LogLevel)
		slog.SetDefault(logger)

		var pool *pgxpool.Pool
		failure := errors.New("no database yet")
		if cfg.DatabaseURL != "" {
			pool, failure = openDatabase(ctx, cfg.DatabaseURL)
		}
		if ctx.Err() != nil {
			return nil
		}
		if pool == nil {
			p := setup.Params{Store: store, Translator: tr, Logger: logger, Check: postgres.Check}
			if cfg.DatabaseURL != "" {
				p.Failure, p.Retry = failure, setupRetry
			}
			if last, err = setup.Run(ctx, token, last, p); err != nil {
				if ctx.Err() != nil {
					return nil
				}
				return fmt.Errorf("set-up: %w", err)
			}
			continue
		}
		next, err := serve(ctx, &cfg, store, pool, tr, serverTime, logger, last)
		pool.Close()
		last = next
		if errors.Is(err, errRestart) {
			logger.Info("restarting with the changed settings")
			continue
		}
		return err
	}
}

// openDatabase connects (Connect waits about a minute for the database to
// come up) and migrates.
func openDatabase(ctx context.Context, dsn string) (*pgxpool.Pool, error) {
	pool, err := postgres.Connect(ctx, dsn)
	if err != nil {
		return nil, fmt.Errorf("connect database: %w", err)
	}
	if err := postgres.Migrate(ctx, pool); err != nil {
		pool.Close()
		return nil, fmt.Errorf("migrate database: %w", err)
	}
	return pool, nil
}

// serve builds the dependency graph on pool and runs it until ctx is
// cancelled, a component fails or the settings changed (errRestart); it
// returns the last Telegram update handled.
func serve(ctx context.Context, cfg *config.Config, store *config.Store, pool *pgxpool.Pool, tr *i18n.Translator,
	serverTime *domain.ServerTime, logger *slog.Logger, last int64) (int64, error) {
	repos := postgres.NewRepositories(pool)
	noteOwner(ctx, repos, store, logger)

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
	mon.SetServerTime(serverTime)
	restart := make(chan struct{}, 1)
	bot, err := telegram.New(cfg, telegram.Deps{
		Repos:         repos,
		Translator:    tr,
		Home:          home,
		Rent:          rent,
		Meters:        meters,
		Bills:         bills,
		Reports:       reports,
		Inverters:     inverters,
		Monitor:       mon,
		Photos:        photos,
		Readers:       readerFactory{ollamaTimeout: cfg.OllamaTimeout},
		ServerTime:    serverTime,
		Settings:      store,
		CheckDatabase: postgres.Check,
		Restart: func() {
			select {
			case restart <- struct{}{}:
			default:
			}
		},
		LastUpdate: last,
		Logger:     logger,
	})
	if err != nil {
		return last, fmt.Errorf("create telegram bot: %w", err)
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
	g.Go(func() error {
		select {
		case <-gctx.Done():
			return nil
		case <-restart:
			return errRestart
		}
	})

	logger.Info("home bot started",
		"database", config.DatabaseName(cfg.DatabaseURL),
		"scan_subnets", cfg.ScanSubnets,
		"poll_interval", cfg.InverterPollInterval,
	)
	err = g.Wait()
	return bot.LastUpdate(), err
}

// noteOwner keeps the superuser's Telegram id and language with the
// settings, for the set-up to know whom to ask while the database cannot be
// reached (the bot notes it again whenever they write).
func noteOwner(ctx context.Context, repos *domain.Repositories, store *config.Store, logger *slog.Logger) {
	homes, err := repos.Users.ListHomes(ctx)
	if err != nil {
		logger.Warn("app: find the owner", "err", err)
		return
	}
	for _, u := range homes {
		if u.Role != domain.RoleSuperuser {
			continue
		}
		if s := store.Get(); s.OwnerTelegramID == u.TelegramID && s.OwnerLanguage == string(u.Language) {
			return
		}
		if err := store.Update(func(c *config.Config) {
			c.OwnerTelegramID, c.OwnerLanguage = u.TelegramID, string(u.Language)
		}); err != nil {
			logger.Warn("app: note the owner in the settings", "err", err)
		}
		return
	}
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
