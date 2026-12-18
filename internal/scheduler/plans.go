package scheduler

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/Octanium91/home-bot-go/internal/domain"
)

// plans.go reminds of the plans of the lists at their time
// (domain.HomeItem.Remind): a plan once on its day, a repeating one on each
// of its days up to its last, unless it is done that day (✅ on the
// reminder), skipped, or moved later (⏰). A pass runs every minute, apart
// from the 15-minute one of the rest. The reminder log keeps a reminder to
// one message: its stage is the plan, the day and the time it was due at,
// so a plan moved to another time, or put off, is told again.

const (
	// planEvery is how often the reminders of the plans are checked.
	planEvery = time.Minute
	// planLate is how late a reminder still goes out (the bot was down at
	// its time); later it is skipped, and the next day's comes.
	planLate = 3 * time.Hour
	// planClockTolerance is how far the wall clock may be from Telegram's.
	planClockTolerance = 2 * time.Minute
)

// SetServerTime gives the scheduler Telegram's time: the reminders of the
// plans wait while the wall clock does not agree with it (a clock that ran
// ahead would tell a whole evening at once). Nil: the wall clock is
// trusted.
func (s *Scheduler) SetServerTime(st *domain.ServerTime) { s.server = st }

// runPlans checks the reminders of the plans every planEvery until ctx is
// done.
func (s *Scheduler) runPlans(ctx context.Context) {
	t := time.NewTicker(planEvery)
	defer t.Stop()
	for {
		if err := s.RemindPlans(ctx, s.now()); err != nil && ctx.Err() == nil {
			s.logger.Error("scheduler: the reminders of the plans", "err", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// RemindPlans sends the reminders of the plans due at now: from their time
// (or the time they were put off to) for planLate.
func (s *Scheduler) RemindPlans(ctx context.Context, now time.Time) error {
	if s.repos.Items == nil || !s.clockOK(now) {
		return nil
	}
	items, err := s.repos.Items.Reminding(ctx, now.UTC().AddDate(0, 0, -2))
	if err != nil {
		return fmt.Errorf("scheduler: the plans to remind of: %w", err)
	}
	homes := map[int64]*domain.User{}
	var errs []error
	for _, i := range items {
		if ctx.Err() != nil {
			break
		}
		home, ok := homes[i.HomeID]
		if !ok {
			if home, err = s.repos.Users.GetByID(ctx, i.HomeID); err != nil {
				errs = append(errs, fmt.Errorf("scheduler: the home of plan %d: %w", i.ID, err))
				continue
			}
			homes[i.HomeID] = home
		}
		loc := home.Location()
		local := now.In(loc)
		day := time.Date(local.Year(), local.Month(), local.Day(), 0, 0, 0, 0, time.UTC)
		due, ok := planDue(i, day, loc)
		if !ok || now.Before(due) || now.Sub(due) > planLate {
			continue
		}
		r := s.planRecipient(ctx, i)
		if r == nil {
			continue
		}
		lang := r.Lang()
		stage := domain.ReminderStage(fmt.Sprintf("i%d:%s:%s", i.ID, day.Format(time.DateOnly), due.In(loc).Format("15:04")))
		if err := s.deliver(ctx, home, r, domain.ReminderPlan, domain.PeriodOf(local), stage,
			s.planText(lang, i, day, due.In(loc)), s.planButtons(lang, i, day)); err != nil {
			errs = append(errs, fmt.Errorf("scheduler: plan %d: %w", i.ID, err))
		}
	}
	return errors.Join(errs...)
}

// planDue is when plan i reminds on day (in loc): its time, or the time it
// was put off to that day; false when it does not remind that day.
func planDue(i *domain.HomeItem, day time.Time, loc *time.Location) (time.Time, bool) {
	if !i.Remind || !i.HasTime() || !i.OccursOn(day) || i.Skipped(day) || i.DoneOn(day) {
		return time.Time{}, false
	}
	due := time.Date(day.Year(), day.Month(), day.Day(), i.Time/60, i.Time%60, 0, 0, loc)
	if i.SnoozeUntil.After(due) && i.SnoozeUntil.Sub(due) < 24*time.Hour {
		due = i.SnoozeUntil
	}
	return due, true
}

// planRecipient is who is reminded of a plan: its owner, the one who added
// a plan of the whole home (else the home's superuser); nil when they can
// get no message.
func (s *Scheduler) planRecipient(ctx context.Context, i *domain.HomeItem) *domain.User {
	id := i.OwnerID
	if id == 0 {
		id = i.CreatedBy
	}
	if id == 0 {
		id = i.HomeID
	}
	u, err := s.repos.Users.GetByID(ctx, id)
	if err != nil || !u.Active() || !u.Onboarded || u.ChatID == 0 {
		return nil
	}
	return u
}

// planText is the reminder of plan i on day, due at due: the time and the
// text, the steps, and how many days are left of a repeating plan.
func (s *Scheduler) planText(lang domain.Language, i *domain.HomeItem, day, due time.Time) string {
	lines := []string{s.tr.T(lang, "notify.plan.title", map[string]any{"Time": due.Format("15:04"), "Text": i.Text})}
	for _, step := range i.Steps() {
		lines = append(lines, "• "+step)
	}
	if i.Repeats() && !i.Until.IsZero() {
		if i.LastDay(day) {
			lines = append(lines, "", s.tr.T(lang, "notify.plan.last_day"))
		} else {
			left := int(i.Until.Sub(day).Hours()/24) + 1
			lines = append(lines, "", s.tr.N(lang, "notify.plan.until", left, map[string]any{"Date": s.formatDate(lang, i.Until)}))
		}
	}
	return strings.Join(lines, "\n")
}

// planButtons are the buttons of a reminder: done (for that day), later,
// and the plan's card.
func (s *Scheduler) planButtons(lang domain.Language, i *domain.HomeItem, day time.Time) [][]domain.InlineButton {
	id := strconv.FormatInt(i.ID, 10)
	return [][]domain.InlineButton{
		{{Text: s.tr.T(lang, "notify.plan.btn_done"), Data: domain.CBPlanDone + id + ":" + day.Format(time.DateOnly)}},
		{
			{Text: s.tr.T(lang, "notify.plan.btn_30"), Data: domain.CBPlanSnooze + id + ":30"},
			{Text: s.tr.T(lang, "notify.plan.btn_60"), Data: domain.CBPlanSnooze + id + ":60"},
		},
		{{Text: s.tr.T(lang, "notify.plan.btn_change"), Data: domain.CBPlanCard + id}},
	}
}

// clockOK reports whether the wall clock may run the reminders (both
// passes): it agrees
// with Telegram's time, or, while that is not known, it has not jumped
// since Telegram last confirmed it. Before the first confirmation after a
// start nothing is told. Without Telegram's time the wall clock is trusted.
func (s *Scheduler) clockOK(now time.Time) bool {
	if s.server == nil {
		return true
	}
	s.clockMu.Lock()
	defer s.clockMu.Unlock()
	agrees, known := s.server.Check(now, planClockTolerance)
	mono := time.Since(s.started)
	ok := false
	switch {
	case agrees:
		s.trusted, ok = true, true
		s.guard.Anchor(now, mono)
	case !known && s.trusted:
		ok = s.guard.Check(now, mono)
	}
	if ok == s.clockOff {
		if ok {
			s.logger.Info("scheduler: the wall clock is confirmed, the plans remind", "now", now.Round(0))
		} else {
			s.logger.Warn("scheduler: the wall clock is not confirmed, the plans wait", "now", now.Round(0), "telegram_known", known)
		}
	}
	s.clockOff = !ok
	return ok
}
