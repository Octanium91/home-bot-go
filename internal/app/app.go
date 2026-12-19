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
	"path/filepath"
	"sync"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"golang.org/x/sync/errgroup"

	"github.com/Octanium91/home-bot-go/internal/assistant"
	"github.com/Octanium91/home-bot-go/internal/buildinfo"
	"github.com/Octanium91/home-bot-go/internal/changelog"
	"github.com/Octanium91/home-bot-go/internal/config"
	"github.com/Octanium91/home-bot-go/internal/devices"
	"github.com/Octanium91/home-bot-go/internal/domain"
	"github.com/Octanium91/home-bot-go/internal/gemini"
	"github.com/Octanium91/home-bot-go/internal/i18n"
	"github.com/Octanium91/home-bot-go/internal/inverter/discovery"
	"github.com/Octanium91/home-bot-go/internal/inverter/driver"
	"github.com/Octanium91/home-bot-go/internal/inverter/monitor"
	"github.com/Octanium91/home-bot-go/internal/journal"
	"github.com/Octanium91/home-bot-go/internal/linkread"
	"github.com/Octanium91/home-bot-go/internal/llm"
	"github.com/Octanium91/home-bot-go/internal/ocr"
	"github.com/Octanium91/home-bot-go/internal/ollama"
	"github.com/Octanium91/home-bot-go/internal/repository/postgres"
	"github.com/Octanium91/home-bot-go/internal/scheduler"
	"github.com/Octanium91/home-bot-go/internal/secret"
	"github.com/Octanium91/home-bot-go/internal/service"
	"github.com/Octanium91/home-bot-go/internal/setup"
	"github.com/Octanium91/home-bot-go/internal/telegram"
	"github.com/Octanium91/home-bot-go/internal/update"
	"github.com/Octanium91/home-bot-go/internal/weather"
	"github.com/Octanium91/home-bot-go/internal/web"
)

// setupRetry is how often a stored database that cannot be reached is tried
// again while the set-up asks the owner for another one.
const setupRetry = time.Minute

// errRestart ends a run of the bot whose settings were changed in
// /settings: Run starts it again with them.
var errRestart = errors.New("app: restart with the changed settings")

// Run serves until ctx is cancelled. The web panel (internal/web) comes
// first: while there is no database that answers (the one of docker compose
// is taken when it does) and while there is no Telegram token, it asks for
// them; afterwards it shows how the bot is doing, unless switched off. A
// stored database that does not answer is told to the owner over Telegram
// (internal/setup, with the copy of the token). Then the bot runs, and a
// change of its settings in /settings starts it again with them. The
// Telegram updates handled go from one to the next, so none is handled
// twice. Telegram's time (domain.ServerTime) stays known across. envToken
// is TELEGRAM_BOT_TOKEN of an earlier version, taken over into the database;
// webAddr (the -web-addr flag), when not empty, is where the panel listens,
// over web_addr of the settings.
func Run(ctx context.Context, store *config.Store, envToken, webAddr string) error {
	tr, err := i18n.New()
	if err != nil {
		return fmt.Errorf("load translations: %w", err)
	}
	dir := filepath.Dir(store.Path())
	box, err := secret.Open(filepath.Join(dir, secret.KeyFile))
	if err != nil {
		return err
	}
	r := &runner{
		store:     store,
		tr:        tr,
		box:       box,
		tokens:    &tokens{box: box, path: filepath.Join(dir, tokenFile), env: envToken},
		dbChanged: make(chan struct{}, 1),
		tokenSet:  make(chan struct{}, 1),
	}
	r.panel = web.New(tr, nil, web.Hooks{Database: r.setDatabase, Token: r.setToken}, buildinfo.Get().Started, nil)
	defer r.panel.Close()

	serverTime := &domain.ServerTime{}
	var (
		last    int64
		refused string // the token Telegram refused
	)
	for {
		cfg := store.Get()
		if webAddr != "" {
			cfg.WebAddr = webAddr
		}
		logger := newLogger(cfg.LogLevel)
		slog.SetDefault(logger)
		if zone, err := time.LoadLocation(cfg.DefaultTimezone); err == nil {
			r.panel.SetZone(zone)
		}
		r.show(web.PhaseStarting, nil, cfg)

		// The database: the one of docker compose when it answers with its
		// default password, else the one the set-up gives.
		if cfg.DatabaseURL == "" && postgres.Check(ctx, config.DefaultDatabaseURL) == nil {
			if err := store.Update(func(c *config.Config) { c.DatabaseURL = config.DefaultDatabaseURL }); err != nil {
				return fmt.Errorf("store the database: %w", err)
			}
			logger.Info("app: the database of docker compose answers: taken", "database", config.DatabaseName(config.DefaultDatabaseURL))
			continue
		}
		var pool *pgxpool.Pool
		failure := errors.New("no database yet")
		if cfg.DatabaseURL != "" {
			pool, failure = openDatabase(ctx, cfg.DatabaseURL)
		}
		if ctx.Err() != nil {
			return nil
		}
		if pool == nil {
			if last, err = r.waitDatabase(ctx, cfg, failure, last); err != nil {
				return fmt.Errorf("set-up: %w", err)
			}
			if ctx.Err() != nil {
				return nil
			}
			continue
		}

		// The token: from the database, else from the web panel.
		if n, err := postgres.SealSecrets(ctx, pool, box); err != nil {
			logger.Warn("app: seal the secrets kept as they are", "err", err)
		} else if n > 0 {
			logger.Info("app: secrets sealed", "count", n)
		}
		secrets := postgres.NewSecrets(pool)
		token, err := r.tokens.load(ctx, secrets)
		if err != nil {
			pool.Close()
			return err
		}
		if token == "" || token == refused {
			phase := web.PhaseToken
			if token != "" {
				phase = web.PhaseTokenRefused
			}
			r.waitToken(ctx, secrets, phase, cfg)
			pool.Close()
			if ctx.Err() != nil {
				return nil
			}
			refused = ""
			continue
		}

		cfg.TelegramToken = token
		next, err := serve(ctx, &cfg, store, pool, tr, serverTime, logger, last, r)
		r.panel.Set(web.PhaseStarting, nil)
		pool.Close()
		last = next
		switch {
		case errors.Is(err, errRestart):
			logger.Info("restarting with the changed settings")
			continue
		case errors.Is(err, telegram.ErrTokenRefused):
			refused = token
			continue
		}
		return err
	}
}

// runner is what Run keeps between the runs of the bot: the web panel and
// what its set-up does.
type runner struct {
	store  *config.Store
	tr     *i18n.Translator
	box    *secret.Box
	tokens *tokens
	panel  *web.Panel

	// dbChanged and tokenSet wake Run up when the web panel stored a
	// database or a token.
	dbChanged chan struct{}
	tokenSet  chan struct{}

	mu      sync.Mutex
	secrets secretStore // the database of the token step
}

// show puts the panel in phase (live tells how the running bot is doing)
// and lets it listen unless switched off; the set-up opens it anyway while
// the bot cannot work without it.
func (r *runner) show(phase web.Phase, live func(context.Context) web.Live, cfg config.Config) {
	r.panel.Set(phase, live)
	needed := phase == web.PhaseDatabase || phase == web.PhaseToken || phase == web.PhaseTokenRefused
	if cfg.WebDisabled && !needed {
		r.panel.Close()
		return
	}
	if cfg.WebDisabled && !r.panel.Listening() {
		slog.Warn("app: the web panel is switched off, but the bot cannot work without it now: it listens until the set-up is done")
	}
	if err := r.panel.Listen(cfg.WebAddr); err != nil {
		slog.Error("app: the web panel cannot listen", "addr", cfg.WebAddr, "err", err)
	}
}

// waitDatabase waits for a database while the stored one does not answer
// (failure) or none is stored: the web panel asks for one at the first
// set-up; with a token known the owner is asked over Telegram too
// (internal/setup), and the stored database is tried again every
// setupRetry. It returns the last Telegram update handled.
func (r *runner) waitDatabase(ctx context.Context, cfg config.Config, failure error, last int64) (int64, error) {
	drain(r.dbChanged)
	phase := web.PhaseDatabase
	if cfg.DatabaseURL != "" {
		phase = web.PhaseDatabaseDown
		slog.Warn("app: the database does not answer", "database", config.DatabaseName(cfg.DatabaseURL), "err", failure)
	}
	r.show(phase, nil, cfg)
	sctx, cancel := context.WithCancel(ctx)
	defer cancel()
	type result struct {
		last int64
		err  error
	}
	done := make(chan result, 1)
	started := false
	if token := r.tokens.cached(); token != "" {
		started = true
		p := setup.Params{Store: r.store, Translator: r.tr, Logger: slog.Default(), Check: postgres.Check, ServerURL: telegramServer()}
		if cfg.DatabaseURL != "" {
			p.Failure, p.Retry = failure, setupRetry
		}
		go func() {
			l, err := setup.Run(sctx, token, last, p)
			done <- result{l, err}
		}()
	} else if cfg.DatabaseURL != "" {
		// Nobody to tell: the database is tried again in a while.
		started = true
		go func() {
			t := time.NewTimer(setupRetry)
			defer t.Stop()
			select {
			case <-sctx.Done():
			case <-t.C:
			}
			done <- result{last, nil}
		}()
	} else {
		slog.Info("app: no database yet: the web panel asks for it", "addr", cfg.WebAddr)
	}
	var res result
	select {
	case <-ctx.Done():
	case res = <-done:
		started = false
	case <-r.dbChanged:
	}
	cancel()
	if started {
		res = <-done
	}
	if res.err != nil && !errors.Is(res.err, context.Canceled) {
		return res.last, res.err
	}
	if res.last != 0 {
		last = res.last
	}
	return last, nil
}

// waitToken waits for the web panel to be given a token (phase: the first
// one, or one replacing a token Telegram refuses).
func (r *runner) waitToken(ctx context.Context, secrets secretStore, phase web.Phase, cfg config.Config) {
	drain(r.tokenSet)
	r.mu.Lock()
	r.secrets = secrets
	r.mu.Unlock()
	defer func() {
		r.mu.Lock()
		r.secrets = nil
		r.mu.Unlock()
	}()
	if phase == web.PhaseTokenRefused {
		slog.Error("app: Telegram refuses the token: give the new one in the web panel", "addr", cfg.WebAddr)
	} else {
		slog.Info("app: no Telegram token yet: the web panel asks for it", "addr", cfg.WebAddr)
	}
	r.show(phase, nil, cfg)
	select {
	case <-ctx.Done():
	case <-r.tokenSet:
	}
}

// setDatabase is the database step of the web panel: the connection
// string must answer, then it is stored.
func (r *runner) setDatabase(ctx context.Context, dsn string) error {
	name := config.DatabaseName(dsn)
	if err := postgres.Check(ctx, dsn); err != nil {
		return &web.DatabaseError{Name: name, Reason: config.HidePassword(err.Error(), dsn, 300)}
	}
	if err := r.store.Update(func(c *config.Config) { c.DatabaseURL = dsn }); err != nil {
		return err
	}
	slog.Info("app: the database is given in the web panel", "database", name)
	notify(r.dbChanged)
	return nil
}

// setToken is the token step of the web panel: Telegram is asked about the
// token (stored unchecked when it cannot be asked: a wrong one is refused
// later and asked for again), then it is stored, sealed.
func (r *runner) setToken(ctx context.Context, token string, webOff bool) (string, bool, error) {
	username, err := checkToken(ctx, token)
	checked := !errors.Is(err, errTelegramUnreachable)
	if err != nil && checked {
		return "", false, err
	}
	r.mu.Lock()
	secrets := r.secrets
	r.mu.Unlock()
	if secrets == nil {
		return "", false, web.ErrNotNow
	}
	if err := r.tokens.save(ctx, secrets, token); err != nil {
		return "", false, err
	}
	if webOff {
		if err := r.store.Update(func(c *config.Config) { c.WebDisabled = true }); err != nil {
			slog.Warn("app: switch the web panel off", "err", err)
		}
	}
	slog.Info("app: the Telegram token is given in the web panel", "bot", username, "checked", checked, "web_off", webOff)
	notify(r.tokenSet)
	return username, checked, nil
}

// saveToken changes the token from /settings: Telegram must know it.
func (r *runner) saveToken(ctx context.Context, secrets secretStore, token string) (string, error) {
	username, err := checkToken(ctx, token)
	if errors.Is(err, errTelegramUnreachable) {
		return "", errors.New("app: Telegram cannot be asked about the token now")
	}
	if err != nil {
		return "", err
	}
	return username, r.tokens.save(ctx, secrets, token)
}

// notify wakes up whoever waits on ch.
func notify(ch chan struct{}) {
	select {
	case ch <- struct{}{}:
	default:
	}
}

// drain forgets a wake-up left from before.
func drain(ch chan struct{}) {
	select {
	case <-ch:
	default:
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
	serverTime *domain.ServerTime, logger *slog.Logger, last int64, r *runner) (int64, error) {
	repos := postgres.NewRepositories(pool, postgres.WithSecrets(r.box))
	secrets := postgres.NewSecrets(pool)
	noteOwner(ctx, repos, store, logger)
	// A build with the loadtest tag shows how it is doing on a debug
	// listener; a no-op otherwise.
	debugListener(pool, logger)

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
	// history is dated or pruned by it (a host's time sync can run months
	// ahead for hours).
	mon.SetServerTime(serverTime)
	restart := make(chan struct{}, 1)
	// The lists, and the assistant that reads and changes them.
	items := service.NewItems(repos)
	ast := assistant.New(repos, mon, logger)
	ast.SetLists(items)
	ast.SetLinks(linkread.New())
	// The changelog, with the build that first runs a new entry noted.
	changes := loadChanges(store, logger)
	ast.SetChanges(changes, buildinfo.Get)
	// The devices of the home over MQTT (docs/DEVICES.md): the broker is
	// set in the bot, its address sealed among the secrets.
	wx := weather.New()
	hub := devices.New(repos, tr, loadBroker(ctx, secrets, r.box, logger), devices.Dial,
		homeState(repos, mon, wx), logger)
	// Wi-Fi devices of their maker's protocol (Tuya, Xiaomi, Shelly, ...),
	// read by the hub through their brand's driver.
	hub.SetDrivers(wifiDrivers()...)
	if err := hub.Load(ctx); err != nil {
		return last, fmt.Errorf("load the devices: %w", err)
	}
	// Their schedules run on a wall clock Telegram confirmed.
	schedules := devices.NewSchedules(repos, hub, tr, serverTime, logger)
	schedules.SetPlace(homePlace(repos, wx))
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
		Assistant:     ast,
		Items:         items,
		Chats:         readerFactory{ollamaTimeout: cfg.OllamaTimeout},
		Changes:       changes,
		Updates:       updateChecker(logger),
		ServerTime:    serverTime,
		Settings:      store,
		CheckDatabase: postgres.Check,
		SaveToken: func(ctx context.Context, token string) (string, error) {
			return r.saveToken(ctx, secrets, token)
		},
		Restart: func() {
			select {
			case restart <- struct{}{}:
			default:
			}
		},
		Devices:    hub,
		WiFi:       wifiTools{hub: hub, log: logger},
		Schedules:  schedules,
		Broker:     newBrokerAdmin(ctx, newBundled(), secrets, r.box, repos, logger),
		LastUpdate: last,
		ServerURL:  telegramServer(),
		Logger:     logger,
	})
	if err != nil {
		return last, fmt.Errorf("create telegram bot: %w", err)
	}
	// The bot is the notification channel for background workers.
	mon.SetNotifier(bot)
	hub.SetNotifier(bot)
	schedules.SetNotifier(bot)
	// The web panel shows how it is doing.
	r.show(web.PhaseRunning, func(ctx context.Context) web.Live {
		l := web.Live{DatabaseOK: pool.Ping(ctx) == nil}
		l.TelegramOnline, l.OfflineSince = bot.LinkState()
		if invs, err := repos.Inverters.ListEnabled(ctx); err == nil {
			l.Inverters = len(invs)
			for _, inv := range invs {
				if st, ok := mon.State(inv.ID); ok && st != nil && st.Online {
					l.Answering++
				}
			}
		}
		if n, err := repos.Photos.Ahead(ctx, 0, "", 0); err == nil {
			l.PhotosWaiting = n
		}
		return l
	}, *cfg)

	sched := scheduler.New(repos, tr, bot, logger)
	// The morning digest: the weather of the home's city (Open-Meteo), the
	// parts the assistant's model writes.
	sched.SetWeather(weather.New())
	sched.SetAdvisor(bot)
	sched.SetServerTime(serverTime)

	// Before the workers start, so that the monitor has not replaced the
	// inverter readings yet: a downtime since the last heartbeat is recorded
	// together with them, to be reported once Telegram answers.
	bot.RecordStartup(ctx)

	// --- Run ---------------------------------------------------------------
	g, gctx := errgroup.WithContext(ctx)
	g.Go(func() error { return bot.Run(gctx) })
	g.Go(func() error { return mon.Run(gctx) })
	g.Go(func() error { return sched.Run(gctx) })
	g.Go(func() error { return hub.Run(gctx) })
	g.Go(func() error { return schedules.Run(gctx) })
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

// loadChanges reads the changelog of this build; a release build notes
// itself for the entries no build brought before (changelog.Stamp).
func loadChanges(store *config.Store, logger *slog.Logger) *changelog.Book {
	current := ""
	if i := buildinfo.Get(); i.Release {
		current = i.Number
	}
	noted, changed := changelog.Stamp(store.Get().ChangeBuilds, current)
	if changed {
		if err := store.Update(func(c *config.Config) { c.ChangeBuilds = noted }); err != nil {
			logger.Warn("note the build of the changelog", "err", err)
		}
	}
	book := changelog.Load(noted)
	return &book
}

// updateChecker looks for the releases of the repository this build came
// from; nil when it is not on github.com.
func updateChecker(logger *slog.Logger) telegram.UpdateChecker {
	c, err := update.New(buildinfo.Get().Repository)
	if err != nil {
		logger.Info("app: no look for new releases", "err", err)
		return nil
	}
	return c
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

// OllamaChat implements telegram.ChatFactory: the same clients talk to the
// assistant.
func (f readerFactory) OllamaChat(url, model string) llm.Chatter {
	return ollama.New(url, model, f.ollamaTimeout)
}

// GeminiChat implements telegram.ChatFactory.
func (f readerFactory) GeminiChat(key, model string) llm.Chatter {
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
