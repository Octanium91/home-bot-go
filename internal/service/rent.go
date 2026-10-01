package service

import (
	"context"
	"fmt"
	"time"

	"github.com/Octanium91/home-bot-go/internal/domain"
	"github.com/Octanium91/home-bot-go/internal/journal"
)

// Rent implements the rent payment rules: due dates, overdue counting and
// "Paid" confirmations.
type Rent struct {
	repos *domain.Repositories
	// now is overridable in tests.
	now func() time.Time
}

// NewRent creates the Rent service.
func NewRent(repos *domain.Repositories) *Rent {
	return &Rent{repos: repos, now: time.Now}
}

// Status describes the rent of one period relative to a point in time.
type Status struct {
	// Period is the month the rent covers.
	Period domain.Period
	// DueDate is local midnight of the due day in the user's time zone
	// (the configured day clamped into the month, so "31" works in February).
	DueDate time.Time
	// Paid is true when a rent payment for Period exists.
	Paid bool
	// DaysOverdue is the number of calendar days since DueDate; 0 when the
	// rent is paid or not yet due.
	DaysOverdue int
	// DaysUntilDue is the number of calendar days until DueDate; 0 when the
	// rent is due today or overdue.
	DaysUntilDue int
	// Amount is the configured rent.
	Amount domain.Money
	// NotApplicable is true for a period the bot does not track because it
	// ended before the user registered (see Rent.Applicable). Such a period
	// is never reported as overdue and Upcoming skips it.
	NotApplicable bool
}

// DueToday reports whether the due date is the current day.
func (s *Status) DueToday() bool { return s.DaysOverdue == 0 && s.DaysUntilDue == 0 }

// Overdue reports whether the rent is unpaid and past its due date.
func (s *Status) Overdue() bool { return !s.Paid && s.DaysOverdue > 0 }

// Applicable reports whether the rent of period p is tracked for the user: a
// period is tracked when its due date falls on or after the day the user
// registered with the bot (user.CreatedAt in the user's time zone). Rent
// that fell due before the bot existed predates its knowledge of the
// tenancy: it cannot know whether that rent was paid, and presenting such
// months as debts would tell a user who onboards on the 15th that the
// previous month is weeks overdue. A zero CreatedAt, or one after now
// (clock skew between the database and the bot), disables the rule so that
// every period is tracked.
//
// The scheduler applies the same rule to the rent reminders (rentTracked),
// so /pay and the reminders agree on which months exist.
func (r *Rent) Applicable(user *domain.User, settings *domain.HomeSettings, p domain.Period, now time.Time) bool {
	if user == nil || settings == nil || user.CreatedAt.IsZero() {
		return true
	}
	loc := user.Location()
	// Tracked from the later of the registration and the moment the rent
	// was switched on: an owned home that is rented now owes nothing for
	// the months before.
	registered := startOfDay(settings.RentTrackedSince(user.CreatedAt), loc)
	if registered.After(startOfDay(now, loc)) {
		return true
	}
	return daysBetween(registered, settings.RentDueDate(p, loc)) >= 0
}

// DueDate returns local midnight of the rent due day of p in loc.
func (r *Rent) DueDate(settings *domain.HomeSettings, p domain.Period, loc *time.Location) time.Time {
	return settings.RentDueDate(p, loc)
}

// RemindDate returns the day of the first ("before") reminder for p: the due
// date minus settings.RentRemindDays. It may fall into the previous month.
func (r *Rent) RemindDate(settings *domain.HomeSettings, p domain.Period, loc *time.Location) time.Time {
	return settings.RentDueDate(p, loc).AddDate(0, 0, -settings.RentRemindDays)
}

// IsPaid reports whether rent for the period was recorded.
func (r *Rent) IsPaid(ctx context.Context, userID int64, p domain.Period) (bool, error) {
	paid, err := r.repos.Payments.HasRentForPeriod(ctx, userID, p)
	if err != nil {
		return false, fmt.Errorf("check rent payment of user %d for %s: %w", userID, p, err)
	}
	return paid, nil
}

// Status computes the rent status of period p as seen at now. Day counting
// is done on calendar days in the user's time zone, so a payment due on the
// 28th becomes "1 day overdue" at local midnight of the 29th regardless of
// the server clock. A period the user is not tracked for (Applicable) comes
// back with NotApplicable set and no overdue days.
func (r *Rent) Status(ctx context.Context, user *domain.User, settings *domain.HomeSettings, p domain.Period, now time.Time) (*Status, error) {
	if user == nil || settings == nil {
		return nil, invalid(ReasonUser)
	}
	if p.IsZero() {
		return nil, invalid(ReasonPeriod)
	}
	paid, err := r.IsPaid(ctx, user.ID, p)
	if err != nil {
		return nil, err
	}
	return r.status(settings, user.Location(), p, now, paid, r.Applicable(user, settings, p, now)), nil
}

// status is the pure part of Status.
func (r *Rent) status(settings *domain.HomeSettings, loc *time.Location, p domain.Period, now time.Time, paid, applicable bool) *Status {
	due := settings.RentDueDate(p, loc)
	today := startOfDay(now, loc)
	st := &Status{
		Period:        p,
		DueDate:       due,
		Paid:          paid,
		Amount:        settings.Rent(),
		NotApplicable: !applicable,
	}
	switch d := daysBetween(today, due); {
	case d > 0:
		st.DaysUntilDue = d
	case d < 0 && !paid && applicable:
		st.DaysOverdue = -d
	}
	return st
}

// Upcoming returns the rent period the user should care about right now:
// the previous month when it is still unpaid (overdue), otherwise the
// current month when unpaid, otherwise the next month when unpaid. Periods
// the user is not tracked for (Applicable: those due before the user
// registered) are skipped and never returned as unpaid. When every tracked
// period is paid the (paid) status of the current month is returned, or of
// the first tracked period when the current month itself fell due before
// the user registered.
func (r *Rent) Upcoming(ctx context.Context, user *domain.User, settings *domain.HomeSettings, now time.Time) (*Status, error) {
	if user == nil || settings == nil {
		return nil, invalid(ReasonUser)
	}
	loc := user.Location()
	cur := domain.PeriodOf(now.In(loc))

	var current, fallback *Status
	for _, p := range []domain.Period{cur.Prev(), cur, cur.Next()} {
		st, err := r.Status(ctx, user, settings, p, now)
		if err != nil {
			return nil, err
		}
		if p == cur {
			current = st
		}
		if st.NotApplicable {
			continue
		}
		if !st.Paid {
			return st, nil
		}
		if p == cur || fallback == nil {
			fallback = st
		}
	}
	if fallback != nil {
		return fallback, nil
	}
	return current, nil
}

// MarkPaid records a rent payment for the period. amountMinor == 0 means
// "the configured rent"; source "" means manual. A second payment for the
// same period is refused with ReasonAlreadyPaid so that pressing "Paid"
// twice on a reminder cannot create duplicates, and a home that is not
// rented (an old reminder button) with ReasonRentOff.
func (r *Rent) MarkPaid(ctx context.Context, user *domain.User, settings *domain.HomeSettings, p domain.Period, amountMinor int64, source domain.PaymentSource) (*domain.Payment, error) {
	if user == nil || settings == nil {
		return nil, invalid(ReasonUser)
	}
	if !settings.TracksRent() {
		return nil, invalid(ReasonRentOff)
	}
	if p.IsZero() {
		return nil, invalid(ReasonPeriod)
	}
	if amountMinor == 0 {
		amountMinor = settings.RentAmount
	}
	if amountMinor <= 0 {
		return nil, invalid(ReasonAmount)
	}
	if !settings.RentCurrency.Valid() {
		return nil, invalid(ReasonCurrency)
	}
	source = defaultSource(source)
	if !validSource(source) {
		return nil, invalid(ReasonSource)
	}
	paid, err := r.IsPaid(ctx, user.ID, p)
	if err != nil {
		return nil, err
	}
	if paid {
		return nil, invalid(ReasonAlreadyPaid)
	}
	now := r.now()
	pay := &domain.Payment{
		UserID:    user.ID,
		Kind:      domain.PaymentRent,
		Category:  string(domain.PaymentRent),
		Amount:    amountMinor,
		Currency:  settings.RentCurrency,
		Period:    p,
		PaidAt:    now,
		Source:    source,
		CreatedBy: domain.ActorFrom(ctx),
		CreatedAt: now,
	}
	if err := r.repos.Payments.Create(ctx, pay); err != nil {
		return nil, fmt.Errorf("record rent payment of user %d for %s: %w", user.ID, p, err)
	}
	journal.Record(ctx, r.repos.Journal, domain.JournalEntry{
		UserID: user.ID, Category: domain.JournalFinance, Type: domain.EntryRentPaid, OccurredAt: now,
		Details: map[string]any{"payment_id": pay.ID, "amount": amountMinor, "currency": string(settings.RentCurrency),
			"period": p.String(), "source": string(source)},
	})
	return pay, nil
}
