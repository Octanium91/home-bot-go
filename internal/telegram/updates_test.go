package telegram

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-telegram/bot/models"

	"github.com/Octanium91/home-bot-go/internal/changelog"
	"github.com/Octanium91/home-bot-go/internal/domain"
	"github.com/Octanium91/home-bot-go/internal/update"
)

// fakeReleases is the latest release GitHub gives.
type fakeReleases struct {
	mu    sync.Mutex
	rel   update.Release
	err   error
	asked int
}

func (f *fakeReleases) Latest(context.Context) (update.Release, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.asked++
	return f.rel, f.err
}

func (f *fakeReleases) set(rel update.Release, err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.rel, f.err = rel, err
}

// releaseAfter is a release build number whose changelog has n entries
// newer than book.
func releaseAfter(book changelog.Book, number string, n int) update.Release {
	entries := slices.Clone(book.Entries())
	for i := range n {
		id := book.Latest().ID + i + 1
		entries = slices.Insert(entries, 0, changelog.Entry{ID: id, Date: "2026-12-09", Lines: map[string][]string{
			"en": {"News " + string(rune('A'+i))}, "uk": {"Новина " + string(rune('A'+i))}, "ru": {"Новость " + string(rune('A'+i))},
		}})
	}
	return update.Release{Number: number, Tag: "build-" + number, URL: "https://github.com/o/r/releases/tag/build-" + number, Entries: entries}
}

func buttonURLs(m sentMessage) []string {
	kb, _ := m.markup.(*models.InlineKeyboardMarkup)
	if kb == nil {
		return nil
	}
	var out []string
	for _, r := range kb.InlineKeyboard {
		for _, b := range r {
			if b.URL != "" {
				out = append(out, b.URL)
			}
		}
	}
	return out
}

// TestUpdateCheck: on by default; a newer release with news is told to
// the superuser once, in their language, with the release and the guide,
// and journaled; a release of documents only and an older one tell
// nothing; ℹ️ About names the newer build; the superuser turns it off and
// on again there.
func TestUpdateCheck(t *testing.T) {
	tb := newTestBot(t)
	onboardWithoutInverter(t, tb)
	store, _ := withBotSettings(t, tb)
	book := withChanges(tb)
	releases := &fakeReleases{}
	tb.Bot.deps.Updates = releases
	journal := &memJournal{}
	tb.deps.Repos.Journal = journal
	ctx := context.Background()

	// On by default: ℹ️ About shows the superuser that it looks; the
	// switch that stops it is in ⚙️ Settings → 🛠 System.
	tb.text(t, "/about")
	about := tb.expectLast(t, "ℹ️ About the bot")
	if !strings.Contains(about.text, "🔎 Looking for new versions: on; the first look") || about.hasButton(cbUpdates+"off") {
		t.Fatalf("about = %q %v", about.text, about.inlineData())
	}
	tb.text(t, "/settings")
	tb.press(t, tb.api.last().messageID, cbSet+"sys")
	system := tb.expectLast(t, "🛠 System")
	if got := tb.buttonText(t, system, cbSet+"upd"); got != "✅ Look for new versions" {
		t.Fatalf("the switch = %q", got)
	}

	// A newer release with two entries: told once, both with their days.
	releases.set(releaseAfter(book, "33", 2), nil)
	before := len(tb.api.msgs)
	tb.checkUpdate(ctx)
	if len(tb.api.msgs) != before+1 {
		t.Fatalf("sent %d messages, want 1", len(tb.api.msgs)-before)
	}
	m := tb.api.last()
	for _, want := range []string{"🆕 A new version of the bot is out: build 33 (this one is build 30)", "• News A", "• News B", "🏷 "} {
		if !strings.Contains(m.text, want) {
			t.Errorf("message lacks %q:\n%s", want, m.text)
		}
	}
	if urls := buttonURLs(m); len(urls) != 2 || !strings.HasSuffix(urls[0], "/build-33") || !strings.HasSuffix(urls[1], "docs/INSTALL.md#update") {
		t.Errorf("links = %v", urls)
	}
	if got := store.Get().UpdateToldEntry; got != book.Latest().ID+2 {
		t.Errorf("told entry = %d", got)
	}
	var found []domain.JournalEntry
	for _, e := range journal.recorded() {
		if e.Type == domain.EntryUpdateAvailable {
			found = append(found, e)
		}
	}
	if len(found) != 1 || found[0].Category != domain.JournalBot || found[0].Details["build"] != "33" ||
		found[0].Details["current"] != "30" || found[0].Details["entries"] != 2 {
		t.Errorf("journal = %+v", found)
	}

	// Once; a later release of documents only tells nothing either.
	before = len(tb.api.msgs)
	tb.checkUpdate(ctx)
	rel := releaseAfter(book, "34", 2)
	releases.set(rel, nil)
	tb.checkUpdate(ctx)
	if len(tb.api.msgs) != before {
		t.Fatalf("told again: %q", tb.api.last().text)
	}

	// ℹ️ About names the newer build to everybody, with its page.
	tb.text(t, "/about")
	about = tb.expectLast(t, "ℹ️ About the bot")
	if !strings.Contains(about.text, "🆕 A newer build is out: 34") || !strings.Contains(about.text, "on; last looked") ||
		!slices.Contains(buttonURLs(about), rel.URL) {
		t.Errorf("about = %q %v", about.text, buttonURLs(about))
	}

	// A failed look says so; this build or an older one is the newest.
	releases.set(update.Release{}, errors.New("no answer"))
	tb.checkUpdate(ctx)
	if text, _ := tb.aboutText("en", time.UTC, tb.buildInfo(), true); !strings.Contains(text, "GitHub did not answer") {
		t.Errorf("failed = %q", text)
	}
	releases.set(releaseAfter(book, "30", 3), nil)
	tb.checkUpdate(ctx)
	if text, _ := tb.aboutText("en", time.UTC, tb.buildInfo(), false); strings.Contains(text, "🆕") || strings.Contains(text, "🔎") {
		t.Errorf("same build, not the owner = %q", text)
	}
	if text, _ := tb.aboutText("en", time.UTC, tb.buildInfo(), true); !strings.Contains(text, "this is the newest build") {
		t.Errorf("same build = %q", text)
	}

	// Off: nothing asked, the switch and ℹ️ About say so.
	tb.press(t, system.messageID, cbSet+"upd")
	if !store.Get().UpdateCheckOff {
		t.Fatal("still on")
	}
	if m := tb.api.last(); !m.edit || tb.buttonText(t, m, cbSet+"upd") != "⬜ Look for new versions" {
		t.Errorf("after off = %q %v", m.text, m.inlineData())
	}
	if text, _ := tb.aboutText("en", time.UTC, tb.buildInfo(), true); !strings.Contains(text, "🔎 Looking for new versions: off") || strings.Contains(text, "🆕") {
		t.Errorf("about after off = %q", text)
	}
	asked := releases.asked
	tb.checkUpdate(ctx)
	if releases.asked != asked {
		t.Error("looked while off")
	}

	// On again, with the switch ℹ️ About had in earlier builds: a look at
	// once.
	tb.press(t, about.messageID, cbUpdates+"on")
	if store.Get().UpdateCheckOff {
		t.Fatal("not turned on")
	}
	select {
	case <-tb.updateNow:
	default:
		t.Error("turning it on did not ask for a look")
	}
}

// TestUpdateCheckLocal: a local build has no number to compare: no
// switch, no look.
func TestUpdateCheckLocal(t *testing.T) {
	tb := newTestBot(t)
	onboardWithoutInverter(t, tb)
	withBotSettings(t, tb)
	releases := &fakeReleases{}
	tb.Bot.deps.Updates = releases
	tb.checkUpdate(context.Background())
	if releases.asked != 0 {
		t.Error("a local build looked")
	}
	tb.text(t, "/about")
	if about := tb.expectLast(t, "ℹ️ About the bot"); strings.Contains(about.text, "🔎") || about.hasButton(cbUpdates+"on") {
		t.Errorf("about = %q %v", about.text, about.inlineData())
	}
}
