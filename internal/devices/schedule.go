package devices

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Octanium91/home-bot-go/internal/domain"
	"github.com/Octanium91/home-bot-go/internal/i18n"
	"github.com/Octanium91/home-bot-go/internal/journal"
)

// The schedules of the devices: an action of a device at a time of the
// home, every chosen weekday or once. An occurrence is claimed in the
// database before its command goes out, so it never goes out twice; it
// goes out within a few minutes of its time or not at all (a gate must not
// open hours late after the bot was down), and only while the wall clock
// is confirmed. It runs with the rights of its author, checked every time.

// Timings of the schedules.
const (
	// scheduleGrace is how late an occurrence may still go out;
	// scheduleGraceConfirm for an action the device wants confirmed.
	scheduleGrace        = 5 * time.Minute
	scheduleGraceConfirm = 2 * time.Minute
	// scheduleEvery is how often the schedules are looked at.
	scheduleEvery = 15 * time.Second
	// runTimeout bounds one run once it is claimed.
	runTimeout = 40 * time.Second
	// scheduleClockTolerance is how far the wall clock may be from
	// Telegram's.
	scheduleClockTolerance = 2 * time.Minute
)

// Why an occurrence did not go out (missed), or a schedule stopped.
const (
	whyBotDown = "bot_down"
	whyOffline = "offline"
	whyBroker  = "broker"
)

// The errors of the schedules.
var (
	ErrTooMany = errors.New("devices: too many schedules")
	ErrPast    = errors.New("devices: the time has passed")
)

// scheduleKey is the schedule of a command in the context (the journal
// tells it).
type scheduleKey struct{}

func withSchedule(ctx context.Context, id int64) context.Context {
	return context.WithValue(ctx, scheduleKey{}, id)
}

func scheduleFrom(ctx context.Context) int64 {
	id, _ := ctx.Value(scheduleKey{}).(int64)
	return id
}

// Schedules keeps the schedules of the devices and runs them.
type Schedules struct {
	repos  *domain.Repositories
	hub    *Hub
	tr     *i18n.Translator
	log    *slog.Logger
	server *domain.ServerTime

	mu       sync.Mutex
	notifier domain.Notifier
	// waiting are the occurrences due that wait for the device or the
	// broker, and why.
	waiting map[runKey]string
	// The wall clock: trusted once Telegram confirmed it, then guarded.
	guard    domain.ClockGuard
	trusted  bool
	clockOff bool

	running atomic.Bool
	now     func() time.Time
	mono    func() time.Duration
	start   time.Time
}

type runKey struct {
	id  int64
	due time.Time
}

// NewSchedules returns the schedules of the devices of hub; server is
// Telegram's time, which confirms the wall clock.
func NewSchedules(repos *domain.Repositories, hub *Hub, tr *i18n.Translator, server *domain.ServerTime, logger *slog.Logger) *Schedules {
	if logger == nil {
		logger = slog.Default()
	}
	s := &Schedules{repos: repos, hub: hub, tr: tr, log: logger, server: server, waiting: map[runKey]string{},
		guard: domain.ClockGuard{Tolerance: scheduleClockTolerance}, now: time.Now, start: time.Now()}
	s.mono = func() time.Duration { return time.Since(s.start) }
	return s
}

// SetNotifier sets how the results reach the people.
func (s *Schedules) SetNotifier(n domain.Notifier) {
	s.mu.Lock()
	s.notifier = n
	s.mu.Unlock()
}

// --- keeping them -----------------------------------------------------------

// List returns the schedules of the home.
func (s *Schedules) List(ctx context.Context, homeID int64) ([]*domain.DeviceSchedule, error) {
	return s.repos.DeviceSchedules.List(ctx, homeID)
}

// Get returns a schedule of the home.
func (s *Schedules) Get(ctx context.Context, homeID, id int64) (*domain.DeviceSchedule, error) {
	return s.repos.DeviceSchedules.Get(ctx, homeID, id)
}

// LastRuns returns the last run of each schedule of the home.
func (s *Schedules) LastRuns(ctx context.Context, homeID int64) (map[int64]*domain.ScheduleRun, error) {
	return s.repos.DeviceSchedules.LastRuns(ctx, homeID)
}

// Location is the time zone of the home.
func (s *Schedules) Location(ctx context.Context, homeID int64) *time.Location {
	if u, err := s.repos.Users.GetByID(ctx, homeID); err == nil {
		return u.Location()
	}
	return time.UTC
}

// MayManage reports whether u may change the schedule: the owner any, a
// helper one of an action they may use, a viewer none.
func (s *Schedules) MayManage(u *domain.User, sc *domain.DeviceSchedule) bool {
	switch u.Role {
	case domain.RoleSuperuser:
		return true
	case domain.RoleAdmin:
		v, ok := s.hub.Get(sc.HomeID, sc.DeviceID)
		return ok && v.MayUse(u, sc.Action)
	}
	return false
}

// check validates a schedule u saves: the device of the home, an action
// it has and u may use, its params (normalised), the time, a once that is
// still ahead.
func (s *Schedules) check(ctx context.Context, u *domain.User, sc *domain.DeviceSchedule) (View, error) {
	v, ok := s.hub.Get(sc.HomeID, sc.DeviceID)
	if !ok {
		return View{}, domain.ErrNotFound
	}
	if v.Manifest == nil {
		return v, ErrNoAction
	}
	def, ok := v.Manifest.Action(sc.Action)
	if !ok {
		return v, ErrNoAction
	}
	if !v.MayUse(u, sc.Action) {
		return v, ErrNotAllowed
	}
	params := sc.Params
	if params == nil {
		params = map[string]any{}
	}
	values, err := def.CheckParams(params)
	if err != nil {
		return v, err
	}
	sc.Params = values
	if sc.Minute < 0 || sc.Minute >= 24*60 || sc.Days < 0 || sc.Days > domain.EveryDay {
		return v, fmt.Errorf("%w: the time of a schedule", domain.ErrValidation)
	}
	if sc.Once() {
		if sc.OnDate.IsZero() {
			return v, fmt.Errorf("%w: the day of a schedule", domain.ErrValidation)
		}
		if _, ahead := sc.Next(s.now(), s.Location(ctx, sc.HomeID)); !ahead {
			return v, ErrPast
		}
	} else {
		sc.OnDate = time.Time{}
	}
	if sc.Report != domain.ReportFailures {
		sc.Report = domain.ReportAll
	}
	return v, nil
}

func (s *Schedules) record(ctx context.Context, sc *domain.DeviceSchedule, typ string, details map[string]any) {
	if details == nil {
		details = map[string]any{}
	}
	details["schedule"] = sc.ID
	details["action"] = sc.Action
	if v, ok := s.hub.Get(sc.HomeID, sc.DeviceID); ok {
		details["device"] = v.DeviceID
	}
	journal.Record(ctx, s.repos.Journal, domain.JournalEntry{
		UserID: sc.HomeID, Category: domain.JournalDevice, Type: typ, OccurredAt: s.now(), Details: details,
	})
}

func whenDetails(sc *domain.DeviceSchedule) map[string]any {
	d := map[string]any{"days": sc.Days, "minute": sc.Minute, "params": sc.Params}
	if sc.Once() {
		d["date"] = sc.OnDate.Format(time.DateOnly)
	}
	return d
}

// Add saves a new schedule of u (HomeID, DeviceID, Action, Params and the
// time set); u runs it.
func (s *Schedules) Add(ctx context.Context, u *domain.User, sc *domain.DeviceSchedule) error {
	list, err := s.repos.DeviceSchedules.List(ctx, sc.HomeID)
	if err != nil {
		return err
	}
	if len(list) >= domain.MaxSchedules {
		return ErrTooMany
	}
	if _, err := s.check(ctx, u, sc); err != nil {
		return err
	}
	sc.CreatedBy, sc.Enabled, sc.PausedWhy, sc.UpdatedAt = u.ID, true, "", s.now()
	if err := s.repos.DeviceSchedules.Create(ctx, sc); err != nil {
		return err
	}
	s.record(ctx, sc, domain.EntryScheduleAdded, whenDetails(sc))
	return nil
}

// Change saves a schedule u changed (the action, params or the time): u
// runs it from now on. A once schedule that ran gets going again.
func (s *Schedules) Change(ctx context.Context, u *domain.User, sc *domain.DeviceSchedule) error {
	old, err := s.repos.DeviceSchedules.Get(ctx, sc.HomeID, sc.ID)
	if err != nil {
		return err
	}
	if !s.MayManage(u, old) {
		return ErrNotAllowed
	}
	if _, err := s.check(ctx, u, sc); err != nil {
		return err
	}
	sc.CreatedBy, sc.UpdatedAt = u.ID, s.now()
	if sc.PausedWhy == domain.PausedDone || !sc.Enabled && sc.PausedWhy != domain.PausedByUser {
		sc.Enabled, sc.PausedWhy = true, ""
	}
	if err := s.repos.DeviceSchedules.Update(ctx, sc); err != nil {
		return err
	}
	s.record(ctx, sc, domain.EntryScheduleChanged, whenDetails(sc))
	return nil
}

// SetEnabled pauses or resumes a schedule; who resumes it runs it.
func (s *Schedules) SetEnabled(ctx context.Context, u *domain.User, homeID, id int64, on bool) (*domain.DeviceSchedule, error) {
	sc, err := s.repos.DeviceSchedules.Get(ctx, homeID, id)
	if err != nil {
		return nil, err
	}
	if !s.MayManage(u, sc) {
		return nil, ErrNotAllowed
	}
	typ := domain.EntrySchedulePaused
	if on {
		if _, err := s.check(ctx, u, sc); err != nil {
			return nil, err
		}
		sc.Enabled, sc.PausedWhy, sc.CreatedBy, sc.UpdatedAt = true, "", u.ID, s.now()
		typ = domain.EntryScheduleResumed
	} else {
		sc.Enabled, sc.PausedWhy = false, domain.PausedByUser
	}
	if err := s.repos.DeviceSchedules.Update(ctx, sc); err != nil {
		return nil, err
	}
	s.record(ctx, sc, typ, map[string]any{"why": sc.PausedWhy})
	return sc, nil
}

// SetReport sets who hears of the runs: the author of all of them, or of
// the failures only.
func (s *Schedules) SetReport(ctx context.Context, u *domain.User, homeID, id int64, report string) (*domain.DeviceSchedule, error) {
	sc, err := s.repos.DeviceSchedules.Get(ctx, homeID, id)
	if err != nil {
		return nil, err
	}
	if !s.MayManage(u, sc) && u.ID != sc.CreatedBy {
		return nil, ErrNotAllowed
	}
	if report != domain.ReportFailures {
		report = domain.ReportAll
	}
	sc.Report = report
	return sc, s.repos.DeviceSchedules.Update(ctx, sc)
}

// Remove deletes a schedule.
func (s *Schedules) Remove(ctx context.Context, u *domain.User, homeID, id int64) error {
	sc, err := s.repos.DeviceSchedules.Get(ctx, homeID, id)
	if err != nil {
		return err
	}
	if !s.MayManage(u, sc) {
		return ErrNotAllowed
	}
	if err := s.repos.DeviceSchedules.Delete(ctx, homeID, id); err != nil {
		return err
	}
	s.record(ctx, sc, domain.EntryScheduleRemoved, whenDetails(sc))
	return nil
}

// --- running them -----------------------------------------------------------

// Run looks at the schedules every scheduleEvery until ctx is done. First
// it tells the runs the bot stopped in the middle of: their outcome is
// unknown, and they are never sent again.
func (s *Schedules) Run(ctx context.Context) error {
	s.unknown(ctx)
	t := time.NewTicker(scheduleEvery)
	defer t.Stop()
	for {
		s.Pass(ctx)
		select {
		case <-ctx.Done():
			return nil
		case <-t.C:
		}
	}
}

// unknown finishes the runs claimed and never finished.
func (s *Schedules) unknown(ctx context.Context) {
	runs, err := s.repos.DeviceSchedules.Started(ctx)
	if err != nil {
		s.log.Warn("devices: the runs that did not finish", "err", err)
		return
	}
	for _, run := range runs {
		if err := s.repos.DeviceSchedules.Finish(ctx, run.ScheduleID, run.DueAt, domain.RunUnknown, ""); err != nil {
			s.log.Warn("devices: finish a run", "schedule", run.ScheduleID, "err", err)
			continue
		}
		sc, err := s.repos.DeviceSchedules.Get(ctx, run.HomeID, run.ScheduleID)
		if err != nil {
			continue
		}
		s.record(ctx, sc, domain.EntryScheduleMissed, map[string]any{"due": run.DueAt.UTC().Format(time.RFC3339), "why": domain.RunUnknown})
		s.report(ctx, sc, run.DueAt, domain.RunUnknown, "", "")
	}
}

// clockOK reports whether the wall clock may run the schedules: it agrees
// with Telegram's time, or, while that is not known, it has not jumped
// since Telegram last confirmed it. Before the first confirmation after a
// start nothing runs.
func (s *Schedules) clockOK(now time.Time) bool {
	agrees, known := s.server.Check(now, scheduleClockTolerance)
	mono := s.mono()
	ok := false
	switch {
	case agrees:
		s.trusted, ok = true, true
		s.guard.Anchor(now, mono)
	case !known && s.trusted:
		ok = s.guard.Check(now, mono)
	}
	switch {
	case !ok && !s.clockOff:
		s.log.Warn("devices: the wall clock is not confirmed, the schedules wait", "now", now.Round(0), "telegram_known", known)
	case ok && s.clockOff:
		s.log.Info("devices: the wall clock is confirmed, the schedules run", "now", now.Round(0))
	}
	s.clockOff = !ok
	return ok
}

// Pass looks at every enabled schedule once; the runs it starts finish
// before it returns.
func (s *Schedules) Pass(ctx context.Context) {
	if !s.running.CompareAndSwap(false, true) {
		return
	}
	defer s.running.Store(false)
	list, err := s.repos.DeviceSchedules.ListEnabled(ctx)
	if err != nil {
		s.log.Warn("devices: the schedules", "err", err)
		return
	}
	now := s.now()
	if len(list) == 0 || !s.clockOK(now) {
		return
	}
	var wg sync.WaitGroup
	locs := map[int64]*time.Location{}
	for _, sc := range list {
		loc, ok := locs[sc.HomeID]
		if !ok {
			loc = s.Location(ctx, sc.HomeID)
			locs[sc.HomeID] = loc
		}
		if run := s.consider(ctx, sc, now, loc); run != nil {
			wg.Go(run)
		}
	}
	wg.Wait()
}

// consider decides about the latest occurrence of a schedule; it returns
// the run to start, if any.
func (s *Schedules) consider(ctx context.Context, sc *domain.DeviceSchedule, now time.Time, loc *time.Location) func() {
	due, ok := sc.Due(now, loc)
	if !ok || due.Before(sc.UpdatedAt) {
		return nil
	}
	v, ok := s.hub.Get(sc.HomeID, sc.DeviceID)
	if !ok {
		return nil
	}
	grace := scheduleGrace
	var def *ActionDef
	if v.Manifest != nil {
		if d, found := v.Manifest.Action(sc.Action); found {
			def = d
			if d.Confirm {
				grace = scheduleGraceConfirm
			}
		}
	}
	key := runKey{sc.ID, due}
	if now.Sub(due) > grace {
		s.missed(ctx, sc, due, key)
		return nil
	}
	creator, err := s.repos.Users.GetByID(ctx, sc.CreatedBy)
	if err != nil || !creator.Active() || creator.Home() != sc.HomeID {
		s.pause(ctx, sc, domain.PausedNotAllowed)
		return nil
	}
	if v.Manifest == nil {
		s.wait(key, whyOffline)
		return nil
	}
	if def == nil {
		s.pause(ctx, sc, domain.PausedNoAction)
		return nil
	}
	if _, err := def.CheckParams(sc.Params); err != nil {
		s.pause(ctx, sc, domain.PausedParams)
		return nil
	}
	if !v.MayUse(creator, sc.Action) {
		s.pause(ctx, sc, domain.PausedNotAllowed)
		return nil
	}
	if _, _, connected := s.hub.Broker(); !connected {
		s.wait(key, whyBroker)
		return nil
	}
	if !v.Online {
		s.wait(key, whyOffline)
		return nil
	}
	claimed, err := s.repos.DeviceSchedules.Claim(ctx, sc.ID, due, domain.RunStarted, now)
	if err != nil || !claimed {
		if err != nil {
			s.log.Warn("devices: claim a run", "schedule", sc.ID, "err", err)
		}
		return nil
	}
	s.mu.Lock()
	delete(s.waiting, key)
	s.mu.Unlock()
	return func() { s.run(ctx, sc, creator, due) }
}

func (s *Schedules) wait(key runKey, why string) {
	s.mu.Lock()
	s.waiting[key] = why
	s.mu.Unlock()
}

// missed records an occurrence that did not go out in time, once.
func (s *Schedules) missed(ctx context.Context, sc *domain.DeviceSchedule, due time.Time, key runKey) {
	claimed, err := s.repos.DeviceSchedules.Claim(ctx, sc.ID, due, domain.RunMissed, s.now())
	if err != nil || !claimed {
		return
	}
	s.mu.Lock()
	why, ok := s.waiting[key]
	delete(s.waiting, key)
	s.mu.Unlock()
	if !ok {
		why = whyBotDown
	}
	if err := s.repos.DeviceSchedules.Finish(ctx, sc.ID, due, domain.RunMissed, why); err != nil {
		s.log.Warn("devices: finish a run", "schedule", sc.ID, "err", err)
	}
	s.log.Info("devices: a schedule missed", "schedule", sc.ID, "due", due, "why", why)
	s.record(ctx, sc, domain.EntryScheduleMissed, map[string]any{"due": due.UTC().Format(time.RFC3339), "why": why})
	s.report(ctx, sc, due, domain.RunMissed, why, "")
	s.done(ctx, sc)
}

// run sends the command of an occurrence claimed and tells its outcome. It
// finishes on its own bounded context: a shutdown must not cut it between
// the command and its record.
func (s *Schedules) run(ctx context.Context, sc *domain.DeviceSchedule, creator *domain.User, due time.Time) {
	rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), runTimeout)
	defer cancel()
	rctx = domain.WithActor(withSchedule(rctx, sc.ID), creator.ID)
	res, err := s.hub.Act(rctx, creator, sc.HomeID, sc.DeviceID, sc.Action, sc.Params)
	status, text := domain.RunOK, Clean(res.Text, MaxText)
	switch {
	case err == nil && !res.OK:
		status = domain.RunFailed
	case errors.Is(err, ErrNoAnswer):
		status = domain.RunNoAnswer
	case err != nil:
		status, text = domain.RunFailed, ""
		s.log.Warn("devices: a scheduled action", "schedule", sc.ID, "err", err)
	}
	if err := s.repos.DeviceSchedules.Finish(rctx, sc.ID, due, status, text); err != nil {
		s.log.Warn("devices: finish a run", "schedule", sc.ID, "err", err)
	}
	s.log.Info("devices: a schedule ran", "schedule", sc.ID, "due", due, "status", status)
	s.report(rctx, sc, due, status, "", text)
	s.done(rctx, sc)
}

// done ends a once schedule after its occurrence.
func (s *Schedules) done(ctx context.Context, sc *domain.DeviceSchedule) {
	if !sc.Once() {
		return
	}
	sc.Enabled, sc.PausedWhy = false, domain.PausedDone
	if err := s.repos.DeviceSchedules.Update(ctx, sc); err != nil {
		s.log.Warn("devices: end a once schedule", "schedule", sc.ID, "err", err)
	}
}

// pause stops a schedule that can no longer run as it was saved and tells
// its author and the owner.
func (s *Schedules) pause(ctx context.Context, sc *domain.DeviceSchedule, why string) {
	sc.Enabled, sc.PausedWhy = false, why
	if err := s.repos.DeviceSchedules.Update(ctx, sc); err != nil {
		s.log.Warn("devices: pause a schedule", "schedule", sc.ID, "err", err)
		return
	}
	s.log.Info("devices: a schedule paused", "schedule", sc.ID, "why", why)
	s.record(ctx, sc, domain.EntrySchedulePaused, map[string]any{"why": why})
	s.report(ctx, sc, time.Time{}, "paused", why, "")
}

// report tells the outcome of a schedule: its author every run (or only
// the failures), the owner the failures, misses and pauses by their alert
// level. Successes are quiet, failures sound but in a quiet night.
func (s *Schedules) report(ctx context.Context, sc *domain.DeviceSchedule, due time.Time, status, why, text string) {
	s.mu.Lock()
	notifier := s.notifier
	s.mu.Unlock()
	if notifier == nil {
		return
	}
	v, ok := s.hub.Get(sc.HomeID, sc.DeviceID)
	if !ok {
		return
	}
	good := status == domain.RunOK
	people, err := s.repos.Users.Members(ctx, sc.HomeID, false)
	if err != nil {
		s.log.Warn("devices: the people of the home", "err", err)
		return
	}
	now := s.now()
	for _, u := range people {
		if !u.Active() || !u.Onboarded || u.ChatID == 0 {
			continue
		}
		author := u.ID == sc.CreatedBy
		owner := u.Role == domain.RoleSuperuser
		switch {
		case author && (!good || sc.Report != domain.ReportFailures):
		case owner && !good && u.Alerts.OrAll() != domain.AlertsNone:
		default:
			continue
		}
		lang := u.Lang()
		msg := s.reportText(lang, sc, &v, due, status, why, text)
		id := strconv.FormatInt(sc.ID, 10)
		buttons := [][]domain.InlineButton{{
			{Text: s.tr.T(lang, "devices.btn_open"), Data: domain.CBDevice + strconv.FormatInt(v.ID, 10)},
			{Text: s.tr.T(lang, "devices.sch_btn_open"), Data: domain.CBSchedule + id},
		}}
		if good && author {
			buttons = append(buttons, []domain.InlineButton{{Text: s.tr.T(lang, "devices.sch_btn_failures_only"), Data: "sch:rq:" + id}})
		}
		sctx, cancel := context.WithTimeout(ctx, sendTimeout)
		if good || u.QuietNight && domain.Night(now.In(u.Location())) {
			sctx = domain.WithQuiet(sctx)
		}
		if err := notifier.Send(sctx, u.ChatID, msg, buttons); err != nil {
			s.log.Warn("devices: tell a schedule", "schedule", sc.ID, "chat", u.ChatID, "err", err)
		}
		cancel()
	}
}

// reportText is the message of a run.
func (s *Schedules) reportText(lang domain.Language, sc *domain.DeviceSchedule, v *View, due time.Time, status, why, text string) string {
	title := sc.Action
	if v.Manifest != nil {
		if d, ok := v.Manifest.Action(sc.Action); ok {
			title = d.TitleIn(lang)
		}
	}
	data := map[string]any{"Device": v.Name(lang), "Action": title}
	if !due.IsZero() {
		data["Time"] = due.In(s.Location(context.Background(), sc.HomeID)).Format("15:04")
	}
	if why != "" {
		data["Why"] = s.tr.T(lang, "devices.sch_why_"+why)
	}
	msg := s.tr.T(lang, "devices.sch_run_"+status, data)
	if text != "" {
		msg += "\n" + text
	}
	return msg
}
