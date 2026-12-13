package monitor

import (
	"slices"
	"testing"
	"time"

	"github.com/Octanium91/home-bot-go/internal/domain"
)

// live leaves the time of a scripted sample to the poller (now).
func live(t *domain.Telemetry) { t.TakenAt = time.Time{} }

// relay sets the inverter's grid-connected register.
func relay(on bool) func(*domain.Telemetry) {
	return func(t *domain.Telemetry) {
		v := 0.0
		if on {
			v = 1
		}
		if t.Raw == nil {
			t.Raw = map[string]float64{}
		}
		t.Raw[domain.RawGridConnected] = v
	}
}

func traceConfig() domain.MonitorConfig {
	cfg := fastConfig()
	cfg.PollInterval = 80 * time.Millisecond
	cfg.TraceEvery = 5 * time.Millisecond
	cfg.TraceBefore = 150 * time.Millisecond
	cfg.TraceAfter = 150 * time.Millisecond
	cfg.TracePause = time.Millisecond
	return cfg
}

func TestEvaluate_Relay(t *testing.T) {
	inv := testInverter()
	cfg := domain.MonitorConfig{}
	at := base
	// Only the grid's own events count here (a sag also opens a voltage
	// episode).
	grid := func(evs []domain.InverterEvent) []domain.InverterEvent {
		var out []domain.InverterEvent
		for _, e := range evs {
			switch e.Type {
			case domain.EventGridRelayOff, domain.EventGridRelayOn, domain.EventGridLost, domain.EventGridRestored:
				out = append(out, e)
			}
		}
		return out
	}
	step := func(st *domain.InverterState, mods ...func(*domain.Telemetry)) (*domain.InverterState, []domain.EventType) {
		at = at.Add(10 * time.Second)
		next, evs := Evaluate(st, inv, sample(mods...), at, cfg)
		return next, eventTypesOf(grid(evs))
	}
	st, evs := step(nil, volt(230), relay(true))
	if len(evs) != 0 || !st.RelayKnown || !st.RelayOn {
		t.Fatalf("first = %v %+v", evs, st)
	}
	// A sag: the inverter lets go with the voltage there; the grid stays.
	freq := func(t *domain.Telemetry) { t.GridFrequencyHz = 49.87 }
	st, evs = step(st, volt(186.4), relay(false), freq)
	if !slices.Equal(evs, []domain.EventType{domain.EventGridRelayOff}) || !st.GridPresent || st.RelayOffAt == nil {
		t.Fatalf("let go = %v grid %v", evs, st.GridPresent)
	}
	st, evs = step(st, volt(205), relay(false))
	if len(evs) != 0 {
		t.Fatalf("still off = %v", evs)
	}
	next, list := Evaluate(st, inv, sample(volt(226), relay(true)), at.Add(40*time.Second), cfg)
	list = grid(list)
	if len(list) != 1 || list[0].Type != domain.EventGridRelayOn || list[0].Details[detailOffS] != 50 {
		t.Fatalf("taken again = %+v", list)
	}
	st, at = next, at.Add(40*time.Second)
	// An outage: the voltage goes with the hold, no event of the relay; the
	// return tells how long after the grid came back the inverter took it.
	st, evs = step(st, gridOff, volt(0), relay(false))
	if !slices.Equal(evs, []domain.EventType{domain.EventGridLost}) {
		t.Fatalf("outage = %v", evs)
	}
	st, evs = step(st, volt(231), relay(false))
	if !slices.Equal(evs, []domain.EventType{domain.EventGridRestored}) {
		t.Fatalf("return = %v", evs)
	}
	next, list = Evaluate(st, inv, sample(volt(229), relay(true)), at.Add(70*time.Second), cfg)
	list = grid(list)
	if len(list) != 1 || list[0].Type != domain.EventGridRelayOn || list[0].Details[detailBackS] != 70 {
		t.Fatalf("taken after the return = %+v", list)
	}
	// An inverter that does not tell is left alone.
	if _, evs = step(next, volt(229)); len(evs) != 0 {
		t.Fatalf("no register = %v", evs)
	}
}

func TestRelayAlertTexts(t *testing.T) {
	tr := newTestTranslator(t)
	inv := testInverter()
	off := &domain.InverterEvent{Type: domain.EventGridRelayOff, Details: map[string]any{detailVoltage: 186.4, detailHz: 49.87}}
	on := &domain.InverterEvent{Type: domain.EventGridRelayOn, Details: map[string]any{detailVoltage: 229.0, detailBackS: 75}}
	if got := alertText(tr, domain.LangRU, inv, nil, off); got != "🔌 Инвертор отключился от сети при 186 В, 49.87 Гц: дом питается от батареи, хотя сеть есть · Garage" {
		t.Errorf("off = %q", got)
	}
	if got := alertText(tr, domain.LangEN, inv, nil, on); got != "🔌 The inverter took the grid again, 229 V, 1 min 15 s after the grid came back · Garage" {
		t.Errorf("on = %q", got)
	}
}

func TestSummarizeTrace(t *testing.T) {
	at := base
	s := func(sec int, v float64, r int) domain.TraceSample {
		return domain.TraceSample{At: at.Add(time.Duration(sec) * time.Second), V: v, Relay: r}
	}
	tr := &domain.GridTrace{Kind: domain.EventGridLost, At: at, Done: true, Samples: []domain.TraceSample{
		s(-120, 224, 1), s(-60, 210, 1), s(-6, 196, 1), s(-4, 188, 0), s(-2, 150, 0),
		s(0, 0, 0), s(10, 0, 0),
		s(60, 199, 0), s(62, 214, 0), s(64, 226, 0), s(70, 228, 0), s(80, 229, 1), s(100, 230, 1), s(130, 231, 1),
	}}
	tr.Samples[3].Fault, tr.Samples[3].Full, tr.Samples[3].Status = 34, true, 4
	sum := SummarizeTrace(tr, domain.MonitorConfig{})
	f := func(p *float64) float64 {
		if p == nil {
			return -1
		}
		return *p
	}
	if f(sum.BeforeMin) != 150 || f(sum.BeforeMax) != 224 || f(sum.BeforeAvg) != 193.6 || f(sum.LastBefore) != 150 || sum.LastBeforeS != -2 {
		t.Errorf("before = %v..%v avg %v last %v at %d", f(sum.BeforeMin), f(sum.BeforeMax), f(sum.BeforeAvg), f(sum.LastBefore), sum.LastBeforeS)
	}
	if f(sum.RelayOffV) != 188 || sum.RelayOffS != -4 {
		t.Errorf("let go at %v V, %d s", f(sum.RelayOffV), sum.RelayOffS)
	}
	if f(sum.FirstAfterV) != 199 || sum.FirstAfterS != 60 || f(sum.AfterMin) != 199 || f(sum.AfterMax) != 231 {
		t.Errorf("after = first %v at %d, %v..%v", f(sum.FirstAfterV), sum.FirstAfterS, f(sum.AfterMin), f(sum.AfterMax))
	}
	if sum.SettledS == nil || *sum.SettledS != 62 || sum.RelayOnS == nil || *sum.RelayOnS != 80 {
		t.Errorf("settled %v, taken %v", sum.SettledS, sum.RelayOnS)
	}
	if sum.Fault != 34 || sum.Status != 4 || sum.Samples != 14 || sum.Gap != 60 {
		t.Errorf("fault %d status %d samples %d gap %d", sum.Fault, sum.Status, sum.Samples, sum.Gap)
	}
	d := sum.Details(tr)
	if d["relay_off_v"] != 188.0 || d["settled_s"] != 62 || d["of"] != "grid_lost" {
		t.Errorf("details = %v", d)
	}
}

func TestMonitor_GridTrace(t *testing.T) {
	h := newHarness(t, traceConfig())
	traces := &fakeTraces{}
	h.repos.GridTraces = traces
	h.addUser(7, 4242, domain.LangUK)
	drv := &fakeDriver{}
	drv.script(readResult{t: sample(live, volt(230), relay(true))})
	drv.scriptFast(readResult{t: sample(live, volt(229), relay(true))})
	inv := testInverter()
	inv.GridTrace = true
	h.addInverter(inv, drv)
	h.run(t)

	// The ring fills from the light reads.
	waitFor(t, waitTimeout, "light reads", func() bool { return drv.fastCount() >= 30 })
	// The grid goes: the light read sees it first and a regular read
	// follows at once.
	drv.reset(readResult{t: sample(live, gridOff, volt(0), relay(false))})
	drv.mu.Lock()
	drv.fast, drv.fastLast = nil, readResult{t: sample(live, gridOff, volt(0), relay(false))}
	drv.mu.Unlock()

	waitFor(t, waitTimeout, "the record complete", func() bool {
		return countType(h.events.list(), domain.EventGridTrace) == 1
	})
	list := traces.all()
	if len(list) != 1 || !list[0].Done || list[0].Kind != domain.EventGridLost || list[0].EventID == nil {
		t.Fatalf("records = %+v", list)
	}
	var before, after, light int
	for _, s := range list[0].Samples {
		if s.At.Before(list[0].At) {
			before++
		} else {
			after++
		}
		if !s.Full {
			light++
		}
	}
	if before < 5 || after < 5 || light < 10 {
		t.Errorf("samples before %d, after %d, light %d of %d", before, after, light, len(list[0].Samples))
	}
	for i := 1; i < len(list[0].Samples); i++ {
		if !list[0].Samples[i].At.After(list[0].Samples[i-1].At) {
			t.Fatalf("samples out of order at %d", i)
		}
	}
	var trace domain.InverterEvent
	for _, ev := range h.events.list() {
		if ev.Type == domain.EventGridTrace {
			trace = ev
		}
	}
	if trace.Details["trace_id"] != list[0].ID || trace.Details["last_before_v"] == nil || trace.Notified {
		t.Errorf("journal = %+v", trace)
	}
}

func TestMonitor_GridTraceLightReadsFail(t *testing.T) {
	h := newHarness(t, traceConfig())
	h.repos.GridTraces = &fakeTraces{}
	h.addUser(7, 4242, domain.LangUK)
	drv := &fakeDriver{}
	drv.script(readResult{t: sample(live, volt(230), relay(true))})
	drv.scriptFast(readResult{err: domain.ErrDeviceUnreachable})
	inv := testInverter()
	inv.GridTrace = true
	h.addInverter(inv, drv)
	h.run(t)

	waitFor(t, waitTimeout, "the light reads stopped", func() bool {
		return countType(h.events.list(), domain.EventGridTracePaused) == 1
	})
	n := drv.fastCount()
	time.Sleep(200 * time.Millisecond)
	if drv.fastCount() != n || n != fastFailLimit {
		t.Errorf("light reads %d then %d, want %d", n, drv.fastCount(), fastFailLimit)
	}
	st, ok := h.mon.State(inv.ID)
	if !ok || !st.Online || !st.TracePaused || st.ConsecutiveErrors != 0 {
		t.Errorf("state = %+v", st)
	}
	if c := countType(h.events.list(), domain.EventOffline); c != 0 {
		t.Errorf("offline events = %d", c)
	}
}

func TestMonitor_NoTraceByDefault(t *testing.T) {
	h := newHarness(t, traceConfig())
	h.repos.GridTraces = &fakeTraces{}
	drv := &fakeDriver{}
	drv.script(readResult{t: sample(live, volt(230), relay(true))})
	drv.scriptFast(readResult{t: sample(live, volt(229), relay(true))})
	h.addInverter(testInverter(), drv)
	h.run(t)
	waitFor(t, waitTimeout, "regular reads", func() bool { return h.states.historyLen(1) >= 3 })
	if n := drv.fastCount(); n != 0 {
		t.Errorf("light reads without the records = %d", n)
	}
}
