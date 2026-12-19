// Package scheduler sends the periodic rent and utility-meter reminders.
//
// A cron ticker fires every 15 minutes; on every tick (and once right after
// start) RunOnce walks every onboarded user, converts the current instant to
// the user's time zone and, once the local hour has reached the user's
// notify hour, decides which reminders are due today:
//
//   - rent: "before" (RentRemindDays before the due date), "due" (on the
//     date) and a daily "overdue:<date>" while the rent for the period is not
//     recorded as paid;
//   - meters: "before" (MeterRemindDays before the submission date) and
//     "due", until the readings for the period are marked submitted.
//
// Rent tracking starts with the user: a period whose due date lies before
// the day the user registered with the bot is never evaluated, so a tenant
// who onboards in September is not told that August is "28 days overdue"
// for a month the bot never tracked.
//
// Reminders are evaluated "at or after" the notify hour instead of "exactly
// at" so that a bot that was down at 09:00 still delivers the reminder at
// 11:00. The reminder_log repository is the idempotency ledger: a
// (user, kind, period, stage) tuple is sent at most once, which makes RunOnce
// safe to call any number of times per day. A delivery that has started
// (Telegram send plus ledger write) finishes on its own bounded context, so
// a shutdown that lands between the two cannot lose the ledger entry and
// re-send the reminder on the next start.
//
// The pure decision rules live in decide.go; this file does the I/O.
package scheduler

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/robfig/cron/v3"

	"github.com/Octanium91/home-bot-go/internal/domain"
	"github.com/Octanium91/home-bot-go/internal/i18n"
	"github.com/Octanium91/home-bot-go/internal/journal"
)

// cronSpec is the tick schedule: every 15 minutes. The actual notify hour is
// per user, so a coarse tick is enough; a reminder is delayed by at most one
// tick after the user's notify hour.
const cronSpec = "*/15 * * * *"

// defaultDateLayout is used when a catalogue does not define
// notify.date_format (it always should; this keeps output readable anyway).
const defaultDateLayout = "2006-01-02"

// Scheduler evaluates and sends reminders. Create it with New.
type Scheduler struct {
	repos  *domain.Repositories
	tr     *i18n.Translator
	n      domain.Notifier
	logger *slog.Logger

	// running guards against overlapping ticks: if a run is still in
	// progress when the next tick fires, the tick is skipped.
	running atomic.Bool
	// now is time.Now unless overridden by tests.
	now func() time.Time
	// weather tells the weather of the morning digest (nil: none);
	// advisor writes its tip and its fun (nil: none).
	weather Weather
	advisor Advisor

	// Telegram's time, and the check of the wall clock against it
	// (clockOK, plans.go), shared by the two passes under clockMu.
	server   *domain.ServerTime
	guard    domain.ClockGuard
	started  time.Time
	trusted  bool
	clockOff bool
	clockMu  sync.Mutex
}

// New creates a Scheduler. The notifier is the Telegram bot; the logger may
// be nil (slog.Default is used).
func New(repos *domain.Repositories, tr *i18n.Translator, n domain.Notifier, logger *slog.Logger) *Scheduler {
	if logger == nil {
		logger = slog.Default()
	}
	return &Scheduler{
		repos:   repos,
		tr:      tr,
		n:       n,
		logger:  logger.With("component", "scheduler"),
		now:     time.Now,
		guard:   domain.ClockGuard{Tolerance: planClockTolerance},
		started: time.Now(),
	}
}

// Run executes one pass immediately, then every 15 minutes, until ctx is
// cancelled. It returns nil on cancellation; per-pass errors are logged and
// never abort the loop. Only the cron set-up itself can produce an error.
func (s *Scheduler) Run(ctx context.Context) error {
	c := cron.New(cron.WithLocation(time.UTC), cron.WithLogger(cronLogger{s.logger}))
	if _, err := c.AddFunc(cronSpec, func() { s.tick(ctx) }); err != nil {
		return fmt.Errorf("scheduler: add cron job: %w", err)
	}

	// A pass right after start catches reminders missed while the bot was
	// down (they are still due "at or after" the notify hour).
	s.tick(ctx)
	if ctx.Err() != nil {
		return nil
	}

	c.Start()
	plans := make(chan struct{})
	go func() {
		defer close(plans)
		s.runPlans(ctx)
	}()
	s.logger.Info("scheduler started", "spec", cronSpec)
	<-ctx.Done()
	<-plans

	// Stop only waits for the job goroutine to return; it does nothing to
	// shield the job's ctx, which is the one cancelled above. The pass itself
	// stops between users (RunOnce checks ctx), while a delivery that has
	// already started finishes on its own detached, bounded context (see
	// deliver), so waiting here guarantees that the ledger entry of a message
	// that went out is written before Run returns and the pool is closed.
	<-c.Stop().Done()
	s.logger.Info("scheduler stopped")
	return nil
}

// tick runs one pass unless a previous pass is still running or ctx is done.
// Errors are logged: a failing user or a Telegram outage must not stop the
// scheduler.
func (s *Scheduler) tick(ctx context.Context) {
	if ctx.Err() != nil {
		return
	}
	if !s.running.CompareAndSwap(false, true) {
		s.logger.Warn("scheduler: previous pass still running, skipping tick")
		return
	}
	defer s.running.Store(false)

	started := s.now()
	if err := s.RunOnce(ctx, started); err != nil {
		s.logger.Error("scheduler: pass finished with errors", "err", err, "took", time.Since(started))
		return
	}
	s.logger.Debug("scheduler: pass finished", "took", time.Since(started))
}

// RunOnce evaluates every home (its superuser) against the instant now. It
// never stops at the first failing home; the errors of all homes are joined
// into the returned error. A reminder goes to everybody of the home who
// records payments and readings (the superuser and the administrators, each
// in their language) and is recorded in the reminder log per person only
// after the notifier accepted it, so a failed send is retried on the next
// pass.
func (s *Scheduler) RunOnce(ctx context.Context, now time.Time) error {
	// A wall clock run ahead would remind of months to come and fill the
	// reminder log with them: nothing goes while it is not confirmed.
	if !s.clockOK(now) {
		return nil
	}
	users, err := s.repos.Users.ListHomes(ctx)
	if err != nil {
		return fmt.Errorf("scheduler: list homes: %w", err)
	}

	var errs []error
	for _, u := range users {
		if err := ctx.Err(); err != nil {
			errs = append(errs, fmt.Errorf("scheduler: aborted: %w", err))
			break
		}
		if err := s.processUser(ctx, u, now); err != nil {
			s.logger.Error("scheduler: user pass failed", "user_id", u.ID, "err", err)
			errs = append(errs, fmt.Errorf("scheduler: user %d: %w", u.ID, err))
		}
		if err := s.processDigest(ctx, u, now); err != nil {
			s.logger.Error("scheduler: digest pass failed", "user_id", u.ID, "err", err)
			errs = append(errs, fmt.Errorf("scheduler: digest of user %d: %w", u.ID, err))
		}
	}
	return errors.Join(errs...)
}

// processUser decides and sends every reminder due for the home of u (its
// superuser).
func (s *Scheduler) processUser(ctx context.Context, u *domain.User, now time.Time) error {
	loc := u.Location()
	local := now.In(loc)
	to, err := s.recipients(ctx, u)
	if err != nil {
		return err
	}
	if len(to) == 0 {
		return nil
	}

	settings, err := s.repos.HomeSettings.Get(ctx, u.ID)
	if errors.Is(err, domain.ErrNotFound) {
		// Onboarded but without settings should not happen; nothing to remind about.
		s.logger.Debug("scheduler: user has no home settings, skipping", "user_id", u.ID)
		return nil
	}
	if err != nil {
		return fmt.Errorf("load home settings: %w", err)
	}

	// Reminders go out at or after the notify hour, never before it.
	if local.Hour() < settings.NotifyHour {
		return nil
	}

	today := dateOf(local)
	current := domain.PeriodOf(local)
	// The rent is tracked from the later of the registration and the
	// moment it was switched on.
	since := trackingSince(&domain.User{CreatedAt: settings.RentTrackedSince(u.CreatedAt)}, loc)

	var errs []error
	// The previous period is included so that an unpaid rent keeps producing
	// overdue reminders after the month rolled over; the next period so that
	// "N days before the 1st" fires at the end of the preceding month. A
	// period whose due date predates the user's registration is skipped: the
	// bot knows nothing about it, so a missing payment row means nothing.
	for _, p := range []domain.Period{current.Prev(), current, current.Next()} {
		// An owned home has no rent (domain.HomeSettings.TracksRent).
		if !settings.TracksRent() || !rentTracked(settings, loc, since, p) {
			continue
		}
		if err := s.remindRent(ctx, u, to, settings, loc, today, p); err != nil {
			errs = append(errs, err)
		}
	}
	// The utilities of the month before, around their day of this one.
	if settings.UtilitiesEnabled && settings.UtilitiesDay > 0 {
		if err := s.remindUtilities(ctx, u, to, settings, loc, today, current.Prev()); err != nil {
			errs = append(errs, err)
		}
	}
	// A home without meters submits no readings.
	for _, p := range []domain.Period{current, current.Next()} {
		if len(settings.Meters) == 0 {
			break
		}
		if err := s.remindMeters(ctx, u, to, settings, loc, today, p); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// recipients are the people of the home of u who get its reminders: the
// active ones who record payments and readings.
func (s *Scheduler) recipients(ctx context.Context, u *domain.User) ([]*domain.User, error) {
	members, err := s.repos.Users.Members(ctx, u.ID, false)
	if err != nil {
		return nil, fmt.Errorf("people of the home: %w", err)
	}
	var out []*domain.User
	for _, m := range members {
		if m.Active() && m.Onboarded && m.Role.Records() && m.ChatID != 0 {
			out = append(out, m)
		}
	}
	return out, nil
}

// remindRent sends the rent reminders due today for one period to everybody
// in to.
func (s *Scheduler) remindRent(ctx context.Context, u *domain.User, to []*domain.User, settings *domain.HomeSettings, loc *time.Location, today time.Time, p domain.Period) error {
	stages := rentStages(settings, loc, today, p)
	if len(stages) == 0 {
		return nil
	}
	paid, err := s.repos.Payments.HasRentForPeriod(ctx, u.ID, p)
	if err != nil {
		return fmt.Errorf("rent %s: check payment: %w", p, err)
	}
	if paid {
		return nil
	}

	due := settings.RentDueDate(p, loc)
	var errs []error
	for _, r := range to {
		lang := r.Lang()
		for _, stage := range stages {
			text := s.rentText(lang, settings, today, due, p, stage)
			if err := s.deliver(ctx, u, r, domain.ReminderRent, p, stage, text, s.rentButtons(lang, settings, p, stage)); err != nil {
				errs = append(errs, fmt.Errorf("rent %s to user %d: %w", p, r.ID, err))
				break
			}
		}
	}
	return errors.Join(errs...)
}

// remindUtilities sends the utilities reminder due today for the bills of
// period to everybody in to, unless a utility bill of the period is
// recorded or the reminder was put aside for it (StageSkip, kept for the
// home).
func (s *Scheduler) remindUtilities(ctx context.Context, u *domain.User, to []*domain.User, settings *domain.HomeSettings, loc *time.Location, today time.Time, p domain.Period) error {
	stages := utilityStages(settings, loc, today, p)
	if len(stages) == 0 {
		return nil
	}
	bills, err := s.repos.Payments.List(ctx, domain.PaymentFilter{UserID: u.ID, From: p, To: p, Kind: domain.PaymentUtility})
	if err != nil {
		return fmt.Errorf("utilities %s: check the bills: %w", p, err)
	}
	if len(bills) > 0 {
		return nil
	}
	skipped, err := s.repos.ReminderLog.WasSent(ctx, u.ID, domain.ReminderUtility, p, domain.StageSkip)
	if err != nil {
		return fmt.Errorf("utilities %s: check the skip: %w", p, err)
	}
	if skipped {
		return nil
	}
	due := settings.UtilitiesDueDate(p, loc)
	var errs []error
	for _, r := range to {
		lang := r.Lang()
		data := map[string]any{"Period": s.periodName(lang, p), "DueDate": s.formatDate(lang, due)}
		buttons := [][]domain.InlineButton{
			{{Text: s.tr.T(lang, "notify.btn_util_paid"), Data: domain.CBUtilPaid + p.String()}},
			{{Text: s.tr.T(lang, "notify.btn_util_receipt"), Data: domain.CBUtilReceipt + p.String()}},
			{
				{Text: s.tr.T(lang, "notify.btn_util_later"), Data: domain.CBUtilLater + p.String()},
				{Text: s.tr.T(lang, "notify.btn_util_skip"), Data: domain.CBUtilSkip + p.String()},
			},
		}
		for _, stage := range stages {
			id := "notify.utility_repeat"
			if stage == domain.StageDue {
				id = "notify.utility_due"
			}
			if err := s.deliver(ctx, u, r, domain.ReminderUtility, p, stage, s.tr.T(lang, id, data), buttons); err != nil {
				errs = append(errs, fmt.Errorf("utilities %s to user %d: %w", p, r.ID, err))
				break
			}
		}
	}
	return errors.Join(errs...)
}

// remindMeters sends the meter reminders due today for one period to
// everybody in to.
func (s *Scheduler) remindMeters(ctx context.Context, u *domain.User, to []*domain.User, settings *domain.HomeSettings, loc *time.Location, today time.Time, p domain.Period) error {
	stages := meterStages(settings, loc, today, p)
	if len(stages) == 0 {
		return nil
	}
	submitted, err := s.repos.MeterReadings.HasSubmittedForPeriod(ctx, u.ID, p)
	if err != nil {
		return fmt.Errorf("meters %s: check submission: %w", p, err)
	}
	if submitted {
		return nil
	}

	due := settings.MeterDueDate(p, loc)
	var errs []error
	for _, r := range to {
		lang := r.Lang()
		buttons := [][]domain.InlineButton{
			{{Text: s.tr.T(lang, "notify.btn_meter_enter"), Data: domain.CBMeterEnter + p.String()}},
			{{Text: s.tr.T(lang, "notify.btn_meter_submitted"), Data: domain.CBMeterSubmit + p.String()}},
		}
		for _, stage := range stages {
			text := s.meterText(lang, today, due, p, stage)
			if err := s.deliver(ctx, u, r, domain.ReminderMeter, p, stage, text, buttons); err != nil {
				errs = append(errs, fmt.Errorf("meters %s to user %d: %w", p, r.ID, err))
				break
			}
		}
	}
	return errors.Join(errs...)
}

// deliverTimeout bounds one delivery (the Telegram send plus the ledger
// write) once it has started. The delivery runs on a context detached from
// the scheduler's ctx so that a shutdown cannot cut it between the two
// steps; the timeout keeps a stalled Telegram or database call from holding
// the shutdown up indefinitely.
const deliverTimeout = 30 * time.Second

// deliver sends one reminder of the home of u to r unless the ledger (kept
// per person) says it already went out to them, and records it in the
// ledger only after the notifier accepted it.
//
// Send and MarkSent are one unit: a message Telegram accepted must reach the
// ledger even if ctx is cancelled meanwhile (SIGTERM during a pass),
// otherwise the next start would find the stage unsent and deliver it a
// second time. Both therefore run on a context that survives cancellation
// but is bounded by deliverTimeout. A cancellation observed before the send
// starts still aborts the delivery; the next start catches up.
func (s *Scheduler) deliver(ctx context.Context, u, r *domain.User, kind domain.ReminderKind, p domain.Period, stage domain.ReminderStage, text string, buttons [][]domain.InlineButton) error {
	sent, err := s.repos.ReminderLog.WasSent(ctx, r.ID, kind, p, stage)
	if err != nil {
		return fmt.Errorf("stage %s: check reminder log: %w", stage, err)
	}
	if sent {
		return nil
	}
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("stage %s: %w", stage, err)
	}

	dctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), deliverTimeout)
	defer cancel()
	if err := s.n.Send(dctx, r.ChatID, text, buttons); err != nil {
		return fmt.Errorf("stage %s: send: %w", stage, err)
	}
	if err := s.repos.ReminderLog.MarkSent(dctx, r.ID, kind, p, stage); err != nil {
		// The message is already with the user; the next pass may send a
		// duplicate, which is preferable to silently losing reminders.
		return fmt.Errorf("stage %s: mark sent: %w", stage, err)
	}
	s.logger.Info("scheduler: reminder sent",
		"user_id", u.ID, "to", r.ID, "kind", kind, "period", p.String(), "stage", stage)
	journal.Record(dctx, s.repos.Journal, domain.JournalEntry{
		UserID: u.ID, Category: domain.JournalReminder, Type: domain.EntryReminderSent,
		Details: map[string]any{"kind": string(kind), "period": p.String(), "stage": string(stage), "to": r.ID},
	})
	return nil
}

// rentButtons are the buttons of a rent reminder: paid (with the amount on
// it), another amount, and the dismissal: "got it" before the due day (the
// next reminder comes on it), "remind me tomorrow" from then on.
func (s *Scheduler) rentButtons(lang domain.Language, settings *domain.HomeSettings, p domain.Period, stage domain.ReminderStage) [][]domain.InlineButton {
	later := "notify.btn_tomorrow"
	if stage == domain.StageBefore {
		later = "notify.btn_ok"
	}
	return [][]domain.InlineButton{
		{{Text: s.tr.T(lang, "notify.btn_paid", map[string]any{"Amount": settings.Rent().Format(lang)}), Data: domain.CBRentPaid + p.String()}},
		{{Text: s.tr.T(lang, "notify.btn_amount"), Data: domain.CBRentAmount + p.String()}},
		{{Text: s.tr.T(lang, later), Data: domain.CBRentLater + p.String()}},
	}
}

// rentText builds the localized rent reminder for the stage.
func (s *Scheduler) rentText(lang domain.Language, settings *domain.HomeSettings, today, due time.Time, p domain.Period, stage domain.ReminderStage) string {
	data := map[string]any{
		"Amount":  settings.Rent().Format(lang),
		"DueDate": s.formatDate(lang, due),
		"Period":  s.periodName(lang, p),
	}
	switch {
	case stage == domain.StageBefore:
		days := daysUntil(today, due)
		data["Days"] = days
		return s.tr.N(lang, "notify.rent_before", days, data)
	case stage == domain.StageDue:
		return s.tr.T(lang, "notify.rent_due", data)
	case isOverdueStage(stage):
		days := daysBetween(due, today)
		data["Days"] = days
		return s.tr.N(lang, "notify.rent_overdue", days, data)
	default:
		return s.tr.T(lang, "notify.rent_due", data)
	}
}

// meterText builds the localized meter reminder for the stage.
func (s *Scheduler) meterText(lang domain.Language, today, due time.Time, p domain.Period, stage domain.ReminderStage) string {
	data := map[string]any{
		"DueDate": s.formatDate(lang, due),
		"Period":  s.periodName(lang, p),
	}
	if stage == domain.StageBefore {
		days := daysUntil(today, due)
		data["Days"] = days
		return s.tr.N(lang, "notify.meter_before", days, data)
	}
	return s.tr.T(lang, "notify.meter_due", data)
}

// formatDate renders a date with the layout defined by the catalogue
// (notify.date_format), e.g. "02.01.2006" for uk/ru and "Jan 2, 2006" for en.
func (s *Scheduler) formatDate(lang domain.Language, t time.Time) string {
	layout := s.tr.T(lang, "notify.date_format")
	if layout == "" || layout == "notify.date_format" {
		layout = defaultDateLayout
	}
	return t.Format(layout)
}

// periodName renders a period as "<localized month> <year>", e.g.
// "September 2026" / "вересень 2026".
func (s *Scheduler) periodName(lang domain.Language, p domain.Period) string {
	month := s.tr.T(lang, "notify.month_"+strconv.Itoa(int(p.Month)))
	return month + " " + strconv.Itoa(p.Year)
}

// cronLogger adapts slog to the cron.Logger interface so that cron's own
// messages (panics recovered in jobs, schedule information) land in the
// application log.
type cronLogger struct{ l *slog.Logger }

// Info implements cron.Logger.
func (c cronLogger) Info(msg string, kv ...interface{}) {
	c.l.Debug("cron: "+msg, kv...)
}

// Error implements cron.Logger.
func (c cronLogger) Error(err error, msg string, kv ...interface{}) {
	c.l.Error("cron: "+msg, append([]interface{}{"err", err}, kv...)...)
}
