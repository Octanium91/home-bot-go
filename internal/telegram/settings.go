package telegram

import (
	"context"
	"errors"
	"strings"
	"unicode/utf8"

	"github.com/go-telegram/bot/models"

	"github.com/Octanium91/home-bot-go/internal/domain"
	"github.com/Octanium91/home-bot-go/internal/fsm"
	"github.com/Octanium91/home-bot-go/internal/service"
)

// settings.go implements /settings: an inline menu ("set:" callbacks) whose
// leaves either open a picker (language, currency), toggle a meter of the
// home or start a one-value textInput dialogue (settings_* states).
// Inverter settings live in inverters.go ("inv:" callbacks) and are reached
// through the "Inverters" button; the photo readers in settings_ocr.go
// ("set:ocr").

// cmdSettings shows the settings menu as a new message.
func (b *Bot) cmdSettings(ctx context.Context, c *call) {
	text, kb := b.settingsMenu(ctx, c)
	b.reply(ctx, c, text, kb)
}

// settingsMenu renders the summary of the current settings and the menu.
func (b *Bot) settingsMenu(ctx context.Context, c *call) (string, *models.InlineKeyboardMarkup) {
	lang := c.lang
	st, err := b.deps.Home.Settings(ctx, c.home.ID)
	if err != nil {
		b.log.Error("telegram: load settings", "user", c.home.ID, "err", err)
		return b.t(lang, "core.error_generic"), nil
	}
	location := b.t(lang, "bot.settings.location_none")
	if loc, err := b.deps.Home.Location(ctx, c.home.ID); err == nil {
		location = loc.City + ", " + loc.Address
	} else if !errors.Is(err, domain.ErrNotFound) {
		b.log.Warn("telegram: load location", "user", c.home.ID, "err", err)
	}
	inverters := 0
	if invs, err := b.deps.Inverters.List(ctx, c.home.ID); err == nil {
		inverters = len(invs)
	}
	rentLine := b.t(lang, "bot.settings.rent_none", map[string]any{"Currency": string(st.RentCurrency)})
	if st.RentEnabled {
		rentLine = b.t(lang, "bot.settings.rent_line", map[string]any{
			"Rent": st.Rent().Format(lang), "RentDay": st.RentDay, "RentRemind": st.RentRemindDays,
		})
	}
	text := b.t(lang, "bot.settings.summary", map[string]any{
		"Language":    languageName(lang),
		"Timezone":    c.home.Timezone,
		"Location":    location,
		"RentLine":    rentLine,
		"Utilities":   onOff(st.UtilitiesEnabled),
		"MeterDay":    st.MeterDay,
		"MeterRemind": st.MeterRemindDays,
		"NotifyHour":  st.NotifyHour,
		"Inverters":   inverters,
		"History":     st.HistoryMonths,
		"Meters":      b.meterList(lang, st.Meters),
		"OCR":         b.ocrSummary(lang, st),
	})
	rows := [][]models.InlineKeyboardButton{
		row(btn(b.t(lang, "bot.settings.btn_language"), cbSet+"lang"),
			btn(b.t(lang, "bot.settings.btn_tz"), cbSet+"tz")),
		row(btn(b.t(lang, "bot.settings.btn_location"), cbSet+"location"),
			btn(b.t(lang, "bot.settings.btn_hour"), cbSet+"hour")),
		row(btn(b.t(lang, "bot.settings.btn_rent"), cbSet+"rent"),
			btn(b.t(lang, "bot.settings.btn_meters"), cbSet+"meters")),
		row(btn(b.t(lang, "bot.settings.btn_inverters"), cbSet+"inv"),
			btn(b.t(lang, "bot.settings.btn_history"), cbSet+"history")),
		row(btn(b.t(lang, "bot.settings.btn_ocr"), cbSet+"ocr")),
		row(toggleButton(st.UtilitiesEnabled, b.t(lang, "bot.settings.btn_utilities"), cbSet+"utilities")),
	}
	rows = append(rows, row(btn(b.t(lang, "bot.settings.btn_users"), cbUsers+"list")))
	if b.deps.Settings != nil {
		rows = append(rows, row(btn(b.t(lang, "bot.settings.btn_bot"), cbSet+"bot")))
	}
	rows = append(rows, row(btn(b.t(lang, "bot.settings.btn_close"), cbSet+"close")))
	return text, keyboard(rows...)
}

// meterList names the meters of the home ("⚡ Electricity, 💧 Cold water"),
// or says there are none.
func (b *Bot) meterList(lang domain.Language, meters []domain.MeterType) string {
	if len(meters) == 0 {
		return b.t(lang, "bot.settings.meters.none")
	}
	names := make([]string, 0, len(meters))
	for _, m := range meters {
		names = append(names, b.meterLabel(lang, m))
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
			b.backRow(lang, cbSet+"menu"),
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
		b.backRow(lang, cbSet+"menu"),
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
	var rows [][]models.InlineKeyboardButton
	var cur []models.InlineKeyboardButton
	for _, m := range domain.MeterTypes {
		cur = append(cur, toggleButton(st.HasMeter(m), b.meterLabel(lang, m), cbSet+"meters:t:"+string(m)))
		if len(cur) == 2 {
			rows = append(rows, cur)
			cur = nil
		}
	}
	rows = append(rows, cur,
		row(btn(b.t(lang, "bot.settings.meters.btn_day"), cbSet+"meters:day"),
			btn(b.t(lang, "bot.settings.meters.btn_remind"), cbSet+"meters:remind")),
		b.backRow(lang, cbSet+"menu"),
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
	case "", "menu":
		show(b.settingsMenu(ctx, c))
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
		show(b.t(lang, "bot.lang.choose"), languageKeyboard(cbLang))
	case "tz":
		b.startInput(ctx, c, stSettingsTimezone, nil)
	case "hour":
		b.startInput(ctx, c, stSettingsNotifyHour, nil)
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
			show(b.t(lang, "bot.settings.prompt.rent_currency"), b.currencyKeyboard(lang, cbSet+"cur:"))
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
		case "t":
			m := domain.MeterType(part(parts, 2))
			if !m.Valid() {
				b.answer(ctx, c, b.t(lang, "core.invalid_choice"), false)
				return
			}
			if err := b.updateSettings(ctx, c, func(st *domain.HomeSettings) { st.SetMeter(m, !st.HasMeter(m)) }); err != nil {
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
	case "utilities":
		if err := b.updateSettings(ctx, c, func(st *domain.HomeSettings) { st.UtilitiesEnabled = !st.UtilitiesEnabled }); err != nil {
			b.reportError(ctx, c, err)
			return
		}
		b.answer(ctx, c, b.t(lang, "bot.settings.saved"), false)
		show(b.settingsMenu(ctx, c))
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

// settingsSaved confirms a change and shows the settings menu again.
func (b *Bot) settingsSaved(ctx context.Context, c *call, _ *fsm.Session) {
	text, kb := b.settingsMenu(ctx, c)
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
		done: b.settingsSaved,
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
		done:   b.settingsSaved,
	})
	b.registerTextInput(stSettingsRentRemind, textInput{
		prompt: b.settingsPrompt("bot.settings.prompt.rent_remind"),
		apply:  b.intSetting(0, 28, service.ReasonRentRemindDays, func(st *domain.HomeSettings, n int) { st.RentRemindDays = n }),
		done:   b.settingsSaved,
	})
	b.registerTextInput(stSettingsMeterDay, textInput{
		prompt: b.settingsPrompt("bot.settings.prompt.meter_day"),
		apply:  b.intSetting(1, 31, service.ReasonMeterDay, func(st *domain.HomeSettings, n int) { st.MeterDay = n }),
		done:   b.settingsSaved,
	})
	b.registerTextInput(stSettingsMeterRemind, textInput{
		prompt: b.settingsPrompt("bot.settings.prompt.meter_remind"),
		apply:  b.intSetting(0, 28, service.ReasonMeterRemindDays, func(st *domain.HomeSettings, n int) { st.MeterRemindDays = n }),
		done:   b.settingsSaved,
	})
	b.registerTextInput(stSettingsNotifyHour, textInput{
		prompt: b.settingsPrompt("bot.settings.prompt.hour"),
		apply:  b.intSetting(0, 23, service.ReasonNotifyHour, func(st *domain.HomeSettings, n int) { st.NotifyHour = n }),
		done:   b.settingsSaved,
	})
	b.registerTextInput(stSettingsHistory, textInput{
		prompt: b.settingsPrompt("bot.settings.prompt.history"),
		apply: b.intSetting(domain.MinHistoryMonths, domain.MaxHistoryMonths, service.ReasonHistoryMonths,
			func(st *domain.HomeSettings, n int) { st.HistoryMonths = n }),
		done: b.settingsSaved,
	})
	b.registerTextInput(stSettingsTimezone, textInput{
		prompt: b.settingsPrompt("bot.settings.prompt.tz"),
		apply: func(ctx context.Context, c *call, _ *fsm.Session, text string) error {
			return b.deps.Home.SetTimezone(ctx, c.home, text)
		},
		done: b.settingsSaved,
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
		done: b.settingsSaved,
	})
	b.registerOCRStates()
	b.registerBotSettingsStates()
}
