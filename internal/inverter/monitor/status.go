package monitor

import (
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"

	"github.com/Octanium91/home-bot-go/internal/domain"
	"github.com/Octanium91/home-bot-go/internal/i18n"
)

// FormatStatus renders a multi-line, plain-text status summary of an
// inverter for the given language. It is what the Telegram /status command
// and the "Status" button under alerts display.
//
// st may be nil (no sample taken yet); the summary then only shows the
// header and a "no telemetry yet" line. Every line is an i18n message under
// the "inverter.status." prefix.
func FormatStatus(tr *i18n.Translator, lang domain.Language, inv *domain.Inverter, st *domain.InverterState) string {
	return formatStatusAt(tr, lang, inv, st, time.Now())
}

// formatStatusAt is FormatStatus with an injectable clock (for "N min ago"
// and "overheating for N min" lines).
func formatStatusAt(tr *i18n.Translator, lang domain.Language, inv *domain.Inverter, st *domain.InverterState, now time.Time) string {
	var b strings.Builder
	line := func(id string, data map[string]any) {
		b.WriteString(tr.T(lang, id, data))
		b.WriteByte('\n')
	}

	line("inverter.status.title", map[string]any{"Name": displayName(inv)})

	if st == nil {
		line("inverter.status.no_data", nil)
		return strings.TrimRight(b.String(), "\n")
	}

	// Connectivity.
	if st.Online {
		line("inverter.status.online", nil)
	} else {
		line("inverter.status.offline", nil)
		if st.LastError != "" {
			line("inverter.status.error", map[string]any{"Error": st.LastError})
		}
	}
	// "Last seen" is only worth mentioning when the device is unreachable; a
	// live device was seen "just now" by definition.
	if !st.Online {
		if st.LastSeenAt == nil {
			line("inverter.status.never_seen", nil)
		} else {
			line("inverter.status.last_seen", map[string]any{"Ago": HumanDuration(tr, lang, now.Sub(*st.LastSeenAt))})
		}
	}

	t := st.Last
	if t == nil {
		line("inverter.status.no_data", nil)
		return strings.TrimRight(b.String(), "\n")
	}

	// Grid.
	switch {
	case !t.GridPresent && st.OffGridSince != nil:
		line("inverter.status.grid_off_for", map[string]any{"Duration": HumanDuration(tr, lang, now.Sub(*st.OffGridSince))})
	case !t.GridPresent:
		line("inverter.status.grid_off", nil)
	case t.GridPowerW > 0:
		line("inverter.status.grid_import", map[string]any{"Power": t.GridPowerW})
	case t.GridPowerW < 0:
		line("inverter.status.grid_export", map[string]any{"Power": -t.GridPowerW})
	default:
		line("inverter.status.grid_on", nil)
	}
	if t.GridPresent && t.GridVoltage > 0 {
		data := map[string]any{"Volt": volts(t.GridVoltage), "Hz": formatFloat(t.GridFrequencyHz)}
		if t.GridFrequencyHz > 0 {
			line("inverter.status.grid_voltage_hz", data)
		} else {
			line("inverter.status.grid_voltage", data)
		}
	}
	if st.VoltageOut && st.VoltageSince != nil {
		line("inverter.status.voltage_out", voltageOutData(st, now))
	}
	if st.TracePaused {
		line("inverter.status.trace_paused", nil)
	}

	// Battery.
	switch {
	case t.BatteryPowerW > chargeThresholdW:
		line("inverter.status.battery_charging", map[string]any{"SOC": t.BatterySOC, "Power": t.BatteryPowerW})
	case t.BatteryPowerW < dischargeThresholdW:
		line("inverter.status.battery_discharging", map[string]any{"SOC": t.BatterySOC, "Power": -t.BatteryPowerW})
	default:
		line("inverter.status.battery_idle", map[string]any{"SOC": t.BatterySOC})
	}

	line("inverter.status.pv", map[string]any{"Power": t.PVPowerW})
	line("inverter.status.load", map[string]any{"Power": t.LoadPowerW})
	if t.GenPowerW > 0 {
		line("inverter.status.generator", map[string]any{"Power": t.GenPowerW})
	}
	line("inverter.status.temp", map[string]any{"Temp": formatFloat(t.TempC)})
	if rated := ratedPower(inv, t); rated > 0 {
		line("inverter.status.rated", map[string]any{"Rated": rated})
	}
	if t.FaultCode != 0 {
		line("inverter.status.fault", map[string]any{"Code": t.FaultCode})
	}

	// Active conditions.
	if st.OnBattery {
		line("inverter.status.on_battery", nil)
	}
	if st.BatteryLow {
		line("inverter.status.battery_low", map[string]any{"Threshold": inv.BatteryLowPct})
	}
	if st.OverheatSince != nil {
		line("inverter.status.overheating_for", map[string]any{
			"Minutes":   minutesSince(*st.OverheatSince, now),
			"Threshold": formatFloat(inv.OverheatTempC),
		})
	}
	if st.FullLoadSince != nil {
		line("inverter.status.full_load_for", map[string]any{"Minutes": minutesSince(*st.FullLoadSince, now)})
	}
	if st.PVStoppedSince != nil {
		line("inverter.status.pv_stopping", map[string]any{"Minutes": minutesSince(*st.PVStoppedSince, now)})
	}

	return strings.TrimRight(b.String(), "\n")
}

// FormatBrief renders the short block of an inverter in the home status:
// the power first (how long it has been out), the battery (how long it
// lasts while it is), the house load, then the sun and the generator when
// they give power, an overheating and a fault; or why there is nothing to
// show (no sample yet, not answering). named puts the name of the inverter
// above (a home with several). It reuses the "inverter.status." lines of
// FormatStatus; now is the moment the durations count to.
func FormatBrief(tr *i18n.Translator, lang domain.Language, inv *domain.Inverter, st *domain.InverterState, now time.Time, named bool) string {
	var lines []string
	if named {
		lines = append(lines, tr.T(lang, "inverter.status.name", map[string]any{"Name": displayName(inv)}))
	}
	add := func(id string, data map[string]any) { lines = append(lines, tr.T(lang, id, data)) }
	switch {
	case st == nil || (st.Last == nil && st.ConsecutiveErrors == 0):
		// Not polled yet (just added, or the bot just started).
		add("inverter.status.no_data", nil)
		return strings.Join(lines, "\n")
	case !st.Online || st.Last == nil:
		add("inverter.status.offline", nil)
		if st.LastSeenAt == nil {
			add("inverter.status.never_seen", nil)
		} else {
			add("inverter.status.last_seen", map[string]any{"Ago": HumanDuration(tr, lang, now.Sub(*st.LastSeenAt))})
		}
		return strings.Join(lines, "\n")
	}
	t := st.Last
	switch {
	case !t.GridPresent && st.OffGridSince != nil:
		add("inverter.status.grid_off_for", map[string]any{"Duration": HumanDuration(tr, lang, now.Sub(*st.OffGridSince))})
	case !t.GridPresent:
		add("inverter.status.grid_off", nil)
	case t.GridPowerW > 0:
		add("inverter.status.grid_import", map[string]any{"Power": t.GridPowerW})
	case t.GridPowerW < 0:
		add("inverter.status.grid_export", map[string]any{"Power": -t.GridPowerW})
	default:
		add("inverter.status.grid_on", nil)
	}
	if st.VoltageOut && st.VoltageSince != nil {
		add("inverter.status.voltage_out", voltageOutData(st, now))
	}
	switch {
	case t.BatteryPowerW > chargeThresholdW:
		add("inverter.status.battery_charging", map[string]any{"SOC": t.BatterySOC, "Power": t.BatteryPowerW})
	case t.BatteryPowerW < dischargeThresholdW:
		add("inverter.status.battery_discharging", map[string]any{"SOC": t.BatterySOC, "Power": -t.BatteryPowerW})
		if left, ok := BatteryLeft(st, now); ok {
			lines[len(lines)-1] += " · " + tr.T(lang, "inverter.status.battery_left", map[string]any{"Left": HumanDuration(tr, lang, left)})
		}
	default:
		add("inverter.status.battery_idle", map[string]any{"SOC": t.BatterySOC})
	}
	add("inverter.status.load", map[string]any{"Power": t.LoadPowerW})
	if t.PVPowerW > 0 {
		add("inverter.status.pv", map[string]any{"Power": t.PVPowerW})
	}
	if t.GenPowerW > 0 {
		add("inverter.status.generator", map[string]any{"Power": t.GenPowerW})
	}
	if st.OverheatSince != nil {
		add("inverter.status.overheating", map[string]any{"Temp": formatFloat(t.TempC)})
	}
	if t.FaultCode != 0 {
		add("inverter.status.fault", map[string]any{"Code": t.FaultCode})
	}
	return strings.Join(lines, "\n")
}

// BatteryLeft projects how long the battery lasts while it carries the
// house without the grid, at the pace its charge fell over the drain window
// of st; false when that cannot be told (the grid is there, the battery is
// not giving power, the charge has not fallen yet).
func BatteryLeft(st *domain.InverterState, now time.Time) (time.Duration, bool) {
	if st == nil || st.Last == nil || st.Last.GridPresent || st.Last.BatteryPowerW >= dischargeThresholdW {
		return 0, false
	}
	mins, ok := drainMinutesLeft(st.DrainWindow, now, st.Last.BatterySOC)
	return time.Duration(mins) * time.Minute, ok
}

// displayName returns the label used for an inverter in messages: the user
// facing name, or the model / address when the name is empty.
func displayName(inv *domain.Inverter) string {
	switch {
	case inv == nil:
		return ""
	case strings.TrimSpace(inv.Name) != "":
		return inv.Name
	case strings.TrimSpace(inv.Model) != "":
		return inv.Model
	default:
		return inv.Address()
	}
}

// HumanDuration renders a duration as "5 min", "2 h 15 min" or "3 d 4 h"
// using the inverter.dur.* messages (the Telegram layer reuses it).
func HumanDuration(tr *i18n.Translator, lang domain.Language, d time.Duration) string {
	if d < 0 {
		d = 0
	}
	days := int(d / (24 * time.Hour))
	hours := int(d/time.Hour) % 24
	mins := int(d/time.Minute) % 60
	switch {
	case days > 0:
		s := tr.T(lang, "inverter.dur.day", map[string]any{"Count": days})
		if hours > 0 {
			s += " " + tr.T(lang, "inverter.dur.hour", map[string]any{"Count": hours})
		}
		return s
	case hours > 0:
		s := tr.T(lang, "inverter.dur.hour", map[string]any{"Count": hours})
		if mins > 0 {
			s += " " + tr.T(lang, "inverter.dur.min", map[string]any{"Count": mins})
		}
		return s
	default:
		return tr.T(lang, "inverter.dur.min", map[string]any{"Count": mins})
	}
}

// HumanSeconds renders a short span by the second ("45 s", "2 min 5 s"),
// a longer one as HumanDuration does.
func HumanSeconds(tr *i18n.Translator, lang domain.Language, secs int) string {
	switch {
	case secs < 0:
		secs = 0
	case secs >= 10*60:
		return HumanDuration(tr, lang, time.Duration(secs)*time.Second)
	}
	s := tr.T(lang, "inverter.dur.sec", map[string]any{"Count": secs % 60})
	if secs < 60 {
		return s
	}
	m := tr.T(lang, "inverter.dur.min", map[string]any{"Count": secs / 60})
	if secs%60 == 0 {
		return m
	}
	return m + " " + s
}

// minutesSince returns whole minutes between since and now (never negative).
func minutesSince(since, now time.Time) int {
	m := int(now.Sub(since) / time.Minute)
	if m < 0 {
		return 0
	}
	return m
}

// formatFloat renders a float with at most one decimal and no trailing ".0"
// ("45", "45.5"), which reads better in chat than %v output.
func formatFloat(v float64) string {
	if math.IsNaN(v) || math.IsInf(v, 0) {
		return "?"
	}
	if v == math.Trunc(v) {
		return strconv.FormatInt(int64(v), 10)
	}
	return fmt.Sprintf("%.1f", v)
}

// voltageOutData are the figures of a voltage episode going on: since when,
// and how low and high it went.
func voltageOutData(st *domain.InverterState, now time.Time) map[string]any {
	return map[string]any{"Minutes": minutesSince(*st.VoltageSince, now), "VMin": volts(st.VoltageMin), "VMax": volts(st.VoltageMax)}
}
