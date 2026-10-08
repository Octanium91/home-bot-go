package web

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"time"

	"github.com/Octanium91/home-bot-go/internal/buildinfo"
	"github.com/Octanium91/home-bot-go/internal/config"
	"github.com/Octanium91/home-bot-go/internal/domain"
)

// Status is what /api/status answers: statuses only.
type Status struct {
	Phase     Phase     `json:"phase"`
	Build     string    `json:"build"` // the build number, "local" for a local build
	Commit    string    `json:"commit,omitempty"`
	StartedAt time.Time `json:"started_at"`
	// Database: ok | unreachable | not_set | unknown.
	Database string `json:"database"`
	// Telegram: online | offline | refused | unknown.
	Telegram     string     `json:"telegram"`
	OfflineSince *time.Time `json:"telegram_offline_since,omitempty"`
	Inverters    *Inverters `json:"inverters,omitempty"`
	// PhotosWaiting are queued or being read.
	PhotosWaiting *int `json:"photos_waiting,omitempty"`
}

// Inverters counts the inverters followed and those that answer.
type Inverters struct {
	Total     int `json:"total"`
	Answering int `json:"answering"`
}

// liveTimeout bounds asking the running bot how it is doing.
const liveTimeout = 5 * time.Second

// Handler is the panel: the pages, the API, all of it for the home network
// only.
func (p *Panel) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /{$}", p.page)
	mux.HandleFunc("POST /database", p.postDatabase)
	mux.HandleFunc("POST /token", p.postToken)
	mux.HandleFunc("GET /api/status", p.apiStatus)
	mux.HandleFunc("GET /api/token", p.apiToken)
	mux.HandleFunc("POST /api/token", p.apiToken)
	return p.guard(mux)
}

// guard lets in the home network only (loopback, private and link-local
// addresses) and, for a form sent by a browser, only one sent from the
// panel itself.
func (p *Panel) guard(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("Cache-Control", "no-store")
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("X-Frame-Options", "DENY")
		h.Set("Referrer-Policy", "no-referrer")
		h.Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'; form-action 'self'; frame-ancestors 'none'")
		if !Local(r.RemoteAddr) {
			p.log().Info("web: a request from outside the home network refused", "from", r.RemoteAddr)
			http.Error(w, p.tr.T(p.lang(r), "web.forbidden"), http.StatusForbidden)
			return
		}
		if r.Method == http.MethodPost && !sameOrigin(r) {
			http.Error(w, p.tr.T(p.lang(r), "web.forbidden"), http.StatusForbidden)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// Local reports whether the address (host:port) is of the home network:
// loopback, private (RFC 1918, fc00::/7) or link-local.
func Local(remote string) bool {
	host, _, err := net.SplitHostPort(remote)
	if err != nil {
		host = remote
	}
	ip, err := netip.ParseAddr(host)
	if err != nil {
		return false
	}
	ip = ip.Unmap()
	return ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast()
}

// sameOrigin reports whether a request sent by a browser comes from a page
// of the panel itself (a request without Origin is not a browser's form).
func sameOrigin(r *http.Request) bool {
	origin := r.Header.Get("Origin")
	if origin == "" {
		return true
	}
	u, err := url.Parse(origin)
	return err == nil && u.Host == r.Host
}

// lang is the language of the page: ?lang= (and the forms' lang), else the
// browser's, else English.
func (p *Panel) lang(r *http.Request) domain.Language {
	if l, ok := domain.ParseLanguage(r.FormValue("lang")); ok {
		return l
	}
	for _, part := range strings.Split(r.Header.Get("Accept-Language"), ",") {
		tag, _, _ := strings.Cut(part, ";")
		if l, ok := domain.ParseLanguage(tag); ok {
			return l
		}
	}
	return domain.LangEN
}

// status is how the bot is doing.
func (p *Panel) status(ctx context.Context) Status {
	phase, live, _ := p.state()
	info := buildinfo.Get()
	s := Status{Phase: phase, Build: "local", StartedAt: p.started.UTC(), Database: "unknown", Telegram: "unknown"}
	if info.Release {
		s.Build = info.Number
	}
	if s.Commit = info.Commit; len(s.Commit) > 7 {
		s.Commit = s.Commit[:7]
	}
	switch phase {
	case PhaseDatabase:
		s.Database = "not_set"
	case PhaseDatabaseDown:
		s.Database = "unreachable"
	case PhaseToken:
		s.Database = "ok"
	case PhaseTokenRefused:
		s.Database, s.Telegram = "ok", "refused"
	}
	if phase != PhaseRunning || live == nil {
		return s
	}
	lctx, cancel := context.WithTimeout(ctx, liveTimeout)
	defer cancel()
	l := live(lctx)
	s.Database = "unreachable"
	if l.DatabaseOK {
		s.Database = "ok"
	}
	s.Telegram = "online"
	if !l.TelegramOnline {
		s.Telegram = "offline"
		if !l.OfflineSince.IsZero() {
			since := l.OfflineSince.UTC()
			s.OfflineSince = &since
		}
	}
	s.Inverters = &Inverters{Total: l.Inverters, Answering: l.Answering}
	s.PhotosWaiting = &l.PhotosWaiting
	return s
}

// page shows the page of the phase the bot is in.
func (p *Panel) page(w http.ResponseWriter, r *http.Request) {
	p.render(w, r, p.lang(r), "")
}

// apiStatus answers /api/status.
func (p *Panel) apiStatus(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, p.status(r.Context()))
}

// apiToken answers /api/token?token=…[&web=off]: the token is taken only
// while the bot has none (or Telegram refuses the one it has).
func (p *Panel) apiToken(w http.ResponseWriter, r *http.Request) {
	token := strings.TrimSpace(r.FormValue("token"))
	webOff := strings.EqualFold(r.FormValue("web"), "off")
	username, checked, err := p.setToken(r.Context(), token, webOff)
	switch {
	case err == nil:
		web := "on"
		if webOff {
			web = "off"
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "bot": username, "checked": checked, "web": web})
	case errors.Is(err, ErrNotNow):
		msg := "the token is set already"
		if phase, _, _ := p.state(); phase == PhaseDatabase || phase == PhaseDatabaseDown {
			msg = "the database is not ready yet"
		}
		writeJSON(w, http.StatusConflict, map[string]any{"ok": false, "error": msg})
	case errors.Is(err, ErrTokenFormat):
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "not a bot token"})
	case errors.Is(err, ErrTokenUnknown):
		writeJSON(w, http.StatusUnprocessableEntity, map[string]any{"ok": false, "error": "Telegram does not know this token"})
	default:
		p.log().Warn("web: store the token", "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"ok": false, "error": "the token could not be stored"})
	}
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(code)
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	_ = enc.Encode(v)
}

// postDatabase takes the database of the form: the one of docker compose
// (default=1) or a connection string.
func (p *Panel) postDatabase(w http.ResponseWriter, r *http.Request) {
	lang := p.lang(r)
	dsn := strings.TrimSpace(r.FormValue("url"))
	if r.FormValue("default") == "1" {
		dsn = config.DefaultDatabaseURL
	}
	var err error
	switch {
	case dsn == "":
		err = errors.New(p.tr.T(lang, "web.db_empty"))
	case config.DatabaseName(dsn) == "":
		err = errors.New(p.tr.T(lang, "web.db_bad"))
	default:
		err = p.setDatabase(r.Context(), dsn)
	}
	if err == nil {
		http.Redirect(w, r, "/?lang="+string(lang), http.StatusSeeOther)
		return
	}
	msg := err.Error()
	var dbErr *DatabaseError
	switch {
	case errors.Is(err, ErrNotNow):
		msg = p.tr.T(lang, "web.not_now")
	case errors.As(err, &dbErr):
		msg = p.tr.T(lang, "web.db_failed", map[string]any{"Name": dbErr.Name, "Error": dbErr.Reason})
	}
	p.render(w, r, lang, msg)
}

// postToken takes the token of the form.
func (p *Panel) postToken(w http.ResponseWriter, r *http.Request) {
	lang := p.lang(r)
	webOff := r.FormValue("web_off") == "1"
	username, checked, err := p.setToken(r.Context(), strings.TrimSpace(r.FormValue("token")), webOff)
	if err != nil {
		var msg string
		switch {
		case errors.Is(err, ErrTokenFormat):
			msg = p.tr.T(lang, "web.token_bad")
		case errors.Is(err, ErrTokenUnknown):
			msg = p.tr.T(lang, "web.token_unknown")
		case errors.Is(err, ErrNotNow):
			msg = p.tr.T(lang, "web.not_now")
		default:
			p.log().Warn("web: store the token", "err", err)
			msg = p.tr.T(lang, "web.failed")
		}
		p.render(w, r, lang, msg)
		return
	}
	p.renderSaved(w, lang, username, checked, webOff)
}
