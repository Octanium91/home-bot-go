package devices

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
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
	whyClock   = "clock"
	whyError   = "error"
)

// keepRuns is how long the runs of the schedules are kept.
const keepRuns = 90 * 24 * time.Hour

// The errors of the schedules.
var (
	ErrTooMany = errors.New("devices: too many schedules")
	ErrPast    = errors.New("devices: the time has passed")
	// ErrNoPlace: the sunrise needs the city of the home.
	ErrNoPlace = errors.New("devices: the place of the home is not known")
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
	// broker, and why; settled the last occurrence of each schedule that
	// is recorded; unfinished the outcomes not stored yet.
	waiting    map[runKey]string
	settled    map[int64]int64
	unfinished map[runKey]outcome
	// The wall clock: trusted once Telegram confirmed it, then guarded;
	// the last time it was not, from heldFrom for heldFor, until backAt.
	guard    domain.ClockGuard
	trusted  bool
	clockOff bool
	heldFrom time.Duration
	heldFor  time.Duration
	backAt   time.Time
	// reconciled: the runs a previous start left are told; prunedAt is
	// when the old runs were deleted (monotonic).
	reconciled bool
	prunedAt   time.Duration
	// placeOf tells where a home is; places keeps its answers.
	placeOf func(ctx context.Context, homeID int64) (lat, lon float64, err error)
	places  map[int64]placeAt

	running atomic.Bool
	now     func() time.Time
	mono    func() time.Duration
	start   time.Time
}

// runKey is an occurrence of a schedule: its id and the Unix time it is
// due (a time.Time with its zone would not compare equal across passes).
type runKey struct {
	id  int64
	due int64
}

// placeAt is where a home is, as asked at (monotonic).
type placeAt struct {
	lat, lon float64
	err      error
	at       time.Duration
}

// outcome is the outcome of a run to store.
type outcome struct {
	due          time.Time
	status, text string
}

// NewSchedules returns the schedules of the devices of hub; server is
// Telegram's time, which confirms the wall clock.
func NewSchedules(repos *domain.Repositories, hub *Hub, tr *i18n.Translator, server *domain.ServerTime, logger *slog.Logger) *Schedules {
	if logger == nil {
		logger = slog.Default()
	}
	s := &Schedules{repos: repos, hub: hub, tr: tr, log: logger, server: server, waiting: map[runKey]string{},
		settled: map[int64]int64{}, unfinished: map[runKey]outcome{}, places: map[int64]placeAt{},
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

// location is the time zone of the home.
func (s *Schedules) location(ctx context.Context, homeID int64) (*time.Location, error) {
	u, err := s.repos.Users.GetByID(ctx, homeID)
	if err != nil {
		return nil, err
	}
	return u.Location(), nil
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
	if err := sc.Validate(); err != nil {
		return v, err
	}
	for _, c := range sc.Conditions {
		if c.Kind == domain.CondState && !stateCondition(&v, c) {
			return v, fmt.Errorf("%w: a condition on a state the device does not have", domain.ErrValidation)
		}
	}
	loc, err := s.location(ctx, sc.HomeID)
	if err != nil {
		return v, err
	}
	sun := s.sunFor(ctx, sc.HomeID)
	if sc.Kind == domain.KindSun {
		if _, _, err := s.place(ctx, sc.HomeID); err != nil {
			return v, ErrNoPlace
		}
	}
	if _, ahead := sc.Next(s.stamp(), loc, sun); !ahead {
		return v, ErrPast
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
	d := map[string]any{"kind": sc.Kind, "spec": sc.Spec, "params": sc.Params}
	if len(sc.Conditions) > 0 {
		d["conditions"] = sc.Conditions
	}
	return d
}

// stateCondition reports whether c names a state of v that can be a
// condition (bool or enum) with a value it may have.
func stateCondition(v *View, c domain.ScheduleCondition) bool {
	if v.Manifest == nil {
		return false
	}
	for i := range v.Manifest.States {
		d := &v.Manifest.States[i]
		if d.ID != c.State {
			continue
		}
		switch d.Type {
		case TypeBool:
			return c.Value == "true" || c.Value == "false"
		case TypeEnum:
			return slices.Contains(d.Values, c.Value)
		}
	}
	return false
}

// SetPlace sets where the homes are (their latitude and longitude), for
// the sunrise and the sunset.
func (s *Schedules) SetPlace(place func(ctx context.Context, homeID int64) (lat, lon float64, err error)) {
	s.mu.Lock()
	s.placeOf = place
	s.mu.Unlock()
}

// place returns where the home is, asked at most hourly per home.
func (s *Schedules) place(ctx context.Context, homeID int64) (lat, lon float64, err error) {
	s.mu.Lock()
	of := s.placeOf
	p, ok := s.places[homeID]
	s.mu.Unlock()
	if of == nil {
		return 0, 0, ErrNoPlace
	}
	if ok && s.mono()-p.at < time.Hour {
		return p.lat, p.lon, p.err
	}
	lat, lon, err = of(ctx, homeID)
	if err != nil && ctx.Err() != nil {
		return 0, 0, err // not cached: the next pass asks again
	}
	s.mu.Lock()
	s.places[homeID] = placeAt{lat, lon, err, s.mono()}
	s.mu.Unlock()
	return lat, lon, err
}

// sunFor is the sunrise and the sunset at the home (none when its place
// is not known).
func (s *Schedules) sunFor(ctx context.Context, homeID int64) domain.SunFunc {
	return func(day time.Time) (time.Time, time.Time, bool) {
		lat, lon, err := s.place(ctx, homeID)
		if err != nil {
			return time.Time{}, time.Time{}, false
		}
		return domain.SunTimes(day.Year(), day.Month(), day.Day(), lat, lon)
	}
}

// NextRun returns the next occurrence of a schedule.
func (s *Schedules) NextRun(ctx context.Context, sc *domain.DeviceSchedule) (time.Time, bool) {
	loc, err := s.location(ctx, sc.HomeID)
	if err != nil {
		return time.Time{}, false
	}
	return sc.Next(s.now(), loc, s.sunFor(ctx, sc.HomeID))
}

// PowerKnown reports whether the state of the home tells the grid and the
// battery (a condition on them can be met).
func (s *Schedules) PowerKnown(ctx context.Context) bool {
	h := s.hub.HomeNow(ctx)
	return h != nil && h.Grid != nil
}

// SunToday returns today's sunrise and sunset at the home.
func (s *Schedules) SunToday(ctx context.Context, homeID int64) (rise, set time.Time, ok bool) {
	loc, err := s.location(ctx, homeID)
	if err != nil {
		return time.Time{}, time.Time{}, false
	}
	n := s.now().In(loc)
	return s.sunFor(ctx, homeID)(time.Date(n.Year(), n.Month(), n.Day(), 0, 0, 0, 0, time.UTC))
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
	sc.CreatedBy, sc.Enabled, sc.PausedWhy, sc.UpdatedAt = u.ID, true, "", s.stamp()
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
	sc.CreatedBy, sc.UpdatedAt = u.ID, s.stamp()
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
		sc.Enabled, sc.PausedWhy, sc.CreatedBy, sc.UpdatedAt = true, "", u.ID, s.stamp()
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
	if err := s.repos.DeviceSchedules.SetReport(ctx, homeID, id, report); err != nil {
		return nil, err
	}
	sc.Report = report
	return sc, nil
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

// unknown finishes, as unknown, the runs a previous start claimed and never
// finished; false when they could not be read (the next pass tries again).
func (s *Schedules) unknown(ctx context.Context) bool {
	runs, err := s.repos.DeviceSchedules.Started(ctx, time.Now().AddDate(100, 0, 0))
	if err != nil {
		s.log.Warn("devices: the runs that did not finish", "err", err)
		return false
	}
	for _, run := range runs {
		if !s.finish(ctx, runKey{run.ScheduleID, run.DueAt.Unix()}, run.DueAt, domain.RunUnknown, "") {
			continue
		}
		sc, err := s.repos.DeviceSchedules.Get(ctx, run.HomeID, run.ScheduleID)
		if err != nil {
			continue
		}
		loc, err := s.location(ctx, sc.HomeID)
		if err != nil {
			loc = time.UTC
		}
		s.record(ctx, sc, domain.EntryScheduleMissed, map[string]any{"due": run.DueAt.UTC().Format(time.RFC3339), "why": domain.RunUnknown})
		s.report(ctx, sc, loc, run.DueAt, domain.RunUnknown, "", "")
		s.done(ctx, sc)
	}
	return true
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
		s.heldFrom = mono
		s.log.Warn("devices: the wall clock is not confirmed, the schedules wait", "now", now.Round(0), "telegram_known", known)
	case ok && s.clockOff:
		s.heldFor, s.backAt = mono-s.heldFrom, now
		s.log.Info("devices: the wall clock is confirmed, the schedules run", "now", now.Round(0))
	}
	s.clockOff = !ok
	return ok
}

// stamp is the time a change is saved at: Telegram's when it is known (a
// wrong wall clock must not date a schedule into the future).
func (s *Schedules) stamp() time.Time {
	if t, ok := s.server.Now(); ok {
		return t
	}
	return s.now()
}

// Pass looks at every enabled schedule once; the runs it starts finish
// before it returns.
func (s *Schedules) Pass(ctx context.Context) {
	if !s.running.CompareAndSwap(false, true) {
		return
	}
	defer s.running.Store(false)
	if !s.reconciled {
		s.reconciled = s.unknown(ctx)
	}
	s.retryFinish(ctx)
	list, err := s.repos.DeviceSchedules.ListEnabled(ctx)
	if err != nil {
		s.log.Warn("devices: the schedules", "err", err)
		return
	}
	now := s.now()
	if len(list) == 0 || !s.clockOK(now) {
		return
	}
	s.housekeep(ctx, now)
	var wg sync.WaitGroup
	locs := map[int64]*time.Location{}
	for _, sc := range list {
		loc, ok := locs[sc.HomeID]
		if !ok {
			if loc, err = s.location(ctx, sc.HomeID); err != nil {
				// Not UTC instead: a schedule must not run at another hour.
				s.log.Warn("devices: the time zone of a home", "home", sc.HomeID, "err", err)
				continue
			}
			locs[sc.HomeID] = loc
		}
		if run := s.consider(ctx, sc, now, loc, s.sunFor(ctx, sc.HomeID)); run != nil {
			wg.Go(run)
		}
	}
	wg.Wait()
}

// housekeep forgets the occurrences long past and, once a day, deletes the
// runs older than keepRuns.
func (s *Schedules) housekeep(ctx context.Context, now time.Time) {
	old := now.Add(-8 * 24 * time.Hour).Unix()
	s.mu.Lock()
	for k := range s.waiting {
		if k.due < old {
			delete(s.waiting, k)
		}
	}
	for id, due := range s.settled {
		if due < old {
			delete(s.settled, id)
		}
	}
	s.mu.Unlock()
	if mono := s.mono(); s.prunedAt == 0 || mono-s.prunedAt > 24*time.Hour {
		if err := s.repos.DeviceSchedules.Prune(ctx, now.Add(-keepRuns)); err != nil {
			s.log.Warn("devices: prune the runs of the schedules", "err", err)
			return
		}
		s.prunedAt = mono
	}
}

// consider decides about the latest occurrence of a schedule; it returns
// the run to start, if any.
func (s *Schedules) consider(ctx context.Context, sc *domain.DeviceSchedule, now time.Time, loc *time.Location, sun domain.SunFunc) func() {
	due, ok := sc.Due(now, loc, sun)
	if !ok {
		return nil
	}
	// An occurrence before the schedule was saved is not its own; a save
	// dated ahead of the clock (it was wrong then) is not trusted.
	if saved := sc.UpdatedAt; !saved.After(now.Add(scheduleClockTolerance)) && due.Before(saved) {
		return nil
	}
	key := runKey{sc.ID, due.Unix()}
	s.mu.Lock()
	settled := s.settled[sc.ID] == key.due
	s.mu.Unlock()
	if settled {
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
	if now.Sub(due) > grace {
		s.missed(ctx, sc, loc, due, key)
		return nil
	}
	creator, err := s.repos.Users.GetByID(ctx, sc.CreatedBy)
	switch {
	case errors.Is(err, domain.ErrNotFound) || err == nil && (!creator.Active() || creator.Home() != sc.HomeID):
		s.pause(ctx, sc, loc, domain.PausedNotAllowed)
		return nil
	case err != nil:
		s.log.Warn("devices: the author of a schedule", "schedule", sc.ID, "err", err)
		return nil
	}
	if v.Manifest == nil {
		s.wait(key, whyOffline)
		return nil
	}
	if def == nil {
		s.pause(ctx, sc, loc, domain.PausedNoAction)
		return nil
	}
	if _, err := def.CheckParams(sc.Params); err != nil {
		s.pause(ctx, sc, loc, domain.PausedParams)
		return nil
	}
	if !v.MayUse(creator, sc.Action) {
		s.pause(ctx, sc, loc, domain.PausedNotAllowed)
		return nil
	}
	if _, _, connected := s.hub.Broker(); !connected && !v.WiFi() {
		s.wait(key, whyBroker)
		return nil
	}
	if !v.Online {
		s.wait(key, whyOffline)
		return nil
	}
	if skip := s.unmet(ctx, sc, &v); skip != nil {
		s.skipped(ctx, sc, loc, due, key, skip)
		return nil
	}
	claimed, err := s.repos.DeviceSchedules.Claim(ctx, sc.ID, due, domain.RunStarted, now)
	if err != nil {
		s.log.Warn("devices: claim a run", "schedule", sc.ID, "err", err)
		return nil
	}
	s.settle(key)
	if !claimed {
		s.done(ctx, sc)
		return nil
	}
	return func() { s.run(ctx, sc, loc, creator, due, key) }
}

func (s *Schedules) wait(key runKey, why string) {
	s.mu.Lock()
	s.waiting[key] = why
	s.mu.Unlock()
}

// settle notes that the occurrence is recorded: the passes after it leave
// it alone without asking the database.
func (s *Schedules) settle(key runKey) {
	s.mu.Lock()
	s.settled[key.id] = key.due
	delete(s.waiting, key)
	s.mu.Unlock()
}

// missedWhy is why an occurrence did not go out: what it waited for, the
// clock that was not confirmed then, else the bot was not running.
func (s *Schedules) missedWhy(key runKey, due time.Time, grace time.Duration) string {
	s.mu.Lock()
	why, ok := s.waiting[key]
	s.mu.Unlock()
	switch {
	case ok:
		return why
	case s.heldFor > 2*scheduleEvery && !s.backAt.IsZero() &&
		due.After(s.backAt.Add(-s.heldFor-grace)) && !due.After(s.backAt):
		return whyClock
	}
	return whyBotDown
}

// missed records an occurrence that did not go out in time, once.
func (s *Schedules) missed(ctx context.Context, sc *domain.DeviceSchedule, loc *time.Location, due time.Time, key runKey) {
	claimed, err := s.repos.DeviceSchedules.Claim(ctx, sc.ID, due, domain.RunMissed, s.now())
	if err != nil {
		s.log.Warn("devices: claim a run", "schedule", sc.ID, "err", err)
		return
	}
	grace := scheduleGrace
	if v, ok := s.hub.Get(sc.HomeID, sc.DeviceID); ok && v.Manifest != nil {
		if d, found := v.Manifest.Action(sc.Action); found && d.Confirm {
			grace = scheduleGraceConfirm
		}
	}
	why := s.missedWhy(key, due, grace)
	s.settle(key)
	if !claimed {
		s.done(ctx, sc)
		return
	}
	s.finish(ctx, key, due, domain.RunMissed, why)
	s.log.Info("devices: a schedule missed", "schedule", sc.ID, "due", due, "why", why)
	s.record(ctx, sc, domain.EntryScheduleMissed, map[string]any{"due": due.UTC().Format(time.RFC3339), "why": why})
	s.report(ctx, sc, loc, due, domain.RunMissed, why, "")
	s.done(ctx, sc)
}

// unmet returns the first condition of the schedule that does not hold
// now, with its value (nil: all hold). A value not known does not hold.
func (s *Schedules) unmet(ctx context.Context, sc *domain.DeviceSchedule, v *View) *domain.SkippedText {
	var home *HomeState
	for _, c := range sc.Conditions {
		if c.Kind != domain.CondState && home == nil {
			if home = s.hub.HomeNow(ctx); home == nil {
				home = &HomeState{}
			}
		}
		ok, now := holds(c, home, v)
		if !ok {
			return &domain.SkippedText{Cond: c, Now: now}
		}
	}
	return nil
}

// holds checks a condition against the state of the home and of the
// device; now is the value it was checked against ("" not known).
func holds(c domain.ScheduleCondition, home *HomeState, v *View) (bool, string) {
	switch c.Kind {
	case domain.CondGrid:
		if home.Grid == nil {
			return false, ""
		}
		now := "off"
		if *home.Grid {
			now = "on"
		}
		return now == c.Value, now
	case domain.CondBatteryMin, domain.CondBatteryMax:
		if home.BatterySOC == nil {
			return false, ""
		}
		soc := *home.BatterySOC
		now := strconv.Itoa(soc)
		if c.Kind == domain.CondBatteryMin {
			return soc >= c.Number, now
		}
		return soc <= c.Number, now
	case domain.CondState:
		x, ok := v.State[c.State]
		if !ok || x == nil {
			return false, ""
		}
		now := fmt.Sprint(x)
		return now == c.Value, now
	}
	return false, ""
}

// skipped records an occurrence whose condition did not hold: nothing is
// sent; the author hears of it when they hear of every run.
func (s *Schedules) skipped(ctx context.Context, sc *domain.DeviceSchedule, loc *time.Location, due time.Time, key runKey, skip *domain.SkippedText) {
	body, _ := json.Marshal(skip)
	claimed, err := s.repos.DeviceSchedules.Claim(ctx, sc.ID, due, domain.RunSkipped, s.now())
	if err != nil {
		s.log.Warn("devices: claim a run", "schedule", sc.ID, "err", err)
		return
	}
	s.settle(key)
	if !claimed {
		s.done(ctx, sc)
		return
	}
	s.finish(ctx, key, due, domain.RunSkipped, string(body))
	s.log.Info("devices: a schedule skipped", "schedule", sc.ID, "due", due, "condition", skip.Cond.Kind, "now", skip.Now)
	s.record(ctx, sc, domain.EntryScheduleSkipped, map[string]any{"due": due.UTC().Format(time.RFC3339), "condition": skip.Cond, "now": skip.Now})
	s.report(ctx, sc, loc, due, domain.RunSkipped, "", string(body))
	s.done(ctx, sc)
}

// notSent is why a command of a run did not go out, by the error of Act
// ("" when it went out).
func notSent(err error) string {
	switch {
	case err == nil, errors.Is(err, ErrNoAnswer):
		return ""
	case errors.Is(err, ErrOffline):
		return whyOffline
	case errors.Is(err, ErrNotConnected):
		return whyBroker
	case errors.Is(err, ErrNotAllowed):
		return domain.PausedNotAllowed
	case errors.Is(err, ErrNoAction):
		return domain.PausedNoAction
	case errors.Is(err, ErrParam):
		return domain.PausedParams
	}
	return whyError
}

// run sends the command of an occurrence claimed and tells its outcome. It
// finishes on its own bounded context: a shutdown must not cut it between
// the command and its record.
func (s *Schedules) run(ctx context.Context, sc *domain.DeviceSchedule, loc *time.Location, creator *domain.User, due time.Time, key runKey) {
	rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), runTimeout)
	defer cancel()
	actx := domain.WithActor(withSchedule(rctx, sc.ID), creator.ID)
	res, err := s.hub.Act(actx, creator, sc.HomeID, sc.DeviceID, sc.Action, sc.Params)
	if why := notSent(err); why != "" {
		// Checked a moment ago, refused now: it did not go out.
		s.log.Warn("devices: a scheduled action not sent", "schedule", sc.ID, "err", err)
		s.finish(rctx, key, due, domain.RunMissed, why)
		s.record(rctx, sc, domain.EntryScheduleMissed, map[string]any{"due": due.UTC().Format(time.RFC3339), "why": why})
		s.report(rctx, sc, loc, due, domain.RunMissed, why, "")
		s.done(rctx, sc)
		return
	}
	status, text := domain.RunOK, Clean(res.Text, MaxText)
	switch {
	case err != nil:
		status, text = domain.RunNoAnswer, ""
	case !res.OK:
		status = domain.RunFailed
	}
	s.finish(rctx, key, due, status, text)
	s.log.Info("devices: a schedule ran", "schedule", sc.ID, "due", due, "status", status)
	s.report(rctx, sc, loc, due, status, "", text)
	s.done(rctx, sc)
}

// finish stores the outcome of a run, once more on a fresh context if it
// fails; failing again, the passes after it retry (a run left started would
// be told as unknown after a restart).
func (s *Schedules) finish(ctx context.Context, key runKey, due time.Time, status, text string) bool {
	err := s.repos.DeviceSchedules.Finish(ctx, key.id, due, status, text)
	if err != nil {
		fctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		err = s.repos.DeviceSchedules.Finish(fctx, key.id, due, status, text)
		cancel()
	}
	if err != nil {
		s.log.Warn("devices: finish a run", "schedule", key.id, "err", err)
		s.mu.Lock()
		s.unfinished[key] = outcome{due, status, text}
		s.mu.Unlock()
		return false
	}
	return true
}

func (s *Schedules) retryFinish(ctx context.Context) {
	s.mu.Lock()
	todo := maps.Clone(s.unfinished)
	s.mu.Unlock()
	for key, o := range todo {
		if err := s.repos.DeviceSchedules.Finish(ctx, key.id, o.due, o.status, o.text); err != nil && !errors.Is(err, domain.ErrNotFound) {
			continue
		}
		s.mu.Lock()
		delete(s.unfinished, key)
		s.mu.Unlock()
	}
}

// done ends a once schedule after its occurrence, unless it was changed
// meanwhile.
func (s *Schedules) done(ctx context.Context, sc *domain.DeviceSchedule) {
	if !sc.Once() || !sc.Enabled {
		return
	}
	if _, err := s.repos.DeviceSchedules.Stop(ctx, sc.ID, domain.PausedDone, sc.UpdatedAt); err != nil {
		s.log.Warn("devices: end a once schedule", "schedule", sc.ID, "err", err)
		return
	}
	sc.Enabled, sc.PausedWhy = false, domain.PausedDone
}

// pause stops a schedule that can no longer run as it was saved and tells
// its author and the owner; not when it was changed meanwhile.
func (s *Schedules) pause(ctx context.Context, sc *domain.DeviceSchedule, loc *time.Location, why string) {
	stopped, err := s.repos.DeviceSchedules.Stop(ctx, sc.ID, why, sc.UpdatedAt)
	if err != nil {
		s.log.Warn("devices: pause a schedule", "schedule", sc.ID, "err", err)
		return
	}
	if !stopped {
		return
	}
	sc.Enabled, sc.PausedWhy = false, why
	s.log.Info("devices: a schedule paused", "schedule", sc.ID, "why", why)
	s.record(ctx, sc, domain.EntrySchedulePaused, map[string]any{"why": why})
	s.report(ctx, sc, loc, time.Time{}, "paused", why, "")
}

// report tells the outcome of a schedule: its author every run (or only
// the failures), the owner the failures, misses and pauses by their alert
// level. Successes are quiet, failures sound but in a quiet night.
func (s *Schedules) report(ctx context.Context, sc *domain.DeviceSchedule, loc *time.Location, due time.Time, status, why, text string) {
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
	good := status == domain.RunOK || status == domain.RunSkipped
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
		case owner && !good && !author && u.Alerts.OrAll() != domain.AlertsNone:
		default:
			continue
		}
		lang := u.Lang()
		msg := s.reportText(lang, sc, &v, loc, now, due, status, why, text)
		id := strconv.FormatInt(sc.ID, 10)
		buttons := [][]domain.InlineButton{{
			{Text: s.tr.T(lang, "devices.btn_open"), Data: domain.CBDevice + strconv.FormatInt(v.ID, 10)},
			{Text: s.tr.T(lang, "devices.sch_btn_open"), Data: domain.CBSchedule + id},
		}}
		if status == domain.RunOK && author && !sc.Once() {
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

// reportText is the message of a run: the time it was due (with the date
// when not today), the device, the action with its params.
func (s *Schedules) reportText(lang domain.Language, sc *domain.DeviceSchedule, v *View, loc *time.Location, now, due time.Time, status, why, text string) string {
	data := map[string]any{"Device": v.Name(lang), "Action": ActionLabel(s.tr, lang, v, sc.Action, sc.Params)}
	if !due.IsZero() {
		local := due.In(loc)
		layout := "15:04"
		if n := now.In(loc); n.Year() != local.Year() || n.YearDay() != local.YearDay() {
			layout = "02.01 15:04"
		}
		data["Time"] = local.Format(layout)
	}
	if why != "" {
		data["Why"] = s.tr.T(lang, "devices.sch_why_"+why)
	}
	if status == domain.RunSkipped {
		var skip domain.SkippedText
		_ = json.Unmarshal([]byte(text), &skip)
		data["Why"], text = CondText(s.tr, lang, v, skip.Cond, &skip.Now), ""
	}
	msg := s.tr.T(lang, "devices.sch_run_"+status, data)
	if text != "" {
		msg += "\n" + text
	}
	return msg
}
