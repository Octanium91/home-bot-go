package telegram

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/Octanium91/home-bot-go/internal/buildinfo"
	"github.com/Octanium91/home-bot-go/internal/changelog"
	"github.com/Octanium91/home-bot-go/internal/config"
)

// withChanges gives tb the changelog, the entries without a build noted as
// build 30, and a release build 30 running.
func withChanges(tb *testBot) changelog.Book {
	noted, _ := changelog.Stamp(nil, "30")
	book := changelog.Load(noted)
	tb.Bot.deps.Changes = &book
	tb.Bot.buildInfo = func() buildinfo.Info { return buildinfo.Info{Number: "30", Commit: "abcdef0123", Release: true} }
	return book
}

// TestChangesPages: /changes and ℹ️ About → 📜 What's new page through
// the changelog, newest first.
func TestChangesPages(t *testing.T) {
	tb := newTestBot(t)
	onboardWithoutInverter(t, tb)
	book := withChanges(tb)
	latest := book.Latest()

	tb.text(t, "/changes")
	first := tb.expectLast(t, "📜 What's new (1/")
	for _, want := range []string{"🏷 Build 30 · ", "• " + latest.In("en")[0]} {
		if !strings.Contains(first.text, want) {
			t.Errorf("page 1 lacks %q:\n%s", want, first.text)
		}
	}
	if got := first.inlineData(); !slices.Equal(got, []string{cbChanges + "1"}) {
		t.Errorf("page 1 buttons = %v", got)
	}
	tb.press(t, first.messageID, cbChanges+"99")
	last := tb.api.last()
	if !last.edit || !strings.Contains(last.text, "🏷 The first versions · ") ||
		!strings.Contains(strings.Join(last.inlineData(), " "), cbChanges) || slices.Contains(last.inlineData(), cbChanges+"100") {
		t.Errorf("the last page = %+v", last)
	}

	tb.text(t, "/about")
	about := tb.expectLast(t, "ℹ️ About the bot")
	if !slices.Contains(about.inlineData(), cbChanges+"open") {
		t.Fatalf("about buttons = %v", about.inlineData())
	}
	tb.press(t, about.messageID, cbChanges+"open")
	if m := tb.api.last(); m.edit || !strings.HasPrefix(m.text, "📜 What's new") {
		t.Errorf("open = %+v", m)
	}
}

// TestAnnounceChanges: a release build tells everybody what it brought,
// once; the first one with the changelog tells only its own entry; 🔕 and
// the settings turn it off; a local build tells nothing.
func TestAnnounceChanges(t *testing.T) {
	tb := newTestBot(t)
	onboardWithoutInverter(t, tb)
	store, _ := withBotSettings(t, tb)
	book := withChanges(tb)
	ctx := context.Background()
	latest := book.Latest()

	before := len(tb.api.msgs)
	tb.announceChanges(ctx)
	if len(tb.api.msgs) != before+1 {
		t.Fatalf("sent %d messages, want 1", len(tb.api.msgs)-before)
	}
	m := tb.api.last()
	if !strings.HasPrefix(m.text, "🆕 The bot is updated: build 30\n\n• "+latest.In("en")[0]) || strings.Contains(m.text, "🏷") {
		t.Errorf("news = %q", m.text)
	}
	if got := m.inlineData(); !slices.Equal(got, []string{cbChanges + "open", cbChanges + "mute"}) {
		t.Errorf("buttons = %v", got)
	}
	if store.Get().ChangesSeen != latest.ID {
		t.Errorf("seen = %d", store.Get().ChangesSeen)
	}

	// Once.
	before = len(tb.api.msgs)
	tb.announceChanges(ctx)
	if len(tb.api.msgs) != before {
		t.Fatalf("told again: %q", tb.api.last().text)
	}

	// Two entries since the last told: both, with their headings.
	if err := store.Update(func(c *config.Config) { c.ChangesSeen = latest.ID - 2 }); err != nil {
		t.Fatal(err)
	}
	tb.announceChanges(ctx)
	if got := tb.api.last().text; strings.Count(got, "🏷 Build 30") != 2 {
		t.Errorf("two entries = %q", got)
	}

	// 🔕 under the message: off, only "All changes" left.
	tb.press(t, m.messageID, cbChanges+"mute")
	if !tb.user(t).NewsOff {
		t.Fatal("news still on")
	}
	// The answer names where the owner turns it back on.
	if got := tb.lastAnswer(); !strings.Contains(got, "⚙️ Settings → 🔔 Alerts and digests → 🆕 Update news") {
		t.Errorf("answer = %q", got)
	}
	tb.api.mu.Lock()
	kb := tb.api.markups[len(tb.api.markups)-1]
	tb.api.mu.Unlock()
	if kb.messageID != m.messageID || !slices.Equal(kb.inlineData(), []string{cbChanges + "open"}) {
		t.Errorf("after mute = %+v", kb)
	}
	if err := store.Update(func(c *config.Config) { c.ChangesSeen = latest.ID - 1 }); err != nil {
		t.Fatal(err)
	}
	before = len(tb.api.msgs)
	tb.announceChanges(ctx)
	if len(tb.api.msgs) != before {
		t.Fatalf("told a person who turned it off: %q", tb.api.last().text)
	}

	// The settings switch it back on.
	tb.text(t, "/settings")
	tb.press(t, tb.api.last().messageID, cbMe+"menu")
	settings := tb.expectLast(t, "🔔 Alerts and digests")
	if !slices.Contains(settings.inlineData(), cbMe+"news") {
		t.Fatalf("settings = %v", settings.inlineData())
	}
	tb.press(t, settings.messageID, cbMe+"news")
	if tb.user(t).NewsOff {
		t.Error("news still off")
	}

	// A local build tells nothing.
	if err := store.Update(func(c *config.Config) { c.ChangesSeen = latest.ID - 1 }); err != nil {
		t.Fatal(err)
	}
	tb.Bot.buildInfo = func() buildinfo.Info { return buildinfo.Info{Commit: "abcdef0"} }
	before = len(tb.api.msgs)
	tb.announceChanges(ctx)
	if len(tb.api.msgs) != before {
		t.Fatalf("a local build told: %q", tb.api.last().text)
	}
}
