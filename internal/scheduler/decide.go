package scheduler

import (
	"time"

	"github.com/Octanium91/home-bot-go/internal/domain"
)

// This file holds the pure, I/O-free decision rules of the scheduler so they
// can be unit-tested with plain dates. Every function takes "today" as
// midnight of the user's local date in the user's location and compares
// calendar dates (year / month / day), never instants, so daylight-saving
// shifts cannot move a reminder to a neighbouring day.

// rentStages returns the rent reminder stages that apply on today for the
// given period, in the order they should be sent. The result contains at
// most one element:
//
//   - StageBefore when today is exactly RentRemindDays before the due date
//     (only when RentRemindDays > 0);
//   - StageDue when today is the due date;
//   - OverdueStage(today) for every day after the due date (sent daily until
//     the rent is recorded as paid; the caller checks the payment).
//
// The due date is HomeSettings.RentDueDate, which clamps RentDay into the
// month ("31" means the last day of a 30-day month).
func rentStages(settings *domain.HomeSettings, loc *time.Location, today time.Time, period domain.Period) []domain.ReminderStage {
	due := settings.RentDueDate(period, loc)
	return stagesFor(due, settings.RentRemindDays, today, true)
}

// meterStages returns the meter reminder stages that apply on today for the
// given period. Meters have no overdue stage: the specification asks for a
// reminder N days before the submission date and on the date itself.
func meterStages(settings *domain.HomeSettings, loc *time.Location, today time.Time, period domain.Period) []domain.ReminderStage {
	due := settings.MeterDueDate(period, loc)
	return stagesFor(due, settings.MeterRemindDays, today, false)
}

// utilityStages returns the utilities reminder that applies on today for
// the bills of period: StageDue from their due day (the day after when the
// bot was down), then UtilityRepeatStage of every UtilitiesRepeatDays-th
// day after it. Only the month before the current one is evaluated (the
// caller), so the reminder ends with the month after the due day. None
// without a utilities day.
func utilityStages(settings *domain.HomeSettings, loc *time.Location, today time.Time, period domain.Period) []domain.ReminderStage {
	due := settings.UtilitiesDueDate(period, loc)
	if due.IsZero() {
		return nil
	}
	days := daysBetween(due, today)
	if days < 0 {
		return nil
	}
	every := settings.UtilitiesRepeatDays
	if every <= 0 {
		every = domain.DefaultUtilitiesRepeat
	}
	if k := days / every; k > 0 {
		return []domain.ReminderStage{domain.UtilityRepeatStage(due.AddDate(0, 0, k*every))}
	}
	return []domain.ReminderStage{domain.StageDue}
}

// trackingSince returns local midnight (in loc) of the day the user first
// talked to the bot: the earliest day the bot can know anything about the
// tenancy, and the lower bound of when the onboarding wizard completed. Rent
// periods due before that day are not tracked (see rentTracked). A user
// without CreatedAt yields the zero time, which rentTracked treats as
// "tracked from the beginning of time" so every period stays evaluated.
func trackingSince(u *domain.User, loc *time.Location) time.Time {
	if u.CreatedAt.IsZero() {
		return time.Time{}
	}
	return dateOf(u.CreatedAt.In(loc))
}

// rentTracked reports whether the rent of period is tracked for a user whose
// tracking started on since (a local midnight, see trackingSince). A period
// whose due date lies before that day predates the bot's knowledge of the
// tenancy: the specification starts the reminders with onboarding, so such a
// month is never declared overdue just because no payment row exists for it.
// A period due on since itself is tracked (the user is told that today is
// the payment day), and so is every later one. The zero since tracks every
// period.
func rentTracked(settings *domain.HomeSettings, loc *time.Location, since time.Time, period domain.Period) bool {
	if since.IsZero() {
		return true
	}
	return daysBetween(since, settings.RentDueDate(period, loc)) >= 0
}

// stagesFor is the rule shared by rent and meters. due and today are local
// midnights; withOverdue enables the daily overdue stage.
func stagesFor(due time.Time, remindDays int, today time.Time, withOverdue bool) []domain.ReminderStage {
	var out []domain.ReminderStage
	if remindDays > 0 && sameDate(today, due.AddDate(0, 0, -remindDays)) {
		out = append(out, domain.StageBefore)
	}
	if sameDate(today, due) {
		out = append(out, domain.StageDue)
	}
	if withOverdue && daysBetween(due, today) > 0 {
		out = append(out, domain.OverdueStage(today))
	}
	return out
}

// dateOf truncates t to midnight of its calendar date in t's location.
func dateOf(t time.Time) time.Time {
	y, m, d := t.Date()
	return time.Date(y, m, d, 0, 0, 0, 0, t.Location())
}

// sameDate reports whether a and b fall on the same calendar date. Both are
// compared in their own location, which for the scheduler is always the
// user's location.
func sameDate(a, b time.Time) bool {
	ay, am, ad := a.Date()
	by, bm, bd := b.Date()
	return ay == by && am == bm && ad == bd
}

// daysBetween returns the number of whole calendar days from a to b
// (negative when b is before a). The calculation re-creates both dates in
// UTC so that a DST transition (a 23- or 25-hour day) does not skew the
// division by 24h.
func daysBetween(a, b time.Time) int {
	ay, am, ad := a.Date()
	by, bm, bd := b.Date()
	ua := time.Date(ay, am, ad, 0, 0, 0, 0, time.UTC)
	ub := time.Date(by, bm, bd, 0, 0, 0, 0, time.UTC)
	return int(ub.Sub(ua).Hours() / 24)
}

// daysUntil returns how many whole days remain from today until due
// (positive when due is in the future).
func daysUntil(today, due time.Time) int {
	return daysBetween(today, due)
}

// isOverdueStage reports whether the stage is one of the daily overdue keys
// produced by domain.OverdueStage.
func isOverdueStage(stage domain.ReminderStage) bool {
	return len(stage) > len(domain.StageOverdue) && stage[:len(domain.StageOverdue)] == domain.StageOverdue
}
