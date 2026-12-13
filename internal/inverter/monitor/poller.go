package monitor

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/Octanium91/home-bot-go/internal/domain"
)

const (
	// maxBackoff caps the exponential retry delay while an inverter is offline.
	maxBackoff = time.Minute
	// minReadTimeout / maxReadTimeout clamp the per-read deadline derived from
	// the poll interval.
	minReadTimeout = 2 * time.Second
	maxReadTimeout = 30 * time.Second
	// rollupInterval is how often the summaries of the home's yesterday and
	// today are brought up to date (poller.maybeRollUp).
	rollupInterval = 15 * time.Minute
	// chargeAfterRestore is how long after the people were told the grid is
	// back the charging that starts is journaled only: the inverter takes
	// the grid a minute or so after it returns, and charging the battery
	// that carried the house is what follows.
	chargeAfterRestore = 10 * time.Minute
)

// poller owns one inverter: it reads telemetry on a schedule, runs the
// evaluator, persists state / events / history and hands events to the
// Monitor for notification. Exactly one goroutine (run) touches the driver,
// so drivers need not be safe for concurrent use; State() and Refresh()
// reach the loop through a mutex and a request channel respectively.
type poller struct {
	m      *Monitor
	inv    *domain.Inverter
	cfg    domain.MonitorConfig
	logger *slog.Logger

	// readTimeout bounds one driver open / read.
	readTimeout time.Duration

	// mu guards state.
	mu    sync.Mutex
	state *domain.InverterState

	// drv is only used by the run goroutine.
	drv domain.Driver
	// restoredTold is when the people were last told the grid is back, and
	// rolledAt when the day summaries were last brought up to date; clock
	// keeps the history and the days from being dated by a wall clock that
	// jumped while Telegram's time is not known (made is when the poller was
	// made, for the elapsed time), and clockOff tells that the clock is off.
	// Only the run goroutine uses them.
	restoredTold time.Time
	rolledAt     time.Time
	clock        domain.ClockGuard
	made         time.Time
	clockOff     bool

	refreshCh chan refreshRequest
	cancel    context.CancelFunc
	done      chan struct{}

	// infoAt is when the device information was last read on a fresh
	// connection; found holds the event of another inverter found behind
	// the logger, for the sample to tell.
	infoAt time.Time
	found  []domain.InverterEvent

	// tr keeps the records of the grid (trace.go) and nextFullAt is when
	// the next regular read is due; only the run goroutine uses them.
	tr         tracer
	nextFullAt time.Time
}

// infoEvery bounds how often a fresh connection reads the device
// information again (the serial, the model, the rated power): an inverter
// replaced behind the same logger shows there. maxRatedPowerW is the most a
// rated power read from the registers is believed.
const (
	infoEvery      = 10 * time.Minute
	maxRatedPowerW = 200_000
)

// inverter returns the inverter the poller follows (Reload compares it from
// another goroutine; the poller itself changes it in checkDevice).
func (p *poller) inverter() *domain.Inverter {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.inv
}

// refreshRequest asks the run loop to take a sample right now.
type refreshRequest struct {
	ctx   context.Context
	reply chan refreshResult
}

// refreshResult is the outcome of a forced sample.
type refreshResult struct {
	t   *domain.Telemetry
	err error
}

// newPoller prepares a poller; start launches it.
func newPoller(m *Monitor, inv *domain.Inverter) *poller {
	rt := m.cfg.PollInterval
	if rt < minReadTimeout {
		rt = minReadTimeout
	}
	if rt > maxReadTimeout {
		rt = maxReadTimeout
	}
	return &poller{
		m:           m,
		inv:         inv,
		cfg:         m.cfg,
		logger:      m.logger.With("inverter", inv.ID, "name", displayName(inv)),
		readTimeout: rt,
		state:       &domain.InverterState{InverterID: inv.ID},
		refreshCh:   make(chan refreshRequest),
		done:        make(chan struct{}),
		clock:       domain.ClockGuard{Tolerance: clockTolerance},
		made:        time.Now(),
	}
}

// start launches the run goroutine. The poller gets its own cancellable
// context so that Reload (which may run under a short Telegram request
// context) never ties a long-lived worker to the request's lifetime.
func (p *poller) start() {
	ctx, cancel := context.WithCancel(context.Background())
	p.cancel = cancel
	go p.run(ctx)
}

// stop cancels the run goroutine and waits for it to exit.
func (p *poller) stop() {
	if p.cancel != nil {
		p.cancel()
	}
	<-p.done
}

// snapshot returns a copy of the current state.
func (p *poller) snapshot() *domain.InverterState {
	p.mu.Lock()
	defer p.mu.Unlock()
	return cloneState(p.state, p.inv.ID)
}

// refresh asks the run loop for an immediate sample and waits for its
// result, bounded by ctx. The sample itself runs under the poller's own
// context so a caller giving up never interrupts persistence.
func (p *poller) refresh(ctx context.Context) (*domain.Telemetry, error) {
	req := refreshRequest{ctx: ctx, reply: make(chan refreshResult, 1)}
	select {
	case p.refreshCh <- req:
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-p.done:
		return nil, fmt.Errorf("monitor: poller stopped: %w", domain.ErrNotFound)
	}
	select {
	case res := <-req.reply:
		return res.t, res.err
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-p.done:
		return nil, fmt.Errorf("monitor: poller stopped: %w", domain.ErrNotFound)
	}
}

// run is the poll loop. The first sample is taken immediately; afterwards
// the delay between samples is PollInterval, growing exponentially (up to
// maxBackoff) while the device is offline. A Refresh request is served in
// between and restarts the regular cadence.
func (p *poller) run(ctx context.Context) {
	defer close(p.done)
	defer p.closeDriver()

	p.loadState(ctx)

	timer := time.NewTimer(0)
	defer timer.Stop()
	// The light reads of the records (trace.go), between the regular ones.
	fast := time.NewTimer(time.Hour)
	fast.Stop()
	defer fast.Stop()
	var fastC <-chan time.Time
	armFast := func() {
		fastC = nil
		if p.tracing() && !p.tr.off {
			fast.Reset(p.fastDelay())
			fastC = fast.C
		}
	}
	rearm := func() {
		if !timer.Stop() {
			select {
			case <-timer.C:
			default:
			}
		}
		d := p.nextDelay()
		p.nextFullAt = time.Now().Add(d)
		timer.Reset(d)
	}
	armFast()
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
			_, _ = p.sample(ctx)
			d := p.nextDelay()
			p.nextFullAt = time.Now().Add(d)
			timer.Reset(d)
		case <-fastC:
			if p.fastTick(ctx) {
				// The grid changed: a regular read tells it at once.
				_, _ = p.sample(ctx)
				rearm()
			}
			armFast()
		case req := <-p.refreshCh:
			t, err := p.sample(ctx)
			select {
			case req.reply <- refreshResult{t: t, err: err}:
			default: // reply is buffered; a vanished caller is fine
			}
			rearm()
		}
	}
}

// loadState restores the persisted FSM state so prolonged-condition timers
// survive restarts. ErrNotFound (a brand-new inverter) or any other failure
// starts from a fresh, uninitialised state, which suppresses edge events on
// the first sample.
func (p *poller) loadState(ctx context.Context) {
	st, err := p.m.repos.InverterStates.Get(ctx, p.inv.ID)
	switch {
	case err == nil && st != nil:
		st = cloneState(st, p.inv.ID)
		sanitizeState(st, time.Now())
	case errors.Is(err, domain.ErrNotFound):
		st = &domain.InverterState{InverterID: p.inv.ID}
	default:
		p.logger.Warn("monitor: load persisted state, starting fresh", "err", err)
		st = &domain.InverterState{InverterID: p.inv.ID}
	}
	// A new poller tries the light reads of the records again.
	st.TracePaused = false
	p.mu.Lock()
	p.state = st
	p.mu.Unlock()
}

// sample performs one read-evaluate-persist-notify cycle and returns the
// telemetry (nil on a failed read) together with the read error.
func (p *poller) sample(ctx context.Context) (*domain.Telemetry, error) {
	now := time.Now()
	t, readErr := p.read(ctx)

	p.mu.Lock()
	var events []domain.InverterEvent
	if readErr != nil {
		p.state, events = EvaluateFailure(p.state, p.inv, readErr, now, p.cfg)
	} else {
		p.state, events = Evaluate(p.state, p.inv, t, now, p.cfg)
	}
	events = append(events, p.found...)
	p.found = nil
	p.mu.Unlock()

	if ctx.Err() != nil {
		// Shutting down: the repositories would refuse the context anyway.
		return t, readErr
	}
	if readErr != nil {
		p.logger.Debug("monitor: read failed", "err", readErr)
	} else if err := p.m.repos.Inverters.TouchLastSeen(ctx, p.inv.ID, now); err != nil {
		p.logger.Warn("monitor: touch last seen", "err", err)
	}
	if readErr == nil && p.tracing() {
		s := traceSampleOf(t, true)
		p.tr.lastFull = &s
		p.pushSample(ctx, s)
	}

	// Deliver and store events before persisting the state: if the process
	// dies in between, a duplicate alert after restart is preferable to a
	// silently lost "grid lost".
	p.handleEvents(ctx, events, now)
	if p.clockSane(now, time.Since(p.made)) {
		if readErr == nil {
			p.maybeHistory(ctx, now)
		}
		p.maybeRollUp(ctx, now)
	}
	if err := p.m.repos.InverterStates.Save(ctx, p.snapshot()); err != nil {
		p.logger.Warn("monitor: persist state", "err", err)
	}
	return t, readErr
}

// read opens the driver lazily and fetches one sample. Any failure drops
// the driver so the next attempt dials afresh: a Modbus / Solarman session
// that errored is rarely usable in place, and reconnecting is cheap.
func (p *poller) read(ctx context.Context) (*domain.Telemetry, error) {
	if p.drv == nil {
		octx, cancel := context.WithTimeout(ctx, p.readTimeout)
		d, err := p.m.open(octx, p.inv)
		cancel()
		if err != nil {
			return nil, fmt.Errorf("open driver: %w", err)
		}
		if d == nil {
			return nil, errors.New("open driver: factory returned nil")
		}
		p.drv = d
		if time.Since(p.infoAt) >= infoEvery {
			p.infoAt = time.Now()
			p.checkDevice(ctx)
		}
	}
	rctx, cancel := context.WithTimeout(ctx, p.readTimeout)
	defer cancel()
	t, err := p.drv.Read(rctx)
	if err != nil {
		p.closeDriver()
		return nil, fmt.Errorf("read telemetry: %w", err)
	}
	if t == nil {
		p.closeDriver()
		return nil, errors.New("read telemetry: driver returned no sample")
	}
	if t.TakenAt.IsZero() {
		t.TakenAt = time.Now()
	}
	return t, nil
}

// checkDevice reads the device information on a fresh connection and takes
// over what changed: the model, the rated power read from the registers
// (unless the owner gave it), the serial. Another serial behind the same
// logger is another inverter: its lifetime energy counters start anew (not
// a glitch of the old ones), and the owner is told (EventDeviceChanged).
func (p *poller) checkDevice(ctx context.Context) {
	ictx, cancel := context.WithTimeout(ctx, p.readTimeout)
	info, err := p.drv.Info(ictx)
	cancel()
	if err != nil || info == nil {
		p.logger.Debug("monitor: read the device information", "err", err)
		return
	}
	inv := *p.inv
	serial, model := strings.TrimSpace(info.Serial), strings.TrimSpace(info.Model)
	replaced := serial != "" && inv.Serial != "" && serial != inv.Serial
	changed := false
	if serial != "" && serial != inv.Serial {
		inv.Serial, changed = serial, true
	}
	if model != "" && model != inv.Model {
		inv.Model, changed = model, true
	}
	if rated := info.RatedPowerW; rated > 0 && rated <= maxRatedPowerW && rated != inv.RatedPowerW &&
		(replaced || inv.RatedPowerSource != domain.RatedPowerFromUser) {
		inv.RatedPowerW, inv.RatedPowerSource, changed = rated, domain.RatedPowerFromRegister, true
	}
	if !changed {
		return
	}
	if err := p.m.repos.Inverters.Update(ctx, &inv); err != nil {
		p.logger.Warn("monitor: store the device information", "err", err)
		return
	}
	old := p.inv
	p.mu.Lock()
	p.inv = &inv
	if replaced {
		p.state.Counters = nil
		p.found = append(p.found, domain.InverterEvent{
			InverterID: inv.ID, Type: domain.EventDeviceChanged, OccurredAt: time.Now(),
			Details: map[string]any{
				detailModel: inv.Model, detailSerial: inv.Serial, detailOldSerial: old.Serial, detailRatedW: inv.RatedPowerW,
			},
		})
	}
	p.mu.Unlock()
	p.logger.Info("monitor: the device information changed", "replaced", replaced, "serial", inv.Serial,
		"model", inv.Model, "rated_w", inv.RatedPowerW, "was_serial", old.Serial, "was_rated_w", old.RatedPowerW)
}

// closeDriver releases the connection (if any).
func (p *poller) closeDriver() {
	if p.drv == nil {
		return
	}
	if err := p.drv.Close(); err != nil {
		p.logger.Debug("monitor: close driver", "err", err)
	}
	p.drv = nil
}

// handleEvents tells the people of the home about the events of a sample
// and stores each with whether it went out; storage failures are logged
// but never fatal. A solar station's routine (solarRoutine) is journaled
// only. Events that always come together make one message: the grid lost
// and the battery taking over in one sample go out as one line, and the
// charging that starts once the inverter takes the returned grid again is
// journaled only, the grid's return having been told (chargeAfterRestore).
func (p *poller) handleEvents(ctx context.Context, events []domain.InverterEvent, now time.Time) {
	if len(events) == 0 {
		return
	}
	st := p.snapshot()
	solar := p.inv.SolarStation(st)
	// The grid lost and the battery taking over tell how long the battery
	// will carry the house.
	for i := range events {
		if events[i].Type == domain.EventGridLost || events[i].Type == domain.EventOnBattery {
			p.m.addOutageForecast(ctx, p.inv.ID, st.Last, &events[i], now)
		}
	}
	for i := 0; i < len(events); i++ {
		ev := &events[i]
		switch {
		case solar && solarRoutine(ev, st):
			// Journaled only: a solar station's every day.
		case quietVoltage(ev):
			// Journaled only: another episode soon after one told.
		case ev.Type == domain.EventSolarFound && p.inv.ModeOrAuto() != domain.ModeAuto:
			// Panels found: news only to the auto mode, which turns to them.
		case ev.Type == domain.EventGridLost && i+1 < len(events) && events[i+1].Type == domain.EventOnBattery:
			i++
			p.m.tell(ctx, p.inv, st, ev, &events[i])
		case ev.Type == domain.EventChargingStarted && !p.restoredTold.IsZero() && now.Sub(p.restoredTold) < chargeAfterRestore:
			// Journaled only: the grid's return was told.
		default:
			p.m.tell(ctx, p.inv, st, ev)
			if ev.Type == domain.EventGridRestored && ev.Notified {
				p.restoredTold = now
			}
		}
	}
	for i := range events {
		ev := &events[i]
		if err := p.m.repos.InverterEvents.Create(ctx, ev); err != nil {
			p.logger.Warn("monitor: store event", "event", ev.Type, "err", err)
		}
		p.logger.Info("monitor: inverter event", "event", ev.Type, "notified", ev.Notified, "details", ev.Details)
	}
	if p.tracing() {
		p.startTraces(ctx, events)
	}
}

// maybeHistory writes the last sample (its energy counters checked, see
// acceptEnergy) as a history row when HistoryInterval has elapsed since the
// previous one, tracking the moment in state.LastHistoryAt so the cadence
// survives restarts.
func (p *poller) maybeHistory(ctx context.Context, now time.Time) {
	p.mu.Lock()
	due := p.state.LastHistoryAt == nil || now.Sub(*p.state.LastHistoryAt) >= p.cfg.HistoryInterval
	var last *domain.Telemetry
	if due {
		at := now
		p.state.LastHistoryAt = &at
		last = cloneTelemetry(p.state.Last)
		if last != nil {
			// The extremes of every sample since the row before.
			last.GridVoltageMin, last.GridVoltageMax = p.state.MinuteVoltageMin, p.state.MinuteVoltageMax
		}
		p.state.MinuteVoltageMin, p.state.MinuteVoltageMax = 0, 0
	}
	p.mu.Unlock()
	if last == nil {
		return
	}
	if err := p.m.repos.InverterStates.SaveTelemetry(ctx, p.inv.ID, last); err != nil {
		p.logger.Warn("monitor: save telemetry history", "err", err)
	}
}

// maybeRollUp brings the summaries of the home's yesterday and today up to
// date every rollupInterval (InverterStateRepository.RollUpDay): yesterday's
// takes in its last minutes after midnight, and an outage going on keeps
// counting in both.
func (p *poller) maybeRollUp(ctx context.Context, now time.Time) {
	if !p.rolledAt.IsZero() && now.Sub(p.rolledAt) < rollupInterval {
		return
	}
	p.rolledAt = now
	today := midnight(now, p.homeLocation(ctx))
	for _, from := range []time.Time{today.AddDate(0, 0, -1), today} {
		if err := p.m.repos.InverterStates.RollUpDay(ctx, p.inv.ID, from, from.AddDate(0, 0, 1), now); err != nil {
			p.logger.Warn("monitor: roll up a day", "day", from.Format(time.DateOnly), "err", err)
		}
	}
}

// homeLocation returns the time zone of the home of the inverter (UTC when
// it cannot be read).
func (p *poller) homeLocation(ctx context.Context) *time.Location {
	u, err := p.m.repos.Users.GetByID(ctx, p.inv.UserID)
	if err != nil {
		p.logger.Debug("monitor: the home's time zone", "err", err)
		return time.UTC
	}
	return u.Location()
}

// midnight returns the start of the day of t in loc.
func midnight(t time.Time, loc *time.Location) time.Time {
	y, m, d := t.In(loc).Date()
	return time.Date(y, m, d, 0, 0, 0, 0, loc)
}

// nextDelay returns the wait before the next scheduled sample. Until the
// offline threshold is reached the normal interval is kept (so "offline" is
// detected after OfflineAfterErrors x PollInterval); afterwards the delay
// doubles per failure up to maxBackoff to avoid hammering a dead host.
func (p *poller) nextDelay() time.Duration {
	p.mu.Lock()
	errs := p.state.ConsecutiveErrors
	p.mu.Unlock()

	base := p.cfg.PollInterval
	if errs < p.cfg.OfflineAfterErrors {
		return base
	}
	limit := maxBackoff
	if base > limit {
		limit = base
	}
	d := base
	for i := errs - p.cfg.OfflineAfterErrors; i >= 0 && d < limit; i-- {
		d *= 2
	}
	if d > limit {
		d = limit
	}
	return d
}

// clockTolerance is how far the wall clock may be off Telegram's time, or
// drift from the elapsed time, and still date the history and the days.
const clockTolerance = 2 * time.Minute

// clockSane reports whether the history and the days may be dated by the
// wall clock now (mono: the poller's elapsed time). It must agree with
// Telegram's time (domain.ServerTime), which then anchors poller.clock;
// while that time is not known (no internet, which is when an outage makes
// the history matter most) the clock must not have jumped since
// (domain.ClockGuard). Off is logged once, and so is the clock back in
// line, which also forgets the times the jump left in the state ahead of
// now (sanitizeState).
func (p *poller) clockSane(now time.Time, mono time.Duration) bool {
	agrees, known := p.m.server.Load().Check(now, clockTolerance)
	ok := agrees
	switch {
	case agrees:
		p.clock.Anchor(now, mono)
	case !known:
		ok = p.clock.Check(now, mono)
	}
	switch {
	case !ok && !p.clockOff:
		p.logger.Warn("monitor: the wall clock is off, history and days wait", "now", now.Round(0), "telegram_known", known)
	case ok && p.clockOff:
		p.logger.Info("monitor: the wall clock is in line again", "now", now.Round(0))
		p.mu.Lock()
		sanitizeState(p.state, now)
		p.mu.Unlock()
	}
	p.clockOff = !ok
	return ok
}

// sanitizeState forgets the times of a stored state that lie ahead of now:
// a state saved while the wall clock ran ahead would otherwise stop the
// history (LastHistoryAt) until the clock catches up, keep timers from
// running out and hold the energy counters to readings from the future.
func sanitizeState(st *domain.InverterState, now time.Time) {
	limit := now.Add(time.Minute)
	for _, t := range []**time.Time{&st.LastSeenAt, &st.LastHistoryAt, &st.OverheatSince, &st.FullLoadSince,
		&st.PVStoppedSince, &st.OffGridSince, &st.SolarFrom} {
		if *t != nil && (*t).After(limit) {
			*t = nil
		}
	}
	window := st.DrainWindow[:0]
	for _, s := range st.DrainWindow {
		if !s.At.After(limit) {
			window = append(window, s)
		}
	}
	st.DrainWindow = window
	for c, b := range st.Counters {
		if b.At.After(limit) || (b.Off != nil && b.Off.After(limit)) {
			delete(st.Counters, c)
		}
	}
}

// quietVoltage reports whether ev is a voltage episode (or its end) to be
// journaled only (evaluateVoltage: soon after one told).
func quietVoltage(ev *domain.InverterEvent) bool {
	if ev.Type != domain.EventGridVoltage && ev.Type != domain.EventGridVoltageNormal {
		return false
	}
	q, _ := ev.Details[detailQuiet].(bool)
	return q
}
