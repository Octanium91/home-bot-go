package telegram

import (
	"context"
	"strings"
	"testing"

	"github.com/Octanium91/home-bot-go/internal/domain"
)

func TestSettingsHistoryMonths(t *testing.T) {
	tb := newTestBot(t)
	onboardWithoutInverter(t, tb)

	tb.text(t, "/settings")
	tb.press(t, tb.api.last().messageID, cbSet+"more")
	menu := tb.api.last()
	if got := tb.buttonText(t, menu, cbSet+"history"); got != "🗂 Event history: 3 months" {
		t.Fatalf("history button = %q (%v)", got, menu.inlineData())
	}
	tb.press(t, menu.messageID, cbSet+"history")
	tb.expectLast(t, "How many months should the event history")
	if tb.state(t) != string(stSettingsHistory) {
		t.Fatalf("state = %q, want %s", tb.state(t), stSettingsHistory)
	}

	// Out of range: the bounds are explained and the question stays open.
	tb.text(t, "30")
	tb.expectLast(t, "from 1 to 24")
	if tb.state(t) != string(stSettingsHistory) {
		t.Fatalf("state after an invalid value = %q", tb.state(t))
	}

	tb.text(t, "12")
	saved := tb.expectLast(t, "Saved")
	if got := tb.buttonText(t, saved, cbSet+"history"); got != "🗂 Event history: 12 months" {
		t.Errorf("history button after = %q", got)
	}
	if !strings.Contains(saved.text, "Saved") && !strings.Contains(saved.text, "saved") {
		t.Errorf("no confirmation in %q", saved.text)
	}
	st, err := tb.db.repos().HomeSettings.Get(context.Background(), tb.user(t).ID)
	if err != nil || st.HistoryMonths != 12 || tb.state(t) != "" {
		t.Errorf("stored months = %v (%v), state %q; want 12 and idle", st, err, tb.state(t))
	}
	if domain.DefaultHistoryMonths != 3 {
		t.Errorf("default retention = %d, the menu above assumed 3", domain.DefaultHistoryMonths)
	}
}
