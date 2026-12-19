package monitor

import (
	"maps"
	"math"
	"time"

	"github.com/Octanium91/home-bot-go/internal/domain"
)

// Power thresholds used by the level rules. They filter out measurement noise
// around zero so that a battery floating at ±10 W is neither "charging" nor
// "discharging".
const (
	// dischargeThresholdW: battery power below this (negative) value counts as
	// discharging, which together with an absent grid means "on battery".
	dischargeThresholdW = -50
	// chargeThresholdW: battery power above this value counts as charging.
	chargeThresholdW = 50
	// generatorThresholdW: generator input above this value counts as running.
	generatorThresholdW = 100
)

// Detail keys written into domain.InverterEvent.Details. They are stable
// because they end up in the inverter_events JSONB column and are read back
// by the alert formatter.
const (
	detailSOC       = "soc"
	detailTempC     = "temp_c"
	detailPowerW    = "power_w"
	detailRatedW    = "rated_w"
	detailLoadW     = "load_w"
	detailPVW       = "pv_w"
	detailGrid      = "grid_present"
	detailThreshold = "threshold"
	detailSince     = "since"
	detailMinutes   = "minutes"
	detailLeft      = "minutes_left"
	// detailChargeMinutes is how long the charge of a cycle took.
	detailChargeMinutes = "charge_minutes"
	// The inverter found behind the logger (device_changed).
	detailModel      = "model"
	detailSerial     = "serial"
	detailOldSerial  = "old_serial"
	detailBelow      = "below_soc"
	detailOffMinutes = "off_minutes"
	detailError      = "error"
	detailErrors     = "consecutive_errors"
	// The voltage of the grid (grid_voltage, grid_voltage_normal; the last
	// one before the grid was lost in grid_lost): the sample, the last one
	// within the norm, "low" or "high", the extremes of the episode, and
	// whether it is journaled only.
	detailVoltage = "voltage_v"
	detailBefore  = "before_v"
	detailKind    = "kind"
	detailVMin    = "min_v"
	detailVMax    = "max_v"
	detailQuiet   = "quiet"
	detailHz      = "frequency_hz"
	detailOffS    = "off_s"
	detailBackS   = "back_s"
)

// relayVoltage is the grid's voltage above which the inverter letting go of
// the grid is its own doing (EventGridRelayOff), not the grid gone: the
// same bound the drivers count the grid present by.
const relayVoltage = 100.0

// Evaluate feeds one successful telemetry sample through the telemetry FSM.
//
// It is a pure function: prev and t are never mutated, the returned state is
// a fresh copy and no I/O happens. now is the wall-clock time of the sample
// (the caller's clock, not t.TakenAt, so that tests can drive time).
//
// Level states (grid present, on battery, charging, ...) are always
// recomputed from the sample. Edge events are only reported when
// prev.Initialized is true: the very first sample after a fresh start would
// otherwise produce a burst of "grid restored / charging started / PV
// started" messages. Prolonged-condition timers (overheat, full load, PV
// stop debounce) do start on that first sample so a restart never delays
// them; the caller persists the state after every sample for the same reason.
//
// The offline / online rules live in EvaluateFailure and the connectivity
// branch below; they are driven by the failure counter rather than by a
// telemetry level and are therefore not subject to first-sample suppression.
//
// cfg must already have its defaults applied (MonitorConfig.WithDefaults).
func Evaluate(prev *domain.InverterState, inv *domain.Inverter, t *domain.Telemetry, now time.Time, cfg domain.MonitorConfig) (*domain.InverterState, []domain.InverterEvent) {
	next := cloneState(prev, inv.ID)
	emit := next.Initialized
	var events []domain.InverterEvent
	fire := func(e domain.EventType, details map[string]any) {
		events = append(events, domain.InverterEvent{
			InverterID: inv.ID,
			Type:       e,
			OccurredAt: now,
			Details:    details,
		})
	}

	// --- Connectivity -----------------------------------------------------
	// "online" fires on the first success after the "offline" alert went
	// out. This is independent of Initialized: a device that was unreachable
	// right after onboarding and then answers for the first time is
	// genuinely "back online".
	wasOffline := next.OfflineAlerted
	next.Online = true
	next.ConsecutiveErrors = 0
	next.LastError = ""
	next.FailingSince, next.OfflineAlerted = nil, false
	// The previous successful read bounds the time this sample covers in the
	// battery drain window.
	prevSeen := next.LastSeenAt
	seen := now
	next.LastSeenAt = &seen
	next.Last = cloneTelemetry(t)
	// The lifetime energy counters that disagree with their last accepted
	// readings stay out of the sample, and so out of the history.
	next.Last.Energy, next.Counters = acceptEnergy(next.Counters, t.Energy, now, ratedPower(inv, t))
	next.Initialized = true
	next.UpdatedAt = now
	if wasOffline {
		fire(domain.EventOnline, map[string]any{detailSOC: t.BatterySOC})
	}

	// --- Grid -------------------------------------------------------------
	gridPresent := t.GridPresent
	if emit && next.GridPresent && !gridPresent {
		details := map[string]any{
			detailSOC:    t.BatterySOC,
			detailLoadW:  homeLoad(prev, t),
			detailPowerW: t.BatteryPowerW,
		}
		// The voltage just before: a sag the inverter left the grid for
		// shows here.
		if prev != nil && prev.Last != nil && prev.Last.GridVoltage > 0 {
			details[detailVoltage] = round1(prev.Last.GridVoltage)
		}
		fire(domain.EventGridLost, details)
	}
	if emit && !next.GridPresent && gridPresent {
		details := map[string]any{
			detailSOC:    t.BatterySOC,
			detailPowerW: t.GridPowerW,
		}
		// How long the grid was gone, for the history of the journal; the
		// drain section below has not cleared OffGridSince yet.
		if next.OffGridSince != nil {
			details[detailOffMinutes] = int(now.Sub(*next.OffGridSince) / time.Minute)
		}
		fire(domain.EventGridRestored, details)
	}
	if gridPresent && (!next.GridPresent || next.GridBackAt == nil) {
		back := now
		next.GridBackAt = &back
	}
	next.GridPresent = gridPresent
	evaluateRelay(next, t, now, emit, fire)
	for _, ev := range evaluateVoltage(next, t, now, cfg, emit) {
		fire(ev.Type, ev.Details)
	}

	// --- On battery -------------------------------------------------------
	onBattery := !gridPresent && t.BatteryPowerW < dischargeThresholdW
	if emit && !next.OnBattery && onBattery {
		fire(domain.EventOnBattery, map[string]any{
			detailSOC:    t.BatterySOC,
			detailPowerW: -t.BatteryPowerW, // discharge watts as a positive number
			detailLoadW:  homeLoad(prev, t),
		})
	}
	next.OnBattery = onBattery

	// --- Battery low (with hysteresis) --------------------------------------
	// Once low, the state stays low until SOC climbs back above
	// threshold + hysteresis; this stops a battery hovering around the
	// threshold from alerting on every poll. A zero threshold disables the rule.
	low := false
	if inv.BatteryLowPct > 0 {
		if next.BatteryLow {
			low = t.BatterySOC < inv.BatteryLowPct+cfg.BatteryLowHysteresisPct
		} else {
			low = t.BatterySOC < inv.BatteryLowPct
		}
	}
	if emit && !next.BatteryLow && low {
		fire(domain.EventBatteryLow, map[string]any{
			detailSOC:       t.BatterySOC,
			detailThreshold: inv.BatteryLowPct,
			detailPowerW:    t.BatteryPowerW,
		})
	}
	next.BatteryLow = low

	// --- Battery drain forecast (outage: once, repeated below DrainLowSOC) --
	// While the grid is absent the battery use of the last DrainWindow is
	// kept per minute. Once the outage lasted that long and the average of
	// the window went above DrainMinWatts, the forecast waits DrainSettle
	// (5 min) and goes out if the average is still above and the house
	// takes more than the limit right now (the last two minutes): with the
	// power of the last five, the house's pace (told the moment it crossed, the average was
	// always a hair above the limit; a kettle long switched off keeps the
	// average up but drains nothing now). It is repeated once with fresh figures
	// when the SOC falls below DrainLowSOC, whatever the drain is by then.
	// Both re-arm only after the grid is back and the battery recharged to
	// DrainRearmSOC.
	if gridPresent {
		next.OffGridSince = nil
		next.DrainOverSince = nil
		next.DrainWindow = nil
		if t.BatterySOC >= cfg.DrainRearmSOC {
			next.DrainAlerted = false
			next.DrainLowAlerted = false
		}
	} else {
		if next.OffGridSince == nil {
			since := now
			next.OffGridSince = &since
		}
		next.DrainWindow = recordDrain(next.DrainWindow, prevSeen, now, t, cfg)
		avg, measured := drainAverage(next.DrainWindow, cfg)
		low := t.BatterySOC < cfg.DrainLowSOC
		over := measured && now.Sub(*next.OffGridSince) >= cfg.DrainWindow && avg > float64(cfg.DrainMinWatts)
		switch {
		case !over:
			next.DrainOverSince = nil
		case next.DrainOverSince == nil:
			at := now
			next.DrainOverSince = &at
		}
		// The pace of the last DrainSettle: a heavy load that already went
		// (a kettle) keeps the window's average up for half an hour, but
		// the battery no longer drains fast.
		recent, recentOK := drainRecent(next.DrainWindow, now, cfg.DrainSettle)
		// The house still takes that much right now (the last two minutes):
		// the tail of a short peak is in the last five, not in these.
		pace, paceOK := drainRecent(next.DrainWindow, now, drainNowSpan)
		var (
			details    map[string]any
			recentSpan time.Duration
		)
		switch {
		case !emit || !measured:
		case !next.DrainAlerted && over && now.Sub(*next.DrainOverSince) >= cfg.DrainSettle &&
			recentOK && paceOK && pace > float64(cfg.DrainMinWatts):
			next.DrainAlerted = true
			// Already below DrainLowSOC: this alert shows it, no repeat.
			next.DrainLowAlerted = low
			// The pace of the last minutes, not the window's mean.
			avg, recentSpan = recent, cfg.DrainSettle
			details = map[string]any{detailThreshold: cfg.DrainMinWatts}
		case next.DrainAlerted && !next.DrainLowAlerted && low:
			next.DrainLowAlerted = true
			details = map[string]any{detailBelow: cfg.DrainLowSOC}
		}
		if details != nil {
			details[detailPowerW] = int(math.Round(avg))
			details[detailSOC] = t.BatterySOC
			details[detailMinutes] = drainSpanMinutes(next.DrainWindow, now, cfg)
			if recentSpan > 0 {
				details[detailMinutes] = int(math.Round(recentSpan.Minutes()))
			}
			if left, ok := drainMinutesLeft(next.DrainWindow, now, t.BatterySOC); ok {
				details[detailLeft] = left
			}
			fire(domain.EventBatteryDrain, details)
		}
	}

	// --- Battery cycle: discharge, charging, full ---------------------------
	// The inverter tops up a full battery every few hours (a few hundred
	// watts at 100% for some minutes); that is no news. The charging is told
	// only after the battery gave power (the house ran on it, with or
	// without the grid), while it is below 100%, and the full battery only
	// at the end of that charge. A battery that reads full otherwise just
	// ends the cycle: after an outage too short to move the SOC, or a charge
	// that went by while the inverter was not read.
	charging := t.BatteryPowerW > chargeThresholdW
	full := t.BatterySOC >= 100
	switch {
	case t.BatteryPowerW < dischargeThresholdW:
		next.Cycle, next.ChargingSince = domain.CycleDischarged, nil
	case full:
		if emit && next.Cycle == domain.CycleCharging {
			details := map[string]any{detailSOC: t.BatterySOC}
			if next.ChargingSince != nil {
				details[detailChargeMinutes] = int(now.Sub(*next.ChargingSince) / time.Minute)
			}
			fire(domain.EventBatteryFull, details)
		}
		next.Cycle, next.ChargingSince = domain.CycleIdle, nil
	case charging && next.Cycle == domain.CycleDischarged:
		if emit {
			fire(domain.EventChargingStarted, map[string]any{
				detailSOC:    t.BatterySOC,
				detailPowerW: t.BatteryPowerW,
				detailPVW:    t.PVPowerW,
				detailGrid:   gridPresent,
			})
		}
		since := now
		next.Cycle, next.ChargingSince = domain.CycleCharging, &since
	}
	next.Charging = charging
	next.BatteryFull = full

	// --- Generator --------------------------------------------------------
	gen := t.GenPowerW > generatorThresholdW
	if emit && !next.GeneratorRunning && gen {
		fire(domain.EventGeneratorStarted, map[string]any{
			detailPowerW: t.GenPowerW,
			detailSOC:    t.BatterySOC,
		})
	}
	next.GeneratorRunning = gen

	// --- PV start / debounced stop ------------------------------------------
	producing := t.PVPowerW > cfg.PVStartWatts
	switch {
	case producing:
		if emit && !next.PVProducing {
			fire(domain.EventPVStarted, map[string]any{detailPVW: t.PVPowerW})
		}
		next.PVProducing = true
		next.PVStoppedSince = nil
		// Panels are there once the sun gave power for SolarConfirm on end;
		// a lone reading is not enough. Told whatever the first sample.
		if !next.Solar {
			if next.SolarFrom == nil {
				since := now
				next.SolarFrom = &since
			}
			if now.Sub(*next.SolarFrom) >= cfg.SolarConfirm {
				fire(domain.EventSolarFound, map[string]any{
					detailPVW:     t.PVPowerW,
					detailSince:   next.SolarFrom.Format(time.RFC3339),
					detailMinutes: int(now.Sub(*next.SolarFrom) / time.Minute),
				})
				next.Solar, next.SolarFrom = true, nil
			}
		}
	case next.PVProducing:
		// Panels were producing and are now below the threshold: start (or
		// continue) the debounce window. Clouds passing for a few minutes
		// clear the timer through the "producing" branch above.
		next.SolarFrom = nil
		if next.PVStoppedSince == nil {
			since := now
			next.PVStoppedSince = &since
		}
		if now.Sub(*next.PVStoppedSince) >= cfg.PVStopDebounce {
			if emit {
				fire(domain.EventPVStopped, map[string]any{
					detailPVW:     t.PVPowerW,
					detailSince:   next.PVStoppedSince.Format(time.RFC3339),
					detailMinutes: int(now.Sub(*next.PVStoppedSince) / time.Minute),
				})
			}
			next.PVProducing = false
			next.PVStoppedSince = nil
		}
	default:
		next.PVProducing = false
		next.PVStoppedSince = nil
		next.SolarFrom = nil
	}

	// --- Overheat (prolonged, fires once, re-arms with hysteresis) ----------
	if inv.OverheatTempC > 0 {
		hot := t.TempC > inv.OverheatTempC
		if hot {
			if next.OverheatSince == nil {
				since := now
				next.OverheatSince = &since
			}
			elapsed := now.Sub(*next.OverheatSince)
			if !next.OverheatAlerted && elapsed >= cfg.ProlongedDuration && emit {
				next.OverheatAlerted = true
				fire(domain.EventOverheat, map[string]any{
					detailTempC:     t.TempC,
					detailThreshold: inv.OverheatTempC,
					detailSince:     next.OverheatSince.Format(time.RFC3339),
					detailMinutes:   int(elapsed / time.Minute),
				})
			}
		} else {
			// Any dip below the threshold restarts the window; the alert
			// itself only re-arms once the device cooled by the hysteresis
			// margin, so it cannot fire twice for one hot spell.
			next.OverheatSince = nil
			if next.OverheatAlerted && t.TempC < inv.OverheatTempC-cfg.OverheatHysteresisC {
				next.OverheatAlerted = false
			}
		}
	} else {
		next.OverheatSince = nil
		next.OverheatAlerted = false
	}

	// --- Full load (prolonged, fires once, re-arms with hysteresis) --------
	// output is what the inverter itself converts (outputPower), so a grid
	// passing the house load through in bypass never counts as full load.
	rated := ratedPower(inv, t)
	output := outputPower(t)
	if rated > 0 {
		loaded := float64(output) >= cfg.FullLoadRatio*float64(rated)
		if loaded {
			if next.FullLoadSince == nil {
				since := now
				next.FullLoadSince = &since
			}
			elapsed := now.Sub(*next.FullLoadSince)
			if !next.FullLoadAlerted && elapsed >= cfg.ProlongedDuration && emit {
				next.FullLoadAlerted = true
				fire(domain.EventFullLoad, map[string]any{
					detailPowerW:  output,
					detailRatedW:  rated,
					detailSince:   next.FullLoadSince.Format(time.RFC3339),
					detailMinutes: int(elapsed / time.Minute),
				})
			}
		} else {
			// As with overheat: any dip restarts the window, but the alert only
			// re-arms once the output fell by the hysteresis margin, so a load
			// hovering around the threshold does not alert on every swing.
			next.FullLoadSince = nil
			if next.FullLoadAlerted && float64(output) < (cfg.FullLoadRatio-cfg.FullLoadHysteresisRatio)*float64(rated) {
				next.FullLoadAlerted = false
			}
		}
	} else {
		// Nominal power unknown: the rule is disabled rather than guessed.
		next.FullLoadSince = nil
		next.FullLoadAlerted = false
	}

	return next, events
}

// EvaluateFailure records one failed read. After cfg.OfflineAfterErrors
// consecutive failures the inverter is marked offline; once it has not
// answered for cfg.OfflineAlertAfter (since it was last seen, or since the
// failures began when it never was) a single "offline" event is produced
// with how many minutes that is. Further failures only bump the counter.
// Prolonged timers are deliberately left untouched: a lost connection does
// not mean the inverter cooled down.
//
// Like Evaluate it never mutates prev and performs no I/O.
func EvaluateFailure(prev *domain.InverterState, inv *domain.Inverter, err error, now time.Time, cfg domain.MonitorConfig) (*domain.InverterState, []domain.InverterEvent) {
	next := cloneState(prev, inv.ID)
	next.ConsecutiveErrors++
	if err != nil {
		next.LastError = err.Error()
	} else {
		next.LastError = "read failed"
	}
	next.UpdatedAt = now
	if next.FailingSince == nil {
		since := now
		next.FailingSince = &since
	}
	if next.ConsecutiveErrors < cfg.OfflineAfterErrors {
		return next, nil
	}
	next.Online = false
	since := *next.FailingSince
	if next.LastSeenAt != nil && next.LastSeenAt.Before(since) {
		since = *next.LastSeenAt
	}
	var events []domain.InverterEvent
	if !next.OfflineAlerted && now.Sub(since) >= cfg.OfflineAlertAfter {
		next.OfflineAlerted = true
		events = append(events, domain.InverterEvent{
			InverterID: inv.ID,
			Type:       domain.EventOffline,
			OccurredAt: now,
			Details: map[string]any{
				detailError:   next.LastError,
				detailErrors:  next.ConsecutiveErrors,
				detailMinutes: int(now.Sub(since) / time.Minute),
			},
		})
	}
	return next, events
}

// ratedPower returns the nominal power to use for the full-load rule: the
// configured value wins (it may have been typed by the user when registers
// are unreadable), otherwise the value the device reports; 0 means unknown.
func ratedPower(inv *domain.Inverter, t *domain.Telemetry) int {
	if inv.RatedPowerW > 0 {
		return inv.RatedPowerW
	}
	if t.RatedPowerW > 0 {
		return t.RatedPowerW
	}
	return 0
}

// rawInverterPowerKey is the name under which drivers record the decoded
// inverter output register in Telemetry.Raw. Drivers name the Raw entry that
// feeds a Telemetry field after that field's JSON tag, so this equals the tag
// of Telemetry.InverterPowerW. Its presence tells "the register was read and
// the inverter is idle" apart from "the profile has no such register".
const rawInverterPowerKey = "inverter_power_w"

// outputPower returns the AC output the inverter is delivering, which is
// what the full-load rule compares against the nominal power.
//
// A non-zero reading is authoritative. A zero reading is kept as zero when
// the register was actually decoded: a grid-tied hybrid in bypass reports
// 0 W while the whole house load is served from the grid, and that load must
// not be mistaken for inverter output. Only when the profile does not expose
// the register at all is the output estimated from the AC side as load minus
// grid import (export counts as inverter output), floored at zero.
func outputPower(t *domain.Telemetry) int {
	if t.InverterPowerW != 0 {
		return t.InverterPowerW
	}
	if _, ok := t.Raw[rawInverterPowerKey]; ok {
		return 0
	}
	est := t.LoadPowerW - t.GridPowerW
	if est < 0 {
		est = 0
	}
	return est
}

// recordDrain adds the battery discharge of one off-grid sample to the
// per-minute window and drops minutes older than cfg.DrainWindow. The sample
// stands for the time since the previous successful read, capped at two poll
// intervals so that a gap in the readings is neither guessed nor credited.
func recordDrain(window []domain.DrainSample, prevSeen *time.Time, now time.Time, t *domain.Telemetry, cfg domain.MonitorConfig) []domain.DrainSample {
	if n := len(window); n == 0 || !window[n-1].At.Truncate(time.Minute).Equal(now.Truncate(time.Minute)) {
		window = append(window, domain.DrainSample{At: now, SOC: t.BatterySOC})
	}
	if prevSeen != nil {
		dt := now.Sub(*prevSeen)
		if limit := 2 * cfg.PollInterval; dt > limit {
			dt = limit
		}
		if dt > 0 {
			last := &window[len(window)-1]
			if discharge := -t.BatteryPowerW; discharge > 0 {
				last.Wh += float64(discharge) * dt.Hours()
			}
			last.Secs += dt.Seconds()
		}
	}
	cutoff := now.Add(-cfg.DrainWindow)
	i := 0
	for i < len(window) && window[i].At.Before(cutoff) {
		i++
	}
	return window[i:]
}

// drainAverage returns the mean battery discharge of the window in watts. It
// reports false while the readings cover less than half of the window, so a
// mostly unreachable inverter does not produce a forecast from a few samples.
func drainAverage(window []domain.DrainSample, cfg domain.MonitorConfig) (float64, bool) {
	var wh, secs float64
	for _, s := range window {
		wh += s.Wh
		secs += s.Secs
	}
	if secs <= 0 || secs < cfg.DrainWindow.Seconds()/2 {
		return 0, false
	}
	return wh * 3600 / secs, true
}

// drainNowSpan is how much of the end of the window counts as the house's
// load right now, for the drain forecast.
const drainNowSpan = 2 * time.Minute

// drainRecent returns the mean battery discharge of the minutes of the
// window within span before now, false without readings in them.
func drainRecent(window []domain.DrainSample, now time.Time, span time.Duration) (float64, bool) {
	var wh, secs float64
	cutoff := now.Add(-span)
	for _, s := range window {
		if s.At.After(cutoff) {
			wh += s.Wh
			secs += s.Secs
		}
	}
	if secs <= 0 {
		return 0, false
	}
	return wh * 3600 / secs, true
}

// drainSpanMinutes returns how many minutes the window covers, rounded and at
// most cfg.DrainWindow: a repeat early in a later outage may see less.
func drainSpanMinutes(window []domain.DrainSample, now time.Time, cfg domain.MonitorConfig) int {
	span := cfg.DrainWindow
	if len(window) > 0 {
		if s := now.Sub(window[0].At); s < span {
			span = s
		}
	}
	return int(math.Round(span.Minutes()))
}

// drainMinutesLeft projects when the battery runs empty at the pace the SOC
// fell over the window, rounded to ten minutes. It reports false when the SOC
// did not fall (a large battery and a short window), as no pace can be told.
func drainMinutesLeft(window []domain.DrainSample, now time.Time, soc int) (int, bool) {
	if len(window) == 0 {
		return 0, false
	}
	first := window[0]
	drop := first.SOC - soc
	elapsed := now.Sub(first.At).Minutes()
	if drop <= 0 || elapsed <= 0 {
		return 0, false
	}
	left := int(math.Round(float64(soc)*elapsed/float64(drop)/10)) * 10
	if left < 10 {
		left = 10
	}
	return left, true
}

// cloneState returns a deep copy of prev (or a fresh state for inverterID when
// prev is nil) so that evaluation never aliases the caller's value.
func cloneState(prev *domain.InverterState, inverterID int64) *domain.InverterState {
	if prev == nil {
		return &domain.InverterState{InverterID: inverterID}
	}
	cp := *prev
	cp.InverterID = inverterID
	cp.LastSeenAt = cloneTime(prev.LastSeenAt)
	cp.FailingSince = cloneTime(prev.FailingSince)
	cp.OverheatSince = cloneTime(prev.OverheatSince)
	cp.FullLoadSince = cloneTime(prev.FullLoadSince)
	cp.PVStoppedSince = cloneTime(prev.PVStoppedSince)
	cp.SolarFrom = cloneTime(prev.SolarFrom)
	cp.OffGridSince = cloneTime(prev.OffGridSince)
	cp.DrainOverSince = cloneTime(prev.DrainOverSince)
	cp.ChargingSince = cloneTime(prev.ChargingSince)
	cp.GridBackAt = cloneTime(prev.GridBackAt)
	cp.VoltageSince = cloneTime(prev.VoltageSince)
	cp.VoltageCalmSince = cloneTime(prev.VoltageCalmSince)
	cp.VoltageToldAt = cloneTime(prev.VoltageToldAt)
	cp.RelayOffAt = cloneTime(prev.RelayOffAt)
	if prev.DrainWindow != nil {
		cp.DrainWindow = append(make([]domain.DrainSample, 0, len(prev.DrainWindow)), prev.DrainWindow...)
	}
	if prev.Counters != nil {
		cp.Counters = make(map[domain.EnergyCounter]domain.CounterBase, len(prev.Counters))
		for c, b := range prev.Counters {
			b.Off = cloneTime(b.Off)
			cp.Counters[c] = b
		}
	}
	cp.LastHistoryAt = cloneTime(prev.LastHistoryAt)
	cp.Last = cloneTelemetry(prev.Last)
	return &cp
}

// cloneTime copies an optional timestamp.
func cloneTime(t *time.Time) *time.Time {
	if t == nil {
		return nil
	}
	cp := *t
	return &cp
}

// cloneTelemetry copies a sample including its Raw map.
func cloneTelemetry(t *domain.Telemetry) *domain.Telemetry {
	if t == nil {
		return nil
	}
	cp := *t
	if t.Raw != nil {
		cp.Raw = make(map[string]float64, len(t.Raw))
		for k, v := range t.Raw {
			cp.Raw[k] = v
		}
	}
	cp.Energy = maps.Clone(t.Energy)
	return &cp
}

// Checks of the lifetime energy counters (acceptEnergy).
const (
	// energyRateFloorW is the least power the counters may be credited with
	// between two readings: the grid feeds the house through the inverter
	// beyond what the inverter itself converts.
	energyRateFloorW = 30000
	// energySlackKWh covers the counters' 0.1 kWh steps.
	energySlackKWh = 0.2
	// counterResync is how long a counter may disagree with its last
	// accepted reading before it is taken as it is (a device reset or
	// replaced).
	counterResync = time.Hour
)

// acceptEnergy checks the lifetime energy counters of a sample against their
// last accepted readings (base) and returns the plausible ones with the new
// base. A counter only grows, and no faster than the house can move energy
// (energyRateFloorW, or three times the rated power when that is more): a
// reading below the base or beyond that since is a glitch and left out, so
// that the daily energy built from the history stays sound. A counter that
// disagrees for counterResync is taken as it is. Counters missing from the
// sample keep their base.
func acceptEnergy(base map[domain.EnergyCounter]domain.CounterBase, readings map[domain.EnergyCounter]float64, now time.Time, ratedW int) (map[domain.EnergyCounter]float64, map[domain.EnergyCounter]domain.CounterBase) {
	if len(readings) == 0 {
		return nil, base
	}
	limitKW := math.Max(energyRateFloorW, 3*float64(ratedW)) / 1000
	accepted := make(map[domain.EnergyCounter]float64, len(readings))
	next := make(map[domain.EnergyCounter]domain.CounterBase, len(base)+len(readings))
	for c, b := range base {
		next[c] = b
	}
	for c, v := range readings {
		b, known := base[c]
		ok := !known
		if known {
			most := b.KWh + limitKW*now.Sub(b.At).Hours() + energySlackKWh
			ok = (v >= b.KWh && v <= most) || (b.Off != nil && now.Sub(*b.Off) >= counterResync)
		}
		if ok {
			accepted[c] = v
			next[c] = domain.CounterBase{KWh: v, At: now}
			continue
		}
		off := now
		if b.Off != nil {
			off = *b.Off
		}
		next[c] = domain.CounterBase{KWh: b.KWh, At: b.At, Off: &off}
	}
	if len(accepted) == 0 {
		accepted = nil
	}
	return accepted, next
}

// evaluateVoltage follows the voltage of the grid on st (already the next
// state, with the grid of this sample), returning the events to fire (their
// type and details only). Without the grid there is no voltage to judge:
// an episode going on ends without a word (the outage is told), and the
// first MonitorConfig.VoltageSettle after the grid came back is not judged.
// An episode opens on two samples in a row out of the norm, or one beyond
// it by VoltageFar, and ends once the voltage stayed within the norm minus
// VoltageHysteresis for VoltageCalm. One opening within VoltageAlertEvery
// of the last told one is quiet: journaled only, and so is its end.
func evaluateVoltage(st *domain.InverterState, t *domain.Telemetry, now time.Time, cfg domain.MonitorConfig, emit bool) []domain.InverterEvent {
	v := t.GridVoltage
	if !t.GridPresent || v <= 0 {
		st.VoltageOutCount = 0
		st.VoltageOut, st.VoltageSince, st.VoltageCalmSince = false, nil, nil
		st.VoltageMin, st.VoltageMax = 0, 0
		if !t.GridPresent {
			st.GridBackAt = nil
		}
		return nil
	}
	if st.MinuteVoltageMin == 0 || v < st.MinuteVoltageMin {
		st.MinuteVoltageMin = v
	}
	if v > st.MinuteVoltageMax {
		st.MinuteVoltageMax = v
	}
	if st.GridBackAt != nil && now.Sub(*st.GridBackAt) < cfg.VoltageSettle {
		return nil
	}
	low, high := v < cfg.VoltageLow, v > cfg.VoltageHigh
	var events []domain.InverterEvent
	if !st.VoltageOut {
		if !low && !high {
			st.VoltageOutCount = 0
			st.VoltageMin, st.VoltageMax = 0, 0
			st.VoltageBefore = round1(v)
			return nil
		}
		st.VoltageOutCount++
		// The extremes count from the first sample out of the norm.
		if st.VoltageOutCount == 1 {
			st.VoltageMin, st.VoltageMax = v, v
		} else {
			st.VoltageMin, st.VoltageMax = math.Min(st.VoltageMin, v), math.Max(st.VoltageMax, v)
		}
		far := v < cfg.VoltageLow-cfg.VoltageFar || v > cfg.VoltageHigh+cfg.VoltageFar
		if (st.VoltageOutCount < 2 && !far) || !emit {
			// The first sample after a start opens nothing (as no edge
			// event comes from it); the next one may.
			return nil
		}
		since := now
		st.VoltageOut, st.VoltageSince, st.VoltageCalmSince = true, &since, nil
		st.VoltageQuiet = st.VoltageToldAt != nil && now.Sub(*st.VoltageToldAt) < cfg.VoltageAlertEvery
		if !st.VoltageQuiet {
			st.VoltageToldAt = &since
		}
		kind := "low"
		if high {
			kind = "high"
		}
		details := map[string]any{detailVoltage: round1(v), detailKind: kind, detailQuiet: st.VoltageQuiet}
		if st.VoltageBefore > 0 {
			details[detailBefore] = st.VoltageBefore
		}
		return append(events, domain.InverterEvent{Type: domain.EventGridVoltage, Details: details})
	}
	calm := v >= cfg.VoltageLow+cfg.VoltageHysteresis && v <= cfg.VoltageHigh-cfg.VoltageHysteresis
	if !calm {
		// The extremes of the episode are of its samples not calm yet.
		st.VoltageMin, st.VoltageMax = math.Min(st.VoltageMin, v), math.Max(st.VoltageMax, v)
		st.VoltageCalmSince = nil
		return nil
	}
	if st.VoltageCalmSince == nil {
		at := now
		st.VoltageCalmSince = &at
	}
	if now.Sub(*st.VoltageCalmSince) < cfg.VoltageCalm {
		return nil
	}
	details := map[string]any{
		detailVoltage: round1(v),
		detailVMin:    round1(st.VoltageMin),
		detailVMax:    round1(st.VoltageMax),
		detailMinutes: int(st.VoltageCalmSince.Sub(*st.VoltageSince) / time.Minute),
		detailSince:   st.VoltageSince.Format(time.RFC3339),
		detailQuiet:   st.VoltageQuiet,
	}
	st.VoltageOut, st.VoltageSince, st.VoltageCalmSince, st.VoltageOutCount = false, nil, nil, 0
	st.VoltageMin, st.VoltageMax = 0, 0
	st.VoltageBefore = round1(v)
	return append(events, domain.InverterEvent{Type: domain.EventGridVoltageNormal, Details: details})
}

// round1 rounds a voltage to 0.1 V.
func round1(v float64) float64 { return math.Round(v*10) / 10 }

// evaluateRelay follows whether the inverter holds the grid
// (Telemetry.Relay): letting go of it while the voltage is there is
// EventGridRelayOff (the grid stays present for the bot: the inverter found
// it out of its limits), taking it again EventGridRelayOn with how long
// after it let go or after the grid came back. An inverter that does not
// tell is left alone.
func evaluateRelay(st *domain.InverterState, t *domain.Telemetry, now time.Time, emit bool,
	fire func(domain.EventType, map[string]any)) {
	on, known := t.Relay()
	if !known {
		st.RelayKnown, st.RelayOffAt = false, nil
		return
	}
	if emit && st.RelayKnown && on != st.RelayOn {
		details := map[string]any{detailVoltage: round1(t.GridVoltage)}
		if t.GridFrequencyHz > 0 {
			details[detailHz] = math.Round(t.GridFrequencyHz*100) / 100
		}
		switch {
		case !on && t.GridVoltage > relayVoltage:
			off := now
			st.RelayOffAt = &off
			fire(domain.EventGridRelayOff, details)
		case on:
			switch {
			case st.RelayOffAt != nil:
				details[detailOffS] = int(now.Sub(*st.RelayOffAt) / time.Second)
			case st.GridBackAt != nil:
				details[detailBackS] = int(now.Sub(*st.GridBackAt) / time.Second)
			}
			fire(domain.EventGridRelayOn, details)
		}
	}
	if on || t.GridVoltage <= relayVoltage {
		// Taken again, or the grid itself gone: not the inverter's doing.
		st.RelayOffAt = nil
	}
	st.RelayKnown, st.RelayOn = true, on
}

// homeLoad is the load of the home a grid_lost or on_battery tells. The
// sample taken while the inverter switches over reads no load at all; the
// home did not stop then, so its load is the one of the sample before.
func homeLoad(prev *domain.InverterState, t *domain.Telemetry) int {
	if t.LoadPowerW <= 0 && prev != nil && prev.Last != nil && prev.Last.LoadPowerW > 0 {
		return prev.Last.LoadPowerW
	}
	return t.LoadPowerW
}
