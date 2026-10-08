package telegram

import (
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/Octanium91/home-bot-go/internal/domain"
	"github.com/Octanium91/home-bot-go/internal/fsm"
	"github.com/Octanium91/home-bot-go/internal/i18n"
	"github.com/Octanium91/home-bot-go/internal/service"
)

// finance_test.go covers the pure helpers of the finance layer (date
// parsing, number formatting, report rendering, callback argument
// splitting) and the consistency of the finance.* catalogues.

func TestParseDate(t *testing.T) {
	kyiv, _ := time.LoadLocation("Europe/Kyiv")
	cases := []struct {
		in   string
		want string // "2006-01-02" or "" for invalid
	}{
		{"05.03.2026", "2026-03-05"},
		{"5.3.2026", "2026-03-05"},
		{" 31.12.2025 ", "2025-12-31"},
		{"2026-03-05", "2026-03-05"},
		{"2026-3-5", "2026-03-05"},
		{"05/03/2026", "2026-03-05"},
		{"05-03-2026", "2026-03-05"},
		{"05.03.26", "2026-03-05"},
		{"5 Mar 2026", "2026-03-05"},
		{"Mar 5, 2026", "2026-03-05"},
		{"31.02.2026", ""},
		{"05.13.2026", ""},
		{"yesterday", ""},
		{"", ""},
		{"05.03.1999", ""}, // typo guard
		{"2026-03", ""},
	}
	for _, tc := range cases {
		got, ok := parseDate(tc.in, kyiv)
		if tc.want == "" {
			if ok {
				t.Errorf("parseDate(%q) = %v, want invalid", tc.in, got)
			}
			continue
		}
		if !ok {
			t.Errorf("parseDate(%q) invalid, want %s", tc.in, tc.want)
			continue
		}
		if got.Format(isoDate) != tc.want || got.Location() != kyiv || got.Hour() != 0 {
			t.Errorf("parseDate(%q) = %v, want %s local midnight", tc.in, got, tc.want)
		}
	}
	// A nil location falls back to UTC.
	if d, ok := parseDate("01.01.2026", nil); !ok || d.Location() != time.UTC {
		t.Errorf("parseDate with nil loc = %v %v", d, ok)
	}
	if d, ok := parseISODate("2026-03-05", kyiv); !ok || d.Day() != 5 || d.Location() != kyiv {
		t.Errorf("parseISODate = %v %v", d, ok)
	}
	if _, ok := parseISODate("", kyiv); ok {
		t.Error("parseISODate(\"\") should be invalid")
	}
}

// TestParseAmountStrict covers the ambiguity checks parseAmount adds on top
// of domain.ParseAmount: a single "," or "." is the decimal separator, so
// thousands separators and mixed separators are refused rather than
// recorded 1000x smaller, and a third decimal is refused rather than cut.
// TestReadingNumber writes meter values the way each language writes
// numbers, with the unit of the meter.
func TestReadingNumber(t *testing.T) {
	tb := newTestBot(t)
	for _, tc := range []struct {
		lang domain.Language
		v    float64
		want string
	}{
		{domain.LangEN, 12345.6, "12,345.6"},
		{domain.LangRU, 12345.6, "12\u00a0345,6"},
		{domain.LangUK, 1234567, "1\u00a0234\u00a0567"},
		{domain.LangEN, 999, "999"},
		{domain.LangEN, 0.125, "0.125"},
		{domain.LangRU, -1500, "-1\u00a0500"},
	} {
		if got := readingNumber(tc.lang, tc.v); got != tc.want {
			t.Errorf("readingNumber(%s, %v) = %q, want %q", tc.lang, tc.v, got, tc.want)
		}
	}
	if got := tb.readingValue(domain.LangRU, domain.MeterElectricity, 12345); got != "12\u00a0345\u00a0кВт·ч" {
		t.Errorf("electricity = %q", got)
	}
	if got := tb.readingValue(domain.LangUK, domain.MeterColdWater, 5.5); got != "5,5\u00a0м³" {
		t.Errorf("water = %q", got)
	}
	if got := tb.readingValue(domain.LangEN, domain.MeterHeating, 42); got != "42" {
		t.Errorf("heating has no unit: %q", got)
	}
	if got := tb.deltaValue(domain.LangEN, domain.MeterGas, 12.5); got != "+12.5\u00a0m³" {
		t.Errorf("delta = %q", got)
	}
}

func TestParseAmountCurrency(t *testing.T) {
	cases := []struct {
		in     string
		amount int64
		cur    domain.Currency
	}{
		{"850", 85000, ""},
		{"850,50", 85050, ""},
		{"100$", 10000, domain.CurrencyUSD},
		{"$ 100", 10000, domain.CurrencyUSD},
		{"100 usd", 10000, domain.CurrencyUSD},
		{"50 €", 5000, domain.CurrencyEUR},
		{"100 евро", 10000, domain.CurrencyEUR},
		{"1 200 грн", 120000, domain.CurrencyUAH},
		{"₴99", 9900, domain.CurrencyUAH},
	}
	for _, tc := range cases {
		amount, cur, err := parseAmountCurrency(tc.in)
		if err != nil || amount != tc.amount || cur != tc.cur {
			t.Errorf("parseAmountCurrency(%q) = %d %q %v, want %d %q", tc.in, amount, cur, err, tc.amount, tc.cur)
		}
	}
	for _, in := range []string{"usd", "100 zł", "$"} {
		if _, _, err := parseAmountCurrency(in); err == nil {
			t.Errorf("parseAmountCurrency(%q) accepted", in)
		}
	}
}

func TestParseDay(t *testing.T) {
	tb := newTestBot(t) // today: 2026-03-10
	u := &domain.User{Language: domain.LangEN, Timezone: "Europe/Kyiv"}
	c := tb.newCall(u, u, input{})
	cases := map[string]string{
		"5.3":        "2026-03-05",
		"05.03":      "2026-03-05",
		"28/2":       "2026-02-28",
		"25.12":      "2025-12-25", // ahead of today: last year's
		"05.03.2026": "2026-03-05",
		"2026-01-31": "2026-01-31",
		"31.2":       "",
		"5":          "",
		"hello":      "",
	}
	for in, want := range cases {
		d, ok := tb.parseDay(c, in)
		got := ""
		if ok {
			got = d.Format(time.DateOnly)
		}
		if got != want {
			t.Errorf("parseDay(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestParseAmountStrict(t *testing.T) {
	accepted := map[string]int64{
		"850":       85000,
		"850.5":     85050,
		"850,50":    85050,
		"12 000,50": 1200050,
		"1 200.50":  120050,
		"11 500":    1150000,
		"12.":       1200,
		"0,5":       50,
	}
	for in, want := range accepted {
		got, err := parseAmount(in)
		if err != nil || got != want {
			t.Errorf("parseAmount(%q) = %d, %v; want %d", in, got, err, want)
		}
	}
	for _, in := range []string{"1,200", "11,500", "1,200.50", "1.200,50", "12,345.67", "850.505", "1.2.3", "1,2,3"} {
		got, err := parseAmount(in)
		if err == nil {
			t.Errorf("parseAmount(%q) = %d, want an error", in, got)
			continue
		}
		if service.ValidationReason(err) != service.ReasonAmount {
			t.Errorf("parseAmount(%q) error = %v, want reason %q", in, err, service.ReasonAmount)
		}
	}
	// Non-numeric input keeps the generic parser error ("valid number").
	if _, err := parseAmount("abc"); err == nil || !errors.Is(err, domain.ErrValidation) || service.ValidationReason(err) != "" {
		t.Errorf("parseAmount(abc) = %v", err)
	}
}

func TestFormatReading(t *testing.T) {
	cases := map[float64]string{
		1234: "1234", 1234.5: "1234.5", 0.125: "0.125", 0: "0", 1234.5678: "1234.568", -3.10: "-3.1",
	}
	for v, want := range cases {
		if got := formatReading(v); got != want {
			t.Errorf("formatReading(%v) = %q, want %q", v, got, want)
		}
	}
	if got := formatDelta(120.5); got != "+120.5" {
		t.Errorf("formatDelta(120.5) = %q", got)
	}
	if got := formatDelta(-3); got != "-3" {
		t.Errorf("formatDelta(-3) = %q", got)
	}
	if got := formatDelta(0); got != "0" {
		t.Errorf("formatDelta(0) = %q", got)
	}
	if !validReading(0) || validReading(-1) {
		t.Error("validReading bounds")
	}
}

func TestMoneyAndCategories(t *testing.T) {
	if got := money(domain.LangEN, 123456, domain.CurrencyUAH); got != "₴1,234.56" {
		t.Errorf("money = %q", got)
	}
	got := sortedCategories(map[string]int64{"zzz": 1, "gas": 2, "aaa": 3, "electricity": 4})
	want := []string{"electricity", "gas", "aaa", "zzz"}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Errorf("sortedCategories = %v, want %v", got, want)
	}
	if got := appendLine("", "x"); got != "x" {
		t.Errorf("appendLine empty = %q", got)
	}
	if got := appendLine("a \n", "b"); got != "a\n\nb" {
		t.Errorf("appendLine = %q", got)
	}
}

func TestCallbackArgHelpers(t *testing.T) {
	parts := splitArg("rent:amount:2026-03")
	if len(parts) != 3 || part(parts, 0) != "rent" || part(parts, 1) != "amount" || part(parts, 2) != "2026-03" || part(parts, 3) != "" {
		t.Errorf("splitArg/part = %v", parts)
	}
	if p, err := domain.ParsePeriod(part(parts, 2)); err != nil || p != (domain.Period{Year: 2026, Month: time.March}) {
		t.Errorf("period from arg = %v %v", p, err)
	}
	// The registry routes every finance prefix and keeps the shared ones.
	tb := newTestBot(t)
	for _, p := range []string{cbPay, cbMtr, cbPhoto, domain.CBRentPaid, domain.CBMeterSubmit, cbReport} {
		if _, _, ok := tb.callbacks.lookup(p + "x"); !ok {
			t.Errorf("prefix %q not registered", p)
		}
	}
	e, arg, _ := tb.callbacks.lookup(cbPay + "rent:amount:2026-03")
	if e.prefix != cbPay || arg != "rent:amount:2026-03" || e.public {
		t.Errorf("pay lookup = %q %q public=%v", e.prefix, arg, e.public)
	}
	for _, st := range []string{"bill_category", "bill_amount", "bill_date", "bill_note", "bill_rent_amount", "meter_input_pick", "meter_input_value", "photo_value"} {
		if !tb.fsm.Registered(fsm.State(st)) {
			t.Errorf("state %q not registered", st)
		}
	}
}

func TestPeriodAndDateFormatting(t *testing.T) {
	tb := newTestBot(t)
	p := domain.Period{Year: 2026, Month: time.March}
	if got := tb.periodName(domain.LangEN, p); got != "March 2026" {
		t.Errorf("periodName en = %q", got)
	}
	if got := tb.periodName(domain.LangUK, p); got != "березень 2026" {
		t.Errorf("periodName uk = %q", got)
	}
	d := time.Date(2026, 3, 5, 0, 0, 0, 0, time.UTC)
	if got := tb.formatDate(domain.LangEN, d); got != "Mar 5, 2026" {
		t.Errorf("formatDate en = %q", got)
	}
	if got := tb.formatDate(domain.LangRU, d); got != "05.03.2026" {
		t.Errorf("formatDate ru = %q", got)
	}
	if got := tb.categoryName(domain.LangEN, "rent"); got != "Rent" {
		t.Errorf("categoryName rent = %q", got)
	}
	if got := tb.categoryName(domain.LangEN, "bogus"); got != "📦 Other" {
		t.Errorf("categoryName bogus = %q", got)
	}
	if got := tb.meterName(domain.LangEN, domain.MeterColdWater); got != "Cold water" {
		t.Errorf("meterName = %q", got)
	}
	// Dates in lists: the year only when it is not this one (the clock is
	// in 2026).
	for _, tc := range []struct {
		lang domain.Language
		d    time.Time
		want string
	}{
		{domain.LangRU, d, "5 мар"},
		{domain.LangUK, time.Date(2026, 10, 5, 0, 0, 0, 0, time.UTC), "5 жов"},
		{domain.LangEN, d, "Mar 5"},
		{domain.LangRU, time.Date(2025, 12, 31, 0, 0, 0, 0, time.UTC), "31 дек 2025"},
		{domain.LangEN, time.Date(2025, 12, 31, 0, 0, 0, 0, time.UTC), "Dec 31, 2025"},
	} {
		if got := tb.shortDate(tc.lang, tc.d); got != tc.want {
			t.Errorf("shortDate %s %s = %q, want %q", tc.lang, tc.d.Format(time.DateOnly), got, tc.want)
		}
	}
	if got := upperFirst("сентябрь 2026"); got != "Сентябрь 2026" {
		t.Errorf("upperFirst = %q", got)
	}
	if got := tb.monthName(domain.LangRU, domain.Period{Year: 2025, Month: time.December}); got != "декабрь 2025" {
		t.Errorf("monthName of another year = %q", got)
	}
}

func TestFormatRangeReport(t *testing.T) {
	tb := newTestBot(t)
	rep := &service.RangeReport{
		From: domain.Period{Year: 2026, Month: time.January},
		To:   domain.Period{Year: 2026, Month: time.March},
		Months: []domain.MonthTotals{
			{Period: domain.Period{Year: 2026, Month: time.January}, Total: 0, ByCategory: map[string]int64{}},
			{Period: domain.Period{Year: 2026, Month: time.February}, Rent: 1200000, Utilities: 30000, Total: 1230000, ByCategory: map[string]int64{"gas": 30000}},
			{Period: domain.Period{Year: 2026, Month: time.March}, Rent: 1200000, Utilities: 50000, Total: 1250000, ByCategory: map[string]int64{"electricity": 50000}},
		},
		Total: 2480000, Rent: 2400000, Utilities: 80000, Average: 615000,
		ByCategory: map[string]int64{"gas": 30000, "electricity": 50000},
		Currency:   domain.CurrencyUAH,
	}
	got := tb.formatRangeReport(domain.LangEN, rep)
	want := "📊 The last 3 months\n\n" +
		"January: ₴0\nFebruary: ₴12,300\nMarch (in progress): ₴12,500\n\n" +
		"💰 Total: ₴24,800\n📈 On average: ₴6,150 a month (the current one aside)\n\n" +
		"Of which:\n🏠 Rent: ₴24,000\n⚡ Electricity: ₴500\n🔥 Gas: ₴300"
	if got != want {
		t.Errorf("range report:\n%s\nwant:\n%s", got, want)
	}
	uk := tb.formatRangeReport(domain.LangUK, rep)
	for _, w := range []string{"📊 Останні 3 місяці", "Березень (місяць триває) — 12\u00a0500\u00a0₴", "З них:", "🔥 Газ — 300\u00a0₴"} {
		if !strings.Contains(uk, w) {
			t.Errorf("uk range report lacks %q:\n%s", w, uk)
		}
	}
	// Every month opens from the range, then the ranges again.
	data := sentMessage{markup: tb.rangeKeyboard(domain.LangEN, rep)}.inlineData()
	if strings.Join(data, " ") != "report:m:2026-01 report:m:2026-02 report:m:2026-03 report:3 report:6 report:12" {
		t.Errorf("range keyboard = %v", data)
	}
}

func TestFormatMonthReport(t *testing.T) {
	tb := newTestBot(t)
	kyiv, _ := time.LoadLocation("Europe/Kyiv")
	p := domain.Period{Year: 2026, Month: time.March}
	rep := &service.MonthReport{
		Totals: domain.MonthTotals{Period: p, Rent: 1200050, Utilities: 50000, Total: 1250050,
			ByCategory: map[string]int64{"electricity": 50000}, Currency: domain.CurrencyUAH},
		Payments: []*domain.Payment{
			{Kind: domain.PaymentRent, Category: "rent", Amount: 1200050, Currency: domain.CurrencyUAH, Period: p,
				PaidAt: time.Date(2026, 3, 5, 10, 0, 0, 0, time.UTC), CreatedBy: 2},
			{Kind: domain.PaymentUtility, Category: "electricity", Amount: 50000, Currency: domain.CurrencyUAH, Period: p,
				PaidAt: time.Date(2026, 3, 7, 10, 0, 0, 0, time.UTC), Note: "invoice 42", CreatedBy: 1},
		},
		TracksRent: true,
	}
	got := tb.formatMonthReport(domain.LangEN, rep, kyiv, nil, monthExtras{})
	want := "📊 March 2026\n🏠 Rent: ₴12,000.50 · Mar 5\n🧾 Utilities: ₴500\n   ⚡ Electricity: ₴500 · Mar 7 — invoice 42\n💰 Total: ₴12,500.50"
	if got != want {
		t.Errorf("month report:\n%s\nwant:\n%s", got, want)
	}
	// A home of several people names who recorded what; the running month
	// is marked.
	got = tb.formatMonthReport(domain.LangRU, rep, kyiv, map[int64]string{1: "Ольга", 2: "Иван"}, monthExtras{running: true})
	want = "📊 Март 2026 (месяц идёт)\n🏠 Аренда — 12\u00a0000,50\u00a0₴ · 5 мар · 👤 Иван\n🧾 Коммуналка — 500\u00a0₴\n" +
		"   ⚡ Свет — 500\u00a0₴ · 7 мар — invoice 42 · 👤 Ольга\n💰 Всего: 12\u00a0500,50\u00a0₴"
	if got != want {
		t.Errorf("ru month report:\n%s\nwant:\n%s", got, want)
	}

	// The running month without the rent and bills: what is due, and where
	// the bills paid now go.
	empty := &service.MonthReport{
		Totals:     domain.MonthTotals{Period: p, ByCategory: map[string]int64{}, Currency: domain.CurrencyUAH},
		TracksRent: true,
	}
	got = tb.formatMonthReport(domain.LangEN, empty, nil, nil, monthExtras{
		running: true, rent: domain.Money{Amount: 1200000, Currency: domain.CurrencyUAH}, due: time.Date(2026, 3, 15, 0, 0, 0, 0, time.UTC),
	})
	want = "📊 March 2026 (in progress)\n🏠 Rent: not paid yet, ₴12,000 due Mar 15\nNothing recorded for this month.\n\n" +
		"🧾 The bills for March are usually paid next month: what you pay now goes to the February report."
	if got != want {
		t.Errorf("running month:\n%s\nwant:\n%s", got, want)
	}
	// A past month without the rent says it is not recorded; a home that
	// is not rented says nothing of the rent.
	if got := tb.formatMonthReport(domain.LangEN, empty, nil, nil, monthExtras{}); got != "📊 March 2026\n🏠 Rent: not recorded\nNothing recorded for this month." {
		t.Errorf("past month without the rent:\n%s", got)
	}
	empty.TracksRent = false
	if got := tb.formatMonthReport(domain.LangEN, empty, nil, nil, monthExtras{}); got != "📊 March 2026\nNothing recorded for this month." {
		t.Errorf("empty month of a home not rented:\n%s", got)
	}
}

func TestRentStatusText(t *testing.T) {
	tb := newTestBot(t)
	u := &domain.User{Language: domain.LangEN}
	c := tb.newCall(u, u, input{})
	p := domain.Period{Year: 2026, Month: time.March}
	due := time.Date(2026, 3, 5, 0, 0, 0, 0, time.UTC)
	amount := domain.Money{Amount: 1200000, Currency: domain.CurrencyUAH}
	cases := []struct {
		st   service.Status
		want string
	}{
		{service.Status{Period: p, DueDate: due, Paid: true, Amount: amount}, "✅ Paid."},
		{service.Status{Period: p, DueDate: due, DaysOverdue: 1, Amount: amount}, "❗ Was due Mar 5: 1 day overdue."},
		{service.Status{Period: p, DueDate: due, DaysOverdue: 5, Amount: amount}, "❗ Was due Mar 5: 5 days overdue."},
		{service.Status{Period: p, DueDate: due, DaysUntilDue: 1, Amount: amount}, "⏳ Due Mar 5, in 1 day."},
		{service.Status{Period: p, DueDate: due, DaysUntilDue: 26, Amount: amount}, "⏳ Due Mar 5, in 26 days."},
		{service.Status{Period: p, DueDate: due, Amount: amount}, "📅 Due today."},
	}
	for _, tc := range cases {
		st := tc.st
		got := tb.rentStatusText(c, &st)
		if got != "🏠 Rent for March 2026: ₴12,000\n"+tc.want {
			t.Errorf("status %+v rendered %q, want %q", tc.st, got, tc.want)
		}
		kb := tb.rentStatusKeyboard(domain.LangEN, &st)
		data := sentMessage{markup: kb}.inlineData()
		hasPaid := false
		for _, d := range data {
			if d == cbPay+"rent:paid:2026-03" {
				hasPaid = true
			}
		}
		if hasPaid == st.Paid {
			t.Errorf("paid=%v keyboard = %v", st.Paid, data)
		}
		if !st.Paid && kb.InlineKeyboard[0][0].Text != "✅ Paid ₴12,000" {
			t.Errorf("paid button = %q", kb.InlineKeyboard[0][0].Text)
		}
	}
}

// --- catalogues ----------------------------------------------------------------

// TestFinanceCataloguesConsistent checks that finance.en/uk/ru.json carry the
// same ids and that every id is prefixed with "finance.".
func TestFinanceCataloguesConsistent(t *testing.T) {
	en := loadKeys(t, "finance.en.json")
	if len(en) == 0 {
		t.Fatal("finance.en.json has no keys")
	}
	for k := range en {
		if !strings.HasPrefix(k, "finance.") {
			t.Errorf("key %q is not prefixed with finance.", k)
		}
	}
	for _, other := range []string{"finance.uk.json", "finance.ru.json"} {
		keys := loadKeys(t, other)
		for k := range en {
			if _, ok := keys[k]; !ok {
				t.Errorf("%s: missing %q", other, k)
			}
		}
		for k := range keys {
			if _, ok := en[k]; !ok {
				t.Errorf("%s: extra key %q not in finance.en.json", other, k)
			}
		}
	}
}

// TestFinanceReferencedKeysExist greps the Go sources for "finance.*"
// literals and checks that every one is defined in finance.en.json and
// translated in every language.
func TestFinanceReferencedKeysExist(t *testing.T) {
	tr, err := i18n.New()
	if err != nil {
		t.Fatalf("i18n.New: %v", err)
	}
	en := loadKeys(t, "finance.en.json")
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	re := regexp.MustCompile(`"(finance\.[a-z0-9_.]+)"`)
	refs := map[string]struct{}{}
	// Ids composed at run time ("finance.photo_fail." + reason) count as
	// used through their prefix.
	var families []string
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		src, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		for _, m := range re.FindAllStringSubmatch(string(src), -1) {
			if strings.HasSuffix(m[1], ".") {
				families = append(families, m[1])
				continue
			}
			refs[m[1]] = struct{}{}
		}
	}
	if len(refs) < 40 {
		t.Fatalf("suspiciously few finance references found: %d", len(refs))
	}
	keys := make([]string, 0, len(refs))
	for k := range refs {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		if _, ok := en[k]; !ok {
			t.Errorf("referenced key %q is not in finance.en.json", k)
		}
		for _, lang := range domain.Languages {
			if !tr.Has(lang, k) {
				t.Errorf("%s: referenced key %q is not defined", lang, k)
			}
		}
	}
	// Every catalogue key is used somewhere (no dead translations).
	for k := range en {
		if _, ok := refs[k]; ok || slices.ContainsFunc(families, func(f string) bool { return strings.HasPrefix(k, f) }) {
			continue
		}
		t.Errorf("catalogue key %q is not referenced from Go", k)
	}
}

// TestFinanceTemplatesRender makes sure the templated messages accept the
// data the handlers pass.
func TestFinanceTemplatesRender(t *testing.T) {
	tr, err := i18n.New()
	if err != nil {
		t.Fatal(err)
	}
	cases := map[string]map[string]any{
		"finance.btn_keep":                  {"Value": "v"},
		"finance.rent_status":               {"Period": "p", "Amount": "a", "DueDate": "d", "State": "s"},
		"finance.rent_amount_prompt":        {"Period": "p", "Rent": "r"},
		"finance.rent_recorded":             {"Period": "p", "Amount": "a"},
		"finance.rent_paid_already":         {"Period": "p"},
		"finance.bill_category_set":         {"Category": "c"},
		"finance.bill_amount_prompt":        {"Category": "c", "Currency": "UAH", "Period": "p"},
		"finance.btn_bill_currency":         {"Currency": "USD"},
		"finance.bill_amount_set":           {"Amount": "a"},
		"finance.bill_date_prompt":          {"Amount": "a"},
		"finance.bill_date_set":             {"Date": "d"},
		"finance.bill_saved_note":           {"Note": "n"},
		"finance.meters_title":              {"Period": "p"},
		"finance.meters_line_done":          {"Meter": "m", "Value": "v"},
		"finance.meters_line_missing":       {"Meter": "m"},
		"finance.meter_value_prompt":        {"Meter": "m", "Period": "p"},
		"finance.meter_prev":                {"Value": "v", "Period": "p"},
		"finance.meter_prefill":             {"Value": "v"},
		"finance.meter_recorded":            {"Meter": "m", "Value": "v", "Period": "p"},
		"finance.meter_consumption":         {"Delta": "+1"},
		"finance.meter_lower_warning":       {"Prev": "v"},
		"finance.meters_summary":            {"Period": "p"},
		"finance.meters_summary_line":       {"Meter": "m", "Value": "v"},
		"finance.meters_submitted":          {"Period": "p"},
		"finance.meters_none_yet":           {"Period": "p"},
		"finance.report_month_title":        {"Period": "p"},
		"finance.report_rent":               {"Amount": "a"},
		"finance.report_category":           {"Category": "c", "Amount": "a"},
		"finance.report_total":              {"Amount": "a"},
		"finance.report_payment_line":       {"Date": "d", "Category": "c", "Amount": "a"},
		"finance.report_month_line":         {"Period": "p", "Amount": "a"},
		"finance.report_average":            {"Amount": "a"},
		"finance.report_other":              {"Currency": "UAH", "Amount": "a"},
		"finance.btn_pay_rent_for":          {"Month": "m"},
		"finance.btn_rent_paid":             {"Amount": "a"},
		"finance.rent_told":                 {"Period": "p", "Amount": "a", "Name": "n"},
		"finance.rent_later_until":          {"Date": "d"},
		"finance.btn_bill_month":            {"Month": "m"},
		"finance.bill_duplicate":            {"Period": "p", "Line": "l"},
		"finance.bill_card":                 {"Category": "c", "Amount": "a", "Period": "p", "Date": "d"},
		"finance.rent_card":                 {"Period": "p", "Amount": "a", "Date": "d"},
		"finance.bill_card_hint":            {"Date": "d", "Period": "p"},
		"finance.btn_card_month":            {"Month": "m"},
		"finance.undone":                    {"Line": "l"},
		"finance.fix_month_toast":           {"Month": "m"},
		"finance.btn_report_m":              {"Month": "m"},
		"finance.btn_report_range":          {"Count": 3},
		"finance.btn_report_prev_month":     {"Month": "m"},
		"finance.btn_report_next_month":     {"Month": "m"},
		"finance.report_month_running":      {"Period": "p"},
		"finance.report_rent_line":          {"Amount": "a", "Date": "d"},
		"finance.report_rent_unpaid":        {"Amount": "a", "DueDate": "d"},
		"finance.report_bills":              {"Amount": "a"},
		"finance.report_bill_line":          {"Category": "c", "Amount": "a", "Date": "d"},
		"finance.report_bills_later":        {"Period": "p", "Prev": "q"},
		"finance.report_month_line_running": {"Period": "p", "Amount": "a"},
		"finance.delete_pick":               {"Period": "p"},
		"finance.delete_confirm":            {"Line": "l"},
		"finance.ocr_receipt":               {"Amount": "a", "Category": "c", "Date": "d", "Period": "p"},
		"finance.ocr_currency_mismatch":     {"Recognised": "UAH", "Home": "USD"},
		"finance.ocr_receipt_items":         {"Items": "i", "Total": "t", "Period": "p", "Date": "d"},
		"finance.ocr_item_line":             {"Item": "i", "Amount": "a"},
		"finance.ocr_items_mismatch":        {"Sum": "s", "Total": "t"},
		"finance.bills_saved_items":         {"Period": "p", "Total": "t", "Date": "d", "Items": "i"},
		"finance.btn_period":                {"Month": "m"},
		"finance.btn_photo_period":          {"Month": "m"},
		"finance.btn_for_month":             {"Month": "m"},
		"finance.btn_receipt_currency":      {"Currency": "UAH"},
		"finance.meter_current":             {"Value": "v"},
		"finance.meter_lower_confirm":       {"Value": "v", "Prev": "p"},
		"finance.meters_deadline":           {"Date": "d"},
		"finance.meters_partial":            {"Done": 1, "Total": 2},
		"finance.photo_rereading":           {"Reader": "r"},
		"finance.photo_done":                {"Period": "p"},
		"finance.photo_review":              {"Meter": "m", "Value": "v", "Period": "p"},
		"finance.photo_review_nometer":      {"Value": "v", "Period": "p"},
		"finance.photo_prev":                {"Value": "v", "Period": "p", "Delta": "+1"},
		"finance.photo_existing":            {"Value": "v", "Period": "p"},
		"finance.photo_manual":              {"Period": "p"},
		"finance.photo_enter":               {"Meter": "m", "Period": "p"},
		"finance.photo_fail_line":           {"Reader": "r", "Reason": "x"},
		"finance.photo_missing":             {"Period": "p", "Meters": "m"},
	}
	for id, data := range cases {
		for _, lang := range domain.Languages {
			out := tr.T(lang, id, data)
			if out == id || strings.Contains(out, "<no value>") || strings.Contains(out, "{{") {
				t.Errorf("%s %s rendered %q", lang, id, out)
			}
		}
	}
	plurals := map[string]map[string]any{
		"finance.rent_state_due_in":  {"DueDate": "d"},
		"finance.rent_state_overdue": {"DueDate": "d"},
		"finance.report_range_title": nil,
	}
	for id, data := range plurals {
		for _, lang := range domain.Languages {
			for _, n := range []int{1, 2, 5, 21} {
				out := tr.N(lang, id, n, data)
				if out == id || strings.Contains(out, "<no value>") || strings.Contains(out, "{{") {
					t.Errorf("%s %s(%d) rendered %q", lang, id, n, out)
				}
			}
		}
	}
	// Ukrainian plural forms are real declensions, not copies of one form.
	if tr.N(domain.LangUK, "finance.report_range_title", 3) != "📊 Останні 3 місяці" || tr.N(domain.LangUK, "finance.report_range_title", 12) != "📊 Останні 12 місяців" {
		t.Errorf("uk plurals: %q / %q", tr.N(domain.LangUK, "finance.report_range_title", 3), tr.N(domain.LangUK, "finance.report_range_title", 12))
	}
}

// TestReportsRenderOtherCurrencies: sums recorded in a currency other than
// the report currency are listed separately below the totals and never
// added to them, in both report layouts; single-currency reports are
// unchanged.
func TestReportsRenderOtherCurrencies(t *testing.T) {
	tb := newTestBot(t)
	jan, feb, mar := domain.Period{Year: 2026, Month: 1}, domain.Period{Year: 2026, Month: 2}, domain.Period{Year: 2026, Month: 3}
	on := func(day int) time.Time { return time.Date(2026, 3, day, 10, 0, 0, 0, time.UTC) }
	month := &service.MonthReport{
		Totals: domain.MonthTotals{Period: mar, Rent: 50000, Utilities: 1500, Total: 51500, Currency: domain.CurrencyUSD,
			ByCategory: map[string]int64{"internet": 1500}},
		Other: []service.CurrencyTotals{{Currency: domain.CurrencyUAH, Utilities: 150050, Total: 150050,
			ByCategory: map[string]int64{"electricity": 120050, "water": 30000}}},
		Payments: []*domain.Payment{
			{Kind: domain.PaymentRent, Category: "rent", Amount: 50000, Currency: domain.CurrencyUSD, Period: mar, PaidAt: on(1)},
			{Kind: domain.PaymentUtility, Category: "internet", Amount: 1500, Currency: domain.CurrencyUSD, Period: mar, PaidAt: on(2)},
			{Kind: domain.PaymentUtility, Category: "electricity", Amount: 120050, Currency: domain.CurrencyUAH, Period: mar, PaidAt: on(3)},
			{Kind: domain.PaymentUtility, Category: "water", Amount: 30000, Currency: domain.CurrencyUAH, Period: mar, PaidAt: on(4)},
		},
	}
	// Each payment in its own currency; the sums in the report currency,
	// then the other currency apart.
	text := tb.formatMonthReport(domain.LangEN, month, nil, nil, monthExtras{})
	want := "📊 March 2026\n🏠 Rent: $500 · Mar 1\n🧾 Utilities: $15\n   🌐 Internet: $15 · Mar 2\n" +
		"   ⚡ Electricity: ₴1,200.50 · Mar 3\n   💧 Water: ₴300 · Mar 4\n💰 Total: $515\n💱 Apart, in UAH: ₴1,500.50"
	if text != want {
		t.Errorf("month report:\n%s\nwant:\n%s", text, want)
	}

	rng := &service.RangeReport{
		From: jan, To: mar, Currency: domain.CurrencyUSD,
		Months: []domain.MonthTotals{
			{Period: jan, Currency: domain.CurrencyUSD},
			{Period: feb, Currency: domain.CurrencyUSD},
			{Period: mar, Rent: 50000, Total: 50000, Currency: domain.CurrencyUSD},
		},
		Total: 50000, Rent: 50000, ByCategory: map[string]int64{},
		Other: []service.CurrencyTotals{
			{Currency: domain.CurrencyEUR, Utilities: 999, Total: 999, ByCategory: map[string]int64{"other": 999}},
			{Currency: domain.CurrencyUAH, Rent: 6_000_000, Utilities: 70000, Total: 6_070_000, ByCategory: map[string]int64{"gas": 70000}},
		},
	}
	text = tb.formatRangeReport(domain.LangUK, rng)
	if !strings.HasSuffix(text, "💰 Усього: 500\u00a0$\n📈 У середньому: 0\u00a0$ на місяць (без поточного)\n\nЗ них:\n🏠 Оренда — 500\u00a0$\n\n"+
		"💱 Окремо, у EUR: 9,99\u00a0€\n💱 Окремо, у UAH: 60\u00a0700\u00a0₴") {
		t.Errorf("range report:\n%s", text)
	}

	month.Other = nil
	if text := tb.formatMonthReport(domain.LangEN, month, nil, nil, monthExtras{}); strings.Contains(text, "Apart") {
		t.Errorf("single-currency month report must not mention other currencies:\n%s", text)
	}
	rng.Other = nil
	if text := tb.formatRangeReport(domain.LangUK, rng); strings.Contains(text, "Окремо") {
		t.Errorf("single-currency range report must not mention other currencies:\n%s", text)
	}
}
