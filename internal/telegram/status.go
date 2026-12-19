package telegram

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/go-telegram/bot/models"

	"github.com/Octanium91/home-bot-go/internal/domain"
	"github.com/Octanium91/home-bot-go/internal/inverter/monitor"
	"github.com/Octanium91/home-bot-go/internal/service"
)

// refreshTimeout bounds one on-demand inverter read triggered by the
// "Refresh" button (the monitor serialises it through the poller).
const refreshTimeout = 30 * time.Second

// lastOutageWindow is how far back the home status looks for the last
// connection outage in the journal.
const lastOutageWindow = 30 * 24 * time.Hour

// cmdStatus shows the home status (homeStatus).
func (b *Bot) cmdStatus(ctx context.Context, c *call) {
	text, kb, err := b.homeStatus(ctx, c, false)
	if err != nil {
		b.reportError(ctx, c, err)
		return
	}
	b.reply(ctx, c, text, kb)
}

// cbHome handles the buttons of the home status, "home:<arg>":
//
//	refresh   every inverter is read afresh, then the home status replaces
//	          the message
//	menu      the home status replaces the message as it is known (the Back
//	          of what the home opens: the power, the devices)
//	new       the home status as a new message (the button of a message
//	          that must stay, the outage digest)
//	power     the inverter in detail; a home with several asks which one
//	inv:<id>  one inverter in detail, with the Back to the home
func (b *Bot) cbHome(ctx context.Context, c *call, arg string) {
	if id, ok := strings.CutPrefix(arg, "inv:"); ok {
		b.homeInverter(ctx, c, id)
		return
	}
	switch arg {
	case "new":
		b.answer(ctx, c, "", false)
		b.cmdStatus(ctx, c)
	case "power":
		b.homePower(ctx, c)
	case "refresh", "menu":
		// Answer right away: the reads may take up to refreshTimeout each.
		b.answer(ctx, c, "", false)
		if arg == "refresh" {
			b.typing(ctx, c.chatID)
		}
		text, kb, err := b.homeStatus(ctx, c, arg == "refresh")
		if err != nil {
			b.reportError(ctx, c, err)
			return
		}
		b.edit(ctx, c, text, kb)
	default:
		b.answer(ctx, c, b.t(c.lang, "core.invalid_choice"), false)
	}
}

// homePower opens the inverter of the home in detail; a home with several
// asks which one first.
func (b *Bot) homePower(ctx context.Context, c *call) {
	invs, err := b.deps.Inverters.List(ctx, c.home.ID)
	if err != nil {
		b.reportError(ctx, c, err)
		return
	}
	switch len(invs) {
	case 0:
		b.answer(ctx, c, b.t(c.lang, "bot.status.no_inverters"), true)
	case 1:
		b.homeInverter(ctx, c, strconv.FormatInt(invs[0].ID, 10))
	default:
		var rows [][]models.InlineKeyboardButton
		for _, inv := range invs {
			rows = append(rows, row(btn(inv.Name, cbHomePrefix+"inv:"+strconv.FormatInt(inv.ID, 10))))
		}
		rows = append(rows, b.backRow(c.lang, cbHomePrefix+"menu"))
		b.answer(ctx, c, "", false)
		b.edit(ctx, c, b.t(c.lang, "bot.home.power_pick"), keyboard(rows...))
	}
}

// homeInverter shows one inverter in detail in the message of the home
// status: the card of "inv:status:<id>" read afresh, with a Back to the
// home (to the choice of the inverter in a home with several).
func (b *Bot) homeInverter(ctx context.Context, c *call, arg string) {
	id, err := strconv.ParseInt(arg, 10, 64)
	if err != nil {
		b.answer(ctx, c, b.t(c.lang, "core.invalid_choice"), false)
		return
	}
	inv, err := b.deps.Inverters.Get(ctx, c.home.ID, id)
	if err != nil {
		b.answer(ctx, c, b.errorMessage(c.lang, err), true)
		return
	}
	back := cbHomePrefix + "menu"
	if invs, lerr := b.deps.Inverters.List(ctx, c.home.ID); lerr == nil && len(invs) > 1 {
		back = cbHomePrefix + "power"
	}
	b.answer(ctx, c, "", false)
	b.typing(ctx, c.chatID)
	kb := b.statusKeyboard(c.lang, id, c.may(permConfigure))
	kb.InlineKeyboard[0][0].CallbackData = cbHomePrefix + "inv:" + arg
	kb.InlineKeyboard = append(kb.InlineKeyboard, b.backRow(c.lang, back))
	b.edit(ctx, c, b.freshStatus(ctx, c, inv), kb)
}

// homeStatus renders the status of the home for a phone: the time in the
// title, then each inverter (power, battery, load; its name only in a home
// with several), then the rent (a rented home only) and the utilities paid
// for the previous month (unless switched off) for those who see the money,
// the meter readings of the period that matters now for whoever records
// them (no line for a home without meters), and the last outage of the
// connection when there was one. With refresh every enabled inverter is
// read first; a failed read is noted under it.
func (b *Bot) homeStatus(ctx context.Context, c *call, refresh bool) (string, *models.InlineKeyboardMarkup, error) {
	lang, now := c.lang, b.now()
	settings, err := b.deps.Home.Settings(ctx, c.home.ID)
	if err != nil {
		return "", nil, err
	}
	invs, err := b.deps.Inverters.List(ctx, c.home.ID)
	if err != nil {
		return "", nil, err
	}

	lines := []string{b.t(lang, "bot.home.title", map[string]any{"Time": now.In(c.home.Location()).Format("15:04:05")})}
	if len(invs) == 0 {
		lines = append(lines, "", b.t(lang, "bot.status.no_inverters"))
	}
	// The inverters are read at once: one that does not answer takes the
	// whole refreshTimeout, and one after another several such would not
	// fit in the handler's time.
	notes := make([]string, len(invs))
	if refresh {
		var wg sync.WaitGroup
		for i, inv := range invs {
			if !inv.Enabled {
				continue
			}
			wg.Go(func() {
				rctx, cancel := context.WithTimeout(ctx, refreshTimeout)
				_, rerr := b.deps.Monitor.Refresh(rctx, inv.ID)
				cancel()
				if rerr != nil && !errors.Is(rerr, domain.ErrNotFound) {
					b.log.Debug("telegram: inverter refresh failed", "inverter", inv.ID, "err", rerr)
					notes[i] = b.t(lang, "bot.status.refresh_failed", map[string]any{"Error": b.errorMessage(lang, rerr)})
				}
			})
		}
		wg.Wait()
	}
	for i, inv := range invs {
		note := notes[i]
		st, _ := b.deps.Monitor.State(inv.ID)
		lines = append(lines, "", monitor.FormatBrief(b.tr, lang, inv, st, now, len(invs) > 1))
		if !inv.Enabled {
			lines = append(lines, b.t(lang, "bot.home.paused"))
		}
		if note != "" {
			lines = append(lines, note)
		}
	}

	home, err := b.moneyLines(ctx, c, settings, now)
	if err != nil {
		return "", nil, err
	}
	if line := b.internetLine(ctx, c, now); line != "" {
		home = append(home, line)
	}
	devLine := b.devicesLine(c)
	if devLine != "" {
		home = append(home, devLine)
	}
	if len(home) > 0 {
		lines = append(append(lines, ""), home...)
	}

	// What the home opens: the power in detail (a home with several
	// inverters asks which one) and the devices.
	buttons := row(btn(b.t(lang, "bot.status.btn_refresh"), cbHomePrefix+"refresh"))
	if len(invs) > 0 {
		buttons = append(buttons, btn(b.t(lang, "bot.home.btn_power"), cbHomePrefix+"power"))
	}
	rows := [][]models.InlineKeyboardButton{buttons}
	// The devices: for everybody once the home has one, for the owner
	// always (they add the first one there).
	if devLine != "" || (b.deps.Devices != nil && c.may(permConfigure)) {
		rows = append(rows, row(btn(b.t(lang, "devices.btn_status"), cbDevices+"list")))
	}
	if len(invs) == 0 && c.may(permConfigure) {
		rows = append(rows, row(btn(b.t(lang, "bot.invset.btn_rescan"), cbInv+"rescan")))
	}
	return strings.Join(lines, "\n"), keyboard(rows...), nil
}

// internetLine says, from the journal, when the connection to Telegram last
// dropped for a minute or more (minToldOutage) within lastOutageWindow; ""
// when it did not (the bot is online, or the status would not arrive).
func (b *Bot) internetLine(ctx context.Context, c *call, now time.Time) string {
	if j := b.deps.Repos.Journal; j != nil {
		entries, err := j.List(ctx, c.home.ID, now.Add(-lastOutageWindow), now.Add(time.Second), domain.EntryTelegramOnline)
		if err != nil {
			b.log.Warn("telegram: read the journal for the home status", "err", err)
		}
		for i := len(entries) - 1; i >= 0; i-- {
			e := entries[i]
			if e.Type != domain.EntryTelegramOnline {
				continue
			}
			minutes := detailInt(e.Details["minutes"])
			since, perr := time.Parse(time.RFC3339, fmt.Sprint(e.Details["since"]))
			if perr != nil {
				since = e.OccurredAt.Add(-time.Duration(minutes) * time.Minute)
			}
			if e.OccurredAt.Sub(since) < minToldOutage {
				continue // a blip is no news
			}
			return b.t(c.lang, "bot.home.internet_last", map[string]any{
				"When":     b.clock(c.lang, c.home.Location(), since),
				"Duration": monitor.HumanDuration(b.tr, c.lang, time.Duration(minutes)*time.Minute),
			})
		}
	}
	return ""
}

// homeRent picks the rent period of the home status: the previous month while
// it is overdue, otherwise the current month, paid or not (unlike
// Rent.Upcoming, which moves on to the next unpaid month for /pay), or the
// next one when the current month fell due before the user registered.
func (b *Bot) homeRent(ctx context.Context, c *call, settings *domain.HomeSettings, now time.Time) (*service.Status, error) {
	cur := domain.PeriodOf(now.In(c.home.Location()))
	prev, err := b.deps.Rent.Status(ctx, c.home, settings, cur.Prev(), now)
	if err != nil || prev.Overdue() {
		return prev, err
	}
	st, err := b.deps.Rent.Status(ctx, c.home, settings, cur, now)
	if err != nil || !st.NotApplicable {
		return st, err
	}
	return b.deps.Rent.Status(ctx, c.home, settings, cur.Next(), now)
}

// utilitiesLine tells what was paid for the utilities of the previous
// month, the one they are paid for now (every utility payment for that
// month, per currency), or that nothing is recorded yet.
func (b *Bot) utilitiesLine(ctx context.Context, c *call, settings *domain.HomeSettings, now time.Time) (string, error) {
	p := domain.PeriodOf(now.In(c.home.Location())).Prev()
	pays, err := b.deps.Bills.List(ctx, c.home.ID, p)
	if err != nil {
		return "", err
	}
	sums := map[domain.Currency]int64{}
	var order []domain.Currency
	for _, pay := range pays {
		if pay.Kind != domain.PaymentUtility {
			continue
		}
		if _, ok := sums[pay.Currency]; !ok {
			order = append(order, pay.Currency)
		}
		sums[pay.Currency] += pay.Amount
	}
	data := map[string]any{"Period": b.monthName(c.lang, p)}
	if len(order) == 0 {
		return b.t(c.lang, "bot.home.utilities_none", data), nil
	}
	// The household currency first.
	sort.SliceStable(order, func(i, j int) bool { return order[i] == settings.RentCurrency && order[j] != settings.RentCurrency })
	amounts := make([]string, 0, len(order))
	for _, cur := range order {
		amounts = append(amounts, money(c.lang, sums[cur], cur))
	}
	data["Amount"] = strings.Join(amounts, " + ")
	return b.t(c.lang, "bot.home.utilities_paid", data), nil
}

// rentLine renders the rent of the period that matters now.
func (b *Bot) rentLine(lang domain.Language, st *service.Status) string {
	data := map[string]any{
		"Period": b.monthName(lang, st.Period),
		"Date":   b.shortDate(lang, st.DueDate),
		"Amount": st.Amount.Format(lang),
	}
	switch {
	case st.Paid:
		return b.t(lang, "bot.home.rent_paid", data)
	case st.Overdue():
		return b.n(lang, "bot.home.rent_overdue", st.DaysOverdue, data)
	case st.DaysUntilDue > 0:
		return b.n(lang, "bot.home.rent_due", st.DaysUntilDue, data)
	default:
		return b.t(lang, "bot.home.rent_today", data)
	}
}

// metersLine renders the meter readings of the period that matters now.
func (b *Bot) metersLine(lang domain.Language, st *service.MeterStatus) string {
	data := map[string]any{
		"Period": b.monthName(lang, st.Period),
		"Date":   b.shortDate(lang, st.DueDate),
	}
	switch {
	case st.Submitted:
		return b.t(lang, "bot.home.meters_submitted", data)
	case st.DaysOverdue > 0:
		return b.n(lang, "bot.home.meters_overdue", st.DaysOverdue, data)
	case st.DaysUntilDue > 0:
		return b.n(lang, "bot.home.meters_due", st.DaysUntilDue, data)
	default:
		return b.t(lang, "bot.home.meters_today", data)
	}
}

// detailInt reads a whole number from journal details, which hold float64
// after a round trip through JSONB.
func detailInt(v any) int {
	switch n := v.(type) {
	case int:
		return n
	case int64:
		return int(n)
	case float64:
		return int(n)
	}
	return 0
}

// statusText renders the monitor summary plus an "updated at" line, which
// also guarantees that consecutive refreshes produce different texts (Telegram
// refuses to edit a message into identical content).
func (b *Bot) statusText(c *call, inv *domain.Inverter, st *domain.InverterState, note string) string {
	text := monitor.FormatStatus(b.tr, c.lang, inv, st)
	if note != "" {
		text += "\n" + note
	}
	now := b.now().In(c.home.Location())
	return text + "\n" + b.t(c.lang, "bot.status.updated_at", map[string]any{"Time": now.Format("15:04:05")})
}

// statusKeyboard is the Refresh / Settings row under a status message (the
// settings for whoever configures the home).
func (b *Bot) statusKeyboard(lang domain.Language, inverterID int64, configure bool) *models.InlineKeyboardMarkup {
	id := strconv.FormatInt(inverterID, 10)
	buttons := row(btn(b.t(lang, "bot.status.btn_refresh"), domain.CBInverterStatus+id))
	if configure {
		buttons = append(buttons, btn(b.t(lang, "bot.status.btn_settings"), cbInv+"menu:"+id))
	}
	return keyboard(buttons, row(b.voltageButton(lang, id)))
}

// alertHead returns the trigger line of an alert notification when the
// pressed button belongs to one, "" otherwise. The monitor sends an alert as
// a single line with the Status button (monitor/notify.go); refreshing it in
// place turns it into "<alert line>\n\n<status summary>", the shape alerts
// of earlier versions had from the start. Either way the line that says what
// happened must survive the refresh. A /status card starts with the status
// title and the inverter submenu spans several lines without a blank one, so
// neither matches. For the two-part shape the title is compared in the
// user's current language: an alert sent in a language changed since is
// refreshed without its head.
func (b *Bot) alertHead(c *call, inv *domain.Inverter) string {
	text := strings.TrimSpace(c.in.cbText)
	title, _, _ := strings.Cut(monitor.FormatStatus(b.tr, c.lang, inv, nil), "\n")
	if text == "" || title == "" {
		return ""
	}
	head, rest, ok := strings.Cut(text, "\n\n")
	if !ok {
		if strings.Contains(text, "\n") || strings.HasPrefix(text, title) {
			return ""
		}
		return text
	}
	if strings.TrimSpace(head) == "" || !strings.HasPrefix(rest, title) {
		return ""
	}
	return head
}

// cbInverterStatus handles "inv:status:<id>": it forces a fresh read through
// the monitor and edits the message with the new summary (keeping the
// trigger line when the message is an alert). A disabled or unknown
// inverter (monitor reports ErrNotFound) shows the stored state.
func (b *Bot) cbInverterStatus(ctx context.Context, c *call, arg string) {
	id, err := strconv.ParseInt(arg, 10, 64)
	if err != nil {
		b.answer(ctx, c, b.t(c.lang, "core.invalid_choice"), false)
		return
	}
	inv, err := b.deps.Inverters.Get(ctx, c.home.ID, id)
	if err != nil {
		b.answer(ctx, c, b.errorMessage(c.lang, err), true)
		return
	}
	// Answer right away: the read below may take up to refreshTimeout and an
	// unanswered callback keeps the client's spinner running.
	b.answer(ctx, c, "", false)
	b.typing(ctx, c.chatID)
	text := b.freshStatus(ctx, c, inv)
	if head := b.alertHead(c, inv); head != "" {
		text = head + "\n\n" + text
	}
	b.edit(ctx, c, text, b.statusKeyboard(c.lang, id, c.may(permConfigure)))
}

// freshStatus reads the inverter through the monitor and renders its
// status; a failed read is noted under the state known before.
func (b *Bot) freshStatus(ctx context.Context, c *call, inv *domain.Inverter) string {
	rctx, cancel := context.WithTimeout(ctx, refreshTimeout)
	_, rerr := b.deps.Monitor.Refresh(rctx, inv.ID)
	cancel()
	note := ""
	if rerr != nil && !errors.Is(rerr, domain.ErrNotFound) {
		b.log.Debug("telegram: inverter refresh failed", "inverter", inv.ID, "err", rerr)
		note = b.t(c.lang, "bot.status.refresh_failed", map[string]any{"Error": b.errorMessage(c.lang, rerr)})
	}
	st, _ := b.deps.Monitor.State(inv.ID)
	return b.statusText(c, inv, st, note)
}
