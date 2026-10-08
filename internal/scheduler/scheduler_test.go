package scheduler

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/Octanium91/home-bot-go/internal/domain"
)

// requireOne asserts exactly one message was sent and returns it.
func requireOne(t *testing.T, f *fixture) sentMsg {
	t.Helper()
	msgs := f.notifier.messages()
	if len(msgs) != 1 {
		t.Fatalf("sent %d messages, want 1: %+v", len(msgs), msgs)
	}
	return msgs[0]
}

// requireNone asserts nothing was sent.
func requireNone(t *testing.T, f *fixture) {
	t.Helper()
	if msgs := f.notifier.messages(); len(msgs) != 0 {
		t.Fatalf("sent %d messages, want 0: %+v", len(msgs), msgs)
	}
}

func run(t *testing.T, f *fixture, now time.Time) {
	t.Helper()
	if err := f.sched.RunOnce(context.Background(), now); err != nil {
		t.Fatalf("RunOnce(%v): %v", now, err)
	}
}

func TestRentBeforeCrossesMonthBoundary(t *testing.T) {
	// Rent due on the 1st, reminder 3 days ahead: on Aug 29 the reminder for
	// the NEXT period (September) must go out.
	f := newFixture(t, domain.LangEN, rentOnly(1, 3, 9))
	f.onboardedOn(2026, time.August, 15)
	run(t, f, at(t, "Europe/Kyiv", 2026, time.August, 29, 10, 0))

	m := requireOne(t, f)
	if m.ChatID != 100 {
		t.Errorf("chat id = %d, want 100", m.ChatID)
	}
	want := "🏠 Rent reminder: the rent for September 2026 (₴12,500.50) is due in 3 days, on Sep 1, 2026."
	if m.Text != want {
		t.Errorf("text = %q\nwant %q", m.Text, want)
	}
	if len(m.Buttons) != 3 || len(m.Buttons[0]) != 1 || len(m.Buttons[1]) != 1 || len(m.Buttons[2]) != 1 {
		t.Fatalf("buttons layout = %+v, want three rows of one", m.Buttons)
	}
	if got := m.Buttons[0][0].Data; got != domain.CBRentPaid+"2026-09" {
		t.Errorf("paid callback = %q", got)
	}
	if got := m.Buttons[1][0].Data; got != domain.CBRentAmount+"2026-09" {
		t.Errorf("amount callback = %q", got)
	}
	if got := m.Buttons[2][0].Data; got != domain.CBRentLater+"2026-09" {
		t.Errorf("later callback = %q", got)
	}
	// Before the due day the dismissal is "got it": the next reminder comes on it.
	if m.Buttons[0][0].Text != "✅ Paid ₴12,500.50" || m.Buttons[1][0].Text != "✏️ Paid a different amount" || m.Buttons[2][0].Text != "👌 Got it" {
		t.Errorf("button labels = %q / %q / %q", m.Buttons[0][0].Text, m.Buttons[1][0].Text, m.Buttons[2][0].Text)
	}
	if !f.log.sent[logKey(1, domain.ReminderRent, domain.Period{Year: 2026, Month: time.September}, domain.StageBefore)] {
		t.Error("reminder log does not contain the before stage")
	}

	// A day earlier nothing is due; a day later neither (already sent / not a stage).
	f.notifier.reset()
	run(t, f, at(t, "Europe/Kyiv", 2026, time.August, 28, 10, 0))
	requireNone(t, f)
	run(t, f, at(t, "Europe/Kyiv", 2026, time.August, 30, 10, 0))
	requireNone(t, f)
}

func TestDeliveredReminderIsJournaled(t *testing.T) {
	f := newFixture(t, domain.LangEN, rentOnly(1, 3, 9))
	f.onboardedOn(2026, time.August, 15)
	// A failed delivery is not journaled (it is retried instead).
	f.notifier.err = errors.New("telegram down")
	_ = f.sched.RunOnce(context.Background(), at(t, "Europe/Kyiv", 2026, time.August, 29, 10, 0))
	if got := f.journal.recorded(); len(got) != 0 {
		t.Fatalf("journal after a failed send = %+v", got)
	}
	f.notifier.err = nil
	run(t, f, at(t, "Europe/Kyiv", 2026, time.August, 29, 10, 0))
	got := f.journal.recorded()
	if len(got) != 1 {
		t.Fatalf("journal = %+v, want one entry", got)
	}
	e := got[0]
	want := map[string]any{"kind": "rent", "period": "2026-09", "stage": "before", "to": int64(1)}
	if e.UserID != 1 || e.Category != domain.JournalReminder || e.Type != domain.EntryReminderSent || !reflectEqual(e.Details, want) {
		t.Errorf("entry = %+v, want details %v", e, want)
	}
}

// reflectEqual compares two detail maps.
func reflectEqual(a, b map[string]any) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range b {
		if a[k] != v {
			return false
		}
	}
	return true
}

func TestRentBeforeFebruaryBoundary(t *testing.T) {
	// Due Mar 1, remind 3 -> Feb 26 in a non-leap year.
	f := newFixture(t, domain.LangUK, rentOnly(1, 3, 9))
	f.onboardedOn(2026, time.February, 10)
	run(t, f, at(t, "Europe/Kyiv", 2026, time.February, 26, 9, 0))
	m := requireOne(t, f)
	if !strings.Contains(m.Text, "березень 2026") || !strings.Contains(m.Text, "через 3 дні") || !strings.Contains(m.Text, "01.03.2026") {
		t.Errorf("unexpected uk text: %q", m.Text)
	}
}

func TestRentDueDay31InShortMonth(t *testing.T) {
	// RentDay 31 means "last day": in September the due date is the 30th.
	f := newFixture(t, domain.LangRU, rentOnly(31, 3, 9))
	f.onboardedOn(2026, time.September, 1)

	run(t, f, at(t, "Europe/Kyiv", 2026, time.September, 27, 9, 30))
	m := requireOne(t, f)
	if !strings.Contains(m.Text, "через 3 дня") || !strings.Contains(m.Text, "30.09.2026") || !strings.Contains(m.Text, "сентябрь 2026") {
		t.Errorf("unexpected before text: %q", m.Text)
	}

	f.notifier.reset()
	run(t, f, at(t, "Europe/Kyiv", 2026, time.September, 30, 9, 30))
	m = requireOne(t, f)
	want := "🏠 Сегодня, 30.09.2026, день оплаты аренды за сентябрь 2026: 12 500,50 ₴. Вы уже оплатили?"
	if m.Text != want {
		t.Errorf("due text = %q\nwant %q", m.Text, want)
	}

	// October has 31 days, so the next due date is the 31st, not the 30th.
	// September is paid by then, otherwise its overdue reminders would fire.
	f.payments.markPaid(1, domain.Period{Year: 2026, Month: time.September})
	f.notifier.reset()
	run(t, f, at(t, "Europe/Kyiv", 2026, time.October, 30, 9, 30))
	requireNone(t, f)
	run(t, f, at(t, "Europe/Kyiv", 2026, time.October, 31, 9, 30))
	m = requireOne(t, f)
	if !strings.Contains(m.Text, "31.10.2026") || !strings.Contains(m.Text, "октябрь 2026") {
		t.Errorf("unexpected october due text: %q", m.Text)
	}
}

func TestRentOverdueDailyWithIdempotency(t *testing.T) {
	f := newFixture(t, domain.LangEN, rentOnly(1, 3, 9))
	f.onboardedOn(2026, time.August, 15)
	sept := domain.Period{Year: 2026, Month: time.September}

	// Day 3 overdue.
	now := at(t, "Europe/Kyiv", 2026, time.September, 4, 9, 0)
	run(t, f, now)
	m := requireOne(t, f)
	want := "⚠️ The rent for September 2026 (₴12,500.50) was due on Sep 1, 2026 and is 3 days overdue. Have you paid it?"
	if m.Text != want {
		t.Errorf("text = %q\nwant %q", m.Text, want)
	}
	if got := m.Buttons[2][0].Text; got != "⏰ Remind me tomorrow" {
		t.Errorf("overdue dismissal = %q", got)
	}
	if !f.log.sent[logKey(1, domain.ReminderRent, sept, domain.OverdueStage(now))] {
		t.Error("overdue stage not recorded in the reminder log")
	}

	// Second pass the same day (later tick): nothing new.
	run(t, f, now.Add(15*time.Minute))
	run(t, f, now.Add(6*time.Hour))
	if got := len(f.notifier.messages()); got != 1 {
		t.Fatalf("after repeated passes sent %d messages, want 1", got)
	}

	// Next day: a fresh overdue reminder with the day count incremented.
	f.notifier.reset()
	run(t, f, now.AddDate(0, 0, 1))
	m = requireOne(t, f)
	if !strings.Contains(m.Text, "4 days overdue") {
		t.Errorf("next day text = %q", m.Text)
	}

	// Singular form.
	f2 := newFixture(t, domain.LangEN, rentOnly(1, 3, 9))
	f2.onboardedOn(2026, time.August, 15)
	run(t, f2, at(t, "Europe/Kyiv", 2026, time.September, 2, 9, 0))
	if m := requireOne(t, f2); !strings.Contains(m.Text, "is 1 day overdue") {
		t.Errorf("singular overdue text = %q", m.Text)
	}
}

func TestRentOverdueKeepsFiringAfterMonthRollover(t *testing.T) {
	// August rent (due Aug 31 with RentDay 31) unpaid on Sep 1: the previous
	// period is evaluated and produces an overdue reminder; the current
	// period (due Sep 30) is not yet due.
	f := newFixture(t, domain.LangEN, rentOnly(31, 0, 9))
	f.onboardedOn(2026, time.August, 1)
	run(t, f, at(t, "Europe/Kyiv", 2026, time.September, 1, 12, 0))
	m := requireOne(t, f)
	if !strings.Contains(m.Text, "August 2026") || !strings.Contains(m.Text, "1 day overdue") {
		t.Errorf("text = %q", m.Text)
	}
	if m.Buttons[0][0].Data != domain.CBRentPaid+"2026-08" {
		t.Errorf("paid callback = %q", m.Buttons[0][0].Data)
	}
}

func TestNotSentBeforeNotifyHour(t *testing.T) {
	f := newFixture(t, domain.LangEN, rentOnly(1, 3, 9))
	f.onboardedOn(2026, time.August, 15)

	// 08:59 local: too early.
	run(t, f, at(t, "Europe/Kyiv", 2026, time.September, 1, 8, 59))
	requireNone(t, f)
	if f.log.count() != 0 {
		t.Error("reminder log must stay empty before the notify hour")
	}

	// 09:00 local the same day: sent.
	run(t, f, at(t, "Europe/Kyiv", 2026, time.September, 1, 9, 0))
	m := requireOne(t, f)
	if !strings.Contains(m.Text, "Today, Sep 1, 2026, is the rent payment day") {
		t.Errorf("due text = %q", m.Text)
	}

	// Late in the day the bot was down at 09:00 scenario: still at most once.
	run(t, f, at(t, "Europe/Kyiv", 2026, time.September, 1, 23, 45))
	if got := len(f.notifier.messages()); got != 1 {
		t.Errorf("sent %d messages, want 1", got)
	}
}

func TestLateStartStillSendsAfterNotifyHour(t *testing.T) {
	// The bot was down at 09:00 and starts at 11:20: the reminder is sent then.
	f := newFixture(t, domain.LangEN, rentOnly(1, 3, 9))
	f.onboardedOn(2026, time.August, 15)
	run(t, f, at(t, "Europe/Kyiv", 2026, time.September, 1, 11, 20))
	requireOne(t, f)
}

func TestTimeZoneUserInKyivNowInUTC(t *testing.T) {
	f := newFixture(t, domain.LangEN, rentOnly(1, 0, 0))
	f.onboardedOn(2026, time.August, 15)
	sept := domain.Period{Year: 2026, Month: time.September}

	// 2026-08-31 22:30 UTC is already 2026-09-01 01:30 in Kyiv (UTC+3 in
	// summer): with NotifyHour 0 the September rent is due today in Kyiv
	// even though it is still August in UTC.
	run(t, f, time.Date(2026, time.August, 31, 22, 30, 0, 0, time.UTC))
	m := requireOne(t, f)
	if !strings.Contains(m.Text, "Today, Sep 1, 2026") {
		t.Errorf("text = %q", m.Text)
	}
	if !f.log.sent[logKey(1, domain.ReminderRent, sept, domain.StageDue)] {
		t.Error("due stage for 2026-09 not logged")
	}

	// The reverse: with NotifyHour 9, 06:30 UTC is 09:30 in Kyiv, so the
	// reminder must go out although the UTC hour is below 9.
	f2 := newFixture(t, domain.LangEN, rentOnly(1, 0, 9))
	f2.onboardedOn(2026, time.August, 15)
	run(t, f2, time.Date(2026, time.September, 1, 6, 30, 0, 0, time.UTC))
	requireOne(t, f2)

	// And 05:30 UTC (08:30 Kyiv) is still too early.
	f3 := newFixture(t, domain.LangEN, rentOnly(1, 0, 9))
	f3.onboardedOn(2026, time.August, 15)
	run(t, f3, time.Date(2026, time.September, 1, 5, 30, 0, 0, time.UTC))
	requireNone(t, f3)
}

func TestUserWithoutTimezoneFallsBackToUTC(t *testing.T) {
	f := newFixture(t, domain.LangEN, rentOnly(1, 0, 9))
	f.onboardedOn(2026, time.August, 15)
	f.users.users[0].Timezone = ""
	// 08:30 UTC is below the notify hour when the user is in UTC.
	run(t, f, time.Date(2026, time.September, 1, 8, 30, 0, 0, time.UTC))
	requireNone(t, f)
	run(t, f, time.Date(2026, time.September, 1, 9, 0, 0, 0, time.UTC))
	requireOne(t, f)
}

func TestNothingSentWhenRentPaid(t *testing.T) {
	f := newFixture(t, domain.LangEN, rentOnly(1, 3, 9))
	f.onboardedOn(2026, time.August, 15)
	sept := domain.Period{Year: 2026, Month: time.September}
	f.payments.markPaid(1, sept)

	for _, now := range []time.Time{
		at(t, "Europe/Kyiv", 2026, time.August, 29, 10, 0),   // before
		at(t, "Europe/Kyiv", 2026, time.September, 1, 10, 0), // due
		at(t, "Europe/Kyiv", 2026, time.September, 9, 10, 0), // overdue
	} {
		run(t, f, now)
	}
	requireNone(t, f)
	if f.log.count() != 0 {
		t.Error("nothing should be logged for a paid period")
	}
}

// TestOwnedHomeNoRentReminders: an owned home (no rent) gets no rent
// reminders, not even overdue ones.
func TestOwnedHomeNoRentReminders(t *testing.T) {
	s := rentOnly(1, 3, 9)
	s.RentEnabled = false
	f := newFixture(t, domain.LangEN, s)
	f.onboardedOn(2026, time.September, 1)
	for _, day := range []int{28, 30} {
		run(t, f, at(t, "Europe/Kyiv", 2026, time.September, day, 9, 0))
	}
	for _, day := range []int{1, 2, 5} {
		run(t, f, at(t, "Europe/Kyiv", 2026, time.October, day, 9, 0))
	}
	if msgs := f.notifier.messages(); len(msgs) != 0 {
		t.Fatalf("sent %+v, want nothing", msgs)
	}
}

// TestNoMetersNoReminders: a home without meters submits no readings, so
// it gets no meter reminders.
func TestNoMetersNoReminders(t *testing.T) {
	s := metersOnly(31, 3, 9)
	s.Meters = nil
	f := newFixture(t, domain.LangEN, s)
	f.onboardedOn(2026, time.September, 20)
	for _, day := range []int{27, 30} {
		run(t, f, at(t, "Europe/Kyiv", 2026, time.September, day, 9, 0))
	}
	if msgs := f.notifier.messages(); len(msgs) != 0 {
		t.Fatalf("sent %+v, want nothing", msgs)
	}
}

func TestMetersBeforeDueAndSubmitted(t *testing.T) {
	f := newFixture(t, domain.LangEN, metersOnly(31, 3, 9))
	f.onboardedOn(2026, time.September, 20)
	sept := domain.Period{Year: 2026, Month: time.September}

	// Sep 27 = 3 days before the 30th.
	run(t, f, at(t, "Europe/Kyiv", 2026, time.September, 27, 9, 0))
	m := requireOne(t, f)
	want := "🔢 Meter readings for September 2026 must be submitted in 3 days, by Sep 30, 2026.\n📷 Or just send photos of the meters."
	if m.Text != want {
		t.Errorf("before text = %q\nwant %q", m.Text, want)
	}
	if len(m.Buttons) != 2 {
		t.Fatalf("buttons = %+v", m.Buttons)
	}
	if m.Buttons[0][0].Data != domain.CBMeterEnter+"2026-09" || m.Buttons[0][0].Text != "✏️ Enter readings" {
		t.Errorf("enter button = %+v", m.Buttons[0][0])
	}
	if m.Buttons[1][0].Data != domain.CBMeterSubmit+"2026-09" || m.Buttons[1][0].Text != "✅ Already submitted" {
		t.Errorf("submitted button = %+v", m.Buttons[1][0])
	}
	if !f.log.sent[logKey(1, domain.ReminderMeter, sept, domain.StageBefore)] {
		t.Error("meter before stage not logged")
	}

	// Idempotent on the same day.
	run(t, f, at(t, "Europe/Kyiv", 2026, time.September, 27, 18, 0))
	if got := len(f.notifier.messages()); got != 1 {
		t.Errorf("sent %d, want 1", got)
	}

	// Due day.
	f.notifier.reset()
	run(t, f, at(t, "Europe/Kyiv", 2026, time.September, 30, 9, 0))
	m = requireOne(t, f)
	want = "🔢 Today, Sep 30, 2026, is the last day to submit meter readings for September 2026.\n📷 Or just send photos of the meters."
	if m.Text != want {
		t.Errorf("due text = %q\nwant %q", m.Text, want)
	}

	// No overdue stage for meters.
	f.notifier.reset()
	run(t, f, at(t, "Europe/Kyiv", 2026, time.October, 1, 9, 0))
	run(t, f, at(t, "Europe/Kyiv", 2026, time.October, 5, 9, 0))
	requireNone(t, f)

	// Submitted readings silence both stages.
	f2 := newFixture(t, domain.LangUK, metersOnly(31, 3, 9))
	f2.onboardedOn(2026, time.September, 20)
	f2.meters.markSubmitted(1, sept)
	run(t, f2, at(t, "Europe/Kyiv", 2026, time.September, 27, 9, 0))
	run(t, f2, at(t, "Europe/Kyiv", 2026, time.September, 30, 9, 0))
	requireNone(t, f2)
}

func TestMetersLocalizedPlurals(t *testing.T) {
	// 1 day (one), 2 days (few), 5 days (many) in Ukrainian and Russian.
	cases := []struct {
		lang   domain.Language
		remind int
		want   string
	}{
		{domain.LangUK, 1, "через 1 день"},
		{domain.LangUK, 2, "через 2 дні"},
		{domain.LangUK, 5, "через 5 днів"},
		{domain.LangRU, 1, "через 1 день"},
		{domain.LangRU, 2, "через 2 дня"},
		{domain.LangRU, 5, "через 5 дней"},
		{domain.LangEN, 1, "in 1 day,"},
		{domain.LangEN, 2, "in 2 days,"},
	}
	for _, tc := range cases {
		f := newFixture(t, tc.lang, metersOnly(31, tc.remind, 9))
		f.onboardedOn(2026, time.September, 20)
		run(t, f, at(t, "Europe/Kyiv", 2026, time.September, 30-tc.remind, 9, 0))
		m := requireOne(t, f)
		if !strings.Contains(m.Text, tc.want) {
			t.Errorf("%s remind=%d: text %q does not contain %q", tc.lang, tc.remind, m.Text, tc.want)
		}
	}
}

func TestRentAndMetersOnTheSameDay(t *testing.T) {
	// Rent due on the 30th and meters on the last day: both go out, each
	// with its own ledger entry.
	s := &domain.HomeSettings{
		RentAmount: 5000, RentCurrency: domain.CurrencyEUR, RentEnabled: true,
		RentDay: 30, RentRemindDays: 0,
		MeterDay: 31, MeterRemindDays: 0,
		NotifyHour: 9,
		Meters:     []domain.MeterType{domain.MeterElectricity},
	}
	f := newFixture(t, domain.LangEN, s)
	f.onboardedOn(2026, time.September, 1)
	run(t, f, at(t, "Europe/Kyiv", 2026, time.September, 30, 9, 0))
	msgs := f.notifier.messages()
	if len(msgs) != 2 {
		t.Fatalf("sent %d messages, want 2: %+v", len(msgs), msgs)
	}
	if !strings.Contains(msgs[0].Text, "€50") {
		t.Errorf("first message should be rent: %q", msgs[0].Text)
	}
	if !strings.Contains(msgs[1].Text, "meter readings") {
		t.Errorf("second message should be meters: %q", msgs[1].Text)
	}
	if f.log.count() != 2 {
		t.Errorf("ledger has %d entries, want 2", f.log.count())
	}
}

func TestSendFailureIsNotLoggedAndIsRetried(t *testing.T) {
	f := newFixture(t, domain.LangEN, rentOnly(1, 0, 9))
	f.onboardedOn(2026, time.August, 15)
	boom := errors.New("telegram down")
	f.notifier.err = boom

	now := at(t, "Europe/Kyiv", 2026, time.September, 1, 9, 0)
	err := f.sched.RunOnce(context.Background(), now)
	if !errors.Is(err, boom) {
		t.Fatalf("RunOnce error = %v, want wrapping %v", err, boom)
	}
	if f.log.count() != 0 {
		t.Error("a failed send must not be recorded in the reminder log")
	}

	// Telegram is back: the same pass delivers the reminder.
	f.notifier.err = nil
	run(t, f, now.Add(15*time.Minute))
	requireOne(t, f)
}

func TestUserWithoutSettingsIsSkipped(t *testing.T) {
	f := newFixture(t, domain.LangEN, rentOnly(1, 0, 9))
	delete(f.settings.byUser, 1)
	run(t, f, at(t, "Europe/Kyiv", 2026, time.September, 1, 9, 0))
	requireNone(t, f)
}

func TestOneFailingUserDoesNotStopOthers(t *testing.T) {
	f := newFixture(t, domain.LangEN, rentOnly(1, 0, 9))
	f.onboardedOn(2026, time.August, 15)
	// Second user has no settings row -> skipped; third user has a
	// settings-repository failure injected through a wrapper.
	f.users.users = append(f.users.users,
		&domain.User{ID: 2, ChatID: 200, Language: domain.LangUK, Timezone: "Europe/Kyiv", Onboarded: true},
		&domain.User{ID: 3, ChatID: 300, Language: domain.LangRU, Timezone: "Europe/Kyiv", Onboarded: true},
		&domain.User{ID: 4, ChatID: 400, Language: domain.LangEN, Timezone: "Europe/Kyiv", Onboarded: false},
	)
	f.settings.byUser[3] = rentOnly(1, 0, 9)
	f.settings.byUser[3].UserID = 3
	// Payments fail only for user 3.
	f.sched.repos.Payments = paymentsFailingFor{inner: f.payments, userID: 3}

	err := f.sched.RunOnce(context.Background(), at(t, "Europe/Kyiv", 2026, time.September, 1, 9, 0))
	if err == nil || !strings.Contains(err.Error(), "user 3") {
		t.Fatalf("RunOnce error = %v, want an error mentioning user 3", err)
	}
	msgs := f.notifier.messages()
	if len(msgs) != 1 || msgs[0].ChatID != 100 {
		t.Fatalf("messages = %+v, want exactly one to chat 100", msgs)
	}
}

// paymentsFailingFor wraps a PaymentRepository and fails HasRentForPeriod for
// one user id.
type paymentsFailingFor struct {
	inner  domain.PaymentRepository
	userID int64
}

func (p paymentsFailingFor) Create(ctx context.Context, pay *domain.Payment) error {
	return p.inner.Create(ctx, pay)
}
func (p paymentsFailingFor) List(ctx context.Context, f domain.PaymentFilter) ([]*domain.Payment, error) {
	return p.inner.List(ctx, f)
}
func (p paymentsFailingFor) HasRentForPeriod(ctx context.Context, userID int64, per domain.Period) (bool, error) {
	if userID == p.userID {
		return false, errors.New("db gone")
	}
	return p.inner.HasRentForPeriod(ctx, userID, per)
}
func (p paymentsFailingFor) Totals(ctx context.Context, userID int64, from, to domain.Period) ([]domain.MonthTotals, error) {
	return p.inner.Totals(ctx, userID, from, to)
}
func (p paymentsFailingFor) Get(ctx context.Context, userID, id int64) (*domain.Payment, error) {
	return p.inner.Get(ctx, userID, id)
}
func (p paymentsFailingFor) Update(ctx context.Context, pay *domain.Payment) error {
	return p.inner.Update(ctx, pay)
}
func (p paymentsFailingFor) Delete(ctx context.Context, userID, id int64) error {
	return p.inner.Delete(ctx, userID, id)
}

func TestListUsersErrorIsReturned(t *testing.T) {
	f := newFixture(t, domain.LangEN, rentOnly(1, 0, 9))
	boom := errors.New("db gone")
	f.users.listErr = boom
	err := f.sched.RunOnce(context.Background(), time.Now())
	if !errors.Is(err, boom) {
		t.Fatalf("RunOnce error = %v, want wrapping %v", err, boom)
	}
}

func TestRunOnceAbortsOnCancelledContext(t *testing.T) {
	f := newFixture(t, domain.LangEN, rentOnly(1, 0, 9))
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	err := f.sched.RunOnce(ctx, at(t, "Europe/Kyiv", 2026, time.September, 1, 9, 0))
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("RunOnce error = %v, want context.Canceled", err)
	}
	requireNone(t, f)
}

func TestCallbackDataFitsTelegramLimit(t *testing.T) {
	f := newFixture(t, domain.LangEN, rentOnly(1, 0, 9))
	f.onboardedOn(2026, time.August, 15)
	run(t, f, at(t, "Europe/Kyiv", 2026, time.September, 1, 9, 0))
	for _, row := range requireOne(t, f).Buttons {
		for _, b := range row {
			if len(b.Data) > 64 {
				t.Errorf("callback data %q exceeds 64 bytes", b.Data)
			}
			if b.Text == "" {
				t.Errorf("button with data %q has empty label", b.Data)
			}
		}
	}
}

func TestRunPerformsInitialPassAndStopsOnCancel(t *testing.T) {
	f := newFixture(t, domain.LangEN, rentOnly(1, 0, 9))
	f.onboardedOn(2026, time.August, 15)
	f.sched.now = func() time.Time { return at(t, "Europe/Kyiv", 2026, time.September, 1, 9, 0) }

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- f.sched.Run(ctx) }()

	// Wait for the initial pass to deliver the reminder.
	deadline := time.Now().Add(5 * time.Second)
	for len(f.notifier.messages()) == 0 {
		if time.Now().After(deadline) {
			t.Fatal("initial pass did not send the reminder")
		}
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Run returned %v, want nil on cancel", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not return after cancel")
	}
	if got := len(f.notifier.messages()); got != 1 {
		t.Errorf("sent %d messages, want 1", got)
	}
}

func TestTickSkipsWhenPreviousPassStillRunning(t *testing.T) {
	f := newFixture(t, domain.LangEN, rentOnly(1, 0, 9))
	f.onboardedOn(2026, time.August, 15)
	f.sched.now = func() time.Time { return at(t, "Europe/Kyiv", 2026, time.September, 1, 9, 0) }
	f.notifier.block = make(chan struct{})

	ctx := context.Background()
	first := make(chan struct{})
	go func() {
		f.sched.tick(ctx)
		close(first)
	}()
	// Wait until the first tick is inside Send (blocked on the channel).
	deadline := time.Now().Add(5 * time.Second)
	for !f.sched.running.Load() {
		if time.Now().After(deadline) {
			t.Fatal("first tick never started")
		}
		time.Sleep(5 * time.Millisecond)
	}
	// Overlapping tick must return immediately without touching the notifier.
	f.sched.tick(ctx)
	if got := len(f.notifier.messages()); got != 0 {
		t.Fatalf("overlapping tick sent %d messages", got)
	}
	close(f.notifier.block)
	<-first
	if got := len(f.notifier.messages()); got != 1 {
		t.Errorf("sent %d messages, want 1", got)
	}
	if f.sched.running.Load() {
		t.Error("running flag not released")
	}
}

func TestNewDefaultsLogger(t *testing.T) {
	s := New(&domain.Repositories{}, nil, nil, nil)
	if s.logger == nil || s.now == nil {
		t.Fatal("New must set a logger and a clock")
	}
}

func TestFreshUserGetsNoOverdueForMonthsBeforeOnboarding(t *testing.T) {
	// A tenant finishes the wizard on Sep 2 with rent day 5 and a reminder 3
	// days ahead. No payment is recorded for anything, yet August must not be
	// declared "28 days overdue": the bot never tracked that month. Only the
	// legitimate "before" reminder for September goes out.
	f := newFixture(t, domain.LangEN, rentOnly(5, 3, 9))
	f.onboardedOn(2026, time.September, 2)
	run(t, f, at(t, "Europe/Kyiv", 2026, time.September, 2, 9, 0))
	m := requireOne(t, f)
	if !strings.Contains(m.Text, "September 2026") || !strings.Contains(m.Text, "due in 3 days") {
		t.Errorf("text = %q, want the September before reminder", m.Text)
	}
	if strings.Contains(m.Text, "August") || strings.Contains(m.Text, "overdue") {
		t.Errorf("fresh user got a reminder for an untracked month: %q", m.Text)
	}
	aug := domain.Period{Year: 2026, Month: time.August}
	for key := range f.log.sent {
		if strings.Contains(key, aug.String()) {
			t.Errorf("ledger contains an entry for the untracked August: %s", key)
		}
	}

	// The following days stay quiet (the bogus overdue used to repeat daily
	// under a fresh overdue:<date> key).
	f.notifier.reset()
	run(t, f, at(t, "Europe/Kyiv", 2026, time.September, 3, 9, 0))
	run(t, f, at(t, "Europe/Kyiv", 2026, time.September, 4, 9, 0))
	requireNone(t, f)

	// September itself is tracked: due on the 5th, overdue from the 6th.
	run(t, f, at(t, "Europe/Kyiv", 2026, time.September, 5, 9, 0))
	if m := requireOne(t, f); !strings.Contains(m.Text, "Today, Sep 5, 2026") {
		t.Errorf("due text = %q", m.Text)
	}
	f.notifier.reset()
	run(t, f, at(t, "Europe/Kyiv", 2026, time.September, 6, 9, 0))
	if m := requireOne(t, f); !strings.Contains(m.Text, "September 2026") || !strings.Contains(m.Text, "1 day overdue") {
		t.Errorf("overdue text = %q", m.Text)
	}
}

func TestOnboardingAfterDueDayDoesNotTrackCurrentMonth(t *testing.T) {
	// Onboarded on Sep 20 with rent day 5: September's due date already
	// passed, so neither August nor September is tracked; October is the
	// first period that produces reminders.
	f := newFixture(t, domain.LangEN, rentOnly(5, 3, 9))
	f.onboardedOn(2026, time.September, 20)
	run(t, f, at(t, "Europe/Kyiv", 2026, time.September, 20, 9, 0))
	run(t, f, at(t, "Europe/Kyiv", 2026, time.September, 21, 9, 0))
	requireNone(t, f)
	if f.log.count() != 0 {
		t.Error("ledger must stay empty for untracked months")
	}

	run(t, f, at(t, "Europe/Kyiv", 2026, time.October, 2, 9, 0))
	m := requireOne(t, f)
	if !strings.Contains(m.Text, "October 2026") || !strings.Contains(m.Text, "due in 3 days") {
		t.Errorf("text = %q", m.Text)
	}
	// Once tracked, a period goes overdue like any other.
	f.notifier.reset()
	run(t, f, at(t, "Europe/Kyiv", 2026, time.October, 7, 9, 0))
	m = requireOne(t, f)
	if !strings.Contains(m.Text, "October 2026") || !strings.Contains(m.Text, "2 days overdue") {
		t.Errorf("text = %q", m.Text)
	}
}

func TestOnboardingOnTheDueDayIsTracked(t *testing.T) {
	f := newFixture(t, domain.LangEN, rentOnly(5, 3, 9))
	f.onboardedOn(2026, time.September, 5)
	run(t, f, at(t, "Europe/Kyiv", 2026, time.September, 5, 9, 0))
	if m := requireOne(t, f); !strings.Contains(m.Text, "Today, Sep 5, 2026") {
		t.Errorf("text = %q", m.Text)
	}
}

func TestUserWithoutCreatedAtIsTrackedFromTheBeginning(t *testing.T) {
	// No registration date known (zero CreatedAt): every period is
	// evaluated, so the unpaid previous month is overdue.
	f := newFixture(t, domain.LangEN, rentOnly(1, 0, 9))
	run(t, f, at(t, "Europe/Kyiv", 2026, time.September, 1, 9, 0))
	msgs := f.notifier.messages()
	if len(msgs) != 2 {
		t.Fatalf("sent %d messages, want 2 (August overdue + September due): %+v", len(msgs), msgs)
	}
	if !strings.Contains(msgs[0].Text, "August 2026") || !strings.Contains(msgs[0].Text, "overdue") {
		t.Errorf("first message = %q, want August overdue", msgs[0].Text)
	}
}

func TestShutdownWaitsForInFlightDelivery(t *testing.T) {
	// SIGTERM arrives while a reminder is inside Send. The delivery must
	// finish and reach the ledger; otherwise the next start would find the
	// stage unsent and deliver it a second time.
	f := newFixture(t, domain.LangEN, rentOnly(1, 0, 9))
	f.onboardedOn(2026, time.August, 15)
	now := at(t, "Europe/Kyiv", 2026, time.September, 1, 9, 0)
	f.sched.now = func() time.Time { return now }
	blocked := f.notifier.blockSends()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- f.sched.Run(ctx) }()

	select {
	case <-blocked:
	case <-time.After(5 * time.Second):
		t.Fatal("Send never started")
	}
	cancel()
	// Run cannot return while the delivery is still inside Send.
	select {
	case err := <-done:
		t.Fatalf("Run returned %v while a delivery was in flight", err)
	case <-time.After(50 * time.Millisecond):
	}
	f.notifier.release()

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Run returned %v, want nil", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not return after the delivery finished")
	}
	sept := domain.Period{Year: 2026, Month: time.September}
	if got := len(f.notifier.messages()); got != 1 {
		t.Fatalf("sent %d messages, want 1", got)
	}
	if !f.log.sent[logKey(1, domain.ReminderRent, sept, domain.StageDue)] {
		t.Fatal("ledger lost the entry of a message delivered during shutdown")
	}

	// The next start finds the stage in the ledger and stays quiet.
	run(t, f, now.Add(time.Minute))
	if got := len(f.notifier.messages()); got != 1 {
		t.Errorf("after restart sent %d messages in total, want 1 (no duplicate)", got)
	}
}

func TestLedgerWrittenWhenCancelledBetweenSendAndMarkSent(t *testing.T) {
	// The cancellation lands exactly between a successful Send and MarkSent.
	// The ledger fake honours ctx like pgx does, so a MarkSent on the
	// scheduler's own ctx would fail and the reminder would be re-sent.
	f := newFixture(t, domain.LangEN, rentOnly(1, 0, 9))
	f.onboardedOn(2026, time.August, 15)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	f.sched.n = cancelAfterSend{inner: f.notifier, cancel: cancel}

	now := at(t, "Europe/Kyiv", 2026, time.September, 1, 9, 0)
	if err := f.sched.RunOnce(ctx, now); err != nil {
		t.Fatalf("RunOnce: %v", err)
	}
	if ctx.Err() == nil {
		t.Fatal("test wiring: the notifier did not cancel ctx")
	}
	sept := domain.Period{Year: 2026, Month: time.September}
	if !f.log.sent[logKey(1, domain.ReminderRent, sept, domain.StageDue)] {
		t.Fatal("ledger entry missing after a cancellation between Send and MarkSent")
	}

	// A later pass (the next start) must not deliver the same stage again.
	f.sched.n = f.notifier
	run(t, f, now.Add(15*time.Minute))
	if got := len(f.notifier.messages()); got != 1 {
		t.Errorf("sent %d messages in total, want 1", got)
	}
}

func TestDeliveryDoesNotStartOnCancelledContext(t *testing.T) {
	// A shutdown observed before the send starts aborts the delivery: no
	// message, no ledger entry, and the error carries the cancellation.
	f := newFixture(t, domain.LangEN, rentOnly(1, 0, 9))
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	sept := domain.Period{Year: 2026, Month: time.September}
	err := f.sched.deliver(ctx, f.users.users[0], f.users.users[0], domain.ReminderRent, sept, domain.StageDue, "text", nil)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("deliver error = %v, want context.Canceled", err)
	}
	requireNone(t, f)
	if f.log.count() != 0 {
		t.Error("nothing may be logged when the delivery did not start")
	}
}

// cancelAfterSend is a Notifier that cancels a context right after a
// successful Send, reproducing a shutdown that lands between the Telegram
// round-trip and the ledger write.
type cancelAfterSend struct {
	inner  domain.Notifier
	cancel context.CancelFunc
}

func (c cancelAfterSend) Send(ctx context.Context, chatID int64, text string, buttons [][]domain.InlineButton) error {
	if err := c.inner.Send(ctx, chatID, text, buttons); err != nil {
		return err
	}
	c.cancel()
	return nil
}

// TestRemindersGoToWhoRecords: the superuser and the administrators of the
// home get its reminders, each in their language and with a ledger of
// their own; observers, blocked and removed members do not.
func TestRemindersGoToWhoRecords(t *testing.T) {
	f := newFixture(t, domain.LangEN, rentOnly(1, 3, 9))
	f.onboardedOn(2026, time.August, 15)
	f.users.users = append(f.users.users,
		&domain.User{ID: 2, TelegramID: 43, ChatID: 200, Language: domain.LangUK, Onboarded: true, Role: domain.RoleAdmin, HomeID: 1},
		&domain.User{ID: 3, TelegramID: 44, ChatID: 300, Language: domain.LangEN, Onboarded: true, Role: domain.RoleObserver, HomeID: 1},
		&domain.User{ID: 4, TelegramID: 45, ChatID: 400, Language: domain.LangEN, Onboarded: true, Role: domain.RoleAdmin, HomeID: 1, Blocked: true},
		&domain.User{ID: 5, TelegramID: 46, ChatID: 500, Language: domain.LangEN, Onboarded: true, Role: domain.RoleAdmin, HomeID: 1,
			RemovedAt: time.Date(2026, 8, 1, 0, 0, 0, 0, time.UTC)},
	)
	run(t, f, at(t, "Europe/Kyiv", 2026, time.August, 29, 10, 0))
	msgs := f.notifier.messages()
	if len(msgs) != 2 || msgs[0].ChatID != 100 || msgs[1].ChatID != 200 {
		t.Fatalf("sent = %+v, want the superuser and the administrator", msgs)
	}
	if strings.Contains(msgs[1].Text, "Rent") || !strings.Contains(msgs[0].Text, "Rent") {
		t.Errorf("each in their language: %q / %q", msgs[0].Text, msgs[1].Text)
	}
	// The next pass sends nothing again: both ledgers have it.
	f.notifier.reset()
	run(t, f, at(t, "Europe/Kyiv", 2026, time.August, 29, 11, 0))
	requireNone(t, f)
}
