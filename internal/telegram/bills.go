package telegram

import (
	"context"
	"errors"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/go-telegram/bot/models"

	"github.com/Octanium91/home-bot-go/internal/domain"
	"github.com/Octanium91/home-bot-go/internal/fsm"
	"github.com/Octanium91/home-bot-go/internal/service"
)

// bills.go implements the utility bill dialogue (spec 1.6, manual entry):
//
//	bill_category  callback pay:cat:<category>          -> bill_amount
//	bill_amount    text amount                           -> bill_date
//	               (pay:per:<YYYY-MM> switches the month,
//	               pay:cur:<code> the currency; pay:upload waits for the
//	               receipt of the bank instead: bill_receipt,
//	               receipt_upload.go)
//	bill_date      callback pay:date:today or text date  -> bill_note
//	               (-> bill_period when the date moves the bill to another
//	               month than the amount step showed)
//	bill_period    callback pay:per:<YYYY-MM>            -> bill_note
//	bill_note      text or callback pay:note:skip        -> Bills.Add, idle
//
// A bill is for the month before its payment unless another month is
// picked at the amount step (utilities are paid for the month behind), in
// the household currency (the one of the rent, or of the payments of an
// owned home) unless another currency is picked. When the dialogue edits a
// receipt read from a photo (ocr.go) the session carries the recognised
// values, the month and the currency of the receipt included, every step
// offers a "Keep <value>" button (pay:keep) next to the usual input, and
// the bill is recorded through the photo (keyBillPhoto), so that the card
// of the receipt cannot save it a second time.

// billPrompt renders the prompt of a bill step (used when a step is
// entered and when an unexpected input repeats the question).
func (b *Bot) billPrompt(ctx context.Context, c *call, s *fsm.Session, state fsm.State) (string, *models.InlineKeyboardMarkup) {
	switch state {
	case stBillAmount:
		return b.billAmountPrompt(c, s)
	case stBillDate:
		return b.billDatePrompt(c, s)
	case stBillPeriod:
		return b.billPeriodPrompt(c, s)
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

// billAmountPrompt asks for the amount of the bill for its month in its
// currency, with a button per other month and currency.
func (b *Bot) billAmountPrompt(c *call, s *fsm.Session) (string, *models.InlineKeyboardMarkup) {
	lang := c.lang
	cur := domain.Currency(s.String(keyBillCurrency))
	p := b.billPeriod(c, s)
	text := b.t(lang, "finance.bill_amount_prompt", map[string]any{
		"Category": b.categoryName(lang, s.String(keyBillCategory)),
		"Currency": cur.Sign(),
		"Period":   b.monthName(lang, p),
	})
	var rows [][]models.InlineKeyboardButton
	if amount := s.Int64(keyBillAmount); s.Bool(keyBillPrefilled) && amount > 0 {
		rows = append(rows, row(btn(b.t(lang, "finance.btn_keep", map[string]any{
			"Value": money(lang, amount, cur),
		}), cbPay+"keep")))
	}
	var periods, currencies []models.InlineKeyboardButton
	for _, q := range periodsBesides(b.currentPeriod(c), p) {
		periods = append(periods, btn(b.t(lang, "finance.btn_bill_month", map[string]any{"Month": b.monthName(lang, q)}), cbPay+"per:"+q.String()))
	}
	for _, other := range domain.Currencies {
		if other != cur {
			currencies = append(currencies, btn(b.t(lang, "finance.btn_bill_currency", map[string]any{"Currency": string(other)}), cbPay+"cur:"+string(other)))
		}
	}
	rows = append(rows, periods, currencies)
	if !s.Bool(keyBillPrefilled) {
		// The receipt of the bank says the amount itself (receipt_upload.go).
		rows = append(rows, row(btn(b.t(lang, "finance.btn_upload_receipt"), cbPay+"upload")))
	}
	rows = append(rows, b.cancelRow(lang, cbPay+"cancel"))
	return text, keyboard(rows...)
}

// billPeriod is the month the bill is for: the one picked in the dialogue
// (or recognised on the receipt), otherwise the month before its payment
// (before the current one while the date is not known yet).
func (b *Bot) billPeriod(c *call, s *fsm.Session) domain.Period {
	if p, err := domain.ParsePeriod(s.String(keyBillPeriod)); err == nil && s.Bool(keyBillPeriodSet) {
		return p
	}
	if d, ok := parseISODate(s.String(keyBillDate), c.home.Location()); ok {
		return domain.PeriodOf(d).Prev()
	}
	return b.currentPeriod(c).Prev()
}

// billDatePrompt offers "Today" and accepts a typed date.
func (b *Bot) billDatePrompt(c *call, s *fsm.Session) (string, *models.InlineKeyboardMarkup) {
	lang := c.lang
	text := b.t(lang, "finance.bill_date_prompt", map[string]any{
		"Amount": money(lang, s.Int64(keyBillAmount), domain.Currency(s.String(keyBillCurrency))),
	})
	// Today, yesterday, the day before, and the four days before them by
	// their dates: a bill is often recorded days after it was paid.
	today := b.today(c)
	var earlier []models.InlineKeyboardButton
	for n := 3; n <= 6; n++ {
		earlier = append(earlier, btn(b.shortDate(lang, today.AddDate(0, 0, -n)), cbPay+"date:ago:"+strconv.Itoa(n)))
	}
	rows := [][]models.InlineKeyboardButton{
		row(btn(b.t(lang, "finance.btn_today"), cbPay+"date:today")),
		row(btn(b.t(lang, "finance.btn_yesterday"), cbPay+"date:ago:1"), btn(b.t(lang, "finance.btn_day_before"), cbPay+"date:ago:2")),
		earlier,
	}
	if d, ok := parseISODate(s.String(keyBillDate), c.home.Location()); s.Bool(keyBillPrefilled) && ok {
		rows = append(rows, row(btn(b.t(lang, "finance.btn_keep", map[string]any{
			"Value": b.formatDate(lang, d),
		}), cbPay+"keep")))
	}
	rows = append(rows, b.cancelRow(lang, cbPay+"cancel"))
	return text, keyboard(rows...)
}

// billNotePrompt asks for an optional note.
func (b *Bot) billNotePrompt(c *call, s *fsm.Session) (string, *models.InlineKeyboardMarkup) {
	lang := c.lang
	var rows [][]models.InlineKeyboardButton
	if note := s.String(keyBillNote); s.Bool(keyBillPrefilled) && note != "" {
		// The caption of the receipt's photo.
		rows = append(rows, row(btn(b.t(lang, "finance.btn_keep", map[string]any{"Value": truncateRunes(note, 30)}), cbPay+"keep")))
	}
	rows = append(rows, row(btn(b.t(lang, "core.skip"), cbPay+"note:skip")), b.cancelRow(lang, cbPay+"cancel"))
	return b.t(lang, "finance.bill_note_prompt"), keyboard(rows...)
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
	if c.in.kind == inputCallback {
		// The message edited into the prompt below.
		data[keyPromptMsg] = c.in.messageID
	}
	if err := b.fsm.Start(ctx, c.actor.ID, state, data); err != nil {
		b.reportError(ctx, c, err)
		return
	}
	s := &fsm.Session{UserID: c.home.ID, State: state, Data: data}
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
		b.clearPrompt(ctx, c, s)
		b.reply(ctx, c, ack, nil)
	}
	text, kb := b.billPrompt(ctx, c, s, next)
	if id, err := b.sendTextID(ctx, c.chatID, text, kb); err != nil {
		b.log.Warn("telegram: send the next bill prompt", "chat", c.chatID, "err", err)
	} else {
		s.Set(keyPromptMsg, id)
	}
	return next, nil
}

// clearPrompt takes the buttons off the prompt a typed answer answered.
func (b *Bot) clearPrompt(ctx context.Context, c *call, s *fsm.Session) {
	if id := s.Int(keyPromptMsg); id != 0 && c.in.kind != inputCallback {
		b.setKeyboard(ctx, c.chatID, id, nil)
	}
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

// stBillAmount parses the amount (or keeps the recognised one); the month
// and currency buttons switch the bill and ask again.
func (b *Bot) stBillAmount(ctx context.Context, c *call, s *fsm.Session, ev fsm.Event) (fsm.State, error) {
	var amount int64
	switch {
	case ev.Kind == fsm.EventCallback && strings.HasPrefix(ev.Data, cbPay+"cur:"):
		cur := domain.Currency(strings.TrimPrefix(ev.Data, cbPay+"cur:"))
		if !cur.Valid() {
			b.answer(ctx, c, b.t(c.lang, "core.invalid_choice"), false)
			return s.State, nil
		}
		s.Set(keyBillCurrency, string(cur))
		return b.billAmountAgain(ctx, c, s, string(cur))
	case ev.Kind == fsm.EventCallback && strings.HasPrefix(ev.Data, cbPay+"per:"):
		p, err := domain.ParsePeriod(strings.TrimPrefix(ev.Data, cbPay+"per:"))
		if err != nil || !periodNear(b.currentPeriod(c), p) {
			b.answer(ctx, c, b.t(c.lang, "core.invalid_choice"), false)
			return s.State, nil
		}
		s.Set(keyBillPeriod, p.String())
		s.Set(keyBillPeriodSet, true)
		return b.billAmountAgain(ctx, c, s, b.periodName(c.lang, p))
	case ev.Kind == fsm.EventCallback && ev.Data == cbPay+"upload" && !s.Bool(keyBillPrefilled):
		return b.billToReceipt(ctx, c, s)
	case keepPressed(s, ev):
		amount = s.Int64(keyBillAmount)
	case ev.Kind == fsm.EventText:
		v, cur, err := parseAmountCurrency(ev.Text)
		if err != nil {
			return s.State, err
		}
		if cur.Valid() {
			s.Set(keyBillCurrency, string(cur))
		}
		amount = v
	default:
		return b.billRepeat(ctx, c, s)
	}
	if amount <= 0 {
		return s.State, &service.ValidationError{Reason: service.ReasonAmount}
	}
	s.Set(keyBillAmount, amount)
	if !s.Bool(keyBillPrefilled) {
		// The amount is all a bill needs: saved at once, the card corrects
		// the rest. The prompt answered loses its buttons.
		b.clearPrompt(ctx, c, s)
		return b.saveQuickBill(ctx, c, s)
	}
	ack := b.t(c.lang, "finance.bill_amount_set", map[string]any{
		"Amount": money(c.lang, amount, domain.Currency(s.String(keyBillCurrency))),
	})
	return b.billNext(ctx, c, s, ack, stBillDate)
}

// billAmountAgain re-renders the amount prompt in place after the month or
// the currency changed (toast: what it changed to).
func (b *Bot) billAmountAgain(ctx context.Context, c *call, s *fsm.Session, toast string) (fsm.State, error) {
	text, kb := b.billAmountPrompt(c, s)
	b.answer(ctx, c, toast, false)
	b.edit(ctx, c, text, kb)
	return s.State, nil
}

// stBillDate parses the payment date: the Today button, the kept
// recognised date or a typed one (DD.MM.YYYY, YYYY-MM-DD, ...).
func (b *Bot) stBillDate(ctx context.Context, c *call, s *fsm.Session, ev fsm.Event) (fsm.State, error) {
	loc := c.home.Location()
	var date time.Time
	switch {
	case ev.Kind == fsm.EventCallback && ev.Data == cbPay+"date:today":
		date = b.today(c)
	case ev.Kind == fsm.EventCallback && strings.HasPrefix(ev.Data, cbPay+"date:ago:"):
		n, err := strconv.Atoi(strings.TrimPrefix(ev.Data, cbPay+"date:ago:"))
		if err != nil || n < 1 || n > 31 {
			return b.billRepeat(ctx, c, s)
		}
		date = b.today(c).AddDate(0, 0, -n)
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
	shown := b.billPeriod(c, s)
	s.Set(keyBillDate, date.Format(isoDate))
	ack := b.t(c.lang, "finance.bill_date_set", map[string]any{"Date": b.formatDate(c.lang, date)})
	if !s.Bool(keyBillPeriodSet) && b.billPeriod(c, s) != shown {
		// The amount step said another month: ask rather than switch.
		s.Set(keyBillShown, shown.String())
		return b.billNext(ctx, c, s, ack, stBillPeriod)
	}
	return b.billNext(ctx, c, s, ack, stBillNote)
}

// stBillNote stores the optional note and saves the bill.
func (b *Bot) stBillNote(ctx context.Context, c *call, s *fsm.Session, ev fsm.Event) (fsm.State, error) {
	switch {
	case keepPressed(s, ev):
		// The note stays as it came (the caption of the photo).
	case ev.Kind == fsm.EventCallback && ev.Data == cbPay+"note:skip":
		s.Set(keyBillNote, "")
	case ev.Kind == fsm.EventText:
		if utf8.RuneCountInString(strings.TrimSpace(ev.Text)) > service.MaxTextLen {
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
// returns the confirmation text. A missing date means today.
func (b *Bot) saveBill(ctx context.Context, c *call, s *fsm.Session) (string, error) {
	loc := c.home.Location()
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
	if id := s.Int64(keyBillPhoto); id != 0 {
		return b.saveBillOfPhoto(ctx, c, id, service.ReceiptBill{
			Category: cat, Amount: s.Int64(keyBillAmount), Currency: cur, Period: b.billPeriod(c, s), PaidAt: date, Note: s.String(keyBillNote),
		})
	}
	pay, err := b.deps.Bills.Add(ctx, c.home.ID, cat, s.Int64(keyBillAmount), cur, b.billPeriod(c, s), date, s.String(keyBillNote), source)
	if err != nil {
		return "", err
	}
	b.log.Info("telegram: utility bill recorded", "user", c.home.ID, "category", cat, "amount", pay.Amount, "period", pay.Period.String(), "source", pay.Source)
	return b.billSavedText(c, pay), nil
}

// saveBillOfPhoto records the bill of a receipt edited in the dialogue
// through its photo, so that the card of the receipt cannot save it again,
// and turns the card into the confirmation. A photo being read again keeps
// the dialogue at its last step; one deleted meanwhile, or read as
// something else than a receipt, leaves the bill to be recorded on its own.
func (b *Bot) saveBillOfPhoto(ctx context.Context, c *call, id int64, bill service.ReceiptBill) (string, error) {
	unlock := b.lockUser(c.home.ID)
	defer unlock()
	p, err := b.deps.Photos.Get(ctx, c.home.ID, id)
	switch {
	case err != nil && !errors.Is(err, domain.ErrNotFound):
		return "", err
	case err == nil && (p.Status == domain.PhotoQueued || p.Status == domain.PhotoReading):
		return "", &service.ValidationError{Reason: service.ReasonPhotoBusy}
	case err == nil && p.Status == domain.PhotoDone:
		return b.t(c.lang, "finance.photo_already"), nil
	case err != nil || p.Receipt == nil:
		pay, err := b.deps.Bills.Add(ctx, c.home.ID, bill.Category, bill.Amount, bill.Currency, bill.Period, bill.PaidAt, bill.Note, domain.SourceOCR)
		if err != nil {
			return "", err
		}
		return b.billSavedText(c, pay), nil
	}
	pays, err := b.deps.Photos.SaveReceipt(ctx, p, []service.ReceiptBill{bill}, false)
	if service.ValidationReason(err) == service.ReasonPhoto && len(pays) == 0 {
		return b.t(c.lang, "finance.photo_already"), nil
	}
	if err != nil {
		return "", err
	}
	b.log.Info("telegram: receipt saved from the bill dialogue", "user", c.home.ID, "photo", p.ID, "amount", pays[0].Amount, "period", pays[0].Period.String())
	text := b.billSavedText(c, pays[0])
	if p.ReplyID != 0 {
		if err := b.editOnly(ctx, p.ChatID, p.ReplyID, text, nil); err != nil {
			b.log.Debug("telegram: close the card of a saved receipt", "photo", p.ID, "err", err)
		}
	}
	return text, nil
}

// billSavedText confirms a bill recorded by the dialogue the way its card
// shows it.
func (b *Bot) billSavedText(c *call, pay *domain.Payment) string {
	text, _ := b.paymentCard(c, pay, false)
	return text
}

// registerBillStates registers the bill_* states.
func (b *Bot) registerBillStates() {
	b.fsm.Register(stBillCategory, b.withCall(b.stBillCategory))
	b.fsm.Register(stBillAmount, b.withCall(b.stBillAmount))
	b.fsm.Register(stBillDate, b.withCall(b.stBillDate))
	b.fsm.Register(stBillNote, b.withCall(b.stBillNote))
	b.fsm.Register(stBillPeriod, b.withCall(b.stBillPeriod))
	b.fsm.Register(stBillDuplicate, b.withCall(b.stBillDuplicate))
	b.fsm.Register(stBillFixDate, b.withCall(b.stBillFixText))
	b.fsm.Register(stBillFixNote, b.withCall(b.stBillFixText))
	b.fsm.Register(stBillReceipt, b.withCall(b.stBillReceipt))
	b.registerRentAmountState()
}

// billPeriodPrompt asks which month the bill is for: the month before its
// payment date, or the one the amount step showed.
func (b *Bot) billPeriodPrompt(c *call, s *fsm.Session) (string, *models.InlineKeyboardMarkup) {
	lang := c.lang
	byDate := b.billPeriod(c, s)
	var periods []models.InlineKeyboardButton
	for _, q := range b.billPeriodChoices(c, s) {
		periods = append(periods, b.periodButton(lang, "finance.btn_for_month", q, cbPay+"per:"+q.String()))
	}
	d, _ := parseISODate(s.String(keyBillDate), c.home.Location())
	text := b.t(lang, "finance.bill_period_prompt", map[string]any{
		"Date": b.formatDate(lang, d), "Period": b.periodName(lang, byDate),
	})
	return text, keyboard(periods, b.cancelRow(lang, cbPay+"cancel"))
}

// billPeriodChoices are the months of the bill_period step: the one by the
// payment date first, then the one the amount step showed.
func (b *Bot) billPeriodChoices(c *call, s *fsm.Session) []domain.Period {
	out := []domain.Period{b.billPeriod(c, s)}
	if shown, err := domain.ParsePeriod(s.String(keyBillShown)); err == nil && shown != out[0] {
		out = append(out, shown)
	}
	return out
}

// stBillPeriod takes the month picked for the bill.
func (b *Bot) stBillPeriod(ctx context.Context, c *call, s *fsm.Session, ev fsm.Event) (fsm.State, error) {
	if ev.Kind != fsm.EventCallback || !strings.HasPrefix(ev.Data, cbPay+"per:") {
		return b.billRepeat(ctx, c, s)
	}
	p, err := domain.ParsePeriod(strings.TrimPrefix(ev.Data, cbPay+"per:"))
	if err != nil || !slices.Contains(b.billPeriodChoices(c, s), p) {
		b.answer(ctx, c, b.t(c.lang, "core.invalid_choice"), false)
		return s.State, nil
	}
	s.Set(keyBillPeriod, p.String())
	s.Set(keyBillPeriodSet, true)
	ack := b.t(c.lang, "finance.bill_period_set", map[string]any{"Period": b.periodName(c.lang, p)})
	return b.billNext(ctx, c, s, ack, stBillNote)
}
