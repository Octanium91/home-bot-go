package telegram

import (
	"context"

	"github.com/go-telegram/bot/models"

	"github.com/Octanium91/home-bot-go/internal/domain"
	"github.com/Octanium91/home-bot-go/internal/fsm"
	"github.com/Octanium91/home-bot-go/internal/service"
)

// payments.go implements /pay (and the "Pay" menu button): an inline
// choice between the rent (only for a rented home), the utilities as one
// total and a separate utility bill. The rent branch shows the status of
// the period the user should care about (service.Rent.Upcoming) with a
// "Paid" button that records the configured rent like the reminder button
// does (reminders.go) but with source "manual", and a "different amount"
// input; the utility branches start the bill dialogue of bills.go (the
// total one at the amount, its category being domain.CategoryUtilities).
//
// Callback payloads ("pay:" prefix, routed by cbPay):
//
//	pay:menu                    show the choice again
//	pay:rent                    rent status of the upcoming period
//	pay:rent:paid:<YYYY-MM>     record the configured rent (source manual)
//	pay:rent:amount:<YYYY-MM>   ask for the amount actually paid
//	pay:total                   the utilities of the month as one amount
//	pay:utility                 start the utility bill dialogue
//	pay:cancel                  abort the running finance dialogue
//	pay:cat:<category> / pay:date:today / pay:note:skip / pay:keep
//	                            dialogue-only presses handled by bills.go

// cmdPay shows the rent / utility choice.
func (b *Bot) cmdPay(ctx context.Context, c *call) {
	b.reply(ctx, c, b.t(c.lang, "finance.pay_title"), b.payMenuKeyboard(ctx, c))
}

// payMenuKeyboard is the choice of what to record: the rent (a rented home
// only), the utilities as one total, a separate utility bill.
func (b *Bot) payMenuKeyboard(ctx context.Context, c *call) *models.InlineKeyboardMarkup {
	lang := c.lang
	var rows [][]models.InlineKeyboardButton
	if settings, err := b.deps.Home.Settings(ctx, c.home.ID); err != nil || settings.TracksRent() {
		rows = append(rows, row(btn(b.t(lang, "finance.btn_pay_rent"), cbPay+"rent")))
	}
	rows = append(rows, row(
		btn(b.t(lang, "finance.btn_pay_total"), cbPay+"total"),
		btn(b.t(lang, "finance.btn_pay_utility"), cbPay+"utility"),
	))
	return keyboard(rows...)
}

// cbPay routes "pay:<arg>" callbacks.
func (b *Bot) cbPay(ctx context.Context, c *call, arg string) {
	parts := splitArg(arg)
	switch parts[0] {
	case "", "menu":
		b.answer(ctx, c, "", false)
		b.edit(ctx, c, b.t(c.lang, "finance.pay_title"), b.payMenuKeyboard(ctx, c))
	case "rent":
		switch part(parts, 1) {
		case "amount":
			p, ok := b.parsePeriodArg(ctx, c, part(parts, 2))
			if !ok {
				return
			}
			if settings, err := b.deps.Home.Settings(ctx, c.home.ID); err == nil && !settings.TracksRent() {
				b.answer(ctx, c, b.t(c.lang, "finance.rent_off"), true)
				b.dropKeyboard(ctx, c)
				return
			}
			b.startInput(ctx, c, stBillRentAmount, map[string]any{keyPeriod: p.String()})
		case "paid":
			p, ok := b.parsePeriodArg(ctx, c, part(parts, 2))
			if !ok {
				return
			}
			b.recordRentPaid(ctx, c, p, domain.SourceManual)
		default:
			b.showRentStatus(ctx, c)
		}
	case "total":
		b.startBill(ctx, c, map[string]any{keyBillCategory: string(domain.CategoryUtilities)})
	case "utility":
		b.startBill(ctx, c, nil)
	case "cancel":
		b.cancelDialogue(ctx, c)
	default:
		b.dispatchDialogue(ctx, c)
	}
}

// showRentStatus edits the menu message into the status of the upcoming
// rent period with the Paid / different-amount buttons; an owned home has
// no rent to show.
func (b *Bot) showRentStatus(ctx context.Context, c *call) {
	settings, err := b.deps.Home.Settings(ctx, c.home.ID)
	if err != nil {
		b.reportError(ctx, c, err)
		return
	}
	if !settings.TracksRent() {
		b.answer(ctx, c, b.t(c.lang, "finance.rent_off"), true)
		b.edit(ctx, c, b.t(c.lang, "finance.pay_title"), b.payMenuKeyboard(ctx, c))
		return
	}
	st, err := b.deps.Rent.Upcoming(ctx, c.home, settings, b.now())
	if err != nil {
		b.reportError(ctx, c, err)
		return
	}
	b.answer(ctx, c, "", false)
	b.edit(ctx, c, b.rentStatusText(c, st), b.rentStatusKeyboard(c.lang, st))
}

// rentStatusText renders period, amount, due date and the paid / due /
// overdue state of a rent period.
func (b *Bot) rentStatusText(c *call, st *service.Status) string {
	var state string
	switch {
	case st.Paid:
		state = b.t(c.lang, "finance.rent_state_paid")
	case st.DaysOverdue > 0:
		state = b.n(c.lang, "finance.rent_state_overdue", st.DaysOverdue)
	case st.DaysUntilDue > 0:
		state = b.n(c.lang, "finance.rent_state_due_in", st.DaysUntilDue)
	default:
		state = b.t(c.lang, "finance.rent_state_due_today")
	}
	return b.t(c.lang, "finance.rent_status", map[string]any{
		"Period":  b.periodName(c.lang, st.Period),
		"Amount":  st.Amount.String(),
		"DueDate": b.formatDate(c.lang, st.DueDate),
		"State":   state,
	})
}

// rentStatusKeyboard offers Paid / different amount for an unpaid period
// and a way back to the choice. The Paid button carries the bot's own
// "pay:rent:paid:" payload, not the reminder's domain.CBRentPaid, so the
// payment is stored with source "manual": no reminder was involved.
func (b *Bot) rentStatusKeyboard(lang domain.Language, st *service.Status) *models.InlineKeyboardMarkup {
	var rows [][]models.InlineKeyboardButton
	if !st.Paid {
		p := st.Period.String()
		rows = append(rows,
			row(btn(b.t(lang, "finance.btn_rent_paid"), cbPay+"rent:paid:"+p)),
			row(btn(b.t(lang, "finance.btn_rent_amount"), cbPay+"rent:amount:"+p)),
		)
	}
	rows = append(rows, b.backRow(lang, cbPay+"menu"))
	return keyboard(rows...)
}

// registerRentAmountState registers bill_rent_amount: a single text input
// that records the rent of the session period with the typed amount.
func (b *Bot) registerRentAmountState() {
	b.registerTextInput(stBillRentAmount, textInput{
		prompt: func(ctx context.Context, c *call, s *fsm.Session) (string, *models.InlineKeyboardMarkup) {
			rent := "—"
			if settings, err := b.deps.Home.Settings(ctx, c.home.ID); err == nil {
				rent = settings.Rent().String()
			}
			text := b.t(c.lang, "finance.rent_amount_prompt", map[string]any{
				"Period": b.periodName(c.lang, b.sessionPeriod(c, s)),
				"Rent":   rent,
			})
			return text, keyboard(b.cancelRow(c.lang, cbPay+"cancel"))
		},
		apply: func(ctx context.Context, c *call, s *fsm.Session, text string) error {
			amount, err := parseAmount(text)
			if err != nil {
				return err
			}
			if amount <= 0 {
				return &service.ValidationError{Reason: service.ReasonAmount}
			}
			p, err := domain.ParsePeriod(s.String(keyPeriod))
			if err != nil {
				return &service.ValidationError{Reason: service.ReasonPeriod}
			}
			// Everybody who records for the home may pay the rent at once
			// (the reminder reaches them all): one at a time.
			unlock := b.lockUser(c.home.ID)
			defer unlock()
			settings, err := b.deps.Home.Settings(ctx, c.home.ID)
			if err != nil {
				return err
			}
			pay, err := b.deps.Rent.MarkPaid(ctx, c.home, settings, p, amount, domain.SourceManual)
			if err != nil {
				return err
			}
			b.log.Info("telegram: rent recorded", "user", c.home.ID, "period", p.String(), "amount", pay.Amount)
			s.Set(keyPaidAmount, pay.Amount)
			s.Set(keyBillCurrency, string(pay.Currency))
			return nil
		},
		done: func(ctx context.Context, c *call, s *fsm.Session) {
			b.replyT(ctx, c, "finance.rent_recorded", map[string]any{
				"Period": b.periodName(c.lang, b.sessionPeriod(c, s)),
				"Amount": money(s.Int64(keyPaidAmount), domain.Currency(s.String(keyBillCurrency))),
			})
		},
	})
}
