package service

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/Octanium91/home-bot-go/internal/domain"
)

func rentSettings(userID int64, day, remind int) *domain.HomeSettings {
	return &domain.HomeSettings{UserID: userID, RentAmount: 1200000, RentCurrency: domain.CurrencyUAH, RentEnabled: true,
		RentDay: day, RentRemindDays: remind, MeterDay: 31, MeterRemindDays: 3, NotifyHour: 9}
}

func TestRentStatus(t *testing.T) {
	loc := kyiv(t)
	cases := []struct {
		name   string
		tz     string
		day    int
		period domain.Period
		now    time.Time
		paid   bool
		// registered is the user's CreatedAt; zero means longAgo.
		registered time.Time
		wantDue    string // "2006-01-02" in the user's zone
		wantUntil  int
		wantOver   int
		wantNA     bool
	}{
		{
			name: "month before registration is not tracked", tz: "Europe/Kyiv", day: 5,
			period: period(2026, time.September), now: at(t, loc, "2026-10-15 10:00"),
			registered: at(t, loc, "2026-10-15 09:30"),
			wantDue:    "2026-09-05", wantNA: true,
		},
		{
			name: "current month due before registration is not tracked", tz: "Europe/Kyiv", day: 5,
			period: period(2026, time.October), now: at(t, loc, "2026-10-15 10:00"),
			registered: at(t, loc, "2026-10-15 09:30"),
			wantDue:    "2026-10-05", wantNA: true,
		},
		{
			name: "period due on the registration day is tracked (due today)", tz: "Europe/Kyiv", day: 5,
			period: period(2026, time.October), now: at(t, loc, "2026-10-05 10:00"),
			registered: at(t, loc, "2026-10-05 09:30"),
			wantDue:    "2026-10-05",
		},
		{
			name: "period due after registration is tracked and counts overdue days", tz: "Europe/Kyiv", day: 5,
			period: period(2026, time.October), now: at(t, loc, "2026-10-15 10:00"),
			registered: at(t, loc, "2026-10-03 09:30"),
			wantDue:    "2026-10-05", wantOver: 10,
		},
		{
			name: "registration before the previous month's due day keeps it tracked", tz: "Europe/Kyiv", day: 5,
			period: period(2026, time.September), now: at(t, loc, "2026-10-15 10:00"),
			registered: at(t, loc, "2026-09-03 09:30"),
			wantDue:    "2026-09-05", wantOver: 40,
		},
		{
			name: "registration after the previous month's due day drops it", tz: "Europe/Kyiv", day: 5,
			period: period(2026, time.September), now: at(t, loc, "2026-10-15 10:00"),
			registered: at(t, loc, "2026-09-20 09:30"),
			wantDue:    "2026-09-05", wantNA: true,
		},
		{
			name: "registration day decided in the user's zone (Kyiv already on Oct 1)", tz: "Europe/Kyiv", day: 30,
			period: period(2026, time.September), now: at(t, loc, "2026-10-15 10:00"),
			// 22:30 UTC on Sep 30 is 01:30 on Oct 1 in Kyiv: the Sep 30 due
			// date lies before the registration day.
			registered: time.Date(2026, time.September, 30, 22, 30, 0, 0, time.UTC),
			wantDue:    "2026-09-30", wantNA: true,
		},
		{
			name: "same instant registers a UTC user on Sep 30, so Sep 30 is tracked", tz: "UTC", day: 30,
			period: period(2026, time.September), now: time.Date(2026, time.October, 15, 10, 0, 0, 0, time.UTC),
			registered: time.Date(2026, time.September, 30, 22, 30, 0, 0, time.UTC),
			wantDue:    "2026-09-30", wantOver: 15,
		},
		{
			name: "registration time after now (clock skew) disables the rule", tz: "Europe/Kyiv", day: 5,
			period: period(2026, time.September), now: at(t, loc, "2026-10-15 10:00"),
			registered: at(t, loc, "2026-10-16 00:00"),
			wantDue:    "2026-09-05", wantOver: 40,
		},
		{
			name: "paid rent of an untracked month is still paid", tz: "Europe/Kyiv", day: 5,
			period: period(2026, time.September), now: at(t, loc, "2026-10-15 10:00"), paid: true,
			registered: at(t, loc, "2026-10-15 09:30"),
			wantDue:    "2026-09-05", wantNA: true,
		},
		{
			name: "due day 31 clamps to Feb 28", tz: "Europe/Kyiv", day: 31,
			period: period(2026, time.February), now: at(t, loc, "2026-02-20 12:00"),
			wantDue: "2026-02-28", wantUntil: 8,
		},
		{
			name: "due day 31 clamps to Feb 29 in a leap year", tz: "Europe/Kyiv", day: 31,
			period: period(2028, time.February), now: at(t, loc, "2028-02-29 09:00"),
			wantDue: "2028-02-29",
		},
		{
			name: "due day 31 in February overdue in March", tz: "Europe/Kyiv", day: 31,
			period: period(2026, time.February), now: at(t, loc, "2026-03-02 08:00"),
			wantDue: "2026-02-28", wantOver: 2,
		},
		{
			name: "due today", tz: "Europe/Kyiv", day: 5,
			period: period(2026, time.March), now: at(t, loc, "2026-03-05 23:59"),
			wantDue: "2026-03-05",
		},
		{
			name: "overdue counted in the user's zone (Kyiv already on next day)", tz: "Europe/Kyiv", day: 28,
			period: period(2026, time.February),
			// 22:30 UTC on the 28th is 00:30 on Mar 1 in Kyiv -> one day overdue.
			now:     time.Date(2026, time.February, 28, 22, 30, 0, 0, time.UTC),
			wantDue: "2026-02-28", wantOver: 1,
		},
		{
			name: "same instant is still due today for a UTC user", tz: "UTC", day: 28,
			period:  period(2026, time.February),
			now:     time.Date(2026, time.February, 28, 22, 30, 0, 0, time.UTC),
			wantDue: "2026-02-28",
		},
		{
			name: "paid rent is never overdue", tz: "Europe/Kyiv", day: 1,
			period: period(2026, time.March), now: at(t, loc, "2026-03-20 10:00"), paid: true,
			wantDue: "2026-03-01",
		},
		{
			name: "remind window crossing the month boundary (due 1st, now 28th of previous month)", tz: "Europe/Kyiv", day: 1,
			period: period(2026, time.October), now: at(t, loc, "2026-09-28 10:00"),
			wantDue: "2026-10-01", wantUntil: 3,
		},
		{
			name: "counting across the DST switch", tz: "Europe/Kyiv", day: 30,
			period: period(2026, time.March), now: at(t, loc, "2026-03-28 10:00"),
			wantDue: "2026-03-30", wantUntil: 2,
		},
		{
			name: "long overdue previous month", tz: "Europe/Kyiv", day: 10,
			period: period(2026, time.August), now: at(t, loc, "2026-09-15 10:00"),
			wantDue: "2026-08-10", wantOver: 36,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			repos := newRepos()
			svc := NewRent(repos)
			registered := tc.registered
			if registered.IsZero() {
				registered = longAgo
			}
			user := seedUserRegistered(t, repos, tc.tz, registered)
			settings := rentSettings(user.ID, tc.day, 3)
			if tc.paid {
				seedRent(t, repos, user.ID, tc.period, settings.RentAmount, settings.RentCurrency, tc.now)
			}

			st, err := svc.Status(ctx, user, settings, tc.period, tc.now)
			if err != nil {
				t.Fatalf("Status: %v", err)
			}
			if got := st.DueDate.Format("2006-01-02"); got != tc.wantDue {
				t.Errorf("DueDate = %s, want %s", got, tc.wantDue)
			}
			if st.DueDate.Location().String() != user.Location().String() || st.DueDate.Hour() != 0 {
				t.Errorf("DueDate must be local midnight, got %v", st.DueDate)
			}
			if st.DaysUntilDue != tc.wantUntil {
				t.Errorf("DaysUntilDue = %d, want %d", st.DaysUntilDue, tc.wantUntil)
			}
			if st.DaysOverdue != tc.wantOver {
				t.Errorf("DaysOverdue = %d, want %d", st.DaysOverdue, tc.wantOver)
			}
			if st.NotApplicable != tc.wantNA {
				t.Errorf("NotApplicable = %v, want %v", st.NotApplicable, tc.wantNA)
			}
			if st.Paid != tc.paid {
				t.Errorf("Paid = %v, want %v", st.Paid, tc.paid)
			}
			if st.Amount != settings.Rent() {
				t.Errorf("Amount = %v, want %v", st.Amount, settings.Rent())
			}
			if st.Overdue() != (tc.wantOver > 0 && !tc.paid) {
				t.Errorf("Overdue() = %v", st.Overdue())
			}
			if st.DueToday() != (tc.wantUntil == 0 && tc.wantOver == 0) {
				t.Errorf("DueToday() = %v", st.DueToday())
			}
		})
	}
}

func TestRentApplicable(t *testing.T) {
	loc := kyiv(t)
	svc := NewRent(newRepos())
	now := at(t, loc, "2026-10-15 10:00")
	sep, oct, nov := period(2026, time.September), period(2026, time.October), period(2026, time.November)

	// Registered on Oct 15 with rent day 5: nothing due before Oct 15 is
	// tracked, so the first tracked period is November.
	user := &domain.User{Timezone: "Europe/Kyiv", CreatedAt: at(t, loc, "2026-10-15 09:00")}
	day5 := rentSettings(1, 5, 3)
	for p, want := range map[domain.Period]bool{sep.Prev(): false, sep: false, oct: false, nov: true} {
		if got := svc.Applicable(user, day5, p, now); got != want {
			t.Errorf("Applicable(registered Oct 15, rent day 5, %s) = %v, want %v", p, got, want)
		}
	}
	// With rent day 20 the October due date is after registration: tracked.
	day20 := rentSettings(1, 20, 3)
	for p, want := range map[domain.Period]bool{sep: false, oct: true, nov: true} {
		if got := svc.Applicable(user, day20, p, now); got != want {
			t.Errorf("Applicable(registered Oct 15, rent day 20, %s) = %v, want %v", p, got, want)
		}
	}
	// Registered on the due day itself: tracked.
	sameDay := &domain.User{Timezone: "Europe/Kyiv", CreatedAt: at(t, loc, "2026-10-05 23:59")}
	if !svc.Applicable(sameDay, day5, oct, now) {
		t.Errorf("a period due on the registration day must be tracked")
	}
	// No registration time known (fixtures, imported rows): everything is tracked.
	if !svc.Applicable(&domain.User{Timezone: "Europe/Kyiv"}, day5, sep.Prev(), now) {
		t.Errorf("zero CreatedAt must track every period")
	}
	if !svc.Applicable(nil, day5, sep.Prev(), now) || !svc.Applicable(user, nil, sep.Prev(), now) {
		t.Errorf("nil user / settings must track every period")
	}
	// A registration time after now means the clocks disagree: track everything.
	future := &domain.User{Timezone: "Europe/Kyiv", CreatedAt: at(t, loc, "2026-10-16 00:00")}
	if !svc.Applicable(future, day5, sep, now) {
		t.Errorf("future CreatedAt must disable the rule")
	}
	// The registration day is compared in the user's zone: 22:30 UTC on
	// Sep 30 is already Oct 1 in Kyiv but still Sep 30 for a UTC user, so a
	// rent due on Sep 30 is tracked only for the latter.
	edge := time.Date(2026, time.September, 30, 22, 30, 0, 0, time.UTC)
	day30 := rentSettings(1, 30, 3)
	if svc.Applicable(&domain.User{Timezone: "Europe/Kyiv", CreatedAt: edge}, day30, sep, now) {
		t.Errorf("Kyiv user registered on Oct 1 must not track a rent due Sep 30")
	}
	if !svc.Applicable(&domain.User{Timezone: "UTC", CreatedAt: edge}, day30, sep, now) {
		t.Errorf("UTC user registered on Sep 30 must track a rent due Sep 30")
	}
}

func TestRentStatusValidation(t *testing.T) {
	ctx := context.Background()
	repos := newRepos()
	svc := NewRent(repos)
	user := seedUser(t, repos, "Europe/Kyiv")
	settings := rentSettings(user.ID, 1, 3)

	if _, err := svc.Status(ctx, user, settings, domain.Period{}, time.Now()); ValidationReason(err) != ReasonPeriod {
		t.Fatalf("zero period: %v", err)
	}
	if _, err := svc.Status(ctx, nil, settings, period(2026, 1), time.Now()); ValidationReason(err) != ReasonUser {
		t.Fatalf("nil user: %v", err)
	}
	repos.Payments.(*fakePayments).err = errors.New("db down")
	if _, err := svc.Status(ctx, user, settings, period(2026, 1), time.Now()); err == nil || !errors.Is(err, repos.Payments.(*fakePayments).err) {
		t.Fatalf("repository error must be wrapped, got %v", err)
	}
}

func TestRentRemindDateCrossesMonth(t *testing.T) {
	loc := kyiv(t)
	svc := NewRent(newRepos())
	settings := rentSettings(1, 1, 3)
	got := svc.RemindDate(settings, period(2026, time.October), loc)
	if want := at(t, loc, "2026-09-28 00:00"); !got.Equal(want) {
		t.Fatalf("RemindDate = %v, want %v", got, want)
	}
	// Due day 31 in February with 3 reminder days -> Feb 25.
	got = svc.RemindDate(rentSettings(1, 31, 3), period(2026, time.February), loc)
	if want := at(t, loc, "2026-02-25 00:00"); !got.Equal(want) {
		t.Fatalf("RemindDate Feb = %v, want %v", got, want)
	}
	if !svc.DueDate(settings, period(2026, time.October), loc).Equal(at(t, loc, "2026-10-01 00:00")) {
		t.Fatalf("DueDate wrong")
	}
}

func TestRentUpcoming(t *testing.T) {
	loc := kyiv(t)
	sep := period(2026, time.September)
	oct := period(2026, time.October)
	cases := []struct {
		name string
		day  int // rent day; 0 means 1
		paid []domain.Period
		now  time.Time
		// registered is the user's CreatedAt; zero means longAgo.
		registered time.Time
		wantPeriod domain.Period
		wantPaid   bool
		wantOver   int
		wantUntil  int
	}{
		{
			// A fresh user must never be told that a month the bot never
			// managed is weeks overdue: rents due before registration are
			// skipped and the first tracked month (November) is shown.
			name: "onboarded on the 15th with rent day 5: next month, never the previous one", day: 5,
			now: at(t, loc, "2026-10-15 10:00"), registered: at(t, loc, "2026-10-15 09:30"),
			wantPeriod: oct.Next(), wantUntil: 21,
		},
		{
			name: "onboarded on the 15th, next month paid: its paid status, not the untracked current month", day: 5,
			paid: []domain.Period{oct.Next()},
			now:  at(t, loc, "2026-10-15 10:00"), registered: at(t, loc, "2026-10-15 09:30"),
			wantPeriod: oct.Next(), wantPaid: true, wantUntil: 21,
		},
		{
			name: "payments for untracked months do not make them reappear", day: 5,
			paid: []domain.Period{sep, oct, oct.Next()},
			now:  at(t, loc, "2026-10-15 10:00"), registered: at(t, loc, "2026-10-15 09:30"),
			wantPeriod: oct.Next(), wantPaid: true, wantUntil: 21,
		},
		{
			name: "onboarded on the 3rd with rent day 5: the current month is tracked and overdue", day: 5,
			now: at(t, loc, "2026-10-15 10:00"), registered: at(t, loc, "2026-10-03 09:30"),
			wantPeriod: oct, wantOver: 10,
		},
		{
			name: "registered before the previous month's due day: it stays overdue", day: 5,
			now: at(t, loc, "2026-10-15 10:00"), registered: at(t, loc, "2026-09-03 09:30"),
			wantPeriod: sep, wantOver: 40,
		},
		{
			name: "previous month unpaid wins (overdue)",
			now:  at(t, loc, "2026-09-15 10:00"), wantPeriod: sep.Prev(), wantOver: 45,
		},
		{
			name: "current month unpaid", paid: []domain.Period{sep.Prev()},
			now: at(t, loc, "2026-09-15 10:00"), wantPeriod: sep, wantOver: 14,
		},
		{
			name: "current unpaid but not yet due", day: 15, paid: []domain.Period{period(2026, time.July)},
			now: at(t, loc, "2026-08-10 10:00"), wantPeriod: period(2026, time.August), wantUntil: 5,
		},
		{
			name: "current unpaid and overdue while next is still far away", paid: []domain.Period{sep.Prev()},
			now: at(t, loc, "2026-09-30 10:00"), wantPeriod: sep, wantOver: 29,
		},
		{
			name: "next month within remind window", paid: []domain.Period{sep.Prev(), sep},
			now: at(t, loc, "2026-09-28 10:00"), wantPeriod: sep.Next(), wantUntil: 3,
		},
		{
			name: "everything paid returns the current (paid) month", paid: []domain.Period{sep.Prev(), sep, sep.Next()},
			now: at(t, loc, "2026-09-28 10:00"), wantPeriod: sep, wantPaid: true,
		},
		{
			name: "current month decided in the user's zone (UTC still August)", paid: []domain.Period{period(2026, time.August)},
			// 22:00 UTC Aug 31 = 01:00 Sep 1 Kyiv -> current period is September, due today.
			now: time.Date(2026, time.August, 31, 22, 0, 0, 0, time.UTC), wantPeriod: sep,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			repos := newRepos()
			svc := NewRent(repos)
			registered := tc.registered
			if registered.IsZero() {
				registered = longAgo
			}
			user := seedUserRegistered(t, repos, "Europe/Kyiv", registered)
			day := tc.day
			if day == 0 {
				day = 1
			}
			settings := rentSettings(user.ID, day, 3)
			for _, p := range tc.paid {
				seedRent(t, repos, user.ID, p, settings.RentAmount, settings.RentCurrency, tc.now)
			}
			st, err := svc.Upcoming(ctx, user, settings, tc.now)
			if err != nil {
				t.Fatalf("Upcoming: %v", err)
			}
			if st.Period != tc.wantPeriod {
				t.Errorf("Period = %s, want %s", st.Period, tc.wantPeriod)
			}
			if st.NotApplicable {
				t.Errorf("Upcoming must never return an untracked period: %+v", st)
			}
			if st.Paid != tc.wantPaid {
				t.Errorf("Paid = %v, want %v", st.Paid, tc.wantPaid)
			}
			if st.DaysOverdue != tc.wantOver {
				t.Errorf("DaysOverdue = %d, want %d", st.DaysOverdue, tc.wantOver)
			}
			if st.DaysUntilDue != tc.wantUntil {
				t.Errorf("DaysUntilDue = %d, want %d", st.DaysUntilDue, tc.wantUntil)
			}
		})
	}
}

func TestRentMarkPaid(t *testing.T) {
	ctx := context.Background()
	repos := newRepos()
	svc := NewRent(repos)
	fixed := time.Date(2026, time.September, 3, 12, 0, 0, 0, time.UTC)
	svc.now = func() time.Time { return fixed }
	user := seedUser(t, repos, "Europe/Kyiv")
	settings := rentSettings(user.ID, 1, 3)
	p := period(2026, time.September)

	pay, err := svc.MarkPaid(ctx, user, settings, p, 0, "")
	if err != nil {
		t.Fatalf("MarkPaid: %v", err)
	}
	if pay.ID == 0 || pay.Kind != domain.PaymentRent || pay.Category != "rent" {
		t.Fatalf("payment fields wrong: %+v", pay)
	}
	if pay.Amount != settings.RentAmount || pay.Currency != settings.RentCurrency {
		t.Fatalf("amount must default to the configured rent: %+v", pay)
	}
	if pay.Source != domain.SourceManual || !pay.PaidAt.Equal(fixed) || pay.Period != p {
		t.Fatalf("defaults wrong: %+v", pay)
	}
	if paid, _ := svc.IsPaid(ctx, user.ID, p); !paid {
		t.Fatalf("IsPaid must be true after MarkPaid")
	}

	// Pressing "Paid" a second time must be refused.
	_, err = svc.MarkPaid(ctx, user, settings, p, 0, domain.SourceReminder)
	if ValidationReason(err) != ReasonAlreadyPaid || !errors.Is(err, domain.ErrValidation) {
		t.Fatalf("duplicate MarkPaid = %v, want reason %q", err, ReasonAlreadyPaid)
	}
	all, _ := repos.Payments.List(ctx, domain.PaymentFilter{UserID: user.ID, From: p, To: p})
	if len(all) != 1 {
		t.Fatalf("duplicate created a second row: %d rows", len(all))
	}

	// Explicit amount and source for another period.
	pay2, err := svc.MarkPaid(ctx, user, settings, p.Next(), 999, domain.SourceReminder)
	if err != nil {
		t.Fatalf("MarkPaid explicit: %v", err)
	}
	if pay2.Amount != 999 || pay2.Source != domain.SourceReminder {
		t.Fatalf("explicit values ignored: %+v", pay2)
	}

	// Validation.
	if _, err := svc.MarkPaid(ctx, user, settings, p.AddMonths(2), -5, ""); ValidationReason(err) != ReasonAmount {
		t.Errorf("negative amount: %v", err)
	}
	if _, err := svc.MarkPaid(ctx, user, settings, domain.Period{}, 0, ""); ValidationReason(err) != ReasonPeriod {
		t.Errorf("zero period: %v", err)
	}
	if _, err := svc.MarkPaid(ctx, user, settings, p.AddMonths(2), 0, "carrier-pigeon"); ValidationReason(err) != ReasonSource {
		t.Errorf("bad source: %v", err)
	}
	bad := rentSettings(user.ID, 1, 3)
	bad.RentCurrency = "XXX"
	if _, err := svc.MarkPaid(ctx, user, bad, p.AddMonths(2), 0, ""); ValidationReason(err) != ReasonCurrency {
		t.Errorf("bad currency: %v", err)
	}
}
