package telegram

import (
	"context"
	"strings"
	"time"

	"github.com/go-telegram/bot/models"

	"github.com/Octanium91/home-bot-go/internal/domain"
	"github.com/Octanium91/home-bot-go/internal/fsm"
	"github.com/Octanium91/home-bot-go/internal/service"
)

// bills.go implements the utility bill dialogue (spec 1.6, manual entry):
//
//	bill_category  callback pay:cat:<category>          -> bill_amount
//	bill_amount    text amount                           -> bill_date
//	bill_date      callback pay:date:today or text date  -> bill_note
//	bill_note      text or callback pay:note:skip        -> Bills.Add, idle
//
// The bill is stored for the month of the payment date in the currency of
// the rent (the household currency). When the dialogue is started from an
// OCR result (ocr.go) the session carries the recognised values and every
// step offers a "Keep <value>" button (pay:keep) next to the usual input.

// billPrompt renders the prompt of a bill step (used when a step is
// entered and when an unexpected input repeats the question).
func (b *Bot) billPrompt(ctx context.Context, c *call, s *fsm.Session, state fsm.State) (string, *models.InlineKeyboardMarkup) {
	switch state {
	case stBillAmount:
		return b.billAmountPrompt(c, s)
	case stBillDate:
		return b.billDatePrompt(c, s)
	case stBillNote:
		return b.billNotePrompt(c, s)
	default:
		return b.billCategoryPrompt(ctx, c, s)
	}
}

// billCategoryPrompt lists the utility categories two per row, with a
// "Keep" button first when the category was recognised from a photo.
func (b *Bot) billCategoryPrompt(_ context.Context, c *call, s *fsm.Session) (string, *models.InlineKeyboardMarkup) {
	lang := c.lang
	var rows [][]models.InlineKeyboardButton
	if cat := domain.UtilityCategory(s.String(keyBillCategory)); s.Bool(keyBillPrefilled) && cat.Valid() {
		rows = append(rows, row(btn(b.t(lang, "finance.btn_keep", map[string]any{
			"Value": b.categoryName(lang, string(cat)),
		}), cbPay+"keep")))
	}
	var cur []models.InlineKeyboardButton
	for _, cat := range domain.UtilityCategories {
		cur = append(cur, btn(b.categoryName(lang, string(cat)), cbPay+"cat:"+string(cat)))
		if len(cur) == 2 {
			rows = append(rows, cur)
			cur = nil
		}
	}
	if len(cur) > 0 {
		rows = append(rows, cur)
	}
	rows = append(rows, b.cancelRow(lang, cbPay+"cancel"))
	return b.t(lang, "finance.bill_category_prompt"), keyboard(rows...)
}

// billAmountPrompt asks for the amount in the household currency.
func (b *Bot) billAmountPrompt(c *call, s *fsm.Session) (string, *models.InlineKeyboardMarkup) {
	lang := c.lang
	cur := domain.Currency(s.String(keyBillCurrency))
	text := b.t(lang, "finance.bill_amount_prompt", map[string]any{
		"Category": b.categoryName(lang, s.String(keyBillCategory)),
		"Currency": string(cur),
	})
	var rows [][]models.InlineKeyboardButton
	if amount := s.Int64(keyBillAmount); s.Bool(keyBillPrefilled) && amount > 0 {
		rows = append(rows, row(btn(b.t(lang, "finance.btn_keep", map[string]any{
			"Value": money(amount, cur),
		}), cbPay+"keep")))
	}
	rows = append(rows, b.cancelRow(lang, cbPay+"cancel"))
	return text, keyboard(rows...)
}

// billDatePrompt offers "Today" and accepts a typed date.
func (b *Bot) billDatePrompt(c *call, s *fsm.Session) (string, *models.InlineKeyboardMarkup) {
	lang := c.lang
	text := b.t(lang, "finance.bill_date_prompt", map[string]any{
		"Amount": money(s.Int64(keyBillAmount), domain.Currency(s.String(keyBillCurrency))),
	})
	rows := [][]models.InlineKeyboardButton{
		row(btn(b.t(lang, "finance.btn_today"), cbPay+"date:today")),
	}
	if d, ok := parseISODate(s.String(keyBillDate), c.user.Location()); s.Bool(keyBillPrefilled) && ok {
		rows = append(rows, row(btn(b.t(lang, "finance.btn_keep", map[string]any{
			"Value": b.formatDate(lang, d),
		}), cbPay+"keep")))
	}
	rows = append(rows, b.cancelRow(lang, cbPay+"cancel"))
	return text, keyboard(rows...)
}

// billNotePrompt asks for an optional note.
func (b *Bot) billNotePrompt(c *call, _ *fsm.Session) (string, *models.InlineKeyboardMarkup) {
	lang := c.lang
	return b.t(lang, "finance.bill_note_prompt"), keyboard(
		row(btn(b.t(lang, "core.skip"), cbPay+"note:skip")),
		b.cancelRow(lang, cbPay+"cancel"),
	)
}

// startBill begins the bill dialogue from a command or global callback (no
// FSM lock held). data may carry recognised values (ocr.go); the currency
// defaults to the household currency. A category given in data (the
// utilities total of /pay) skips the category step.
func (b *Bot) startBill(ctx context.Context, c *call, data map[string]any) {
	if data == nil {
		data = map[string]any{}
	}
	if cur, _ := data[keyBillCurrency].(string); !domain.Currency(cur).Valid() {
		data[keyBillCurrency] = string(b.homeCurrency(ctx, c))
	}
	state := stBillCategory
	if cat, _ := data[keyBillCategory].(string); domain.UtilityCategory(cat).Valid() && !truthy(data[keyBillPrefilled]) {
		state = stBillAmount
	}
	if err := b.fsm.Start(ctx, c.user.ID, state, data); err != nil {
		b.reportError(ctx, c, err)
		return
	}
	s := &fsm.Session{UserID: c.user.ID, State: state, Data: data}
	text, kb := b.billPrompt(ctx, c, s, state)
	b.answer(ctx, c, "", false)
	b.edit(ctx, c, text, kb)
}

// truthy reports whether a session value is the boolean true.
func truthy(v any) bool {
	t, _ := v.(bool)
	return t
}

// billRepeat answers an unexpected input by repeating the current prompt.
func (b *Bot) billRepeat(ctx context.Context, c *call, s *fsm.Session) (fsm.State, error) {
	b.answer(ctx, c, b.t(c.lang, "core.invalid_choice"), false)
	text, kb := b.billPrompt(ctx, c, s, s.State)
	b.reply(ctx, c, text, kb)
	return s.State, nil
}

// billNext acknowledges the answered step (editing the button message for
// callbacks, sending for text) and sends the prompt of the next step.
func (b *Bot) billNext(ctx context.Context, c *call, s *fsm.Session, ack string, next fsm.State) (fsm.State, error) {
	b.answer(ctx, c, "", false)
	if c.in.kind == inputCallback {
		b.edit(ctx, c, ack, nil)
	} else {
		b.reply(ctx, c, ack, nil)
	}
	text, kb := b.billPrompt(ctx, c, s, next)
	b.reply(ctx, c, text, kb)
	return next, nil
}

// keepPressed reports whether the event is the "Keep <recognised value>"
// button of a prefilled dialogue.
func keepPressed(s *fsm.Session, ev fsm.Event) bool {
	return ev.Kind == fsm.EventCallback && ev.Data == cbPay+"keep" && s.Bool(keyBillPrefilled)
}

// stBillCategory handles the category pick.
func (b *Bot) stBillCategory(ctx context.Context, c *call, s *fsm.Session, ev fsm.Event) (fsm.State, error) {
	if ev.Kind != fsm.EventCallback {
		return b.billRepeat(ctx, c, s)
	}
	var cat domain.UtilityCategory
	switch {
	case keepPressed(s, ev):
		cat = domain.UtilityCategory(s.String(keyBillCategory))
	case strings.HasPrefix(ev.Data, cbPay+"cat:"):
		cat = domain.UtilityCategory(strings.TrimPrefix(ev.Data, cbPay+"cat:"))
	}
	if !cat.Valid() {
		b.answer(ctx, c, b.t(c.lang, "core.invalid_choice"), false)
		return s.State, nil
	}
	s.Set(keyBillCategory, string(cat))
	ack := b.t(c.lang, "finance.bill_category_set", map[string]any{"Category": b.categoryName(c.lang, string(cat))})
	return b.billNext(ctx, c, s, ack, stBillAmount)
}

// stBillAmount parses the amount (or keeps the recognised one).
func (b *Bot) stBillAmount(ctx context.Context, c *call, s *fsm.Session, ev fsm.Event) (fsm.State, error) {
	var amount int64
	switch {
	case keepPressed(s, ev):
		amount = s.Int64(keyBillAmount)
	case ev.Kind == fsm.EventText:
		v, err := parseAmount(ev.Text)
		if err != nil {
			return s.State, err
		}
		amount = v
	default:
		return b.billRepeat(ctx, c, s)
	}
	if amount <= 0 {
		return s.State, &service.ValidationError{Reason: service.ReasonAmount}
	}
	s.Set(keyBillAmount, amount)
	ack := b.t(c.lang, "finance.bill_amount_set", map[string]any{
		"Amount": money(amount, domain.Currency(s.String(keyBillCurrency))),
	})
	return b.billNext(ctx, c, s, ack, stBillDate)
}

// stBillDate parses the payment date: the Today button, the kept
// recognised date or a typed one (DD.MM.YYYY, YYYY-MM-DD, ...).
func (b *Bot) stBillDate(ctx context.Context, c *call, s *fsm.Session, ev fsm.Event) (fsm.State, error) {
	loc := c.user.Location()
	var date time.Time
	switch {
	case ev.Kind == fsm.EventCallback && ev.Data == cbPay+"date:today":
		date = b.today(c)
	case keepPressed(s, ev):
		d, ok := parseISODate(s.String(keyBillDate), loc)
		if !ok {
			return s.State, &service.ValidationError{Reason: service.ReasonDate}
		}
		date = d
	case ev.Kind == fsm.EventText:
		d, ok := parseDate(ev.Text, loc)
		if !ok {
			return s.State, &service.ValidationError{Reason: service.ReasonDate}
		}
		date = d
	default:
		return b.billRepeat(ctx, c, s)
	}
	s.Set(keyBillDate, date.Format(isoDate))
	ack := b.t(c.lang, "finance.bill_date_set", map[string]any{"Date": b.formatDate(c.lang, date)})
	return b.billNext(ctx, c, s, ack, stBillNote)
}

// stBillNote stores the optional note and saves the bill.
func (b *Bot) stBillNote(ctx context.Context, c *call, s *fsm.Session, ev fsm.Event) (fsm.State, error) {
	switch {
	case ev.Kind == fsm.EventCallback && ev.Data == cbPay+"note:skip":
		s.Set(keyBillNote, "")
	case ev.Kind == fsm.EventText:
		if len(strings.TrimSpace(ev.Text)) > service.MaxTextLen {
			return s.State, &service.ValidationError{Reason: service.ReasonNote}
		}
		s.Set(keyBillNote, strings.TrimSpace(ev.Text))
	default:
		return b.billRepeat(ctx, c, s)
	}
	text, err := b.saveBill(ctx, c, s)
	if err != nil {
		return s.State, err
	}
	b.answer(ctx, c, b.t(c.lang, "finance.saved_toast"), false)
	b.edit(ctx, c, text, nil)
	return fsm.StateIdle, nil
}

// saveBill records the bill collected in the session through Bills.Add and
// returns the confirmation text. The period is the month of the payment
// date; a missing date means today.
func (b *Bot) saveBill(ctx context.Context, c *call, s *fsm.Session) (string, error) {
	loc := c.user.Location()
	cat := domain.UtilityCategory(s.String(keyBillCategory))
	cur := domain.Currency(s.String(keyBillCurrency))
	if !cur.Valid() {
		cur = b.homeCurrency(ctx, c)
	}
	date, ok := parseISODate(s.String(keyBillDate), loc)
	if !ok {
		date = b.today(c)
	}
	source := domain.PaymentSource(s.String(keyBillSource))
	pay, err := b.deps.Bills.Add(ctx, c.user.ID, cat, s.Int64(keyBillAmount), cur, domain.PeriodOf(date), date, s.String(keyBillNote), source)
	if err != nil {
		return "", err
	}
	b.log.Info("telegram: utility bill recorded", "user", c.user.ID, "category", cat, "amount", pay.Amount, "period", pay.Period.String(), "source", pay.Source)
	return b.billSavedText(c, pay), nil
}

// billSavedText renders the confirmation of a stored bill.
func (b *Bot) billSavedText(c *call, pay *domain.Payment) string {
	text := b.t(c.lang, "finance.bill_saved", map[string]any{
		"Category": b.categoryName(c.lang, pay.Category),
		"Amount":   pay.Money().String(),
		"Date":     b.formatDate(c.lang, pay.PaidAt.In(c.user.Location())),
		"Period":   b.periodName(c.lang, pay.Period),
	})
	if pay.Note != "" {
		text += "\n" + b.t(c.lang, "finance.bill_saved_note", map[string]any{"Note": pay.Note})
	}
	return text
}

// registerBillStates registers the bill_* states.
func (b *Bot) registerBillStates() {
	b.fsm.Register(stBillCategory, b.withCall(b.stBillCategory))
	b.fsm.Register(stBillAmount, b.withCall(b.stBillAmount))
	b.fsm.Register(stBillDate, b.withCall(b.stBillDate))
	b.fsm.Register(stBillNote, b.withCall(b.stBillNote))
	b.registerRentAmountState()
}
