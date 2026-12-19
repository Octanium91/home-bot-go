package monitor

import (
	"context"
	"math"
	"time"

	"github.com/Octanium91/home-bot-go/internal/domain"
)

// capacity.go projects, as the grid goes, how long the battery will carry
// the house: before its charge has fallen there is no pace to measure (the
// drain forecast comes later), so the energy one percent of the charge gave
// in the discharges of the history is what it goes by, at the power the
// house takes now.

const (
	// capacityHistory is how far back the discharges are looked at;
	// capacityRefresh how long one estimate is kept.
	capacityHistory = 30 * 24 * time.Hour
	capacityRefresh = 6 * time.Hour
	// runGap splits the history into discharges: rows further apart belong
	// to different ones.
	runGap = 5 * time.Minute
	// minRunDrop is the fall of the charge a discharge counts with (one
	// percent is a step of the reading, too coarse); minTotalDrop what all of
	// them must add up to before an estimate is told.
	minRunDrop   = 2
	minTotalDrop = 5
	// minWhPerPct and maxWhPerPct bound a believable estimate: a battery of
	// 0.5 to 200 kWh.
	minWhPerPct = 5
	maxWhPerPct = 2000
	// minForecastLoadW is the least power a forecast is made for (an idle
	// house gives no believable time); maxForecast the longest one told.
	minForecastLoadW = 50
	maxForecast      = 7 * 24 * time.Hour
)

// capacityEstimate is the energy of one percent of the charge of an
// inverter's battery, learnt at a time.
type capacityEstimate struct {
	whPerPct float64
	ok       bool
	at       time.Time
}

// whPerPercent learns from the history rows of a battery giving power the
// energy one percent of its charge gives, in Wh: the energy of the
// discharges (the lifetime counter of the inverter when it reports one, the
// battery power over time otherwise) over the charge they took. false while
// the history has too little of it.
func whPerPercent(samples []domain.BatterySample) (float64, bool) {
	var energy float64
	drop := 0
	start := 0
	for i := 1; i <= len(samples); i++ {
		if i < len(samples) && samples[i].At.Sub(samples[i-1].At) <= runGap {
			continue
		}
		run := samples[start:i]
		start = i
		first, last := run[0], run[len(run)-1]
		d := first.SOC - last.SOC
		if d < minRunDrop {
			continue
		}
		var wh float64
		if first.HasCounter && last.HasCounter && last.DischargeKWh > first.DischargeKWh {
			wh = (last.DischargeKWh - first.DischargeKWh) * 1000
		} else {
			for j := 1; j < len(run); j++ {
				wh += float64(-run[j].PowerW) * run[j].At.Sub(run[j-1].At).Hours()
			}
		}
		if wh <= 0 {
			continue
		}
		energy += wh
		drop += d
	}
	if drop < minTotalDrop {
		return 0, false
	}
	whPerPct := energy / float64(drop)
	if whPerPct < minWhPerPct || whPerPct > maxWhPerPct {
		return 0, false
	}
	return whPerPct, true
}

// batteryWhPerPct is the energy of one percent of the charge of the
// inverter's battery, learnt from its history (kept capacityRefresh).
func (m *Monitor) batteryWhPerPct(ctx context.Context, inverterID int64, now time.Time) (float64, bool) {
	m.capMu.Lock()
	est, cached := m.capacity[inverterID]
	m.capMu.Unlock()
	if cached && now.Sub(est.at) < capacityRefresh {
		return est.whPerPct, est.ok
	}
	samples, err := m.repos.InverterStates.Discharges(ctx, inverterID, now.Add(-capacityHistory), dischargeThresholdW)
	if err != nil {
		m.logger.Warn("monitor: read the discharges of the battery", "inverter", inverterID, "err", err)
		return 0, false
	}
	est = capacityEstimate{at: now}
	est.whPerPct, est.ok = whPerPercent(samples)
	m.capMu.Lock()
	if m.capacity == nil {
		m.capacity = make(map[int64]capacityEstimate)
	}
	m.capacity[inverterID] = est
	m.capMu.Unlock()
	if est.ok {
		m.logger.Debug("monitor: the energy of one percent of the battery", "inverter", inverterID, "wh", math.Round(est.whPerPct))
	}
	return est.whPerPct, est.ok
}

// BatteryKWh is the usable energy of the inverter's battery, learnt from
// the discharges of its history (false while there are too few of them).
func (m *Monitor) BatteryKWh(ctx context.Context, inverterID int64) (float64, bool) {
	whPerPct, ok := m.batteryWhPerPct(ctx, inverterID, time.Now())
	return whPerPct * 100 / 1000, ok
}

// addOutageForecast puts into an event of the grid lost or the battery
// taking over how long the battery will carry the house (detailLeft,
// minutes) at the power it takes in sample t: the charge left times the
// energy of one percent, over the greater of the house load and the battery
// discharge. The load of the event counts too: the sample of the switch-over
// reads none, and the event carries the load of the house before it.
func (m *Monitor) addOutageForecast(ctx context.Context, inverterID int64, t *domain.Telemetry, ev *domain.InverterEvent, now time.Time) {
	if t == nil || t.BatterySOC <= 0 || ev.Details == nil {
		return
	}
	watts := max(t.LoadPowerW, -t.BatteryPowerW)
	if v, ok := ev.Details[detailLoadW].(int); ok {
		watts = max(watts, v)
	}
	if watts < minForecastLoadW {
		return
	}
	whPerPct, ok := m.batteryWhPerPct(ctx, inverterID, now)
	if !ok {
		return
	}
	hours := float64(t.BatterySOC) * whPerPct / float64(watts)
	left := time.Duration(hours * float64(time.Hour))
	if left > maxForecast {
		return
	}
	mins := int(math.Round(left.Minutes()/10)) * 10
	if mins < 10 {
		mins = 10
	}
	ev.Details[detailLeft] = mins
}
