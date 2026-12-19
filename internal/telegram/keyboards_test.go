package telegram

import (
	"strings"
	"testing"

	"github.com/go-telegram/bot/models"

	"github.com/Octanium91/home-bot-go/internal/domain"
)

func TestKeyboardBuilders(t *testing.T) {
	if keyboard() != nil {
		t.Error("empty keyboard should be nil")
	}
	if keyboard(nil, []models.InlineKeyboardButton{}) != nil {
		t.Error("keyboard of empty rows should be nil")
	}
	kb := keyboard(row(btn("a", "x:a"), btn("b", "x:b")), row(btn("c", "x:c")))
	if len(kb.InlineKeyboard) != 2 || len(kb.InlineKeyboard[0]) != 2 || kb.InlineKeyboard[1][0].CallbackData != "x:c" {
		t.Errorf("unexpected layout: %+v", kb.InlineKeyboard)
	}
	rows := singleRows(btn("a", "1"), btn("b", "2"))
	if len(rows) != 2 || len(rows[1]) != 1 {
		t.Errorf("singleRows = %+v", rows)
	}
	if got := toggleButton(true, "Grid", "d"); got.Text != markOn+" Grid" || got.CallbackData != "d" {
		t.Errorf("toggleButton on = %+v", got)
	}
	if got := toggleButton(false, "Grid", "d"); got.Text != markOff+" Grid" {
		t.Errorf("toggleButton off = %+v", got)
	}
}

func TestKeyboardFrom(t *testing.T) {
	if keyboardFrom(nil) != nil {
		t.Error("nil buttons should give nil markup")
	}
	kb := keyboardFrom([][]domain.InlineButton{
		{{Text: "Paid", Data: domain.CBRentPaid + "2026-03"}},
		{{Text: "Later", Data: domain.CBRentLater + "2026-03"}},
	})
	if len(kb.InlineKeyboard) != 2 || kb.InlineKeyboard[0][0].CallbackData != "rent:paid:2026-03" {
		t.Errorf("keyboardFrom = %+v", kb.InlineKeyboard)
	}
}

func TestAlertsKeyboard(t *testing.T) {
	tb := newTestBot(t)
	alerts := domain.DefaultAlertSettings()
	alerts[domain.EventGridLost] = false
	kb := tb.alertsKeyboard(domain.LangEN, alerts, false, "p:", "Done", "p:done")
	if got := len(kb.InlineKeyboard); got != len(domain.AllEvents)+1 {
		t.Fatalf("rows = %d, want %d", got, len(domain.AllEvents)+1)
	}
	for i, e := range domain.AllEvents {
		b := kb.InlineKeyboard[i][0]
		if b.CallbackData != "p:"+string(e) {
			t.Errorf("row %d data = %q", i, b.CallbackData)
		}
		wantMark := markOn
		if e == domain.EventGridLost || !e.OnByDefault() {
			wantMark = markOff
		}
		if !strings.HasPrefix(b.Text, wantMark+" ") {
			t.Errorf("row %d text = %q, want prefix %q", i, b.Text, wantMark)
		}
		if strings.Contains(b.Text, "event.") {
			t.Errorf("row %d label not translated: %q", i, b.Text)
		}
	}
	last := kb.InlineKeyboard[len(domain.AllEvents)][0]
	if last.Text != "Done" || last.CallbackData != "p:done" {
		t.Errorf("done button = %+v", last)
	}
	// Missing entries default to enabled.
	kb = tb.alertsKeyboard(domain.LangUK, map[domain.EventType]bool{}, false, "p:", "x", "y")
	if !strings.HasPrefix(kb.InlineKeyboard[0][0].Text, markOn) {
		t.Error("missing toggle should render as on")
	}
}

func TestPickers(t *testing.T) {
	tb := newTestBot(t)
	cur := tb.currencyKeyboard(domain.LangEN, "c:")
	if len(cur.InlineKeyboard[0]) != len(domain.Currencies) || cur.InlineKeyboard[0][0].CallbackData != "c:UAH" {
		t.Errorf("currency keyboard = %+v", cur.InlineKeyboard)
	}
	lang := languageKeyboard("l:")
	if len(lang.InlineKeyboard[0]) != len(domain.Languages) || lang.InlineKeyboard[0][1].CallbackData != "l:uk" {
		t.Errorf("language keyboard = %+v", lang.InlineKeyboard)
	}
	yn := tb.yesNoKeyboard(domain.LangRU, "y", "n")
	if yn.InlineKeyboard[0][0].Text != "Да" || yn.InlineKeyboard[0][1].CallbackData != "n" {
		t.Errorf("yes/no keyboard = %+v", yn.InlineKeyboard)
	}
	proto := tb.protocolKeyboard(domain.LangEN, "pr:", tb.backRow(domain.LangEN, "back"))
	if len(proto.InlineKeyboard) != 3 || proto.InlineKeyboard[0][0].CallbackData != "pr:solarman_v5" || proto.InlineKeyboard[1][0].CallbackData != "pr:modbus_tcp" || proto.InlineKeyboard[2][0].CallbackData != "back" {
		t.Errorf("protocol keyboard = %+v", proto.InlineKeyboard)
	}
	if c := tb.cancelRow(domain.LangEN, "set:cancel"); c[0].Text != "✖️ Cancel" {
		t.Errorf("cancel row = %+v", c)
	}
}

func TestMainMenuRoundTrip(t *testing.T) {
	tb := newTestBot(t)
	for _, lang := range domain.Languages {
		menu := tb.mainMenu(lang, domain.RoleSuperuser)
		if !menu.ResizeKeyboard || !menu.IsPersistent {
			t.Errorf("%s: menu should be resized and persistent", lang)
		}
		var labels []string
		for _, r := range menu.Keyboard {
			for _, b := range r {
				labels = append(labels, b.Text)
			}
		}
		if len(labels) != len(menuEntries) {
			t.Fatalf("%s: %d labels, want %d", lang, len(labels), len(menuEntries))
		}
		for i, label := range labels {
			cmd, ok := tb.menuCommand(label)
			if !ok || cmd != menuEntries[i].cmd {
				t.Errorf("%s: menuCommand(%q) = (%q, %v), want %q", lang, label, cmd, ok, menuEntries[i].cmd)
			}
		}
	}
	if _, ok := tb.menuCommand("just some text"); ok {
		t.Error("ordinary text must not match a menu entry")
	}
	if _, ok := tb.menuCommand(""); ok {
		t.Error("empty text must not match a menu entry")
	}
	if removeKeyboard().RemoveKeyboard != true {
		t.Error("removeKeyboard should remove")
	}
}

// TestPeopleButton: the people of the home are a button away for whoever
// manages them, in the main menu and in /settings, and nobody else sees it.
func TestPeopleButton(t *testing.T) {
	tb := newTestBot(t)
	labels := func(role domain.Role) string {
		var out []string
		for _, r := range tb.mainMenu(domain.LangRU, role).Keyboard {
			for _, b := range r {
				out = append(out, b.Text)
			}
		}
		return strings.Join(out, " | ")
	}
	if got := labels(domain.RoleSuperuser); !strings.Contains(got, "👥 Люди") {
		t.Errorf("superuser menu = %s", got)
	}
	for _, role := range []domain.Role{domain.RoleAdmin, domain.RoleObserver} {
		if got := labels(role); strings.Contains(got, "👥") {
			t.Errorf("%s menu = %s", role, got)
		}
	}

	onboardWithoutInverter(t, tb)
	tb.text(t, "👥 People")
	people := tb.expectLast(t, "👥 People of the home")
	if !people.hasButton(cbUsers + "inv") {
		t.Errorf("people buttons = %v", people.inlineData())
	}
	tb.text(t, "/settings")
	settings := tb.api.last()
	if !settings.hasButton(cbUsers + "open") {
		t.Fatalf("settings buttons = %v", settings.inlineData())
	}
	// The people open as a message of their own: the settings stay.
	tb.press(t, settings.messageID, cbUsers+"open")
	got := tb.api.last()
	if got.text != people.text || got.messageID == settings.messageID {
		t.Errorf("from the settings = %q (message %d), want the people list %q in a new message", got.text, got.messageID, people.text)
	}
}
