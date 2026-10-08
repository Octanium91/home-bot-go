package telegram

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/go-telegram/bot/models"

	"github.com/Octanium91/home-bot-go/internal/domain"
)

// onboardWithoutInverter drives a fresh user through the wizard and skips
// the inverter step, leaving an onboarded, idle user.
func onboardWithoutInverter(t *testing.T, tb *testBot) {
	t.Helper()
	ask := runWizardToInverter(t, tb)
	tb.press(t, ask.messageID, cbOnbInv+"no")
	if !tb.user(t).Onboarded || tb.state(t) != "" {
		t.Fatalf("precondition: onboarded idle user, got onboarded=%v state=%q", tb.user(t).Onboarded, tb.state(t))
	}
	tb.api.reset()
}

func TestStartDuringDialogueAbandonsIt(t *testing.T) {
	tb := newTestBot(t)
	onboardWithoutInverter(t, tb)

	tb.text(t, "/settings")
	menu := tb.expectLast(t, "Settings")
	tb.press(t, menu.messageID, cbSet+"rent:amount")
	if tb.state(t) != string(stSettingsRentAmount) {
		t.Fatalf("state = %q, want settings_rent_amount", tb.state(t))
	}
	// Other commands are refused while the input dialogue runs...
	tb.text(t, "/status")
	tb.expectLast(t, "finish the current step")
	if tb.state(t) != string(stSettingsRentAmount) {
		t.Fatalf("refused command must keep the dialogue, got %q", tb.state(t))
	}
	// ...but /start abandons it and shows the menu again.
	tb.text(t, "/start")
	tb.expectLast(t, "Welcome back")
	if _, ok := tb.api.find("Welcome back"); !ok {
		t.Error("welcome back message missing")
	}
	if tb.state(t) != "" {
		t.Errorf("/start should clear the dialogue, got %q", tb.state(t))
	}
	// Plain text afterwards is not swallowed by the abandoned input: a
	// number points at the readings.
	tb.text(t, "12345")
	tb.expectLast(t, "Looks like a meter reading")
	st, _ := tb.db.repos().HomeSettings.Get(context.Background(), tb.user(t).ID)
	if st.RentAmount != 1200050 {
		t.Errorf("rent amount changed to %d after the dialogue was abandoned", st.RentAmount)
	}
}

func TestLanguageCommandDuringOnboarding(t *testing.T) {
	tb := newTestBot(t)

	// /language as the very first message: picking a language starts the
	// wizard directly at the currency, in the chosen language.
	tb.text(t, "/language")
	pick := tb.expectLast(t, "Choose your language")
	if !pick.hasButton(cbLang + "uk") {
		t.Fatalf("picker buttons = %v", pick.inlineData())
	}
	tb.press(t, pick.messageID, cbLang+"uk")
	tb.expectLast(t, "Крок 2 з 4 · Житло\n💱 У якій валюті")
	if tb.state(t) != string(stOnbRentCurrency) {
		t.Fatalf("state = %q, want onb_rent_currency", tb.state(t))
	}
	if tb.user(t).Language != domain.LangUK {
		t.Fatalf("language = %q, want uk", tb.user(t).Language)
	}

	// /language at a later step re-sends that step's prompt in the new language.
	tb.text(t, "/language")
	pick = tb.expectLast(t, "Оберіть мову")
	tb.press(t, pick.messageID, cbLang+"ru")
	tb.expectLast(t, "Шаг 2 из 4 · Жильё\n💱 В какой валюте")
	if tb.state(t) != string(stOnbRentCurrency) {
		t.Fatalf("state = %q, want onb_rent_currency", tb.state(t))
	}
	tb.press(t, tb.api.last().messageID, cbOnbCur+"UAH")
	tb.expectLast(t, "Вы снимаете это жильё?")
	if tb.state(t) != string(stOnbRentAsk) {
		t.Fatalf("state = %q, want onb_rent_ask", tb.state(t))
	}
}

func TestResetDeclinedResumesWizard(t *testing.T) {
	tb := newTestBot(t)
	tb.text(t, "/start")
	tb.press(t, tb.api.last().messageID, cbOnbLang+"en")
	tb.press(t, tb.api.last().messageID, cbOnbCur+"EUR")
	tb.expectLast(t, "Do you rent this home?")

	tb.text(t, "/reset")
	confirm := tb.expectLast(t, "Delete everything and start over")
	if tb.state(t) != string(stResetConfirm) {
		t.Fatalf("state = %q, want reset_confirm", tb.state(t))
	}
	tb.press(t, confirm.messageID, cbReset+"no")
	// The interrupted step is prompted again with the collected data intact.
	ask := tb.expectLast(t, "Do you rent this home?")
	if tb.state(t) != string(stOnbRentAsk) {
		t.Fatalf("state after declined reset = %q, want onb_rent_ask", tb.state(t))
	}
	tb.press(t, ask.messageID, cbOnbRent+"yes")
	tb.expectLast(t, "How much is the rent a month, in EUR?")

	// Confirming the reset removes the persistent reply keyboard.
	tb.text(t, "/reset")
	confirm = tb.expectLast(t, "Delete everything and start over")
	tb.press(t, confirm.messageID, cbReset+"yes")
	// Asked once more: the last step deletes.
	if sure := tb.expectLast(t, "This is the last step"); !sure.hasButton(cbReset+"sure") || !sure.hasButton(cbReset+"no") {
		t.Fatalf("second question = %v", sure.inlineData())
	}
	tb.press(t, confirm.messageID, cbReset+"sure")
	done, ok := tb.api.find("All your data has been deleted")
	if !ok {
		t.Fatal("reset confirmation missing")
	}
	if _, ok := done.markup.(*models.ReplyKeyboardRemove); !ok {
		t.Errorf("reset confirmation should remove the reply keyboard, got %T", done.markup)
	}
	tb.expectLast(t, "Choose your language")
	if tb.state(t) != string(stOnbLanguage) {
		t.Errorf("state after reset = %q", tb.state(t))
	}
}

// TestResetDeclinedByCommandsKeepsWizard covers every way of backing out of
// the /reset confirmation other than the inline "No" button: the wizard
// step stashed by /reset must come back with its collected data instead of
// the wizard restarting at the language step.
func TestResetDeclinedByCommandsKeepsWizard(t *testing.T) {
	tb := newTestBot(t)
	tb.text(t, "/start")
	tb.press(t, tb.api.last().messageID, cbOnbLang+"en")
	tb.press(t, tb.api.last().messageID, cbOnbCur+"EUR")
	tb.press(t, tb.api.last().messageID, cbOnbRent+"yes")
	tb.expectLast(t, "How much is the rent a month, in EUR?")

	expectAddressStep := func(what string) {
		t.Helper()
		m := tb.api.last()
		if !strings.Contains(m.text, "How much is the rent a month, in EUR?") {
			t.Fatalf("%s: last message = %q, want the rent prompt", what, m.text)
		}
		if tb.state(t) != string(stOnbRentAmount) {
			t.Fatalf("%s: state = %q, want onb_rent_amount", what, tb.state(t))
		}
	}

	// /cancel pauses the wizard at the stashed step; /start resumes it.
	tb.text(t, "/reset")
	tb.expectLast(t, "Delete everything and start over")
	tb.text(t, "/cancel")
	tb.expectLast(t, "The set-up is paused")
	if tb.state(t) != string(stOnbRentAmount) {
		t.Fatalf("state after /cancel = %q, want onb_rent_amount", tb.state(t))
	}
	tb.text(t, "/start")
	expectAddressStep("/start after /cancel")

	// /start on the confirmation itself.
	tb.text(t, "/reset")
	tb.text(t, "/start")
	expectAddressStep("/start")

	// Any other command reminds the user and repeats the stashed step.
	tb.text(t, "/reset")
	tb.text(t, "/help")
	expectAddressStep("/help")
	if _, ok := tb.api.find("finish the set-up first"); !ok {
		t.Error("finish-first reminder missing")
	}

	// /language plus a pick re-sends the stashed step in the new language.
	tb.text(t, "/reset")
	tb.text(t, "/language")
	pick := tb.expectLast(t, "Choose your language")
	tb.press(t, pick.messageID, cbLang+"uk")
	tb.expectLast(t, "Скільки оренда на місяць, у EUR?")
	if tb.state(t) != string(stOnbRentAmount) {
		t.Fatalf("state after /language = %q, want onb_rent_amount", tb.state(t))
	}
	tb.text(t, "/language")
	tb.press(t, tb.api.last().messageID, cbLang+"en")
	expectAddressStep("/language back to en")

	// A second /reset keeps the stash of the first; "No" resumes the step.
	tb.text(t, "/reset")
	tb.text(t, "/reset")
	confirm := tb.expectLast(t, "Delete everything and start over")
	tb.press(t, confirm.messageID, cbReset+"no")
	expectAddressStep("second /reset + No")

	// The currency collected before all of this is still there.
	tb.text(t, "900")
	tb.expectLast(t, "Rent €900. On which day")
}

// TestCallbackAnsweredWhenRegistrationFails makes sure a button press is
// answered (toast) even when the user cannot be loaded, so the client does
// not keep the button's spinner running.
func TestCallbackAnsweredWhenRegistrationFails(t *testing.T) {
	tb := newTestBot(t)
	onboardWithoutInverter(t, tb)
	tb.db.mu.Lock()
	tb.db.failUsers = errors.New("pg: connection refused")
	tb.db.mu.Unlock()

	tb.press(t, 1, domain.CBInverterStatus+"1")
	if got := tb.lastAnswer(); !strings.Contains(got, "Something went wrong") {
		t.Errorf("callback answer = %q, want the generic error toast", got)
	}
	if msgs := tb.api.all(); len(msgs) != 0 {
		t.Errorf("a failed callback is answered, not replied to: %+v", msgs)
	}
	// A text message still gets the error as a reply.
	tb.text(t, "/status")
	tb.expectLast(t, "Something went wrong")
}

func TestScanFinishingAfterCancelEditsPlaceholder(t *testing.T) {
	tb := newTestBot(t)
	tb.scanner.devices = []domain.DiscoveredDevice{sampleDevice()}
	onboardWithoutInverter(t, tb)

	tb.scanner.delay = 200 * time.Millisecond
	tb.text(t, "/rescan")
	placeholder := tb.expectLast(t, "Looking for the inverter")
	tb.text(t, "/cancel")
	tb.expectLast(t, "Cancelled")
	if tb.state(t) != "" {
		t.Fatalf("state after cancel = %q", tb.state(t))
	}

	// The late result replaces the placeholder without pick buttons and does
	// not resurrect the dialogue.
	var edited sentMessage
	waitFor(t, "placeholder edit", func() bool {
		var ok bool
		edited, ok = tb.api.find("Found 1 device")
		return ok
	})
	if !edited.edit || edited.messageID != placeholder.messageID {
		t.Errorf("late result should edit the placeholder %d, got %+v", placeholder.messageID, edited)
	}
	if edited.markup != nil {
		t.Errorf("late result must not carry pick buttons: %v", edited.inlineData())
	}
	if tb.state(t) != "" {
		t.Errorf("late result must not restart the dialogue, state = %q", tb.state(t))
	}
	if invs, _ := tb.db.repos().Inverters.ListByUser(context.Background(), tb.user(t).ID); len(invs) != 0 {
		t.Errorf("no inverter should have been added: %+v", invs)
	}
}

func TestCallShortcuts(t *testing.T) {
	tb := newTestBot(t)
	u := &domain.User{Language: domain.LangUK, ChatID: 5}
	c := tb.newCall(u, u, input{chatID: 5})
	if c.lang != domain.LangUK || c.chatID != 5 {
		t.Errorf("newCall = lang %q chat %d", c.lang, c.chatID)
	}
	if got := c.t("core.cancel"); got != "✖️ Скасувати" {
		t.Errorf("c.t = %q", got)
	}
	if got := c.n("bot.scan.found", 5); got == "bot.scan.found" {
		t.Errorf("c.n did not translate: %q", got)
	}
	// A bare call (no translator) is safe and echoes the id.
	if got := (&call{}).t("x.y"); got != "x.y" {
		t.Errorf("bare call t = %q", got)
	}
}
