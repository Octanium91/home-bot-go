package telegram

import (
	"context"
	"strconv"
	"strings"
	"time"

	"github.com/Octanium91/home-bot-go/internal/service"
)

// plans.go handles the buttons of the reminder of a plan
// (internal/scheduler/plans.go): ✅ done for that day, ⏰ later; ✏️ opens
// the plan's card (domain.CBPlanCard, the lists' "lst:p:").

// cbPlanDone handles domain.CBPlanDone + "<id>:<YYYY-MM-DD>": the plan is
// done that day (the day of the reminder, not the day the button is
// pressed), and the reminder says when.
func (b *Bot) cbPlanDone(ctx context.Context, c *call, arg string) {
	id, rest, _ := strings.Cut(arg, ":")
	n, err := strconv.ParseInt(id, 10, 64)
	day, derr := time.Parse(time.DateOnly, rest)
	if err != nil || derr != nil || b.deps.Items == nil {
		b.answer(ctx, c, b.t(c.lang, "core.invalid_choice"), false)
		return
	}
	if _, err := b.deps.Items.Done(ctx, c.home, c.actor, n, day); err != nil {
		b.planGone(ctx, c, err)
		return
	}
	at := b.localNow(c).Format("15:04")
	b.answer(ctx, c, b.t(c.lang, "lists.done_toast"), false)
	b.edit(ctx, c, appendLine(c.in.cbText, b.t(c.lang, "lists.done_line", map[string]any{"Time": at})), nil)
}

// cbPlanSnooze handles domain.CBPlanSnooze + "<id>:<minutes>": the reminder
// comes again that much later.
func (b *Bot) cbPlanSnooze(ctx context.Context, c *call, arg string) {
	id, rest, _ := strings.Cut(arg, ":")
	n, err := strconv.ParseInt(id, 10, 64)
	mins, merr := strconv.Atoi(rest)
	if err != nil || merr != nil || mins <= 0 || mins > 24*60 || b.deps.Items == nil {
		b.answer(ctx, c, b.t(c.lang, "core.invalid_choice"), false)
		return
	}
	at := b.now().Add(time.Duration(mins) * time.Minute).Truncate(time.Minute)
	if _, err := b.deps.Items.Snooze(ctx, c.home, c.actor, n, at); err != nil {
		b.planGone(ctx, c, err)
		return
	}
	when := at.In(c.home.Location()).Format("15:04")
	b.answer(ctx, c, b.t(c.lang, "lists.snoozed_toast", map[string]any{"Time": when}), false)
	b.edit(ctx, c, appendLine(c.in.cbText, b.t(c.lang, "lists.snoozed_line", map[string]any{"Time": when})), nil)
}

// planGone answers a button of a plan that is no longer there.
func (b *Bot) planGone(ctx context.Context, c *call, err error) {
	if service.IsNotFound(err) {
		b.answer(ctx, c, b.t(c.lang, "lists.gone"), false)
		b.dropKeyboard(ctx, c)
		return
	}
	b.reportError(ctx, c, err)
}
