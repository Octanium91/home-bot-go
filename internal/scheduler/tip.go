package scheduler

import (
	"strings"

	"github.com/Octanium91/home-bot-go/internal/domain"
	"github.com/Octanium91/home-bot-go/internal/weather"
)

// tip.go decides whether the digest of a person has anything worth a tip:
// the tip is the one AI part written for each person (from the home's
// facts and their plans), so the model is asked for it only on a day with a
// reason the facts show. A day without one has no tip: no filler, no
// request.

// tipReason is what a tip of the day would be about, in the English the
// model is told it in.
type tipReason string

const (
	tipStorm       tipReason = "a thunderstorm"
	tipIce         tipReason = "freezing rain"
	tipSnow        tipReason = "snow likely"
	tipRain        tipReason = "rain likely"
	tipFrost       tipReason = "a hard frost"
	tipHeat        tipReason = "heat"
	tipWind        tipReason = "a strong wind"
	tipPlanWeather tipReason = "precipitation at the hour of a plan"
	tipBlackout    tipReason = "no grid power now"
	tipLowBattery  tipReason = "the home battery is low"
)

// The thresholds of the reasons. The frost, the heat and the wind are
// those of the lively remark on the weather (weatherMood).
const (
	// tipPrecipitationPct: precipitation this likely in an hour still ahead.
	tipPrecipitationPct = 60
	// tipPlanPrecipitationPct: the same at the hour of a plan with a time.
	tipPlanPrecipitationPct = 40
	frostC                  = -10
	heatC                   = 30
	strongWindMS            = 15
	// tipBatteryPct: the charge of the battery at or under which it is low.
	tipBatteryPct = 30
)

// hoursAhead are the hours of the forecast the digest still speaks of: the
// rest of today in the morning, all of tomorrow in the evening.
func (f digestFacts) hoursAhead() []weather.Hour {
	if f.forecast == nil {
		return nil
	}
	var out []weather.Hour
	for _, h := range f.forecast.Hours {
		if !f.evening && h.Hour < f.now.Hour() {
			continue
		}
		out = append(out, h)
	}
	return out
}

// tipReasons lists what the facts of the home and the plans of the person
// give a tip to speak of, in a fixed order; none means no tip that day.
//
// The weather of the hours ahead (the day's own figures when the forecast
// has no hours): a thunderstorm or freezing rain forecast, precipitation
// of tipPrecipitationPct or more (snow or rain), a plan with a time at an
// hour with tipPlanPrecipitationPct or more; the day's frost (frostC or
// colder), heat (heatC or hotter) or wind (strongWindMS or stronger). The
// power now (the morning digest only): no grid, or a battery at
// tipBatteryPct or under, of an inverter that answers.
//
// Not a reason: a plan alone, yesterday's outages, what is due (the plans
// and the "today" part tell those as they are, without a model).
func tipReasons(f digestFacts, l personLists) []tipReason {
	found := map[tipReason]bool{}
	if w := f.forecast; w != nil {
		hours := f.hoursAhead()
		if len(w.Hours) == 0 {
			hours = []weather.Hour{{Hour: -1, PrecipitationPct: w.PrecipitationPct, Code: w.Code}}
		}
		for _, h := range hours {
			kind, _ := weather.Kind(h.Code)
			switch {
			case kind == "thunderstorm":
				found[tipStorm] = true
			case kind == "freezing_rain":
				found[tipIce] = true
			case h.PrecipitationPct >= tipPrecipitationPct && kind == "snow":
				found[tipSnow] = true
			case h.PrecipitationPct >= tipPrecipitationPct:
				found[tipRain] = true
			}
			for _, p := range l.plans {
				if p.HasTime() && p.Time/60 == h.Hour && h.PrecipitationPct >= tipPlanPrecipitationPct {
					found[tipPlanWeather] = true
				}
			}
		}
		found[tipFrost] = w.TempMinC <= frostC
		found[tipHeat] = w.TempMaxC >= heatC
		found[tipWind] = w.WindMaxMS >= strongWindMS
	}
	for _, n := range f.present {
		if !n.answering || n.state == nil || n.state.Last == nil {
			continue
		}
		if !n.state.Last.GridPresent {
			found[tipBlackout] = true
		}
		if n.state.Last.BatterySOC <= tipBatteryPct {
			found[tipLowBattery] = true
		}
	}
	var out []tipReason
	for _, r := range []tipReason{tipStorm, tipIce, tipSnow, tipRain, tipPlanWeather, tipFrost, tipHeat, tipWind, tipBlackout, tipLowBattery} {
		if found[r] {
			out = append(out, r)
		}
	}
	return out
}

// tipBrief tells the model what the tip is about.
func tipBrief(reasons []tipReason) string {
	if len(reasons) == 0 {
		return ""
	}
	names := make([]string, len(reasons))
	for i, r := range reasons {
		names[i] = string(r)
	}
	return "Worth a tip that day: " + strings.Join(names, "; ") + ".\n"
}

// advisedParts are the AI parts of person r's digest the model is asked
// for: the tip only with a reason, the events of the city only with a city.
func advisedParts(parts []domain.DigestPart, f digestFacts, reasons []tipReason) []domain.DigestPart {
	var out []domain.DigestPart
	for _, p := range parts {
		switch {
		case !p.AI():
		case p == domain.DigestTip && len(reasons) == 0:
		case p == domain.DigestEvents && f.city == "":
		default:
			out = append(out, p)
		}
	}
	return out
}
