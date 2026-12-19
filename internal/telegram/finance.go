package telegram

import (
	"context"
	"errors"
	"math"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/Octanium91/home-bot-go/internal/domain"
	"github.com/Octanium91/home-bot-go/internal/fsm"
	"github.com/Octanium91/home-bot-go/internal/service"
)

// finance.go holds what the finance dialogues share: the FSM state names,
// the session keys, the registration points called by the core
// (registerFinanceStates / registerFinanceCallbacks), the global "pay:" and
// "mtr:" callback routers and small formatting / parsing helpers (period
// names, dates, money, meter values).
//
// Dialogue layout (one file per feature):
//
//   - reminders.go  rent:paid / rent:later / meter:enter / meter:submit
//     buttons built by the scheduler;
//   - payments.go   /pay menu, rent status and the "different amount" input;
//   - bills.go      utility bill entry (bill_* states);
//   - meters.go     meter readings (meter_input_* states);
//   - reports.go    /current_month, /report and the reports menu;
//   - photos.go     photos and albums: stored, read in the background,
//     then checked on their cards (photo_value);
//   - ocr.go        receipts read from photos, saved from their cards.
//
// Every user-facing string of these files lives in the "finance.*" area of
// the i18n catalogues (internal/i18n/locales/finance.<lang>.json).

// Dialogue states of the finance flows (see docs/ARCHITECTURE.md section 3).
const (
	// --- utility bill entry (bills.go) --------------------------------------
	stBillCategory fsm.State = "bill_category"
	stBillAmount   fsm.State = "bill_amount"
	stBillDate     fsm.State = "bill_date"
	stBillNote     fsm.State = "bill_note"
	// stBillPeriod asks which month a bill is for when its payment date
	// moved it away from the month the amount step showed.
	stBillPeriod fsm.State = "bill_period"
	// stBillRentAmount asks for a rent amount that differs from the
	// configured one (payments.go).
	stBillRentAmount fsm.State = "bill_rent_amount"

	// --- meter readings (meters.go) -----------------------------------------
	stMeterPick  fsm.State = "meter_input_pick"
	stMeterValue fsm.State = "meter_input_value"

	// --- photos (photos.go): the value of a photo typed by the user ---------
	stPhotoValue fsm.State = "photo_value"
)

// Session keys of the finance dialogues. Values must be JSON serialisable:
// numbers come back from the dialog_states table as float64, so the typed
// fsm.Session getters are used everywhere.
const (
	// keyPeriod is the month ("YYYY-MM") the dialogue works on.
	keyPeriod = "period"

	keyBillCategory = "bill_category" // domain.UtilityCategory
	keyBillAmount   = "bill_amount"   // minor units
	keyBillCurrency = "bill_currency" // ISO code
	keyBillPeriod   = "bill_period"   // "YYYY-MM": the month the bill is for
	keyBillDate     = "bill_date"     // "2006-01-02"
	keyBillNote     = "bill_note"
	keyBillSource   = "bill_source" // domain.PaymentSource ("" = manual)
	// keyBillPeriodSet tells that the month was picked (or recognised);
	// otherwise the bill is for the month before its payment.
	keyBillPeriodSet = "bill_period_set"
	// keyBillShown is the month the amount step showed ("YYYY-MM"), asked
	// about when the payment date points at another one.
	keyBillShown = "bill_shown"
	// keyBillPrefilled marks a bill dialogue started from an OCR result: the
	// prompts then offer a "Keep <recognised value>" button.
	keyBillPrefilled = "bill_prefilled"
	// keyBillPhoto is the photo whose receipt the dialogue edits: the bill is
	// recorded through it (ocr.go).
	keyBillPhoto = "bill_photo"
	// keyPaidRent carries the rent payment recorded by the apply step of
	// bill_rent_amount to its confirmation.
	keyPaidRent = "paid_rent"

	keyMeter = "meter" // domain.MeterType being entered
	// keyAutoSubmit makes the Finish step confirm the submission right away
	// (used when "Already submitted" was pressed before any reading existed).
	keyAutoSubmit = "auto_submit"

	// keyPhoto is the photo whose value photo_value asks for.
	keyPhoto = "photo"
	// keyReturnPeriod and keyReturnSubmit keep the meter dialogue that
	// photo_value interrupted (its month and keyAutoSubmit): it goes on once
	// the value is in.
	keyReturnPeriod = "return_period"
	keyReturnSubmit = "return_submit"
)

// registerFinanceStates registers the finance dialogue states. It is called
// by registerStates once from newBot.
func (b *Bot) registerFinanceStates() {
	b.registerBillStates()
	b.registerMeterStates()
	b.fsm.Register(stPhotoValue, b.withCall(b.stPhotoValue))
}

// registerFinanceCallbacks registers the callback prefixes owned by the
// finance layer. The shared reminder prefixes (rent:*, meter:*) and
// "report:" are registered by the core and route to reminders.go /
// reports.go directly.
//
// Every "pay:" and "mtr:" payload goes through one global router per
// prefix; sub-actions that only make sense inside a dialogue (category
// picks, "Keep", "Finish") are forwarded to the FSM handler of the current
// state through dispatchDialogue, so a stale button pressed after the
// dialogue ended is answered with "no longer active" instead of doing
// something unexpected. The photo cards ("pho:") carry the photo they act
// on and need no dialogue.
func (b *Bot) registerFinanceCallbacks() {
	b.callbacks.add(cbPay, b.cbPay, permRecord, false)
	b.callbacks.add(cbMtr, b.cbMeters, permRecord, false)
	b.callbacks.add(cbPhoto, b.cbPhoto, permRecord, false)
	b.callbacks.add(cbBills, b.cbBillsHub, permRecord, false)
}

// dispatchDialogue feeds a dialogue-only callback to the FSM handler of the
// user's current state. Global callbacks run outside the per-user FSM lock,
// so calling Dispatch here is safe. An idle user pressed a stale button.
func (b *Bot) dispatchDialogue(ctx context.Context, c *call) {
	handled, err := b.fsm.Dispatch(ctx, c.actor.ID, c.event())
	switch {
	case err != nil && errors.Is(err, fsm.ErrUnknownState):
		b.log.Warn("telegram: cleared unknown dialogue state", "user", c.home.ID, "err", err)
		b.answer(ctx, c, b.t(c.lang, "core.cancelled"), false)
	case err != nil:
		b.reportError(ctx, c, err)
	case !handled:
		b.answer(ctx, c, b.t(c.lang, "bot.callback_expired"), false)
	}
}

// cancelDialogue implements the Cancel button of the finance prompts: it
// clears the dialogue and replaces the prompt with "Cancelled".
func (b *Bot) cancelDialogue(ctx context.Context, c *call) {
	sess, err := b.fsm.Current(ctx, c.actor.ID)
	if err == nil {
		err = b.abandonDialogue(ctx, c, sess)
	}
	if err != nil {
		b.reportError(ctx, c, err)
		return
	}
	b.answer(ctx, c, "", false)
	b.edit(ctx, c, b.t(c.lang, "core.cancelled"), nil)
}

// abandonDialogue clears the user's dialogue from outside its handlers
// (/cancel, /start, the Cancel buttons). sess is the session being dropped
// (nil when idle); nothing of it outlives the cancel: the photo cards keep
// their own buttons.
func (b *Bot) abandonDialogue(ctx context.Context, c *call, _ *fsm.Session) error {
	return b.fsm.Cancel(ctx, c.actor.ID)
}

// --- time helpers ------------------------------------------------------------

// localNow returns the bot clock in the user's time zone.
func (b *Bot) localNow(c *call) time.Time {
	return b.now().In(c.home.Location())
}

// today returns local midnight of the current day in the user's time zone.
func (b *Bot) today(c *call) time.Time {
	now := b.localNow(c)
	return time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, now.Location())
}

// currentPeriod returns the month containing the local "now".
func (b *Bot) currentPeriod(c *call) domain.Period {
	return domain.PeriodOf(b.localNow(c))
}

// sessionPeriod reads keyPeriod from the session, falling back to the
// current month when it is missing or malformed.
func (b *Bot) sessionPeriod(c *call, s *fsm.Session) domain.Period {
	if p, err := domain.ParsePeriod(s.String(keyPeriod)); err == nil {
		return p
	}
	return b.currentPeriod(c)
}

// periodName renders a period as "<localized month> <year>" using the
// shared notify.month_<n> ids, e.g. "March 2026" / "березень 2026".
func (b *Bot) periodName(lang domain.Language, p domain.Period) string {
	return b.t(lang, "notify.month_"+strconv.Itoa(int(p.Month))) + " " + strconv.Itoa(p.Year)
}

// upperFirst capitalises the first letter ("сентябрь 2026" → "Сентябрь
// 2026") for a month that starts a line.
func upperFirst(s string) string {
	r, n := utf8.DecodeRuneInString(s)
	if r == utf8.RuneError {
		return s
	}
	return string(unicode.ToUpper(r)) + s[n:]
}

// shortDate renders a date in a line of a list: "5 окт" / "Oct 5", with the
// year when it is not this one (notify.mon_<n>, notify.short_date and
// notify.short_date_year).
func (b *Bot) shortDate(lang domain.Language, t time.Time) string {
	id := "notify.short_date"
	if t.Year() != b.now().Year() {
		id = "notify.short_date_year"
	}
	return b.t(lang, id, map[string]any{
		"Day": t.Day(), "Month": b.t(lang, "notify.mon_"+strconv.Itoa(int(t.Month()))), "Year": t.Year(),
	})
}

// isoDate is the layout of dates stored in session data.
const isoDate = "2006-01-02"

// formatDate renders a date with the catalogue layout (notify.date_format).
func (b *Bot) formatDate(lang domain.Language, t time.Time) string {
	layout := b.t(lang, "notify.date_format")
	if layout == "" || layout == "notify.date_format" {
		layout = isoDate
	}
	return t.Format(layout)
}

// dateLayouts lists the accepted human date formats. Go's unpadded verbs
// ("2", "1") also accept zero-padded digits, so "05.03.2026" and "5.3.2026"
// both parse with the first layout.
var dateLayouts = []string{
	"2.1.2006",   // DD.MM.YYYY (default in uk / ru)
	"2006-1-2",   // ISO
	"2/1/2006",   // DD/MM/YYYY
	"2-1-2006",   // DD-MM-YYYY
	"2.1.06",     // DD.MM.YY
	"2006.1.2",   // YYYY.MM.DD
	"2 Jan 2006", // 5 Mar 2026
	"Jan 2 2006", // Mar 5 2026
	"Jan 2, 2006",
}

// parseDate parses a date typed by a human (DD.MM.YYYY, YYYY-MM-DD, ...)
// as local midnight in loc. Years before 2000 are rejected as typos.
func parseDate(text string, loc *time.Location) (time.Time, bool) {
	text = strings.TrimSpace(text)
	if loc == nil {
		loc = time.UTC
	}
	for _, layout := range dateLayouts {
		t, err := time.ParseInLocation(layout, text, loc)
		if err != nil {
			continue
		}
		if t.Year() < 2000 {
			return time.Time{}, false
		}
		return t, true
	}
	return time.Time{}, false
}

// parseISODate reads a session date ("2006-01-02") as local midnight in loc.
func parseISODate(s string, loc *time.Location) (time.Time, bool) {
	if s == "" {
		return time.Time{}, false
	}
	if loc == nil {
		loc = time.UTC
	}
	t, err := time.ParseInLocation(isoDate, s, loc)
	if err != nil {
		return time.Time{}, false
	}
	return t, true
}

// --- formatting helpers ------------------------------------------------------

// money renders minor units with the currency code ("1234.50 UAH").
func money(lang domain.Language, minor int64, cur domain.Currency) string {
	return domain.Money{Amount: minor, Currency: cur}.Format(lang)
}

// amountSpaces strips the characters humans use to group thousands.
var amountSpaces = strings.NewReplacer(" ", "", "\u00a0", "", " ", "")

// parseAmount parses a money amount typed by a human into minor units. It
// is domain.ParseAmount preceded by the ambiguity checks the prompts rely
// on: both "," and "." are decimal separators (the uk/ru prompts show
// "850,50"), so "1,200" is a three-digit fraction, not one thousand two
// hundred, and "1,200.50" / "1.200,50" mix two separators. Such input is
// refused with ReasonAmount instead of being recorded 1000x smaller or
// silently truncated; spaces still group thousands ("12 000,50").
func parseAmount(text string) (int64, error) {
	s := amountSpaces.Replace(strings.TrimSpace(text))
	if strings.Count(s, ",")+strings.Count(s, ".") > 1 {
		return 0, &service.ValidationError{Reason: service.ReasonAmount}
	}
	if i := strings.IndexAny(s, ",."); i >= 0 && len(s)-i-1 > 2 {
		return 0, &service.ValidationError{Reason: service.ReasonAmount}
	}
	return domain.ParseAmount(s)
}

// formatReading renders a meter value with up to three decimals and no
// trailing zeros ("1234", "1234.5", "0.125").
func formatReading(v float64) string {
	if math.IsNaN(v) || math.IsInf(v, 0) {
		return "?"
	}
	s := strconv.FormatFloat(v, 'f', 3, 64)
	if strings.Contains(s, ".") {
		s = strings.TrimRight(strings.TrimRight(s, "0"), ".")
	}
	if s == "-0" {
		s = "0"
	}
	return s
}

// formatDelta renders a consumption difference with an explicit sign.
func formatDelta(v float64) string {
	s := formatReading(v)
	if v > 0 {
		return "+" + s
	}
	return s
}

// readingNumber renders a meter value the way lang writes numbers: "12 345,6"
// in uk/ru (a no-break space between thousands), "12,345.6" in en.
func readingNumber(lang domain.Language, v float64) string {
	s := formatReading(v)
	sign := ""
	if strings.HasPrefix(s, "-") {
		sign, s = "-", s[1:]
	}
	whole, frac, _ := strings.Cut(s, ".")
	group, point := "\u00a0", ","
	if lang == domain.LangEN {
		group, point = ",", "."
	}
	var sb strings.Builder
	for i, d := range whole {
		if i > 0 && (len(whole)-i)%3 == 0 {
			sb.WriteString(group)
		}
		sb.WriteRune(d)
	}
	if frac != "" {
		sb.WriteString(point + frac)
	}
	return sign + sb.String()
}

// meterUnits names the unit of a meter's readings (core.unit.*); heating has
// none: its meters count in different units.
var meterUnits = map[domain.MeterType]string{
	domain.MeterElectricity:      "core.unit.kwh",
	domain.MeterElectricityDay:   "core.unit.kwh",
	domain.MeterElectricityNight: "core.unit.kwh",
	domain.MeterGas:              "core.unit.m3",
	domain.MeterColdWater:        "core.unit.m3",
	domain.MeterHotWater:         "core.unit.m3",
}

// readingValue is a reading of meter m with its unit ("12 345 кВт·ч").
func (b *Bot) readingValue(lang domain.Language, m domain.MeterType, v float64) string {
	s := readingNumber(lang, v)
	if unit, ok := meterUnits[m]; ok {
		s += "\u00a0" + b.t(lang, unit)
	}
	return s
}

// deltaValue is a consumption of meter m with its sign and unit
// ("+345 кВт·ч").
func (b *Bot) deltaValue(lang domain.Language, m domain.MeterType, d float64) string {
	s := b.readingValue(lang, m, d)
	if d > 0 {
		return "+" + s
	}
	return s
}

// categoryName returns the localized label of a utility category (or the
// rent label for the pseudo category "rent").
func (b *Bot) categoryName(lang domain.Language, cat string) string {
	if cat == string(domain.PaymentRent) {
		return b.t(lang, "finance.rent_label")
	}
	if !domain.UtilityCategory(cat).Valid() {
		return b.t(lang, "category."+string(domain.CategoryOther))
	}
	return b.t(lang, "category."+cat)
}

// meterName returns the localized label of a meter type.
func (b *Bot) meterName(lang domain.Language, m domain.MeterType) string {
	return b.t(lang, "meter."+string(m))
}

// sortedCategories returns the keys of a category -> amount map in menu
// order (domain.UtilityCategories first, unknown names alphabetically after).
func sortedCategories(m map[string]int64) []string {
	out := make([]string, 0, len(m))
	seen := make(map[string]bool, len(m))
	for _, cat := range domain.UtilityCategories {
		if _, ok := m[string(cat)]; ok {
			out = append(out, string(cat))
			seen[string(cat)] = true
		}
	}
	var rest []string
	for cat := range m {
		if !seen[cat] {
			rest = append(rest, cat)
		}
	}
	sort.Strings(rest)
	return append(out, rest...)
}

// appendLine appends line to the text of the message a button belonged to
// (c.in.cbText). When Telegram did not deliver that text the line stands
// alone, so the edited message is never empty.
func appendLine(base, line string) string {
	base = strings.TrimSpace(base)
	if base == "" {
		return line
	}
	return base + "\n\n" + line
}

// fromMenu reports whether the command came from a main-menu reply button
// (the router rewrites the label into a command but keeps the label text)
// rather than from a typed "/command".
func fromMenu(c *call) bool {
	return c.in.kind == inputCommand && !strings.HasPrefix(c.in.text, "/")
}

// homeCurrency returns the currency configured for the rent, which the bot
// assumes for utility bills as well (UAH before the wizard completes).
func (b *Bot) homeCurrency(ctx context.Context, c *call) domain.Currency {
	st, err := b.deps.Home.Settings(ctx, c.home.ID)
	if err != nil {
		st = nil
	}
	return homeCurrencyOf(st)
}

// splitArg splits a callback argument ("rent:amount:2026-03") on ":".
func splitArg(arg string) []string {
	return strings.Split(arg, ":")
}

// part returns parts[i] or "" when the slice is shorter.
func part(parts []string, i int) string {
	if i < len(parts) {
		return parts[i]
	}
	return ""
}

// doubtLine tells why a reading looks wrong (service.ReadingDoubt): the
// consumption since the previous reading, far beyond the meter's, and the
// reading it may have meant.
func (b *Bot) doubtLine(lang domain.Language, m domain.MeterType, d *service.ReadingDoubt) string {
	data := map[string]any{
		"Delta": b.deltaValue(lang, m, d.Delta), "Period": b.monthName(lang, d.Prev.Period),
		"Limit": b.readingValue(lang, m, math.Round(d.Limit)),
	}
	if d.Suggest > 0 {
		data["Suggest"] = b.readingValue(lang, m, d.Suggest)
		return b.t(lang, "finance.reading_doubt_suggest", data)
	}
	return b.t(lang, "finance.reading_doubt", data)
}
