package telegram

import (
	"context"
	"slices"
	"strconv"
	"strings"

	"github.com/go-telegram/bot/models"

	"github.com/Octanium91/home-bot-go/internal/domain"
	"github.com/Octanium91/home-bot-go/internal/fsm"
	"github.com/Octanium91/home-bot-go/internal/service"
)

// wizard implements the cold-start onboarding dialogue described in
// docs/ARCHITECTURE.md section 3, in four parts named on top of every
// question ("Step 2 of 4 · Home"): the language; the home (the currency of
// its payments, whether it is rented, then the rent, its day and its
// reminder); the meters and their day; the inverter (whether there is one,
// then the discovery steps of discovery.go, shared with /rescan). The usual
// answers are buttons, a number can be typed as well, and every question of
// the home and the meters has a Back. It embeds *Bot so the step handlers
// can use every helper.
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

	keyCity         = "city"          // the city typed before the address (/settings)
	keyRented       = "rented"        // bool: the home is rented
	keyRentAmount   = "rent_amount"   // minor units
	keyRentCurrency = "rent_currency" // ISO code (the household currency)
	keyRentDay      = "rent_day"
	keyRentRemind   = "rent_remind"
	keyMeters       = "meters" // []string: the meters of the home
)

// wizardSteps is the number of parts the wizard counts in its head line.
const wizardSteps = 4

// quickDays are the days of the month offered as buttons; the last day of
// the month (31) has a button of its own.
var quickDays = []int{1, 5, 10, 15, 20, 25}

// quickReminds are the rent reminders offered as buttons, in days before
// the due day.
var quickReminds = []int{0, 1, 3, 7}

// quickThresholds are the battery levels offered as buttons.
var quickThresholds = []int{20, 30, 40, 50}

// wizardPart returns the part of the wizard a step belongs to: its number
// and the key of its name ("bot.onb.part.<key>"); 0 for none.
func wizardPart(state fsm.State) (int, string) {
	switch state {
	case stOnbLanguage:
		return 1, "language"
	case stOnbRentCurrency, stOnbRentAsk, stOnbRentAmount, stOnbRentDay, stOnbRentRemind:
		return 2, "home"
	case stOnbMeters, stOnbMeterDay:
		return 3, "meters"
	case stOnbInvAsk, stOnbDiscovery, stOnbInvSerial, stOnbInvManualHost, stOnbInvManualProtocol,
		stOnbInvPower, stOnbInvThreshold, stOnbInvAlerts:
		return 4, "inverter"
	}
	return 0, ""
}

// stepHead is the line on top of a question of the wizard ("Step 2 of 4 ·
// Home"), with its line break; "" outside the wizard (/rescan goes through
// the inverter steps as well).
func (b *Bot) stepHead(lang domain.Language, s *fsm.Session, state fsm.State) string {
	n, part := wizardPart(state)
	if n == 0 || s.String(keyFlow) == flowRescan {
		return ""
	}
	return b.t(lang, "bot.onb.progress", map[string]any{
		"N": n, "Of": wizardSteps, "Part": b.t(lang, "bot.onb.part."+part),
	}) + "\n"
}

// startOnboarding begins the wizard for a not-yet-onboarded user, or
// repeats the prompt of the step the user stopped at when a wizard session
// already exists (resume after /cancel, a restart or an unrelated message).
// A step stashed by a pending /reset confirmation is restored first; a
// session left at the city or the address by an earlier version, which
// asked for them, goes on at the currency.
func (b *Bot) startOnboarding(ctx context.Context, c *call) {
	sess, err := b.fsm.Current(ctx, c.actor.ID)
	if err != nil {
		b.reportError(ctx, c, err)
		return
	}
	if step, data, ok := wizardStep(sess); ok {
		if step == stOnbCity || step == stOnbAddress {
			step = stOnbRentCurrency
		}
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
// still waiting at the language step moves on to the currency (the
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
	if err := b.fsm.Start(ctx, c.actor.ID, stOnbRentCurrency, data); err != nil {
		b.reportError(ctx, c, err)
		return
	}
	b.log.Info("telegram: onboarding started", "user", c.home.ID)
	b.wizard.prompt(ctx, c, &fsm.Session{UserID: c.home.ID, State: stOnbRentCurrency, Data: data}, stOnbRentCurrency)
}

// prompt sends the question of the given wizard step, its part on top. s
// supplies the values collected so far (the currency and the rent for the
// rent prompts, the meters picked, devices for the discovery list, the
// inverter id for the alerts).
func (w *wizard) prompt(ctx context.Context, c *call, s *fsm.Session, state fsm.State) {
	lang := c.lang
	ask := func(text string, kb *models.InlineKeyboardMarkup) {
		w.reply(ctx, c, w.stepHead(lang, s, state)+text, kb)
	}
	back := w.backRow(lang, cbOnbBack+string(state))
	switch state {
	case stOnbLanguage:
		w.reply(ctx, c, w.t(lang, "bot.onb.welcome")+"\n\n"+w.stepHead(lang, s, state)+w.t(lang, "bot.onb.language"),
			languageKeyboard(cbOnbLang))
	case stOnbRentCurrency:
		kb := w.currencyKeyboard(lang, cbOnbCur)
		kb.InlineKeyboard = append(kb.InlineKeyboard, back)
		ask(w.t(lang, "bot.onb.home_currency"), kb)
	case stOnbRentAsk:
		ask(w.t(lang, "bot.onb.rent_ask"), keyboard(
			row(btn(w.t(lang, "bot.onb.btn_rented"), cbOnbRent+"yes"), btn(w.t(lang, "bot.onb.btn_owned"), cbOnbRent+"no")),
			back))
	case stOnbRentAmount:
		ask(w.t(lang, "bot.onb.rent_amount", map[string]any{"Currency": s.String(keyRentCurrency)}), keyboard(back))
	case stOnbRentDay:
		rent := domain.Money{Amount: s.Int64(keyRentAmount), Currency: domain.Currency(s.String(keyRentCurrency))}
		ask(w.t(lang, "bot.onb.rent_day", map[string]any{"Rent": rent.Format(lang)}), w.dayKeyboard(lang, cbOnbRentDay, back))
	case stOnbRentRemind:
		ask(w.t(lang, "bot.onb.rent_remind"), w.remindKeyboard(lang, back))
	case stOnbMeters:
		ask(w.t(lang, "bot.onb.meters"), w.metersKeyboard(lang, s))
	case stOnbMeterDay:
		ask(w.t(lang, "bot.onb.meter_day"), w.dayKeyboard(lang, cbOnbMeterDay, back))
	case stOnbInvAsk:
		ask(w.t(lang, "bot.onb.inverter_ask"), keyboard(
			row(btn(w.t(lang, "bot.onb.btn_inv_yes"), cbOnbInv+"yes"), btn(w.t(lang, "bot.onb.btn_inv_no"), cbOnbInv+"no")),
			back))
	default:
		w.promptInverterStep(ctx, c, s, state)
	}
}

// dayKeyboard offers the usual days of the month (prefix + day; 31 for the
// last day of the month) above the extra rows.
func (b *Bot) dayKeyboard(lang domain.Language, prefix string, extra ...[]models.InlineKeyboardButton) *models.InlineKeyboardMarkup {
	days := make([]models.InlineKeyboardButton, 0, len(quickDays))
	for _, d := range quickDays {
		days = append(days, btn(strconv.Itoa(d), prefix+strconv.Itoa(d)))
	}
	rows := [][]models.InlineKeyboardButton{days, row(btn(b.t(lang, "bot.onb.btn_last_day"), prefix+"31"))}
	return keyboard(append(rows, extra...)...)
}

// remindKeyboard offers the usual rent reminders ("onb:rrem:<days>").
func (b *Bot) remindKeyboard(lang domain.Language, extra ...[]models.InlineKeyboardButton) *models.InlineKeyboardMarkup {
	var rows [][]models.InlineKeyboardButton
	for i := 0; i < len(quickReminds); i += 2 {
		var r []models.InlineKeyboardButton
		for _, d := range quickReminds[i:min(i+2, len(quickReminds))] {
			r = append(r, btn(upperFirst(b.remindPhrase(lang, d)), cbOnbRentRemind+strconv.Itoa(d)))
		}
		rows = append(rows, r)
	}
	return keyboard(append(rows, extra...)...)
}

// dayPhrase says when in the month: "5 числа", "в последний день месяца".
func (b *Bot) dayPhrase(lang domain.Language, day int) string {
	if day >= 31 {
		return b.t(lang, "bot.onb.day_last")
	}
	return b.t(lang, "bot.onb.day", map[string]any{"Day": day})
}

// remindPhrase says when a reminder comes: "в сам день", "за 3 дня".
func (b *Bot) remindPhrase(lang domain.Language, days int) string {
	if days <= 0 {
		return b.t(lang, "bot.onb.remind_same_day")
	}
	return b.n(lang, "bot.onb.remind_before", days)
}

// quickDay parses the day of a day button ("last" of an earlier version is
// the last day of the month).
func quickDay(arg string) (int, bool) {
	if arg == "last" {
		return 31, true
	}
	d, err := strconv.Atoi(arg)
	return d, err == nil && d >= 1 && d <= 31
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

// withBack lets the Back button of a step ("onb:back:<step>") return to the
// step before it, the answers given kept; the Back of a question answered
// already is only answered.
func (w *wizard) withBack(h stateHandler) stateHandler {
	return func(ctx context.Context, c *call, s *fsm.Session, ev fsm.Event) (fsm.State, error) {
		if ev.Kind != fsm.EventCallback || !strings.HasPrefix(ev.Data, cbOnbBack) {
			return h(ctx, c, s, ev)
		}
		if fsm.State(strings.TrimPrefix(ev.Data, cbOnbBack)) != s.State {
			w.answer(ctx, c, w.t(c.lang, "core.invalid_choice"), false)
			return s.State, nil
		}
		w.answer(ctx, c, "", false)
		w.dropKeyboard(ctx, c)
		return w.next(ctx, c, s, prevStep(s, s.State))
	}
}

// prevStep is the step Back returns to from state.
func prevStep(s *fsm.Session, state fsm.State) fsm.State {
	switch state {
	case stOnbRentAsk:
		return stOnbRentCurrency
	case stOnbRentAmount:
		return stOnbRentAsk
	case stOnbRentDay:
		return stOnbRentAmount
	case stOnbRentRemind:
		return stOnbRentDay
	case stOnbMeters:
		if wizardRented(s) {
			return stOnbRentRemind
		}
		return stOnbRentAsk
	case stOnbMeterDay:
		return stOnbMeters
	case stOnbInvAsk:
		if len(wizardMeters(s)) > 0 {
			return stOnbMeterDay
		}
		return stOnbMeters
	}
	return stOnbLanguage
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
	return w.next(ctx, c, s, stOnbRentCurrency)
}

// stLocation takes a session left at the city or the address by an earlier
// version, which asked for them: the wizard goes on at the currency (the
// address stays in /settings).
func (w *wizard) stLocation(ctx context.Context, c *call, s *fsm.Session, ev fsm.Event) (fsm.State, error) {
	s.State = stOnbRentCurrency
	if ev.Kind == fsm.EventCallback && strings.HasPrefix(ev.Data, cbOnbCur) {
		return w.stRentCurrency(ctx, c, s, ev)
	}
	w.answer(ctx, c, "", false)
	return w.next(ctx, c, s, stOnbRentCurrency)
}

// stRentCurrency handles "onb:cur:<code>": the currency of the payments of
// the home, then whether it is rented. A session of an earlier version,
// which asked for the currency after the rent, goes on where it was.
func (w *wizard) stRentCurrency(ctx context.Context, c *call, s *fsm.Session, ev fsm.Event) (fsm.State, error) {
	if ev.Kind != fsm.EventCallback || !strings.HasPrefix(ev.Data, cbOnbCur) {
		return w.repeat(ctx, c, s)
	}
	cur := domain.Currency(strings.ToUpper(strings.TrimPrefix(ev.Data, cbOnbCur)))
	if !cur.Valid() {
		w.answer(ctx, c, w.t(c.lang, "core.invalid_choice"), false)
		return s.State, nil
	}
	legacy := !s.Has(keyRentCurrency) && s.Has(keyRented)
	s.Set(keyRentCurrency, string(cur))
	w.answer(ctx, c, "", false)
	w.edit(ctx, c, w.t(c.lang, "bot.onb.home_currency_set", map[string]any{"Currency": string(cur)}), nil)
	switch {
	case !legacy:
		return w.next(ctx, c, s, stOnbRentAsk)
	case !wizardRented(s):
		return w.next(ctx, c, s, stOnbMeters)
	case s.Has(keyRentAmount):
		return w.next(ctx, c, s, stOnbRentDay)
	}
	return w.next(ctx, c, s, stOnbRentAmount)
}

// stRentAsk handles "onb:rent:yes|no": a rented home goes through the rent
// steps, an owned one on to the meters.
func (w *wizard) stRentAsk(ctx context.Context, c *call, s *fsm.Session, ev fsm.Event) (fsm.State, error) {
	if ev.Kind != fsm.EventCallback || !strings.HasPrefix(ev.Data, cbOnbRent) {
		return w.repeat(ctx, c, s)
	}
	rented := strings.TrimPrefix(ev.Data, cbOnbRent) == "yes"
	s.Set(keyRented, rented)
	w.answer(ctx, c, "", false)
	if rented {
		w.edit(ctx, c, w.t(c.lang, "bot.onb.rented_set"), nil)
	} else {
		s.Del(keyRentAmount)
		w.edit(ctx, c, w.t(c.lang, "bot.onb.owned_set"), nil)
	}
	switch {
	case !s.Has(keyRentCurrency): // an earlier version asked for it after this
		return w.next(ctx, c, s, stOnbRentCurrency)
	case rented:
		return w.next(ctx, c, s, stOnbRentAmount)
	}
	return w.next(ctx, c, s, stOnbMeters)
}

// wizardRented reports whether the wizard goes through the rent steps (a
// session of an earlier version, which had no question, did).
func wizardRented(s *fsm.Session) bool {
	return !s.Has(keyRented) || s.Bool(keyRented)
}

// stRentAmount parses the monthly rent. A rent of 0 (or "No, it is my
// own" of an earlier version) takes the path of an owned home instead.
func (w *wizard) stRentAmount(ctx context.Context, c *call, s *fsm.Session, ev fsm.Event) (fsm.State, error) {
	onward := func(state fsm.State) (fsm.State, error) {
		if !s.Has(keyRentCurrency) { // an earlier version asked for it after this
			state = stOnbRentCurrency
		}
		return w.next(ctx, c, s, state)
	}
	owned := func() (fsm.State, error) {
		s.Set(keyRented, false)
		s.Del(keyRentAmount)
		w.answer(ctx, c, "", false)
		w.edit(ctx, c, w.t(c.lang, "bot.onb.owned_set"), nil)
		return onward(stOnbMeters)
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
	return onward(stOnbRentDay)
}

// stRentDay takes the due day: a day button ("onb:rday:<day>") or a typed
// 1..31.
func (w *wizard) stRentDay(ctx context.Context, c *call, s *fsm.Session, ev fsm.Event) (fsm.State, error) {
	day, ok, err := w.dayAnswer(ctx, c, ev, cbOnbRentDay, "bot.onb.rent_day_set", service.ReasonRentDay)
	if err != nil {
		return s.State, err
	}
	if !ok {
		return w.repeat(ctx, c, s)
	}
	s.Set(keyRentDay, day)
	return w.next(ctx, c, s, stOnbRentRemind)
}

// dayAnswer reads the answer of a day step: a day button of prefix (the
// question edited into the receipt receiptID), or a typed 1..31 (a
// validation error of reason otherwise). ok is false for any other input.
func (w *wizard) dayAnswer(ctx context.Context, c *call, ev fsm.Event, prefix, receiptID, reason string) (day int, ok bool, err error) {
	switch {
	case ev.Kind == fsm.EventCallback && strings.HasPrefix(ev.Data, prefix):
		d, valid := quickDay(strings.TrimPrefix(ev.Data, prefix))
		if !valid {
			return 0, false, nil
		}
		w.answer(ctx, c, "", false)
		w.edit(ctx, c, w.t(c.lang, receiptID, map[string]any{"Day": w.dayPhrase(c.lang, d)}), nil)
		return d, true, nil
	case ev.Kind == fsm.EventText:
		d, valid := parseInt(ev.Text)
		if !valid || d < 1 || d > 31 {
			return 0, false, &service.ValidationError{Reason: reason}
		}
		return d, true, nil
	}
	return 0, false, nil
}

// stRentRemind takes how many days before the due day to remind: a button
// ("onb:rrem:<days>") or a typed 0..28.
func (w *wizard) stRentRemind(ctx context.Context, c *call, s *fsm.Session, ev fsm.Event) (fsm.State, error) {
	var days int
	switch {
	case ev.Kind == fsm.EventCallback && strings.HasPrefix(ev.Data, cbOnbRentRemind):
		d, err := strconv.Atoi(strings.TrimPrefix(ev.Data, cbOnbRentRemind))
		if err != nil || d < 0 || d > 28 {
			return w.repeat(ctx, c, s)
		}
		days = d
		w.answer(ctx, c, "", false)
		w.edit(ctx, c, w.t(c.lang, "bot.onb.rent_remind_set", map[string]any{"When": w.remindPhrase(c.lang, days)}), nil)
	case ev.Kind == fsm.EventText:
		d, ok := parseInt(ev.Text)
		if !ok || d < 0 || d > 28 {
			return s.State, &service.ValidationError{Reason: service.ReasonRentRemindDays}
		}
		days = d
	default:
		return w.repeat(ctx, c, s)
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

// metersKeyboard is one toggle per meter type, Next and Back.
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
	rows = append(rows, cur, row(btn(w.t(lang, "bot.onb.btn_meters_done"), cbOnbMtr+"done")),
		w.backRow(lang, cbOnbBack+string(stOnbMeters)))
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

// stMeterDay takes the day of the meter readings (a day button
// "onb:mday:<day>" or a typed 1..31) and saves the home.
func (w *wizard) stMeterDay(ctx context.Context, c *call, s *fsm.Session, ev fsm.Event) (fsm.State, error) {
	day, ok, err := w.dayAnswer(ctx, c, ev, cbOnbMeterDay, "bot.onb.meter_day_set", service.ReasonMeterDay)
	if err != nil {
		return s.State, err
	}
	if !ok {
		return w.repeat(ctx, c, s)
	}
	return w.saveHome(ctx, c, s, day)
}

// saveHome persists the home settings collected by the wizard, sums them
// up and asks about the inverter.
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
			"Rent":   settings.Rent().Format(lang),
			"Day":    w.dayPhrase(lang, settings.RentDay),
			"Remind": w.remindPhrase(lang, settings.RentRemindDays),
		}))
	} else {
		lines = append(lines, w.t(lang, "bot.onb.saved_no_rent", map[string]any{"Currency": string(settings.RentCurrency)}))
	}
	if len(settings.Meters) > 0 {
		lines = append(lines, w.t(lang, "bot.onb.saved_meters", map[string]any{
			"Meters": w.meterList(lang, settings.Meters),
			"Day":    w.dayPhrase(lang, settings.MeterDay),
			"Remind": w.remindPhrase(lang, settings.MeterRemindDays),
		}))
	} else {
		lines = append(lines, w.t(lang, "bot.onb.saved_no_meters"))
	}
	lines = append(lines, w.t(lang, "bot.onb.saved_footer", map[string]any{"NotifyHr": settings.NotifyHour}))
	w.reply(ctx, c, strings.Join(lines, "\n"), nil)
	return w.next(ctx, c, s, stOnbInvAsk)
}

// stInvAsk handles "onb:inv:yes|no": the network is searched for an
// inverter only when there is one.
func (w *wizard) stInvAsk(ctx context.Context, c *call, s *fsm.Session, ev fsm.Event) (fsm.State, error) {
	if ev.Kind != fsm.EventCallback || !strings.HasPrefix(ev.Data, cbOnbInv) {
		return w.repeat(ctx, c, s)
	}
	w.answer(ctx, c, "", false)
	if strings.TrimPrefix(ev.Data, cbOnbInv) != "yes" {
		w.edit(ctx, c, w.t(c.lang, "bot.onb.no_inverter"), nil)
		if err := w.finishOnboarding(ctx, c); err != nil {
			return s.State, err
		}
		return fsm.StateIdle, nil
	}
	w.edit(ctx, c, w.t(c.lang, "bot.onb.inverter_yes"), nil)
	// The scan runs in the background and reports back through the
	// onb_discovery handler (see discovery.go).
	s.Set(keyFlow, flowOnboarding)
	w.startScan(ctx, c)
	return stOnbDiscovery, nil
}

// finishOnboarding marks the user as onboarded, reloads the monitor and
// shows the main menu. It is called when the wizard ends: no inverter, or
// the shared inverter steps done.
func (b *Bot) finishOnboarding(ctx context.Context, c *call) error {
	if err := b.deps.Home.CompleteOnboarding(ctx, c.home); err != nil {
		return err
	}
	if err := b.deps.Monitor.Reload(ctx); err != nil {
		b.log.Warn("telegram: monitor reload after onboarding", "user", c.home.ID, "err", err)
	}
	b.log.Info("telegram: onboarding completed", "user", c.home.ID)
	b.setChatCommands(ctx, c.chatID, c.lang, c.actor.Role)
	if _, err := b.sendMarkup(ctx, c.chatID, b.t(c.lang, "bot.onb.done"), b.mainMenu(ctx, c.home.ID, c.lang, c.actor.Role)); err != nil {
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
