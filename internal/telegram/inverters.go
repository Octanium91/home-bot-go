package telegram

import (
	"context"
	"math"
	"strconv"
	"strings"

	"github.com/go-telegram/bot/models"

	"github.com/Octanium91/home-bot-go/internal/domain"
	"github.com/Octanium91/home-bot-go/internal/fsm"
	"github.com/Octanium91/home-bot-go/internal/service"
)

// inverters.go implements the per-inverter settings reached from
// /settings -> Inverters (callback prefix "inv:"):
//
//	inv:list                 list of inverters (+ rescan)
//	inv:rescan               start the /rescan dialogue
//	inv:menu:<id>            submenu of one inverter: what it is for, the
//	                         battery threshold, the alerts, the name
//	inv:tech:<id>            its technical data: the power, the overheat
//	                         threshold, pausing and deleting it
//	inv:alerts:<id>          the alerts in groups (alertGroups)
//	inv:ag:<id>:<group>      switch a group on or off
//	inv:alertsall:<id>       every alert toggle
//	inv:alert:<id>:<event>   flip one toggle
//	inv:mode:<id>            operating mode, inv:mode:<mode>:<id> sets it
//	inv:edit:<field>:<id>    start a text input (name|power|threshold|overheat)
//	inv:refresh:<id>         re-read the rated power from the registers
//	inv:toggle:<id>          enable / disable monitoring
//	inv:del:<id>             ask for confirmation, inv:del:yes:<id> deletes
//
// "inv:status:<id>" (domain.CBInverterStatus) is handled in status.go; the
// registry picks it because it is the longer prefix.

// inverterList renders the inverter overview.
func (b *Bot) inverterList(ctx context.Context, c *call) (string, *models.InlineKeyboardMarkup) {
	lang := c.lang
	invs, err := b.deps.Inverters.List(ctx, c.home.ID)
	if err != nil {
		b.log.Error("telegram: list inverters", "user", c.home.ID, "err", err)
		return b.t(lang, "core.error_generic"), nil
	}
	var rows [][]models.InlineKeyboardButton
	text := b.t(lang, "bot.invset.none")
	if len(invs) > 0 {
		text = b.t(lang, "bot.invset.list_title")
		for _, inv := range invs {
			mark := markOn
			if !inv.Enabled {
				mark = "⏸"
			}
			rows = append(rows, row(btn(mark+" "+inv.Name+" ("+inv.Host+")", cbInv+"menu:"+strconv.FormatInt(inv.ID, 10))))
		}
	}
	rows = append(rows,
		row(btn(b.t(lang, "bot.invset.btn_rescan"), cbInv+"rescan")),
		b.backRow(lang, cbSet+"menu"),
	)
	return text, keyboard(rows...)
}

// alertGroups gather the alerts people think of as one thing, switched on
// and off together on the alerts screen ("bot.invset.group.<key>").
var alertGroups = []struct {
	key    string
	events []domain.EventType
}{
	{"power", []domain.EventType{domain.EventGridLost, domain.EventGridRestored, domain.EventOnBattery}},
	{"battery", []domain.EventType{domain.EventBatteryLow, domain.EventBatteryDrain}},
	{"charging", []domain.EventType{domain.EventChargingStarted, domain.EventBatteryFull}},
	{"sun", []domain.EventType{domain.EventPVStarted, domain.EventPVStopped}},
	{"overload", []domain.EventType{domain.EventOverheat, domain.EventFullLoad}},
	{"link", []domain.EventType{domain.EventOffline, domain.EventOnline}},
	{"generator", []domain.EventType{domain.EventGeneratorStarted}},
	{"voltage", []domain.EventType{domain.EventGridVoltage, domain.EventGridVoltageNormal}},
	{"relay", []domain.EventType{domain.EventGridRelayOff, domain.EventGridRelayOn}},
}

// inverterMenu renders what a household sets of one inverter: what it is
// for, the battery threshold, the alerts and its name; the technical data
// are a button away (inverterTech).
func (b *Bot) inverterMenu(ctx context.Context, c *call, inv *domain.Inverter) (string, *models.InlineKeyboardMarkup) {
	lang := c.lang
	id := strconv.FormatInt(inv.ID, 10)
	state := "bot.invset.state.paused"
	if inv.Enabled {
		state = "bot.invset.state.offline"
		if st, ok := b.deps.Monitor.State(inv.ID); ok && st != nil && st.Online {
			state = "bot.invset.state.online"
		}
	}
	on, all := 0, len(domain.AllEvents)
	if alerts, err := b.deps.Inverters.Alerts(ctx, c.home.ID, inv.ID); err == nil {
		for _, e := range domain.AllEvents {
			if v, ok := alerts[e]; (!ok && e.OnByDefault()) || v {
				on++
			}
		}
	}
	mode := b.inverterModeLabel(lang, inv)
	text := b.t(lang, "bot.invset.title", map[string]any{
		"Name": inv.Name, "State": b.t(lang, state), "Mode": mode, "Threshold": inv.BatteryLowPct, "On": on, "All": all,
	})
	kb := keyboard(
		row(btn(b.t(lang, "bot.invset.btn_status"), domain.CBInverterStatus+id),
			btn(b.t(lang, "bot.invset.btn_alerts"), cbInv+"alerts:"+id)),
		row(btn(b.t(lang, "bot.invset.btn_mode", map[string]any{"Mode": b.t(lang, "bot.invset.mode."+string(inv.ModeOrAuto()))}), cbInv+"mode:"+id)),
		row(btn(b.t(lang, "bot.invset.btn_threshold", map[string]any{"Pct": inv.BatteryLowPct}), cbInv+"edit:threshold:"+id)),
		row(toggleButton(inv.GridTrace, b.t(lang, "bot.invset.btn_trace"), cbInv+"trace:"+id)),
		row(btn(b.t(lang, "bot.invset.btn_rename"), cbInv+"edit:name:"+id)),
		row(btn(b.t(lang, "bot.invset.btn_tech"), cbInv+"tech:"+id)),
		row(btn(b.t(lang, "bot.invset.btn_list"), cbInv+"list")),
	)
	return text, kb
}

// inverterTech renders the technical data of an inverter and what changes
// them: the rated power, the overheat threshold, pausing and deleting it
// (each of those on a row of its own).
func (b *Bot) inverterTech(ctx context.Context, c *call, inv *domain.Inverter) (string, *models.InlineKeyboardMarkup) {
	lang := c.lang
	id := strconv.FormatInt(inv.ID, 10)
	rated := b.t(lang, "bot.invset.power_unknown")
	if inv.RatedPowerW > 0 {
		source := b.t(lang, "bot.invset.source.unknown")
		switch inv.RatedPowerSource {
		case domain.RatedPowerFromRegister:
			source = b.t(lang, "bot.invset.source.register")
		case domain.RatedPowerFromUser:
			source = b.t(lang, "bot.invset.source.user")
		}
		rated = b.t(lang, "bot.invset.rated_value", map[string]any{"Watts": inv.RatedPowerW, "Source": source})
	}
	toggleLabel := b.t(lang, "bot.invset.btn_disable")
	if !inv.Enabled {
		toggleLabel = b.t(lang, "bot.invset.btn_enable")
	}
	lastSeen := b.t(lang, "bot.invset.last_seen_never")
	if inv.LastSeenAt != nil {
		// The date follows the catalogue layout (notify.date_format), like
		// every other date the bot shows; the clock time is plain.
		t := inv.LastSeenAt.In(c.home.Location())
		lastSeen = b.formatDate(lang, t) + " " + t.Format("15:04")
	}
	// The battery: what its discharges showed it holds.
	battery := b.t(lang, "bot.invset.battery_unknown")
	if kwh, ok := b.deps.Monitor.BatteryKWh(ctx, inv.ID); ok {
		battery = b.t(lang, "bot.invset.battery_kwh", map[string]any{"KWh": readingNumber(lang, math.Round(kwh*10)/10)})
	}
	model, serial := inv.Model, inv.Serial
	if model == "" {
		model = "-"
	}
	if serial == "" {
		serial = "-"
	}
	text := b.t(lang, "bot.invset.tech_title", map[string]any{
		"Name": inv.Name, "Model": model, "Serial": serial, "Address": inv.Address(), "Protocol": b.protocolName(lang, inv.Protocol),
		"Rated": rated, "Battery": battery, "Overheat": formatTemp(inv.OverheatTempC), "LastSeen": lastSeen,
	})
	kb := keyboard(
		row(btn(b.t(lang, "bot.invset.btn_power"), cbInv+"edit:power:"+id),
			btn(b.t(lang, "bot.invset.btn_overheat"), cbInv+"edit:overheat:"+id)),
		row(btn(b.t(lang, "bot.invset.btn_refresh_power"), cbInv+"refresh:"+id)),
		row(btn(toggleLabel, cbInv+"toggle:"+id)),
		row(btn(b.t(lang, "bot.invset.btn_delete"), cbInv+"del:"+id)),
		b.backRow(lang, cbInv+"menu:"+id),
	)
	return text, kb
}

// inverterModeLabel names the operating mode of inv; for ModeAuto with what
// it makes of the inverter now (a solar station once it produced solar
// power).
func (b *Bot) inverterModeLabel(lang domain.Language, inv *domain.Inverter) string {
	mode := inv.ModeOrAuto()
	label := b.t(lang, "bot.invset.mode."+string(mode))
	if mode != domain.ModeAuto {
		return label
	}
	st, _ := b.deps.Monitor.State(inv.ID)
	now := "bot.invset.mode_now.backup"
	if inv.SolarStation(st) {
		now = "bot.invset.mode_now.solar"
	}
	return label + " " + b.t(lang, now)
}

// modeMenu explains the operating modes of inv and offers them, the
// current one marked.
func (b *Bot) modeMenu(lang domain.Language, inv *domain.Inverter) (string, *models.InlineKeyboardMarkup) {
	sid := strconv.FormatInt(inv.ID, 10)
	var rows [][]models.InlineKeyboardButton
	for _, m := range domain.InverterModes {
		label := b.t(lang, "bot.invset.mode."+string(m))
		if m == inv.ModeOrAuto() {
			label = markOn + " " + label
		}
		rows = append(rows, row(btn(label, cbInv+"mode:"+string(m)+":"+sid)))
	}
	rows = append(rows, b.backRow(lang, cbInv+"menu:"+sid))
	text := b.t(lang, "bot.invset.mode_title", map[string]any{"Name": inv.Name, "Now": b.inverterModeLabel(lang, inv)})
	return text, keyboard(rows...)
}

// formatTemp renders a temperature without trailing zeros ("65", "62.5").
func formatTemp(c float64) string {
	return strconv.FormatFloat(c, 'f', -1, 64)
}

// cbInverter routes "inv:<arg>" callbacks.
func (b *Bot) cbInverter(ctx context.Context, c *call, arg string) {
	parts := strings.Split(arg, ":")
	lang := c.lang
	show := func(text string, kb *models.InlineKeyboardMarkup) {
		b.answer(ctx, c, "", false)
		b.edit(ctx, c, text, kb)
	}
	invalid := func() { b.answer(ctx, c, b.t(lang, "core.invalid_choice"), false) }

	switch parts[0] {
	case "list":
		show(b.inverterList(ctx, c))
		return
	case "rescan":
		b.answer(ctx, c, "", false)
		b.dropKeyboard(ctx, c)
		b.cmdRescan(ctx, c)
		return
	}

	// Every remaining action addresses one inverter: the id is the last part,
	// except for the alert toggles ("alert:<id>:<event>", built by
	// alertsKeyboard which appends the event type) where it is the middle one.
	if len(parts) < 2 {
		invalid()
		return
	}
	idPart := parts[len(parts)-1]
	if (parts[0] == "alert" || parts[0] == "ag") && len(parts) == 3 {
		idPart = parts[1]
	}
	id, err := strconv.ParseInt(idPart, 10, 64)
	if err != nil {
		invalid()
		return
	}
	inv, err := b.deps.Inverters.Get(ctx, c.home.ID, id)
	if err != nil {
		b.answer(ctx, c, b.errorMessage(lang, err), true)
		return
	}
	sid := strconv.FormatInt(id, 10)

	switch parts[0] {
	case "menu":
		show(b.inverterMenu(ctx, c, inv))
	case "tech":
		show(b.inverterTech(ctx, c, inv))
	case "alerts":
		b.showAlertGroups(ctx, c, inv)
	case "alertsall":
		b.showAlerts(ctx, c, inv)
	case "ag":
		if len(parts) != 3 {
			invalid()
			return
		}
		if err := b.toggleAlertGroup(ctx, c, inv, parts[2]); err != nil {
			b.answer(ctx, c, b.errorMessage(lang, err), true)
			return
		}
		b.showAlertGroups(ctx, c, inv)
	case "mode":
		if len(parts) == 2 {
			show(b.modeMenu(lang, inv))
			return
		}
		mode := domain.InverterMode(parts[1])
		if err := b.deps.Inverters.SetMode(ctx, c.home.ID, id, mode); err != nil {
			b.answer(ctx, c, b.errorMessage(lang, err), true)
			return
		}
		b.reloadMonitor(ctx, c)
		inv.Mode = mode
		b.answer(ctx, c, b.t(lang, "bot.invset.mode_saved", map[string]any{"Mode": b.inverterModeLabel(lang, inv)}), false)
		b.showMenu(ctx, c, id)
	case "alert":
		if len(parts) != 3 {
			invalid()
			return
		}
		if _, err := b.deps.Inverters.ToggleAlert(ctx, c.home.ID, id, domain.EventType(parts[2])); err != nil {
			b.answer(ctx, c, b.errorMessage(lang, err), true)
			return
		}
		b.showAlerts(ctx, c, inv)
	case "edit":
		if len(parts) != 3 {
			invalid()
			return
		}
		state, ok := inverterEditStates[parts[1]]
		if !ok {
			invalid()
			return
		}
		b.startInput(ctx, c, state, map[string]any{keyInvID: id})
	case "refresh":
		b.typing(ctx, c.chatID)
		watts, err := b.deps.Inverters.RefreshRatedPower(ctx, c.home.ID, id)
		if err != nil {
			b.answer(ctx, c, b.errorMessage(lang, err), true)
			return
		}
		if watts == 0 {
			b.answer(ctx, c, b.t(lang, "bot.invset.power_not_reported"), true)
			return
		}
		b.reloadMonitor(ctx, c)
		b.answer(ctx, c, b.t(lang, "bot.invset.power_refreshed", map[string]any{"Watts": watts}), false)
		b.showTech(ctx, c, id)
	case "trace":
		if err := b.deps.Inverters.SetGridTrace(ctx, c.home.ID, id, !inv.GridTrace); err != nil {
			b.answer(ctx, c, b.errorMessage(lang, err), true)
			return
		}
		b.reloadMonitor(ctx, c)
		key := "bot.invset.trace_on"
		if inv.GridTrace {
			key = "bot.invset.trace_off"
		}
		b.answer(ctx, c, b.t(lang, key), true)
		b.showMenu(ctx, c, id)
	case "toggle":
		if err := b.deps.Inverters.SetEnabled(ctx, c.home.ID, id, !inv.Enabled); err != nil {
			b.answer(ctx, c, b.errorMessage(lang, err), true)
			return
		}
		b.reloadMonitor(ctx, c)
		key := "bot.invset.enabled"
		if inv.Enabled {
			key = "bot.invset.disabled"
		}
		b.answer(ctx, c, b.t(lang, key), false)
		b.showTech(ctx, c, id)
	case "del":
		if len(parts) == 3 && parts[1] == "yes" {
			if err := b.deps.Inverters.Delete(ctx, c.home.ID, id); err != nil {
				b.answer(ctx, c, b.errorMessage(lang, err), true)
				return
			}
			b.reloadMonitor(ctx, c)
			b.answer(ctx, c, "", false)
			b.edit(ctx, c, b.t(lang, "bot.invset.deleted", map[string]any{"Name": inv.Name}), nil)
			text, kb := b.inverterList(ctx, c)
			b.reply(ctx, c, text, kb)
			return
		}
		// The safe way back first, the gentler pause named in the text.
		show(b.t(lang, "bot.invset.delete_confirm", map[string]any{"Name": inv.Name}), keyboard(
			row(btn(b.t(lang, "bot.invset.btn_keep"), cbInv+"tech:"+sid)),
			row(btn(b.t(lang, "bot.invset.btn_delete_yes"), cbInv+"del:yes:"+sid)),
		))
	default:
		invalid()
	}
}

// showMenu re-renders the inverter submenu after a change.
func (b *Bot) showMenu(ctx context.Context, c *call, id int64) {
	inv, err := b.deps.Inverters.Get(ctx, c.home.ID, id)
	if err != nil {
		b.reportError(ctx, c, err)
		return
	}
	text, kb := b.inverterMenu(ctx, c, inv)
	b.edit(ctx, c, text, kb)
}

// showTech re-renders the technical data after a change.
func (b *Bot) showTech(ctx context.Context, c *call, id int64) {
	inv, err := b.deps.Inverters.Get(ctx, c.home.ID, id)
	if err != nil {
		b.reportError(ctx, c, err)
		return
	}
	text, kb := b.inverterTech(ctx, c, inv)
	b.edit(ctx, c, text, kb)
}

// showAlertGroups renders the alerts of an inverter in groups: ✅ all of a
// group on, ⬜ all off, 🔸 some; every toggle a button away.
func (b *Bot) showAlertGroups(ctx context.Context, c *call, inv *domain.Inverter) {
	lang := c.lang
	alerts, err := b.deps.Inverters.Alerts(ctx, c.home.ID, inv.ID)
	if err != nil {
		b.answer(ctx, c, b.errorMessage(lang, err), true)
		return
	}
	sid := strconv.FormatInt(inv.ID, 10)
	rows := append(b.alertGroupRows(lang, alerts, cbInv+"ag:"+sid+":"),
		row(btn(b.t(lang, "bot.invset.btn_alerts_all"), cbInv+"alertsall:"+sid)), b.backRow(lang, cbInv+"menu:"+sid))
	b.answer(ctx, c, "", false)
	b.edit(ctx, c, b.t(lang, "bot.invset.alerts_title", map[string]any{"Name": inv.Name}), keyboard(rows...))
}

// alertGroupRows are one button per alert group (prefix + group key): ✅
// all of the group on, ⬜ all off, 🔸 some.
func (b *Bot) alertGroupRows(lang domain.Language, alerts map[domain.EventType]bool, prefix string) [][]models.InlineKeyboardButton {
	rows := make([][]models.InlineKeyboardButton, 0, len(alertGroups))
	for _, g := range alertGroups {
		on := 0
		for _, e := range g.events {
			if v, ok := alerts[e]; (!ok && e.OnByDefault()) || v {
				on++
			}
		}
		mark := markPart
		switch on {
		case len(g.events):
			mark = markOn
		case 0:
			mark = markOff
		}
		rows = append(rows, row(btn(mark+" "+b.t(lang, "bot.invset.group."+g.key), prefix+g.key)))
	}
	return rows
}

// toggleAlertGroup switches the alerts of group key off when all of them are
// on, on otherwise.
func (b *Bot) toggleAlertGroup(ctx context.Context, c *call, inv *domain.Inverter, key string) error {
	for _, g := range alertGroups {
		if g.key != key {
			continue
		}
		alerts, err := b.deps.Inverters.Alerts(ctx, c.home.ID, inv.ID)
		if err != nil {
			return err
		}
		all := true
		for _, e := range g.events {
			if v, ok := alerts[e]; ok && !v {
				all = false
			}
		}
		set := make(map[domain.EventType]bool, len(g.events))
		for _, e := range g.events {
			set[e] = !all
		}
		return b.deps.Inverters.SetAlerts(ctx, c.home.ID, inv.ID, set)
	}
	return &service.ValidationError{Reason: service.ReasonEvent}
}

// showAlerts renders the alert toggles of an inverter.
func (b *Bot) showAlerts(ctx context.Context, c *call, inv *domain.Inverter) {
	alerts, err := b.deps.Inverters.Alerts(ctx, c.home.ID, inv.ID)
	if err != nil {
		b.answer(ctx, c, b.errorMessage(c.lang, err), true)
		return
	}
	sid := strconv.FormatInt(inv.ID, 10)
	st, _ := b.deps.Monitor.State(inv.ID)
	solar := inv.SolarStation(st)
	title := b.t(c.lang, "bot.invset.alerts_title", map[string]any{"Name": inv.Name})
	if solar {
		title += "\n\n" + b.t(c.lang, "bot.invset.alerts_solar", map[string]any{"Mark": journalMark})
	}
	b.answer(ctx, c, "", false)
	b.edit(ctx, c, title, b.alertsKeyboard(c.lang, alerts, solar, cbInv+"alert:"+sid+":", b.t(c.lang, "core.back"), cbInv+"alerts:"+sid))
}

// reloadMonitor asks the monitor to pick up changed inverter rows.
func (b *Bot) reloadMonitor(ctx context.Context, c *call) {
	if err := b.deps.Monitor.Reload(ctx); err != nil {
		b.log.Warn("telegram: monitor reload", "user", c.home.ID, "err", err)
	}
}

// inverterEditStates maps the "inv:edit:<field>:<id>" field to its input state.
var inverterEditStates = map[string]fsm.State{
	"name":      stSettingsInvName,
	"power":     stSettingsInvPower,
	"threshold": stSettingsInvThreshold,
	"overheat":  stSettingsInvOverheat,
}

// inverterSaved reloads the monitor and shows where the change came from
// again: the technical data for the power and the overheat threshold, the
// inverter submenu otherwise.
func (b *Bot) inverterSaved(ctx context.Context, c *call, s *fsm.Session) {
	b.reloadMonitor(ctx, c)
	inv, err := b.deps.Inverters.Get(ctx, c.home.ID, s.Int64(keyInvID))
	if err != nil {
		b.reportError(ctx, c, err)
		return
	}
	text, kb := b.inverterMenu(ctx, c, inv)
	if s.State == stSettingsInvPower || s.State == stSettingsInvOverheat {
		text, kb = b.inverterTech(ctx, c, inv)
	}
	b.reply(ctx, c, b.t(c.lang, "bot.settings.saved")+"\n\n"+text, kb)
}

// inverterPrompt builds the prompt of a per-inverter input with a Back
// button to the submenu.
func (b *Bot) inverterPrompt(id string) func(ctx context.Context, c *call, s *fsm.Session) (string, *models.InlineKeyboardMarkup) {
	return func(_ context.Context, c *call, s *fsm.Session) (string, *models.InlineKeyboardMarkup) {
		return b.t(c.lang, id, map[string]any{"Min": minRatedPowerW, "Max": maxRatedPowerW,
				"MinTemp": service.MinOverheatTempC, "MaxTemp": service.MaxOverheatTempC}),
			keyboard(b.cancelRow(c.lang, cbSet+"cancel"))
	}
}

// registerInverterStates registers the settings_inv_* text inputs.
func (b *Bot) registerInverterStates() {
	b.registerTextInput(stSettingsInvName, textInput{
		prompt: b.inverterPrompt("bot.invset.prompt.name"),
		apply: func(ctx context.Context, c *call, s *fsm.Session, text string) error {
			return b.deps.Inverters.Rename(ctx, c.home.ID, s.Int64(keyInvID), text)
		},
		done: b.inverterSaved,
	})
	b.registerTextInput(stSettingsInvPower, textInput{
		prompt: b.inverterPrompt("bot.invset.prompt.power"),
		apply: func(ctx context.Context, c *call, s *fsm.Session, text string) error {
			watts, ok := parseWatts(text)
			if !ok || watts < minRatedPowerW || watts > maxRatedPowerW {
				return &service.ValidationError{Reason: service.ReasonRatedPower}
			}
			return b.deps.Inverters.SetRatedPower(ctx, c.home.ID, s.Int64(keyInvID), watts)
		},
		done: b.inverterSaved,
	})
	b.registerTextInput(stSettingsInvThreshold, textInput{
		prompt: b.inverterPrompt("bot.invset.prompt.threshold"),
		apply: func(ctx context.Context, c *call, s *fsm.Session, text string) error {
			pct, ok := parseInt(strings.TrimSuffix(strings.TrimSpace(text), "%"))
			if !ok {
				return &service.ValidationError{Reason: service.ReasonBatteryThreshold}
			}
			return b.deps.Inverters.SetBatteryThreshold(ctx, c.home.ID, s.Int64(keyInvID), pct)
		},
		done: b.inverterSaved,
	})
	b.registerTextInput(stSettingsInvOverheat, textInput{
		prompt: b.inverterPrompt("bot.invset.prompt.overheat"),
		apply: func(ctx context.Context, c *call, s *fsm.Session, text string) error {
			v, err := domain.ParseFloat(strings.TrimSuffix(strings.TrimSpace(text), "°"))
			if err != nil {
				return &service.ValidationError{Reason: service.ReasonOverheatTemp}
			}
			return b.deps.Inverters.SetOverheatTemp(ctx, c.home.ID, s.Int64(keyInvID), v)
		},
		done: b.inverterSaved,
	})
}
