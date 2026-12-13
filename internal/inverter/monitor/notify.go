package monitor

import (
	"context"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/Octanium91/home-bot-go/internal/domain"
	"github.com/Octanium91/home-bot-go/internal/i18n"
)

// notifyTimeout bounds one alert delivery so a stalled Telegram call cannot
// block a poller for longer than a couple of poll intervals.
const notifyTimeout = 15 * time.Second

// tell delivers one message about evs to the people of the home of inv (the
// owner and the members, each in their language) who want it (User.Alerts)
// and sets Notified on the events it told about, which the poller stores.
// evs is one event, or the grid lost and the battery taking over in one
// sample, told in one line (see poller.handleEvents). An event whose
// per-inverter toggle is off is left out of the message; nothing goes out
// when none is left. Routine news (not EventType.Important) makes no
// sound, nor does anything in the quiet night of whoever asked for it; the
// panels found (EventSolarFound) are news to the owner only, whose settings
// they change.
//
// Every failure (no notifier yet, repository error, unknown owner, send
// error, even a panicking notifier) is logged and leaves the events not
// notified: alert delivery must never take the poller down.
func (m *Monitor) tell(ctx context.Context, inv *domain.Inverter, st *domain.InverterState, evs ...*domain.InverterEvent) {
	defer func() {
		if r := recover(); r != nil {
			m.logger.Error("monitor: notifier panicked", "inverter", inv.ID, "events", typesOf(evs), "panic", r)
		}
	}()

	n := m.getNotifier()
	if n == nil {
		m.logger.Debug("monitor: no notifier set, event stored only", "inverter", inv.ID, "events", typesOf(evs))
		return
	}

	alerts, err := m.repos.Inverters.GetAlerts(ctx, inv.ID)
	if err != nil {
		m.logger.Warn("monitor: read alert toggles", "inverter", inv.ID, "err", err)
		return
	}
	var told []*domain.InverterEvent
	for _, ev := range evs {
		// Missing toggles default to enabled (see InverterRepository.GetAlerts).
		if enabled, ok := alerts[ev.Type]; ok && !enabled {
			m.logger.Debug("monitor: alert disabled by user", "inverter", inv.ID, "event", ev.Type)
			continue
		}
		told = append(told, ev)
	}
	if len(told) == 0 {
		return
	}

	people, err := m.repos.Users.Members(ctx, inv.UserID, false)
	if err != nil {
		m.logger.Warn("monitor: load the people of the home", "inverter", inv.ID, "user", inv.UserID, "err", err)
		return
	}
	routine, solarNews := true, false
	for _, ev := range told {
		routine = routine && !ev.Type.Important()
		solarNews = solarNews || ev.Type == domain.EventSolarFound || ev.Type == domain.EventDeviceChanged
	}
	now := time.Now()
	delivered, wanted := false, false
	for _, user := range people {
		if !user.Active() || !user.Onboarded || user.ChatID == 0 {
			continue
		}
		if solarNews && user.HomeID != 0 {
			// A member: the settings are not theirs.
			continue
		}
		if !solarNews && !wants(user.Alerts, told) {
			continue
		}
		wanted = true
		lang := user.Lang()
		text := messageText(m.tr, lang, inv, st, told)
		buttons := [][]domain.InlineButton{{{
			Text: m.tr.T(lang, "inverter.btn_status"),
			Data: domain.CBInverterStatus + strconv.FormatInt(inv.ID, 10),
		}}}
		sctx, cancel := context.WithTimeout(ctx, notifyTimeout)
		if routine || (user.QuietNight && domain.Night(now.In(user.Location()))) {
			sctx = domain.WithQuiet(sctx)
		}
		err := n.Send(sctx, user.ChatID, text, buttons)
		cancel()
		if err != nil {
			m.logger.Warn("monitor: send alert", "inverter", inv.ID, "events", typesOf(told), "chat", user.ChatID, "err", err)
			continue
		}
		delivered = true
	}
	if !wanted {
		m.logger.Debug("monitor: nobody of the home wants the alert", "inverter", inv.ID, "events", typesOf(told))
		return
	}
	if !delivered {
		m.logger.Warn("monitor: nobody of the home got the alert", "inverter", inv.ID, "events", typesOf(told), "user", inv.UserID)
		return
	}
	for _, ev := range told {
		ev.Notified = true
	}
}

// messageText renders a message in lang: the alert line of its event or,
// for the grid lost with the battery taking over, the line that tells both
// with the battery's figures (its SOC, the load it carries).
func messageText(tr *i18n.Translator, lang domain.Language, inv *domain.Inverter, st *domain.InverterState, evs []*domain.InverterEvent) string {
	if len(evs) == 2 && evs[0].Type == domain.EventGridLost && evs[1].Type == domain.EventOnBattery {
		data := alertData(tr, lang, inv, st, evs[1])
		return strings.ReplaceAll(tr.T(lang, "inverter.alert.grid_lost_on_battery", data), "\n", " ")
	}
	return alertText(tr, lang, inv, st, evs[0])
}

// wants reports whether a person at level wants a message about evs.
func wants(level domain.AlertLevel, evs []*domain.InverterEvent) bool {
	for _, ev := range evs {
		if level.Wants(ev.Type) {
			return true
		}
	}
	return false
}

// solarRoutine reports whether ev is routine for a solar station
// (domain.SolarRoutine): the battery low only while the grid is there.
func solarRoutine(ev *domain.InverterEvent, st *domain.InverterState) bool {
	if !slices.Contains(domain.SolarRoutine, ev.Type) {
		return false
	}
	return ev.Type != domain.EventBatteryLow || st.GridPresent
}

// typesOf names the events of a message for the log.
func typesOf(evs []*domain.InverterEvent) []domain.EventType {
	out := make([]domain.EventType, len(evs))
	for i, ev := range evs {
		out[i] = ev.Type
	}
	return out
}

// alertText builds the alert message: the translated
// "inverter.alert.<event>" line and nothing else. The current status is one
// tap away through the Status button, which refreshes the alert in place
// below this line. The Telegram layer recognises an alert by it being a
// single line, so a newline that slips in through a template value (an
// error text, say) is turned into a space.
func alertText(tr *i18n.Translator, lang domain.Language, inv *domain.Inverter, st *domain.InverterState, ev *domain.InverterEvent) string {
	data := alertData(tr, lang, inv, st, ev)
	id := "inverter.alert." + string(ev.Type)
	if _, ok := ev.Details[detailBelow]; ev.Type == domain.EventBatteryDrain && ok {
		// The repeat of the drain forecast once the SOC fell below DrainLowSOC.
		id += "_low"
	}
	if ev.Type == domain.EventGridVoltage {
		// grid_voltage_low or grid_voltage_high.
		kind, _ := ev.Details[detailKind].(string)
		if kind != "high" {
			kind = "low"
		}
		id += "_" + kind
	}
	return strings.ReplaceAll(tr.T(lang, id, data), "\n", " ")
}

// alertData assembles the template variables available to every alert
// message: Name, SOC, Temp, Power, Rated, Percent, Load, PV, Grid, Minutes,
// Left (a duration such as "4 h 10 min"), Forecast, Outage, ChargedIn,
// Below, Threshold and Error. Values start from the latest telemetry sample and
// are then overridden by the event's own Details (for example Power means
// "discharge watts" for on_battery but "generator watts" for
// generator_started).
// Percent is Power as a share of Rated, derived last so that the three
// numbers of a full-load alert always agree. Forecast is the clause with
// Left (", " included) when the event projects a time to empty,
// otherwise empty; Outage likewise tells how long the grid was gone when the
// event knows it (grid_restored), ChargedIn how long the charge took
// (battery_full).
func alertData(tr *i18n.Translator, lang domain.Language, inv *domain.Inverter, st *domain.InverterState, ev *domain.InverterEvent) map[string]any {
	data := map[string]any{
		"Name":      displayName(inv),
		"SOC":       "?",
		"Temp":      "?",
		"Power":     "?",
		"Rated":     "?",
		"Percent":   "?",
		"Load":      "?",
		"PV":        "?",
		"Grid":      "?",
		"Minutes":   "0",
		"Left":      "?",
		"Forecast":  "",
		"Outage":    "",
		"ChargedIn": "",
		"Model":     "?",
		"Serial":    "?",
		"OldSerial": "?",
		"Below":     "?",
		"Threshold": "?",
		"Error":     "",
		"Volt":      "?",
		"Before":    "",
		"VMin":      "?",
		"VMax":      "?",
		"Lasted":    "?",
	}
	if inv.RatedPowerW > 0 {
		data["Rated"] = strconv.Itoa(inv.RatedPowerW)
	}
	if st != nil && st.Last != nil {
		t := st.Last
		data["SOC"] = strconv.Itoa(t.BatterySOC)
		data["Temp"] = formatFloat(t.TempC)
		data["Power"] = strconv.Itoa(outputPower(t))
		data["Load"] = strconv.Itoa(t.LoadPowerW)
		data["PV"] = strconv.Itoa(t.PVPowerW)
		data["Grid"] = gridWord(tr, lang, t.GridPresent)
		if rated := ratedPower(inv, t); rated > 0 {
			data["Rated"] = strconv.Itoa(rated)
		}
	}
	if st != nil && st.LastError != "" {
		data["Error"] = st.LastError
	}

	// Event-specific overrides.
	override := map[string]string{
		detailSOC:       "SOC",
		detailTempC:     "Temp",
		detailPowerW:    "Power",
		detailRatedW:    "Rated",
		detailLoadW:     "Load",
		detailPVW:       "PV",
		detailMinutes:   "Minutes",
		detailBelow:     "Below",
		detailThreshold: "Threshold",
		detailError:     "Error",
		detailModel:     "Model",
		detailSerial:    "Serial",
		detailOldSerial: "OldSerial",
	}
	for key, name := range override {
		if v, ok := ev.Details[key]; ok {
			data[name] = detailString(v)
		}
	}
	if v, ok := ev.Details[detailGrid]; ok {
		if b, isBool := v.(bool); isBool {
			data["Grid"] = gridWord(tr, lang, b)
		}
	}
	if v, ok := ev.Details[detailLeft]; ok {
		if mins, err := strconv.Atoi(detailString(v)); err == nil {
			data["Left"] = HumanDuration(tr, lang, time.Duration(mins)*time.Minute)
			data["Forecast"] = ", " + tr.T(lang, "inverter.drain_forecast", map[string]any{"Left": data["Left"]})
		}
	}
	if v, ok := ev.Details[detailChargeMinutes]; ok {
		if mins, err := strconv.Atoi(detailString(v)); err == nil && mins > 0 {
			took := HumanDuration(tr, lang, time.Duration(mins)*time.Minute)
			data["ChargedIn"] = " " + tr.T(lang, "inverter.charged_in", map[string]any{"Took": took})
		}
	}
	if v, ok := ev.Details[detailOffMinutes]; ok {
		if mins, err := strconv.Atoi(detailString(v)); err == nil {
			off := tr.T(lang, "inverter.dur.under_min")
			if mins > 0 {
				off = HumanDuration(tr, lang, time.Duration(mins)*time.Minute)
			}
			data["Outage"] = " " + tr.T(lang, "inverter.outage", map[string]any{"Off": off})
		}
	}
	// The voltage of the grid (grid_voltage, grid_voltage_normal).
	if v, ok := ev.Details[detailVoltage]; ok {
		data["Volt"] = volts(v)
	}
	if v, ok := ev.Details[detailBefore]; ok {
		data["Before"] = tr.T(lang, "inverter.voltage_before", map[string]any{"Volt": volts(v)})
	}
	if v, ok := ev.Details[detailVMin]; ok {
		data["VMin"] = volts(v)
	}
	if v, ok := ev.Details[detailVMax]; ok {
		data["VMax"] = volts(v)
	}
	// The inverter letting go of the grid and taking it again.
	data["Hz"], data["After"] = "", ""
	if v, ok := ev.Details[detailHz]; ok {
		hz := detailString(v)
		if f, ok := v.(float64); ok {
			hz = strconv.FormatFloat(f, 'f', -1, 64)
		}
		data["Hz"] = tr.T(lang, "inverter.relay_hz", map[string]any{"Hz": hz})
	}
	for key, id := range map[string]string{detailBackS: "inverter.relay_after_back", detailOffS: "inverter.relay_after_off"} {
		if secs, err := strconv.Atoi(detailString(ev.Details[key])); err == nil && secs >= 0 {
			data["After"] = tr.T(lang, id, map[string]any{"Took": HumanSeconds(tr, lang, secs)})
		}
	}
	if ev.Type == domain.EventGridVoltageNormal {
		data["Lasted"] = tr.T(lang, "inverter.dur.under_min")
		if mins, err := strconv.Atoi(detailString(ev.Details[detailMinutes])); err == nil && mins > 0 {
			data["Lasted"] = HumanDuration(tr, lang, time.Duration(mins)*time.Minute)
		}
	}
	power, perr := strconv.Atoi(fmt.Sprint(data["Power"]))
	rated, rerr := strconv.Atoi(fmt.Sprint(data["Rated"]))
	if perr == nil && rerr == nil && rated > 0 {
		data["Percent"] = strconv.Itoa(power * 100 / rated)
	}
	return data
}

// gridWord returns the translated "on"/"off" word for the Grid variable.
func gridWord(tr *i18n.Translator, lang domain.Language, present bool) string {
	if present {
		return tr.T(lang, "inverter.grid_yes")
	}
	return tr.T(lang, "inverter.grid_no")
}

// detailString renders a Details value for a template. Details are built
// in-process with native Go types, but the same helper copes with values
// that went through JSON (where every number is a float64).
func detailString(v any) string {
	switch x := v.(type) {
	case nil:
		return ""
	case string:
		return x
	case int:
		return strconv.Itoa(x)
	case int64:
		return strconv.FormatInt(x, 10)
	case float64:
		return formatFloat(x)
	case float32:
		return formatFloat(float64(x))
	case bool:
		return strconv.FormatBool(x)
	default:
		return fmt.Sprint(x)
	}
}

// volts renders a voltage of the details as whole volts.
func volts(v any) string {
	f, err := strconv.ParseFloat(detailString(v), 64)
	if err != nil {
		return detailString(v)
	}
	return strconv.Itoa(int(math.Round(f)))
}
