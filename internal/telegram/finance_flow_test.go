package telegram

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"

	"github.com/Octanium91/home-bot-go/internal/domain"
	"github.com/Octanium91/home-bot-go/internal/ollama"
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
		{{Text: "Later", Data: domain.CBRentLater + "2026-03"}},
	}); err != nil {
		t.Fatal(err)
	}
	reminder := tb.api.last()

	// "Later" only answers and removes the keyboard.
	tb.pressOn(t, reminder, domain.CBRentLater+"2026-03")
	if got := tb.lastAnswer(); !strings.Contains(got, "remind you again") {
		t.Errorf("later answer = %q", got)
	}
	if len(tb.api.markups) != 1 || tb.api.markups[0].messageID != reminder.messageID {
		t.Errorf("later should drop the keyboard of the reminder: %+v", tb.api.markups)
	}
	if len(tb.payments(t)) != 0 {
		t.Fatal("later must not record a payment")
	}

	// "Paid" records the configured rent with the reminder source and
	// finishes the message (text kept, paid line appended, no keyboard).
	tb.pressOn(t, reminder, domain.CBRentPaid+"2026-03")
	pays := tb.payments(t)
	if len(pays) != 1 || pays[0].Kind != domain.PaymentRent || pays[0].Amount != 1200050 ||
		pays[0].Source != domain.SourceReminder || pays[0].Period != period(time.March) || pays[0].Currency != domain.CurrencyUAH {
		t.Fatalf("payments = %+v", pays)
	}
	done := tb.api.last()
	if !done.edit || done.messageID != reminder.messageID || done.markup != nil {
		t.Errorf("paid should edit the reminder without keyboard: %+v", done)
	}
	if !strings.HasPrefix(done.text, "Rent reminder for March") || !strings.Contains(done.text, "✅ Paid: rent for March 2026, 12000.50 UAH.") {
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

	// Malformed payloads are refused politely.
	tb.press(t, reminder.messageID, domain.CBRentPaid+"garbage")
	if got := tb.lastAnswer(); !strings.Contains(got, "pick one of the options") {
		t.Errorf("garbage answer = %q", got)
	}
}

func TestMeterReminderButtons(t *testing.T) {
	tb := newTestBot(t)
	onboardWithoutInverter(t, tb)

	// "Enter readings" opens the dialogue for the reminder's period.
	tb.press(t, 1, domain.CBMeterEnter+"2026-02")
	if tb.state(t) != string(stMeterPick) {
		t.Fatalf("state = %q, want meter_input_pick", tb.state(t))
	}
	over := tb.expectLast(t, "Meter readings for February 2026")
	if !over.hasButton(cbMtr+"pick:electricity") || !over.hasButton(cbMtr+"done") || !over.hasButton(cbMtr+"cancel") {
		t.Errorf("overview buttons = %v", over.inlineData())
	}
	tb.press(t, over.messageID, cbMtr+"cancel")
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
	tb.expectLast(t, "Enter the Cold water reading for April 2026")
	tb.text(t, "250")
	more := tb.expectLast(t, "Add another meter")
	if !more.hasButton(cbMtr + "pick:water_cold") {
		t.Errorf("overview after record = %v", more.inlineData())
	}
	if _, ok := tb.api.find("✅ Cold water for April 2026: 250"); !ok {
		t.Error("recorded confirmation missing")
	}
	tb.press(t, more.messageID, cbMtr+"done")
	done := tb.expectLast(t, "Readings for April 2026 were submitted")
	if done.markup != nil || !strings.Contains(done.text, "• Cold water: 250") {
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
	menu := tb.expectLast(t, "What would you like to record")
	if !menu.hasButton(cbPay+"rent") || !menu.hasButton(cbPay+"utility") {
		t.Fatalf("pay menu buttons = %v", menu.inlineData())
	}

	// Nothing paid yet: the previous month is the upcoming (overdue) one.
	tb.press(t, menu.messageID, cbPay+"rent")
	st := tb.expectLast(t, "Rent for February 2026: 12000.50 UAH")
	if !strings.Contains(st.text, "Due date: Feb 5, 2026") || !strings.Contains(st.text, "33 days overdue") {
		t.Errorf("status text = %q", st.text)
	}
	// The Paid button is the bot's own payload (source "manual"), not the
	// reminder's domain.CBRentPaid.
	if !st.hasButton(cbPay+"rent:paid:2026-02") || !st.hasButton(cbPay+"rent:amount:2026-02") || !st.hasButton(cbPay+"menu") {
		t.Fatalf("status buttons = %v", st.inlineData())
	}

	// Different amount: validation, then the payment with the typed amount.
	tb.press(t, st.messageID, cbPay+"rent:amount:2026-02")
	if tb.state(t) != string(stBillRentAmount) {
		t.Fatalf("state = %q, want bill_rent_amount", tb.state(t))
	}
	prompt := tb.expectLast(t, "amount you paid for February 2026 (configured rent: 12000.50 UAH)")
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
	tb.expectLast(t, "Rent for February 2026 recorded: 11500.00 UAH")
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
	tb.expectLast(t, "✅ Paid: rent for March 2026, 12000.50 UAH.")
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
	if !strings.Contains(st.text, "Due in 26 days") {
		t.Errorf("april status = %q", st.text)
	}
	tb.press(t, st.messageID, cbPay+"menu")
	tb.expectLast(t, "What would you like to record")

	// Cancel button of the amount prompt.
	tb.press(t, st.messageID, cbPay+"rent:amount:2026-04")
	tb.expectLast(t, "amount you paid for April 2026")
	tb.press(t, tb.api.last().messageID, cbPay+"cancel")
	tb.expectLast(t, "Cancelled")
	if tb.state(t) != "" {
		t.Errorf("state after cancel = %q", tb.state(t))
	}
}

func TestUtilityBillFlow(t *testing.T) {
	tb := newTestBot(t)
	onboardWithoutInverter(t, tb)

	// The reply-keyboard label works like /pay.
	tb.text(t, "💸 Pay")
	menu := tb.expectLast(t, "What would you like to record")
	tb.press(t, menu.messageID, cbPay+"utility")
	if tb.state(t) != string(stBillCategory) {
		t.Fatalf("state = %q, want bill_category", tb.state(t))
	}
	cat := tb.expectLast(t, "Which utility is the bill for")
	if !cat.hasButton(cbPay+"cat:electricity") || !cat.hasButton(cbPay+"cat:other") || !cat.hasButton(cbPay+"cancel") || cat.hasButton(cbPay+"keep") {
		t.Fatalf("category buttons = %v", cat.inlineData())
	}
	// Text instead of a button repeats the question.
	tb.text(t, "gas")
	tb.expectLast(t, "Which utility is the bill for")
	if got := tb.state(t); got != string(stBillCategory) {
		t.Fatalf("state = %q", got)
	}
	// Unknown category is refused.
	tb.press(t, cat.messageID, cbPay+"cat:bogus")
	if got := tb.lastAnswer(); !strings.Contains(got, "pick one") {
		t.Errorf("bogus category answer = %q", got)
	}

	tb.press(t, cat.messageID, cbPay+"cat:gas")
	if _, ok := tb.api.find("Category: Gas"); !ok {
		t.Error("category acknowledgement missing")
	}
	amount := tb.expectLast(t, "amount of the Gas bill in UAH")
	if !amount.hasButton(cbPay + "cancel") {
		t.Errorf("amount buttons = %v", amount.inlineData())
	}
	if tb.state(t) != string(stBillAmount) {
		t.Fatalf("state = %q, want bill_amount", tb.state(t))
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
	tb.text(t, "850,50")
	if _, ok := tb.api.find("Amount: 850.50 UAH"); !ok {
		t.Error("amount acknowledgement missing")
	}
	date := tb.expectLast(t, "When was 850.50 UAH paid")
	if !date.hasButton(cbPay+"date:today") || date.hasButton(cbPay+"keep") {
		t.Fatalf("date buttons = %v", date.inlineData())
	}
	if tb.state(t) != string(stBillDate) {
		t.Fatalf("state = %q, want bill_date", tb.state(t))
	}
	tb.text(t, "31.02.2026")
	tb.expectLast(t, "valid date")
	tb.text(t, "05.03.2026")
	if _, ok := tb.api.find("Date: Mar 5, 2026"); !ok {
		t.Error("date acknowledgement missing")
	}
	note := tb.expectLast(t, "Add a note")
	if !note.hasButton(cbPay + "note:skip") {
		t.Fatalf("note buttons = %v", note.inlineData())
	}
	if tb.state(t) != string(stBillNote) {
		t.Fatalf("state = %q, want bill_note", tb.state(t))
	}
	tb.text(t, "Invoice 42")
	saved := tb.expectLast(t, "Bill saved: Gas, 850.50 UAH, paid on Mar 5, 2026 (period: March 2026)")
	if !strings.Contains(saved.text, "Note: Invoice 42") {
		t.Errorf("saved text = %q", saved.text)
	}
	if tb.state(t) != "" {
		t.Errorf("state after save = %q", tb.state(t))
	}
	pays := tb.payments(t)
	if len(pays) != 1 {
		t.Fatalf("payments = %+v", pays)
	}
	p := pays[0]
	if p.Kind != domain.PaymentUtility || p.Category != "gas" || p.Amount != 85050 || p.Currency != domain.CurrencyUAH ||
		p.Period != period(time.March) || p.Note != "Invoice 42" || p.Source != domain.SourceManual || p.PaidAt.Day() != 5 {
		t.Errorf("payment = %+v", p)
	}

	// Today button and Skip; then a cancel in the middle.
	tb.text(t, "/pay")
	tb.press(t, tb.api.last().messageID, cbPay+"utility")
	tb.press(t, tb.api.last().messageID, cbPay+"cat:electricity")
	tb.text(t, "120")
	date = tb.expectLast(t, "When was 120.00 UAH paid")
	tb.press(t, date.messageID, cbPay+"date:today")
	if _, ok := tb.api.find("Date: Mar 10, 2026"); !ok {
		t.Error("today acknowledgement missing")
	}
	tb.press(t, tb.api.last().messageID, cbPay+"note:skip")
	saved = tb.expectLast(t, "Bill saved: Electricity, 120.00 UAH, paid on Mar 10, 2026")
	if strings.Contains(saved.text, "Note:") {
		t.Errorf("skipped note must not be shown: %q", saved.text)
	}
	if len(tb.payments(t)) != 2 {
		t.Fatalf("payments = %+v", tb.payments(t))
	}

	tb.text(t, "/pay")
	tb.press(t, tb.api.last().messageID, cbPay+"utility")
	tb.press(t, tb.api.last().messageID, cbPay+"cancel")
	tb.expectLast(t, "Cancelled")
	if tb.state(t) != "" || len(tb.payments(t)) != 2 {
		t.Errorf("cancel: state %q payments %d", tb.state(t), len(tb.payments(t)))
	}

	// Stale dialogue buttons after the dialogue ended are reported as expired.
	tb.press(t, cat.messageID, cbPay+"cat:gas")
	if got := tb.lastAnswer(); !strings.Contains(got, "no longer active") {
		t.Errorf("stale button answer = %q", got)
	}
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

	tb.text(t, "🔢 Meters")
	if tb.state(t) != string(stMeterPick) {
		t.Fatalf("state = %q, want meter_input_pick", tb.state(t))
	}
	over := tb.expectLast(t, "Meter readings for March 2026")
	if !strings.Contains(over.text, "Electricity: not entered") || !strings.Contains(over.text, "Pick a meter") {
		t.Errorf("overview = %q", over.text)
	}
	for _, m := range domain.MeterTypes {
		if !over.hasButton(cbMtr + "pick:" + string(m)) {
			t.Errorf("missing button for %s: %v", m, over.inlineData())
		}
	}
	// Plain text at the pick step repeats the overview.
	tb.text(t, "123")
	tb.expectLast(t, "Meter readings for March 2026")

	tb.press(t, over.messageID, cbMtr+"pick:electricity")
	if tb.state(t) != string(stMeterValue) {
		t.Fatalf("state = %q, want meter_input_value", tb.state(t))
	}
	prompt := tb.expectLast(t, "Enter the Electricity reading for March 2026")
	if !strings.Contains(prompt.text, "Previous reading: 1000 (February 2026)") {
		t.Errorf("prompt = %q", prompt.text)
	}
	if !prompt.hasButton(cbMtr+"back") || !prompt.hasButton(cbMtr+"cancel") || prompt.hasButton(cbMtr+"keep") {
		t.Errorf("prompt buttons = %v", prompt.inlineData())
	}
	tb.text(t, "abc")
	tb.expectLast(t, "valid meter value")
	tb.text(t, "-1")
	tb.expectLast(t, "valid meter value")
	if tb.state(t) != string(stMeterValue) {
		t.Fatalf("validation must keep the state, got %q", tb.state(t))
	}

	// Lower than the previous reading: warned but stored.
	tb.text(t, "900")
	rec, ok := tb.api.find("✅ Electricity for March 2026: 900")
	if !ok || !strings.Contains(rec.text, "lower than the previous reading (1000)") {
		t.Errorf("lower-value confirmation = %+v", rec)
	}
	more := tb.expectLast(t, "Add another meter")
	if !strings.Contains(more.text, "✅ Electricity: 900") {
		t.Errorf("overview after record = %q", more.text)
	}
	if tb.state(t) != string(stMeterPick) {
		t.Fatalf("state = %q, want meter_input_pick", tb.state(t))
	}

	// Re-entering the same meter replaces the value in the overview.
	tb.press(t, more.messageID, cbMtr+"pick:electricity")
	tb.text(t, "1 120,5")
	if rec, ok := tb.api.find("✅ Electricity for March 2026: 1120.5"); !ok || !strings.Contains(rec.text, "Consumption since the previous reading: +120.5") {
		t.Errorf("consumption confirmation = %+v", rec)
	}
	more = tb.expectLast(t, "Add another meter")
	if !strings.Contains(more.text, "✅ Electricity: 1120.5") {
		t.Errorf("overview = %q", more.text)
	}

	// Back from a value prompt returns to the overview without recording.
	tb.press(t, more.messageID, cbMtr+"pick:gas")
	tb.expectLast(t, "No previous reading on record")
	tb.press(t, tb.api.last().messageID, cbMtr+"back")
	tb.expectLast(t, "Meter readings for March 2026")
	if tb.state(t) != string(stMeterPick) {
		t.Fatalf("state after back = %q", tb.state(t))
	}
	tb.press(t, tb.api.last().messageID, cbMtr+"pick:gas")
	tb.text(t, "77")

	// Finish: summary with the submit button, dialogue over.
	tb.press(t, tb.api.last().messageID, cbMtr+"done")
	sum := tb.expectLast(t, "Readings for March 2026:")
	for _, want := range []string{"• Electricity: 1120.5 (+120.5)", "• Gas: 77", "confirm it below"} {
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
	if len(rs) != 4 { // Feb seed + 900 + 1120.5 + gas
		t.Fatalf("readings = %d", len(rs))
	}

	// Confirm submission from the summary.
	tb.pressOn(t, sum, domain.CBMeterSubmit+"2026-03")
	done := tb.expectLast(t, "Readings for March 2026 were submitted to the provider")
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

	// Finish with nothing entered ends quietly.
	tb.text(t, "/meters")
	tb.press(t, tb.api.last().messageID, cbMtr+"cancel")
	tb.press(t, 999, cbMtr+"start:2026-06")
	over = tb.expectLast(t, "Meter readings for June 2026")
	tb.press(t, over.messageID, cbMtr+"done")
	tb.expectLast(t, "No readings were entered")
	if tb.state(t) != "" {
		t.Errorf("state = %q", tb.state(t))
	}
}

// --- reports -------------------------------------------------------------------

func TestReports(t *testing.T) {
	tb := newTestBot(t)
	onboardWithoutInverter(t, tb)
	ctx := context.Background()
	user := tb.user(t)
	settings, _ := tb.deps.Home.Settings(ctx, user.ID)
	if _, err := tb.deps.Rent.MarkPaid(ctx, user, settings, period(time.March), 0, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := tb.deps.Bills.Add(ctx, user.ID, domain.CategoryElectricity, 50000, domain.CurrencyUAH, period(time.March),
		time.Date(2026, 3, 7, 10, 0, 0, 0, time.UTC), "invoice 42", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := tb.deps.Bills.Add(ctx, user.ID, domain.CategoryGas, 30000, domain.CurrencyUAH, period(time.February),
		time.Date(2026, 2, 20, 10, 0, 0, 0, time.UTC), "", ""); err != nil {
		t.Fatal(err)
	}

	tb.text(t, "/current_month")
	cur := tb.api.last()
	for _, want := range []string{
		"📊 Expenses for March 2026", "🏠 Rent: 12000.50 UAH", "• Electricity: 500.00 UAH",
		"💰 Total: 12500.50 UAH", "🧾 Payments:", "Mar 7, 2026 · Electricity · 500.00 UAH — invoice 42", "· Rent · 12000.50 UAH",
	} {
		if !strings.Contains(cur.text, want) {
			t.Errorf("current month missing %q:\n%s", want, cur.text)
		}
	}
	if strings.Contains(cur.text, "Gas") {
		t.Errorf("February bill leaked into the current month:\n%s", cur.text)
	}

	tb.text(t, "/report")
	rep := tb.api.last()
	for _, want := range []string{
		"Report for the last 3 months (January 2026 – March 2026)",
		"January 2026: 0.00 UAH", "February 2026: 300.00 UAH", "March 2026: 12500.50 UAH",
		"💰 Total: 12800.50 UAH", "📈 Monthly average: 4266.83 UAH",
		"By category:", "🏠 Rent: 12000.50 UAH", "• Electricity: 500.00 UAH", "• Gas: 300.00 UAH",
	} {
		if !strings.Contains(rep.text, want) {
			t.Errorf("report missing %q:\n%s", want, rep.text)
		}
	}
	tb.text(t, "/report 12")
	tb.expectLast(t, "Report for the last 12 months (April 2025 – March 2026)")
	tb.text(t, "/report 5")
	tb.expectLast(t, "must be 3, 6 or 12")
	tb.text(t, "/report x")
	tb.expectLast(t, "must be 3, 6 or 12")

	// The menu button opens the inline menu; the buttons edit it in place.
	tb.text(t, "📊 Reports")
	menu := tb.expectLast(t, "Which report")
	for _, d := range []string{cbReport + "month", cbReport + "3", cbReport + "6", cbReport + "12"} {
		if !menu.hasButton(d) {
			t.Errorf("reports menu missing %q: %v", d, menu.inlineData())
		}
	}
	tb.press(t, menu.messageID, cbReport+"6")
	six := tb.expectLast(t, "Report for the last 6 months (October 2025 – March 2026)")
	if !six.edit || six.messageID != menu.messageID || !six.hasButton(cbReport+"month") {
		t.Errorf("report edit = %+v", six)
	}
	tb.press(t, menu.messageID, cbReport+"month")
	tb.expectLast(t, "Expenses for March 2026")
	tb.press(t, menu.messageID, cbReport+"7")
	if got := tb.lastAnswer(); !strings.Contains(got, "3, 6 or 12") {
		t.Errorf("bad months answer = %q", got)
	}
	tb.press(t, menu.messageID, cbReport+"x")
	if got := tb.lastAnswer(); !strings.Contains(got, "pick one") {
		t.Errorf("bad arg answer = %q", got)
	}
}

// --- OCR -----------------------------------------------------------------------

// fakeOCR implements the OCR interface with a canned result.
type fakeOCR struct {
	enabled bool
	ext     *ollama.Extraction
	err     error
	mu      sync.Mutex
	got     []byte
}

func (f *fakeOCR) Enabled() bool { return f.enabled }

func (f *fakeOCR) Extract(_ context.Context, image []byte) (*ollama.Extraction, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.got = append([]byte(nil), image...)
	return f.ext, f.err
}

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

// setupOCR wires a fake OCR and a download server into an onboarded bot.
func setupOCR(t *testing.T, tb *testBot, ext *ollama.Extraction, err error) *fakeOCR {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, "/photo.jpg") {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write(photoBytes)
	}))
	t.Cleanup(srv.Close)
	tb.Bot.api = &fileAPI{fakeAPI: tb.api, link: srv.URL + "/photo.jpg"}
	ocr := &fakeOCR{enabled: true, ext: ext, err: err}
	tb.Bot.deps.OCR = ocr
	return ocr
}

// sendPhotoAndWait sends a photo and waits for the placeholder to be edited
// into a message containing substr.
func sendPhotoAndWait(t *testing.T, tb *testBot, fileID, caption, substr string) sentMessage {
	t.Helper()
	tb.photo(t, fileID, caption)
	placeholder := tb.expectLast(t, "Reading the photo")
	var result sentMessage
	// Earlier results may contain the same text, so the wait is keyed on the
	// placeholder id of this photo.
	waitFor(t, "OCR result "+substr, func() bool {
		for _, m := range tb.api.all() {
			if m.edit && m.messageID == placeholder.messageID && strings.Contains(m.text, substr) {
				result = m
				return true
			}
		}
		return false
	})
	return result
}

func f64(v float64) *float64 { return &v }

func TestPhotoWithoutOCR(t *testing.T) {
	tb := newTestBot(t)
	onboardWithoutInverter(t, tb)
	tb.photo(t, "file-1", "")
	tb.expectLast(t, "Photo recognition is not enabled")
	tb.Bot.deps.OCR = &fakeOCR{enabled: false}
	tb.photo(t, "file-1", "")
	tb.expectLast(t, "Photo recognition is not enabled")
	if tb.state(t) != "" {
		t.Errorf("state = %q", tb.state(t))
	}
}

func TestPhotoReceiptSave(t *testing.T) {
	tb := newTestBot(t)
	onboardWithoutInverter(t, tb)
	ocr := setupOCR(t, tb, &ollama.Extraction{
		Kind: ollama.KindReceipt, Amount: f64(850.5), Currency: "UAH", Date: "2026-03-05", Category: "electricity", Confidence: 0.9,
	}, nil)

	res := sendPhotoAndWait(t, tb, "file-42", "March bill", "Receipt recognised")
	for _, want := range []string{"Amount: 850.50 UAH", "Category: Electricity", "Date: Mar 5, 2026", "Save it as a utility bill?"} {
		if !strings.Contains(res.text, want) {
			t.Errorf("result missing %q: %q", want, res.text)
		}
	}
	if strings.Contains(res.text, "not sure") {
		t.Errorf("confident result must not warn: %q", res.text)
	}
	if !res.hasButton(cbOCR+"save") || !res.hasButton(cbOCR+"edit") || !res.hasButton(cbOCR+"cancel") {
		t.Fatalf("result buttons = %v", res.inlineData())
	}
	waitFor(t, "ocr_confirm state", func() bool { return tb.state(t) == string(stOCRConfirm) })
	ocr.mu.Lock()
	got := string(ocr.got)
	ocr.mu.Unlock()
	if got != string(photoBytes) {
		t.Errorf("OCR received %q, want the served bytes", got)
	}

	// Text while the confirmation is pending moves the buttons to a hint:
	// the result message loses its keyboard and its buttons are refused, so
	// exactly one message carries a live Save.
	markups := len(tb.api.markups)
	tb.text(t, "hello")
	hint := tb.expectLast(t, "choose what to do with the recognised values")
	if !hint.hasButton(cbOCR + "save") {
		t.Errorf("hint buttons = %v", hint.inlineData())
	}
	if len(tb.api.markups) != markups+1 || tb.api.markups[markups].messageID != res.messageID {
		t.Errorf("hint should drop the keyboard of the result %d: %+v", res.messageID, tb.api.markups[markups:])
	}
	tb.press(t, res.messageID, cbOCR+"save")
	if got := tb.lastAnswer(); !strings.Contains(got, "no longer active") || len(tb.payments(t)) != 0 {
		t.Errorf("stale result button: answer %q, payments %d", got, len(tb.payments(t)))
	}

	tb.press(t, hint.messageID, cbOCR+"save")
	saved := tb.expectLast(t, "Bill saved: Electricity, 850.50 UAH, paid on Mar 5, 2026 (period: March 2026)")
	if !strings.Contains(saved.text, "Note: March bill") {
		t.Errorf("caption should become the note: %q", saved.text)
	}
	if tb.state(t) != "" {
		t.Errorf("state after save = %q", tb.state(t))
	}
	pays := tb.payments(t)
	if len(pays) != 1 || pays[0].Source != domain.SourceOCR || pays[0].Amount != 85050 || pays[0].Category != "electricity" || pays[0].Note != "March bill" {
		t.Fatalf("payments = %+v", pays)
	}
	// The buttons are dead afterwards.
	tb.press(t, hint.messageID, cbOCR+"save")
	if got := tb.lastAnswer(); !strings.Contains(got, "no longer active") {
		t.Errorf("stale save answer = %q", got)
	}
	if len(tb.payments(t)) != 1 {
		t.Error("stale save must not record again")
	}
}

// TestPhotoStaleButtonsRejected reproduces the stale-button scenario: the
// first result is cancelled, a second photo is recognised, and Save on the
// first message must neither store the second extraction nor edit the first
// message into its confirmation.
func TestPhotoStaleButtonsRejected(t *testing.T) {
	tb := newTestBot(t)
	onboardWithoutInverter(t, tb)
	ocr := setupOCR(t, tb, &ollama.Extraction{Kind: ollama.KindReceipt, Amount: f64(10), Currency: "UAH", Category: "gas", Date: "2026-03-05"}, nil)

	first := sendPhotoAndWait(t, tb, "file-a", "", "Amount: 10.00 UAH")
	waitFor(t, "ocr_confirm state", func() bool { return tb.state(t) == string(stOCRConfirm) })

	// /cancel drops the dialogue together with the keyboard of the result.
	markups := len(tb.api.markups)
	tb.text(t, "/cancel")
	tb.expectLast(t, "Cancelled")
	if tb.state(t) != "" {
		t.Fatalf("state after cancel = %q", tb.state(t))
	}
	if len(tb.api.markups) != markups+1 || tb.api.markups[markups].messageID != first.messageID {
		t.Errorf("cancel should remove the keyboard of result %d: %+v", first.messageID, tb.api.markups[markups:])
	}

	ocr.mu.Lock()
	ocr.ext = &ollama.Extraction{Kind: ollama.KindReceipt, Amount: f64(20), Currency: "UAH", Category: "electricity", Date: "2026-03-06"}
	ocr.mu.Unlock()
	second := sendPhotoAndWait(t, tb, "file-b", "", "Amount: 20.00 UAH")
	waitFor(t, "ocr_confirm state", func() bool { return tb.state(t) == string(stOCRConfirm) })

	// Save on the cancelled result is refused and does not touch the second.
	tb.press(t, first.messageID, cbOCR+"save")
	if got := tb.lastAnswer(); !strings.Contains(got, "no longer active") {
		t.Errorf("stale save answer = %q", got)
	}
	if len(tb.payments(t)) != 0 || tb.state(t) != string(stOCRConfirm) {
		t.Fatalf("stale save: payments %d, state %q", len(tb.payments(t)), tb.state(t))
	}
	if last := tb.api.last(); last.edit && last.messageID == first.messageID && strings.Contains(last.text, "Bill saved") {
		t.Errorf("stale save edited the first message: %q", last.text)
	}

	// Save on the live result records the second extraction.
	tb.press(t, second.messageID, cbOCR+"save")
	tb.expectLast(t, "Bill saved: Electricity, 20.00 UAH, paid on Mar 6, 2026")
	pays := tb.payments(t)
	if len(pays) != 1 || pays[0].Amount != 2000 || pays[0].Category != "electricity" {
		t.Fatalf("payments = %+v", pays)
	}
}

// TestPhotoReceiptForeignCurrency covers a receipt recognised in a currency
// other than the household one: it cannot be saved as it is (reports sum a
// single currency), Edit asks for the amount in the household currency and
// the recognised amount is not offered as a "Keep" value in the wrong unit.
func TestPhotoReceiptForeignCurrency(t *testing.T) {
	tb := newTestBot(t)
	onboardWithoutInverter(t, tb)
	ctx := context.Background()
	settings, err := tb.deps.Home.Settings(ctx, tb.user(t).ID)
	if err != nil {
		t.Fatal(err)
	}
	settings.RentCurrency = domain.CurrencyUSD
	if err := tb.deps.Home.SaveSettings(ctx, settings); err != nil {
		t.Fatal(err)
	}
	setupOCR(t, tb, &ollama.Extraction{
		Kind: ollama.KindReceipt, Amount: f64(850.5), Currency: "UAH", Date: "2026-03-05", Category: "electricity", Confidence: 0.9,
	}, nil)

	res := sendPhotoAndWait(t, tb, "file-usd", "", "Receipt recognised")
	if !strings.Contains(res.text, "Amount: 850.50 UAH") || !strings.Contains(res.text, "household currency is USD") {
		t.Errorf("result = %q", res.text)
	}
	if res.hasButton(cbOCR+"save") || !res.hasButton(cbOCR+"edit") || !res.hasButton(cbOCR+"cancel") {
		t.Fatalf("foreign-currency result must offer Edit / Cancel only: %v", res.inlineData())
	}
	waitFor(t, "ocr_confirm state", func() bool { return tb.state(t) == string(stOCRConfirm) })

	// A forged Save does not store 850.50 UAH as USD: it goes through Edit.
	tb.press(t, res.messageID, cbOCR+"save")
	if tb.state(t) != string(stBillCategory) || len(tb.payments(t)) != 0 {
		t.Fatalf("forged save: state %q, payments %d", tb.state(t), len(tb.payments(t)))
	}
	cat := tb.expectLast(t, "Which utility is the bill for")
	tb.press(t, cat.messageID, cbPay+"keep")
	amount := tb.expectLast(t, "amount of the Electricity bill in USD")
	if amount.hasButton(cbPay + "keep") {
		t.Errorf("the UAH amount must not be offered as a USD value: %v", amount.inlineData())
	}
	tb.text(t, "22.5")
	date := tb.expectLast(t, "When was 22.50 USD paid")
	if !date.hasButton(cbPay + "keep") {
		t.Fatalf("date prompt should still offer the recognised date: %v", date.inlineData())
	}
	tb.press(t, date.messageID, cbPay+"keep")
	tb.press(t, tb.api.last().messageID, cbPay+"note:skip")
	tb.expectLast(t, "Bill saved: Electricity, 22.50 USD, paid on Mar 5, 2026")
	pays := tb.payments(t)
	if len(pays) != 1 || pays[0].Currency != domain.CurrencyUSD || pays[0].Amount != 2250 || pays[0].Source != domain.SourceOCR {
		t.Fatalf("payments = %+v", pays)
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

func TestPhotoReceiptEdit(t *testing.T) {
	tb := newTestBot(t)
	onboardWithoutInverter(t, tb)
	// Unknown currency and category fall back to the household currency / "other".
	setupOCR(t, tb, &ollama.Extraction{
		Kind: ollama.KindReceipt, Amount: f64(99), Currency: "XXX", Date: "2026-03-05", Category: "weird", Confidence: 0.3,
	}, nil)

	res := sendPhotoAndWait(t, tb, "file-7", "", "Receipt recognised")
	if !strings.Contains(res.text, "Amount: 99.00 UAH") || !strings.Contains(res.text, "Category: Other") || !strings.Contains(res.text, "not sure") {
		t.Errorf("result = %q", res.text)
	}
	waitFor(t, "ocr_confirm state", func() bool { return tb.state(t) == string(stOCRConfirm) })

	tb.press(t, res.messageID, cbOCR+"edit")
	if tb.state(t) != string(stBillCategory) {
		t.Fatalf("state = %q, want bill_category", tb.state(t))
	}
	cat := tb.expectLast(t, "Which utility is the bill for")
	if !cat.hasButton(cbPay + "keep") {
		t.Fatalf("category prompt should offer Keep: %v", cat.inlineData())
	}
	tb.press(t, cat.messageID, cbPay+"keep")
	amount := tb.expectLast(t, "amount of the Other bill in UAH")
	keep := false
	for _, r := range amount.markup.(*models.InlineKeyboardMarkup).InlineKeyboard {
		for _, b := range r {
			if b.CallbackData == cbPay+"keep" && strings.Contains(b.Text, "99.00 UAH") {
				keep = true
			}
		}
	}
	if !keep {
		t.Fatalf("amount prompt should offer Keep 99.00 UAH: %v", amount.inlineData())
	}
	tb.text(t, "120")
	date := tb.expectLast(t, "When was 120.00 UAH paid")
	if !date.hasButton(cbPay + "keep") {
		t.Fatalf("date prompt should offer Keep: %v", date.inlineData())
	}
	tb.press(t, date.messageID, cbPay+"keep")
	if _, ok := tb.api.find("Date: Mar 5, 2026"); !ok {
		t.Error("kept date acknowledgement missing")
	}
	tb.press(t, tb.api.last().messageID, cbPay+"note:skip")
	tb.expectLast(t, "Bill saved: Other, 120.00 UAH, paid on Mar 5, 2026")
	pays := tb.payments(t)
	if len(pays) != 1 || pays[0].Source != domain.SourceOCR || pays[0].Amount != 12000 || pays[0].Category != "other" || pays[0].PaidAt.Day() != 5 {
		t.Fatalf("payments = %+v", pays)
	}
}

func TestPhotoMeterSaveAndEdit(t *testing.T) {
	tb := newTestBot(t)
	onboardWithoutInverter(t, tb)
	ocr := setupOCR(t, tb, &ollama.Extraction{Kind: ollama.KindMeter, Reading: f64(1234.5), MeterType: "water_cold", Confidence: 0.8}, nil)

	res := sendPhotoAndWait(t, tb, "file-m1", "", "Meter recognised: Cold water, reading 1234.5")
	if !strings.Contains(res.text, "Save it for March 2026?") {
		t.Errorf("result = %q", res.text)
	}
	waitFor(t, "ocr_confirm state", func() bool { return tb.state(t) == string(stOCRConfirm) })
	tb.press(t, res.messageID, cbOCR+"save")
	saved := tb.expectLast(t, "✅ Cold water for March 2026: 1234.5")
	if !saved.hasButton(cbMtr + "start:2026-03") {
		t.Errorf("saved buttons = %v", saved.inlineData())
	}
	rs := tb.readings(t)
	if len(rs) != 1 || rs[0].Meter != domain.MeterColdWater || rs[0].Value != 1234.5 || rs[0].Source != domain.SourceOCR || rs[0].PhotoFileID != "file-m1" || rs[0].Period != period(time.March) {
		t.Fatalf("readings = %+v", rs)
	}
	if tb.state(t) != "" {
		t.Errorf("state = %q", tb.state(t))
	}

	// Unknown meter type: Save falls through to Edit, the user picks the
	// meter and keeps the recognised value.
	ocr.ext = &ollama.Extraction{Kind: ollama.KindMeter, Reading: f64(77), MeterType: "", Confidence: 0.8}
	res = sendPhotoAndWait(t, tb, "file-m2", "", "Meter recognised: unknown type, reading 77")
	waitFor(t, "ocr_confirm state", func() bool { return tb.state(t) == string(stOCRConfirm) })
	tb.press(t, res.messageID, cbOCR+"save")
	if tb.state(t) != string(stMeterPick) {
		t.Fatalf("state = %q, want meter_input_pick", tb.state(t))
	}
	over := tb.expectLast(t, "Meter readings for March 2026")
	if !strings.Contains(over.text, "✅ Cold water: 1234.5") {
		t.Errorf("overview = %q", over.text)
	}
	tb.press(t, over.messageID, cbMtr+"pick:gas")
	prompt := tb.expectLast(t, "Recognised on the photo: 77")
	if !prompt.hasButton(cbMtr + "keep") {
		t.Fatalf("prompt buttons = %v", prompt.inlineData())
	}
	tb.press(t, prompt.messageID, cbMtr+"keep")
	if _, ok := tb.api.find("✅ Gas for March 2026: 77"); !ok {
		t.Error("kept value confirmation missing")
	}
	rs = tb.readings(t)
	if len(rs) != 2 || rs[1].Meter != domain.MeterGas || rs[1].Value != 77 || rs[1].Source != domain.SourceOCR || rs[1].PhotoFileID != "file-m2" {
		t.Fatalf("readings = %+v", rs)
	}
	// The OCR hints do not leak into the next meter.
	more := tb.expectLast(t, "Add another meter")
	tb.press(t, more.messageID, cbMtr+"pick:heating")
	prompt = tb.expectLast(t, "Enter the Heating reading")
	if prompt.hasButton(cbMtr+"keep") || strings.Contains(prompt.text, "Recognised") {
		t.Errorf("prefill leaked: %+v", prompt)
	}
	tb.text(t, "5")
	rs = tb.readings(t)
	if len(rs) != 3 || rs[2].Source != domain.SourceManual || rs[2].PhotoFileID != "" {
		t.Fatalf("third reading = %+v", rs[len(rs)-1])
	}

	// Edit with a known meter type goes straight to the value prompt.
	tb.press(t, tb.api.last().messageID, cbMtr+"cancel")
	ocr.ext = &ollama.Extraction{Kind: ollama.KindMeter, Reading: f64(2000), MeterType: "electricity", Confidence: 0.8}
	res = sendPhotoAndWait(t, tb, "file-m3", "", "Meter recognised: Electricity")
	waitFor(t, "ocr_confirm state", func() bool { return tb.state(t) == string(stOCRConfirm) })
	tb.press(t, res.messageID, cbOCR+"edit")
	if tb.state(t) != string(stMeterValue) {
		t.Fatalf("state = %q, want meter_input_value", tb.state(t))
	}
	tb.expectLast(t, "Enter the Electricity reading for March 2026")
	tb.text(t, "2001")
	if _, ok := tb.api.find("✅ Electricity for March 2026: 2001"); !ok {
		t.Error("edited value confirmation missing")
	}
	rs = tb.readings(t)
	if last := rs[len(rs)-1]; last.Value != 2001 || last.Source != domain.SourceOCR || last.PhotoFileID != "file-m3" {
		t.Errorf("edited reading = %+v", last)
	}
	tb.press(t, tb.api.last().messageID, cbOCR+"cancel")
}

func TestPhotoFailures(t *testing.T) {
	tb := newTestBot(t)
	onboardWithoutInverter(t, tb)
	ocr := setupOCR(t, tb, nil, &ollama.ModelNotFoundError{Model: "qwen2.5vl"})

	res := sendPhotoAndWait(t, tb, "f1", "", "ollama pull qwen2.5vl")
	if res.markup != nil || tb.state(t) != "" {
		t.Errorf("error result = %+v state %q", res, tb.state(t))
	}

	ocr.err = ollama.ErrUnavailable
	sendPhotoAndWait(t, tb, "f2", "", "Ollama server does not answer")
	ocr.err = context.DeadlineExceeded
	sendPhotoAndWait(t, tb, "f3", "", "took too long")
	ocr.err = errors.New("boom")
	sendPhotoAndWait(t, tb, "f4", "", "could not read the photo")

	// Nothing usable on the photo: no dialogue, the transcription is shown.
	ocr.err = nil
	ocr.ext = &ollama.Extraction{Kind: ollama.KindUnknown, Text: "some handwriting"}
	res = sendPhotoAndWait(t, tb, "f5", "", "could not find an amount or a meter reading")
	if !strings.Contains(res.text, "some handwriting") || res.markup != nil || tb.state(t) != "" {
		t.Errorf("nothing result = %+v state %q", res, tb.state(t))
	}
	ocr.ext = &ollama.Extraction{Kind: ollama.KindReceipt} // receipt without amount
	sendPhotoAndWait(t, tb, "f6", "", "could not find an amount")

	// Oversized photos are refused before the download.
	tb.Bot.api.(*fileAPI).size = maxOCRPhotoBytes + 1
	sendPhotoAndWait(t, tb, "f7", "", "too large")
	tb.Bot.api.(*fileAPI).size = 0

	// A download failure is reported.
	tb.Bot.api.(*fileAPI).link = "http://127.0.0.1:1/missing.jpg"
	sendPhotoAndWait(t, tb, "f8", "", "could not download the photo")

	// Cancel on a pending confirmation.
	tb.Bot.api.(*fileAPI).link = strings.TrimSuffix(tb.Bot.api.(*fileAPI).link, "/missing.jpg")
}

func TestPhotoWhileDialogueActive(t *testing.T) {
	tb := newTestBot(t)
	onboardWithoutInverter(t, tb)
	setupOCR(t, tb, &ollama.Extraction{Kind: ollama.KindReceipt, Amount: f64(10), Currency: "UAH", Category: "gas"}, nil)

	// The photo arrives while idle, but the user starts a dialogue before
	// the model answers: the result is shown without buttons.
	tb.Bot.deps.OCR = &slowOCR{fakeOCR: fakeOCR{enabled: true, ext: &ollama.Extraction{Kind: ollama.KindReceipt, Amount: f64(10), Currency: "UAH", Category: "gas"}}, delay: 150 * time.Millisecond}
	tb.photo(t, "p1", "")
	tb.expectLast(t, "Reading the photo")
	tb.text(t, "/pay")
	tb.press(t, tb.api.last().messageID, cbPay+"utility")
	if tb.state(t) != string(stBillCategory) {
		t.Fatalf("state = %q", tb.state(t))
	}
	var res sentMessage
	waitFor(t, "busy result", func() bool {
		var ok bool
		res, ok = tb.api.find("Receipt recognised")
		return ok
	})
	if res.markup != nil || !strings.Contains(res.text, "Finish the current dialogue") {
		t.Errorf("busy result = %+v", res)
	}
	if tb.state(t) != string(stBillCategory) {
		t.Errorf("the running dialogue must survive, state = %q", tb.state(t))
	}

	// A photo inside a dialogue is not OCR'd: the step repeats its question.
	tb.photo(t, "p2", "")
	tb.expectLast(t, "Which utility is the bill for")

	// Cancel of a pending confirmation.
	tb.text(t, "/cancel")
	tb.Bot.deps.OCR = &fakeOCR{enabled: true, ext: &ollama.Extraction{Kind: ollama.KindMeter, Reading: f64(1), MeterType: "gas"}}
	res = sendPhotoAndWait(t, tb, "p3", "", "Meter recognised")
	waitFor(t, "ocr_confirm state", func() bool { return tb.state(t) == string(stOCRConfirm) })
	tb.press(t, res.messageID, cbOCR+"cancel")
	tb.expectLast(t, "Cancelled")
	if tb.state(t) != "" || len(tb.readings(t)) != 0 {
		t.Errorf("cancel: state %q readings %d", tb.state(t), len(tb.readings(t)))
	}
}

// slowOCR delays the extraction so a dialogue can start meanwhile.
type slowOCR struct {
	fakeOCR
	delay time.Duration
}

func (s *slowOCR) Extract(ctx context.Context, image []byte) (*ollama.Extraction, error) {
	select {
	case <-time.After(s.delay):
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	return s.fakeOCR.Extract(ctx, image)
}
