package telegram

import (
	"context"
	"reflect"
	"strings"
	"testing"

	"github.com/go-telegram/bot/models"

	"github.com/Octanium91/home-bot-go/internal/domain"
)

// menuRows renders a reply keyboard as rows of labels.
func menuRows(kb *models.ReplyKeyboardMarkup) [][]string {
	var rows [][]string
	for _, r := range kb.Keyboard {
		var row []string
		for _, b := range r {
			row = append(row, b.Text)
		}
		rows = append(rows, row)
	}
	return rows
}

// TestMainMenuLayout: the home on the whole width first, then two per row,
// each role its own; a hint in the input field.
func TestMainMenuLayout(t *testing.T) {
	tb := newTestBot(t)
	owner := tb.mainMenu(context.Background(), 0, domain.LangRU, domain.RoleSuperuser)
	want := [][]string{{"🏠 Дом"}, {"📝 Списки", "💸 Счета"}, {"⚙️ Настройки", "❓ Помощь"}}
	if got := menuRows(owner); !reflect.DeepEqual(got, want) {
		t.Errorf("owner menu = %v", got)
	}
	if owner.InputFieldPlaceholder == "" {
		t.Error("no hint in the input field")
	}
	// A helper has the owner's menu: the people are in the settings.
	if got := menuRows(tb.mainMenu(context.Background(), 0, domain.LangRU, domain.RoleAdmin)); !reflect.DeepEqual(got, want) {
		t.Errorf("helper menu = %v", got)
	}
	viewer := tb.mainMenu(context.Background(), 0, domain.LangRU, domain.RoleObserver)
	if got := menuRows(viewer); !reflect.DeepEqual(got, [][]string{{"🏠 Дом"}, {"📝 Списки", "⚙️ Настройки"}, {"❓ Помощь"}}) {
		t.Errorf("viewer menu = %v", got)
	}
	if viewer.InputFieldPlaceholder != "Нажмите «🏠 Дом»" {
		t.Errorf("viewer hint = %q", viewer.InputFieldPlaceholder)
	}
	// A keyboard of an earlier build still works.
	for label, cmd := range map[string]string{"⚡ Состояние": cmdStatus, "💸 Pay": cmdPay, "🔢 Лічильники": cmdMeters, "ℹ️ О боте": cmdAbout,
		// The buttons the menu had before 💸 Bills, in every language.
		"💸 Record payment": cmdPay, "💸 Записати оплату": cmdPay, "💸 Записать оплату": cmdPay,
		"🔢 Readings": cmdMeters, "🔢 Показники": cmdMeters, "🔢 Показания": cmdMeters,
		"📊 Reports": cmdReport, "📊 Звіти": cmdReport, "📊 Отчёты": cmdReport,
		"👥 People": cmdUsers, "👥 Люди": cmdUsers} {
		if got, ok := tb.menuCommand(label); !ok || got != cmd {
			t.Errorf("menuCommand(%q) = %q %v", label, got, ok)
		}
	}
}

// TestHelp: the help explains the menu of the role in a few lines, no list
// of commands; About and the language are a button away.
func TestHelp(t *testing.T) {
	tb := newTestBot(t)
	onboardWithoutInverter(t, tb)
	tb.text(t, "❓ Help")
	help := tb.expectLast(t, "❓ How to use the bot")
	for _, want := range []string{"🏠 Home —", "📝 Lists —", "💸 Bills —", "⚙️ Settings —", "📷 Or just send a photo", "/cancel"} {
		if !strings.Contains(help.text, want) {
			t.Errorf("help lacks %q:\n%s", want, help.text)
		}
	}
	if strings.Contains(help.text, "/pay") || strings.Contains(help.text, "/reset") {
		t.Errorf("the help lists commands:\n%s", help.text)
	}
	if !help.hasButton(cbHelp+"about") || !help.hasButton(cbHelp+"lang") {
		t.Fatalf("help buttons = %v", help.inlineData())
	}
	tb.press(t, help.messageID, cbHelp+"about")
	tb.expectLast(t, "ℹ️ About the bot")
	tb.press(t, help.messageID, cbHelp+"lang")
	if !tb.api.last().hasButton(cbLang + "uk") {
		t.Errorf("language picker = %v", tb.api.last().inlineData())
	}
}

// TestFallback: text the bot does not understand gets one line pointing at
// the menu, with the menu; a number points at the readings.
func TestFallback(t *testing.T) {
	tb := newTestBot(t)
	onboardWithoutInverter(t, tb)
	tb.text(t, "hello there")
	m := tb.expectLast(t, "I did not get that")
	if _, ok := m.markup.(*models.ReplyKeyboardMarkup); !ok {
		t.Errorf("no menu with the answer: %T", m.markup)
	}
	tb.text(t, "12 345,6")
	if m := tb.expectLast(t, "Looks like a meter reading. Record it?"); !m.hasButton(cbMtr + "start:2026-03") {
		t.Errorf("number buttons = %v", m.inlineData())
	}
	tb.text(t, "/nonsense")
	tb.expectLast(t, "I do not know that command")
}

// TestDialogSwitch: a menu button pressed in a dialogue offers to drop it
// and go there; the dialogue ends and the section opens.
func TestDialogSwitch(t *testing.T) {
	tb := newTestBot(t)
	onboardWithoutInverter(t, tb)
	tb.text(t, "/pay")
	tb.press(t, tb.api.last().messageID, cbPay+"bill:gas")
	if tb.state(t) == "" {
		t.Fatal("no dialogue")
	}
	tb.text(t, "💸 Bills")
	busy := tb.expectLast(t, "finish the current step")
	if !busy.hasButton(cbDialog + "go:" + cmdBills) {
		t.Fatalf("busy buttons = %v", busy.inlineData())
	}
	if !strings.Contains(busy.inlineButtons()[0], "«💸 Bills»") {
		t.Errorf("button = %v", busy.inlineButtons())
	}
	tb.press(t, busy.messageID, cbDialog+"go:"+cmdBills)
	tb.expectLast(t, "💸 Bills")
	if tb.state(t) != "" {
		t.Errorf("state after the switch = %q", tb.state(t))
	}
	tb.press(t, busy.messageID, cbDialog+"go:nonsense")
	if got := tb.lastAnswer(); !strings.Contains(got, "pick one") {
		t.Errorf("unknown command = %q", got)
	}
}

// TestPublishedCommands: the "/" menu offers what people use; in the
// set-up only what works there.
func TestPublishedCommands(t *testing.T) {
	tb := newTestBot(t)
	tb.text(t, "/start")
	tb.press(t, tb.api.last().messageID, cbOnbLang+"en")
	if got := tb.api.chatCommands(tgChat); !reflect.DeepEqual(got, []string{cmdStart, cmdLanguage, cmdCancel}) {
		t.Errorf("set-up commands = %v", got)
	}
	tb2 := newTestBot(t)
	onboardWithoutInverter(t, tb2)
	want := []string{cmdStatus, cmdLists, cmdPay, cmdMeters, cmdReport, cmdSettings, cmdHelp, cmdCancel}
	if got := tb2.api.chatCommands(tgChat); !reflect.DeepEqual(got, want) {
		t.Errorf("owner commands = %v", got)
	}
	// The ones left out still answer.
	tb2.text(t, "/about")
	tb2.expectLast(t, "ℹ️ About the bot")
	tb2.text(t, "/users")
	tb2.expectLast(t, "👥 People of the home")
	tb2.text(t, "/bills")
	tb2.expectLast(t, "💸 Bills")
	// /devices is offered where the bot has the devices.
	if got := tb2.commandsFor(domain.RoleObserver); !reflect.DeepEqual(got, []string{cmdStatus, cmdLists, cmdSettings, cmdHelp, cmdCancel}) {
		t.Errorf("viewer commands = %v", got)
	}
}

// inlineButtons lists the labels of the inline keyboard.
func (m sentMessage) inlineButtons() []string {
	kb, ok := m.markup.(*models.InlineKeyboardMarkup)
	if !ok || kb == nil {
		return nil
	}
	var out []string
	for _, r := range kb.InlineKeyboard {
		for _, b := range r {
			out = append(out, b.Text)
		}
	}
	return out
}
