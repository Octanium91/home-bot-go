package monitor

import (
	"context"
	"math"
	"reflect"
	"testing"
	"time"

	"github.com/Octanium91/home-bot-go/internal/domain"
)

// discharge is a history of one discharge, a row a minute from start: the
// charge falls from soc by drop percent while the lifetime counter (when
// counter > 0) grows by kwh, at the battery power watts.
func discharge(start time.Time, soc, drop int, counter, kwh float64, watts, minutes int) []domain.BatterySample {
	out := make([]domain.BatterySample, 0, minutes+1)
	for i := 0; i <= minutes; i++ {
		s := domain.BatterySample{
			At:     start.Add(time.Duration(i) * time.Minute),
			SOC:    soc - drop*i/minutes,
			PowerW: -watts,
		}
		if counter > 0 {
			s.DischargeKWh, s.HasCounter = counter+kwh*float64(i)/float64(minutes), true
		}
		out = append(out, s)
	}
	return out
}

func TestWhPerPercent(t *testing.T) {
	t0 := time.Date(2026, 10, 8, 10, 0, 0, 0, time.UTC)
	// Two outages as the history of the home has them: 16% gave 3.2 kWh, 10% 2.0 kWh.
	samples := append(discharge(t0, 100, 16, 7000, 3.2, 1100, 170), discharge(t0.Add(6*time.Hour), 100, 10, 7003.2, 2.0, 800, 140)...)
	if got, ok := whPerPercent(samples); !ok || math.Abs(got-200) > 0.5 {
		t.Errorf("from the counter = %.1f, %v", got, ok)
	}
	// A discharge of one percent is too coarse to count.
	noisy := append(append([]domain.BatterySample(nil), samples...), discharge(t0.Add(12*time.Hour), 100, 1, 7005.2, 1.0, 900, 60)...)
	if got, ok := whPerPercent(noisy); !ok || math.Abs(got-200) > 0.5 {
		t.Errorf("with a 1%% discharge = %.1f, %v", got, ok)
	}
	// Without the counter, the power over time: 1200 W for an hour, 6%.
	if got, ok := whPerPercent(discharge(t0, 100, 6, 0, 0, 1200, 60)); !ok || math.Abs(got-200) > 0.5 {
		t.Errorf("from the power = %.1f, %v", got, ok)
	}
	// Too little fall of the charge yet, or a battery nobody has.
	if _, ok := whPerPercent(discharge(t0, 100, 4, 7000, 0.8, 800, 60)); ok {
		t.Error("an estimate from 4%")
	}
	if _, ok := whPerPercent(discharge(t0, 100, 10, 7000, 0.001, 800, 60)); ok {
		t.Error("an estimate of 0.1 Wh a percent")
	}
	if _, ok := whPerPercent(nil); ok {
		t.Error("an estimate from nothing")
	}
}

// TestOutageForecast: the grid lost tells how long the battery will carry
// the house, from what one percent of it gave before; the history is read
// once in a while.
func TestOutageForecast(t *testing.T) {
	h := newHarness(t, fastConfig())
	now := time.Date(2026, 10, 12, 18, 0, 0, 0, time.UTC)
	h.states.setDischarges(1, append(discharge(now.Add(-72*time.Hour), 100, 16, 7000, 3.2, 1100, 170),
		discharge(now.Add(-48*time.Hour), 100, 10, 7003.2, 2.0, 800, 140)...))
	ctx := context.Background()

	ev := &domain.InverterEvent{Type: domain.EventGridLost, Details: map[string]any{}}
	h.mon.addOutageForecast(ctx, 1, sample(gridOff, soc(100), battery(-611), load(582)), ev, now)
	// 100% of 200 Wh over 611 W (the discharge, above the load): 32 h 44 min.
	if got := ev.Details[detailLeft]; got != 1960 {
		t.Errorf("forecast = %v minutes", got)
	}
	again := &domain.InverterEvent{Type: domain.EventOnBattery, Details: map[string]any{}}
	h.mon.addOutageForecast(ctx, 1, sample(gridOff, soc(50), battery(-2000), load(1900)), again, now.Add(time.Minute))
	if got := again.Details[detailLeft]; got != 300 || h.states.dischargeReads != 1 {
		t.Errorf("second forecast = %v minutes, %d reads of the history", got, h.states.dischargeReads)
	}

	for name, tel := range map[string]*domain.Telemetry{
		"an idle house":   sample(gridOff, soc(100), battery(-20), load(30)),
		"over a week":     sample(gridOff, soc(100), battery(-80), load(60)),
		"an empty sample": nil,
	} {
		ev := &domain.InverterEvent{Type: domain.EventGridLost, Details: map[string]any{}}
		h.mon.addOutageForecast(ctx, 1, tel, ev, now)
		if _, ok := ev.Details[detailLeft]; ok {
			t.Errorf("%s: a forecast %v", name, ev.Details[detailLeft])
		}
	}
	// The switch-over sample reads no load: the load the event carries
	// (the house before it) makes the forecast. 100% of 200 Wh over 500 W.
	ev = &domain.InverterEvent{Type: domain.EventGridLost, Details: map[string]any{detailLoadW: 500}}
	h.mon.addOutageForecast(ctx, 1, sample(gridOff, soc(100), battery(-20), load(0)), ev, now)
	if got := ev.Details[detailLeft]; got != 2400 {
		t.Errorf("forecast from the load of the event = %v minutes", got)
	}
	// No history of discharges: no forecast.
	ev = &domain.InverterEvent{Type: domain.EventGridLost, Details: map[string]any{}}
	h.mon.addOutageForecast(ctx, 2, sample(gridOff, soc(100), battery(-600)), ev, now)
	if _, ok := ev.Details[detailLeft]; ok {
		t.Error("a forecast without a history")
	}
}

// TestMonitor_OutageTellsTheForecast: the line of the grid lost says how
// long the battery lasts, and the journal keeps it.
func TestMonitor_OutageTellsTheForecast(t *testing.T) {
	h := newHarness(t, fastConfig())
	h.addUser(7, 4242, domain.LangUK)
	h.states.setDischarges(1, discharge(time.Now().Add(-24*time.Hour), 100, 16, 7000, 3.2, 1100, 170))
	drv := &fakeDriver{}
	drv.script(
		readResult{t: sample(soc(100), battery(20))},
		readResult{t: sample(gridOff, soc(100), battery(-611), load(582))},
	)
	h.addInverter(testInverter(), drv)
	h.run(t)

	waitFor(t, waitTimeout, "events stored", func() bool { return len(h.events.list()) >= 2 })
	if got, want := h.texts(), []string{"🔴 Зникло світло, дім працює від батареї: 100%, споживання 582 Вт, вистачить приблизно на 1 д 8 год · Garage"}; !reflect.DeepEqual(got, want) {
		t.Errorf("messages = %q, want %q", got, want)
	}
	for _, ev := range h.events.list() {
		if ev.Details[detailLeft] != 1960 {
			t.Errorf("%s journaled without the forecast: %v", ev.Type, ev.Details)
		}
	}
}

// TestEvaluate_BatteryFullTellsTheChargeTime: the full battery says how long
// the charge took since it began; a discharge in between starts it anew.
func TestEvaluate_BatteryFullTellsTheChargeTime(t *testing.T) {
	cfg := domain.MonitorConfig{}.WithDefaults()
	inv := testInverter()
	t0 := time.Date(2026, 10, 12, 10, 0, 0, 0, time.UTC)
	st, _ := Evaluate(nil, inv, sample(soc(90)), t0, cfg)
	st, _ = Evaluate(st, inv, sample(gridOff, soc(85), battery(-600)), t0.Add(time.Minute), cfg)
	st, evs := Evaluate(st, inv, sample(soc(85), battery(1500)), t0.Add(2*time.Minute), cfg)
	if len(evs) == 0 || st.ChargingSince == nil || !st.ChargingSince.Equal(t0.Add(2*time.Minute)) {
		t.Fatalf("charging: events %v, since %v", eventTypesOf(evs), st.ChargingSince)
	}
	// A discharge on the way starts the count again.
	st, _ = Evaluate(st, inv, sample(soc(90), battery(-300)), t0.Add(30*time.Minute), cfg)
	if st.ChargingSince != nil {
		t.Errorf("a discharge kept the charge start: %v", st.ChargingSince)
	}
	st, _ = Evaluate(st, inv, sample(soc(90), battery(1200)), t0.Add(40*time.Minute), cfg)
	st, evs = Evaluate(st, inv, sample(soc(100), battery(30)), t0.Add(40*time.Minute+135*time.Minute), cfg)
	var full *domain.InverterEvent
	for i := range evs {
		if evs[i].Type == domain.EventBatteryFull {
			full = &evs[i]
		}
	}
	if full == nil || full.Details[detailChargeMinutes] != 135 || st.ChargingSince != nil {
		t.Fatalf("full: %+v, since %v", full, st.ChargingSince)
	}
	tr := newTestTranslator(t)
	if got := alertText(tr, domain.LangUK, inv, st, full); got != "🔋 Батарею заряджено повністю за 2 год 15 хв · Garage" {
		t.Errorf("alert = %q", got)
	}
	if got := alertText(tr, domain.LangEN, inv, st, full); got != "🔋 The battery is full in 2 h 15 min · Garage" {
		t.Errorf("alert = %q", got)
	}
	// A state of an earlier version, without the start: no time.
	delete(full.Details, detailChargeMinutes)
	if got := alertText(tr, domain.LangRU, inv, st, full); got != "🔋 Батарея заряжена полностью · Garage" {
		t.Errorf("alert without the time = %q", got)
	}
}

// eventTypesOf lists the types of events.
func eventTypesOf(evs []domain.InverterEvent) []domain.EventType {
	out := make([]domain.EventType, 0, len(evs))
	for _, e := range evs {
		out = append(out, e.Type)
	}
	return out
}
