package telegram

import (
	"context"
	"errors"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/go-telegram/bot/models"

	"github.com/Octanium91/home-bot-go/internal/domain"
	"github.com/Octanium91/home-bot-go/internal/fsm"
	"github.com/Octanium91/home-bot-go/internal/service"
)

// settings.go implements /settings: an inline menu ("set:" callbacks). Its
// first screen has what is the person's own (🔔 the alerts and the digests,
// settings_me.go; the language) and the areas of the home, each a screen
// with a Back to the first one:
//
//	set:money  💰 the rent, the meters, the hour of the reminders, the utilities
//	set:inv    ☀️ the inverters (inverters.go, "inv:" callbacks)
//	set:ai     🤖 the keys and the servers (set:prov), the assistant (set:ast),
//	           the photos (set:ocr), the voice (set:stt), the usage (set:aiu)
//	usr:open   👥 the people (users.go), a message of their own
//	set:home   📍 the address, the time zone, the history kept
//	set:sys    🛠 the build, the news, the look for new versions (set:upd),
//	           what is set at installation (set:bot) and the reset
//
// The leaves open a picker (language, time zone, hour, currency), toggle a
// meter of the home or start a one-value textInput dialogue (settings_*
// states), and come back to the screen they were opened from. "set:more",
// the 🧰 More of earlier builds, opens the first screen.

// keyFromProviders marks a key or an address asked for from 🔑 Keys and
// servers: the answer comes back there, not to 📷 Photos.
const keyFromProviders = "from_providers"

// commonZones are the time zones offered as buttons.
var commonZones = []string{"Europe/Kyiv", "Europe/Warsaw", "Europe/Berlin", "Europe/London"}

// commonHours are the reminder hours offered as buttons.
var commonHours = []int{8, 9, 10, 12, 18, 20}

// cmdSettings shows the settings of the caller as a new message.
func (b *Bot) cmdSettings(ctx context.Context, c *call) {
	text, kb := b.settingsScreen(ctx, c)
	b.reply(ctx, c, text, kb)
}

// settingsMenu renders the owner's settings: what is their own (the alerts
// and the digests, the language), then the home's by area. Each area is a
// screen of its own with a Back to here.
func (b *Bot) settingsMenu(ctx context.Context, c *call) (string, *models.InlineKeyboardMarkup) {
	lang := c.lang
	inverters := 0
	if invs, err := b.deps.Inverters.List(ctx, c.home.ID); err == nil {
		inverters = len(invs)
	}
	rows := [][]models.InlineKeyboardButton{
		row(btn(b.t(lang, "bot.settings.btn_mine"), cbMe+"menu")),
		row(btn(languageName(lang), cbSet+"lang")),
		row(btn(b.t(lang, "bot.settings.btn_money"), cbSet+"money")),
		row(btn(b.t(lang, "bot.settings.btn_inverters", map[string]any{"Count": inverters}), cbSet+"inv")),
		row(btn(b.t(lang, "bot.settings.btn_ai"), cbSet+"ai")),
		row(btn(b.t(lang, "bot.settings.btn_users"), cbUsers+"open")),
		row(btn(b.t(lang, "bot.settings.btn_home"), cbSet+"home")),
		row(btn(b.t(lang, "bot.settings.btn_sys"), cbSet+"sys")),
		row(btn(b.t(lang, "bot.settings.btn_close"), cbSet+"close")),
	}
	return b.t(lang, "bot.settings.summary"), keyboard(rows...)
}

// moneyMenu is 💰 of the settings: the rent, the meters, the hour of the
// reminders and the utilities (their line of the home status and their
// reminder).
func (b *Bot) moneyMenu(ctx context.Context, c *call) (string, *models.InlineKeyboardMarkup) {
	lang := c.lang
	st, err := b.deps.Home.Settings(ctx, c.home.ID)
	if err != nil {
		b.log.Error("telegram: load settings", "user", c.home.ID, "err", err)
		return b.t(lang, "core.error_generic"), keyboard(b.backRow(lang, cbSet+"menu"))
	}
	rent := b.t(lang, "bot.settings.btn_rent_none")
	if st.RentEnabled {
		rent = b.t(lang, "bot.settings.btn_rent", map[string]any{"Rent": st.Rent().Format(lang), "Day": st.RentDay})
	}
	meters := b.t(lang, "bot.settings.btn_meters_none")
	if len(st.Meters) > 0 {
		meters = b.t(lang, "bot.settings.btn_meters", map[string]any{"Day": st.MeterDay})
	}
	rows := [][]models.InlineKeyboardButton{
		row(btn(rent, cbSet+"rent")),
		row(btn(meters, cbSet+"meters")),
		row(btn(b.t(lang, "bot.settings.btn_hour", map[string]any{"Hour": st.NotifyHour}), cbSet+"hour")),
		row(toggleButton(st.UtilitiesEnabled, b.t(lang, "bot.settings.btn_utilities"), cbSet+"utilities")),
	}
	if st.UtilitiesEnabled {
		rows = append(rows, row(btn(b.t(lang, "bot.settings.btn_util_remind", map[string]any{"State": b.utilityRemindState(lang, st)}), cbSet+"util")))
	}
	rows = append(rows, b.backRow(lang, cbSet+"menu"))
	return b.t(lang, "bot.settings.money_title"), keyboard(rows...)
}

// aiMenu is 🤖 of the settings: the keys and the servers of the models,
// then what the models do (the assistant, the photos, the voice) and what
// they cost.
func (b *Bot) aiMenu(ctx context.Context, c *call) (string, *models.InlineKeyboardMarkup) {
	lang := c.lang
	st, err := b.deps.Home.Settings(ctx, c.home.ID)
	if err != nil {
		return b.t(lang, "core.error_generic"), keyboard(b.backRow(lang, cbSet+"menu"))
	}
	rows := [][]models.InlineKeyboardButton{row(btn(b.t(lang, "bot.settings.btn_prov"), cbSet+"prov"))}
	if b.deps.Assistant != nil {
		rows = append(rows, row(btn(b.t(lang, "assistant.settings.btn_more", map[string]any{"State": b.assistantSummary(lang, st)}), cbSet+"ast")))
	}
	rows = append(rows,
		row(btn(b.t(lang, "bot.settings.btn_ocr", map[string]any{"Readers": b.ocrSummary(lang, st)}), cbSet+"ocr")),
		row(btn(b.t(lang, "voice.settings.btn_more", map[string]any{"State": b.voiceSummary(lang, st)}), cbSet+"stt")))
	if b.deps.Repos.AIUsage != nil {
		rows = append(rows, row(btn(b.t(lang, "bot.settings.ai.btn"), cbSet+"aiu")))
	}
	rows = append(rows, b.backRow(lang, cbSet+"menu"))
	return b.t(lang, "bot.settings.ai_title"), keyboard(rows...)
}

// provMenu is 🔑 Keys and servers: the Google key and the address of the
// home server, which the photos, the assistant, the voice and the digests
// share. note (the check of a key just entered, may be empty) goes below.
func (b *Bot) provMenu(ctx context.Context, c *call, note string) (string, *models.InlineKeyboardMarkup) {
	lang := c.lang
	st, err := b.deps.Home.Settings(ctx, c.home.ID)
	if err != nil {
		return b.t(lang, "core.error_generic"), keyboard(b.backRow(lang, cbSet+"ai"))
	}
	cfgs := b.readerConfigs(st.OCR)
	ol, gm := cfgs[0], cfgs[1]
	url := ol.url
	if url == "" {
		url = b.t(lang, "bot.settings.ocr.no_url")
	}
	key := b.t(lang, "bot.settings.ocr.no_key")
	if gm.key != "" {
		key = maskKey(gm.key)
	}
	text := b.t(lang, "bot.settings.prov_title", map[string]any{"Key": key, "URL": url})
	if note != "" {
		text += "\n\n" + note
	}
	return text, keyboard(
		row(btn(b.t(lang, "bot.settings.ocr.btn_key"), cbSet+"prov:key")),
		row(btn(b.t(lang, "bot.settings.ocr.btn_url"), cbSet+"prov:url")),
		b.backRow(lang, cbSet+"ai"),
	)
}

// homeMenu is 📍 of the settings: the address, the time zone and the
// history kept.
func (b *Bot) homeMenu(ctx context.Context, c *call) (string, *models.InlineKeyboardMarkup) {
	lang := c.lang
	st, err := b.deps.Home.Settings(ctx, c.home.ID)
	if err != nil {
		return b.t(lang, "core.error_generic"), keyboard(b.backRow(lang, cbSet+"menu"))
	}
	location := b.t(lang, "bot.settings.location_none")
	if loc, err := b.deps.Home.Location(ctx, c.home.ID); err == nil {
		location = loc.City + ", " + loc.Address
	} else if !errors.Is(err, domain.ErrNotFound) {
		b.log.Warn("telegram: load location", "user", c.home.ID, "err", err)
	}
	return b.t(lang, "bot.settings.home_title", map[string]any{"Location": location}), keyboard(
		row(btn(b.t(lang, "bot.settings.btn_location"), cbSet+"location")),
		row(btn("🕒 "+c.home.Timezone, cbSet+"tz")),
		row(btn(b.t(lang, "bot.settings.btn_history", map[string]any{"Months": st.HistoryMonths}), cbSet+"history")),
		b.backRow(lang, cbSet+"menu"),
	)
}

// sysMenu is 🛠 of the settings, the bot itself: the build and what is
// new, whether it looks for new versions, what is set at installation and
// the reset.
func (b *Bot) sysMenu(c *call) (string, *models.InlineKeyboardMarkup) {
	lang := c.lang
	rows := [][]models.InlineKeyboardButton{row(btn(b.t(lang, "bot.help.btn_about"), cbHelp+"about"))}
	if b.deps.Changes != nil {
		rows[0] = append(rows[0], btn(b.t(lang, "bot.about.btn_changes"), cbChanges+"open"))
	}
	if b.lookingForUpdates() {
		rows = append(rows, row(toggleButton(!b.deps.Settings.Get().UpdateCheckOff, b.t(lang, "bot.update.btn_toggle"), cbSet+"upd")))
	}
	if b.deps.Settings != nil {
		rows = append(rows, row(btn(b.t(lang, "bot.settings.btn_bot"), cbSet+"bot")))
	}
	rows = append(rows, row(btn(b.t(lang, "bot.settings.btn_reset"), cbSet+"reset")), b.backRow(lang, cbSet+"menu"))
	return b.t(lang, "bot.settings.sys_title"), keyboard(rows...)
}

// utilityRemindState names the utilities reminder: off, or its day and
// how often it comes again.
func (b *Bot) utilityRemindState(lang domain.Language, st *domain.HomeSettings) string {
	if st.UtilitiesDay <= 0 {
		return b.t(lang, "bot.settings.util_off")
	}
	return b.t(lang, "bot.settings.util_on", map[string]any{"Day": st.UtilitiesDay, "Every": st.UtilitiesRepeatDays})
}

// utilityMenu sets the utilities reminder: the day of the month (or off)
// and every how many days it comes again while the bill is not recorded.
func (b *Bot) utilityMenu(ctx context.Context, c *call) (string, *models.InlineKeyboardMarkup) {
	lang := c.lang
	st, err := b.deps.Home.Settings(ctx, c.home.ID)
	if err != nil {
		return b.t(lang, "core.error_generic"), nil
	}
	mark := func(on bool, label string) string {
		if on {
			return markOn + " " + label
		}
		return label
	}
	rows := [][]models.InlineKeyboardButton{row(btn(mark(st.UtilitiesDay == 0, b.t(lang, "bot.settings.util_btn_off")), cbSet+"util:d:0"))}
	var days []models.InlineKeyboardButton
	for d := 1; d <= 31; d++ {
		days = append(days, btn(mark(st.UtilitiesDay == d, strconv.Itoa(d)), cbSet+"util:d:"+strconv.Itoa(d)))
		if len(days) == 7 || d == 31 {
			rows, days = append(rows, days), nil
		}
	}
	if st.UtilitiesDay > 0 {
		var every []models.InlineKeyboardButton
		for _, n := range domain.UtilitiesRepeatChoices {
			every = append(every, btn(mark(st.UtilitiesRepeatDays == n, b.t(lang, "bot.settings.util_every", map[string]any{"Days": n})), cbSet+"util:r:"+strconv.Itoa(n)))
		}
		rows = append(rows, every)
	}
	rows = append(rows, b.backRow(lang, cbSet+"money"))
	return b.t(lang, "bot.settings.util_title", map[string]any{"State": b.utilityRemindState(lang, st)}), keyboard(rows...)
}

// hourMenu offers the common reminder hours, the current one ticked, and a
// typed one.
func (b *Bot) hourMenu(ctx context.Context, c *call) (string, *models.InlineKeyboardMarkup) {
	lang := c.lang
	cur := -1
	if st, err := b.deps.Home.Settings(ctx, c.home.ID); err == nil {
		cur = st.NotifyHour
	}
	var hours []models.InlineKeyboardButton
	for _, h := range commonHours {
		label := strconv.Itoa(h) + ":00"
		if h == cur {
			label = markOn + " " + label
		}
		hours = append(hours, btn(label, cbSet+"hour:"+strconv.Itoa(h)))
	}
	return b.t(lang, "bot.settings.hour_title"), keyboard(hours[:3], hours[3:],
		row(btn(b.t(lang, "bot.settings.btn_other_hour"), cbSet+"hour:other")),
		b.backRow(lang, cbSet+"money"))
}

// tzMenu offers the common time zones, the current one ticked, and a typed
// one.
func (b *Bot) tzMenu(c *call) (string, *models.InlineKeyboardMarkup) {
	lang := c.lang
	var rows [][]models.InlineKeyboardButton
	for _, z := range commonZones {
		label := z
		if z == c.home.Timezone {
			label = markOn + " " + z
		}
		rows = append(rows, row(btn(label, cbSet+"tz:"+z)))
	}
	rows = append(rows, row(btn(b.t(lang, "bot.settings.btn_other_tz"), cbSet+"tz:other")), b.backRow(lang, cbSet+"home"))
	return b.t(lang, "bot.settings.tz_title", map[string]any{"Zone": c.home.Timezone}), keyboard(rows...)
}

// setTimezone changes the time zone of the home and of its people, whose
// reminders and quiet nights follow it.
func (b *Bot) setTimezone(ctx context.Context, c *call, tz string) error {
	if err := b.deps.Home.SetTimezone(ctx, c.home, tz); err != nil {
		return err
	}
	people, err := b.deps.Home.Members(ctx, c.home.ID, false)
	if err != nil {
		b.log.Warn("telegram: load the people for the time zone", "home", c.home.ID, "err", err)
		return nil
	}
	for _, m := range people {
		if m.ID != c.home.ID && m.Timezone != c.home.Timezone {
			if err := b.deps.Home.SetTimezone(ctx, m, c.home.Timezone); err != nil {
				b.log.Warn("telegram: set the time zone of a member", "member", m.ID, "err", err)
			}
		}
	}
	return nil
}

// meterList names the meters of the home ("⚡ Electricity, 💧 Cold water"),
// or says there are none.
func (b *Bot) meterList(lang domain.Language, meters []domain.MeterType) string {
	if len(meters) == 0 {
		return b.t(lang, "bot.settings.meters.none")
	}
	names := make([]string, 0, len(meters))
	for _, m := range meters {
		switch m {
		case domain.MeterElectricityDay:
			// The two zones are one meter: the electricity, day and night.
			names = append(names, meterIcons[domain.MeterElectricity]+" "+b.t(lang, "meter.electricity_two_zone"))
		case domain.MeterElectricityNight:
			if !slices.Contains(meters, domain.MeterElectricityDay) {
				names = append(names, b.meterLabel(lang, m))
			}
		default:
			names = append(names, b.meterLabel(lang, m))
		}
	}
	return strings.Join(names, ", ")
}

// rentMenu renders the rent submenu: whether the home is rented, then the
// rent parameters (an owned home keeps only the currency of its payments).
func (b *Bot) rentMenu(ctx context.Context, c *call) (string, *models.InlineKeyboardMarkup) {
	lang := c.lang
	st, err := b.deps.Home.Settings(ctx, c.home.ID)
	if err != nil {
		return b.t(lang, "core.error_generic"), nil
	}
	rented := row(toggleButton(st.RentEnabled, b.t(lang, "bot.settings.rent.btn_rented"), cbSet+"rent:toggle"))
	if !st.RentEnabled {
		return b.t(lang, "bot.settings.rent.title_off", map[string]any{"Currency": string(st.RentCurrency)}), keyboard(
			rented,
			row(btn(b.t(lang, "bot.settings.rent.btn_currency"), cbSet+"rent:currency")),
			b.backRow(lang, cbSet+"money"),
		)
	}
	text := b.t(lang, "bot.settings.rent.title", map[string]any{
		"Rent": st.Rent().Format(lang), "Day": st.RentDay, "Remind": st.RentRemindDays,
	})
	kb := keyboard(
		rented,
		row(btn(b.t(lang, "bot.settings.rent.btn_amount"), cbSet+"rent:amount"),
			btn(b.t(lang, "bot.settings.rent.btn_currency"), cbSet+"rent:currency")),
		row(btn(b.t(lang, "bot.settings.rent.btn_day"), cbSet+"rent:day"),
			btn(b.t(lang, "bot.settings.rent.btn_remind"), cbSet+"rent:remind")),
		b.backRow(lang, cbSet+"money"),
	)
	return text, kb
}

// metersMenu renders the meter-readings submenu: the submission day, the
// reminder and the meters of the home (one toggle per meter type).
func (b *Bot) metersMenu(ctx context.Context, c *call) (string, *models.InlineKeyboardMarkup) {
	lang := c.lang
	st, err := b.deps.Home.Settings(ctx, c.home.ID)
	if err != nil {
		return b.t(lang, "core.error_generic"), nil
	}
	text := b.t(lang, "bot.settings.meters.title", map[string]any{
		"Day": st.MeterDay, "Remind": st.MeterRemindDays, "Meters": b.meterList(lang, st.Meters),
	})
	// The electricity on a row of its own, with its zones next to it: one,
	// or day and night apart; the other meters two to a row.
	electricity := row(toggleButton(st.HasKind(domain.MeterElectricity), b.meterLabel(lang, domain.MeterElectricity), cbSet+"meters:t:"+string(domain.MeterElectricity)))
	if st.HasKind(domain.MeterElectricity) {
		electricity = append(electricity, toggleButton(st.TwoZone(), b.t(lang, "bot.settings.meters.btn_two_zone"), cbSet+"meters:zones"))
	}
	rows := [][]models.InlineKeyboardButton{electricity}
	var cur []models.InlineKeyboardButton
	for _, m := range domain.MeterTypes {
		if m == domain.MeterElectricity {
			continue
		}
		cur = append(cur, toggleButton(st.HasKind(m), b.meterLabel(lang, m), cbSet+"meters:t:"+string(m)))
		if len(cur) == 2 {
			rows = append(rows, cur)
			cur = nil
		}
	}
	rows = append(rows, cur,
		row(btn(b.t(lang, "bot.settings.meters.btn_day"), cbSet+"meters:day"),
			btn(b.t(lang, "bot.settings.meters.btn_remind"), cbSet+"meters:remind")),
		b.backRow(lang, cbSet+"money"),
	)
	return text, keyboard(rows...)
}

// cbSettings routes "set:<arg>" callbacks.
func (b *Bot) cbSettings(ctx context.Context, c *call, arg string) {
	parts := strings.Split(arg, ":")
	lang := c.lang
	show := func(text string, kb *models.InlineKeyboardMarkup) {
		b.answer(ctx, c, "", false)
		b.edit(ctx, c, text, kb)
	}
	switch parts[0] {
	case "", "menu", "more":
		// "set:more" was 🧰 More, whose rows are in the areas now: its
		// buttons in older messages open the settings.
		show(b.settingsMenu(ctx, c))
	case "money":
		show(b.moneyMenu(ctx, c))
	case "ai":
		show(b.aiMenu(ctx, c))
	case "prov":
		switch part(parts, 1) {
		case "":
			show(b.provMenu(ctx, c, ""))
		case "key":
			b.startInput(ctx, c, stSettingsGeminiKey, map[string]any{keyFromProviders: true})
		case "url":
			b.startInput(ctx, c, stSettingsOllamaURL, map[string]any{keyFromProviders: true})
		default:
			b.answer(ctx, c, b.t(lang, "core.invalid_choice"), false)
		}
	case "home":
		show(b.homeMenu(ctx, c))
	case "sys":
		show(b.sysMenu(c))
	case "upd":
		if !b.lookingForUpdates() {
			b.answer(ctx, c, b.t(lang, "core.invalid_choice"), false)
			return
		}
		on := b.deps.Settings.Get().UpdateCheckOff // off now: turned on
		if !b.setUpdateCheck(ctx, c, on) {
			return
		}
		text, kb := b.sysMenu(c)
		b.edit(ctx, c, text, kb)
	case "close":
		b.answer(ctx, c, "", false)
		b.dropKeyboard(ctx, c)
	case "cancel":
		// Cancel button of the text prompts.
		if err := b.fsm.Cancel(ctx, c.actor.ID); err != nil {
			b.reportError(ctx, c, err)
			return
		}
		show(b.t(lang, "core.cancelled"), nil)
	case "lang":
		kb := languageKeyboard(cbLang)
		kb.InlineKeyboard = append(kb.InlineKeyboard, b.backRow(lang, cbSet+"menu"))
		show(b.t(lang, "bot.lang.choose"), kb)
	case "reset":
		b.answer(ctx, c, "", false)
		b.cmdReset(ctx, c)
	case "tz":
		switch z := strings.Join(parts[1:], ":"); z {
		case "":
			show(b.tzMenu(c))
		case "other":
			b.startInput(ctx, c, stSettingsTimezone, nil)
		default:
			if err := b.setTimezone(ctx, c, z); err != nil {
				b.reportError(ctx, c, err)
				return
			}
			b.answer(ctx, c, b.t(lang, "bot.settings.saved"), false)
			text, kb := b.homeMenu(ctx, c)
			b.edit(ctx, c, text, kb)
		}
	case "hour":
		switch arg := part(parts, 1); arg {
		case "":
			show(b.hourMenu(ctx, c))
		case "other":
			b.startInput(ctx, c, stSettingsNotifyHour, nil)
		default:
			h, err := strconv.Atoi(arg)
			if err != nil || h < 0 || h > 23 {
				b.answer(ctx, c, b.t(lang, "core.invalid_choice"), false)
				return
			}
			if err := b.updateSettings(ctx, c, func(st *domain.HomeSettings) { st.NotifyHour = h }); err != nil {
				b.reportError(ctx, c, err)
				return
			}
			b.answer(ctx, c, b.t(lang, "bot.settings.saved"), false)
			text, kb := b.moneyMenu(ctx, c)
			b.edit(ctx, c, text, kb)
		}
	case "history":
		b.startInput(ctx, c, stSettingsHistory, nil)
	case "location":
		b.startInput(ctx, c, stSettingsCity, nil)
	case "rent":
		if len(parts) == 1 {
			show(b.rentMenu(ctx, c))
			return
		}
		switch parts[1] {
		case "toggle":
			st, err := b.deps.Home.Settings(ctx, c.home.ID)
			if err != nil {
				b.reportError(ctx, c, err)
				return
			}
			if !st.RentEnabled && st.RentAmount <= 0 {
				// A rent without an amount is no rent: ask for it, its due
				// day and the reminder first, and switch it on with them.
				b.startInput(ctx, c, stSettingsRentOnAmount, nil)
				return
			}
			if err := b.updateSettings(ctx, c, func(st *domain.HomeSettings) { st.RentEnabled = !st.RentEnabled }); err != nil {
				b.reportError(ctx, c, err)
				return
			}
			b.answer(ctx, c, b.t(lang, "bot.settings.saved"), false)
			text, kb := b.rentMenu(ctx, c)
			b.edit(ctx, c, text, kb)
		case "amount":
			b.startInput(ctx, c, stSettingsRentAmount, nil)
		case "currency":
			kb := b.currencyKeyboard(lang, cbSet+"cur:")
			kb.InlineKeyboard = append(kb.InlineKeyboard, b.backRow(lang, cbSet+"rent"))
			show(b.t(lang, "bot.settings.prompt.rent_currency"), kb)
		case "day":
			b.startInput(ctx, c, stSettingsRentDay, nil)
		case "remind":
			b.startInput(ctx, c, stSettingsRentRemind, nil)
		default:
			b.answer(ctx, c, b.t(lang, "core.invalid_choice"), false)
		}
	case "cur":
		if len(parts) < 2 {
			b.answer(ctx, c, b.t(lang, "core.invalid_choice"), false)
			return
		}
		cur := domain.Currency(strings.ToUpper(parts[1]))
		err := b.updateSettings(ctx, c, func(st *domain.HomeSettings) { st.RentCurrency = cur })
		if err != nil {
			b.reportError(ctx, c, err)
			return
		}
		b.answer(ctx, c, b.t(lang, "bot.settings.saved"), false)
		text, kb := b.rentMenu(ctx, c)
		b.edit(ctx, c, text, kb)
	case "meters":
		if len(parts) == 1 {
			show(b.metersMenu(ctx, c))
			return
		}
		switch parts[1] {
		case "day":
			b.startInput(ctx, c, stSettingsMeterDay, nil)
		case "remind":
			b.startInput(ctx, c, stSettingsMeterRemind, nil)
		case "zones":
			if err := b.updateSettings(ctx, c, func(st *domain.HomeSettings) { st.SetTwoZone(!st.TwoZone()) }); err != nil {
				b.reportError(ctx, c, err)
				return
			}
			b.answer(ctx, c, b.t(lang, "bot.settings.saved"), false)
			text, kb := b.metersMenu(ctx, c)
			b.edit(ctx, c, text, kb)
		case "t":
			m := domain.MeterType(part(parts, 2))
			if !slices.Contains(domain.MeterTypes, m) {
				b.answer(ctx, c, b.t(lang, "core.invalid_choice"), false)
				return
			}
			if err := b.updateSettings(ctx, c, func(st *domain.HomeSettings) { st.SetMeter(m, !st.HasKind(m)) }); err != nil {
				b.reportError(ctx, c, err)
				return
			}
			b.answer(ctx, c, b.t(lang, "bot.settings.saved"), false)
			text, kb := b.metersMenu(ctx, c)
			b.edit(ctx, c, text, kb)
		default:
			b.answer(ctx, c, b.t(lang, "core.invalid_choice"), false)
		}
	case "ocr":
		b.cbOCRSettings(ctx, c, strings.Join(parts[1:], ":"))
	case "ast":
		b.cbAssistantSettings(ctx, c, strings.Join(parts[1:], ":"))
	case "aiu":
		b.cbAIUsage(ctx, c, strings.Join(parts[1:], ":"))
	case "stt":
		b.cbVoiceSettings(ctx, c, strings.Join(parts[1:], ":"))
	case "utilities":
		if err := b.updateSettings(ctx, c, func(st *domain.HomeSettings) { st.UtilitiesEnabled = !st.UtilitiesEnabled }); err != nil {
			b.reportError(ctx, c, err)
			return
		}
		b.answer(ctx, c, b.t(lang, "bot.settings.saved"), false)
		show(b.moneyMenu(ctx, c))
	case "util":
		n, err := strconv.Atoi(part(parts, 2))
		switch {
		case part(parts, 1) == "":
			b.answer(ctx, c, "", false)
			show(b.utilityMenu(ctx, c))
			return
		case err != nil || (part(parts, 1) == "d" && (n < 0 || n > 31)) || (part(parts, 1) == "r" && !slices.Contains(domain.UtilitiesRepeatChoices, n)):
			b.answer(ctx, c, b.t(lang, "core.invalid_choice"), false)
			return
		}
		if err := b.updateSettings(ctx, c, func(st *domain.HomeSettings) {
			if part(parts, 1) == "d" {
				st.UtilitiesDay = n
			} else {
				st.UtilitiesRepeatDays = n
			}
		}); err != nil {
			b.reportError(ctx, c, err)
			return
		}
		b.answer(ctx, c, b.t(lang, "bot.settings.saved"), false)
		show(b.utilityMenu(ctx, c))
	case "inv":
		show(b.inverterList(ctx, c))
	case "bot":
		b.cbBotSettings(ctx, c, parts)
	default:
		b.answer(ctx, c, b.t(lang, "core.invalid_choice"), false)
	}
}

// updateSettings loads the home settings, applies fn and saves them (the
// service validates the result). The per-user lock keeps two changes at
// once (a double tap, a prompt and a button) from losing one of them.
func (b *Bot) updateSettings(ctx context.Context, c *call, fn func(*domain.HomeSettings)) error {
	unlock := b.lockUser(c.home.ID)
	defer unlock()
	st, err := b.deps.Home.Settings(ctx, c.home.ID)
	if err != nil {
		return err
	}
	fn(st)
	return b.deps.Home.SaveSettings(ctx, st)
}

// moneySaved confirms a change of 💰 (the hour of the reminders) and shows
// it again.
func (b *Bot) moneySaved(ctx context.Context, c *call, _ *fsm.Session) {
	text, kb := b.moneyMenu(ctx, c)
	b.reply(ctx, c, b.t(c.lang, "bot.settings.saved")+"\n\n"+text, kb)
}

// metersSaved confirms a change of the meter readings and shows their menu
// again.
func (b *Bot) metersSaved(ctx context.Context, c *call, _ *fsm.Session) {
	text, kb := b.metersMenu(ctx, c)
	b.reply(ctx, c, b.t(c.lang, "bot.settings.saved")+"\n\n"+text, kb)
}

// homeSaved confirms a change of 📍 (the address, the time zone, the
// history) and shows it again.
func (b *Bot) homeSaved(ctx context.Context, c *call, _ *fsm.Session) {
	text, kb := b.homeMenu(ctx, c)
	b.reply(ctx, c, b.t(c.lang, "bot.settings.saved")+"\n\n"+text, kb)
}

// settingsPrompt builds a prompt function for a "bot.settings.prompt.<name>"
// message with a Cancel button.
func (b *Bot) settingsPrompt(id string) func(ctx context.Context, c *call, s *fsm.Session) (string, *models.InlineKeyboardMarkup) {
	return func(_ context.Context, c *call, _ *fsm.Session) (string, *models.InlineKeyboardMarkup) {
		return b.t(c.lang, id), keyboard(b.cancelRow(c.lang, cbSet+"cancel"))
	}
}

// intSetting builds an apply function that parses an integer within
// [lo, hi] and stores it through set; out-of-range input is reported with
// the validation reason (mapped to "bot.validation.<reason>").
func (b *Bot) intSetting(lo, hi int, reason string, set func(*domain.HomeSettings, int)) func(context.Context, *call, *fsm.Session, string) error {
	return func(ctx context.Context, c *call, _ *fsm.Session, text string) error {
		n, ok := parseInt(text)
		if !ok || n < lo || n > hi {
			return &service.ValidationError{Reason: reason}
		}
		return b.updateSettings(ctx, c, func(st *domain.HomeSettings) { set(st, n) })
	}
}

// legacyEnableRent marked the rent amount prompt that switched the rent on
// before settings_rent_on_* asked for it in full (sessions stored then).
const legacyEnableRent = "enable_rent"

// rentSaved confirms the rent switched on and shows the rent menu again.
func (b *Bot) rentSaved(ctx context.Context, c *call, _ *fsm.Session) {
	text, kb := b.rentMenu(ctx, c)
	b.reply(ctx, c, b.t(c.lang, "bot.settings.saved")+"\n\n"+text, kb)
}

// registerSettingsStates registers the settings_* text inputs.
func (b *Bot) registerSettingsStates() {
	b.registerTextInput(stSettingsRentAmount, textInput{
		prompt: b.settingsPrompt("bot.settings.prompt.rent_amount"),
		apply: func(ctx context.Context, c *call, s *fsm.Session, text string) error {
			amount, err := parseAmount(text)
			if err != nil {
				return err
			}
			if amount < 0 {
				return &service.ValidationError{Reason: service.ReasonAmount}
			}
			// A rent of 0 is no rent. A prompt opened before the rent was
			// switched on through settings_rent_on_* still switches it on.
			return b.updateSettings(ctx, c, func(st *domain.HomeSettings) {
				st.RentAmount = amount
				switch {
				case amount == 0:
					st.RentEnabled = false
				case s.Bool(legacyEnableRent):
					st.RentEnabled = true
				}
			})
		},
		done: b.rentSaved,
	})
	// The rent switched on: its amount, due day and reminder, saved together
	// at the end (the service notes since when the rent is followed).
	b.registerTextInput(stSettingsRentOnAmount, textInput{
		prompt: func(ctx context.Context, c *call, _ *fsm.Session) (string, *models.InlineKeyboardMarkup) {
			return b.t(c.lang, "bot.settings.prompt.rent_on_amount", map[string]any{"Currency": string(b.homeCurrency(ctx, c))}),
				keyboard(b.cancelRow(c.lang, cbSet+"cancel"))
		},
		apply: func(_ context.Context, _ *call, s *fsm.Session, text string) error {
			amount, err := parseAmount(text)
			if err != nil {
				return err
			}
			if amount <= 0 {
				return &service.ValidationError{Reason: service.ReasonAmount}
			}
			s.Set(keyRentAmount, amount)
			return nil
		},
		next: stSettingsRentOnDay,
	})
	b.registerTextInput(stSettingsRentOnDay, textInput{
		prompt: b.settingsPrompt("bot.settings.prompt.rent_day"),
		apply: func(_ context.Context, _ *call, s *fsm.Session, text string) error {
			day, ok := parseInt(text)
			if !ok || day < 1 || day > 31 {
				return &service.ValidationError{Reason: service.ReasonRentDay}
			}
			s.Set(keyRentDay, day)
			return nil
		},
		next: stSettingsRentOnRemind,
	})
	b.registerTextInput(stSettingsRentOnRemind, textInput{
		prompt: b.settingsPrompt("bot.settings.prompt.rent_remind"),
		apply: func(ctx context.Context, c *call, s *fsm.Session, text string) error {
			days, ok := parseInt(text)
			if !ok || days < 0 || days > 28 {
				return &service.ValidationError{Reason: service.ReasonRentRemindDays}
			}
			return b.updateSettings(ctx, c, func(st *domain.HomeSettings) {
				st.RentEnabled, st.RentAmount = true, s.Int64(keyRentAmount)
				st.RentDay, st.RentRemindDays = s.Int(keyRentDay), days
			})
		},
		done: b.rentSaved,
	})
	b.registerTextInput(stSettingsRentDay, textInput{
		prompt: b.settingsPrompt("bot.settings.prompt.rent_day"),
		apply:  b.intSetting(1, 31, service.ReasonRentDay, func(st *domain.HomeSettings, n int) { st.RentDay = n }),
		done:   b.rentSaved,
	})
	b.registerTextInput(stSettingsRentRemind, textInput{
		prompt: b.settingsPrompt("bot.settings.prompt.rent_remind"),
		apply:  b.intSetting(0, 28, service.ReasonRentRemindDays, func(st *domain.HomeSettings, n int) { st.RentRemindDays = n }),
		done:   b.rentSaved,
	})
	b.registerTextInput(stSettingsMeterDay, textInput{
		prompt: b.settingsPrompt("bot.settings.prompt.meter_day"),
		apply:  b.intSetting(1, 31, service.ReasonMeterDay, func(st *domain.HomeSettings, n int) { st.MeterDay = n }),
		done:   b.metersSaved,
	})
	b.registerTextInput(stSettingsMeterRemind, textInput{
		prompt: b.settingsPrompt("bot.settings.prompt.meter_remind"),
		apply:  b.intSetting(0, 28, service.ReasonMeterRemindDays, func(st *domain.HomeSettings, n int) { st.MeterRemindDays = n }),
		done:   b.metersSaved,
	})
	b.registerTextInput(stSettingsNotifyHour, textInput{
		prompt: b.settingsPrompt("bot.settings.prompt.hour"),
		apply:  b.intSetting(0, 23, service.ReasonNotifyHour, func(st *domain.HomeSettings, n int) { st.NotifyHour = n }),
		done:   b.moneySaved,
	})
	b.registerTextInput(stSettingsHistory, textInput{
		prompt: b.settingsPrompt("bot.settings.prompt.history"),
		apply: b.intSetting(domain.MinHistoryMonths, domain.MaxHistoryMonths, service.ReasonHistoryMonths,
			func(st *domain.HomeSettings, n int) { st.HistoryMonths = n }),
		done: b.homeSaved,
	})
	b.registerTextInput(stSettingsTimezone, textInput{
		prompt: b.settingsPrompt("bot.settings.prompt.tz"),
		apply: func(ctx context.Context, c *call, _ *fsm.Session, text string) error {
			return b.setTimezone(ctx, c, text)
		},
		done: b.homeSaved,
	})
	// Location is a two-step input: city, then address.
	b.registerTextInput(stSettingsCity, textInput{
		prompt: b.settingsPrompt("bot.settings.prompt.city"),
		apply: func(_ context.Context, _ *call, s *fsm.Session, text string) error {
			city := strings.TrimSpace(text)
			if city == "" || utf8.RuneCountInString(city) > service.MaxTextLen {
				return &service.ValidationError{Reason: service.ReasonCity}
			}
			s.Set(keyCity, city)
			return nil
		},
		next: stSettingsAddress,
	})
	b.registerTextInput(stSettingsAddress, textInput{
		prompt: b.settingsPrompt("bot.settings.prompt.address"),
		apply: func(ctx context.Context, c *call, s *fsm.Session, text string) error {
			return b.deps.Home.SaveLocation(ctx, c.home.ID, s.String(keyCity), text)
		},
		done: b.homeSaved,
	})
	b.registerOCRStates()
	b.registerAssistantStates()
	b.registerAIUsageStates()
	b.registerVoiceStates()
	b.registerListStates()
	b.registerDeviceStates()
	b.registerWiFiStates()
	b.registerScheduleStates()
	b.registerBotSettingsStates()
}
