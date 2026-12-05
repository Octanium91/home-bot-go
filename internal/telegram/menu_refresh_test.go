package telegram

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/go-telegram/bot/models"

	"github.com/Octanium91/home-bot-go/internal/config"
)

// TestRefreshMenus: a build whose main menu differs from the one sent last
// sends everybody the new one once, naming the buttons they gained.
func TestRefreshMenus(t *testing.T) {
	tb := newTestBot(t)
	onboardWithoutInverter(t, tb)
	store, _ := withBotSettings(t, tb)
	ctx := context.Background()

	// The first time: against the menu of the builds before.
	before := len(tb.api.msgs)
	tb.refreshMenus(ctx)
	if len(tb.api.msgs) != before+1 {
		t.Fatalf("sent %d messages, want 1", len(tb.api.msgs)-before)
	}
	m := tb.api.last()
	if m.text != "🔄 The menu below is updated, new: 📝 Lists, 👥 People, ❓ Help." {
		t.Errorf("text = %q", m.text)
	}
	if kb, ok := m.markup.(*models.ReplyKeyboardMarkup); !ok || !strings.Contains(fmt.Sprint(kb.Keyboard), "❓ Help") {
		t.Errorf("keyboard = %#v", m.markup)
	}
	if s := store.Get(); len(s.MenuSent["superuser"]) != len(menuEntries) || s.MenuLabels == "" {
		t.Errorf("noted = %v %q", s.MenuSent, s.MenuLabels)
	}

	// The same menu again: nothing.
	before = len(tb.api.msgs)
	tb.refreshMenus(ctx)
	if len(tb.api.msgs) != before {
		t.Fatalf("the same menu was sent again: %q", tb.api.last().text)
	}

	// A label renamed: the menu again, nothing new to name.
	if err := store.Update(func(c *config.Config) { c.MenuLabels = "an older build" }); err != nil {
		t.Fatal(err)
	}
	tb.refreshMenus(ctx)
	if got := tb.api.last().text; got != "🔄 The menu below is updated." {
		t.Errorf("after a label changed = %q", got)
	}
}
