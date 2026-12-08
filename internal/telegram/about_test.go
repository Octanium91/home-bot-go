package telegram

import (
	"strings"
	"testing"
	"time"

	"github.com/Octanium91/home-bot-go/internal/buildinfo"
)

// TestAbout: a release build names its number, commit, date and who built
// it, with a link to the commit; any other build says it is local and
// shows what is known.
func TestAbout(t *testing.T) {
	tb := newTestBot(t)
	kyiv, _ := time.LoadLocation("Europe/Kyiv")
	release := buildinfo.Info{
		Commit: "7301401f0c2b9e8d", Number: "42", BuiltBy: "octanium91", Release: true,
		Repository: "https://github.com/Octanium91/home-bot-go",
		Date:       time.Date(2026, 10, 8, 10, 15, 0, 0, time.UTC),
		GoVersion:  "go1.27.1", Platform: "linux/arm64", Started: time.Date(2026, 10, 8, 11, 0, 0, 0, time.UTC),
	}
	text, kb := tb.aboutText("en", kyiv, release, true)
	for _, want := range []string{"ℹ️ About the bot", "📦 Build 42", "Commit: 7301401", "Built: Oct 8, 2026 13:15",
		"Built by: octanium91", "go1.27.1, linux/arm64; running since Oct 8, 2026 14:00"} {
		if !strings.Contains(text, want) {
			t.Errorf("release lacks %q:\n%s", want, text)
		}
	}
	if kb == nil || kb.InlineKeyboard[0][0].URL != "https://github.com/Octanium91/home-bot-go/commit/7301401f0c2b9e8d" {
		t.Errorf("commit link = %+v", kb)
	}

	local := buildinfo.Info{Commit: "abcdef0123", Modified: true, GoVersion: "go1.27.1", Platform: "windows/amd64"}
	text, kb = tb.aboutText("ru", kyiv, local, true)
	for _, want := range []string{"🧪 Локальная или тестовая сборка", "Коммит: abcdef0 (с незакоммиченными изменениями)",
		"Собрано: неизвестно", "Кто собрал: неизвестно"} {
		if !strings.Contains(text, want) {
			t.Errorf("local lacks %q:\n%s", want, text)
		}
	}
	if kb != nil || strings.Contains(text, "📦") {
		t.Errorf("a local build looks like a release:\n%s", text)
	}

	// Through the bot: the command and the menu button, for everybody.
	onboardWithoutInverter(t, tb)
	tb.text(t, "/about")
	tb.expectLast(t, "ℹ️ About the bot")
	tb.text(t, "ℹ️ About")
	tb.expectLast(t, "ℹ️ About the bot")
}
