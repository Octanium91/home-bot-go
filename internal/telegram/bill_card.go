package telegram

import (
	"context"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/go-telegram/bot/models"

	"github.com/Octanium91/home-bot-go/internal/domain"
	"github.com/Octanium91/home-bot-go/internal/fsm"
	"github.com/Octanium91/home-bot-go/internal/service"
)

// bill_card.go is the quick way to record a payment: /pay offers the rent,
// the utilities (their own screen: the receipt, the total as one sum, each
// utility) and another payment; a bill needs its
// amount only, is saved at once (paid today, for the month the amount step
// named) and its confirmation is a card that corrects the rest in place:
// another month, another date, a note, or undo. The card is drawn from the
// stored payment, so its buttons work for as long as the payment exists.
//
// Callback payloads ("pay:" prefix, routed by cbPay):
//
//	pay:bill:<category>            start a bill of the category (the amount)
//	pay:card:<id>                  the card of payment id again
//	pay:fix:month:<id>[:<back>]    the months to move it to (back: how many
//	                               months the window is shifted back)
//	pay:mon:<id>:<YYYY-MM>         move it to that month
//	pay:fix:date:<id>              the dates to give it (or type one)
//	pay:day:<id>:<n>               paid n days ago (0 today, 1 yesterday, ...)
//	pay:fix:note:<id>              type a note
//	pay:nonote:<id>                no note
//	pay:undo:<id>                  delete it (a rent payment too)
//	pay:new                        the /pay screen again, as a new message
//	pay:dup:<yes|no>               the duplicate question of bill_duplicate

// payCategories are the utilities of the /pay screen, three per row.
var payCategories = []domain.UtilityCategory{
	domain.CategoryElectricity, domain.CategoryGas, domain.CategoryWater,
	domain.CategoryHeating, domain.CategoryInternet, domain.CategoryOther,
}

// States and session keys of the card.
const (
	// stBillDuplicate asks whether a bill like one already recorded is
	// another payment.
	stBillDuplicate fsm.State = "bill_duplicate"
	// stBillFixDate and stBillFixNote take a typed date or note for the
	// payment keyFixPayment.
	stBillFixDate fsm.State = "bill_fix_date"
	stBillFixNote fsm.State = "bill_fix_note"

	keyFixPayment = "fix_payment"
	// keyPromptMsg is the message of the prompt a typed answer answers: its
	// keyboard goes when the answer comes.
	keyPromptMsg = "prompt_msg"
)

// payScreen is the /pay screen: what was paid.
func (b *Bot) payScreen(ctx context.Context, c *call) (string, *models.InlineKeyboardMarkup) {
	lang := c.lang
	var rows [][]models.InlineKeyboardButton
	if settings, err := b.deps.Home.Settings(ctx, c.home.ID); err != nil || settings.TracksRent() {
		label := b.t(lang, "finance.btn_pay_rent")
		if err == nil {
			if st, err := b.deps.Rent.Upcoming(ctx, c.home, settings, b.now()); err == nil {
				label = b.t(lang, "finance.btn_pay_rent_for", map[string]any{"Month": b.monthName(lang, st.Period)})
			}
		}
		rows = append(rows, row(btn(label, cbPay+"rent")))
	}
	rows = append(rows, row(btn(b.t(lang, "finance.btn_pay_utilities"), cbPay+"util")),
		row(btn(b.t(lang, "finance.btn_pay_other"), cbPay+"bill:"+string(domain.CategoryOther))),
		b.backRow(lang, cbBills+"menu"))
	return b.t(lang, "finance.pay_title"), keyboard(rows...)
}

// utilitiesPayScreen is the utilities of /pay: a receipt to upload, the
// total, or one utility.
func (b *Bot) utilitiesPayScreen(c *call) (string, *models.InlineKeyboardMarkup) {
	lang := c.lang
	rows := [][]models.InlineKeyboardButton{
		row(btn(b.t(lang, "finance.btn_upload_receipt"), cbPay+"receipt")),
		row(btn(b.t(lang, "finance.btn_pay_total"), cbPay+"total")),
	}
	var cur []models.InlineKeyboardButton
	for _, cat := range payCategories {
		if cat == domain.CategoryOther {
			continue
		}
		cur = append(cur, btn(b.categoryName(lang, string(cat)), cbPay+"bill:"+string(cat)))
		if len(cur) == 3 {
			rows = append(rows, cur)
			cur = nil
		}
	}
	if len(cur) > 0 {
		rows = append(rows, cur)
	}
	rows = append(rows, b.backRow(lang, cbPay+"menu"))
	return b.t(lang, "finance.pay_utilities_title"), keyboard(rows...)
}

// monthName is the month alone ("сентябрь"), with the year when it is not
// this one ("декабрь 2025").
func (b *Bot) monthName(lang domain.Language, p domain.Period) string {
	if p.Year == b.now().Year() {
		return b.t(lang, "notify.month_"+strconv.Itoa(int(p.Month)))
	}
	return b.periodName(lang, p)
}

// --- amounts and dates typed by people ------------------------------------------

// currencyWords are what people type after (or before) an amount.
var currencyWords = map[string]domain.Currency{
	"₴": domain.CurrencyUAH, "грн": domain.CurrencyUAH, "гривен": domain.CurrencyUAH, "гривень": domain.CurrencyUAH,
	"гривны": domain.CurrencyUAH, "uah": domain.CurrencyUAH, "hrn": domain.CurrencyUAH,
	"$": domain.CurrencyUSD, "usd": domain.CurrencyUSD, "дол": domain.CurrencyUSD, "долларов": domain.CurrencyUSD,
	"доларів": domain.CurrencyUSD, "dollars": domain.CurrencyUSD,
	"€": domain.CurrencyEUR, "eur": domain.CurrencyEUR, "евро": domain.CurrencyEUR, "євро": domain.CurrencyEUR, "euro": domain.CurrencyEUR,
}

// parseAmountCurrency parses an amount with an optional currency ("850",
// "100$", "100 usd", "€50", "100 евро"); cur is "" when none was named.
func parseAmountCurrency(text string) (amount int64, cur domain.Currency, err error) {
	t := strings.ToLower(strings.TrimSpace(text))
	for word, c := range currencyWords {
		if strings.HasSuffix(t, word) {
			t, cur = strings.TrimSpace(strings.TrimSuffix(t, word)), c
			break
		}
		if strings.HasPrefix(t, word) {
			t, cur = strings.TrimSpace(strings.TrimPrefix(t, word)), c
			break
		}
	}
	amount, err = parseAmount(t)
	return amount, cur, err
}

// dayLayouts are the dates people type without a year ("5.10").
var dayLayouts = []string{"2.1", "2/1", "2-1"}

// parseDay parses a date typed for a payment: a full date, or a day and a
// month (this year, the last one when that would be ahead of today).
func (b *Bot) parseDay(c *call, text string) (time.Time, bool) {
	loc := c.home.Location()
	if d, ok := parseDate(text, loc); ok {
		return d, true
	}
	today := b.today(c)
	for _, layout := range dayLayouts {
		t, err := time.ParseInLocation(layout, strings.TrimSpace(text), loc)
		if err != nil {
			continue
		}
		d := time.Date(today.Year(), t.Month(), t.Day(), 0, 0, 0, 0, loc)
		if d.Day() != t.Day() {
			return time.Time{}, false // 31.2
		}
		if d.After(today) {
			d = d.AddDate(-1, 0, 0)
		}
		return d, true
	}
	return time.Time{}, false
}

// --- saving and the card ----------------------------------------------------------

// saveQuickBill records the bill of the session (paid today, its month as
// the amount step named it) and sends its card; a bill like one already
// recorded is asked about first.
func (b *Bot) saveQuickBill(ctx context.Context, c *call, s *fsm.Session) (fsm.State, error) {
	cat := domain.UtilityCategory(s.String(keyBillCategory))
	cur := domain.Currency(s.String(keyBillCurrency))
	if !cur.Valid() {
		cur = b.homeCurrency(ctx, c)
	}
	amount, p := s.Int64(keyBillAmount), b.billPeriod(c, s)
	if !s.Bool("dup_ok") {
		if dup := b.findDuplicate(ctx, c, cat, amount, cur, p); dup != nil {
			b.reply(ctx, c, b.t(c.lang, "finance.bill_duplicate", map[string]any{
				"Period": b.monthName(c.lang, p), "Line": b.paymentLine(c.lang, dup, c.home.Location()),
			}), keyboard(
				row(btn(b.t(c.lang, "finance.btn_dup_yes"), cbPay+"dup:yes")),
				row(btn(b.t(c.lang, "finance.btn_dup_no"), cbPay+"dup:no")),
			))
			return stBillDuplicate, nil
		}
	}
	pay, err := b.deps.Bills.Add(ctx, c.home.ID, cat, amount, cur, p, b.today(c), "", domain.PaymentSource(s.String(keyBillSource)))
	if err != nil {
		return s.State, err
	}
	b.log.Info("telegram: utility bill recorded", "user", c.home.ID, "category", cat, "amount", pay.Amount, "period", pay.Period.String())
	text, kb := b.paymentCard(c, pay, false)
	b.answer(ctx, c, b.t(c.lang, "finance.saved_toast"), false)
	b.reply(ctx, c, text, kb)
	return fsm.StateIdle, nil
}

// findDuplicate returns a bill of the same utility, month and amount the
// home has already, or nil.
func (b *Bot) findDuplicate(ctx context.Context, c *call, cat domain.UtilityCategory, amount int64, cur domain.Currency, p domain.Period) *domain.Payment {
	return b.duplicateBill(ctx, c.home.ID, cat, amount, cur, p)
}

// duplicateBill is findDuplicate for the home homeID.
func (b *Bot) duplicateBill(ctx context.Context, homeID int64, cat domain.UtilityCategory, amount int64, cur domain.Currency, p domain.Period) *domain.Payment {
	pays, err := b.deps.Bills.List(ctx, homeID, p)
	if err != nil {
		return nil
	}
	for _, q := range pays {
		if q.Kind == domain.PaymentUtility && q.Category == string(cat) && q.Amount == amount && q.Currency == cur {
			return q
		}
	}
	return nil
}

// stBillDuplicate takes the answer to the duplicate question.
func (b *Bot) stBillDuplicate(ctx context.Context, c *call, s *fsm.Session, ev fsm.Event) (fsm.State, error) {
	switch {
	case ev.Kind == fsm.EventCallback && ev.Data == cbPay+"dup:yes":
		s.Set("dup_ok", true)
		b.dropKeyboard(ctx, c)
		return b.saveQuickBill(ctx, c, s)
	case ev.Kind == fsm.EventCallback && ev.Data == cbPay+"dup:no":
		b.answer(ctx, c, "", false)
		b.edit(ctx, c, b.t(c.lang, "finance.bill_not_recorded"), nil)
		return fsm.StateIdle, nil
	}
	return b.billRepeat(ctx, c, s)
}

// paymentCard renders a recorded payment with the buttons that correct it.
// dateHint is set right after the date was corrected: a date that points at
// another month than the bill is for is then pointed out.
func (b *Bot) paymentCard(c *call, pay *domain.Payment, dateHint bool) (string, *models.InlineKeyboardMarkup) {
	lang, loc := c.lang, c.home.Location()
	id := strconv.FormatInt(pay.ID, 10)
	paid := pay.PaidAt.In(loc)
	var text string
	if pay.Kind == domain.PaymentRent {
		text = b.t(lang, "finance.rent_card", map[string]any{
			"Period": b.monthName(lang, pay.Period), "Amount": pay.Money().Format(lang), "Date": b.shortDate(lang, paid),
		})
	} else {
		text = b.t(lang, "finance.bill_card", map[string]any{
			"Category": b.categoryName(lang, pay.Category), "Amount": pay.Money().Format(lang),
			"Period": b.monthName(lang, pay.Period), "Date": b.shortDate(lang, paid),
		})
	}
	if pay.Note != "" {
		text += "\n" + b.t(lang, "finance.bill_saved_note", map[string]any{"Note": pay.Note})
	}
	var rows [][]models.InlineKeyboardButton
	if pay.Kind == domain.PaymentRent {
		rows = append(rows, row(btn(b.t(lang, "finance.btn_undo"), cbPay+"undo:"+id)))
		return text, keyboard(rows...)
	}
	if byDate := domain.PeriodOf(paid).Prev(); dateHint && byDate != pay.Period {
		text += "\n" + b.t(lang, "finance.bill_card_hint", map[string]any{"Date": b.shortDate(lang, paid), "Period": b.monthName(lang, byDate)})
		rows = append(rows, row(btn(b.t(lang, "finance.btn_card_month", map[string]any{"Month": b.monthName(lang, byDate)}),
			cbPay+"mon:"+id+":"+byDate.String())))
	}
	rows = append(rows,
		row(btn(b.t(lang, "finance.btn_fix_month"), cbPay+"fix:month:"+id), btn(b.t(lang, "finance.btn_fix_date"), cbPay+"fix:date:"+id)),
		row(btn(b.t(lang, "finance.btn_fix_note"), cbPay+"fix:note:"+id), btn(b.t(lang, "finance.btn_undo"), cbPay+"undo:"+id)),
		row(btn(b.t(lang, "finance.btn_pay_more"), cbPay+"new")),
	)
	return text, keyboard(rows...)
}

// cbPaymentCard handles the buttons of the card (cbPay routes them here).
func (b *Bot) cbPaymentCard(ctx context.Context, c *call, parts []string) {
	lang := c.lang
	invalid := func() { b.answer(ctx, c, b.t(lang, "core.invalid_choice"), false) }
	idArg := part(parts, 1)
	if parts[0] == "fix" {
		idArg = part(parts, 2)
	}
	id, err := strconv.ParseInt(idArg, 10, 64)
	if err != nil {
		invalid()
		return
	}
	pay, err := b.deps.Bills.Get(ctx, c.home.ID, id)
	if err != nil {
		b.answer(ctx, c, b.t(lang, "finance.payment_gone"), false)
		b.dropKeyboard(ctx, c)
		return
	}
	if pay.Kind == domain.PaymentRent && parts[0] != "card" && parts[0] != "undo" {
		// The card of a rent offers the undo only: its month is the rent's.
		invalid()
		return
	}
	show := func(toast string, p *domain.Payment, dateHint bool) {
		text, kb := b.paymentCard(c, p, dateHint)
		b.answer(ctx, c, toast, false)
		b.edit(ctx, c, text, kb)
	}
	change := func(toast string, dateHint bool, fn func(*domain.Payment)) {
		changed, err := b.deps.Bills.Change(ctx, c.home.ID, id, fn)
		if err != nil {
			b.reportError(ctx, c, err)
			return
		}
		show(toast, changed, dateHint)
	}
	back := b.backRow(lang, cbPay+"card:"+idArg)
	switch parts[0] {
	case "card":
		b.stopFix(ctx, c)
		show("", pay, false)
	case "undo":
		if err := b.deps.Bills.Remove(ctx, c.home.ID, pay); err != nil {
			b.reportError(ctx, c, err)
			return
		}
		b.log.Info("telegram: payment undone", "user", c.home.ID, "payment", pay.ID, "kind", pay.Kind)
		b.answer(ctx, c, b.t(lang, "finance.undo_toast"), false)
		b.edit(ctx, c, b.t(lang, "finance.undone", map[string]any{"Line": b.paymentLine(lang, pay, c.home.Location())}), nil)
	case "fix":
		switch part(parts, 1) {
		case "month":
			shift, _ := strconv.Atoi(part(parts, 3))
			if shift < 0 || shift > 24 {
				shift = 0
			}
			text, _ := b.paymentCard(c, pay, false)
			var months []models.InlineKeyboardButton
			cur := b.currentPeriod(c)
			for i := 2 + shift; i >= shift; i-- {
				q := cur
				for range i {
					q = q.Prev()
				}
				label := upperFirst(b.monthName(lang, q))
				if q == pay.Period {
					label = markOn + " " + label
				}
				months = append(months, btn(label, cbPay+"mon:"+idArg+":"+q.String()))
			}
			b.answer(ctx, c, "", false)
			b.edit(ctx, c, text+"\n\n"+b.t(lang, "finance.fix_month_prompt"), keyboard(
				months,
				row(btn(b.t(lang, "finance.btn_earlier"), cbPay+"fix:month:"+idArg+":"+strconv.Itoa(shift+3))),
				back,
			))
		case "date":
			text, _ := b.paymentCard(c, pay, false)
			if err := b.fsm.Start(ctx, c.actor.ID, stBillFixDate, map[string]any{keyFixPayment: id}); err != nil {
				b.reportError(ctx, c, err)
				return
			}
			b.answer(ctx, c, "", false)
			// A bill is often recorded days after it was paid: the four
			// days before by their dates too.
			var earlier []models.InlineKeyboardButton
			for n := 3; n <= 6; n++ {
				earlier = append(earlier, btn(b.shortDate(lang, b.today(c).AddDate(0, 0, -n)), cbPay+"day:"+idArg+":"+strconv.Itoa(n)))
			}
			b.edit(ctx, c, text+"\n\n"+b.t(lang, "finance.fix_date_prompt"), keyboard(
				row(btn(b.t(lang, "finance.btn_today_short"), cbPay+"day:"+idArg+":0"),
					btn(b.t(lang, "finance.btn_yesterday"), cbPay+"day:"+idArg+":1"),
					btn(b.t(lang, "finance.btn_day_before"), cbPay+"day:"+idArg+":2")),
				earlier,
				back,
			))
		case "note":
			if err := b.fsm.Start(ctx, c.actor.ID, stBillFixNote, map[string]any{keyFixPayment: id}); err != nil {
				b.reportError(ctx, c, err)
				return
			}
			text, _ := b.paymentCard(c, pay, false)
			b.answer(ctx, c, "", false)
			b.edit(ctx, c, text+"\n\n"+b.t(lang, "finance.fix_note_prompt"), keyboard(
				row(btn(b.t(lang, "finance.btn_no_note"), cbPay+"nonote:"+idArg)),
				back,
			))
		default:
			invalid()
		}
	case "mon":
		p, err := domain.ParsePeriod(part(parts, 2))
		if err != nil {
			invalid()
			return
		}
		change(b.t(lang, "finance.fix_month_toast", map[string]any{"Month": b.monthName(lang, p)}), false, func(q *domain.Payment) { q.Period = p })
	case "day":
		n, err := strconv.Atoi(part(parts, 2))
		if err != nil || n < 0 || n > 7 {
			invalid()
			return
		}
		b.stopFix(ctx, c)
		change(b.t(lang, "finance.saved_toast"), true, func(q *domain.Payment) { q.PaidAt = b.today(c).AddDate(0, 0, -n) })
	case "nonote":
		b.stopFix(ctx, c)
		change(b.t(lang, "finance.saved_toast"), false, func(q *domain.Payment) { q.Note = "" })
	default:
		invalid()
	}
}

// stopFix ends a typed correction of the card (its buttons answer instead).
func (b *Bot) stopFix(ctx context.Context, c *call) {
	if sess, err := b.fsm.Current(ctx, c.actor.ID); err == nil && sess != nil &&
		(sess.State == stBillFixDate || sess.State == stBillFixNote) {
		_ = b.fsm.Cancel(ctx, c.actor.ID)
	}
}

// stBillFixText takes a typed date or note for the payment of the session
// and sends its card again.
func (b *Bot) stBillFixText(ctx context.Context, c *call, s *fsm.Session, ev fsm.Event) (fsm.State, error) {
	if ev.Kind != fsm.EventText {
		b.answer(ctx, c, b.t(c.lang, "core.invalid_choice"), false)
		return s.State, nil
	}
	id := s.Int64(keyFixPayment)
	var fn func(*domain.Payment)
	switch s.State {
	case stBillFixDate:
		d, ok := b.parseDay(c, ev.Text)
		if !ok || d.After(b.today(c)) {
			return s.State, &service.ValidationError{Reason: service.ReasonDate}
		}
		fn = func(q *domain.Payment) { q.PaidAt = d }
	default:
		note := strings.TrimSpace(ev.Text)
		if utf8.RuneCountInString(note) > service.MaxTextLen {
			return s.State, &service.ValidationError{Reason: service.ReasonNote}
		}
		fn = func(q *domain.Payment) { q.Note = note }
	}
	pay, err := b.deps.Bills.Change(ctx, c.home.ID, id, fn)
	if err != nil {
		return s.State, err
	}
	text, kb := b.paymentCard(c, pay, s.State == stBillFixDate)
	b.reply(ctx, c, text, kb)
	return fsm.StateIdle, nil
}

// tellHousemates tells the other people of the home who record what was
// recorded (the rent: their reminders stop).
func (b *Bot) tellHousemates(ctx context.Context, c *call, id string, data func(lang domain.Language) map[string]any) {
	people, err := b.deps.Home.Members(ctx, c.home.ID, false)
	if err != nil {
		b.log.Warn("telegram: load the people to tell", "home", c.home.ID, "err", err)
		return
	}
	for _, m := range people {
		if m.ID == c.actor.ID || m.ChatID == 0 || !m.Active() || !m.Role.Records() {
			continue
		}
		lang := m.Lang()
		d := data(lang)
		d["Name"] = c.actor.DisplayName()
		if err := b.sendText(ctx, m.ChatID, b.t(lang, id, d), nil); err != nil {
			b.log.Warn("telegram: tell a housemate", "member", m.ID, "err", err)
		}
	}
}
