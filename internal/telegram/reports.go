package telegram

import (
	"context"
	"strconv"
	"strings"
	"time"

	"github.com/go-telegram/bot/models"

	"github.com/Octanium91/home-bot-go/internal/domain"
	"github.com/Octanium91/home-bot-go/internal/service"
)

// reports.go implements the reports of spec 1.7:
//
//   - the "Reports" main-menu button and /report: a menu of the current and
//     the previous month by name ("report:m:<YYYY-MM>") and the 3, 6 and
//     12 month ranges ("report:3", "report:6", "report:12");
//   - a month (and /current_month): the rent and the bills, each payment on
//     its own line under the sum it belongs to, the total and what was paid
//     in other currencies; ◀️ and ▶️ walk to the neighbouring months, and
//     "🗑 Delete a record" deletes one recorded by mistake ("report:del:<YYYY-MM>"
//     lists them, "report:delp:<id>:<YYYY-MM>" asks, "report:delok:<id>:<YYYY-MM>"
//     deletes);
//   - a range (and /report 3|6|12): one line per month, the total, the
//     monthly average of the complete months and what the money went on,
//     with a button per month.
//
// "report:month" and "report:prev", the buttons of older messages, still
// work. The rendering functions are pure (they take the service reports as
// input) so that the tests can check the layout against fixtures.

// reportsKeyboard offers the current and the previous month and the ranges.
func (b *Bot) reportsKeyboard(c *call) *models.InlineKeyboardMarkup {
	lang, cur := c.lang, b.currentPeriod(c)
	return keyboard(
		row(b.monthButton(lang, "finance.btn_report_m", cur), b.monthButton(lang, "finance.btn_report_m", cur.Prev())),
		b.rangeRow(lang),
		b.backRow(lang, cbBills+"menu"),
	)
}

// monthButton opens the report of month p, labelled by the message id.
func (b *Bot) monthButton(lang domain.Language, id string, p domain.Period) models.InlineKeyboardButton {
	return btn(b.t(lang, id, map[string]any{"Month": upperFirst(b.monthName(lang, p))}), cbReport+"m:"+p.String())
}

// rangeRow is the row of the range reports.
func (b *Bot) rangeRow(lang domain.Language) []models.InlineKeyboardButton {
	var r []models.InlineKeyboardButton
	for _, n := range service.ReportMonths {
		label := b.t(lang, "finance.btn_report_range", map[string]any{"Count": n})
		if n == 12 {
			label = b.t(lang, "finance.btn_report_year")
		}
		r = append(r, btn(label, cbReport+strconv.Itoa(n)))
	}
	return r
}

// cmdCurrentMonth handles /current_month.
func (b *Bot) cmdCurrentMonth(ctx context.Context, c *call) {
	p := b.currentPeriod(c)
	rep, text, err := b.monthReport(ctx, c, p)
	if err != nil {
		b.reportError(ctx, c, err)
		return
	}
	b.reply(ctx, c, text, b.monthKeyboard(c, p, len(rep.Payments)))
}

// cmdReport handles /report [3|6|12] and the "Reports" menu button: the
// menu without an argument, the range report with one.
func (b *Bot) cmdReport(ctx context.Context, c *call) {
	if c.in.args == "" {
		b.reply(ctx, c, b.t(c.lang, "finance.reports_title"), b.reportsKeyboard(c))
		return
	}
	n, ok := parseIntArg(c.in.args)
	if !ok {
		b.replyT(ctx, c, "bot.validation.months")
		return
	}
	rep, text, err := b.rangeReport(ctx, c, n)
	if err != nil {
		b.reportError(ctx, c, err)
		return
	}
	b.reply(ctx, c, text, b.rangeKeyboard(c.lang, rep))
}

// cbReport handles the buttons of the reports (see the top of the file) by
// editing their message into the view asked for.
func (b *Bot) cbReport(ctx context.Context, c *call, arg string) {
	switch {
	case arg == "menu":
		b.answer(ctx, c, "", false)
		b.edit(ctx, c, b.t(c.lang, "finance.reports_title"), b.reportsKeyboard(c))
		return
	case arg == "month":
		b.showMonth(ctx, c, b.currentPeriod(c), "")
		return
	case arg == "prev":
		b.showMonth(ctx, c, b.currentPeriod(c).Prev(), "")
		return
	case strings.HasPrefix(arg, "m:"):
		if p, err := domain.ParsePeriod(strings.TrimPrefix(arg, "m:")); err == nil {
			b.showMonth(ctx, c, p, "")
			return
		}
	case strings.HasPrefix(arg, "del"):
		b.cbDeletePayment(ctx, c, arg)
		return
	default:
		if n, ok := parseIntArg(arg); ok {
			rep, text, err := b.rangeReport(ctx, c, n)
			if err != nil {
				b.answer(ctx, c, b.errorMessage(c.lang, err), true)
				return
			}
			b.answer(ctx, c, "", false)
			b.edit(ctx, c, text, b.rangeKeyboard(c.lang, rep))
			return
		}
	}
	b.answer(ctx, c, b.t(c.lang, "core.invalid_choice"), false)
}

// showMonth edits the message into the report of month p; toast is
// answered first.
func (b *Bot) showMonth(ctx context.Context, c *call, p domain.Period, toast string) {
	rep, text, err := b.monthReport(ctx, c, p)
	if err != nil {
		b.answer(ctx, c, b.errorMessage(c.lang, err), true)
		return
	}
	b.answer(ctx, c, toast, false)
	b.edit(ctx, c, text, b.monthKeyboard(c, p, len(rep.Payments)))
}

// monthKeyboard is the keyboard under the report of month p: the months
// before and after it (not past the current one), the fixing of a record
// for whoever records when the month has any, and the ranges.
func (b *Bot) monthKeyboard(c *call, p domain.Period, payments int) *models.InlineKeyboardMarkup {
	lang := c.lang
	nav := row(b.monthButton(lang, "finance.btn_report_prev_month", p.Prev()))
	if p.Before(b.currentPeriod(c)) {
		nav = append(nav, b.monthButton(lang, "finance.btn_report_next_month", p.Next()))
	}
	rows := [][]models.InlineKeyboardButton{nav}
	if payments > 0 && c.may(permRecord) {
		rows = append(rows, row(btn(b.t(lang, "finance.btn_delete_payment"), cbReport+"del:"+p.String())))
	}
	return keyboard(append(rows, b.rangeRow(lang))...)
}

// rangeKeyboard opens each month of the range, three a row, then the
// ranges.
func (b *Bot) rangeKeyboard(lang domain.Language, rep *service.RangeReport) *models.InlineKeyboardMarkup {
	var rows [][]models.InlineKeyboardButton
	var cur []models.InlineKeyboardButton
	for _, mt := range rep.Months {
		cur = append(cur, btn(upperFirst(b.monthName(lang, mt.Period)), cbReport+"m:"+mt.Period.String()))
		if len(cur) == 3 {
			rows = append(rows, cur)
			cur = nil
		}
	}
	if len(cur) > 0 {
		rows = append(rows, cur)
	}
	return keyboard(append(rows, b.rangeRow(lang))...)
}

// cbDeletePayment walks through deleting a payment of a month: the list of
// them, the question, the deletion (a bill, or a rent payment, the month then
// due again).
func (b *Bot) cbDeletePayment(ctx context.Context, c *call, arg string) {
	lang := c.lang
	parts := strings.Split(arg, ":")
	invalid := func() { b.answer(ctx, c, b.t(lang, "core.invalid_choice"), false) }
	p, err := domain.ParsePeriod(parts[len(parts)-1])
	if err != nil || !c.may(permRecord) {
		invalid()
		return
	}
	rep, _, err := b.monthReport(ctx, c, p)
	if err != nil {
		b.answer(ctx, c, b.errorMessage(lang, err), true)
		return
	}
	loc := c.home.Location()
	if parts[0] == "del" && len(parts) == 2 {
		var rows [][]models.InlineKeyboardButton
		for _, pay := range rep.Payments {
			rows = append(rows, row(btn(truncateRunes(b.paymentLine(lang, pay, loc), 60),
				cbReport+"delp:"+strconv.FormatInt(pay.ID, 10)+":"+p.String())))
		}
		rows = append(rows, b.backRow(lang, cbReport+"m:"+p.String()))
		b.answer(ctx, c, "", false)
		b.edit(ctx, c, b.t(lang, "finance.delete_pick", map[string]any{"Period": b.monthName(lang, p)}), keyboard(rows...))
		return
	}
	if len(parts) != 3 {
		invalid()
		return
	}
	id, err := strconv.ParseInt(parts[1], 10, 64)
	if err != nil {
		invalid()
		return
	}
	var pay *domain.Payment
	for _, q := range rep.Payments {
		if q.ID == id {
			pay = q
		}
	}
	if pay == nil {
		b.showMonth(ctx, c, p, b.t(lang, "finance.payment_gone"))
		return
	}
	switch parts[0] {
	case "delp":
		b.answer(ctx, c, "", false)
		b.edit(ctx, c, b.t(lang, "finance.delete_confirm", map[string]any{"Line": b.paymentLine(lang, pay, loc)}), keyboard(
			b.backRow(lang, cbReport+"del:"+p.String()),
			row(btn(b.t(lang, "finance.btn_delete_yes"), cbReport+"delok:"+parts[1]+":"+p.String())),
		))
	case "delok":
		if err := b.deps.Bills.Remove(ctx, c.home.ID, pay); err != nil {
			b.answer(ctx, c, b.errorMessage(lang, err), true)
			return
		}
		b.log.Info("telegram: payment deleted", "user", c.home.ID, "payment", pay.ID, "kind", pay.Kind, "period", pay.Period.String())
		b.showMonth(ctx, c, p, b.t(lang, "finance.payment_deleted"))
	default:
		invalid()
	}
}

// currentMonthText loads and renders the current-month report.
func (b *Bot) currentMonthText(ctx context.Context, c *call) (string, error) {
	_, text, err := b.monthReport(ctx, c, b.currentPeriod(c))
	return text, err
}

// monthText loads and renders the report of month p.
func (b *Bot) monthText(ctx context.Context, c *call, p domain.Period) (string, error) {
	_, text, err := b.monthReport(ctx, c, p)
	return text, err
}

// monthExtras is what the report of a month says besides its payments.
type monthExtras struct {
	// running marks the current month, not over yet.
	running bool
	// rent and due are the rent of the month and its due date while it is
	// not recorded (zero otherwise or when unknown).
	rent domain.Money
	due  time.Time
}

// monthReport loads the report of month p and renders it.
func (b *Bot) monthReport(ctx context.Context, c *call, p domain.Period) (*service.MonthReport, string, error) {
	loc := c.home.Location()
	// Any moment of the month will do: its first day.
	day := time.Date(p.Year, p.Month, 1, 12, 0, 0, 0, loc)
	rep, err := b.deps.Reports.CurrentMonth(ctx, c.home.ID, day, loc)
	if err != nil {
		return nil, "", err
	}
	ex := monthExtras{running: p == b.currentPeriod(c)}
	if rep.TracksRent && !hasRent(rep.Payments) {
		if settings, err := b.deps.Home.Settings(ctx, c.home.ID); err == nil {
			ex.rent, ex.due = settings.Rent(), b.deps.Rent.DueDate(settings, p, loc)
		}
	}
	return rep, b.formatMonthReport(c.lang, rep, loc, b.authors(ctx, c), ex), nil
}

// hasRent tells whether a rent payment is among pays.
func hasRent(pays []*domain.Payment) bool {
	for _, p := range pays {
		if p.Kind == domain.PaymentRent {
			return true
		}
	}
	return false
}

// rangeReport loads and renders the N-month report (the service validates
// N).
func (b *Bot) rangeReport(ctx context.Context, c *call, months int) (*service.RangeReport, string, error) {
	rep, err := b.deps.Reports.Range(ctx, c.home.ID, months, b.now(), c.home.Location())
	if err != nil {
		return nil, "", err
	}
	return rep, b.formatRangeReport(c.lang, rep), nil
}

// formatMonthReport renders a MonthReport: the month (marked while it
// runs), the rent payments (or that the rent is not paid yet), the bills
// under their sum, the total and the sums in other currencies. Each
// payment names its date and note, and who recorded it when authors names
// them (a home of several people). The current month without bills says
// where the bills paid now go.
func (b *Bot) formatMonthReport(lang domain.Language, rep *service.MonthReport, loc *time.Location, authors map[int64]string, ex monthExtras) string {
	if loc == nil {
		loc = time.UTC
	}
	t := rep.Totals
	cur := t.Currency
	title := "finance.report_month_title"
	if ex.running {
		title = "finance.report_month_running"
	}
	lines := []string{b.t(lang, title, map[string]any{"Period": upperFirst(b.periodName(lang, t.Period))})}
	var bills []*domain.Payment
	for _, p := range rep.Payments {
		if p.Kind != domain.PaymentRent {
			bills = append(bills, p)
			continue
		}
		lines = append(lines, b.t(lang, "finance.report_rent_line", map[string]any{
			"Amount": p.Money().Format(lang), "Date": b.shortDate(lang, p.PaidAt.In(loc)),
		})+b.lineTail(lang, p, authors))
	}
	if rep.TracksRent && !hasRent(rep.Payments) {
		if ex.running && ex.rent.Amount > 0 {
			lines = append(lines, b.t(lang, "finance.report_rent_unpaid", map[string]any{
				"Amount": ex.rent.Format(lang), "DueDate": b.shortDate(lang, ex.due),
			}))
		} else {
			lines = append(lines, b.t(lang, "finance.report_rent_none"))
		}
	}
	if len(bills) > 0 {
		lines = append(lines, b.t(lang, "finance.report_bills", map[string]any{"Amount": money(lang, t.Utilities, cur)}))
		for _, p := range bills {
			lines = append(lines, b.t(lang, "finance.report_bill_line", map[string]any{
				"Category": b.categoryName(lang, p.Category), "Amount": p.Money().Format(lang),
				"Date": b.shortDate(lang, p.PaidAt.In(loc)),
			})+b.lineTail(lang, p, authors))
		}
	}
	if len(rep.Payments) == 0 {
		lines = append(lines, b.t(lang, "finance.report_no_payments"))
	} else {
		lines = append(lines, b.t(lang, "finance.report_total", map[string]any{"Amount": money(lang, t.Total, cur)}))
	}
	lines = append(lines, b.otherLines(lang, rep.Other)...)
	if ex.running && len(bills) == 0 {
		lines = append(lines, "", b.t(lang, "finance.report_bills_later", map[string]any{
			"Period": b.monthName(lang, t.Period), "Prev": b.monthName(lang, t.Period.Prev()),
		}))
	}
	return strings.Join(lines, "\n")
}

// lineTail is what follows a payment in the report: its note and, in a
// home of several people, who recorded it.
func (b *Bot) lineTail(lang domain.Language, p *domain.Payment, authors map[int64]string) string {
	var tail string
	if p.Note != "" {
		tail += " — " + p.Note
	}
	if name, ok := authors[p.CreatedBy]; ok {
		tail += " · " + b.t(lang, "finance.report_by", map[string]any{"Name": name})
	}
	return tail
}

// authors names the people of the home by id, the removed ones marked, for
// the lines that say who recorded what; nil when the home has one person
// (there is nobody to tell apart).
func (b *Bot) authors(ctx context.Context, c *call) map[int64]string {
	people, err := b.deps.Home.Members(ctx, c.home.ID, true)
	if err != nil {
		b.log.Warn("telegram: load the people of the home", "home", c.home.ID, "err", err)
		return nil
	}
	if len(people) < 2 {
		return nil
	}
	out := make(map[int64]string, len(people))
	for _, p := range people {
		name := p.DisplayName()
		if !p.RemovedAt.IsZero() {
			name += b.t(c.lang, "bot.members.removed_mark")
		}
		out[p.ID] = name
	}
	return out
}

// formatRangeReport renders a RangeReport: one line per month (the
// current one marked), the total, the monthly average and what the money
// went on (the rent first, when the home is rented or one was paid), then
// the sums in other currencies.
func (b *Bot) formatRangeReport(lang domain.Language, rep *service.RangeReport) string {
	cur := rep.Currency
	lines := []string{b.n(lang, "finance.report_range_title", len(rep.Months)), ""}
	for _, mt := range rep.Months {
		id := "finance.report_month_line"
		if mt.Period == rep.To {
			id = "finance.report_month_line_running"
		}
		lines = append(lines, b.t(lang, id, map[string]any{
			"Period": upperFirst(b.monthName(lang, mt.Period)), "Amount": money(lang, mt.Total, cur),
		}))
	}
	lines = append(lines, "",
		b.t(lang, "finance.report_total", map[string]any{"Amount": money(lang, rep.Total, cur)}),
		b.t(lang, "finance.report_average", map[string]any{"Amount": money(lang, rep.Average, cur)}))
	var parts []string
	if rep.TracksRent || rep.Rent != 0 {
		parts = append(parts, b.t(lang, "finance.report_rent", map[string]any{"Amount": money(lang, rep.Rent, cur)}))
	}
	for _, cat := range sortedCategories(rep.ByCategory) {
		parts = append(parts, b.t(lang, "finance.report_category", map[string]any{
			"Category": b.categoryName(lang, cat), "Amount": money(lang, rep.ByCategory[cat], cur),
		}))
	}
	if len(parts) > 0 {
		lines = append(append(lines, "", b.t(lang, "finance.report_by_category")), parts...)
	}
	if other := b.otherLines(lang, rep.Other); len(other) > 0 {
		lines = append(append(lines, ""), other...)
	}
	return strings.Join(lines, "\n")
}

// otherLines says what was paid in each currency the report could not fold
// into its totals (service.MonthReport.Other / RangeReport.Other). Amounts
// of different currencies are never added together, so these sums are
// listed apart rather than silently dropped; nothing for a single-currency
// report.
func (b *Bot) otherLines(lang domain.Language, other []service.CurrencyTotals) []string {
	var lines []string
	for _, o := range other {
		lines = append(lines, b.t(lang, "finance.report_other", map[string]any{
			"Currency": string(o.Currency), "Amount": money(lang, o.Total, o.Currency),
		}))
	}
	return lines
}

// paymentLine names one payment in a line: its date, category, amount
// and note.
func (b *Bot) paymentLine(lang domain.Language, p *domain.Payment, loc *time.Location) string {
	line := b.t(lang, "finance.report_payment_line", map[string]any{
		"Date":     b.shortDate(lang, p.PaidAt.In(loc)),
		"Category": b.categoryName(lang, p.Category),
		"Amount":   p.Money().Format(lang),
	})
	if p.Note != "" {
		line += " — " + p.Note
	}
	return line
}
