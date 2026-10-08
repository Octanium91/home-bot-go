package web

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/Octanium91/home-bot-go/internal/config"
	"github.com/Octanium91/home-bot-go/internal/domain"
	"github.com/Octanium91/home-bot-go/internal/i18n"
)

const goodToken = "123456789:AAEfakeTokenForTheTests_0123456789ab"

// fakeHooks records what the panel asked the bot to do.
type fakeHooks struct {
	dsn     string
	dbErr   error
	token   string
	webOff  bool
	tokErr  error
	checked bool
}

func (f *fakeHooks) hooks() Hooks {
	return Hooks{
		Database: func(_ context.Context, dsn string) error {
			f.dsn = dsn
			return f.dbErr
		},
		Token: func(_ context.Context, token string, webOff bool) (string, bool, error) {
			if f.tokErr != nil {
				return "", false, f.tokErr
			}
			f.token, f.webOff = token, webOff
			return "home_test_bot", f.checked, nil
		},
	}
}

func newPanel(t *testing.T, phase Phase) (*Panel, *fakeHooks) {
	t.Helper()
	tr, err := i18n.New()
	if err != nil {
		t.Fatal(err)
	}
	f := &fakeHooks{checked: true}
	p := New(tr, nil, f.hooks(), time.Date(2026, 10, 9, 8, 0, 0, 0, time.UTC), time.UTC)
	p.Set(phase, nil)
	return p, f
}

// do sends a request from addr (the home network by default).
func do(p *Panel, method, target string, form url.Values, header map[string]string) *httptest.ResponseRecorder {
	var body io.Reader
	if form != nil {
		body = strings.NewReader(form.Encode())
	}
	r := httptest.NewRequest(method, target, body)
	r.RemoteAddr = "192.168.1.20:51000"
	if form != nil {
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	for k, v := range header {
		if k == "RemoteAddr" {
			r.RemoteAddr = v
			continue
		}
		r.Header.Set(k, v)
	}
	w := httptest.NewRecorder()
	p.Handler().ServeHTTP(w, r)
	return w
}

func TestLocal(t *testing.T) {
	for addr, want := range map[string]bool{
		"127.0.0.1:1": true, "[::1]:1": true, "192.168.1.12:3": true, "10.1.2.3:4": true, "172.20.0.1:5": true,
		"[fd12:3456::1]:6": true, "[fe80::1%eth0]:7": true, "[::ffff:192.168.1.5]:8": true,
		"8.8.8.8:1": false, "[2001:db8::1]:2": false, "100.64.0.1:3": false, "garbage": false, "": false,
	} {
		if got := Local(addr); got != want {
			t.Errorf("Local(%q) = %v", addr, got)
		}
	}
}

// TestPanelSetUp: the database when the one of docker compose did not
// answer, then the token once; nothing from outside the home network.
func TestPanelSetUp(t *testing.T) {
	p, f := newPanel(t, PhaseDatabase)

	if w := do(p, "GET", "/", nil, map[string]string{"RemoteAddr": "8.8.8.8:4000"}); w.Code != http.StatusForbidden {
		t.Errorf("from the internet: %d", w.Code)
	}
	w := do(p, "GET", "/", nil, map[string]string{"Accept-Language": "uk-UA,uk;q=0.9,en;q=0.8"})
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "Крок 1 з 2") || !strings.Contains(w.Body.String(), `action="/database"`) {
		t.Fatalf("database page = %d\n%s", w.Code, w.Body.String())
	}
	if w.Header().Get("Cache-Control") != "no-store" || !strings.Contains(w.Header().Get("Content-Security-Policy"), "default-src 'none'") {
		t.Errorf("headers = %v", w.Header())
	}
	// A form sent from another site is refused.
	if w := do(p, "POST", "/database", url.Values{"default": {"1"}}, map[string]string{"Origin": "http://evil.example"}); w.Code != http.StatusForbidden || f.dsn != "" {
		t.Errorf("cross-site form: %d, dsn %q", w.Code, f.dsn)
	}
	// A connection string that does not answer says why.
	f.dbErr = &DatabaseError{Name: "homebot@db:5432/homebot", Reason: "password authentication failed"}
	w = do(p, "POST", "/database", url.Values{"url": {"postgres://homebot:wrong@db:5432/homebot"}, "lang": {"en"}}, nil)
	if !strings.Contains(w.Body.String(), "❌ homebot@db:5432/homebot does not answer: password authentication failed") || strings.Contains(w.Body.String(), "wrong@") {
		t.Errorf("failed database = %s", w.Body.String())
	}
	if w := do(p, "POST", "/database", url.Values{"url": {"not a url"}, "lang": {"en"}}, nil); !strings.Contains(w.Body.String(), "That is not a connection string") {
		t.Errorf("bad database = %s", w.Body.String())
	}
	f.dbErr = nil
	w = do(p, "POST", "/database", url.Values{"default": {"1"}, "lang": {"ru"}}, nil)
	if w.Code != http.StatusSeeOther || w.Header().Get("Location") != "/?lang=ru" || f.dsn != config.DefaultDatabaseURL {
		t.Fatalf("default database = %d %v, dsn %q", w.Code, w.Header(), f.dsn)
	}
	if phase, _, _ := p.state(); phase != PhaseStarting {
		t.Errorf("phase after the database = %s", phase)
	}
	// Before the token step the API says so.
	if w := do(p, "GET", "/api/token?token="+goodToken, nil, nil); w.Code != http.StatusConflict {
		t.Errorf("token before its step: %d", w.Code)
	}

	// The token: the form, its checks, once.
	p.Set(PhaseToken, nil)
	w = do(p, "GET", "/?lang=ru", nil, nil)
	if !strings.Contains(w.Body.String(), "Шаг 2 из 2") || !strings.Contains(w.Body.String(), "Отключить веб-панель после сохранения") {
		t.Fatalf("token page = %s", w.Body.String())
	}
	if w := do(p, "GET", "/api/token?token=hello", nil, nil); w.Code != http.StatusBadRequest || f.token != "" {
		t.Errorf("a bad token: %d", w.Code)
	}
	f.tokErr = ErrTokenUnknown
	if w := do(p, "POST", "/token", url.Values{"token": {goodToken}, "lang": {"en"}}, nil); !strings.Contains(w.Body.String(), "Telegram does not know this token") {
		t.Errorf("an unknown token = %s", w.Body.String())
	}
	f.tokErr = nil
	w = do(p, "GET", "/api/token?token="+goodToken+"&web=off", nil, nil)
	var ans map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &ans); err != nil || w.Code != http.StatusOK || ans["ok"] != true || ans["web"] != "off" || ans["bot"] != "home_test_bot" {
		t.Fatalf("token = %d %s", w.Code, w.Body.String())
	}
	if f.token != goodToken || !f.webOff {
		t.Errorf("hook got %q, web off %v", f.token, f.webOff)
	}
	// Once: a second token is refused, by the API and by the form.
	f.token = ""
	if w := do(p, "GET", "/api/token?token="+goodToken, nil, nil); w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), "the token is set already") {
		t.Errorf("a second token: %d %s", w.Code, w.Body.String())
	}
	if w := do(p, "POST", "/token", url.Values{"token": {goodToken}, "lang": {"en"}}, nil); f.token != "" || !strings.Contains(w.Body.String(), "That is done already") {
		t.Errorf("a second form: %s", w.Body.String())
	}

	// A token Telegram refuses can be replaced; the form says it is saved.
	p.Set(PhaseTokenRefused, nil)
	f.checked = false
	w = do(p, "POST", "/token", url.Values{"token": {goodToken}, "lang": {"en"}}, nil)
	if body := w.Body.String(); f.token != goodToken || f.webOff || !strings.Contains(body, "Send /start to @home_test_bot") ||
		!strings.Contains(body, "the token is not checked") {
		t.Errorf("replacing a refused token = %s", body)
	}
}

// TestPanelStatus: the status of the running bot, as a page and as JSON,
// with nothing personal in it.
func TestPanelStatus(t *testing.T) {
	p, _ := newPanel(t, PhaseRunning)
	since := time.Date(2026, 10, 9, 9, 30, 0, 0, time.UTC)
	p.Set(PhaseRunning, func(context.Context) Live {
		return Live{DatabaseOK: true, TelegramOnline: false, OfflineSince: since, Inverters: 2, Answering: 1, PhotosWaiting: 3}
	})
	w := do(p, "GET", "/api/status", nil, nil)
	var s Status
	if err := json.Unmarshal(w.Body.Bytes(), &s); err != nil || w.Code != http.StatusOK {
		t.Fatalf("status = %d %s", w.Code, w.Body.String())
	}
	if s.Phase != PhaseRunning || s.Database != "ok" || s.Telegram != "offline" || s.OfflineSince == nil || !s.OfflineSince.Equal(since) ||
		s.Inverters == nil || s.Inverters.Total != 2 || s.Inverters.Answering != 1 || s.PhotosWaiting == nil || *s.PhotosWaiting != 3 || s.Build != "local" {
		t.Errorf("status = %+v", s)
	}
	page := do(p, "GET", "/?lang=en", nil, nil).Body.String()
	for _, want := range []string{"✅ The bot works", "⚠️ no connection since 2026-10-09 09:30", "1 of 2 answering", "a local build", `http-equiv="refresh"`} {
		if !strings.Contains(page, want) {
			t.Errorf("status page lacks %q:\n%s", want, page)
		}
	}
	if strings.Contains(page, "<form") {
		t.Error("the status page has a form")
	}

	// Every page in every language is translated.
	for _, phase := range []Phase{PhaseDatabase, PhaseToken, PhaseTokenRefused, PhaseStarting, PhaseRunning, PhaseDatabaseDown} {
		p.Set(phase, p.live)
		for _, lang := range domain.Languages {
			if body := do(p, "GET", "/?lang="+string(lang), nil, nil).Body.String(); strings.Contains(body, "web.") {
				t.Errorf("%s %s: an untranslated text:\n%s", phase, lang, body)
			}
		}
	}
	for _, lang := range domain.Languages {
		w := httptest.NewRecorder()
		p.renderSaved(w, lang, "", false, true)
		if strings.Contains(w.Body.String(), "web.") {
			t.Errorf("saved %s: an untranslated text", lang)
		}
	}
}

// TestPanelListen: the listener comes and goes, the state stays.
func TestPanelListen(t *testing.T) {
	p, _ := newPanel(t, PhaseRunning)
	if err := p.Listen("127.0.0.1:0"); err != nil {
		t.Fatal(err)
	}
	p.mu.Lock()
	addr := p.addr
	p.mu.Unlock()
	if err := p.Listen(addr); err != nil || !p.Listening() {
		t.Fatalf("listening again on the same address: %v", err)
	}
	p.Close()
	if p.Listening() {
		t.Error("still listening")
	}
	p.Close() // twice is fine
}
