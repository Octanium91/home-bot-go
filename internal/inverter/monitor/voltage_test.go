package monitor

import (
	"testing"
	"time"

	"github.com/Octanium91/home-bot-go/internal/domain"
)

func volt(v float64) func(*domain.Telemetry) { return func(t *domain.Telemetry) { t.GridVoltage = v } }

func TestEvaluate_GridVoltage(t *testing.T) {
	inv := testInverter()
	cfg := domain.MonitorConfig{}
	s := 10 * time.Second
	none := []domain.EventType(nil)
	out := []domain.EventType{domain.EventGridVoltage}
	back := []domain.EventType{domain.EventGridVoltageNormal}
	runScenario(t, inv, cfg, nil, []step{
		{name: "first sample, far out: nothing yet", at: 0, t: sample(volt(180)), want: none},
		{name: "settling after the start", at: 10 * time.Second, t: sample(volt(185)), want: none},
		{name: "normal", at: 40 * time.Second, t: sample(volt(225)), want: none},
		{name: "one low sample is not enough", at: 50 * time.Second, t: sample(volt(203)), want: none},
		{name: "back within", at: 60 * time.Second, t: sample(volt(221)), want: none,
			check: func(t *testing.T, st *domain.InverterState, _ []domain.InverterEvent) {
				if st.VoltageOut || st.VoltageOutCount != 0 || st.VoltageBefore != 221 {
					t.Errorf("state = out %v count %d before %v", st.VoltageOut, st.VoltageOutCount, st.VoltageBefore)
				}
			}},
		{name: "low", at: 70 * time.Second, t: sample(volt(204)), want: none},
		{name: "low again opens", at: 80 * time.Second, t: sample(volt(199.96)), want: out,
			check: func(t *testing.T, st *domain.InverterState, evs []domain.InverterEvent) {
				if v := detail(t, evs, domain.EventGridVoltage, detailVoltage); v != 200.0 {
					t.Errorf("voltage = %v", v)
				}
				if v := detail(t, evs, domain.EventGridVoltage, detailBefore); v != 221.0 {
					t.Errorf("before = %v", v)
				}
				if v := detail(t, evs, domain.EventGridVoltage, detailKind); v != "low" {
					t.Errorf("kind = %v", v)
				}
				if v := detail(t, evs, domain.EventGridVoltage, detailQuiet); v != false {
					t.Errorf("the first episode is quiet")
				}
			}},
		{name: "deeper", at: 90 * time.Second, t: sample(volt(187)), want: none},
		{name: "within but not past the hysteresis", at: 100 * time.Second, t: sample(volt(208)), want: none,
			check: func(t *testing.T, st *domain.InverterState, _ []domain.InverterEvent) {
				if st.VoltageCalmSince != nil {
					t.Error("208 V counts as calm")
				}
			}},
		{name: "calm starts", at: 110 * time.Second, t: sample(volt(215)), want: none},
		{name: "a dip restarts the calm", at: 120 * time.Second, t: sample(volt(206)), want: none},
		{name: "calm again", at: 130 * time.Second, t: sample(volt(218)), want: none},
		{name: "calm for two minutes ends it", at: 130*time.Second + 2*time.Minute, t: sample(volt(220)), want: back,
			check: func(t *testing.T, st *domain.InverterState, evs []domain.InverterEvent) {
				if v := detail(t, evs, domain.EventGridVoltageNormal, detailVMin); v != 187.0 {
					t.Errorf("min = %v", v)
				}
				// The samples out of the calm band: 204 … 187 … 208, 206.
				if v := detail(t, evs, domain.EventGridVoltageNormal, detailVMax); v != 208.0 {
					t.Errorf("max = %v", v)
				}
				if v := detail(t, evs, domain.EventGridVoltageNormal, detailMinutes); v != 0 {
					t.Errorf("minutes = %v (80 s to the calm)", v)
				}
				if st.VoltageOut || st.VoltageSince != nil {
					t.Error("the episode is still open")
				}
			}},
		{name: "far high opens at once, quiet within half an hour", at: 6 * time.Minute, t: sample(volt(266)), want: out,
			check: func(t *testing.T, _ *domain.InverterState, evs []domain.InverterEvent) {
				if detail(t, evs, domain.EventGridVoltage, detailKind) != "high" || detail(t, evs, domain.EventGridVoltage, detailQuiet) != true {
					t.Errorf("details = %v", evs[0].Details)
				}
			}},
		{name: "the grid goes: the episode ends without a word", at: 6*time.Minute + s, t: sample(gridOff, volt(0)),
			want: []domain.EventType{domain.EventGridLost},
			check: func(t *testing.T, st *domain.InverterState, evs []domain.InverterEvent) {
				if v := detail(t, evs, domain.EventGridLost, detailVoltage); v != 266.0 {
					t.Errorf("voltage before the loss = %v", v)
				}
				if st.VoltageOut {
					t.Error("an episode outlives the grid")
				}
			}},
		{name: "back: the first half minute is not judged", at: 7 * time.Minute, t: sample(volt(180)), want: []domain.EventType{domain.EventGridRestored}},
		{name: "still settling", at: 7*time.Minute + 20*time.Second, t: sample(volt(180)), want: none},
		{name: "judged from then", at: 7*time.Minute + 30*time.Second, t: sample(volt(180)), want: out},
		{name: "an hour later the next one is told", at: 70 * time.Minute, t: sample(volt(221)), want: none},
	})
}

func TestEvaluate_MinuteVoltage(t *testing.T) {
	inv := testInverter()
	st := runScenario(t, inv, domain.MonitorConfig{}, nil, []step{
		{name: "a", at: 0, t: sample(volt(224))},
		{name: "b", at: 10 * time.Second, t: sample(volt(212))},
		{name: "c", at: 20 * time.Second, t: sample(volt(231))},
		{name: "off", at: 30 * time.Second, t: sample(gridOff, volt(0)), want: []domain.EventType{domain.EventGridLost}},
	})
	if st.MinuteVoltageMin != 212 || st.MinuteVoltageMax != 231 {
		t.Errorf("minute extremes = %v..%v", st.MinuteVoltageMin, st.MinuteVoltageMax)
	}
}

func TestMonitor_GridVoltage(t *testing.T) {
	cfg := fastConfig()
	cfg.VoltageSettle, cfg.VoltageCalm = time.Nanosecond, time.Nanosecond
	h := newHarness(t, cfg)
	h.addUser(7, 4242, domain.LangUK)
	drv := &fakeDriver{}
	drv.script(
		readResult{t: sample(volt(225))},
		readResult{t: sample(volt(226))},
		readResult{t: sample(volt(201))},
		readResult{t: sample(volt(188))},
		readResult{t: sample(volt(222))},
		readResult{t: sample(volt(223))},
		readResult{t: sample(volt(190))},
		readResult{t: sample(volt(189))},
		readResult{t: sample(volt(224))},
		readResult{t: sample(volt(224))},
	)
	inv := testInverter()
	h.addInverter(inv, drv)
	// Off by default: on for this home.
	_ = h.invs.SetAlert(t.Context(), inv.ID, domain.EventGridVoltage, true)
	_ = h.invs.SetAlert(t.Context(), inv.ID, domain.EventGridVoltageNormal, true)
	h.run(t)

	waitFor(t, waitTimeout, "events stored", func() bool { return len(h.events.list()) >= 4 })
	want := []domain.EventType{domain.EventGridVoltage, domain.EventGridVoltageNormal, domain.EventGridVoltage, domain.EventGridVoltageNormal}
	evs := h.events.list()
	if got := eventTypes(evs); len(got) < 4 || !equalTypes(got[:4], want) {
		t.Fatalf("journal = %v, want %v", got, want)
	}
	// The first episode is told, the second (soon after) journaled only.
	for i, notified := range []bool{true, true, false, false} {
		if evs[i].Notified != notified {
			t.Errorf("%d %s notified = %v, want %v", i, evs[i].Type, evs[i].Notified, notified)
		}
	}
	texts := h.texts()
	if len(texts) != 2 || texts[0] != "⚡ Напруга в мережі впала до 188 В (було 226 В) · Garage" ||
		texts[1] != "✅ Напруга в мережі знову в нормі, 223 В; поза нормою була менше хвилини, 188–201 В · Garage" {
		t.Errorf("messages = %q", texts)
	}
	// The history rows keep the extremes of their minute.
	h.states.mu.Lock()
	rows := h.states.history[inv.ID]
	h.states.mu.Unlock()
	seen := false
	for _, r := range rows {
		if r.GridVoltageMin > 0 && r.GridVoltageMax >= r.GridVoltageMin {
			seen = true
		}
	}
	if !seen {
		t.Errorf("no history row has the voltage extremes: %d rows", len(rows))
	}
}

func TestVoltageAlertsOffByDefault(t *testing.T) {
	d := domain.DefaultAlertSettings()
	if d[domain.EventGridVoltage] || d[domain.EventGridVoltageNormal] || !d[domain.EventGridLost] {
		t.Errorf("defaults = %v", d)
	}
}

func equalTypes(a, b []domain.EventType) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}
