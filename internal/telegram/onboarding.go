package telegram

import (
	"context"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/go-telegram/bot/models"

	"github.com/Octanium91/home-bot-go/internal/domain"
	"github.com/Octanium91/home-bot-go/internal/fsm"
	"github.com/Octanium91/home-bot-go/internal/service"
)

// wizard implements the cold-start onboarding dialogue described in
// docs/ARCHITECTURE.md section 3: language, location, whether the home is
// rented (then the rent parameters; an owned home only gives the currency
// of its payments), the meters of the home and their day, then the
// inverter discovery steps (discovery.go, shared with /rescan). It embeds
// *Bot so the step handlers can use every helper.
//
// Every step has a prompt (see prompt) that the router can re-send when the
// user sends something unrelated, so the wizard is resumable after /cancel
// or a restart: the session keeps the collected values under the key*
// constants below.
type wizard struct {
	*Bot
}

// Session keys of the wizard. Values must be JSON serialisable (numbers
// come back as float64; use the typed fsm.Session getters).
const (
	// keyFlow distinguishes the onboarding wizard from /rescan in the shared
	// inverter steps (flowOnboarding / flowRescan).
	keyFlow        = "flow"
	flowOnboarding = "onboarding"
	flowRescan     = "rescan"

	keyCity         = "city"
	keyRented       = "rented"        // bool: the home is rented
	keyRentAmount   = "rent_amount"   // minor units
	keyRentCurrency = "rent_currency" // ISO code (the household currency)
	keyRentDay      = "rent_day"
	keyRentRemind   = "rent_remind"
	keyMeters       = "meters" // []string: the meters of the home
)

// startOnboarding begins the wizard for a not-yet-onboarded user, or
// repeats the prompt of the step the user stopped at when a wizard session
// already exists (resume after /cancel, a restart or an unrelated message).
// A step stashed by a pending /reset confirmation is restored first.
func (b *Bot) startOnboarding(ctx context.Context, c *call) {
	sess, err := b.fsm.Current(ctx, c.actor.ID)
	if err != nil {
		b.reportError(ctx, c, err)
		return
	}
	if step, data, ok := wizardStep(sess); ok {
		if sess.State != step {
			if err := b.fsm.Start(ctx, c.actor.ID, step, data); err != nil {
				b.reportError(ctx, c, err)
				return
			}
			sess = &fsm.Session{UserID: c.home.ID, State: step, Data: data}
		}
		b.wizard.prompt(ctx, c, sess, step)
		return
	}
	data := map[string]any{keyFlow: flowOnboarding}
	if err := b.fsm.Start(ctx, c.actor.ID, stOnbLanguage, data); err != nil {
		b.reportError(ctx, c, err)
		return
	}
	b.log.Info("telegram: onboarding started", "user", c.home.ID)
	b.wizard.prompt(ctx, c, &fsm.Session{UserID: c.home.ID, State: stOnbLanguage, Data: data}, stOnbLanguage)
}

// resumeOnboarding continues the wizard after the language was changed
// through the global /language picker: a wizard that has not started or is
// still waiting at the language step moves on to the city step (the
// language is chosen already); any later step, including one stashed by a
// pending /reset confirmation, gets its prompt re-sent in the new language.
func (b *Bot) resumeOnboarding(ctx context.Context, c *call) {
	sess, err := b.fsm.Current(ctx, c.actor.ID)
	if err != nil {
		b.reportError(ctx, c, err)
		return
	}
	step, data, ok := wizardStep(sess)
	if ok && step != stOnbLanguage {
		b.startOnboarding(ctx, c)
		return
	}
	if !ok {
		data = map[string]any{keyFlow: flowOnboarding}
	}
	if err := b.fsm.Start(ctx, c.actor.ID, stOnbCity, data); err != nil {
		b.reportError(ctx, c, err)
		return
	}
	b.log.Info("telegram: onboarding started", "user", c.home.ID)
	b.wizard.prompt(ctx, c, &fsm.Session{UserID: c.home.ID, State: stOnbCity, Data: data}, stOnbCity)
}

// prompt sends the question of the given wizard step. s supplies the values
// collected so far (city for the address prompt, devices for the discovery
// list, the inverter id for the alert toggles).
func (w *wizard) prompt(ctx context.Context, c *call, s *fsm.Session, state fsm.State) {
	lang := c.lang
	switch state {
	case stOnbLanguage:
		w.reply(ctx, c, w.t(lang, "bot.onb.welcome"), languageKeyboard(cbOnbLang))
	case stOnbCity:
		w.replyT(ctx, c, "bot.onb.city")
	case stOnbAddress:
		w.replyT(ctx, c, "bot.onb.address", map[string]any{"City": s.String(keyCity)})
	case stOnbRentAsk:
		w.reply(ctx, c, w.t(lang, "bot.onb.rent_ask"), keyboard(
			row(btn(w.t(lang, "bot.onb.btn_rented"), cbOnbRent+"yes")),
			row(btn(w.t(lang, "bot.onb.btn_owned"), cbOnbRent+"no")),
		))
	case stOnbRentAmount:
		w.reply(ctx, c, w.t(lang, "bot.onb.rent_amount"), keyboard(
			row(btn(w.t(lang, "bot.onb.btn_owned"), cbOnbRent+"no"))))
	case stOnbRentCurrency:
		id := "bot.onb.rent_currency"
		if !wizardRented(s) {
			id = "bot.onb.home_currency"
		}
		w.reply(ctx, c, w.t(lang, id), w.currencyKeyboard(lang, cbOnbCur))
	case stOnbRentDay:
		w.replyT(ctx, c, "bot.onb.rent_day")
	case stOnbRentRemind:
		w.replyT(ctx, c, "bot.onb.rent_remind")
	case stOnbMeters:
		w.reply(ctx, c, w.t(lang, "bot.onb.meters"), w.metersKeyboard(lang, s))
	case stOnbMeterDay:
		w.reply(ctx, c, w.t(lang, "bot.onb.meter_day"),
			keyboard(row(btn(w.t(lang, "bot.onb.btn_last_day"), cbOnbMeterLast))))
	default:
		w.promptInverterStep(ctx, c, s, state)
	}
}

// next sends the prompt of state and returns it as the next FSM state.
func (w *wizard) next(ctx context.Context, c *call, s *fsm.Session, state fsm.State) (fsm.State, error) {
	w.prompt(ctx, c, s, state)
	return state, nil
}

// repeat answers an unexpected input by repeating the current prompt.
func (w *wizard) repeat(ctx context.Context, c *call, s *fsm.Session) (fsm.State, error) {
	if c.in.kind == inputCallback {
		w.answer(ctx, c, w.t(c.lang, "core.invalid_choice"), false)
	} else {
		// Text where the step wants a button: say so, then ask again.
		w.replyT(ctx, c, "core.use_buttons")
	}
	w.prompt(ctx, c, s, s.State)
	return s.State, nil
}

// stLanguage handles "onb:lang:<code>".
func (w *wizard) stLanguage(ctx context.Context, c *call, s *fsm.Session, ev fsm.Event) (fsm.State, error) {
	if ev.Kind != fsm.EventCallback || !strings.HasPrefix(ev.Data, cbOnbLang) {
		return w.repeat(ctx, c, s)
	}
	lang, ok := domain.ParseLanguage(strings.TrimPrefix(ev.Data, cbOnbLang))
	if !ok {
		w.answer(ctx, c, w.t(c.lang, "core.invalid_choice"), false)
		return s.State, nil
	}
	if err := w.deps.Home.SetLanguage(ctx, c.actor, lang); err != nil {
		return s.State, err
	}
	c.lang = lang
	w.setWizardCommands(ctx, c.chatID, lang)
	w.answer(ctx, c, "", false)
	w.edit(ctx, c, w.t(lang, "bot.onb.lang_set"), nil)
	return w.next(ctx, c, s, stOnbCity)
}

// stCity stores the city and asks for the address.
func (w *wizard) stCity(ctx context.Context, c *call, s *fsm.Session, ev fsm.Event) (fsm.State, error) {
	if ev.Kind != fsm.EventText {
		return w.repeat(ctx, c, s)
	}
	city := strings.TrimSpace(ev.Text)
	if city == "" || utf8.RuneCountInString(city) > service.MaxTextLen {
		return s.State, &service.ValidationError{Reason: service.ReasonCity}
	}
	s.Set(keyCity, city)
	return w.next(ctx, c, s, stOnbAddress)
}

// stAddress saves the location and asks whether the home is rented.
func (w *wizard) stAddress(ctx context.Context, c *call, s *fsm.Session, ev fsm.Event) (fsm.State, error) {
	if ev.Kind != fsm.EventText {
		return w.repeat(ctx, c, s)
	}
	if err := w.deps.Home.SaveLocation(ctx, c.home.ID, s.String(keyCity), ev.Text); err != nil {
		return s.State, err
	}
	return w.next(ctx, c, s, stOnbRentAsk)
}

// stRentAsk handles "onb:rent:yes|no": a rented home goes through the rent
// steps, an owned one only names the currency of its payments.
func (w *wizard) stRentAsk(ctx context.Context, c *call, s *fsm.Session, ev fsm.Event) (fsm.State, error) {
	if ev.Kind != fsm.EventCallback || !strings.HasPrefix(ev.Data, cbOnbRent) {
		return w.repeat(ctx, c, s)
	}
	rented := strings.TrimPrefix(ev.Data, cbOnbRent) == "yes"
	s.Set(keyRented, rented)
	w.answer(ctx, c, "", false)
	if rented {
		w.edit(ctx, c, w.t(c.lang, "bot.onb.rented_set"), nil)
		return w.next(ctx, c, s, stOnbRentAmount)
	}
	w.edit(ctx, c, w.t(c.lang, "bot.onb.owned_set"), nil)
	return w.next(ctx, c, s, stOnbRentCurrency)
}

// wizardRented reports whether the wizard goes through the rent steps (a
// session of an earlier version, which had no question, did).
func wizardRented(s *fsm.Session) bool {
	return !s.Has(keyRented) || s.Bool(keyRented)
}

// stRentAmount parses the monthly rent. "No, it is my own" (or a rent of
// 0) takes the path of an owned home instead.
func (w *wizard) stRentAmount(ctx context.Context, c *call, s *fsm.Session, ev fsm.Event) (fsm.State, error) {
	owned := func() (fsm.State, error) {
		s.Set(keyRented, false)
		s.Del(keyRentAmount)
		w.answer(ctx, c, "", false)
		w.edit(ctx, c, w.t(c.lang, "bot.onb.owned_set"), nil)
		return w.next(ctx, c, s, stOnbRentCurrency)
	}
	switch {
	case ev.Kind == fsm.EventCallback && ev.Data == cbOnbRent+"no":
		return owned()
	case ev.Kind != fsm.EventText:
		return w.repeat(ctx, c, s)
	}
	amount, err := parseAmount(ev.Text)
	if err != nil {
		return s.State, err
	}
	switch {
	case amount == 0:
		return owned()
	case amount < 0:
		return s.State, &service.ValidationError{Reason: service.ReasonAmount}
	}
	s.Set(keyRentAmount, amount)
	return w.next(ctx, c, s, stOnbRentCurrency)
}

// stRentCurrency handles "onb:cur:<code>".
func (w *wizard) stRentCurrency(ctx context.Context, c *call, s *fsm.Session, ev fsm.Event) (fsm.State, error) {
	if ev.Kind != fsm.EventCallback || !strings.HasPrefix(ev.Data, cbOnbCur) {
		return w.repeat(ctx, c, s)
	}
	cur := domain.Currency(strings.ToUpper(strings.TrimPrefix(ev.Data, cbOnbCur)))
	if !cur.Valid() {
		w.answer(ctx, c, w.t(c.lang, "core.invalid_choice"), false)
		return s.State, nil
	}
	s.Set(keyRentCurrency, string(cur))
	w.answer(ctx, c, "", false)
	if !wizardRented(s) {
		w.edit(ctx, c, w.t(c.lang, "bot.onb.home_currency_set", map[string]any{"Currency": string(cur)}), nil)
		return w.next(ctx, c, s, stOnbMeters)
	}
	w.edit(ctx, c, w.t(c.lang, "bot.onb.rent_currency_set", map[string]any{
		"Rent": domain.Money{Amount: s.Int64(keyRentAmount), Currency: cur}.String(),
	}), nil)
	return w.next(ctx, c, s, stOnbRentDay)
}

// stRentDay parses the due day (1..31).
func (w *wizard) stRentDay(ctx context.Context, c *call, s *fsm.Session, ev fsm.Event) (fsm.State, error) {
	if ev.Kind != fsm.EventText {
		return w.repeat(ctx, c, s)
	}
	day, ok := parseInt(ev.Text)
	if !ok || day < 1 || day > 31 {
		return s.State, &service.ValidationError{Reason: service.ReasonRentDay}
	}
	s.Set(keyRentDay, day)
	return w.next(ctx, c, s, stOnbRentRemind)
}

// stRentRemind parses how many days before the due day to remind (0..28).
func (w *wizard) stRentRemind(ctx context.Context, c *call, s *fsm.Session, ev fsm.Event) (fsm.State, error) {
	if ev.Kind != fsm.EventText {
		return w.repeat(ctx, c, s)
	}
	days, ok := parseInt(ev.Text)
	if !ok || days < 0 || days > 28 {
		return s.State, &service.ValidationError{Reason: service.ReasonRentRemindDays}
	}
	s.Set(keyRentRemind, days)
	return w.next(ctx, c, s, stOnbMeters)
}

// wizardMeters returns the meters picked in the wizard, in MeterTypes
// order: every meter until the user changes the picks.
func wizardMeters(s *fsm.Session) []domain.MeterType {
	raw, ok := s.Data[keyMeters]
	if !ok {
		return append([]domain.MeterType(nil), domain.MeterTypes...)
	}
	picked := map[domain.MeterType]bool{}
	switch v := raw.(type) {
	case []string:
		for _, m := range v {
			picked[domain.MeterType(m)] = true
		}
	case []any: // back from the JSONB session
		for _, m := range v {
			if str, ok := m.(string); ok {
				picked[domain.MeterType(str)] = true
			}
		}
	}
	out := []domain.MeterType{}
	for _, m := range domain.MeterTypes {
		if picked[m] {
			out = append(out, m)
		}
	}
	return out
}

// metersKeyboard is one toggle per meter type and Done.
func (w *wizard) metersKeyboard(lang domain.Language, s *fsm.Session) *models.InlineKeyboardMarkup {
	picked := wizardMeters(s)
	var rows [][]models.InlineKeyboardButton
	var cur []models.InlineKeyboardButton
	for _, m := range domain.MeterTypes {
		cur = append(cur, toggleButton(slices.Contains(picked, m), w.meterLabel(lang, m), cbOnbMtr+string(m)))
		if len(cur) == 2 {
			rows = append(rows, cur)
			cur = nil
		}
	}
	rows = append(rows, cur, row(btn(w.t(lang, "bot.onb.btn_meters_done"), cbOnbMtr+"done")))
	return keyboard(rows...)
}

// stMeters handles "onb:mtr:<meter>" (toggles the meter in place) and
// "onb:mtr:done": a home with meters goes on to their day, one without
// them is saved right away.
func (w *wizard) stMeters(ctx context.Context, c *call, s *fsm.Session, ev fsm.Event) (fsm.State, error) {
	if ev.Kind != fsm.EventCallback || !strings.HasPrefix(ev.Data, cbOnbMtr) {
		return w.repeat(ctx, c, s)
	}
	arg := strings.TrimPrefix(ev.Data, cbOnbMtr)
	picked := wizardMeters(s)
	if arg != "done" {
		m := domain.MeterType(arg)
		if !m.Valid() {
			w.answer(ctx, c, w.t(c.lang, "core.invalid_choice"), false)
			return s.State, nil
		}
		names := []string{}
		for _, x := range domain.MeterTypes {
			if (x == m) != slices.Contains(picked, x) {
				names = append(names, string(x))
			}
		}
		s.Set(keyMeters, names)
		w.answer(ctx, c, "", false)
		w.setKeyboard(ctx, c.chatID, c.in.messageID, w.metersKeyboard(c.lang, s))
		return s.State, nil
	}
	w.answer(ctx, c, "", false)
	w.edit(ctx, c, w.t(c.lang, "bot.onb.meters_set", map[string]any{"Meters": w.meterList(c.lang, picked)}), nil)
	if len(picked) == 0 {
		return w.saveHome(ctx, c, s, domain.DefaultHomeSettings(c.home.ID).MeterDay)
	}
	return w.next(ctx, c, s, stOnbMeterDay)
}

// stMeterDay parses the meter submission day (text 1..31 or the "last day
// of month" button = 31) and saves the home.
func (w *wizard) stMeterDay(ctx context.Context, c *call, s *fsm.Session, ev fsm.Event) (fsm.State, error) {
	var day int
	switch {
	case ev.Kind == fsm.EventCallback && ev.Data == cbOnbMeterLast:
		day = 31
		w.answer(ctx, c, "", false)
		w.dropKeyboard(ctx, c)
	case ev.Kind == fsm.EventText:
		d, ok := parseInt(ev.Text)
		if !ok || d < 1 || d > 31 {
			return s.State, &service.ValidationError{Reason: service.ReasonMeterDay}
		}
		day = d
	default:
		return w.repeat(ctx, c, s)
	}
	return w.saveHome(ctx, c, s, day)
}

// saveHome persists the home settings collected by the wizard, sums them
// up and starts the network discovery, whose "scanning…" message is the
// prompt of the next step.
func (w *wizard) saveHome(ctx context.Context, c *call, s *fsm.Session, meterDay int) (fsm.State, error) {
	lang := c.lang
	settings := domain.DefaultHomeSettings(c.home.ID)
	settings.RentEnabled = wizardRented(s) && s.Int64(keyRentAmount) > 0
	settings.RentCurrency = domain.Currency(s.String(keyRentCurrency))
	if settings.RentEnabled {
		settings.RentAmount = s.Int64(keyRentAmount)
		settings.RentDay = s.Int(keyRentDay)
		settings.RentRemindDays = s.Int(keyRentRemind)
	}
	settings.Meters = wizardMeters(s)
	settings.MeterDay = meterDay
	if err := w.deps.Home.SaveSettings(ctx, settings); err != nil {
		return s.State, err
	}

	lines := []string{w.t(lang, "bot.onb.saved_title")}
	if settings.RentEnabled {
		lines = append(lines, w.t(lang, "bot.onb.saved_rent", map[string]any{
			"Rent": settings.Rent().Format(lang), "RentDay": settings.RentDay, "Remind": settings.RentRemindDays,
		}))
	} else {
		lines = append(lines, w.t(lang, "bot.onb.saved_no_rent", map[string]any{"Currency": string(settings.RentCurrency)}))
	}
	if len(settings.Meters) > 0 {
		lines = append(lines, w.t(lang, "bot.onb.saved_meters", map[string]any{
			"Meters": w.meterList(lang, settings.Meters), "MeterDay": settings.MeterDay, "MeterRmnd": settings.MeterRemindDays,
		}))
	} else {
		lines = append(lines, w.t(lang, "bot.onb.saved_no_meters"))
	}
	lines = append(lines, w.t(lang, "bot.onb.saved_ocr", map[string]any{"Readers": w.ocrSummary(lang, settings)}))
	lines = append(lines, w.t(lang, "bot.onb.saved_footer", map[string]any{"NotifyHr": settings.NotifyHour}))
	w.reply(ctx, c, strings.Join(lines, "\n"), nil)

	// Hardware discovery: the scan runs in the background and reports back
	// through the onb_discovery handler (see discovery.go).
	s.Set(keyFlow, flowOnboarding)
	w.startScan(ctx, c)
	return stOnbDiscovery, nil
}

// finishOnboarding marks the user as onboarded, reloads the monitor and
// shows the main menu. It is called by the shared inverter steps when the
// wizard flow ends (after the alert toggles or when no inverter was chosen).
func (b *Bot) finishOnboarding(ctx context.Context, c *call) error {
	if err := b.deps.Home.CompleteOnboarding(ctx, c.home); err != nil {
		return err
	}
	if err := b.deps.Monitor.Reload(ctx); err != nil {
		b.log.Warn("telegram: monitor reload after onboarding", "user", c.home.ID, "err", err)
	}
	b.log.Info("telegram: onboarding completed", "user", c.home.ID)
	b.setChatCommands(ctx, c.chatID, c.lang, c.actor.Role)
	if _, err := b.sendMarkup(ctx, c.chatID, b.t(c.lang, "bot.onb.done"), b.mainMenu(c.lang, c.actor.Role)); err != nil {
		b.log.Warn("telegram: send onboarding done", "chat", c.chatID, "err", err)
	}
	return nil
}

// parseInt parses a small integer typed by a human ("15", " 15 ", "15.").
func parseInt(text string) (int, bool) {
	text = strings.TrimSpace(text)
	text = strings.TrimRight(text, ".")
	n, err := strconv.Atoi(text)
	if err != nil {
		return 0, false
	}
	return n, true
}
