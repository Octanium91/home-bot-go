package telegram

import (
	"context"
	"strconv"

	"github.com/go-telegram/bot/models"

	"github.com/Octanium91/home-bot-go/internal/domain"
	"github.com/Octanium91/home-bot-go/internal/fsm"
	"github.com/Octanium91/home-bot-go/internal/service"
)

// payments.go implements /pay (and 💸 Record payment of 💸 Bills): an inline
// choice between the rent (only for a rented home), the utilities (a screen
// of their own: the receipt to upload, the total as one sum, one utility)
// and another payment. The rent branch shows the status of
// the period the user should care about (service.Rent.Upcoming) with a
// "Paid" button that records the configured rent like the reminder button
// does (reminders.go) but with source "manual", and a "different amount"
// input; the utility branches start the bill dialogue of bills.go (the
// total one at the amount, its category being domain.CategoryUtilities).
//
// Callback payloads ("pay:" prefix, routed by cbPay):
//
//	pay:menu                    show the choice again
//	pay:util                    the utilities screen
//	pay:bill:<category>         start the bill of one category
//	pay:rent                    rent status of the upcoming period
//	pay:rent:paid:<YYYY-MM>     record the configured rent (source manual)
//	pay:rent:amount:<YYYY-MM>   ask for the amount actually paid
//	pay:total                   the utilities of the month as one amount
//	pay:utility                 start the bill dialogue at its category
//	pay:receipt                 wait for the receipt of a utilities payment
//	                            (receipt_upload.go)
//	pay:cancel                  abort the running finance dialogue
//	pay:cat:<category> / pay:date:today / pay:note:skip / pay:keep /
//	pay:upload / pay:back / pay:done
//	                            dialogue-only presses handled by bills.go

// cmdPay shows what may be recorded (bill_card.go: payScreen).
func (b *Bot) cmdPay(ctx context.Context, c *call) {
	text, kb := b.payScreen(ctx, c)
	b.reply(ctx, c, text, kb)
}

// cbPay routes "pay:<arg>" callbacks.
func (b *Bot) cbPay(ctx context.Context, c *call, arg string) {
	parts := splitArg(arg)
	switch parts[0] {
	case "", "menu":
		text, kb := b.payScreen(ctx, c)
		b.answer(ctx, c, "", false)
		b.edit(ctx, c, text, kb)
	case "new":
		text, kb := b.payScreen(ctx, c)
		b.answer(ctx, c, "", false)
		b.reply(ctx, c, text, kb)
	case "bill":
		cat := domain.UtilityCategory(part(parts, 1))
		if !cat.Valid() {
			b.answer(ctx, c, b.t(c.lang, "core.invalid_choice"), false)
			return
		}
		b.startBill(ctx, c, map[string]any{keyBillCategory: string(cat)})
	case "card", "undo", "fix", "mon", "day", "nonote":
		b.cbPaymentCard(ctx, c, parts)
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
	case "util":
		text, kb := b.utilitiesPayScreen(c)
		b.answer(ctx, c, "", false)
		b.edit(ctx, c, text, kb)
	case "receipt":
		b.startReceiptUpload(ctx, c, nil)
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
		text, kb := b.payScreen(ctx, c)
		b.edit(ctx, c, text, kb)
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
	due := map[string]any{"DueDate": b.shortDate(c.lang, st.DueDate)}
	switch {
	case st.Paid:
		state = b.t(c.lang, "finance.rent_state_paid")
	case st.DaysOverdue > 0:
		state = b.n(c.lang, "finance.rent_state_overdue", st.DaysOverdue, due)
	case st.DaysUntilDue > 0:
		state = b.n(c.lang, "finance.rent_state_due_in", st.DaysUntilDue, due)
	default:
		state = b.t(c.lang, "finance.rent_state_due_today")
	}
	return b.t(c.lang, "finance.rent_status", map[string]any{
		"Period":  b.periodName(c.lang, st.Period),
		"Amount":  st.Amount.Format(c.lang),
		"DueDate": b.formatDate(c.lang, st.DueDate),
		"State":   state,
	})
}

// rentRecorded is the confirmation of a rent recorded through the bot (the
// amount input, the status, a reminder) with its undo, and tells the other
// people of the home who record: their reminders of the month stop.
func (b *Bot) rentRecorded(ctx context.Context, c *call, pay *domain.Payment) (string, *models.InlineKeyboardMarkup) {
	b.tellHousemates(ctx, c, "finance.rent_told", func(lang domain.Language) map[string]any {
		return map[string]any{"Period": b.periodName(lang, pay.Period), "Amount": pay.Money().Format(lang)}
	})
	return b.t(c.lang, "finance.rent_recorded", map[string]any{
		"Period": b.periodName(c.lang, pay.Period), "Amount": pay.Money().Format(c.lang),
	}), keyboard(row(btn(b.t(c.lang, "finance.btn_undo"), cbPay+"undo:"+strconv.FormatInt(pay.ID, 10))))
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
			row(btn(b.t(lang, "finance.btn_rent_paid", map[string]any{"Amount": st.Amount.Format(lang)}), cbPay+"rent:paid:"+p)),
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
				rent = settings.Rent().Format(c.lang)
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
			s.Set(keyPaidRent, pay.ID)
			return nil
		},
		done: func(ctx context.Context, c *call, s *fsm.Session) {
			pay, err := b.deps.Bills.Get(ctx, c.home.ID, s.Int64(keyPaidRent))
			if err != nil {
				b.reportError(ctx, c, err)
				return
			}
			text, kb := b.rentRecorded(ctx, c, pay)
			b.reply(ctx, c, text, kb)
		},
	})
}
