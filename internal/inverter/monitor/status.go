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

	line("inverter.status.title", map[string]any{"Name": displayName(inv), "Address": inv.Address()})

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
	case !t.GridPresent:
		line("inverter.status.grid_off", nil)
	case t.GridPowerW > 0:
		line("inverter.status.grid_import", map[string]any{"Power": t.GridPowerW})
	case t.GridPowerW < 0:
		line("inverter.status.grid_export", map[string]any{"Power": -t.GridPowerW})
	default:
		line("inverter.status.grid_on", nil)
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
