package telegram

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/go-telegram/bot/models"

	"github.com/Octanium91/home-bot-go/internal/domain"
	"github.com/Octanium91/home-bot-go/internal/fsm"
	"github.com/Octanium91/home-bot-go/internal/ocr"
)

// finishScanWithoutInverter waits for the onboarding scan and skips the
// inverter, which completes the wizard.
func finishScanWithoutInverter(t *testing.T, tb *testBot) {
	t.Helper()
	var result sentMessage
	waitFor(t, "scan result", func() bool {
		var ok bool
		result, ok = tb.api.find("No inverters found")
		return ok
	})
	tb.press(t, result.messageID, cbOnbDev+"none")
	if !tb.user(t).Onboarded {
		t.Fatal("the wizard did not complete")
	}
}

// buttonText returns the label of the button with data in the newest
// keyboard of the message (an EditMessageReplyMarkup or the message itself).
func (tb *testBot) buttonText(t *testing.T, msg sentMessage, data string) string {
	t.Helper()
	tb.api.mu.Lock()
	markups := append([]sentMessage(nil), tb.api.markups...)
	tb.api.mu.Unlock()
	candidates := []models.ReplyMarkup{msg.markup}
	for _, m := range markups {
		if m.messageID == msg.messageID {
			candidates = append(candidates, m.markup)
		}
	}
	for i := len(candidates) - 1; i >= 0; i-- {
		kb, ok := candidates[i].(*models.InlineKeyboardMarkup)
		if !ok || kb == nil {
			continue
		}
		for _, r := range kb.InlineKeyboard {
			for _, b := range r {
				if b.CallbackData == data {
					return b.Text
				}
			}
		}
	}
	t.Fatalf("no button %s on message %d", data, msg.messageID)
	return ""
}

// TestOnboardingOwnedHome walks the wizard for an owned home without
// meters: no rent steps (only the currency of the payments), no meter day,
// and afterwards no rent and no meters anywhere.
func TestOnboardingOwnedHome(t *testing.T) {
	tb := newTestBot(t)
	tb.text(t, "/start")
	tb.press(t, tb.api.last().messageID, cbOnbLang+"en")
	tb.text(t, "Lviv")
	tb.text(t, "Green street 5")
	ask := tb.expectLast(t, "Do you rent this home?")
	tb.press(t, ask.messageID, cbOnbRent+"no")
	if _, ok := tb.api.find("Own home: no rent"); !ok {
		t.Error("the answer is not acknowledged")
	}
	cur := tb.expectLast(t, "In which currency do you pay the utilities?")
	if tb.state(t) != string(stOnbRentCurrency) {
		t.Fatalf("state = %q", tb.state(t))
	}
	tb.press(t, cur.messageID, cbOnbCur+"EUR")
	if _, ok := tb.api.find("Currency: EUR ✅"); !ok {
		t.Error("the currency is not acknowledged")
	}

	meters := tb.expectLast(t, "Which meters does your home have?")
	if got := tb.buttonText(t, meters, cbOnbMtr+"gas"); got != "✅ 🔥 Gas" {
		t.Errorf("gas toggle = %q, want it on by default", got)
	}
	for _, m := range domain.MeterTypes {
		tb.press(t, meters.messageID, cbOnbMtr+string(m))
	}
	if got := tb.buttonText(t, meters, cbOnbMtr+"gas"); got != "⬜ 🔥 Gas" {
		t.Errorf("gas toggle after the press = %q", got)
	}
	tb.press(t, meters.messageID, cbOnbMtr+"done")

	saved, ok := tb.api.find("✅ Saved:")
	if !ok {
		t.Fatal("summary missing")
	}
	for _, want := range []string{"• No rent; payments in EUR", "• No meters: no readings are submitted", "📷 Photo recognition: 🏠 Home server", "• Reminders at 9:00"} {
		if !strings.Contains(saved.text, want) {
			t.Errorf("summary lacks %q:\n%s", want, saved.text)
		}
	}
	if strings.Contains(saved.text, "Rent ") {
		t.Errorf("an owned home has no rent line:\n%s", saved.text)
	}
	if tb.state(t) != string(stOnbDiscovery) {
		t.Fatalf("state = %q, want the scan", tb.state(t))
	}
	st, err := tb.deps.Home.Settings(context.Background(), tb.user(t).ID)
	if err != nil {
		t.Fatal(err)
	}
	if st.RentEnabled || st.RentAmount != 0 || st.RentCurrency != domain.CurrencyEUR || len(st.Meters) != 0 || st.TracksRent() {
		t.Fatalf("settings = %+v", st)
	}
	finishScanWithoutInverter(t, tb)

	tb.text(t, "/pay")
	menu := tb.expectLast(t, "What did you pay?")
	if menu.hasButton(cbPay+"rent") || !menu.hasButton(cbPay+"total") || !menu.hasButton(cbPay+"bill:gas") {
		t.Errorf("pay menu = %v", menu.inlineData())
	}
	// A stale rent button is refused.
	tb.press(t, menu.messageID, cbPay+"rent")
	if got := tb.lastAnswer(); !strings.Contains(got, "not rented") {
		t.Errorf("rent of an owned home = %q", got)
	}
	tb.text(t, "/status")
	status := tb.api.last().text
	if strings.Contains(status, "Rent") || strings.Contains(status, "Meter readings") || !strings.Contains(status, "🧾 Utilities for February") {
		t.Errorf("home status of an owned home without meters:\n%s", status)
	}
}

// TestOnboardingMeterPicks keeps the meters ticked in the wizard.
func TestOnboardingMeterPicks(t *testing.T) {
	tb := newTestBot(t)
	tb.text(t, "/start")
	tb.press(t, tb.api.last().messageID, cbOnbLang+"en")
	tb.text(t, "Kyiv")
	tb.text(t, "Main street 1")
	tb.press(t, tb.api.last().messageID, cbOnbRent+"yes")
	tb.text(t, "twelve")
	tb.expectLast(t, "valid number")
	tb.text(t, "12000")
	tb.press(t, tb.api.last().messageID, cbOnbCur+"UAH")
	tb.text(t, "5")
	tb.text(t, "3")
	meters := tb.expectLast(t, "Which meters does your home have?")
	tb.press(t, meters.messageID, cbOnbMtr+"water_hot")
	tb.press(t, meters.messageID, cbOnbMtr+"heating")
	tb.press(t, meters.messageID, cbOnbMtr+"steam")
	if got := tb.lastAnswer(); !strings.Contains(got, "pick one") {
		t.Errorf("unknown meter = %q", got)
	}
	tb.text(t, "hello")
	again := tb.expectLast(t, "Which meters does your home have?")
	if got := tb.buttonText(t, again, cbOnbMtr+"heating"); got != "⬜ 🌡 Heating" {
		t.Errorf("repeated prompt lost the picks: heating = %q", got)
	}
	tb.press(t, again.messageID, cbOnbMtr+"done")
	if _, ok := tb.api.find("🧮 Meters: ⚡ Electricity, 🔥 Gas, 💧 Cold water ✅"); !ok {
		t.Error("the picks are not acknowledged")
	}
	day := tb.expectLast(t, "meter readings")
	tb.press(t, day.messageID, cbOnbMeterLast)
	saved, _ := tb.api.find("✅ Saved:")
	for _, want := range []string{"• Rent ₴12,000, due on day 5, reminder 3 day(s) before", "• Meters: ⚡ Electricity, 🔥 Gas, 💧 Cold water; readings on day 31"} {
		if !strings.Contains(saved.text, want) {
			t.Errorf("summary lacks %q:\n%s", want, saved.text)
		}
	}
	st, _ := tb.deps.Home.Settings(context.Background(), tb.user(t).ID)
	if fmt.Sprint(st.Meters) != "[electricity gas water_cold]" || !st.RentEnabled || st.RentAmount != 1200000 {
		t.Fatalf("settings = %+v", st)
	}
	finishScanWithoutInverter(t, tb)
}

// TestPayUtilitiesTotal records the utilities as one amount for the month
// behind (they are paid for the previous month) and shows in the home status
// what was paid for it, per currency.
func TestPayUtilitiesTotal(t *testing.T) {
	tb := newTestBot(t)
	onboardWithoutInverter(t, tb)
	tb.text(t, "/status")
	if !strings.Contains(tb.api.last().text, "🧾 Utilities for February: ⏳ nothing recorded yet") {
		t.Fatalf("status before = %q", tb.api.last().text)
	}

	tb.text(t, "/pay")
	menu := tb.expectLast(t, "What did you pay?")
	if !menu.hasButton(cbPay+"rent") || !menu.hasButton(cbPay+"total") || !menu.hasButton(cbPay+"bill:electricity") {
		t.Fatalf("pay menu = %v", menu.inlineData())
	}
	if got := tb.buttonText(t, menu, cbPay+"total"); got != "🧾 All utilities as one sum" {
		t.Errorf("total button = %q", got)
	}
	tb.press(t, menu.messageID, cbPay+"total")
	tb.expectLast(t, "🧾 Utilities (one sum): the bill for February")
	if tb.state(t) != string(stBillAmount) {
		t.Fatalf("state = %q, want the amount right away", tb.state(t))
	}
	tb.text(t, "2150")
	tb.expectLast(t, "✅ Recorded: 🧾 Utilities (one sum), ₴2,150\nThe bill for February · paid Mar 10")
	pays := tb.payments(t)
	if len(pays) != 1 || pays[0].Category != string(domain.CategoryUtilities) || pays[0].Amount != 215000 ||
		pays[0].Kind != domain.PaymentUtility || pays[0].Period != period(time.February) {
		t.Fatalf("payments = %+v", pays)
	}

	// A separate bill in USD for February adds up apart; one for March
	// does not count yet.
	addBill := func(category, amount string, buttons ...string) {
		t.Helper()
		tb.text(t, "/pay")
		tb.press(t, tb.api.last().messageID, cbPay+"bill:"+category)
		prompt := tb.api.last()
		for _, b := range buttons {
			tb.press(t, prompt.messageID, b)
		}
		tb.text(t, amount)
	}
	addBill("internet", "20", cbPay+"cur:USD")
	tb.expectLast(t, "✅ Recorded: 🌐 Internet, $20\nThe bill for February · paid Mar 10")
	addBill("electricity", "100", cbPay+"per:2026-03")
	tb.expectLast(t, "The bill for March")
	tb.text(t, "/status")
	if got := tb.api.last().text; !strings.Contains(got, "🧾 Utilities for February: ✅ paid ₴2,150 + $20") {
		t.Errorf("status after the bills:\n%s", got)
	}
}

// TestRentSwitch switches the rent off and on in /settings.
func TestRentSwitch(t *testing.T) {
	tb := newTestBot(t)
	onboardWithoutInverter(t, tb)
	tb.text(t, "/settings")
	menu := tb.api.last()
	if got := tb.buttonText(t, menu, cbSet+"rent"); got != "💰 Rent: ₴12,000.50, day 5" {
		t.Errorf("rent button = %q", got)
	}
	tb.press(t, menu.messageID, cbSet+"rent")
	rent := tb.expectLast(t, "💰 Rent: ₴12,000.50")
	if got := tb.buttonText(t, rent, cbSet+"rent:toggle"); got != "✅ The home is rented" {
		t.Fatalf("toggle = %q", got)
	}
	tb.press(t, rent.messageID, cbSet+"rent:toggle")
	off := tb.expectLast(t, "No rent: the home is not rented")
	if off.hasButton(cbSet+"rent:amount") || !off.hasButton(cbSet+"rent:currency") {
		t.Errorf("rent menu without rent = %v", off.inlineData())
	}
	st, _ := tb.deps.Home.Settings(context.Background(), tb.user(t).ID)
	if st.RentEnabled || st.RentAmount != 1200050 {
		t.Fatalf("settings = %+v", st)
	}
	tb.text(t, "/status")
	if got := tb.api.last().text; strings.Contains(got, "Rent") {
		t.Errorf("status without rent:\n%s", got)
	}
	tb.text(t, "/settings")
	if got := tb.buttonText(t, tb.api.last(), cbSet+"rent"); got != "💰 Rent: none" {
		t.Errorf("rent button of an owned home = %q", got)
	}

	// Back on: the amount is known.
	tb.press(t, off.messageID, cbSet+"rent:toggle")
	tb.expectLast(t, "💰 Rent: ₴12,000.50")
	if st, _ = tb.deps.Home.Settings(context.Background(), tb.user(t).ID); !st.TracksRent() {
		t.Fatalf("settings = %+v", st)
	}

	// An owned home without an amount is asked for it, its due day and the
	// reminder, and switched on with them.
	tb.setSettings(t, func(s *domain.HomeSettings) { s.RentEnabled, s.RentAmount = false, 0 })
	tb.press(t, off.messageID, cbSet+"rent:toggle")
	tb.expectLast(t, "The home is rented: enter the monthly rent in UAH")
	tb.text(t, "0")
	tb.expectLast(t, "valid amount")
	tb.text(t, "9000")
	tb.expectLast(t, "Enter the rent due day")
	if st, _ = tb.deps.Home.Settings(context.Background(), tb.user(t).ID); st.RentEnabled {
		t.Fatal("the rent is switched on once everything is known")
	}
	tb.text(t, "7")
	tb.expectLast(t, "How many days before the due date")
	tb.text(t, "2")
	tb.expectLast(t, "💰 Rent: ₴9,000")
	st, _ = tb.deps.Home.Settings(context.Background(), tb.user(t).ID)
	if !st.RentEnabled || st.RentAmount != 900000 || st.RentDay != 7 || st.RentRemindDays != 2 || tb.state(t) != "" {
		t.Fatalf("settings after the rent was switched on = %+v (state %q)", st, tb.state(t))
	}
	// A rent of 0 is no rent.
	tb.press(t, off.messageID, cbSet+"rent:amount")
	tb.text(t, "0")
	if st, _ = tb.deps.Home.Settings(context.Background(), tb.user(t).ID); st.RentEnabled {
		t.Fatalf("a rent of 0 must switch the rent off: %+v", st)
	}
}

// TestOnboardingRentStepOwned: the rent step of the wizard can still say
// that the home is not rented, by its button or with a rent of 0.
func TestOnboardingRentStepOwned(t *testing.T) {
	for _, viaButton := range []bool{true, false} {
		tb := newTestBot(t)
		tb.text(t, "/start")
		tb.press(t, tb.api.last().messageID, cbOnbLang+"en")
		tb.text(t, "Kyiv")
		tb.text(t, "Main street 1")
		tb.press(t, tb.api.last().messageID, cbOnbRent+"yes")
		amount := tb.expectLast(t, "How much is your monthly rent")
		if !amount.hasButton(cbOnbRent + "no") {
			t.Fatalf("rent step buttons = %v", amount.inlineData())
		}
		if viaButton {
			tb.press(t, amount.messageID, cbOnbRent+"no")
		} else {
			tb.text(t, "0")
		}
		cur := tb.expectLast(t, "In which currency do you pay the utilities")
		tb.press(t, cur.messageID, cbOnbCur+"UAH")
		tb.press(t, tb.api.last().messageID, cbOnbMtr+"done")
		tb.press(t, tb.api.last().messageID, cbOnbMeterLast)
		st, err := tb.deps.Home.Settings(context.Background(), tb.user(t).ID)
		if err != nil || st.RentEnabled || st.RentAmount != 0 {
			t.Errorf("button %v: settings = %+v, %v", viaButton, st, err)
		}
	}
}

// TestUtilitiesSwitch hides the utilities line of the home status.
func TestUtilitiesSwitch(t *testing.T) {
	tb := newTestBot(t)
	onboardWithoutInverter(t, tb)
	tb.text(t, "/settings")
	tb.press(t, tb.api.last().messageID, cbSet+"more")
	more := tb.api.last()
	if got := tb.buttonText(t, more, cbSet+"utilities"); got != "✅ Utilities on «Home»" {
		t.Errorf("utilities toggle = %q", got)
	}
	tb.press(t, more.messageID, cbSet+"utilities")
	if got := tb.buttonText(t, tb.api.last(), cbSet+"utilities"); got != "⬜ Utilities on «Home»" {
		t.Errorf("utilities toggle after = %q", got)
	}
	tb.text(t, "/status")
	if got := tb.api.last().text; strings.Contains(got, "Utilities") {
		t.Errorf("status without the utilities:\n%s", got)
	}
}

// TestWizardSessionDefaults covers sessions of an earlier wizard (no rent
// question, no meters step) and the JSONB shape of the picks.
func TestWizardSessionDefaults(t *testing.T) {
	s := &fsm.Session{Data: map[string]any{}}
	if !wizardRented(s) || len(wizardMeters(s)) != len(domain.MeterTypes) {
		t.Errorf("defaults: rented %v, meters %v", wizardRented(s), wizardMeters(s))
	}
	s.Data[keyRented] = false
	s.Data[keyMeters] = []any{"gas", "electricity", "steam"}
	if wizardRented(s) || fmt.Sprint(wizardMeters(s)) != "[electricity gas]" {
		t.Errorf("stored: rented %v, meters %v", wizardRented(s), wizardMeters(s))
	}
	s.Data[keyMeters] = []any{}
	if m := wizardMeters(s); m == nil || len(m) != 0 {
		t.Errorf("no meters = %#v", m)
	}
}

// utilityBill is a bill for February that lists four services.
func utilityBill(total float64) *ocr.Extraction {
	return &ocr.Extraction{
		Kind: ocr.KindReceipt, Amount: f64(total), Currency: "UAH", Period: "2026-02", Confidence: 0.9,
		Items: []ocr.Item{
			{Name: "Електроенергія", Category: "electricity", Amount: 512.4},
			{Name: "Водопостачання", Category: "water", Amount: 230.1},
			{Name: "Газ", Category: "gas", Amount: 180},
			{Name: "Вивіз сміття", Category: "other", Amount: 120},
		},
	}
}
