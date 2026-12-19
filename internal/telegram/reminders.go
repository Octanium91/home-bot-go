package telegram

import (
	"context"

	"github.com/go-telegram/bot/models"

	"github.com/Octanium91/home-bot-go/internal/domain"
	"github.com/Octanium91/home-bot-go/internal/journal"
	"github.com/Octanium91/home-bot-go/internal/service"
)

// reminders.go handles the inline buttons the scheduler attaches to its
// rent and meter reminders (internal/scheduler). The callback payloads are
// the shared domain.CB* prefixes followed by the period ("YYYY-MM"):
//
//   - rent:paid:<period>    records the configured rent (source "reminder")
//     and finishes the reminder message with a "paid" line;
//   - rent:later:<period>   dismisses the reminder for today;
//   - meter:enter:<period>  starts the meter reading dialogue (meters.go);
//   - meter:submit:<period> marks the readings of the period as submitted;
//   - util:paid:<period>    records the utilities of the period (bills.go);
//   - util:later:<period>   dismisses the reminder until it comes again;
//   - util:skip:<period>    no more reminders of the period;
//   - util:receipt:<period> the receipt of the payment is sent next
//     (receipt_upload.go).
//
// The "meter:submit:" button is reused by the meter summary and the /pay
// rent status records the rent through the same recordRentPaid (with its
// own payload and source "manual"), so the handlers work for any message,
// not only for reminders.

// parsePeriodArg parses the period argument of a reminder callback; a
// malformed payload (never produced by the bot) is answered as an invalid
// choice.
func (b *Bot) parsePeriodArg(ctx context.Context, c *call, arg string) (domain.Period, bool) {
	p, err := domain.ParsePeriod(arg)
	if err != nil {
		b.answer(ctx, c, b.t(c.lang, "core.invalid_choice"), false)
		return domain.Period{}, false
	}
	return p, true
}

// cbRentPaid handles domain.CBRentPaid + "YYYY-MM": the rent for the
// period is recorded with the configured amount and source "reminder".
func (b *Bot) cbRentPaid(ctx context.Context, c *call, arg string) {
	p, ok := b.parsePeriodArg(ctx, c, arg)
	if !ok {
		return
	}
	b.recordRentPaid(ctx, c, p, domain.SourceReminder)
}

// recordRentPaid records the configured rent for p with the given source
// and finishes the button's message with a "paid" line. A second press (or
// a payment recorded through /pay in the meantime) is reported gracefully:
// the message is still finished and its keyboard removed.
//
// Rent.MarkPaid is a check-then-insert, and two presses of the same button
// that arrive together (a double tap, a client retry) are processed in
// separate goroutines outside the FSM lock, so the call is serialised per
// user: the second press then sees the first payment and is answered as
// already recorded instead of inserting a duplicate.
func (b *Bot) recordRentPaid(ctx context.Context, c *call, p domain.Period, source domain.PaymentSource) {
	unlock := b.lockUser(c.home.ID)
	defer unlock()
	settings, err := b.deps.Home.Settings(ctx, c.home.ID)
	if err != nil {
		b.reportError(ctx, c, err)
		return
	}
	pay, err := b.deps.Rent.MarkPaid(ctx, c.home, settings, p, 0, source)
	if err != nil {
		if service.ValidationReason(err) == service.ReasonRentOff {
			// A button left over from before the rent was switched off.
			b.answer(ctx, c, b.t(c.lang, "finance.rent_off"), true)
			b.dropKeyboard(ctx, c)
			return
		}
		if service.ValidationReason(err) == service.ReasonAlreadyPaid {
			b.answer(ctx, c, b.t(c.lang, "bot.validation.already_paid"), false)
			b.edit(ctx, c, appendLine(c.in.cbText, b.t(c.lang, "finance.rent_paid_already", map[string]any{
				"Period": b.periodName(c.lang, p),
			})), nil)
			return
		}
		b.reportError(ctx, c, err)
		return
	}
	b.log.Info("telegram: rent marked paid", "user", c.home.ID, "period", p.String(), "amount", pay.Amount, "source", pay.Source)
	b.answer(ctx, c, b.t(c.lang, "finance.rent_paid_toast"), false)
	text, kb := b.rentRecorded(ctx, c, pay)
	b.edit(ctx, c, appendLine(c.in.cbText, text), kb)
}

// cbRentLater handles domain.CBRentLater + "YYYY-MM": the reminder is
// dismissed with a toast and loses its buttons. The scheduler sends the
// next reminder on its own schedule (daily while overdue).
func (b *Bot) cbRentLater(ctx context.Context, c *call, arg string) {
	p, ok := b.parsePeriodArg(ctx, c, arg)
	if !ok {
		return
	}
	// Say when the next reminder comes: on the due day before it, tomorrow
	// from then on (the scheduler's stages).
	toast := b.t(c.lang, "finance.rent_later_tomorrow")
	if settings, err := b.deps.Home.Settings(ctx, c.home.ID); err == nil {
		if due := b.deps.Rent.DueDate(settings, p, c.home.Location()); b.today(c).Before(due) {
			toast = b.t(c.lang, "finance.rent_later_until", map[string]any{"Date": b.shortDate(c.lang, due)})
		}
	}
	b.answer(ctx, c, toast, false)
	b.dropKeyboard(ctx, c)
}

// cbMeterEnter handles domain.CBMeterEnter + "YYYY-MM": the meter reading
// dialogue starts for that period (not necessarily the current month) in a
// message of its own, so the reminder keeps its deadline.
func (b *Bot) cbMeterEnter(ctx context.Context, c *call, arg string) {
	p, ok := b.parsePeriodArg(ctx, c, arg)
	if !ok {
		return
	}
	b.startMeters(ctx, c, p, false, true)
}

// cbMeterSubmit handles domain.CBMeterSubmit + "YYYY-MM". With readings on
// record the period is marked as submitted and the message is finished
// with a confirmation line. Without readings (the "Already submitted"
// button of a reminder pressed before anything was entered) there is
// nothing to stamp, so the user is offered to enter the readings now; that
// dialogue then confirms the submission automatically when it finishes.
func (b *Bot) cbMeterSubmit(ctx context.Context, c *call, arg string) {
	p, ok := b.parsePeriodArg(ctx, c, arg)
	if !ok {
		return
	}
	err := b.deps.Meters.ConfirmSubmitted(ctx, c.home.ID, p, b.now())
	if err != nil {
		if service.ValidationReason(err) == service.ReasonNoReadings {
			b.answer(ctx, c, "", false)
			b.edit(ctx, c, b.t(c.lang, "finance.meters_none_yet", map[string]any{
				"Period": b.periodName(c.lang, p),
			}), keyboard(
				row(btn(b.t(c.lang, "finance.btn_meters_enter"), cbMtr+"start:"+p.String()+":submit")),
				row(btn(b.t(c.lang, "core.cancel"), cbMtr+"close")),
			))
			return
		}
		b.reportError(ctx, c, err)
		return
	}
	b.log.Info("telegram: meter readings confirmed", "user", c.home.ID, "period", p.String())
	b.answer(ctx, c, b.t(c.lang, "finance.meters_submitted_toast"), false)
	b.edit(ctx, c, appendLine(c.in.cbText, b.t(c.lang, "finance.meters_submitted", map[string]any{
		"Period": b.monthName(c.lang, p),
	})), nil)
}

// submitKeyboard is the "Readings submitted" button shown under a meter
// summary.
func (b *Bot) submitKeyboard(lang domain.Language, p domain.Period) *models.InlineKeyboardMarkup {
	return keyboard(row(btn(b.t(lang, "finance.btn_meters_submit"), domain.CBMeterSubmit+p.String())))
}

// cbUtilPaid handles domain.CBUtilPaid + "YYYY-MM": the utilities bill of
// the period is recorded from its reminder, the month and the category
// already chosen.
func (b *Bot) cbUtilPaid(ctx context.Context, c *call, arg string) {
	p, ok := b.parsePeriodArg(ctx, c, arg)
	if !ok {
		return
	}
	b.startBill(ctx, c, map[string]any{
		keyBillCategory: string(domain.CategoryUtilities), keyBillPeriod: p.String(), keyBillPeriodSet: true,
		keyBillSource: string(domain.SourceReminder),
	})
}

// cbUtilLater handles domain.CBUtilLater + "YYYY-MM": the reminder goes, and
// comes again in the days of the settings.
func (b *Bot) cbUtilLater(ctx context.Context, c *call, arg string) {
	if _, ok := b.parsePeriodArg(ctx, c, arg); !ok {
		return
	}
	days := domain.DefaultUtilitiesRepeat
	if settings, err := b.deps.Home.Settings(ctx, c.home.ID); err == nil && settings.UtilitiesRepeatDays > 0 {
		days = settings.UtilitiesRepeatDays
	}
	b.answer(ctx, c, b.tr.N(c.lang, "finance.util_later", days), false)
	b.dropKeyboard(ctx, c)
}

// cbUtilSkip handles domain.CBUtilSkip + "YYYY-MM": no more reminders of the
// utilities of the period (paid elsewhere, or nothing to pay), kept in the
// reminder log of the home and journaled.
func (b *Bot) cbUtilSkip(ctx context.Context, c *call, arg string) {
	p, ok := b.parsePeriodArg(ctx, c, arg)
	if !ok {
		return
	}
	if err := b.deps.Repos.ReminderLog.MarkSent(ctx, c.home.ID, domain.ReminderUtility, p, domain.StageSkip); err != nil {
		b.reportError(ctx, c, err)
		return
	}
	journal.Record(ctx, b.deps.Repos.Journal, domain.JournalEntry{
		UserID: c.home.ID, Category: domain.JournalReminder, Type: domain.EntryUtilitiesSkipped,
		Details: map[string]any{"period": p.String(), "by": c.actor.ID},
	})
	b.answer(ctx, c, "", false)
	b.edit(ctx, c, appendLine(c.in.cbText, b.t(c.lang, "finance.util_skipped", map[string]any{"Period": b.periodName(c.lang, p)})), nil)
}
