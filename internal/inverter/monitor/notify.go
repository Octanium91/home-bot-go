package monitor

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/Octanium91/home-bot-go/internal/domain"
	"github.com/Octanium91/home-bot-go/internal/i18n"
)

// notifyTimeout bounds one alert delivery so a stalled Telegram call cannot
// block a poller for longer than a couple of poll intervals.
const notifyTimeout = 15 * time.Second

// tell delivers one message about evs to everybody of the home of inv (the
// owner and the members, each in their language) and sets Notified on the
// events it told about, which the poller stores. evs is one event, or the
// grid lost and the battery taking over in one sample, told in one line
// (see poller.handleEvents). An event whose per-inverter toggle is off is
// left out of the message; nothing goes out when none is left.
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
	delivered := false
	for _, user := range people {
		if !user.Active() || !user.Onboarded || user.ChatID == 0 {
			continue
		}
		lang := user.Lang()
		text := messageText(m.tr, lang, inv, st, told)
		buttons := [][]domain.InlineButton{{{
			Text: m.tr.T(lang, "inverter.btn_status"),
			Data: domain.CBInverterStatus + strconv.FormatInt(inv.ID, 10),
		}}}
		sctx, cancel := context.WithTimeout(ctx, notifyTimeout)
		err := n.Send(sctx, user.ChatID, text, buttons)
		cancel()
		if err != nil {
			m.logger.Warn("monitor: send alert", "inverter", inv.ID, "events", typesOf(told), "chat", user.ChatID, "err", err)
			continue
		}
		delivered = true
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
// with the battery's figures (its SOC, the load it carries). The first solar
// power of an inverter in ModeAuto says that it counts as a solar station
// from now on.
func messageText(tr *i18n.Translator, lang domain.Language, inv *domain.Inverter, st *domain.InverterState, evs []*domain.InverterEvent) string {
	id := ""
	switch {
	case len(evs) == 2 && evs[0].Type == domain.EventGridLost && evs[1].Type == domain.EventOnBattery:
		id = "inverter.alert.grid_lost_on_battery"
		evs = evs[1:]
	case evs[0].Type == domain.EventPVStarted && firstSolar(evs[0]) && inv.ModeOrAuto() == domain.ModeAuto:
		id = "inverter.alert.pv_first"
	default:
		return alertText(tr, lang, inv, st, evs[0])
	}
	return strings.ReplaceAll(tr.T(lang, id, alertData(tr, lang, inv, st, evs[0])), "\n", " ")
}

// solarRoutine reports whether ev is routine for a solar station, whose
// battery charges and empties and whose sun rises and sets every day: the
// charging, the full battery, the sun's start and stop, the battery low
// while the grid is there. The first solar power of an inverter in ModeAuto
// is not: it tells that the inverter counts as a solar station now.
func solarRoutine(ev *domain.InverterEvent, st *domain.InverterState, mode domain.InverterMode) bool {
	switch ev.Type {
	case domain.EventChargingStarted, domain.EventBatteryFull, domain.EventPVStopped:
		return true
	case domain.EventPVStarted:
		return !firstSolar(ev) || mode != domain.ModeAuto
	case domain.EventBatteryLow:
		return st.GridPresent
	}
	return false
}

// firstSolar reports whether ev is the first solar power of its inverter.
func firstSolar(ev *domain.InverterEvent) bool {
	first, _ := ev.Details[detailFirst].(bool)
	return first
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
	return strings.ReplaceAll(tr.T(lang, id, data), "\n", " ")
}

// alertData assembles the template variables available to every alert
// message: Name, SOC, Temp, Power, Rated, Percent, Load, PV, Grid, Minutes,
// Left (a duration such as "4 h 10 min"), Forecast, Outage, Below,
// Threshold and Error. Values start from the latest telemetry sample and
// are then overridden by the event's own Details (for example Power means
// "discharge watts" for on_battery but "generator watts" for
// generator_started).
// Percent is Power as a share of Rated, derived last so that the three
// numbers of a full-load alert always agree. Forecast is the sentence with
// Left (leading space included) when the event projects a time to empty,
// otherwise empty; Outage likewise tells how long the grid was gone when the
// event knows it (grid_restored).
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
		"Below":     "?",
		"Threshold": "?",
		"Error":     "",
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
			data["Forecast"] = " " + tr.T(lang, "inverter.drain_forecast", map[string]any{"Left": data["Left"]})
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
