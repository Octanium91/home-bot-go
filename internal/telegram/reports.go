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
//   - /current_month: totals of the current month (the rent when the home
//     is rented or one was paid, every utility category, total) followed by
//     the list of payments; the menu shows the previous month the same way;
//   - /report [3|6|12]: per-month totals of the last N months (3 by
//     default), the total, the monthly average and the breakdown by
//     category;
//   - the "Reports" main-menu button: an inline menu with the five choices
//     ("report:month", "report:prev", "report:3", "report:6", "report:12");
//     pressing a button edits the menu message into the report and keeps
//     the buttons so the user can switch between the views;
//   - a month with payments offers to delete one recorded by mistake
//     ("report:del:<YYYY-MM>" lists them, "report:delp:<id>:<YYYY-MM>" asks,
//     "report:delok:<id>:<YYYY-MM>" deletes; "report:m:<YYYY-MM>" shows the
//     month again).
//
// The rendering functions are pure (they take the service reports as
// input) so that the tests can check the layout against fixtures.

// reportsKeyboard offers the current and the previous month and the three
// range lengths.
func (b *Bot) reportsKeyboard(lang domain.Language) *models.InlineKeyboardMarkup {
	rows := [][]models.InlineKeyboardButton{
		row(btn(b.t(lang, "finance.btn_report_month"), cbReport+"month"),
			btn(b.t(lang, "finance.btn_report_prev"), cbReport+"prev")),
	}
	var r []models.InlineKeyboardButton
	for _, n := range service.ReportMonths {
		r = append(r, btn(b.n(lang, "finance.btn_report_months", n), cbReport+strconv.Itoa(n)))
	}
	return keyboard(append(rows, r)...)
}

// cmdCurrentMonth handles /current_month.
func (b *Bot) cmdCurrentMonth(ctx context.Context, c *call) {
	p := b.currentPeriod(c)
	rep, text, err := b.monthReport(ctx, c, p)
	if err != nil {
		b.reportError(ctx, c, err)
		return
	}
	b.reply(ctx, c, text, b.monthKeyboard(c, p, len(rep.Payments), false))
}

// cmdReport handles /report [3|6|12] (3 when the argument is missing) and
// the "Reports" menu button, which opens the inline menu instead.
func (b *Bot) cmdReport(ctx context.Context, c *call) {
	if fromMenu(c) && c.in.args == "" {
		b.reply(ctx, c, b.t(c.lang, "finance.reports_title"), b.reportsKeyboard(c.lang))
		return
	}
	months := service.ReportMonths[0]
	if c.in.args != "" {
		n, ok := parseIntArg(c.in.args)
		if !ok {
			b.replyT(ctx, c, "bot.validation.months")
			return
		}
		months = n
	}
	text, err := b.rangeReportText(ctx, c, months)
	if err != nil {
		b.reportError(ctx, c, err)
		return
	}
	b.reply(ctx, c, text, nil)
}

// cbReport handles "report:<month|prev|3|6|12>" by editing the menu
// message into the requested report, and the deleting of a payment of a
// month ("report:m:", "report:del:", "report:delp:", "report:delok:").
func (b *Bot) cbReport(ctx context.Context, c *call, arg string) {
	switch {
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
			text, err := b.rangeReportText(ctx, c, n)
			if err != nil {
				b.answer(ctx, c, b.errorMessage(c.lang, err), true)
				return
			}
			b.answer(ctx, c, "", false)
			b.edit(ctx, c, text, b.reportsKeyboard(c.lang))
			return
		}
	}
	b.answer(ctx, c, b.t(c.lang, "core.invalid_choice"), false)
}

// showMonth edits the message into the report of month p with the report
// views and the delete row; toast is answered first.
func (b *Bot) showMonth(ctx context.Context, c *call, p domain.Period, toast string) {
	rep, text, err := b.monthReport(ctx, c, p)
	if err != nil {
		b.answer(ctx, c, b.errorMessage(c.lang, err), true)
		return
	}
	b.answer(ctx, c, toast, false)
	b.edit(ctx, c, text, b.monthKeyboard(c, p, len(rep.Payments), true))
}

// monthKeyboard is the keyboard under the report of month p: the report
// views (menu) and, for whoever records, the row that deletes a payment of
// the month when it has any; nil when nothing is left.
func (b *Bot) monthKeyboard(c *call, p domain.Period, payments int, menu bool) *models.InlineKeyboardMarkup {
	var rows [][]models.InlineKeyboardButton
	if menu {
		rows = append(rows, b.reportsKeyboard(c.lang).InlineKeyboard...)
	}
	if payments > 0 && c.may(permRecord) {
		rows = append(rows, row(btn(b.t(c.lang, "finance.btn_delete_payment"), cbReport+"del:"+p.String())))
	}
	if len(rows) == 0 {
		return nil
	}
	return keyboard(rows...)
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
		b.edit(ctx, c, b.t(lang, "finance.delete_pick", map[string]any{"Period": b.periodName(lang, p)}), keyboard(rows...))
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
			row(btn(b.t(lang, "finance.btn_delete_yes"), cbReport+"delok:"+parts[1]+":"+p.String())),
			b.backRow(lang, cbReport+"del:"+p.String()),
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

// monthReport loads the report of month p and renders it.
func (b *Bot) monthReport(ctx context.Context, c *call, p domain.Period) (*service.MonthReport, string, error) {
	loc := c.home.Location()
	// Any moment of the month will do: its first day.
	day := time.Date(p.Year, p.Month, 1, 12, 0, 0, 0, loc)
	rep, err := b.deps.Reports.CurrentMonth(ctx, c.home.ID, day, loc)
	if err != nil {
		return nil, "", err
	}
	return rep, b.formatMonthReport(c.lang, rep, loc, b.authors(ctx, c)), nil
}

// rangeReportText loads and renders the N-month report (the service
// validates N).
func (b *Bot) rangeReportText(ctx context.Context, c *call, months int) (string, error) {
	rep, err := b.deps.Reports.Range(ctx, c.home.ID, months, b.now(), c.home.Location())
	if err != nil {
		return "", err
	}
	return b.formatRangeReport(c.lang, rep), nil
}

// formatMonthReport renders a MonthReport: header, the rent line (a rented
// home, or a rent paid), one line per utility category, the total and the
// payment list, each payment with who recorded it when authors names them
// (a home of several people).
func (b *Bot) formatMonthReport(lang domain.Language, rep *service.MonthReport, loc *time.Location, authors map[int64]string) string {
	if loc == nil {
		loc = time.UTC
	}
	t := rep.Totals
	cur := t.Currency
	var sb strings.Builder
	sb.WriteString(b.t(lang, "finance.report_month_title", map[string]any{"Period": b.periodName(lang, t.Period)}))
	sb.WriteString("\n\n")
	if rep.TracksRent || t.Rent != 0 {
		sb.WriteString(b.t(lang, "finance.report_rent", map[string]any{"Amount": money(t.Rent, cur)}))
		sb.WriteByte('\n')
	}
	for _, cat := range sortedCategories(t.ByCategory) {
		sb.WriteString(b.t(lang, "finance.report_category", map[string]any{
			"Category": b.categoryName(lang, cat), "Amount": money(t.ByCategory[cat], cur),
		}))
		sb.WriteByte('\n')
	}
	sb.WriteString(b.t(lang, "finance.report_total", map[string]any{"Amount": money(t.Total, cur)}))
	b.writeOther(&sb, lang, rep.Other)
	sb.WriteString("\n\n")
	if len(rep.Payments) == 0 {
		sb.WriteString(b.t(lang, "finance.report_no_payments"))
		return sb.String()
	}
	sb.WriteString(b.t(lang, "finance.report_payments_title"))
	for _, p := range rep.Payments {
		sb.WriteByte('\n')
		line := b.paymentLine(lang, p, loc)
		if name, ok := authors[p.CreatedBy]; ok {
			line += " · " + b.t(lang, "finance.report_by", map[string]any{"Name": name})
		}
		sb.WriteString(line)
	}
	return sb.String()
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

// formatRangeReport renders a RangeReport: the per-month table, the total,
// the monthly average and the breakdown by category (the rent first, when
// the home is rented or one was paid).
func (b *Bot) formatRangeReport(lang domain.Language, rep *service.RangeReport) string {
	cur := rep.Currency
	var sb strings.Builder
	sb.WriteString(b.n(lang, "finance.report_range_title", len(rep.Months), map[string]any{
		"From": b.periodName(lang, rep.From), "To": b.periodName(lang, rep.To),
	}))
	sb.WriteString("\n\n")
	for _, mt := range rep.Months {
		sb.WriteString(b.t(lang, "finance.report_month_line", map[string]any{
			"Period": b.periodName(lang, mt.Period), "Amount": money(mt.Total, cur),
		}))
		sb.WriteByte('\n')
	}
	sb.WriteByte('\n')
	sb.WriteString(b.t(lang, "finance.report_total", map[string]any{"Amount": money(rep.Total, cur)}))
	sb.WriteByte('\n')
	sb.WriteString(b.t(lang, "finance.report_average", map[string]any{"Amount": money(rep.Average, cur)}))
	sb.WriteString("\n\n")
	sb.WriteString(b.t(lang, "finance.report_by_category"))
	if rep.TracksRent || rep.Rent != 0 {
		sb.WriteByte('\n')
		sb.WriteString(b.t(lang, "finance.report_rent", map[string]any{"Amount": money(rep.Rent, cur)}))
	}
	for _, cat := range sortedCategories(rep.ByCategory) {
		sb.WriteByte('\n')
		sb.WriteString(b.t(lang, "finance.report_category", map[string]any{
			"Category": b.categoryName(lang, cat), "Amount": money(rep.ByCategory[cat], cur),
		}))
	}
	b.writeOther(&sb, lang, rep.Other)
	return sb.String()
}

// writeOther appends one block per currency the report could not fold into
// its totals (service.MonthReport.Other / RangeReport.Other): a heading
// naming the currency, the rent when there is one, the utility categories
// and that currency's own total. Amounts of different currencies are never
// added together, so these sums are listed separately rather than silently
// dropped from the report. Nothing is written for a single-currency report.
func (b *Bot) writeOther(sb *strings.Builder, lang domain.Language, other []service.CurrencyTotals) {
	for _, o := range other {
		sb.WriteString("\n\n")
		sb.WriteString(b.t(lang, "finance.report_other", map[string]any{"Currency": string(o.Currency)}))
		if o.Rent != 0 {
			sb.WriteByte('\n')
			sb.WriteString(b.t(lang, "finance.report_rent", map[string]any{"Amount": money(o.Rent, o.Currency)}))
		}
		for _, cat := range sortedCategories(o.ByCategory) {
			sb.WriteByte('\n')
			sb.WriteString(b.t(lang, "finance.report_category", map[string]any{
				"Category": b.categoryName(lang, cat), "Amount": money(o.ByCategory[cat], o.Currency),
			}))
		}
		sb.WriteByte('\n')
		sb.WriteString(b.t(lang, "finance.report_total", map[string]any{"Amount": money(o.Total, o.Currency)}))
	}
}

// paymentLine renders one payment of a month report: its date, category,
// amount and note.
func (b *Bot) paymentLine(lang domain.Language, p *domain.Payment, loc *time.Location) string {
	line := b.t(lang, "finance.report_payment_line", map[string]any{
		"Date":     b.formatDate(lang, p.PaidAt.In(loc)),
		"Category": b.categoryName(lang, p.Category),
		"Amount":   p.Money().String(),
	})
	if p.Note != "" {
		line += " — " + p.Note
	}
	return line
}
