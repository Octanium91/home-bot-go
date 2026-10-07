package telegram

import (
	"context"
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
//	inv:menu:<id>            submenu of one inverter
//	inv:alerts:<id>          alert toggles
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

// inverterMenu renders the details and actions of one inverter.
func (b *Bot) inverterMenu(c *call, inv *domain.Inverter) (string, *models.InlineKeyboardMarkup) {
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
	enabled := b.t(lang, "core.on")
	toggleLabel := b.t(lang, "bot.invset.btn_disable")
	if !inv.Enabled {
		enabled = b.t(lang, "core.off")
		toggleLabel = b.t(lang, "bot.invset.btn_enable")
	}
	lastSeen := b.t(lang, "bot.invset.last_seen_never")
	if inv.LastSeenAt != nil {
		// The date follows the catalogue layout (notify.date_format), like
		// every other date the bot shows; the clock time is plain.
		t := inv.LastSeenAt.In(c.home.Location())
		lastSeen = b.formatDate(lang, t) + " " + t.Format("15:04")
	}
	model := inv.Model
	if model == "" {
		model = "-"
	}
	serial := inv.Serial
	if serial == "" {
		serial = "-"
	}
	text := b.t(lang, "bot.invset.title", map[string]any{
		"Name":      inv.Name,
		"Model":     model,
		"Serial":    serial,
		"Address":   inv.Address(),
		"Protocol":  b.protocolName(lang, inv.Protocol),
		"Rated":     rated,
		"Threshold": inv.BatteryLowPct,
		"Overheat":  formatTemp(inv.OverheatTempC),
		"Mode":      b.inverterModeLabel(lang, inv),
		"Enabled":   enabled,
		"LastSeen":  lastSeen,
	})
	kb := keyboard(
		row(btn(b.t(lang, "bot.invset.btn_alerts"), cbInv+"alerts:"+id),
			btn(b.t(lang, "bot.invset.btn_status"), domain.CBInverterStatus+id)),
		row(btn(b.t(lang, "bot.invset.btn_mode"), cbInv+"mode:"+id)),
		row(btn(b.t(lang, "bot.invset.btn_rename"), cbInv+"edit:name:"+id),
			btn(b.t(lang, "bot.invset.btn_power"), cbInv+"edit:power:"+id)),
		row(btn(b.t(lang, "bot.invset.btn_threshold"), cbInv+"edit:threshold:"+id),
			btn(b.t(lang, "bot.invset.btn_overheat"), cbInv+"edit:overheat:"+id)),
		row(btn(b.t(lang, "bot.invset.btn_refresh_power"), cbInv+"refresh:"+id)),
		row(btn(toggleLabel, cbInv+"toggle:"+id),
			btn(b.t(lang, "bot.invset.btn_delete"), cbInv+"del:"+id)),
		row(btn(b.t(lang, "bot.invset.btn_list"), cbInv+"list")),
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
	if parts[0] == "alert" && len(parts) == 3 {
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
		show(b.inverterMenu(c, inv))
	case "alerts":
		b.showAlerts(ctx, c, inv)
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
		b.showMenu(ctx, c, id)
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
		show(b.t(lang, "bot.invset.delete_confirm", map[string]any{"Name": inv.Name}),
			b.yesNoKeyboard(lang, cbInv+"del:yes:"+sid, cbInv+"menu:"+sid))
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
	text, kb := b.inverterMenu(c, inv)
	b.edit(ctx, c, text, kb)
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
	b.edit(ctx, c, title, b.alertsKeyboard(c.lang, alerts, solar, cbInv+"alert:"+sid+":", b.t(c.lang, "core.back"), cbInv+"menu:"+sid))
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

// inverterSaved reloads the monitor and shows the inverter submenu again.
func (b *Bot) inverterSaved(ctx context.Context, c *call, s *fsm.Session) {
	b.reloadMonitor(ctx, c)
	inv, err := b.deps.Inverters.Get(ctx, c.home.ID, s.Int64(keyInvID))
	if err != nil {
		b.reportError(ctx, c, err)
		return
	}
	text, kb := b.inverterMenu(c, inv)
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
