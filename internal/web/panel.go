// Package web is the local panel of the bot: a small web server for the
// home network only. It sets the bot up (the database when the one of
// docker compose does not answer, then the Telegram token: once, the
// protection against the token being changed behind the owner's back) and
// afterwards shows how the bot is doing, as a page and as JSON
// (/api/status): statuses only, nothing personal (no names, amounts,
// readings, chat ids). It is what tells whether the bot works while there
// is no internet.
//
// The token can also be given over the API, even with a GET request
// (/api/token?token=…), with the same once-only rule; the one exception is a
// token Telegram refuses (revoked in @BotFather), which can be replaced, or
// the bot could never come back.
package web

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"regexp"
	"sync"
	"time"

	"github.com/Octanium91/home-bot-go/internal/i18n"
)

// Phase is where the bot is.
type Phase string

// Phases of the bot.
const (
	// PhaseDatabase: no database yet, the panel asks for one.
	PhaseDatabase Phase = "database"
	// PhaseToken: the database answers, no Telegram token yet.
	PhaseToken Phase = "token"
	// PhaseStarting: the bot is starting.
	PhaseStarting Phase = "starting"
	// PhaseRunning: the bot works.
	PhaseRunning Phase = "running"
	// PhaseDatabaseDown: the stored database does not answer; it is tried
	// again (the panel does not change it: the owner does, in Telegram).
	PhaseDatabaseDown Phase = "database_down"
	// PhaseTokenRefused: Telegram refuses the stored token; a new one is
	// taken.
	PhaseTokenRefused Phase = "token_refused"
)

// tokenFormat is what a bot token looks like: the bot id, a colon, the
// secret.
var tokenFormat = regexp.MustCompile(`^[0-9]{3,20}:[A-Za-z0-9_-]{5,100}$`)

// ValidToken reports whether token looks like a bot token.
func ValidToken(token string) bool { return tokenFormat.MatchString(token) }

// Errors of the set-up hooks the panel tells apart.
var (
	// ErrTokenFormat: not a bot token at all.
	ErrTokenFormat = errors.New("web: not a bot token")
	// ErrTokenUnknown: Telegram does not know the token.
	ErrTokenUnknown = errors.New("web: Telegram does not know this token")
	// ErrNotNow: the step is over (the token is set already).
	ErrNotNow = errors.New("web: not at this step")
)

// DatabaseError is a database that does not answer: its name (no
// password) and why (the password hidden).
type DatabaseError struct {
	Name, Reason string
}

func (e *DatabaseError) Error() string { return e.Name + " does not answer: " + e.Reason }

// Live is how the running bot is doing: what the status shows besides the
// phase.
type Live struct {
	// DatabaseOK: the database answers.
	DatabaseOK bool
	// TelegramOnline: Telegram answers; OfflineSince is since when it does
	// not.
	TelegramOnline bool
	OfflineSince   time.Time
	// Inverters followed, and how many of them answer.
	Inverters, Answering int
	// PhotosWaiting are queued or being read.
	PhotosWaiting int
}

// Hooks are what the set-up does: the bot itself (package app) behind the
// panel.
type Hooks struct {
	// Database checks a connection string and stores it. The error is shown
	// as it is: without the password.
	Database func(ctx context.Context, dsn string) error
	// Token checks the Telegram token with Telegram and stores it; webOff
	// switches the panel off afterwards. It returns the username of the bot
	// and whether Telegram could be asked (unchecked: unreachable now).
	Token func(ctx context.Context, token string, webOff bool) (username string, checked bool, err error)
}

// Panel serves the pages. The listener can come and go (Listen, Close)
// while the state stays.
type Panel struct {
	tr      *i18n.Translator
	logger  *slog.Logger // nil: the default one of the moment
	hooks   Hooks
	started time.Time
	zone    *time.Location

	mu    sync.Mutex
	phase Phase
	live  func(context.Context) Live
	srv   *http.Server
	addr  string

	// setup lets one set-up request at a time through the hooks.
	setup sync.Mutex
}

// New creates the panel; started is when the bot started, zone the time
// zone its times are shown in.
func New(tr *i18n.Translator, logger *slog.Logger, hooks Hooks, started time.Time, zone *time.Location) *Panel {
	if zone == nil {
		zone = time.UTC
	}
	return &Panel{tr: tr, logger: logger, hooks: hooks, started: started, zone: zone, phase: PhaseStarting}
}

// log is the logger of the panel.
func (p *Panel) log() *slog.Logger {
	if p.logger != nil {
		return p.logger.With("component", "web")
	}
	return slog.Default().With("component", "web")
}

// done moves the phase on from the step a hook served (the bot may have
// moved it on itself already).
func (p *Panel) done(from Phase) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.phase == from {
		p.phase, p.live = PhaseStarting, nil
	}
}

// Set tells the panel where the bot is; live (nil outside PhaseRunning)
// tells how the running bot is doing.
func (p *Panel) Set(phase Phase, live func(context.Context) Live) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.phase, p.live = phase, live
}

// SetZone changes the time zone the times are shown in.
func (p *Panel) SetZone(zone *time.Location) {
	if zone == nil {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.zone = zone
}

// state returns the phase and the live status provider.
func (p *Panel) state() (Phase, func(context.Context) Live, *time.Location) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.phase, p.live, p.zone
}

// Listen serves the panel on addr ("host:port"), or keeps serving it when it
// does already there; another address replaces the listener.
func (p *Panel) Listen(addr string) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.srv != nil && p.addr == addr {
		return nil
	}
	if p.srv != nil {
		p.stopLocked()
	}
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return err
	}
	srv := &http.Server{
		Handler:           p.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      60 * time.Second,
		IdleTimeout:       2 * time.Minute,
		// The query of /api/token holds the token: the server logs nothing
		// of the requests.
		ErrorLog: slog.NewLogLogger(p.log().Handler(), slog.LevelDebug),
	}
	p.srv, p.addr = srv, addr
	go func() {
		if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			p.log().Warn("web: the panel stopped", "err", err)
		}
	}()
	p.log().Info("web: the panel listens", "addr", ln.Addr().String())
	return nil
}

// Close stops the listener, letting the requests being served finish.
func (p *Panel) Close() {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.srv != nil {
		p.stopLocked()
		p.log().Info("web: the panel is switched off")
	}
}

func (p *Panel) stopLocked() {
	srv := p.srv
	p.srv, p.addr = nil, ""
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = srv.Shutdown(ctx)
}

// Listening reports whether the listener is up.
func (p *Panel) Listening() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.srv != nil
}

// setDatabase runs the database hook while the panel asks for a database.
func (p *Panel) setDatabase(ctx context.Context, dsn string) error {
	p.setup.Lock()
	defer p.setup.Unlock()
	if phase, _, _ := p.state(); phase != PhaseDatabase || p.hooks.Database == nil {
		return ErrNotNow
	}
	if err := p.hooks.Database(ctx, dsn); err != nil {
		return err
	}
	p.done(PhaseDatabase)
	return nil
}

// setToken runs the token hook while the panel asks for a token: the first
// one, or one replacing a token Telegram refuses.
func (p *Panel) setToken(ctx context.Context, token string, webOff bool) (string, bool, error) {
	p.setup.Lock()
	defer p.setup.Unlock()
	phase, _, _ := p.state()
	if (phase != PhaseToken && phase != PhaseTokenRefused) || p.hooks.Token == nil {
		return "", false, ErrNotNow
	}
	if !tokenFormat.MatchString(token) {
		return "", false, ErrTokenFormat
	}
	username, checked, err := p.hooks.Token(ctx, token, webOff)
	if err != nil {
		return "", false, err
	}
	p.done(phase)
	return username, checked, nil
}
