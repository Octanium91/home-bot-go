package monitor

import (
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"reflect"
	"testing"
	"time"

	"github.com/Octanium91/home-bot-go/internal/domain"
)

// base is the fake clock origin; scenario steps are offsets from it.
var base = time.Date(2026, 9, 30, 12, 0, 0, 0, time.UTC)

func testLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

func testInverter() *domain.Inverter {
	return &domain.Inverter{
		ID:            1,
		UserID:        7,
		Name:          "Garage",
		Host:          "192.168.1.50",
		Port:          502,
		Protocol:      domain.ProtocolModbusTCP,
		RatedPowerW:   6000,
		BatteryLowPct: 30,
		OverheatTempC: 65,
		Enabled:       true,
	}
}

// sample returns a healthy baseline telemetry with the given modifiers applied.
func sample(mods ...func(*domain.Telemetry)) *domain.Telemetry {
	t := &domain.Telemetry{TakenAt: base, GridPresent: true, BatterySOC: 80, LoadPowerW: 800, TempC: 40}
	for _, m := range mods {
		m(t)
	}
	return t
}

func gridOff(t *domain.Telemetry)           { t.GridPresent = false }
func battery(w int) func(*domain.Telemetry) { return func(t *domain.Telemetry) { t.BatteryPowerW = w } }
func soc(n int) func(*domain.Telemetry)     { return func(t *domain.Telemetry) { t.BatterySOC = n } }
func pv(w int) func(*domain.Telemetry)      { return func(t *domain.Telemetry) { t.PVPowerW = w } }
func temp(c float64) func(*domain.Telemetry) {
	return func(t *domain.Telemetry) { t.TempC = c }
}
func gen(w int) func(*domain.Telemetry)   { return func(t *domain.Telemetry) { t.GenPowerW = w } }
func load(w int) func(*domain.Telemetry)  { return func(t *domain.Telemetry) { t.LoadPowerW = w } }
func out(w int) func(*domain.Telemetry)   { return func(t *domain.Telemetry) { t.InverterPowerW = w } }
func rated(w int) func(*domain.Telemetry) { return func(t *domain.Telemetry) { t.RatedPowerW = w } }
func grid(w int) func(*domain.Telemetry)  { return func(t *domain.Telemetry) { t.GridPowerW = w } }

// decodedOut mimics a driver that actually read the inverter output
// register: the value lands in InverterPowerW and, like every decoded field,
// in Raw. out() by contrast leaves Raw empty, i.e. "register absent".
func decodedOut(w int) func(*domain.Telemetry) {
	return func(t *domain.Telemetry) {
		t.InverterPowerW = w
		if t.Raw == nil {
			t.Raw = map[string]float64{}
		}
		t.Raw[rawInverterPowerKey] = float64(w)
	}
}

// step is one tick of a scenario: a sample (or a read error) at an offset
// from base, the events it must produce and an optional state assertion.
type step struct {
	name  string
	at    time.Duration
	t     *domain.Telemetry
	err   error
	want  []domain.EventType
	check func(t *testing.T, st *domain.InverterState, evs []domain.InverterEvent)
}

// runScenario drives Evaluate / EvaluateFailure through steps with a fake
// clock, verifying the produced event types, that prev is never mutated and
// that every event carries the inverter id and timestamp.
func runScenario(t *testing.T, inv *domain.Inverter, cfg domain.MonitorConfig, start *domain.InverterState, steps []step) *domain.InverterState {
	t.Helper()
	cfg = cfg.WithDefaults()
	st := start
	for _, s := range steps {
		now := base.Add(s.at)
		prev := st
		var before *domain.InverterState
		if prev != nil {
			before = cloneState(prev, inv.ID)
		}
		var evs []domain.InverterEvent
		if s.err != nil {
			st, evs = EvaluateFailure(prev, inv, s.err, now, cfg)
		} else {
			st, evs = Evaluate(prev, inv, s.t, now, cfg)
		}
		got := eventTypes(evs)
		want := s.want
		if len(got) != len(want) || (len(got) > 0 && !reflect.DeepEqual(got, want)) {
			t.Errorf("step %q (at %v): events = %v, want %v", s.name, s.at, got, want)
		}
		if prev != nil && !reflect.DeepEqual(prev, before) {
			t.Errorf("step %q: Evaluate mutated prev state", s.name)
		}
		if st == prev {
			t.Errorf("step %q: Evaluate returned the same pointer as prev", s.name)
		}
		for _, ev := range evs {
			if ev.InverterID != inv.ID {
				t.Errorf("step %q: event %s InverterID = %d, want %d", s.name, ev.Type, ev.InverterID, inv.ID)
			}
			if !ev.OccurredAt.Equal(now) {
				t.Errorf("step %q: event %s OccurredAt = %v, want %v", s.name, ev.Type, ev.OccurredAt, now)
			}
		}
		if !st.UpdatedAt.Equal(now) {
			t.Errorf("step %q: UpdatedAt = %v, want %v", s.name, st.UpdatedAt, now)
		}
		if s.check != nil {
			s.check(t, st, evs)
		}
	}
	return st
}

func detail(t *testing.T, evs []domain.InverterEvent, typ domain.EventType, key string) any {
	t.Helper()
	for _, ev := range evs {
		if ev.Type == typ {
			v, ok := ev.Details[key]
			if !ok {
				t.Errorf("event %s has no detail %q (details: %v)", typ, key, ev.Details)
			}
			return v
		}
	}
	t.Errorf("event %s not found in %v", typ, eventTypes(evs))
	return nil
}

func TestEvaluate_FirstSampleSuppressesEdgesButSetsLevels(t *testing.T) {
	runScenario(t, testInverter(), domain.MonitorConfig{}, nil, []step{{
		name: "first sample with every condition active",
		t:    sample(gridOff, battery(-800), pv(2000), gen(500), soc(20)),
		want: nil,
		check: func(t *testing.T, st *domain.InverterState, _ []domain.InverterEvent) {
			if !st.Initialized || !st.Online {
				t.Errorf("Initialized/Online = %v/%v, want true/true", st.Initialized, st.Online)
			}
			if st.GridPresent || !st.OnBattery || !st.BatteryLow || !st.PVProducing || !st.GeneratorRunning {
				t.Errorf("level states not updated on first sample: %+v", st)
			}
			if st.Cycle != domain.CycleDischarged {
				t.Errorf("Cycle = %q after a discharging first sample", st.Cycle)
			}
			if st.LastSeenAt == nil || !st.LastSeenAt.Equal(base) {
				t.Errorf("LastSeenAt = %v, want %v", st.LastSeenAt, base)
			}
			if st.Last == nil || st.Last.BatterySOC != 20 {
				t.Errorf("Last sample not stored: %+v", st.Last)
			}
			if st.InverterID != 1 {
				t.Errorf("InverterID = %d, want 1", st.InverterID)
			}
		},
	}})
}

func TestEvaluate_GridLossAndRestore(t *testing.T) {
	runScenario(t, testInverter(), domain.MonitorConfig{}, nil, []step{
		{name: "init", t: sample()},
		{
			name: "grid drops, battery discharges",
			at:   10 * time.Second,
			t:    sample(gridOff, battery(-800)),
			want: []domain.EventType{domain.EventGridLost, domain.EventOnBattery},
			check: func(t *testing.T, st *domain.InverterState, evs []domain.InverterEvent) {
				if got := detail(t, evs, domain.EventGridLost, detailSOC); got != 80 {
					t.Errorf("grid_lost soc = %v, want 80", got)
				}
				if got := detail(t, evs, domain.EventGridLost, detailLoadW); got != 800 {
					t.Errorf("grid_lost load_w = %v, want 800", got)
				}
				if got := detail(t, evs, domain.EventOnBattery, detailPowerW); got != 800 {
					t.Errorf("on_battery power_w = %v, want 800 (positive discharge watts)", got)
				}
			},
		},
		{name: "still off", at: 20 * time.Second, t: sample(gridOff, battery(-800))},
		{
			name: "grid back, charging",
			at:   30 * time.Second,
			t:    sample(battery(300)),
			want: []domain.EventType{domain.EventGridRestored, domain.EventChargingStarted},
			check: func(t *testing.T, st *domain.InverterState, _ []domain.InverterEvent) {
				if !st.GridPresent || st.OnBattery || !st.Charging {
					t.Errorf("state after restore = %+v", st)
				}
			},
		},
		{name: "steady", at: 40 * time.Second, t: sample(battery(300))},
		{
			name: "grid off but battery idle: no on_battery",
			at:   50 * time.Second,
			t:    sample(gridOff, battery(-20)),
			want: []domain.EventType{domain.EventGridLost},
		},
		{
			name: "discharge starts while grid still off",
			at:   60 * time.Second,
			t:    sample(gridOff, battery(-600)),
			want: []domain.EventType{domain.EventOnBattery},
		},
	})
}

// The sample of the switch-over reads no load: the outage tells the load
// of the home before it, and so does the battery taking over next.
func TestEvaluate_GridLostKeepsTheLoadOfTheHome(t *testing.T) {
	runScenario(t, testInverter(), domain.MonitorConfig{}, nil, []step{
		{name: "init", at: 0, t: sample(load(430))},
		{name: "steady", at: 10 * time.Second, t: sample(load(450))},
		{
			name: "switch-over reads 0 W",
			at:   20 * time.Second,
			t:    sample(gridOff, load(0), battery(-20)),
			want: []domain.EventType{domain.EventGridLost},
			check: func(t *testing.T, _ *domain.InverterState, evs []domain.InverterEvent) {
				if got := detail(t, evs, domain.EventGridLost, detailLoadW); got != 450 {
					t.Errorf("grid_lost load = %v, want the 450 W before", got)
				}
			},
		},
		{
			name: "battery takes over with a real load",
			at:   30 * time.Second,
			t:    sample(gridOff, load(520), battery(-600)),
			want: []domain.EventType{domain.EventOnBattery},
			check: func(t *testing.T, _ *domain.InverterState, evs []domain.InverterEvent) {
				if got := detail(t, evs, domain.EventOnBattery, detailLoadW); got != 520 {
					t.Errorf("on_battery load = %v, want 520", got)
				}
			},
		},
	})
}

func TestEvaluate_BatteryLowHysteresis(t *testing.T) {
	cfg := domain.MonitorConfig{BatteryLowHysteresisPct: 5}
	runScenario(t, testInverter(), cfg, nil, []step{
		{name: "init", t: sample(soc(35))},
		{
			name: "drops below 30",
			at:   time.Minute,
			t:    sample(soc(29)),
			want: []domain.EventType{domain.EventBatteryLow},
			check: func(t *testing.T, _ *domain.InverterState, evs []domain.InverterEvent) {
				if got := detail(t, evs, domain.EventBatteryLow, detailThreshold); got != 30 {
					t.Errorf("threshold = %v, want 30", got)
				}
			},
		},
		{
			name: "33% is inside the hysteresis band: still low, no repeat",
			at:   2 * time.Minute,
			t:    sample(soc(33)),
			check: func(t *testing.T, st *domain.InverterState, _ []domain.InverterEvent) {
				if !st.BatteryLow {
					t.Error("BatteryLow cleared inside hysteresis band")
				}
			},
		},
		{
			name: "35% re-arms",
			at:   3 * time.Minute,
			t:    sample(soc(35)),
			check: func(t *testing.T, st *domain.InverterState, _ []domain.InverterEvent) {
				if st.BatteryLow {
					t.Error("BatteryLow not cleared at threshold + hysteresis")
				}
			},
		},
		{name: "low again fires again", at: 4 * time.Minute, t: sample(soc(29)), want: []domain.EventType{domain.EventBatteryLow}},
	})

	// A zero threshold disables the rule entirely.
	inv := testInverter()
	inv.BatteryLowPct = 0
	runScenario(t, inv, cfg, nil, []step{
		{name: "init", t: sample(soc(50))},
		{name: "empty battery, rule disabled", at: time.Minute, t: sample(soc(1))},
	})
}

func TestEvaluate_Generator(t *testing.T) {
	runScenario(t, testInverter(), domain.MonitorConfig{}, nil, []step{
		{name: "init", t: sample()},
		{
			name: "generator on",
			at:   time.Minute,
			t:    sample(gen(500)),
			want: []domain.EventType{domain.EventGeneratorStarted},
			check: func(t *testing.T, _ *domain.InverterState, evs []domain.InverterEvent) {
				if got := detail(t, evs, domain.EventGeneratorStarted, detailPowerW); got != 500 {
					t.Errorf("generator power_w = %v, want 500", got)
				}
			},
		},
		{name: "steady", at: 2 * time.Minute, t: sample(gen(500))},
		{name: "generator noise below 100 W does not count", at: 3 * time.Minute, t: sample(gen(50))},
		{name: "on again", at: 4 * time.Minute, t: sample(gen(500)), want: []domain.EventType{domain.EventGeneratorStarted}},
	})
}

// cycle checks the step of the battery cycle a scenario step leaves.
func cycle(want domain.BatteryCycle) func(*testing.T, *domain.InverterState, []domain.InverterEvent) {
	return func(t *testing.T, st *domain.InverterState, _ []domain.InverterEvent) {
		t.Helper()
		if st.Cycle != want {
			t.Errorf("cycle = %q, want %q", st.Cycle, want)
		}
	}
}

// TestEvaluate_BatteryCycle: the charging and the full battery are told
// within a cycle of discharge, charging and full only, not when the inverter
// tops its battery up (the figures of a Deye on 1 and 2 October 2026); the
// cycle survives a restart.
func TestEvaluate_BatteryCycle(t *testing.T) {
	inv := testInverter()
	st := runScenario(t, inv, domain.MonitorConfig{}, nil, []step{
		{name: "init: full, floating", t: sample(soc(100), battery(20))},
		{name: "the inverter tops the full battery up", at: time.Minute, t: sample(soc(100), battery(484)), check: cycle(domain.CycleIdle)},
		{name: "floating again", at: 9 * time.Minute, t: sample(soc(100), battery(24))},
		{name: "a top-up below 100% without a discharge", at: 10 * time.Minute, t: sample(soc(99), battery(300))},
		{name: "full again after it: no news", at: 11 * time.Minute, t: sample(soc(100), battery(25))},
		{
			name:  "grid lost, the house runs on the battery",
			at:    12 * time.Minute,
			t:     sample(gridOff, soc(100), battery(-975)),
			want:  []domain.EventType{domain.EventGridLost, domain.EventOnBattery},
			check: cycle(domain.CycleDischarged),
		},
		{name: "on the battery", at: 27 * time.Minute, t: sample(gridOff, soc(97), battery(-1000))},
		{
			name:  "grid back, the inverter waits before it takes it",
			at:    28 * time.Minute,
			t:     sample(soc(97), battery(-836)),
			want:  []domain.EventType{domain.EventGridRestored},
			check: cycle(domain.CycleDischarged),
		},
		{
			name: "charging after the discharge",
			at:   29 * time.Minute,
			t:    sample(soc(97), battery(1986)),
			want: []domain.EventType{domain.EventChargingStarted},
			check: func(t *testing.T, st *domain.InverterState, evs []domain.InverterEvent) {
				if got := detail(t, evs, domain.EventChargingStarted, detailSOC); got != 97 {
					t.Errorf("charging_started soc = %v, want 97", got)
				}
				cycle(domain.CycleCharging)(t, st, evs)
			},
		},
		{name: "the charge slows down", at: 40 * time.Minute, t: sample(soc(99), battery(30))},
		{name: "and picks up again: the same charge", at: 41 * time.Minute, t: sample(soc(99), battery(500))},
	})

	// The bot restarts in the middle of the charge.
	raw, err := json.Marshal(st)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	var restored domain.InverterState
	if err := json.Unmarshal(raw, &restored); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	runScenario(t, inv, domain.MonitorConfig{}, &restored, []step{
		{
			name:  "full at the end of the charge",
			at:    55 * time.Minute,
			t:     sample(soc(100), battery(26)),
			want:  []domain.EventType{domain.EventBatteryFull},
			check: cycle(domain.CycleIdle),
		},
		{name: "a top-up after the cycle", at: 9 * time.Hour, t: sample(soc(100), battery(490))},
		{name: "floating", at: 9*time.Hour + 8*time.Minute, t: sample(soc(100), battery(24))},
	})
}

// TestEvaluate_BatteryCycleOutages: an outage too short to move the SOC
// tells no charging; another outage during a charge starts a new one.
func TestEvaluate_BatteryCycleOutages(t *testing.T) {
	runScenario(t, testInverter(), domain.MonitorConfig{}, nil, []step{
		{name: "init", t: sample(soc(100), battery(20))},
		{
			name: "a short outage",
			at:   time.Minute,
			t:    sample(gridOff, soc(100), battery(-6472)),
			want: []domain.EventType{domain.EventGridLost, domain.EventOnBattery},
		},
		{
			name:  "grid back, the battery still reads full",
			at:    3 * time.Minute,
			t:     sample(soc(100), battery(1986)),
			want:  []domain.EventType{domain.EventGridRestored},
			check: cycle(domain.CycleIdle),
		},
		{name: "a later top-up", at: time.Hour, t: sample(soc(99), battery(300))},
		{
			name: "a long outage",
			at:   2 * time.Hour,
			t:    sample(gridOff, soc(95), battery(-800)),
			want: []domain.EventType{domain.EventGridLost, domain.EventOnBattery},
		},
		{
			name: "charging",
			at:   3 * time.Hour,
			t:    sample(soc(80), battery(1500)),
			want: []domain.EventType{domain.EventGridRestored, domain.EventChargingStarted},
		},
		{
			name:  "another outage during the charge",
			at:    3*time.Hour + 10*time.Minute,
			t:     sample(gridOff, soc(85), battery(-800)),
			want:  []domain.EventType{domain.EventGridLost, domain.EventOnBattery},
			check: cycle(domain.CycleDischarged),
		},
		{
			name: "charging again",
			at:   3*time.Hour + 20*time.Minute,
			t:    sample(soc(84), battery(1500)),
			want: []domain.EventType{domain.EventGridRestored, domain.EventChargingStarted},
		},
		{name: "full", at: 4 * time.Hour, t: sample(soc(100), battery(25)), want: []domain.EventType{domain.EventBatteryFull}},
	})
}

// TestEvaluate_BatteryCycleOnTheGrid: a battery that powers the house while
// the grid is there (a solar system's night) starts a cycle too.
func TestEvaluate_BatteryCycleOnTheGrid(t *testing.T) {
	runScenario(t, testInverter(), domain.MonitorConfig{}, nil, []step{
		{name: "init", t: sample(soc(100))},
		{name: "night: the battery powers the house", at: time.Hour, t: sample(soc(60), battery(-400)), check: cycle(domain.CycleDischarged)},
		{
			name: "morning: the sun charges it",
			at:   8 * time.Hour,
			t:    sample(soc(55), battery(1200), pv(1800)),
			want: []domain.EventType{domain.EventChargingStarted, domain.EventPVStarted},
		},
		{name: "noon: full, the panels found", at: 12 * time.Hour, t: sample(soc(100), battery(30), pv(2500)),
			want: []domain.EventType{domain.EventBatteryFull, domain.EventSolarFound}},
	})
}

func TestEvaluate_OverheatProlongedOnceWithHysteresis(t *testing.T) {
	cfg := domain.MonitorConfig{ProlongedDuration: 30 * time.Minute, OverheatHysteresisC: 5}
	runScenario(t, testInverter(), cfg, nil, []step{
		{
			name: "hot on first sample: timer starts, no event",
			t:    sample(temp(70)),
			check: func(t *testing.T, st *domain.InverterState, _ []domain.InverterEvent) {
				if st.OverheatSince == nil || !st.OverheatSince.Equal(base) {
					t.Errorf("OverheatSince = %v, want %v", st.OverheatSince, base)
				}
			},
		},
		{name: "29 min: not yet", at: 29 * time.Minute, t: sample(temp(70))},
		{
			name: "31 min: fires once",
			at:   31 * time.Minute,
			t:    sample(temp(70)),
			want: []domain.EventType{domain.EventOverheat},
			check: func(t *testing.T, st *domain.InverterState, evs []domain.InverterEvent) {
				if !st.OverheatAlerted {
					t.Error("OverheatAlerted not set")
				}
				if got := detail(t, evs, domain.EventOverheat, detailMinutes); got != 31 {
					t.Errorf("minutes = %v, want 31", got)
				}
				if got := detail(t, evs, domain.EventOverheat, detailTempC); got != 70.0 {
					t.Errorf("temp_c = %v, want 70", got)
				}
				if got := detail(t, evs, domain.EventOverheat, detailThreshold); got != 65.0 {
					t.Errorf("threshold = %v, want 65", got)
				}
			},
		},
		{name: "stays hot: no repeat", at: 45 * time.Minute, t: sample(temp(70))},
		{
			name: "cools into the hysteresis band: timer cleared, still armed-off",
			at:   50 * time.Minute,
			t:    sample(temp(62)),
			check: func(t *testing.T, st *domain.InverterState, _ []domain.InverterEvent) {
				if st.OverheatSince != nil {
					t.Error("OverheatSince not cleared when temperature dropped")
				}
				if !st.OverheatAlerted {
					t.Error("OverheatAlerted re-armed inside hysteresis band")
				}
			},
		},
		{
			name: "hot again: new timer but no event (not re-armed)",
			at:   55 * time.Minute,
			t:    sample(temp(70)),
			check: func(t *testing.T, st *domain.InverterState, _ []domain.InverterEvent) {
				if st.OverheatSince == nil || !st.OverheatSince.Equal(base.Add(55*time.Minute)) {
					t.Errorf("OverheatSince = %v, want 55m", st.OverheatSince)
				}
			},
		},
		{name: "35 min later still no repeat", at: 90 * time.Minute, t: sample(temp(70))},
		{
			name: "cools below threshold - hysteresis: re-arms",
			at:   95 * time.Minute,
			t:    sample(temp(55)),
			check: func(t *testing.T, st *domain.InverterState, _ []domain.InverterEvent) {
				if st.OverheatAlerted {
					t.Error("OverheatAlerted not re-armed after cooling")
				}
			},
		},
		{name: "reheats", at: 100 * time.Minute, t: sample(temp(70))},
		{name: "fires again after 31 min", at: 131 * time.Minute, t: sample(temp(70)), want: []domain.EventType{domain.EventOverheat}},
	})

	// Threshold 0 disables the rule.
	inv := testInverter()
	inv.OverheatTempC = 0
	runScenario(t, inv, cfg, nil, []step{
		{name: "init", t: sample(temp(120))},
		{name: "never fires", at: time.Hour, t: sample(temp(120)), check: func(t *testing.T, st *domain.InverterState, _ []domain.InverterEvent) {
			if st.OverheatSince != nil {
				t.Error("timer running with disabled rule")
			}
		}},
	})
}

func TestEvaluate_FullLoadRatedSources(t *testing.T) {
	cfg := domain.MonitorConfig{ProlongedDuration: 30 * time.Minute, FullLoadRatio: 1.0}
	cases := []struct {
		name      string
		invRated  int
		mods      []func(*domain.Telemetry)
		fires     bool
		wantRated int
		wantPower int
	}{
		{name: "rated from inverter row", invRated: 6000, mods: []func(*domain.Telemetry){out(6000)}, fires: true, wantRated: 6000, wantPower: 6000},
		{name: "inverter row wins over registers", invRated: 6000, mods: []func(*domain.Telemetry){out(6000), rated(5000)}, fires: true, wantRated: 6000, wantPower: 6000},
		{name: "rated from telemetry, output from load fallback", invRated: 0, mods: []func(*domain.Telemetry){rated(5000), load(5000)}, fires: true, wantRated: 5000, wantPower: 5000},
		{name: "rated unknown: rule disabled", invRated: 0, mods: []func(*domain.Telemetry){out(9000)}, fires: false},
		{name: "below ratio", invRated: 6000, mods: []func(*domain.Telemetry){out(5900)}, fires: false},
		// Regression: a grid-tied hybrid in bypass reports 0 W inverter output
		// while the grid serves the whole house; that load is not the
		// inverter's and must not trigger the alert.
		{name: "decoded 0 W output, grid-fed 7 kW load: idle, must not fire", invRated: 6000, mods: []func(*domain.Telemetry){decodedOut(0), load(7000), grid(7000)}, fires: false},
		{name: "decoded reading wins over load and grid", invRated: 6000, mods: []func(*domain.Telemetry){decodedOut(6000), load(7000), grid(1000)}, fires: true, wantRated: 6000, wantPower: 6000},
		{name: "register absent: grid import is not inverter output", invRated: 6000, mods: []func(*domain.Telemetry){load(7000), grid(7000)}, fires: false},
		{name: "register absent: load plus export is inverter output", invRated: 6000, mods: []func(*domain.Telemetry){load(2000), grid(-4000)}, fires: true, wantRated: 6000, wantPower: 6000},
		{name: "register absent, off grid: load is inverter output", invRated: 6000, mods: []func(*domain.Telemetry){gridOff, load(6000)}, fires: true, wantRated: 6000, wantPower: 6000},
		// A real AI-W5.1 sample: the grid feeds the house through the bypass
		// and charges the battery, the inverter converts AC to DC (negative
		// output): grid 6073 W = load 3917 W + charging 2156 W.
		{name: "bypass while charging from the grid (real sample)", invRated: 6000, mods: []func(*domain.Telemetry){decodedOut(-2156), load(3917), grid(6073)}, fires: false},
		{name: "bypass load above the rated power", invRated: 6000, mods: []func(*domain.Telemetry){decodedOut(-2156), load(7500), grid(9656)}, fires: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			inv := testInverter()
			inv.RatedPowerW = tc.invRated
			var want []domain.EventType
			if tc.fires {
				want = []domain.EventType{domain.EventFullLoad}
			}
			runScenario(t, inv, cfg, nil, []step{
				{name: "init", t: sample(tc.mods...)},
				{name: "29 min", at: 29 * time.Minute, t: sample(tc.mods...)},
				{
					name: "31 min",
					at:   31 * time.Minute,
					t:    sample(tc.mods...),
					want: want,
					check: func(t *testing.T, st *domain.InverterState, evs []domain.InverterEvent) {
						if !tc.fires {
							if st.FullLoadAlerted {
								t.Error("FullLoadAlerted set although rule must not fire")
							}
							return
						}
						if got := detail(t, evs, domain.EventFullLoad, detailRatedW); got != tc.wantRated {
							t.Errorf("rated_w = %v, want %d", got, tc.wantRated)
						}
						if got := detail(t, evs, domain.EventFullLoad, detailPowerW); got != tc.wantPower {
							t.Errorf("power_w = %v, want %d", got, tc.wantPower)
						}
					},
				},
				{name: "45 min: no repeat", at: 45 * time.Minute, t: sample(tc.mods...)},
			})
		})
	}
}

func TestEvaluate_FullLoadRearmsWhenLoadDrops(t *testing.T) {
	cfg := domain.MonitorConfig{ProlongedDuration: 30 * time.Minute}
	runScenario(t, testInverter(), cfg, nil, []step{
		{name: "init", t: sample(out(6000))},
		{name: "fires", at: 31 * time.Minute, t: sample(out(6000)), want: []domain.EventType{domain.EventFullLoad}},
		{
			name: "load drops: timer and alert reset",
			at:   40 * time.Minute,
			t:    sample(out(1000)),
			check: func(t *testing.T, st *domain.InverterState, _ []domain.InverterEvent) {
				if st.FullLoadSince != nil || st.FullLoadAlerted {
					t.Errorf("full load not reset: since=%v alerted=%v", st.FullLoadSince, st.FullLoadAlerted)
				}
			},
		},
		{name: "full again", at: 50 * time.Minute, t: sample(out(6000))},
		{name: "not yet", at: 79 * time.Minute, t: sample(out(6000))},
		{name: "fires again", at: 81 * time.Minute, t: sample(out(6000)), want: []domain.EventType{domain.EventFullLoad}},
	})
}

// TestEvaluate_DefaultsAlertEarly pins the default rules: overheat and full
// load fire after two minutes, full load from 90% of the nominal power.
func TestEvaluate_DefaultsAlertEarly(t *testing.T) {
	inv := testInverter() // 6000 W rated, overheat threshold 65 °C
	hot := func() *domain.Telemetry { return sample(decodedOut(5400), temp(66)) }
	runScenario(t, inv, domain.MonitorConfig{}, nil, []step{
		{name: "init", t: hot()},
		{name: "1m50s: not yet", at: 110 * time.Second, t: hot()},
		{name: "2 min: both fire", at: 2 * time.Minute, t: hot(), want: []domain.EventType{domain.EventOverheat, domain.EventFullLoad}},
	})
	// Just below 90% of the nominal power never counts as full load.
	runScenario(t, inv, domain.MonitorConfig{}, nil, []step{
		{name: "init", t: sample(decodedOut(5399))},
		{name: "an hour later", at: time.Hour, t: sample(decodedOut(5399))},
	})
}

// TestEvaluate_FullLoadHysteresis checks that a load swinging around 90%
// alerts once: a dip restarts the window, only falling below 80% re-arms.
func TestEvaluate_FullLoadHysteresis(t *testing.T) {
	runScenario(t, testInverter(), domain.MonitorConfig{}, nil, []step{
		{name: "init", t: sample(decodedOut(5500))},
		{name: "fires", at: 2 * time.Minute, t: sample(decodedOut(5500)), want: []domain.EventType{domain.EventFullLoad}},
		{
			name: "dips to 85%: window reset, not re-armed",
			at:   3 * time.Minute,
			t:    sample(decodedOut(5100)),
			check: func(t *testing.T, st *domain.InverterState, _ []domain.InverterEvent) {
				if st.FullLoadSince != nil || !st.FullLoadAlerted {
					t.Errorf("since=%v alerted=%v, want no window and still alerted", st.FullLoadSince, st.FullLoadAlerted)
				}
			},
		},
		{name: "back to 92%", at: 4 * time.Minute, t: sample(decodedOut(5500))},
		{name: "no repeat inside the band", at: 10 * time.Minute, t: sample(decodedOut(5500))},
		{
			name: "below 80%: re-arms",
			at:   11 * time.Minute,
			t:    sample(decodedOut(4700)),
			check: func(t *testing.T, st *domain.InverterState, _ []domain.InverterEvent) {
				if st.FullLoadAlerted {
					t.Error("full load not re-armed below 80%")
				}
			},
		},
		{name: "high again", at: 12 * time.Minute, t: sample(decodedOut(5500))},
		{name: "fires again after 2 min", at: 14 * time.Minute, t: sample(decodedOut(5500)), want: []domain.EventType{domain.EventFullLoad}},
	})
}

func TestEvaluate_GridRestoredCarriesOutageLength(t *testing.T) {
	runScenario(t, testInverter(), domain.MonitorConfig{}, nil, []step{
		{name: "init", t: sample()},
		{name: "grid lost", at: time.Minute, t: sample(gridOff), want: []domain.EventType{domain.EventGridLost}},
		{
			name: "back after 45 minutes",
			at:   46 * time.Minute,
			t:    sample(),
			want: []domain.EventType{domain.EventGridRestored},
			check: func(t *testing.T, _ *domain.InverterState, evs []domain.InverterEvent) {
				if got := detail(t, evs, domain.EventGridRestored, detailOffMinutes); got != 45 {
					t.Errorf("off_minutes = %v, want 45", got)
				}
			},
		},
	})
}

// drainRun feeds one sample per minute, minutes from..to of the fake clock,
// through Evaluate and returns the final state and the battery drain events.
// mods builds the sample of minute m.
func drainRun(t *testing.T, st *domain.InverterState, from, to int, mods func(m int) []func(*domain.Telemetry)) (*domain.InverterState, []domain.InverterEvent) {
	t.Helper()
	cfg := domain.MonitorConfig{PollInterval: time.Minute}.WithDefaults()
	var drains []domain.InverterEvent
	for m := from; m <= to; m++ {
		var evs []domain.InverterEvent
		st, evs = Evaluate(st, testInverter(), sample(mods(m)...), base.Add(time.Duration(m)*time.Minute), cfg)
		for _, e := range evs {
			if e.Type == domain.EventBatteryDrain {
				drains = append(drains, e)
			}
		}
	}
	return st, drains
}

// outage is a sample of an outage at minute m: the battery delivers w watts
// and the SOC falls from soc0 by one percent every minutesPerPct minutes,
// counted from minute start.
func outage(w, soc0, start, minutesPerPct int) func(m int) []func(*domain.Telemetry) {
	return func(m int) []func(*domain.Telemetry) {
		return []func(*domain.Telemetry){gridOff, battery(-w), soc(soc0 - (m-start)/minutesPerPct)}
	}
}

// charging is a sample with the grid back, charging the battery at SOC soc(m).
func charging(socAt func(m int) int) func(m int) []func(*domain.Telemetry) {
	return func(m int) []func(*domain.Telemetry) {
		return []func(*domain.Telemetry){battery(2000), soc(socAt(m))}
	}
}

func TestEvaluate_BatteryDrainForecast(t *testing.T) {
	st, drains := drainRun(t, nil, 0, 0, charging(func(int) int { return 90 }))
	// The grid goes at minute 1; 2500 W take 1% every 3 minutes: 90% -> 80%
	// after 30 minutes, so the remaining 80% last 240 minutes.
	st, drains = drainRun(t, st, 1, 45, outage(2500, 90, 1, 3))
	if len(drains) != 1 {
		t.Fatalf("drain events = %d, want exactly 1", len(drains))
	}
	ev := drains[0]
	// The average is above 1000 W once the outage lasted 30 minutes (minute
	// 31); 5 minutes more to settle, then the pace of those 5 minutes.
	if want := base.Add(36 * time.Minute); !ev.OccurredAt.Equal(want) {
		t.Errorf("fired at %v, want 35 min into the outage (%v)", ev.OccurredAt, want)
	}
	want := map[string]any{detailPowerW: 2500, detailSOC: 79, detailMinutes: 5, detailThreshold: 1000, detailLeft: 240}
	if !reflect.DeepEqual(ev.Details, want) {
		t.Errorf("details = %v, want %v", ev.Details, want)
	}
	if !st.DrainAlerted || st.OffGridSince == nil || len(st.DrainWindow) == 0 || len(st.DrainWindow) > 31 {
		t.Errorf("state after the forecast: alerted=%v since=%v window=%d", st.DrainAlerted, st.OffGridSince, len(st.DrainWindow))
	}
}

func TestEvaluate_BatteryDrainRearmsOnlyAfterRecharge(t *testing.T) {
	st, _ := drainRun(t, nil, 0, 0, charging(func(int) int { return 95 }))
	st, drains := drainRun(t, st, 1, 40, outage(2500, 95, 1, 3))
	if len(drains) != 1 {
		t.Fatalf("first outage: %d drain events, want 1", len(drains))
	}
	// The grid returns but the battery only reaches 85% before the next
	// outage: that outage gets no second warning.
	st, _ = drainRun(t, st, 41, 50, charging(func(m int) int { return 76 + (m - 41) }))
	if !st.DrainAlerted || st.OffGridSince != nil || st.DrainWindow != nil {
		t.Fatalf("grid back below 90%%: alerted=%v since=%v window=%v", st.DrainAlerted, st.OffGridSince, st.DrainWindow)
	}
	st, drains = drainRun(t, st, 51, 100, outage(2500, 85, 51, 3))
	if len(drains) != 0 {
		t.Fatalf("outage before recharging to 90%%: %d drain events, want none", len(drains))
	}
	// Grid back and charged to 90%: re-armed, the next fast discharge warns.
	st, _ = drainRun(t, st, 101, 125, charging(func(m int) int { return 70 + (m - 101) }))
	if st.DrainAlerted {
		t.Fatal("not re-armed after charging to 90% with the grid back")
	}
	_, drains = drainRun(t, st, 126, 170, outage(2500, 94, 126, 3))
	if len(drains) != 1 || !drains[0].OccurredAt.Equal(base.Add(161*time.Minute)) {
		t.Fatalf("after recharge: drains = %v, want one at minute 161", eventTypes(drains))
	}
}

func TestEvaluate_BatteryDrainNeedsHighAverage(t *testing.T) {
	cases := []struct {
		name  string
		mods  func(m int) []func(*domain.Telemetry)
		fires bool
	}{
		{name: "900 W is below the limit", mods: outage(900, 90, 1, 10)},
		{name: "panels cover the load", mods: func(int) []func(*domain.Telemetry) {
			return []func(*domain.Telemetry){gridOff, battery(0), pv(1500), soc(90)}
		}},
		// 3000 W and 200 W in turns average 1600 W: dips below the limit do
		// not restart the 30 minutes.
		{name: "load swinging around the limit", fires: true, mods: func(m int) []func(*domain.Telemetry) {
			w := 3000
			if m%2 == 0 {
				w = 200
			}
			return []func(*domain.Telemetry){gridOff, battery(-w), soc(90 - m/4)}
		}},
	}
	for _, tc := range cases {
		st, _ := drainRun(t, nil, 0, 0, charging(func(int) int { return 90 }))
		if _, drains := drainRun(t, st, 1, 90, tc.mods); (len(drains) == 1) != tc.fires || len(drains) > 1 {
			t.Errorf("%s: %d drain events, want fires=%v", tc.name, len(drains), tc.fires)
		}
	}
}

func TestEvaluate_BatteryDrainTellsThePaceAfterSettling(t *testing.T) {
	// The outage starts quietly (500 W) and the house turns heavy at minute
	// 26 (2000 W). The 30-minute average crosses 1000 W at minute 36; the
	// warning waits 5 minutes more (minute 41) and tells the pace of those
	// minutes, 2000 W, not the average a hair above the limit.
	st, _ := drainRun(t, nil, 0, 0, charging(func(int) int { return 95 }))
	_, drains := drainRun(t, st, 1, 70, func(m int) []func(*domain.Telemetry) {
		w := 500
		if m >= 26 {
			w = 2000
		}
		return []func(*domain.Telemetry){gridOff, battery(-w), soc(95 - m/5)}
	})
	if len(drains) != 1 {
		t.Fatalf("drain events = %d, want 1", len(drains))
	}
	d := drains[0]
	if !d.OccurredAt.Equal(base.Add(41*time.Minute)) || d.Details[detailPowerW] != 2000 || d.Details[detailMinutes] != 5 {
		t.Errorf("drain = %v at %v, want 2000 W over 5 min at minute 41", d.Details, d.OccurredAt)
	}
}

func TestEvaluate_BatteryDrainIgnoresAShortPeak(t *testing.T) {
	// 600 W with a kettle (3000 W) for minutes 28..34: the average crosses
	// 1000 W at minute 34 and falls back below it before 5 minutes pass.
	st, _ := drainRun(t, nil, 0, 0, charging(func(int) int { return 95 }))
	_, drains := drainRun(t, st, 1, 90, func(m int) []func(*domain.Telemetry) {
		w := 600
		if m >= 28 && m <= 34 {
			w = 3000
		}
		return []func(*domain.Telemetry){gridOff, battery(-w), soc(95 - m/10)}
	})
	if len(drains) != 0 {
		t.Errorf("a short peak warned: %v", drains[0].Details)
	}
}

func TestEvaluate_BatteryDrainRepeatsBelowLowSOC(t *testing.T) {
	t.Run("repeat with fresh figures", func(t *testing.T) {
		// 1% every 3 minutes from 80%: the forecast at minute 36 (69%), the
		// repeat when the SOC first reads 49% (minute 94), nothing after.
		st, _ := drainRun(t, nil, 0, 0, charging(func(int) int { return 80 }))
		st, drains := drainRun(t, st, 1, 130, outage(2500, 80, 1, 3))
		if len(drains) != 2 {
			t.Fatalf("drain events = %d, want 2", len(drains))
		}
		if _, ok := drains[0].Details[detailBelow]; ok || !drains[0].OccurredAt.Equal(base.Add(36*time.Minute)) {
			t.Errorf("first = %v at %v, want the plain forecast at minute 36", drains[0].Details, drains[0].OccurredAt)
		}
		// Window 64..94: 59% -> 49% in 30 minutes, so 49% last ~150 minutes.
		want := map[string]any{detailPowerW: 2500, detailSOC: 49, detailMinutes: 30, detailBelow: 50, detailLeft: 150}
		if !reflect.DeepEqual(drains[1].Details, want) || !drains[1].OccurredAt.Equal(base.Add(94*time.Minute)) {
			t.Errorf("repeat = %v at %v, want %v at minute 94", drains[1].Details, drains[1].OccurredAt, want)
		}
		// The grid back and the battery at 90% re-arm both.
		st, _ = drainRun(t, st, 131, 135, charging(func(int) int { return 90 }))
		if st.DrainAlerted || st.DrainLowAlerted {
			t.Errorf("not re-armed: alerted=%v low=%v", st.DrainAlerted, st.DrainLowAlerted)
		}
	})
	t.Run("whatever the drain is by then", func(t *testing.T) {
		st, _ := drainRun(t, nil, 0, 0, charging(func(int) int { return 80 }))
		st, drains := drainRun(t, st, 1, 36, outage(2500, 80, 1, 3))
		if len(drains) != 1 {
			t.Fatalf("forecast: %d drain events, want 1", len(drains))
		}
		// The owner cut the load to 500 W; the SOC still reaches 49%.
		_, drains = drainRun(t, st, 37, 110, outage(500, 69, 37, 2))
		if len(drains) != 1 || drains[0].Details[detailBelow] != 50 || drains[0].Details[detailPowerW] != 500 {
			t.Fatalf("repeat after cutting the load: %v", drains)
		}
	})
	t.Run("no repeat when the forecast already showed it", func(t *testing.T) {
		// 1% a minute from 60%: the forecast at minute 36 already reads 25%.
		st, _ := drainRun(t, nil, 0, 0, charging(func(int) int { return 60 }))
		_, drains := drainRun(t, st, 1, 55, outage(2500, 60, 1, 1))
		if len(drains) != 1 || drains[0].Details[detailSOC] != 25 {
			t.Fatalf("drains = %v, want only the forecast at 25%%", drains)
		}
	})
}

func TestEvaluate_BatteryDrainWithoutForecast(t *testing.T) {
	// A large battery: 30 minutes at 1500 W do not move the SOC, so there is
	// no pace to project from; the warning goes out without a forecast.
	st, _ := drainRun(t, nil, 0, 0, charging(func(int) int { return 80 }))
	_, drains := drainRun(t, st, 1, 40, outage(1500, 80, 1, 1000))
	if len(drains) != 1 {
		t.Fatalf("drain events = %d, want 1", len(drains))
	}
	if _, ok := drains[0].Details[detailLeft]; ok {
		t.Errorf("forecast without a SOC fall: %v", drains[0].Details)
	}
}

func TestOutputPower(t *testing.T) {
	cases := []struct {
		name string
		t    domain.Telemetry
		want int
	}{
		{name: "reading is authoritative", t: domain.Telemetry{InverterPowerW: 4200, LoadPowerW: 7000, GridPowerW: 7000}, want: 4200},
		{name: "negative reading (grid charging battery) passes through", t: domain.Telemetry{InverterPowerW: -3000, LoadPowerW: 500}, want: -3000},
		{name: "decoded zero: idle inverter, grid-fed load ignored", t: domain.Telemetry{LoadPowerW: 7000, GridPowerW: 7000, Raw: map[string]float64{rawInverterPowerKey: 0}}, want: 0},
		{name: "decoded zero without grid data is still zero", t: domain.Telemetry{LoadPowerW: 7000, Raw: map[string]float64{rawInverterPowerKey: 0}}, want: 0},
		{name: "register absent: load minus import", t: domain.Telemetry{LoadPowerW: 7000, GridPowerW: 1000}, want: 6000},
		{name: "register absent: fully grid-fed", t: domain.Telemetry{LoadPowerW: 7000, GridPowerW: 7000}, want: 0},
		{name: "register absent: export adds to output", t: domain.Telemetry{LoadPowerW: 2000, GridPowerW: -4000}, want: 6000},
		{name: "register absent: nil Raw, off grid", t: domain.Telemetry{LoadPowerW: 6000}, want: 6000},
		{name: "register absent: estimate floored at zero", t: domain.Telemetry{LoadPowerW: 500, GridPowerW: 900}, want: 0},
		{name: "unrelated Raw entries do not count as a reading", t: domain.Telemetry{LoadPowerW: 6000, Raw: map[string]float64{"pv1_power": 100}}, want: 6000},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := outputPower(&tc.t); got != tc.want {
				t.Errorf("outputPower(%+v) = %d, want %d", tc.t, got, tc.want)
			}
		})
	}
}

func TestEvaluate_PVStartAndDebouncedStop(t *testing.T) {
	cfg := domain.MonitorConfig{PVStartWatts: 50, PVStopDebounce: 10 * time.Minute}
	runScenario(t, testInverter(), cfg, nil, []step{
		{name: "night", t: sample(pv(0))},
		{name: "exactly 50 W is not producing", at: 30 * time.Second, t: sample(pv(50))},
		{
			name: "sunrise",
			at:   time.Minute,
			t:    sample(pv(300)),
			want: []domain.EventType{domain.EventPVStarted},
			check: func(t *testing.T, _ *domain.InverterState, evs []domain.InverterEvent) {
				if got := detail(t, evs, domain.EventPVStarted, detailPVW); got != 300 {
					t.Errorf("pv_w = %v, want 300", got)
				}
			},
		},
		{name: "producing", at: 2 * time.Minute, t: sample(pv(300))},
		{
			name: "cloud: debounce starts, still counted as producing",
			at:   3 * time.Minute,
			t:    sample(pv(10)),
			check: func(t *testing.T, st *domain.InverterState, _ []domain.InverterEvent) {
				if !st.PVProducing {
					t.Error("PVProducing cleared before debounce elapsed")
				}
				if st.PVStoppedSince == nil || !st.PVStoppedSince.Equal(base.Add(3*time.Minute)) {
					t.Errorf("PVStoppedSince = %v, want 3m", st.PVStoppedSince)
				}
			},
		},
		{
			name: "sun back: debounce cancelled, no pv_started repeat",
			at:   5 * time.Minute,
			t:    sample(pv(200)),
			check: func(t *testing.T, st *domain.InverterState, _ []domain.InverterEvent) {
				if st.PVStoppedSince != nil {
					t.Error("PVStoppedSince not cleared when production resumed")
				}
			},
		},
		{name: "evening begins", at: 6 * time.Minute, t: sample(pv(10))},
		{name: "9 min low: not yet", at: 15 * time.Minute, t: sample(pv(10))},
		{
			name: "11 min low: stopped",
			at:   17 * time.Minute,
			t:    sample(pv(10)),
			want: []domain.EventType{domain.EventPVStopped},
			check: func(t *testing.T, st *domain.InverterState, evs []domain.InverterEvent) {
				if st.PVProducing || st.PVStoppedSince != nil {
					t.Errorf("state after pv_stopped: producing=%v since=%v", st.PVProducing, st.PVStoppedSince)
				}
				if got := detail(t, evs, domain.EventPVStopped, detailMinutes); got != 11 {
					t.Errorf("minutes = %v, want 11", got)
				}
			},
		},
		{name: "night: no repeat", at: 18 * time.Minute, t: sample(pv(10))},
		{name: "next morning", at: 19 * time.Minute, t: sample(pv(100)), want: []domain.EventType{domain.EventPVStarted}},
	})
}

func TestEvaluate_OfflineAndOnlineCounting(t *testing.T) {
	cfg := domain.MonitorConfig{OfflineAfterErrors: 3, OfflineAlertAfter: 20 * time.Second}
	boom := errors.New("boom")
	runScenario(t, testInverter(), cfg, nil, []step{
		{name: "error 1", err: boom, check: func(t *testing.T, st *domain.InverterState, _ []domain.InverterEvent) {
			if st.ConsecutiveErrors != 1 || st.Online || st.Initialized {
				t.Errorf("after first error: %+v", st)
			}
		}},
		{name: "error 2", at: 10 * time.Second, err: boom},
		{
			name: "error 3: offline",
			at:   20 * time.Second,
			err:  boom,
			want: []domain.EventType{domain.EventOffline},
			check: func(t *testing.T, st *domain.InverterState, evs []domain.InverterEvent) {
				if st.Online || st.LastError != "boom" || st.ConsecutiveErrors != 3 {
					t.Errorf("offline state = %+v", st)
				}
				if got := detail(t, evs, domain.EventOffline, detailError); got != "boom" {
					t.Errorf("error detail = %v", got)
				}
				if got := detail(t, evs, domain.EventOffline, detailErrors); got != 3 {
					t.Errorf("consecutive_errors detail = %v", got)
				}
				if got := detail(t, evs, domain.EventOffline, detailMinutes); got != 0 {
					t.Errorf("minutes detail = %v", got)
				}
			},
		},
		{name: "error 4: no repeat", at: 30 * time.Second, err: boom},
		{
			name: "first success: online only (first-sample suppression for edges)",
			at:   40 * time.Second,
			t:    sample(),
			want: []domain.EventType{domain.EventOnline},
			check: func(t *testing.T, st *domain.InverterState, _ []domain.InverterEvent) {
				if !st.Online || st.ConsecutiveErrors != 0 || st.LastError != "" || !st.Initialized {
					t.Errorf("online state = %+v", st)
				}
			},
		},
		{name: "grid drops", at: 50 * time.Second, t: sample(gridOff, battery(-800)), want: []domain.EventType{domain.EventGridLost, domain.EventOnBattery}},
		{
			name: "error keeps last sample and level state",
			at:   60 * time.Second,
			err:  boom,
			check: func(t *testing.T, st *domain.InverterState, _ []domain.InverterEvent) {
				if st.Last == nil || st.Last.GridPresent || !st.OnBattery || !st.Online {
					t.Errorf("failure wiped state: %+v", st)
				}
			},
		},
		{name: "error", at: 70 * time.Second, err: boom},
		{name: "offline again", at: 80 * time.Second, err: boom, want: []domain.EventType{domain.EventOffline}},
		{name: "back with same levels: only online", at: 90 * time.Second, t: sample(gridOff, battery(-800)), want: []domain.EventType{domain.EventOnline}},
		{name: "back and grid restored", at: 100 * time.Second, t: sample(battery(300)), want: []domain.EventType{domain.EventGridRestored, domain.EventChargingStarted}},
	})
}

// TestEvaluate_OfflineToldAfterAWhile: an inverter is marked offline after
// a few failed reads, but the alert waits for OfflineAlertAfter; a blip
// shorter than that is not told, nor is the return from it.
func TestEvaluate_OfflineToldAfterAWhile(t *testing.T) {
	cfg := domain.MonitorConfig{OfflineAfterErrors: 3, OfflineAlertAfter: 5 * time.Minute}
	boom := errors.New("boom")
	runScenario(t, testInverter(), cfg, nil, []step{
		{name: "seen", t: sample()},
		{name: "error 1", at: 10 * time.Second, err: boom},
		{name: "error 2", at: 20 * time.Second, err: boom},
		{name: "error 3: offline, not told", at: 30 * time.Second, err: boom, check: func(t *testing.T, st *domain.InverterState, _ []domain.InverterEvent) {
			if st.Online || st.OfflineAlerted || st.FailingSince == nil || !st.FailingSince.Equal(base.Add(10*time.Second)) {
				t.Errorf("state = %+v", st)
			}
		}},
		{name: "back after a blip: not told", at: 2 * time.Minute, t: sample(), check: func(t *testing.T, st *domain.InverterState, _ []domain.InverterEvent) {
			if !st.Online || st.FailingSince != nil || st.OfflineAlerted {
				t.Errorf("state = %+v", st)
			}
		}},
		{name: "error 1", at: 3 * time.Minute, err: boom},
		{name: "error 2", at: 4 * time.Minute, err: boom},
		{name: "error 3", at: 5 * time.Minute, err: boom},
		{name: "6 min since last seen: told", at: 8 * time.Minute, err: boom, want: []domain.EventType{domain.EventOffline},
			check: func(t *testing.T, st *domain.InverterState, evs []domain.InverterEvent) {
				if got := detail(t, evs, domain.EventOffline, detailMinutes); got != 6 {
					t.Errorf("minutes = %v, want 6 (since last seen)", got)
				}
			}},
		{name: "no repeat", at: 20 * time.Minute, err: boom},
		{name: "back: told", at: 21 * time.Minute, t: sample(), want: []domain.EventType{domain.EventOnline}},
	})
}

func TestEvaluateFailure_NilError(t *testing.T) {
	st, evs := EvaluateFailure(nil, testInverter(), nil, base, domain.MonitorConfig{}.WithDefaults())
	if st.LastError == "" || st.ConsecutiveErrors != 1 || len(evs) != 0 {
		t.Errorf("state = %+v events = %v", st, evs)
	}
}

func TestEvaluate_NilPrevStartsFresh(t *testing.T) {
	st, evs := Evaluate(nil, testInverter(), sample(gridOff), base, domain.MonitorConfig{}.WithDefaults())
	if len(evs) != 0 {
		t.Errorf("events on nil prev = %v", eventTypes(evs))
	}
	if st.InverterID != 1 || !st.Initialized || st.GridPresent {
		t.Errorf("state = %+v", st)
	}
}

func TestEvaluate_TelemetryIsCopied(t *testing.T) {
	in := sample()
	in.Raw = map[string]float64{"x": 1}
	st, _ := Evaluate(nil, testInverter(), in, base, domain.MonitorConfig{}.WithDefaults())
	in.Raw["x"] = 2
	in.BatterySOC = 1
	if st.Last.Raw["x"] != 1 || st.Last.BatterySOC != 80 {
		t.Error("state aliases the caller's telemetry")
	}
}

// TestEvaluate_StatePersistenceRoundTrip checks that a state serialised the
// way the repository stores it (JSON) restores every timer, so a restart in
// the middle of a hot spell still fires overheat at the right moment.
func TestEvaluate_StatePersistenceRoundTrip(t *testing.T) {
	cfg := domain.MonitorConfig{ProlongedDuration: 30 * time.Minute}
	inv := testInverter()
	st := runScenario(t, inv, cfg, nil, []step{
		{name: "hot", t: sample(temp(70), out(6000), pv(300))},
		{name: "still hot, panels dim", at: 10 * time.Minute, t: sample(temp(70), out(6000), pv(0))},
	})
	if st.OverheatSince == nil || st.FullLoadSince == nil || st.PVStoppedSince == nil {
		t.Fatalf("timers not started: %+v", st)
	}

	raw, err := json.Marshal(st)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	var restored domain.InverterState
	if err := json.Unmarshal(raw, &restored); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	again, err := json.Marshal(&restored)
	if err != nil {
		t.Fatalf("re-marshal: %v", err)
	}
	if string(raw) != string(again) {
		t.Errorf("JSON round trip changed the state:\n%s\n%s", raw, again)
	}
	if !restored.OverheatSince.Equal(*st.OverheatSince) || !restored.Initialized || restored.Last == nil {
		t.Errorf("restored state differs: %+v", restored)
	}

	// Continue after the "restart" from the restored copy: 31 minutes after
	// the original start the prolonged conditions fire and the PV debounce
	// (10 min default) has elapsed.
	runScenario(t, inv, cfg, &restored, []step{{
		name: "after restart",
		at:   31 * time.Minute,
		t:    sample(temp(70), out(6000), pv(0)),
		want: []domain.EventType{domain.EventPVStopped, domain.EventOverheat, domain.EventFullLoad},
		check: func(t *testing.T, _ *domain.InverterState, evs []domain.InverterEvent) {
			if got := detail(t, evs, domain.EventOverheat, detailMinutes); got != 31 {
				t.Errorf("overheat minutes after restart = %v, want 31", got)
			}
		},
	}})
}

func TestCloneState_DeepCopies(t *testing.T) {
	now := base
	orig := &domain.InverterState{
		InverterID:    1,
		OverheatSince: &now,
		LastSeenAt:    &now,
		OffGridSince:  &now,
		DrainWindow:   []domain.DrainSample{{At: now, SOC: 80, Wh: 10, Secs: 60}},
		Last:          &domain.Telemetry{Raw: map[string]float64{"a": 1}},
	}
	cp := cloneState(orig, 1)
	*cp.OverheatSince = now.Add(time.Hour)
	*cp.OffGridSince = now.Add(time.Hour)
	cp.DrainWindow[0].Wh = 99
	cp.Last.Raw["a"] = 2
	cp.Last.BatterySOC = 9
	if !orig.OverheatSince.Equal(now) || !orig.OffGridSince.Equal(now) || orig.DrainWindow[0].Wh != 10 ||
		orig.Last.Raw["a"] != 1 || orig.Last.BatterySOC != 0 {
		t.Error("cloneState shares memory with the original")
	}
	if cloneState(nil, 5).InverterID != 5 {
		t.Error("cloneState(nil) must return a fresh state with the id set")
	}
}

// TestEvaluate_SolarSeen: the inverter counts as one with panels once the sun
// gave power for SolarConfirm on end, told with solar_found whatever the
// first sample; a lone reading or a dip starts over.
func TestEvaluate_SolarSeen(t *testing.T) {
	cfg := domain.MonitorConfig{SolarConfirm: 10 * time.Minute}
	solar := func(want bool) func(*testing.T, *domain.InverterState, []domain.InverterEvent) {
		return func(t *testing.T, st *domain.InverterState, _ []domain.InverterEvent) {
			t.Helper()
			if st.Solar != want {
				t.Errorf("Solar = %v, want %v", st.Solar, want)
			}
		}
	}
	runScenario(t, testInverter(), cfg, nil, []step{
		{name: "the first sample in daylight", t: sample(pv(800)), check: solar(false)},
		{name: "a dip below the threshold", at: 5 * time.Minute, t: sample(pv(20)), check: solar(false)},
		{name: "producing again", at: 6 * time.Minute, t: sample(pv(900)), check: solar(false)},
		{name: "nine minutes on", at: 15 * time.Minute, t: sample(pv(900)), check: solar(false)},
		{
			name: "ten minutes on: panels",
			at:   16 * time.Minute,
			t:    sample(pv(950)),
			want: []domain.EventType{domain.EventSolarFound},
			check: func(t *testing.T, st *domain.InverterState, evs []domain.InverterEvent) {
				if !st.Solar || st.SolarFrom != nil {
					t.Errorf("state = %+v", st)
				}
				if got := detail(t, evs, domain.EventSolarFound, detailMinutes); got != 10 {
					t.Errorf("minutes = %v", got)
				}
			},
		},
		{name: "found once", at: 30 * time.Minute, t: sample(pv(950)), check: solar(true)},
	})
}

func TestAcceptEnergy(t *testing.T) {
	load := func(v float64) map[domain.EnergyCounter]float64 {
		return map[domain.EnergyCounter]float64{domain.CounterLoad: v}
	}
	// The first reading is taken.
	got, b := acceptEnergy(nil, load(6851.3), base, 6000)
	if got[domain.CounterLoad] != 6851.3 || b[domain.CounterLoad].KWh != 6851.3 {
		t.Fatalf("first = %v, base %+v", got, b)
	}
	// A minute on, a tenth of a kWh more.
	got, b = acceptEnergy(b, load(6851.4), base.Add(time.Minute), 6000)
	if got[domain.CounterLoad] != 6851.4 {
		t.Fatalf("next = %v", got)
	}
	// A reading below the last one, and one far beyond what 30 kW could add
	// in ten seconds: left out, the base stays.
	for _, v := range []float64{0, 429496144.4} {
		got, b = acceptEnergy(b, load(v), base.Add(70*time.Second), 6000)
		if _, ok := got[domain.CounterLoad]; ok || b[domain.CounterLoad].KWh != 6851.4 || b[domain.CounterLoad].Off == nil {
			t.Errorf("glitch %v: got %v, base %+v", v, got, b[domain.CounterLoad])
		}
	}
	// Back to normal: taken, the disagreement forgotten.
	got, b = acceptEnergy(b, load(6851.5), base.Add(2*time.Minute), 6000)
	if got[domain.CounterLoad] != 6851.5 || b[domain.CounterLoad].Off != nil {
		t.Errorf("after the glitch = %v, base %+v", got, b[domain.CounterLoad])
	}
	// A counter that keeps disagreeing (a device reset) is taken after
	// counterResync.
	got, b = acceptEnergy(b, load(12.0), base.Add(3*time.Minute), 6000)
	if _, ok := got[domain.CounterLoad]; ok {
		t.Errorf("a reset taken at once: %v", got)
	}
	got, b = acceptEnergy(b, load(12.3), base.Add(3*time.Minute+counterResync), 6000)
	if got[domain.CounterLoad] != 12.3 || b[domain.CounterLoad].KWh != 12.3 {
		t.Errorf("after the resync = %v, base %+v", got, b[domain.CounterLoad])
	}
	// A sample without counters keeps the base.
	if got, kept := acceptEnergy(b, nil, base.Add(4*time.Hour), 6000); got != nil || kept[domain.CounterLoad].KWh != 12.3 {
		t.Errorf("no counters = %v, base %+v", got, kept)
	}
}

// TestEvaluate_EnergyGlitchStaysOut: a counter reading that disagrees with the
// last accepted one is left out of the sample; the others stay.
func TestEvaluate_EnergyGlitchStaysOut(t *testing.T) {
	counters := func(load, imp float64) func(*domain.Telemetry) {
		return func(t *domain.Telemetry) {
			t.Energy = map[domain.EnergyCounter]float64{domain.CounterLoad: load, domain.CounterGridImport: imp}
		}
	}
	runScenario(t, testInverter(), domain.MonitorConfig{}, nil, []step{
		{name: "init", t: sample(counters(6851.3, 7271.7))},
		{
			name: "a glitch in the load counter",
			at:   10 * time.Second,
			t:    sample(counters(0, 7271.7)),
			check: func(t *testing.T, st *domain.InverterState, _ []domain.InverterEvent) {
				if _, ok := st.Last.Energy[domain.CounterLoad]; ok || st.Last.Energy[domain.CounterGridImport] != 7271.7 {
					t.Errorf("energy = %v", st.Last.Energy)
				}
				if st.Counters[domain.CounterLoad].KWh != 6851.3 || st.Counters[domain.CounterLoad].Off == nil {
					t.Errorf("base = %+v", st.Counters)
				}
			},
		},
	})
}
