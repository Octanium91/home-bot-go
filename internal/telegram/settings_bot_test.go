package telegram

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-telegram/bot/models"

	"github.com/Octanium91/home-bot-go/internal/config"
	"github.com/Octanium91/home-bot-go/internal/web"
)

// withBotSettings gives tb the settings of the bot in a temporary file and
// a database check that refuses the connection strings with "bad" in them.
func withBotSettings(t *testing.T, tb *testBot) (*config.Store, *[]string) {
	t.Helper()
	store, err := config.Open(filepath.Join(t.TempDir(), "settings.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Update(func(c *config.Config) {
		c.DatabaseURL = "postgres://homebot:s3cretPW@db:5432/homebot?sslmode=disable"
	}); err != nil {
		t.Fatal(err)
	}
	var (
		mu      sync.Mutex
		checked []string
	)
	tb.Bot.deps.Settings = store
	tb.Bot.deps.CheckDatabase = func(_ context.Context, dsn string) error {
		mu.Lock()
		defer mu.Unlock()
		checked = append(checked, dsn)
		if strings.Contains(dsn, "bad") {
			return errors.New("password authentication failed (bad-pw)")
		}
		return nil
	}
	return store, &checked
}

// restartAsked reports and clears a pending restart.
func (tb *testBot) restartAsked() bool { return tb.restartWanted.Swap(false) }

// TestBotSettings: the superuser changes the settings of the bot in
// /settings → 🛠 Bot; every change is stored and restarts the bot.
func TestBotSettings(t *testing.T) {
	tb := newTestBot(t)
	onboardWithoutInverter(t, tb)
	store, _ := withBotSettings(t, tb)

	tb.text(t, "/settings")
	tb.press(t, tb.api.last().messageID, cbSet+"more")
	menu := tb.api.last()
	if !menu.hasButton(cbSet + "bot") {
		t.Fatalf("More buttons = %v", menu.inlineData())
	}
	if s := store.Get(); s.OwnerTelegramID != tgUser || s.OwnerLanguage != "en" {
		t.Errorf("owner noted = %d %q", s.OwnerTelegramID, s.OwnerLanguage)
	}
	tb.press(t, menu.messageID, cbSet+"bot")
	summary := tb.expectLast(t, "🗄 Database: homebot@db:5432/homebot")
	for _, want := range []string{"⚠️ Needed at installation only.", "🔍 Networks searched for inverters: auto", "🔌 Ports: 502, 8899",
		"🔁 The inverters are read every 10s", "🌡 Overheating and overload told after 2m", "📝 Log level: info"} {
		if !strings.Contains(summary.text, want) {
			t.Errorf("summary lacks %q:\n%s", want, summary.text)
		}
	}
	if strings.Contains(summary.text, "s3cretPW") {
		t.Errorf("the password shows:\n%s", summary.text)
	}

	tb.press(t, menu.messageID, cbSet+"bot:subnets")
	tb.expectLast(t, "Now: auto")
	tb.text(t, "192.168.50")
	tb.expectLast(t, "Networks with their mask")
	tb.text(t, "192.168.1.7/24, 10.0.0.0/16")
	tb.expectLast(t, "✅ Saved. The bot restarts")
	if got := store.Get().ScanSubnets; !reflect.DeepEqual(got, []string{"192.168.1.0/24", "10.0.0.0/16"}) {
		t.Errorf("subnets = %v", got)
	}
	if !tb.restartAsked() {
		t.Error("no restart asked")
	}

	tb.press(t, menu.messageID, cbSet+"bot:poll")
	tb.text(t, "30")
	tb.expectLast(t, "A duration with a unit")
	if tb.restartAsked() {
		t.Error("a refused value restarts")
	}
	tb.text(t, "30s")
	if got := store.Get().InverterPollInterval; got != 30*time.Second {
		t.Errorf("poll = %v", got)
	}
	tb.restartAsked()

	tb.press(t, menu.messageID, cbSet+"bot:ports")
	tb.text(t, "8899")
	if got := store.Get().ScanPorts; !reflect.DeepEqual(got, []int{8899}) {
		t.Errorf("ports = %v", got)
	}
	tb.press(t, menu.messageID, cbSet+"bot:tz")
	tb.text(t, "Mars/Olympus")
	tb.expectLast(t, "Unknown time zone")
	tb.text(t, "Europe/Warsaw")
	if got := store.Get().DefaultTimezone; got != "Europe/Warsaw" {
		t.Errorf("time zone = %q", got)
	}
	tb.restartAsked()

	tb.press(t, menu.messageID, cbSet+"bot:log")
	levels := tb.api.last()
	if !levels.hasButton(cbSet+"bot:log:debug") || !levels.hasButton(cbSet+"bot:log:error") {
		t.Fatalf("log levels = %v", levels.inlineData())
	}
	tb.press(t, menu.messageID, cbSet+"bot:log:loud")
	if got := tb.lastAnswer(); !strings.Contains(got, "pick one") {
		t.Errorf("an unknown level = %q", got)
	}
	tb.press(t, menu.messageID, cbSet+"bot:log:debug")
	if store.Get().LogLevel != "debug" || !tb.restartAsked() {
		t.Errorf("log level = %q", store.Get().LogLevel)
	}
}

// TestBotSettingsDatabase: another database must answer before it is
// stored; the message with the connection string is deleted at once and
// the password never shows.
func TestBotSettingsDatabase(t *testing.T) {
	tb := newTestBot(t)
	onboardWithoutInverter(t, tb)
	store, checked := withBotSettings(t, tb)

	tb.text(t, "/settings")
	menu := tb.api.last()
	tb.press(t, menu.messageID, cbSet+"bot:db")
	prompt := tb.expectLast(t, "Now: homebot@db:5432/homebot")
	if !strings.Contains(prompt.text, "Another database has its own data") {
		t.Errorf("prompt = %q", prompt.text)
	}

	tb.text(t, "postgres://homebot:bad-pw@10.0.0.9:5432/homebot")
	typed := tb.nextMsg
	failed := tb.expectLast(t, "homebot@10.0.0.9:5432/homebot does not answer")
	if strings.Contains(failed.text, "bad-pw") {
		t.Errorf("the password shows: %q", failed.text)
	}
	if !containsInt(tb.api.deleted, typed) {
		t.Errorf("the message with the password is kept: %v", tb.api.deleted)
	}
	if tb.state(t) != string(stSettingsBotDB) || tb.restartAsked() {
		t.Fatalf("state %q after a database that does not answer", tb.state(t))
	}

	tb.text(t, "postgres://homebot:s3cretPW@db:5432/homebot?sslmode=disable")
	tb.expectLast(t, "already uses that database")
	tb.press(t, menu.messageID, cbSet+"bot:db")
	good := "postgres://homebot:pw@127.0.0.1:5432/homebot?sslmode=disable"
	tb.text(t, good)
	tb.expectLast(t, "homebot@127.0.0.1:5432/homebot answers and is saved")
	if store.Get().DatabaseURL != good || !tb.restartAsked() || tb.state(t) != "" {
		t.Errorf("stored %q, state %q", store.Get().DatabaseURL, tb.state(t))
	}
	if n := len(*checked); n != 2 {
		t.Errorf("checked %d times, want 2 (the same database is not)", n)
	}
}

// TestRestartAfterTheUpdate: the restart is asked for once the update that
// changed the settings is handled, and the next run goes on after it.
func TestRestartAfterTheUpdate(t *testing.T) {
	tb := newTestBot(t)
	restarts := 0
	tb.Bot.deps.Restart = func() { restarts++ }
	tb.Bot.deps.LastUpdate = 70
	if tb.LastUpdate() != 70 {
		t.Errorf("LastUpdate before any = %d", tb.LastUpdate())
	}
	tb.restartWanted.Store(true)
	tb.onUpdate(context.Background(), nil, &models.Update{ID: 77, Message: &models.Message{
		ID: 1, From: &models.User{ID: tgUser, LanguageCode: "en"}, Chat: models.Chat{ID: tgChat}, Text: "/help",
	}})
	if restarts != 1 || tb.LastUpdate() != 77 {
		t.Errorf("restarts %d, last update %d", restarts, tb.LastUpdate())
	}
}

func containsInt(ns []int, n int) bool {
	for _, v := range ns {
		if v == n {
			return true
		}
	}
	return false
}

// TestBotSettingsWebAndToken: the owner switches the web panel off and on,
// and changes the token: Telegram must know it, the message with it goes at
// once, the bot restarts with it.
func TestBotSettingsWebAndToken(t *testing.T) {
	tb := newTestBot(t)
	onboardWithoutInverter(t, tb)
	store, _ := withBotSettings(t, tb)
	var saved []string
	tb.Bot.deps.SaveToken = func(_ context.Context, token string) (string, error) {
		if strings.HasPrefix(token, "999") {
			return "", fmt.Errorf("getMe: %w", web.ErrTokenUnknown)
		}
		saved = append(saved, token)
		return "home_test_bot", nil
	}

	tb.text(t, "/settings")
	menu := tb.api.last()
	tb.press(t, menu.messageID, cbSet+"bot")
	summary := tb.expectLast(t, "🖥 Web panel: on, port 8080 (from the home network only)")
	if got := tb.buttonText(t, summary, cbSet+"bot:web"); got != "🖥 Web panel: on" || !summary.hasButton(cbSet+"bot:token") {
		t.Errorf("web button = %q, buttons %v", got, summary.inlineData())
	}
	tb.press(t, menu.messageID, cbSet+"bot:web")
	if !store.Get().WebDisabled || !tb.restartAsked() {
		t.Fatal("the panel is not switched off")
	}
	tb.press(t, menu.messageID, cbSet+"bot")
	if got := tb.buttonText(t, tb.api.last(), cbSet+"bot:web"); got != "🖥 Web panel: off" {
		t.Errorf("web button after = %q", got)
	}
	tb.press(t, menu.messageID, cbSet+"bot:web")
	if store.Get().WebDisabled || !tb.restartAsked() {
		t.Fatal("the panel is not switched on again")
	}

	tb.press(t, menu.messageID, cbSet+"bot:token")
	tb.expectLast(t, "Send the new token of this bot from @BotFather")
	tb.text(t, "hello")
	typed := tb.nextMsg
	tb.expectLast(t, "That does not look like a bot token")
	tb.text(t, "999999:AAEunknownTokenOfNobody_000")
	tb.expectLast(t, "Telegram does not know this token")
	tb.text(t, "123456789:AAEtheNewTokenOfThisBot_42")
	tb.expectLast(t, "✅ The token is checked and saved (@home_test_bot)")
	if len(saved) != 1 || saved[0] != "123456789:AAEtheNewTokenOfThisBot_42" || !tb.restartAsked() || tb.state(t) != "" {
		t.Errorf("saved %v, state %q", saved, tb.state(t))
	}
	for _, id := range []int{typed, typed + 1, tb.nextMsg} {
		if !slices.Contains(tb.api.deleted, id) {
			t.Errorf("the message %d with a token is kept: deleted %v", id, tb.api.deleted)
		}
	}

	// The port the panel listens on: the -web-addr flag over the file.
	tb.Bot.cfg.WebAddr = ":9090"
	tb.press(t, menu.messageID, cbSet+"bot")
	tb.expectLast(t, "🖥 Web panel: on, port 9090")
}
