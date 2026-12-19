package telegram

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"

	"github.com/Octanium91/home-bot-go/internal/domain"
	"github.com/Octanium91/home-bot-go/internal/ocr"
)

// finance_flow_test.go drives the finance dialogues end to end through the
// fake Telegram API: reminder buttons, /pay (rent and utility bill),
// /meters, the reports and the OCR photo path. The bot clock is fixed at
// 2026-03-10 12:00 UTC (newTestBot) and the wizard configures rent day 5,
// so February is overdue, March is 5 days overdue and April is due in 26 days.

// pressOn delivers a callback on a recorded message, carrying its text like
// Telegram does (so handlers that append to the button message see it).
func (tb *testBot) pressOn(t *testing.T, m sentMessage, data string) {
	t.Helper()
	tb.nextMsg++
	tb.handleUpdate(context.Background(), &models.Update{CallbackQuery: &models.CallbackQuery{
		ID:   fmt.Sprintf("cb%d", tb.nextMsg),
		From: models.User{ID: tgUser, LanguageCode: "en"},
		Data: data,
		Message: models.MaybeInaccessibleMessage{
			Type:    models.MaybeInaccessibleMessageTypeMessage,
			Message: &models.Message{ID: m.messageID, Chat: models.Chat{ID: tgChat}, Text: m.text},
		},
	}})
}

// photo delivers a photo message (two sizes; the handler must pick the larger).
func (tb *testBot) photo(t *testing.T, fileID, caption string) {
	t.Helper()
	tb.nextMsg++
	tb.handleUpdate(context.Background(), &models.Update{Message: &models.Message{
		ID:      tb.nextMsg,
		From:    &models.User{ID: tgUser, LanguageCode: "en"},
		Chat:    models.Chat{ID: tgChat},
		Caption: caption,
		Photo: []models.PhotoSize{
			{FileID: fileID + "-small", Width: 90, Height: 90},
			{FileID: fileID, Width: 800, Height: 600},
		},
	}})
}

// lastAnswer returns the most recent callback answer text.
func (tb *testBot) lastAnswer() string {
	tb.api.mu.Lock()
	defer tb.api.mu.Unlock()
	if len(tb.api.answers) == 0 {
		return ""
	}
	return tb.api.answers[len(tb.api.answers)-1]
}

// payments returns every payment of the test user ordered by id.
func (tb *testBot) payments(t *testing.T) []*domain.Payment {
	t.Helper()
	uid := tb.user(t).ID
	tb.db.mu.Lock()
	defer tb.db.mu.Unlock()
	var out []*domain.Payment
	for _, p := range tb.db.payments {
		if p.UserID == uid {
			out = append(out, copyPayment(p))
		}
	}
	return out
}

// readings returns every meter reading of the test user.
func (tb *testBot) readings(t *testing.T) []*domain.MeterReading {
	t.Helper()
	uid := tb.user(t).ID
	tb.db.mu.Lock()
	defer tb.db.mu.Unlock()
	var out []*domain.MeterReading
	for _, r := range tb.db.readings {
		if r.UserID == uid {
			out = append(out, copyReading(r))
		}
	}
	return out
}

// period is a shorthand for a 2026 month.
func period(m time.Month) domain.Period { return domain.Period{Year: 2026, Month: m} }

// --- reminders -----------------------------------------------------------------

func TestRentReminderButtons(t *testing.T) {
	tb := newTestBot(t)
	onboardWithoutInverter(t, tb)

	// A reminder as the scheduler sends it (through the Notifier).
	if err := tb.Send(context.Background(), tgChat, "Rent reminder for March", [][]domain.InlineButton{
		{{Text: "Paid", Data: domain.CBRentPaid + "2026-03"}},
		{{Text: "Another amount", Data: domain.CBRentAmount + "2026-03"}},
		{{Text: "Later", Data: domain.CBRentLater + "2026-03"}},
	}); err != nil {
		t.Fatal(err)
	}
	reminder := tb.api.last()

	// "Later" only answers when the next reminder comes and removes the
	// keyboard: the March rent was due on the 5th, so tomorrow.
	tb.pressOn(t, reminder, domain.CBRentLater+"2026-03")
	if got := tb.lastAnswer(); got != "👌 OK, I will remind you tomorrow." {
		t.Errorf("later answer = %q", got)
	}
	if len(tb.api.markups) != 1 || tb.api.markups[0].messageID != reminder.messageID {
		t.Errorf("later should drop the keyboard of the reminder: %+v", tb.api.markups)
	}
	if len(tb.payments(t)) != 0 {
		t.Fatal("later must not record a payment")
	}
	// Before the due day the next reminder comes on it.
	tb.pressOn(t, reminder, domain.CBRentLater+"2026-04")
	if got := tb.lastAnswer(); got != "👌 OK, I will remind you on Apr 5, the due day." {
		t.Errorf("later before the due day = %q", got)
	}

	// "Paid" records the configured rent with the reminder source and
	// finishes the message: text kept, the record appended, only an undo
	// left.
	tb.pressOn(t, reminder, domain.CBRentPaid+"2026-03")
	pays := tb.payments(t)
	if len(pays) != 1 || pays[0].Kind != domain.PaymentRent || pays[0].Amount != 1200050 ||
		pays[0].Source != domain.SourceReminder || pays[0].Period != period(time.March) || pays[0].Currency != domain.CurrencyUAH {
		t.Fatalf("payments = %+v", pays)
	}
	done := tb.api.last()
	undo := cbPay + "undo:" + strconv.FormatInt(pays[0].ID, 10)
	if !done.edit || done.messageID != reminder.messageID || len(done.inlineData()) != 1 || !done.hasButton(undo) {
		t.Errorf("paid should edit the reminder with an undo only: %+v", done)
	}
	if done.text != "Rent reminder for March\n\n✅ Rent for March 2026 recorded: ₴12,000.50." {
		t.Errorf("paid text = %q", done.text)
	}
	if got := tb.lastAnswer(); !strings.Contains(got, "Recorded") {
		t.Errorf("paid answer = %q", got)
	}

	// A second press is graceful: no duplicate, a toast and a finished message.
	tb.pressOn(t, reminder, domain.CBRentPaid+"2026-03")
	if len(tb.payments(t)) != 1 {
		t.Error("second press created a duplicate payment")
	}
	if got := tb.lastAnswer(); !strings.Contains(got, "already recorded") {
		t.Errorf("duplicate answer = %q", got)
	}
	tb.expectLast(t, "already recorded")

	// The undo takes the payment back: the month is due again.
	tb.press(t, reminder.messageID, undo)
	if got := tb.lastAnswer(); got != "↩️ Undone" {
		t.Errorf("undo answer = %q", got)
	}
	// The rent service keeps its own (real) clock: the date comes from the
	// payment.
	gone := tb.expectLast(t, "↩️ Removed: "+tb.shortDate(domain.LangEN, pays[0].PaidAt.In(tb.user(t).Location()))+" · Rent · ₴12,000.50")
	if gone.markup != nil || len(tb.payments(t)) != 0 {
		t.Errorf("after the undo: %+v, payments %d", gone, len(tb.payments(t)))
	}
	tb.press(t, reminder.messageID, undo)
	if got := tb.lastAnswer(); got != "That payment is gone already." {
		t.Errorf("undo again = %q", got)
	}

	// Malformed payloads are refused politely.
	tb.press(t, reminder.messageID, domain.CBRentPaid+"garbage")
	if got := tb.lastAnswer(); !strings.Contains(got, "pick one") {
		t.Errorf("garbage answer = %q", got)
	}

	// "Another amount" asks for it.
	tb.press(t, reminder.messageID, domain.CBRentAmount+"2026-03")
	if tb.state(t) != string(stBillRentAmount) {
		t.Fatalf("state = %q, want bill_rent_amount", tb.state(t))
	}
	tb.expectLast(t, "How much did you pay for the rent for March 2026? Usually ₴12,000.50.")
	tb.text(t, "11 000")
	rec := tb.expectLast(t, "✅ Rent for March 2026 recorded: ₴11,000.")
	if pays := tb.payments(t); len(pays) != 1 || pays[0].Amount != 1100000 || !rec.hasButton(cbPay+"undo:"+strconv.FormatInt(pays[0].ID, 10)) {
		t.Errorf("another amount: payments %+v, buttons %v", pays, rec.inlineData())
	}
}

func TestMeterReminderButtons(t *testing.T) {
	tb := newTestBot(t)
	onboardWithoutInverter(t, tb)

	// "Enter readings" opens the checklist of the reminder's month in a
	// message of its own: the reminder keeps its deadline.
	n := len(tb.api.all())
	tb.press(t, 1, domain.CBMeterEnter+"2026-02")
	if tb.state(t) != string(stMeterPick) {
		t.Fatalf("state = %q, want meter_input_pick", tb.state(t))
	}
	over := tb.expectLast(t, "Meter readings for February 2026")
	if over.edit || len(tb.api.all()) != n+1 {
		t.Errorf("the checklist should come as a new message: %+v", over)
	}
	if !over.hasButton(cbMtr+"pick:electricity") || !over.hasButton(cbMtr+"done") || over.hasButton(cbMtr+"cancel") {
		t.Errorf("overview buttons = %v", over.inlineData())
	}
	tb.text(t, "/cancel")
	tb.expectLast(t, "Cancelled")
	if tb.state(t) != "" {
		t.Fatalf("state after cancel = %q", tb.state(t))
	}

	// "Already submitted" without readings offers to enter them; finishing
	// that dialogue confirms the submission automatically.
	tb.press(t, 2, domain.CBMeterSubmit+"2026-04")
	offer := tb.expectLast(t, "no readings for April 2026")
	if !offer.hasButton(cbMtr+"start:2026-04:submit") || !offer.hasButton(cbMtr+"close") {
		t.Fatalf("offer buttons = %v", offer.inlineData())
	}
	tb.press(t, offer.messageID, cbMtr+"start:2026-04:submit")
	over = tb.expectLast(t, "Meter readings for April 2026")
	tb.press(t, over.messageID, cbMtr+"pick:water_cold")
	tb.expectLast(t, "✏️ 💧 Cold water · April")
	tb.text(t, "250")
	more := tb.expectLast(t, "✅ 💧 Cold water for April: 250")
	if !more.hasButton(cbMtr+"pick:water_cold") || !strings.Contains(more.text, "✅ 💧 Cold water: 250") {
		t.Errorf("checklist after the record = %q %v", more.text, more.inlineData())
	}
	tb.press(t, more.messageID, cbMtr+"done")
	done := tb.expectLast(t, "📨 Readings for April submitted. No more reminders.")
	if done.markup != nil || !strings.Contains(done.text, "💧 Cold water: 250") || !strings.Contains(done.text, "1 of 5 recorded") {
		t.Errorf("auto-submit summary = %+v", done)
	}
	if tb.state(t) != "" {
		t.Errorf("state after finish = %q", tb.state(t))
	}
	ok, _ := tb.db.repos().MeterReadings.HasSubmittedForPeriod(context.Background(), tb.user(t).ID, period(time.April))
	if !ok {
		t.Error("April readings should be marked submitted")
	}

	// A plain "Cancel" on the offer just drops its keyboard.
	tb.press(t, 3, domain.CBMeterSubmit+"2026-05")
	offer = tb.expectLast(t, "no readings for May 2026")
	before := len(tb.api.markups)
	tb.press(t, offer.messageID, cbMtr+"close")
	if len(tb.api.markups) != before+1 {
		t.Error("close should remove the keyboard")
	}
}

// --- /pay ----------------------------------------------------------------------

func TestPayRentFlow(t *testing.T) {
	tb := newTestBot(t)
	onboardWithoutInverter(t, tb)

	tb.text(t, "/pay")
	menu := tb.expectLast(t, "💸 What did you pay?\n📷 Or just send a photo of the bill.")
	// Nothing paid yet: the previous month is the upcoming (overdue) one.
	if got := tb.buttonText(t, menu, cbPay+"rent"); got != "🏠 Rent for February" {
		t.Errorf("rent button = %q", got)
	}
	tb.press(t, menu.messageID, cbPay+"rent")
	st := tb.expectLast(t, "🏠 Rent for February 2026: ₴12,000.50\n❗ Was due Feb 5: 33 days overdue.")
	// The Paid button is the bot's own payload (source "manual"), not the
	// reminder's domain.CBRentPaid.
	if !st.hasButton(cbPay+"rent:paid:2026-02") || !st.hasButton(cbPay+"rent:amount:2026-02") || !st.hasButton(cbPay+"menu") {
		t.Fatalf("status buttons = %v", st.inlineData())
	}
	if got := tb.buttonText(t, st, cbPay+"rent:paid:2026-02"); got != "✅ Paid ₴12,000.50" {
		t.Errorf("paid button = %q", got)
	}

	// Different amount: validation, then the payment with the typed amount.
	tb.press(t, st.messageID, cbPay+"rent:amount:2026-02")
	if tb.state(t) != string(stBillRentAmount) {
		t.Fatalf("state = %q, want bill_rent_amount", tb.state(t))
	}
	prompt := tb.expectLast(t, "How much did you pay for the rent for February 2026? Usually ₴12,000.50.")
	if !prompt.hasButton(cbPay + "cancel") {
		t.Errorf("prompt buttons = %v", prompt.inlineData())
	}
	tb.text(t, "abc")
	tb.expectLast(t, "valid number")
	tb.text(t, "0")
	tb.expectLast(t, "valid amount")
	if tb.state(t) != string(stBillRentAmount) {
		t.Fatalf("validation must keep the state, got %q", tb.state(t))
	}
	tb.text(t, "11 500")
	tb.expectLast(t, "✅ Rent for February 2026 recorded: ₴11,500.")
	if tb.state(t) != "" {
		t.Errorf("state after recording = %q", tb.state(t))
	}
	pays := tb.payments(t)
	if len(pays) != 1 || pays[0].Amount != 1150000 || pays[0].Source != domain.SourceManual || pays[0].Period != period(time.February) {
		t.Fatalf("payments = %+v", pays)
	}

	// Now March is upcoming; "Paid" from the status records the configured
	// rent like the reminder button does, but with the manual source.
	tb.text(t, "/pay")
	menu = tb.api.last()
	tb.press(t, menu.messageID, cbPay+"rent")
	st = tb.expectLast(t, "Rent for March 2026")
	if !strings.Contains(st.text, "5 days overdue") {
		t.Errorf("march status = %q", st.text)
	}
	tb.pressOn(t, st, cbPay+"rent:paid:2026-03")
	tb.expectLast(t, "✅ Rent for March 2026 recorded: ₴12,000.50.")
	pays = tb.payments(t)
	if len(pays) != 2 || pays[1].Amount != 1200050 || pays[1].Source != domain.SourceManual || pays[1].Period != period(time.March) {
		t.Fatalf("payments = %+v", pays)
	}
	// Pressed again, the status button is as graceful as the reminder's.
	tb.pressOn(t, st, cbPay+"rent:paid:2026-03")
	if got := tb.lastAnswer(); !strings.Contains(got, "already recorded") || len(tb.payments(t)) != 2 {
		t.Errorf("second press: answer %q, payments %d", got, len(tb.payments(t)))
	}

	// April is due in 26 days; the menu button returns to the choice.
	tb.text(t, "/pay")
	menu = tb.api.last()
	tb.press(t, menu.messageID, cbPay+"rent")
	st = tb.expectLast(t, "Rent for April 2026")
	if !strings.Contains(st.text, "⏳ Due Apr 5, in 26 days.") {
		t.Errorf("april status = %q", st.text)
	}
	tb.press(t, st.messageID, cbPay+"menu")
	tb.expectLast(t, "What did you pay?")

	// Cancel button of the amount prompt.
	tb.press(t, st.messageID, cbPay+"rent:amount:2026-04")
	tb.expectLast(t, "rent for April 2026")
	tb.press(t, tb.api.last().messageID, cbPay+"cancel")
	tb.expectLast(t, "Cancelled")
	if tb.state(t) != "" {
		t.Errorf("state after cancel = %q", tb.state(t))
	}
}

func TestUtilityBillFlow(t *testing.T) {
	tb := newTestBot(t)
	onboardWithoutInverter(t, tb)

	// The reply-keyboard label works like /pay; the utilities are a
	// screen of their own, another payment stays on the first one.
	tb.text(t, "💸 Record payment")
	first := tb.expectLast(t, "What did you pay?")
	if !first.hasButton(cbPay+"util") || !first.hasButton(cbPay+"bill:other") || first.hasButton(cbPay+"total") || first.hasButton(cbPay+"bill:gas") {
		t.Errorf("pay screen = %v", first.inlineData())
	}
	tb.press(t, first.messageID, cbPay+"util")
	menu := tb.expectLast(t, "Which utilities were paid?")
	if !menu.edit || menu.messageID != first.messageID {
		t.Errorf("the utilities replace the pay screen: %+v", menu)
	}
	for _, cat := range payCategories {
		if has := menu.hasButton(cbPay + "bill:" + string(cat)); has == (cat == domain.CategoryOther) {
			t.Errorf("utilities screen and %s: %v", cat, menu.inlineData())
		}
	}
	if !menu.hasButton(cbPay+"total") || !menu.hasButton(cbPay+"receipt") || !menu.hasButton(cbPay+"menu") || menu.hasButton(cbPay+"utility") {
		t.Errorf("utilities screen = %v", menu.inlineData())
	}
	if got := tb.buttonText(t, menu, cbPay+"bill:electricity"); got != "⚡ Electricity" {
		t.Errorf("electricity button = %q", got)
	}
	tb.press(t, menu.messageID, cbPay+"bill:bogus")
	if got := tb.lastAnswer(); !strings.Contains(got, "pick one") {
		t.Errorf("bogus category answer = %q", got)
	}

	// Utilities are paid for the month behind: February by default, March
	// a button away; the currency is the household one unless switched.
	tb.press(t, menu.messageID, cbPay+"bill:gas")
	amount := tb.expectLast(t, "🔥 Gas: the bill for February\n💰 How much did you pay, ₴? E.g. 850 or 850.50.")
	if !amount.edit || amount.messageID != menu.messageID {
		t.Errorf("the pay screen turns into the prompt: %+v", amount)
	}
	for _, d := range []string{cbPay + "cancel", cbPay + "per:2026-03", cbPay + "cur:USD", cbPay + "cur:EUR"} {
		if !amount.hasButton(d) {
			t.Errorf("amount buttons = %v, missing %s", amount.inlineData(), d)
		}
	}
	if amount.hasButton(cbPay+"per:2026-02") || amount.hasButton(cbPay+"cur:UAH") {
		t.Errorf("the current month and currency are not offered again: %v", amount.inlineData())
	}
	if got := tb.buttonText(t, amount, cbPay+"per:2026-03"); got != "📅 No, it is for March" {
		t.Errorf("month button = %q", got)
	}
	if tb.state(t) != string(stBillAmount) {
		t.Fatalf("state = %q, want bill_amount", tb.state(t))
	}
	tb.press(t, amount.messageID, cbPay+"per:2026-03")
	amount = tb.expectLast(t, "🔥 Gas: the bill for March")
	if got := tb.lastAnswer(); got != "March 2026" {
		t.Errorf("month toast = %q", got)
	}
	tb.press(t, amount.messageID, cbPay+"per:2025-01")
	if got := tb.lastAnswer(); !strings.Contains(got, "pick one") {
		t.Errorf("a far month = %q", got)
	}
	tb.text(t, "-5")
	tb.expectLast(t, "valid amount")
	tb.text(t, "abc")
	tb.expectLast(t, "valid number")
	// A thousands separator is ambiguous with the comma decimal: refused
	// instead of being recorded as 1.20.
	tb.text(t, "1,200")
	tb.expectLast(t, "valid amount")
	if tb.state(t) != string(stBillAmount) {
		t.Fatalf("ambiguous amount must keep the state, got %q", tb.state(t))
	}

	// The amount is all it takes: recorded paid today, the prompt loses its
	// buttons and the card corrects the rest.
	before := len(tb.api.markups)
	tb.text(t, "850,50")
	if tb.state(t) != "" {
		t.Errorf("state after the amount = %q", tb.state(t))
	}
	if len(tb.api.markups) != before+1 || tb.api.markups[before].messageID != menu.messageID || len(tb.api.markups[before].inlineData()) != 0 {
		t.Errorf("the answered prompt keeps its buttons: %+v", tb.api.markups[before:])
	}
	pays := tb.payments(t)
	if len(pays) != 1 {
		t.Fatalf("payments = %+v", pays)
	}
	p := pays[0]
	if p.Kind != domain.PaymentUtility || p.Category != "gas" || p.Amount != 85050 || p.Currency != domain.CurrencyUAH ||
		p.Period != period(time.March) || p.Note != "" || p.Source != domain.SourceManual || p.PaidAt.Day() != 10 {
		t.Errorf("payment = %+v", p)
	}
	id := strconv.FormatInt(p.ID, 10)
	card := tb.expectLast(t, "✅ Recorded: 🔥 Gas, ₴850.50\nThe bill for March · paid Mar 10")
	if got := strings.Join(card.inlineData(), " "); got != "pay:fix:month:"+id+" pay:fix:date:"+id+" pay:fix:note:"+id+" pay:undo:"+id+" pay:new" {
		t.Errorf("card buttons = %s", got)
	}

	// A note, typed.
	tb.press(t, card.messageID, cbPay+"fix:note:"+id)
	tb.expectLast(t, "📝 Type a note")
	if tb.state(t) != string(stBillFixNote) {
		t.Fatalf("state = %q, want bill_fix_note", tb.state(t))
	}
	tb.text(t, "Invoice 42")
	card = tb.expectLast(t, "📝 Note: Invoice 42")
	if tb.state(t) != "" || tb.payments(t)[0].Note != "Invoice 42" {
		t.Errorf("note: state %q, payment %+v", tb.state(t), tb.payments(t)[0])
	}

	// Another date: a future one is refused; one in February points at the
	// January bill, a button away.
	tb.press(t, card.messageID, cbPay+"fix:date:"+id)
	dates := tb.expectLast(t, "When did you pay?")
	for _, d := range []string{"day:" + id + ":0", "day:" + id + ":1", "day:" + id + ":2", "card:" + id} {
		if !dates.hasButton(cbPay + d) {
			t.Errorf("date buttons = %v, missing %s", dates.inlineData(), d)
		}
	}
	tb.text(t, "11.03.2026")
	tb.expectLast(t, "no later than today")
	tb.text(t, "28.2")
	card = tb.expectLast(t, "❓ Paid on Feb 28: is it the bill for January, maybe?")
	if !card.hasButton(cbPay + "mon:" + id + ":2026-01") {
		t.Errorf("hint buttons = %v", card.inlineData())
	}
	if got := tb.payments(t)[0].PaidAt; got.Month() != time.February || got.Day() != 28 {
		t.Errorf("paid at = %v", got)
	}
	tb.press(t, card.messageID, cbPay+"mon:"+id+":2026-01")
	if got := tb.lastAnswer(); got != "📅 Now for January" {
		t.Errorf("month toast = %q", got)
	}
	card = tb.expectLast(t, "The bill for January")
	if strings.Contains(card.text, "❓") || tb.payments(t)[0].Period != period(time.January) {
		t.Errorf("after the month: %q", card.text)
	}
	// "Yesterday" on the date buttons.
	tb.press(t, card.messageID, cbPay+"fix:date:"+id)
	tb.press(t, card.messageID, cbPay+"day:"+id+":1")
	if got := tb.payments(t)[0].PaidAt; got.Day() != 9 || tb.state(t) != "" {
		t.Errorf("yesterday: paid at %v, state %q", got, tb.state(t))
	}

	// Another month from the picker: the bill's month ticked, earlier ones
	// a button away.
	tb.press(t, card.messageID, cbPay+"fix:month:"+id)
	months := tb.expectLast(t, "📅 Which month is this bill for?")
	if got := tb.buttonText(t, months, cbPay+"mon:"+id+":2026-01"); got != "✅ January" {
		t.Errorf("ticked month = %q", got)
	}
	tb.press(t, card.messageID, cbPay+"fix:month:"+id+":3")
	months = tb.expectLast(t, "📅 Which month is this bill for?")
	if !months.hasButton(cbPay+"mon:"+id+":2025-10") || !months.hasButton(cbPay+"fix:month:"+id+":6") {
		t.Errorf("earlier months = %v", months.inlineData())
	}
	if got := tb.buttonText(t, months, cbPay+"mon:"+id+":2025-12"); got != "December 2025" {
		t.Errorf("a month of another year = %q", got)
	}
	tb.press(t, card.messageID, cbPay+"card:"+id)
	tb.expectLast(t, "✅ Recorded: 🔥 Gas, ₴850.50")

	// The note goes with a button.
	tb.press(t, card.messageID, cbPay+"fix:note:"+id)
	tb.press(t, card.messageID, cbPay+"nonote:"+id)
	if tb.payments(t)[0].Note != "" || tb.state(t) != "" {
		t.Errorf("no note: %+v, state %q", tb.payments(t)[0], tb.state(t))
	}

	// Undo.
	tb.press(t, card.messageID, cbPay+"undo:"+id)
	if got := tb.lastAnswer(); got != "↩️ Undone" {
		t.Errorf("undo toast = %q", got)
	}
	gone := tb.expectLast(t, "↩️ Removed: Mar 9 · 🔥 Gas · ₴850.50")
	if gone.markup != nil || len(tb.payments(t)) != 0 {
		t.Errorf("after the undo: %+v, payments %d", gone, len(tb.payments(t)))
	}
	tb.press(t, card.messageID, cbPay+"fix:month:"+id)
	if got := tb.lastAnswer(); got != "That payment is gone already." {
		t.Errorf("a button of an undone card = %q", got)
	}

	// Another payment opens the pay screen as a new message.
	n := len(tb.api.all())
	tb.press(t, card.messageID, cbPay+"new")
	if m := tb.api.last(); len(tb.api.all()) != n+1 || m.edit || !strings.Contains(m.text, "What did you pay?") {
		t.Errorf("another payment = %+v", m)
	}

	// A currency typed with the amount; a cancel in the middle.
	tb.press(t, tb.api.last().messageID, cbPay+"bill:internet")
	tb.text(t, "20$")
	tb.expectLast(t, "✅ Recorded: 🌐 Internet, $20")
	if pays := tb.payments(t); len(pays) != 1 || pays[0].Currency != domain.CurrencyUSD || pays[0].Amount != 2000 {
		t.Errorf("typed currency: %+v", pays)
	}
	tb.text(t, "/pay")
	tb.press(t, tb.api.last().messageID, cbPay+"bill:electricity")
	tb.press(t, tb.api.last().messageID, cbPay+"cancel")
	tb.expectLast(t, "Cancelled")
	if tb.state(t) != "" || len(tb.payments(t)) != 1 {
		t.Errorf("cancel: state %q payments %d", tb.state(t), len(tb.payments(t)))
	}

	// Stale dialogue buttons after the dialogue ended are reported as expired.
	tb.press(t, amount.messageID, cbPay+"per:2026-03")
	if got := tb.lastAnswer(); !strings.Contains(got, "no longer active") {
		t.Errorf("stale button answer = %q", got)
	}
}

// TestBillDuplicate: a bill like one already recorded (same utility, month
// and amount) is asked about before it is recorded again.
func TestBillDuplicate(t *testing.T) {
	tb := newTestBot(t)
	onboardWithoutInverter(t, tb)
	add := func() {
		t.Helper()
		tb.text(t, "/pay")
		tb.press(t, tb.api.last().messageID, cbPay+"bill:water")
		tb.text(t, "120")
	}
	add()
	tb.expectLast(t, "✅ Recorded: 💧 Water, ₴120")

	add()
	ask := tb.expectLast(t, "🤔 Already recorded for February: Mar 10 · 💧 Water · ₴120.\nIs this another payment?")
	if tb.state(t) != string(stBillDuplicate) || !ask.hasButton(cbPay+"dup:yes") || !ask.hasButton(cbPay+"dup:no") {
		t.Fatalf("state %q, buttons %v", tb.state(t), ask.inlineData())
	}
	tb.press(t, ask.messageID, cbPay+"dup:no")
	tb.expectLast(t, "👍 OK, not recorded.")
	if len(tb.payments(t)) != 1 || tb.state(t) != "" {
		t.Errorf("not recorded: payments %d, state %q", len(tb.payments(t)), tb.state(t))
	}

	add()
	ask = tb.expectLast(t, "Is this another payment?")
	tb.press(t, ask.messageID, cbPay+"dup:yes")
	tb.expectLast(t, "✅ Recorded: 💧 Water, ₴120")
	if len(tb.payments(t)) != 2 || tb.state(t) != "" {
		t.Errorf("recorded again: payments %d, state %q", len(tb.payments(t)), tb.state(t))
	}
	// Another amount is no duplicate.
	tb.text(t, "/pay")
	tb.press(t, tb.api.last().messageID, cbPay+"bill:water")
	tb.text(t, "121")
	tb.expectLast(t, "✅ Recorded: 💧 Water, ₴121")
}

// --- /meters -------------------------------------------------------------------

func TestMetersFlow(t *testing.T) {
	tb := newTestBot(t)
	onboardWithoutInverter(t, tb)
	ctx := context.Background()
	uid := tb.user(t).ID

	// A February reading gives the March prompt a reference value.
	if _, err := tb.deps.Meters.Record(ctx, uid, period(time.February), domain.MeterElectricity, 1000, "", ""); err != nil {
		t.Fatal(err)
	}

	tb.text(t, "🔢 Readings")
	if tb.state(t) != string(stMeterPick) {
		t.Fatalf("state = %q, want meter_input_pick", tb.state(t))
	}
	over := tb.expectLast(t, "Meter readings for March 2026\nTo submit by Mar 31\n\n▫️ ⚡ Electricity: not yet")
	if !strings.Contains(over.text, "Tap a meter to type its reading, or send its photo.") {
		t.Errorf("overview = %q", over.text)
	}
	for _, m := range domain.MeterTypes {
		if !over.hasButton(cbMtr + "pick:" + string(m)) {
			t.Errorf("missing button for %s: %v", m, over.inlineData())
		}
	}
	if got := tb.buttonText(t, over, cbMtr+"pick:electricity"); got != "⚡ Electricity" {
		t.Errorf("meter button = %q", got)
	}
	if got := tb.buttonText(t, over, cbMtr+"period:2026-02"); got != "📅 Enter for February" {
		t.Errorf("month button = %q", got)
	}
	// Plain text at the pick step says to tap a meter first.
	tb.text(t, "123")
	tb.expectLast(t, "👆 Tap a meter first, then type the number.")

	tb.press(t, over.messageID, cbMtr+"pick:electricity")
	if tb.state(t) != string(stMeterValue) {
		t.Fatalf("state = %q, want meter_input_value", tb.state(t))
	}
	prompt := tb.expectLast(t, "✏️ ⚡ Electricity · March\nType the reading")
	if !strings.Contains(prompt.text, "Previous reading (February): 1,000") {
		t.Errorf("prompt = %q", prompt.text)
	}
	if !prompt.hasButton(cbMtr+"back") || prompt.hasButton(cbMtr+"cancel") || !prompt.edit || prompt.messageID != over.messageID {
		t.Errorf("prompt = %+v", prompt)
	}
	tb.text(t, "abc")
	tb.expectLast(t, "valid meter value")
	tb.text(t, "-1")
	tb.expectLast(t, "valid meter value")
	if tb.state(t) != string(stMeterValue) {
		t.Fatalf("validation must keep the state, got %q", tb.state(t))
	}

	// Lower than the previous reading: asked first, nothing recorded yet,
	// and the prompt answered loses its buttons.
	before, marks := len(tb.readings(t)), len(tb.api.markups)
	tb.text(t, "900")
	ask := tb.expectLast(t, "⚠️ 900")
	if !strings.Contains(ask.text, "lower than the previous reading (1,000") || !ask.hasButton(cbMtr+"lowok") || !ask.hasButton(cbMtr+"retype") {
		t.Fatalf("lower question = %q %v", ask.text, ask.inlineData())
	}
	if len(tb.readings(t)) != before {
		t.Fatal("a lower value was recorded before the answer")
	}
	if m := tb.api.markups[marks:]; len(m) != 1 || m[0].messageID != over.messageID || len(m[0].inlineData()) != 0 {
		t.Errorf("the prompt keeps its buttons: %+v", m)
	}
	// "Type again" asks again in place of the question.
	tb.press(t, ask.messageID, cbMtr+"retype")
	tb.expectLast(t, "✏️ ⚡ Electricity · March")
	tb.text(t, "900")
	ask = tb.expectLast(t, "lower than the previous reading")
	tb.press(t, ask.messageID, cbMtr+"lowok")
	rec := tb.expectLast(t, "✅ ⚡ Electricity for March: 900")
	if !strings.Contains(rec.text, "Lower than the previous reading (1,000") || !strings.Contains(rec.text, "✅ ⚡ Electricity: 900") ||
		!rec.edit || rec.messageID != ask.messageID {
		t.Errorf("recorded = %+v", rec)
	}
	if tb.state(t) != string(stMeterPick) {
		t.Fatalf("state = %q, want meter_input_pick", tb.state(t))
	}

	// Re-entering the same meter shows the value on record and replaces it.
	tb.press(t, rec.messageID, cbMtr+"pick:electricity")
	tb.expectLast(t, "Recorded now: 900")
	tb.text(t, "1 120,5")
	more := tb.expectLast(t, "✅ ⚡ Electricity for March: 1,120.5")
	if !strings.Contains(more.text, "Used: +120.5") || !strings.Contains(more.text, "✅ ⚡ Electricity: 1,120.5") || more.edit {
		t.Errorf("checklist after the record = %+v", more)
	}

	// Far more than the meter uses: asked, with the decimal point put back.
	tb.press(t, more.messageID, cbMtr+"pick:electricity")
	before = len(tb.readings(t))
	tb.text(t, "1120500")
	ask = tb.expectLast(t, "⚠️ 1,120,500 kWh: are you sure?\n⚠️ That is +1,119,500 kWh since February")
	if !ask.hasButton(cbMtr+"sugg") || !ask.hasButton(cbMtr+"lowok") || len(tb.readings(t)) != before {
		t.Fatalf("doubt = %q %v", ask.text, ask.inlineData())
	}
	if got := tb.buttonText(t, ask, cbMtr+"sugg"); got != "✏️ It is 1,120.5 kWh" {
		t.Errorf("suggest = %q", got)
	}
	tb.press(t, ask.messageID, cbMtr+"sugg")
	tb.expectLast(t, "✅ ⚡ Electricity for March: 1,120.5")

	// Back from a value prompt returns to the checklist without recording.
	tb.press(t, more.messageID, cbMtr+"pick:gas")
	tb.expectLast(t, "This is the first reading of this meter.")
	tb.press(t, more.messageID, cbMtr+"back")
	tb.expectLast(t, "Meter readings for March 2026")
	if tb.state(t) != string(stMeterPick) {
		t.Fatalf("state after back = %q", tb.state(t))
	}
	tb.press(t, more.messageID, cbMtr+"pick:gas")
	tb.text(t, "77")

	// Done with meters missing: the summary says how many are in.
	tb.press(t, tb.api.last().messageID, cbMtr+"done")
	sum := tb.expectLast(t, "🔢 Readings for March 2026:")
	for _, want := range []string{"⚡ Electricity: 1,120.5", "(+120.5", "🔥 Gas: 77", "2 of 5 recorded", "does not send them anywhere"} {
		if !strings.Contains(sum.text, want) {
			t.Errorf("summary missing %q: %q", want, sum.text)
		}
	}
	if !sum.hasButton(domain.CBMeterSubmit + "2026-03") {
		t.Fatalf("summary buttons = %v", sum.inlineData())
	}
	if tb.state(t) != "" {
		t.Errorf("state after finish = %q", tb.state(t))
	}
	rs := tb.readings(t)
	if len(rs) != 5 { // Feb seed + 900 + 1120.5 + 1120.5 (the doubted one put right) + gas
		t.Fatalf("readings = %d", len(rs))
	}

	// Confirm submission from the summary.
	tb.pressOn(t, sum, domain.CBMeterSubmit+"2026-03")
	done := tb.expectLast(t, "📨 Readings for March submitted")
	if !done.edit || done.markup != nil || !strings.HasPrefix(done.text, "🔢 Readings for March 2026:") {
		t.Errorf("submitted edit = %+v", done)
	}
	if got := tb.lastAnswer(); !strings.Contains(got, "Confirmed") {
		t.Errorf("submit answer = %q", got)
	}
	if ok, _ := tb.db.repos().MeterReadings.HasSubmittedForPeriod(ctx, uid, period(time.March)); !ok {
		t.Error("March should be submitted")
	}
	if ok, _ := tb.db.repos().MeterReadings.HasSubmittedForPeriod(ctx, uid, period(time.February)); ok {
		t.Error("February must not be touched")
	}

	// Done with nothing entered ends quietly.
	tb.press(t, 999, cbMtr+"start:2026-06")
	over = tb.expectLast(t, "Meter readings for June 2026")
	tb.press(t, over.messageID, cbMtr+"done")
	tb.expectLast(t, "No readings were entered")
	if tb.state(t) != "" {
		t.Errorf("state = %q", tb.state(t))
	}

	// Once every meter of the home has a reading, the summary comes by
	// itself.
	tb.setSettings(t, func(s *domain.HomeSettings) { s.Meters = []domain.MeterType{domain.MeterGas} })
	tb.press(t, 998, cbMtr+"start:2026-04")
	tb.press(t, 998, cbMtr+"pick:gas")
	tb.text(t, "80")
	auto := tb.expectLast(t, "✅ 🔥 Gas for April: 80")
	if !strings.Contains(auto.text, "🔢 Readings for April 2026:") || !auto.hasButton(domain.CBMeterSubmit+"2026-04") || strings.Contains(auto.text, "recorded. The rest") {
		t.Errorf("the last meter = %q %v", auto.text, auto.inlineData())
	}
	if tb.state(t) != "" {
		t.Errorf("state after the last meter = %q", tb.state(t))
	}
}

// --- reports -------------------------------------------------------------------

func TestReports(t *testing.T) {
	tb := newTestBot(t)
	onboardWithoutInverter(t, tb)
	ctx := context.Background()
	user := tb.user(t)
	if _, err := tb.deps.Bills.Add(ctx, user.ID, domain.CategoryElectricity, 50000, domain.CurrencyUAH, period(time.March),
		time.Date(2026, 3, 7, 10, 0, 0, 0, time.UTC), "invoice 42", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := tb.deps.Bills.Add(ctx, user.ID, domain.CategoryGas, 30000, domain.CurrencyUAH, period(time.February),
		time.Date(2026, 2, 20, 10, 0, 0, 0, time.UTC), "", ""); err != nil {
		t.Fatal(err)
	}

	// The running month says what is due while the rent is not paid.
	tb.text(t, "/current_month")
	if got := tb.api.last().text; !strings.Contains(got, "🏠 Rent: not paid yet, ₴12,000.50 due Mar 5\n") {
		t.Errorf("current month before the rent:\n%s", got)
	}
	settings, _ := tb.deps.Home.Settings(ctx, user.ID)
	if _, err := tb.deps.Rent.MarkPaid(ctx, user, settings, period(time.March), 0, ""); err != nil {
		t.Fatal(err)
	}
	// The rent service keeps its own (real) clock: the date comes from the
	// payment.
	var paid string
	for _, p := range tb.payments(t) {
		if p.Kind == domain.PaymentRent {
			paid = tb.shortDate(domain.LangEN, p.PaidAt.In(user.Location()))
		}
	}
	tb.text(t, "/current_month")
	cur := tb.api.last()
	want := "📊 March 2026 (in progress)\n🏠 Rent: ₴12,000.50 · " + paid + "\n🧾 Utilities: ₴500\n   ⚡ Electricity: ₴500 · Mar 7 — invoice 42\n💰 Total: ₴12,500.50"
	if cur.text != want {
		t.Errorf("current month:\n%s\nwant:\n%s", cur.text, want)
	}
	// The month before, the record to fix and the ranges; nothing after the
	// current month.
	if got := strings.Join(cur.inlineData(), " "); got != "report:m:2026-02 report:del:2026-03 report:3 report:6 report:12" {
		t.Errorf("month buttons = %s", got)
	}
	if got := tb.buttonText(t, cur, cbReport+"m:2026-02"); got != "◀️ February" {
		t.Errorf("previous month button = %q", got)
	}

	tb.text(t, "/report")
	menu := tb.expectLast(t, "📊 Which month to show?")
	if got := strings.Join(menu.inlineData(), " "); got != "report:m:2026-03 report:m:2026-02 report:3 report:6 report:12 bills:menu" {
		t.Errorf("reports menu = %s", got)
	}
	if got := strings.Join(menu.inlineButtons(), " | "); got != "📅 March | 📅 February | 📈 3 months | 📈 6 months | 📈 Year | ◀️ Back" {
		t.Errorf("reports menu labels = %s", got)
	}
	tb.text(t, "/report 3")
	rep := tb.api.last()
	want = "📊 The last 3 months\n\nJanuary: ₴0\nFebruary: ₴300\nMarch (in progress): ₴12,500.50\n\n" +
		"💰 Total: ₴12,800.50\n📈 On average: ₴150 a month (the current one aside)\n\n" +
		"Of which:\n🏠 Rent: ₴12,000.50\n⚡ Electricity: ₴500\n🔥 Gas: ₴300"
	if rep.text != want {
		t.Errorf("range report:\n%s\nwant:\n%s", rep.text, want)
	}
	tb.text(t, "/report 12")
	year := tb.expectLast(t, "📊 The last 12 months")
	if got := tb.buttonText(t, year, cbReport+"m:2025-04"); got != "April 2025" {
		t.Errorf("a month of the year = %q", got)
	}
	tb.text(t, "/report 5")
	tb.expectLast(t, "must be 3, 6 or 12")
	tb.text(t, "/report x")
	tb.expectLast(t, "must be 3, 6 or 12")

	// The menu button opens the menu; the buttons edit it in place.
	tb.text(t, "📊 Reports")
	menu = tb.expectLast(t, "Which month to show?")
	tb.press(t, menu.messageID, cbReport+"m:2026-02")
	prev := tb.api.last()
	if want := "📊 February 2026\n🏠 Rent: not recorded\n🧾 Utilities: ₴300\n   🔥 Gas: ₴300 · Feb 20\n💰 Total: ₴300"; prev.text != want {
		t.Errorf("previous month:\n%s\nwant:\n%s", prev.text, want)
	}
	if !prev.hasButton(cbReport+"m:2026-01") || !prev.hasButton(cbReport+"m:2026-03") {
		t.Errorf("previous month buttons = %v", prev.inlineData())
	}
	tb.press(t, menu.messageID, cbReport+"6")
	six := tb.expectLast(t, "📊 The last 6 months")
	if !six.edit || six.messageID != menu.messageID || !six.hasButton(cbReport+"m:2025-10") {
		t.Errorf("report edit = %+v", six)
	}
	// The buttons of older messages.
	tb.press(t, menu.messageID, cbReport+"month")
	tb.expectLast(t, "📊 March 2026 (in progress)")
	tb.press(t, menu.messageID, cbReport+"prev")
	tb.expectLast(t, "📊 February 2026")
	tb.press(t, menu.messageID, cbReport+"menu")
	tb.expectLast(t, "Which month to show?")
	tb.press(t, menu.messageID, cbReport+"7")
	if got := tb.lastAnswer(); !strings.Contains(got, "3, 6 or 12") {
		t.Errorf("bad months answer = %q", got)
	}
	tb.press(t, menu.messageID, cbReport+"x")
	if got := tb.lastAnswer(); !strings.Contains(got, "pick one") {
		t.Errorf("bad arg answer = %q", got)
	}

	// An owned home has no rent line, unless a rent was paid in the period.
	tb.setSettings(t, func(s *domain.HomeSettings) { s.RentEnabled = false })
	tb.press(t, menu.messageID, cbReport+"m:2026-02")
	if got := tb.api.last().text; strings.Contains(got, "Rent") {
		t.Errorf("owned home, month without rent:\n%s", got)
	}
	tb.press(t, menu.messageID, cbReport+"m:2026-03")
	if got := tb.api.last().text; !strings.Contains(got, "🏠 Rent: ₴12,000.50 · "+paid) {
		t.Errorf("a rent paid stays in the report:\n%s", got)
	}
	tb.press(t, menu.messageID, cbReport+"3")
	if got := tb.api.last().text; !strings.Contains(got, "🏠 Rent: ₴12,000.50") {
		t.Errorf("a rent paid stays in the range:\n%s", got)
	}
	// A month ahead has nothing yet.
	tb.press(t, menu.messageID, cbReport+"m:2026-04")
	if got := tb.api.last().text; got != "📊 April 2026\nNothing recorded for this month." {
		t.Errorf("a month ahead:\n%s", got)
	}
}

// --- OCR -----------------------------------------------------------------------

// fileAPI wraps the fake API so GetFile / FileDownloadLink point at a test
// HTTP server.
type fileAPI struct {
	*fakeAPI
	link string
	size int64
}

func (f *fileAPI) GetFile(_ context.Context, p *bot.GetFileParams) (*models.File, error) {
	return &models.File{FileID: p.FileID, FilePath: "photos/1.jpg", FileSize: f.size}, nil
}

func (f *fileAPI) FileDownloadLink(*models.File) string { return f.link }

// photoBytes is the "image" served to the bot.
var photoBytes = []byte("\xff\xd8\xff\xe0 fake jpeg bytes")

// setupOCR installs readers whose Ollama answers ext / err (no Gemini).
func setupOCR(t *testing.T, tb *testBot, ext *ocr.Extraction, err error) *fakeReaders {
	t.Helper()
	return setupReaders(t, tb, ext, err, false)
}

// sendPhotoAndWait sends a photo, runs the photo worker and returns the
// card that replaced the progress message; it must contain substr.
func sendPhotoAndWait(t *testing.T, tb *testBot, fileID, caption, substr string) sentMessage {
	t.Helper()
	card := tb.photoAndRead(t, fileID, caption)
	if !strings.Contains(card.text, substr) {
		t.Fatalf("photo card = %q, want it to contain %q", card.text, substr)
	}
	return card
}

func f64(v float64) *float64 { return &v }

// TestPhotoWithoutOCR: without a reader the photo is still stored and its
// card asks for the value.
func TestPhotoWithoutOCR(t *testing.T) {
	tb := newTestBot(t)
	onboardWithoutInverter(t, tb)
	tb.Bot.api = &fileAPI{fakeAPI: tb.api, link: "http://127.0.0.1:1/photo.jpg", size: maxOCRPhotoBytes + 1}
	progress := tb.sendPhoto(t, "file-1", "")
	if progress.text != "📷 Photo saved." {
		t.Errorf("progress = %q", progress.text)
	}
	tb.readPhotos()
	card := tb.cardOf(t, progress)
	for _, want := range []string{"📷 Could not read the numbers automatically.", "💡 Shoot closer", "too large", "Which meter is in the photo?"} {
		if !strings.Contains(card.text, want) {
			t.Errorf("card lacks %q: %q", want, card.text)
		}
	}
	p := tb.lastPhoto(t)
	if p.Status != domain.PhotoManual || p.FileID != "file-1" || p.Period != period(time.March) {
		t.Errorf("photo = %+v", p)
	}
	if !card.hasButton(photoData("m", p.ID, "gas")) || card.hasButton(photoData("retry", p.ID)) {
		t.Errorf("card buttons = %v", card.inlineData())
	}
	if tb.state(t) != "" {
		t.Errorf("state = %q", tb.state(t))
	}
}

// TestDownloadErrorHidesToken makes sure a failed photo download does not
// put the download link (which embeds the bot token) into the error that
// runOCR logs.
func TestDownloadErrorHidesToken(t *testing.T) {
	tb := newTestBot(t)
	const token = "123456:ABCDEF-secret"
	tb.Bot.api = &fileAPI{fakeAPI: tb.api, link: "http://127.0.0.1:1/file/bot" + token + "/photos/1.jpg"}
	_, err := tb.downloadPhoto(context.Background(), "f1")
	if err == nil {
		t.Fatal("expected the download to fail")
	}
	msg := err.Error()
	if strings.Contains(msg, token) || strings.Contains(msg, "/file/bot") || strings.Contains(msg, "127.0.0.1:1/") {
		t.Errorf("download error leaks the download link: %q", msg)
	}
	if !strings.Contains(msg, "download file") {
		t.Errorf("download error lost its context: %q", msg)
	}
}

// TestRentPaidDoubleTapRecordsOnce delivers two presses of the same Paid
// button at once (a double tap or a client retry run in separate
// goroutines): exactly one payment may result.
func TestRentPaidDoubleTapRecordsOnce(t *testing.T) {
	tb := newTestBot(t)
	onboardWithoutInverter(t, tb)
	if err := tb.Send(context.Background(), tgChat, "Rent reminder for March", [][]domain.InlineButton{
		{{Text: "Paid", Data: domain.CBRentPaid + "2026-03"}},
	}); err != nil {
		t.Fatal(err)
	}
	reminder := tb.api.last()
	// Widen the window between the "already paid?" check and the insert so
	// that two presses that are not serialised would both pass the check.
	tb.db.mu.Lock()
	tb.db.rentCheckDelay = 50 * time.Millisecond
	tb.db.mu.Unlock()

	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			tb.handleUpdate(context.Background(), &models.Update{CallbackQuery: &models.CallbackQuery{
				ID:   fmt.Sprintf("tap%d", i),
				From: models.User{ID: tgUser, LanguageCode: "en"},
				Data: domain.CBRentPaid + "2026-03",
				Message: models.MaybeInaccessibleMessage{
					Type:    models.MaybeInaccessibleMessageTypeMessage,
					Message: &models.Message{ID: reminder.messageID, Chat: models.Chat{ID: tgChat}, Text: reminder.text},
				},
			}})
		}(i)
	}
	close(start)
	wg.Wait()

	if pays := tb.payments(t); len(pays) != 1 {
		t.Fatalf("double tap recorded %d payments: %+v", len(pays), pays)
	}
	tb.api.mu.Lock()
	answers := append([]string(nil), tb.api.answers...)
	tb.api.mu.Unlock()
	var recorded, already int
	for _, a := range answers {
		switch {
		case strings.Contains(a, "Recorded"):
			recorded++
		case strings.Contains(a, "already recorded"):
			already++
		}
	}
	if recorded != 1 || already != 1 {
		t.Errorf("answers = %q, want one recorded and one already-recorded toast", answers)
	}
}

// TestDeletePayment: a payment recorded by mistake is deleted from the
// month report, asked first; the month shows again without it.
func TestDeletePayment(t *testing.T) {
	tb := newTestBot(t)
	onboardWithoutInverter(t, tb)
	ctx := context.Background()
	user := tb.user(t)
	bill, err := tb.deps.Bills.Add(ctx, user.ID, domain.CategoryElectricity, 50000, domain.CurrencyUAH, period(time.March),
		time.Date(2026, 3, 7, 10, 0, 0, 0, time.UTC), "invoice 42", "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tb.deps.Bills.Add(ctx, user.ID, domain.CategoryGas, 30000, domain.CurrencyUAH, period(time.March),
		time.Date(2026, 3, 8, 10, 0, 0, 0, time.UTC), "", ""); err != nil {
		t.Fatal(err)
	}

	tb.text(t, "/current_month")
	month := tb.expectLast(t, "📊 March 2026")
	if got := tb.buttonText(t, month, cbReport+"del:2026-03"); got != "🗑 Delete a record" {
		t.Fatalf("fix button = %q (%v)", got, month.inlineData())
	}
	tb.press(t, month.messageID, cbReport+"del:2026-03")
	pick := tb.expectLast(t, "✏️ Which record for March to fix?")
	id := strconv.FormatInt(bill.ID, 10)
	if !pick.hasButton(cbReport+"delp:"+id+":2026-03") || !pick.hasButton(cbReport+"m:2026-03") {
		t.Fatalf("pick buttons = %v", pick.inlineData())
	}
	if got := tb.buttonText(t, pick, cbReport+"delp:"+id+":2026-03"); got != "Mar 7 · ⚡ Electricity · ₴500 — invoice 42" {
		t.Errorf("record button = %q", got)
	}
	tb.press(t, month.messageID, cbReport+"delp:"+id+":2026-03")
	ask := tb.expectLast(t, "🗑 Delete «Mar 7 · ⚡ Electricity · ₴500 — invoice 42»?\nIf the amount or the month is wrong, delete it and record it again.")
	// The safe way back first, then the deletion.
	if got := strings.Join(ask.inlineData(), " "); got != "report:del:2026-03 report:delok:"+id+":2026-03" {
		t.Fatalf("confirm buttons = %s", got)
	}
	if len(tb.payments(t)) != 2 {
		t.Fatal("asking deleted already")
	}
	tb.press(t, month.messageID, cbReport+"delok:"+id+":2026-03")
	if got := tb.lastAnswer(); got != "🗑 Deleted" {
		t.Errorf("toast = %q", got)
	}
	after := tb.expectLast(t, "📊 March 2026")
	if strings.Contains(after.text, "Electricity") || !strings.Contains(after.text, "   🔥 Gas: ₴300 · Mar 8") {
		t.Errorf("month after the deletion:\n%s", after.text)
	}
	if pays := tb.payments(t); len(pays) != 1 || pays[0].Category != "gas" {
		t.Errorf("payments = %+v", pays)
	}
	// The old confirmation pressed again: gone already.
	tb.press(t, month.messageID, cbReport+"delok:"+id+":2026-03")
	if got := tb.lastAnswer(); got != "That payment is gone already." {
		t.Errorf("second press = %q", got)
	}
	tb.press(t, month.messageID, cbReport+"del:bogus")
	if got := tb.lastAnswer(); !strings.Contains(got, "pick one") {
		t.Errorf("bad month = %q", got)
	}
}

func TestUtilityReminderButtons(t *testing.T) {
	tb := newTestBot(t)
	onboardWithoutInverter(t, tb)
	ctx := context.Background()
	if err := tb.Send(ctx, tgChat, "🧾 The utilities for February", [][]domain.InlineButton{
		{{Text: "Paid", Data: domain.CBUtilPaid + "2026-02"}},
		{{Text: "Later", Data: domain.CBUtilLater + "2026-02"}, {Text: "Skip", Data: domain.CBUtilSkip + "2026-02"}},
	}); err != nil {
		t.Fatal(err)
	}
	reminder := tb.api.last()

	tb.pressOn(t, reminder, domain.CBUtilLater+"2026-02")
	if got := tb.lastAnswer(); got != "I'll remind you in 3 days" {
		t.Errorf("later = %q", got)
	}
	tb.pressOn(t, reminder, domain.CBUtilSkip+"2026-02")
	tb.expectLast(t, "🚫 No more reminders of the utilities for February 2026.")
	home := tb.user(t)
	if skipped, _ := tb.deps.Repos.ReminderLog.WasSent(ctx, home.ID, domain.ReminderUtility, period(time.February), domain.StageSkip); !skipped {
		t.Error("not this month is not kept")
	}

	// Paid: the bill of February, the utilities chosen; paid 3 days ago.
	tb.pressOn(t, reminder, domain.CBUtilPaid+"2026-02")
	tb.expectLast(t, "the bill for February")
	if tb.state(t) != string(stBillAmount) {
		t.Fatalf("state = %q", tb.state(t))
	}
	tb.text(t, "1500")
	pays := tb.payments(t)
	if len(pays) != 1 {
		t.Fatalf("payments = %+v", pays)
	}
	id := strconv.FormatInt(pays[0].ID, 10)
	tb.press(t, tb.api.last().messageID, cbPay+"fix:date:"+id)
	dates := tb.expectLast(t, "When did you pay?")
	want := tb.now().In(home.Location()).AddDate(0, 0, -6)
	if got := tb.buttonText(t, dates, cbPay+"day:"+id+":6"); got != tb.shortDate(domain.LangEN, time.Date(want.Year(), want.Month(), want.Day(), 0, 0, 0, 0, home.Location())) {
		t.Errorf("6 days ago = %q", got)
	}
	tb.press(t, dates.messageID, cbPay+"day:"+id+":6")
	pays = tb.payments(t)
	p := pays[0]
	if p.Category != string(domain.CategoryUtilities) || p.Period != period(time.February) || p.Source != domain.SourceReminder ||
		p.Amount != 150000 || p.PaidAt.In(home.Location()).Day() != want.Day() {
		t.Errorf("payment = %+v", p)
	}
}

func TestUtilityReminderSettings(t *testing.T) {
	tb := newTestBot(t)
	onboardWithoutInverter(t, tb)
	tb.text(t, "/settings")
	tb.press(t, tb.api.last().messageID, cbSet+"money")
	more := tb.api.last()
	if got := tb.buttonText(t, more, cbSet+"util"); got != "🧾 Utilities reminder: off" {
		t.Fatalf("button = %q", got)
	}
	tb.press(t, more.messageID, cbSet+"util")
	screen := tb.expectLast(t, "🧾 Utilities reminder: off")
	if !screen.hasButton(cbSet+"util:d:31") || screen.hasButton(cbSet+"util:r:3") {
		t.Fatalf("screen = %v", screen.inlineData())
	}
	tb.press(t, screen.messageID, cbSet+"util:d:12")
	screen = tb.expectLast(t, "🧾 Utilities reminder: on the 12, then every 3 d")
	tb.press(t, screen.messageID, cbSet+"util:r:5")
	tb.expectLast(t, "every 5 d")
	tb.press(t, screen.messageID, cbSet+"util:r:4")
	if got := tb.lastAnswer(); !strings.Contains(got, "pick one") {
		t.Errorf("4 days = %q", got)
	}
	st, err := tb.deps.Home.Settings(context.Background(), tb.user(t).ID)
	if err != nil || st.UtilitiesDay != 12 || st.UtilitiesRepeatDays != 5 {
		t.Errorf("settings = %+v, %v", st, err)
	}
}
