package monitor

import (
	"context"
	"errors"
	"math"
	"time"

	"github.com/Octanium91/home-bot-go/internal/domain"
)

// The records of the grid around its events (domain.GridTrace), for an
// inverter that has them on (Inverter.GridTrace): between the regular reads
// the poller reads the inverter lightly (domain.FastReader) every couple of
// seconds into a ring of the last minutes; a grid event takes the ring as
// the "before" part of a record and the samples of the next minutes as the
// "after" part. A light read that fails backs off and, failing again and
// again, stops until the poller restarts (EventGridTracePaused): the logger
// is the weak link, and the regular reads must not suffer. A failed light
// read never counts towards the inverter being offline.
//
// The times come from MonitorConfig.Trace*: two minutes before an event,
// three after it (the inverter takes a returned grid a minute or more after
// it comes), a light read every two seconds at most.
const (
	// fastTimeout bounds a light read, and fastNear skips one that would
	// come this close to a regular read.
	fastTimeout = 1500 * time.Millisecond
	fastNear    = 500 * time.Millisecond
	// fastPauseMax caps the wait after failed light reads (from
	// MonitorConfig.TracePause, doubling); fastFailLimit failures in a row
	// stop them.
	fastPauseMax  = 10 * time.Minute
	fastFailLimit = 5
	// traceSettle is how long the voltage must stay within the norm (minus
	// the hysteresis) to count as settled after the event.
	traceSettle = 30 * time.Second
)

// traceTriggers are the events a record is taken around; the inverter
// taking the grid again is one only when no record runs (it follows the
// others within their after part).
var traceTriggers = map[domain.EventType]bool{
	domain.EventGridLost: true, domain.EventGridRestored: true, domain.EventGridRelayOff: true,
}

// tracer is the records' part of a poller; only the run goroutine uses it.
type tracer struct {
	ring     []domain.TraceSample
	active   []*activeTrace
	lastFull *domain.TraceSample
	// fails counts the light reads failed in a row, pausedUntil holds the
	// next one back, off stops them (the driver has none, or they failed
	// fastFailLimit times); rtt is how long the last one took.
	fails       int
	pausedUntil time.Time
	off         bool
	rtt         time.Duration
}

// activeTrace is a record whose after part is still coming.
type activeTrace struct {
	tr    *domain.GridTrace
	until time.Time
}

// tracing reports whether the poller keeps records.
func (p *poller) tracing() bool {
	return p.inv.GridTrace && p.m.repos.GridTraces != nil
}

// traceSampleOf takes the values of a record from a sample.
func traceSampleOf(t *domain.Telemetry, full bool) domain.TraceSample {
	s := domain.TraceSample{
		At: t.TakenAt, V: round1(t.GridVoltage), Relay: -1,
		GridW: t.GridPowerW, LoadW: t.LoadPowerW, BattW: t.BatteryPowerW, SOC: t.BatterySOC, Full: full,
	}
	if !t.GridPresent && t.GridVoltage <= relayVoltage {
		s.V = 0
	}
	if on, known := t.Relay(); known {
		s.Relay = 0
		if on {
			s.Relay = 1
		}
	}
	if full {
		s.Hz = math.Round(t.GridFrequencyHz*100) / 100
		s.Status, s.Fault = t.StatusCode, t.FaultCode
	}
	return s
}

// fastDelay is the wait before the next light read: fastEvery, longer for
// a logger slow to answer.
func (p *poller) fastDelay() time.Duration {
	return max(p.cfg.TraceEvery, 4*p.tr.rtt)
}

// fastTick takes one light read into the ring and reports whether the grid
// or the inverter's hold of it changed since the last regular read (the
// caller then takes a regular one at once, so the event comes within
// seconds).
func (p *poller) fastTick(ctx context.Context) bool {
	now := time.Now()
	if p.tr.off || p.drv == nil || now.Before(p.tr.pausedUntil) || p.nextFullAt.Sub(now) < min(fastNear, p.cfg.PollInterval/4) {
		return false
	}
	p.mu.Lock()
	ready := p.state.Initialized && p.state.ConsecutiveErrors == 0
	p.mu.Unlock()
	if !ready {
		return false
	}
	fr, ok := p.drv.(domain.FastReader)
	if !ok {
		// The records go on from the regular reads.
		p.tr.off = true
		return false
	}
	rctx, cancel := context.WithTimeout(ctx, fastTimeout)
	t, err := fr.ReadFast(rctx)
	cancel()
	if ctx.Err() != nil {
		return false
	}
	if err == nil && t == nil {
		err = errors.New("no sample")
	}
	if err != nil {
		// A failed exchange leaves the connection unusable: the next
		// regular read dials afresh.
		p.closeDriver()
		p.fastFailed(ctx, err, now)
		return false
	}
	p.tr.fails, p.tr.rtt = 0, time.Since(now)
	if t.TakenAt.IsZero() {
		t.TakenAt = time.Now()
	}
	s := traceSampleOf(t, false)
	if f := p.tr.lastFull; f != nil {
		s.Hz, s.Status, s.Fault = f.Hz, f.Status, f.Fault
	}
	p.mu.Lock()
	if t.GridPresent && t.GridVoltage > 0 {
		v := t.GridVoltage
		if p.state.MinuteVoltageMin == 0 || v < p.state.MinuteVoltageMin {
			p.state.MinuteVoltageMin = v
		}
		p.state.MinuteVoltageMax = max(p.state.MinuteVoltageMax, v)
	}
	on, known := t.Relay()
	changed := t.GridPresent != p.state.GridPresent || (known && p.state.RelayKnown && on != p.state.RelayOn)
	p.mu.Unlock()
	p.pushSample(ctx, s)
	return changed
}

// fastFailed backs the light reads off after a failure and stops them after
// fastFailLimit in a row, journaling it.
func (p *poller) fastFailed(ctx context.Context, err error, now time.Time) {
	p.tr.fails++
	if p.tr.fails < fastFailLimit {
		p.tr.pausedUntil = now.Add(min(p.cfg.TracePause<<(p.tr.fails-1), fastPauseMax))
		p.logger.Debug("monitor: light read failed, waiting", "fails", p.tr.fails, "until", p.tr.pausedUntil, "err", err)
		return
	}
	p.tr.off = true
	p.mu.Lock()
	p.state.TracePaused = true
	p.mu.Unlock()
	ev := domain.InverterEvent{InverterID: p.inv.ID, Type: domain.EventGridTracePaused, OccurredAt: now,
		Details: map[string]any{detailError: err.Error(), "fails": p.tr.fails}}
	if cerr := p.m.repos.InverterEvents.Create(ctx, &ev); cerr != nil {
		p.logger.Warn("monitor: store event", "event", ev.Type, "err", cerr)
	}
	p.logger.Warn("monitor: light reads stopped, the records go on from the regular reads", "fails", p.tr.fails, "err", err)
}

// pushSample adds a sample to the ring and to the records that run, and
// completes those whose after part is in.
func (p *poller) pushSample(ctx context.Context, s domain.TraceSample) {
	ring := appendSample(p.tr.ring, s)
	keep := s.At.Add(-p.cfg.TraceBefore - p.cfg.TraceEvery)
	i := 0
	for i < len(ring) && ring[i].At.Before(keep) {
		i++
	}
	p.tr.ring = append(ring[:0:0], ring[i:]...)
	active := p.tr.active[:0]
	for _, a := range p.tr.active {
		a.tr.Samples = appendSample(a.tr.Samples, s)
		if !s.At.Before(a.until) {
			p.finishTrace(ctx, a)
			continue
		}
		active = append(active, a)
	}
	p.tr.active = active
}

// appendSample keeps samples in time order: one no later than the last
// (a clock of coarse resolution) takes its place when it comes from a
// regular read and is dropped otherwise.
func appendSample(list []domain.TraceSample, s domain.TraceSample) []domain.TraceSample {
	if n := len(list); n > 0 && !s.At.After(list[n-1].At) {
		if s.Full {
			s.At = list[n-1].At
			list[n-1] = s
		}
		return list
	}
	return append(list, s)
}

// startTraces takes a record around each trigger among the stored events.
func (p *poller) startTraces(ctx context.Context, events []domain.InverterEvent) {
	for i := range events {
		ev := &events[i]
		if !traceTriggers[ev.Type] && (ev.Type != domain.EventGridRelayOn || len(p.tr.active) > 0) {
			continue
		}
		tr := &domain.GridTrace{InverterID: p.inv.ID, Kind: ev.Type, At: ev.OccurredAt}
		if ev.ID > 0 {
			id := ev.ID
			tr.EventID = &id
		}
		from := ev.OccurredAt.Add(-p.cfg.TraceBefore)
		for _, s := range p.tr.ring {
			if !s.At.Before(from) {
				tr.Samples = append(tr.Samples, s)
			}
		}
		if err := p.m.repos.GridTraces.Create(ctx, tr); err != nil {
			p.logger.Warn("monitor: store a grid record", "event", ev.Type, "err", err)
			continue
		}
		p.tr.active = append(p.tr.active, &activeTrace{tr: tr, until: ev.OccurredAt.Add(p.cfg.TraceAfter)})
	}
}

// finishTrace stores the complete record and journals its summary
// (EventGridTrace), which the assistant reads.
func (p *poller) finishTrace(ctx context.Context, a *activeTrace) {
	if err := p.m.repos.GridTraces.Finish(ctx, a.tr); err != nil {
		p.logger.Warn("monitor: complete a grid record", "trace", a.tr.ID, "err", err)
		return
	}
	sum := SummarizeTrace(a.tr, p.cfg)
	ev := domain.InverterEvent{InverterID: p.inv.ID, Type: domain.EventGridTrace, OccurredAt: a.tr.At,
		Details: sum.Details(a.tr)}
	if err := p.m.repos.InverterEvents.Create(ctx, &ev); err != nil {
		p.logger.Warn("monitor: store event", "event", ev.Type, "err", err)
	}
	p.logger.Info("monitor: grid record complete", "trace", a.tr.ID, "kind", a.tr.Kind, "samples", len(a.tr.Samples))
}

// TraceSummary is what a record shows at a glance; the seconds count from
// its event (negative before it). A nil pointer is something the record
// did not see.
type TraceSummary struct {
	// The voltage before the event: lowest, mean and highest of the
	// samples with the grid, and the last of them.
	BeforeMin, BeforeAvg, BeforeMax *float64
	LastBefore                      *float64
	LastBeforeS                     int
	// RelayOffV is the voltage at which the inverter let go of the grid
	// (with the voltage there), RelayOffS when.
	RelayOffV *float64
	RelayOffS int
	// FirstAfterV is the first voltage with the grid from the event on
	// (the event's own for a return), FirstAfterS when.
	FirstAfterV *float64
	FirstAfterS int
	// SettledS is when the voltage came into the norm (minus the
	// hysteresis) to stay there traceSettle or to the end of the record.
	SettledS *int
	// RelayOnS is when the inverter took the grid again after the event.
	RelayOnS *int
	// AfterMin and AfterMax are the extremes with the grid after the event.
	AfterMin, AfterMax *float64
	// Fault is the last fault code seen, Status a running status other
	// than normal (2), 0 when none.
	Fault, Status int
	// Samples and Gap: how many samples the record has and the longest
	// time between two of them, s.
	Samples int
	Gap     int
}

// SummarizeTrace reads a record (samples in time order).
func SummarizeTrace(tr *domain.GridTrace, cfg domain.MonitorConfig) TraceSummary {
	cfg = cfg.WithDefaults()
	sum := TraceSummary{Samples: len(tr.Samples)}
	secs := func(t time.Time) int { return int(math.Round(t.Sub(tr.At).Seconds())) }
	var bSum float64
	bN := 0
	lo, hi := cfg.VoltageLow+cfg.VoltageHysteresis, cfg.VoltageHigh-cfg.VoltageHysteresis
	var calmFrom *time.Time
	prevRelay := -1
	for i, s := range tr.Samples {
		if i > 0 {
			sum.Gap = max(sum.Gap, int(math.Round(s.At.Sub(tr.Samples[i-1].At).Seconds())))
		}
		if s.Fault != 0 {
			sum.Fault = s.Fault
		}
		if s.Full && s.Status != 0 && s.Status != 2 {
			sum.Status = s.Status
		}
		v := s.V
		before := s.At.Before(tr.At)
		if s.Relay == 0 && prevRelay == 1 && v > relayVoltage && sum.RelayOffV == nil {
			sum.RelayOffV, sum.RelayOffS = ptr(v), secs(s.At)
		}
		if !before && s.Relay == 1 && prevRelay == 0 && sum.RelayOnS == nil {
			sum.RelayOnS = ptr(secs(s.At))
		}
		if s.Relay >= 0 {
			prevRelay = s.Relay
		}
		if v <= 0 {
			calmFrom = nil
			continue
		}
		if before {
			bSum += v
			bN++
			sum.BeforeMin = minF(sum.BeforeMin, v)
			sum.BeforeMax = maxF(sum.BeforeMax, v)
			sum.LastBefore, sum.LastBeforeS = ptr(v), secs(s.At)
			continue
		}
		if sum.FirstAfterV == nil {
			sum.FirstAfterV, sum.FirstAfterS = ptr(v), secs(s.At)
		}
		sum.AfterMin = minF(sum.AfterMin, v)
		sum.AfterMax = maxF(sum.AfterMax, v)
		switch {
		case v < lo || v > hi:
			calmFrom = nil
		case calmFrom == nil:
			at := s.At
			calmFrom = &at
		}
		if calmFrom != nil && sum.SettledS == nil && s.At.Sub(*calmFrom) >= traceSettle {
			sum.SettledS = ptr(secs(*calmFrom))
		}
	}
	if calmFrom != nil && sum.SettledS == nil && tr.Done {
		// Calm to the end of the record.
		sum.SettledS = ptr(secs(*calmFrom))
	}
	if bN > 0 {
		sum.BeforeAvg = ptr(math.Round(bSum/float64(bN)*10) / 10)
	}
	return sum
}

// Details renders the summary for the journal (EventGridTrace).
func (s TraceSummary) Details(tr *domain.GridTrace) map[string]any {
	d := map[string]any{"trace_id": tr.ID, "of": string(tr.Kind), "samples": s.Samples, "longest_gap_s": s.Gap}
	put := func(k string, v *float64) {
		if v != nil {
			d[k] = *v
		}
	}
	put("before_min_v", s.BeforeMin)
	put("before_avg_v", s.BeforeAvg)
	put("before_max_v", s.BeforeMax)
	if s.LastBefore != nil {
		d["last_before_v"], d["last_before_s"] = *s.LastBefore, s.LastBeforeS
	}
	if s.RelayOffV != nil {
		d["relay_off_v"], d["relay_off_s"] = *s.RelayOffV, s.RelayOffS
	}
	if s.FirstAfterV != nil {
		d["first_after_v"], d["first_after_s"] = *s.FirstAfterV, s.FirstAfterS
	}
	if s.SettledS != nil {
		d["settled_s"] = *s.SettledS
	}
	if s.RelayOnS != nil {
		d["relay_on_s"] = *s.RelayOnS
	}
	put("after_min_v", s.AfterMin)
	put("after_max_v", s.AfterMax)
	if s.Fault != 0 {
		d["fault"] = s.Fault
	}
	if s.Status != 0 {
		d["status"] = s.Status
	}
	return d
}

func ptr[T any](v T) *T { return &v }

func minF(p *float64, v float64) *float64 {
	if p == nil || v < *p {
		return &v
	}
	return p
}

func maxF(p *float64, v float64) *float64 {
	if p == nil || v > *p {
		return &v
	}
	return p
}
