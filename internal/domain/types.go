// Package domain holds the core business entities, enumerations and the
// repository / integration contracts shared by every layer of the bot.
//
// The package has no dependencies on Telegram, PostgreSQL or the inverter
// protocols: handlers, services and repositories all depend on domain, never
// the other way round.
package domain

import (
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"
)

// Language is a UI language supported by the bot.
type Language string

const (
	// LangEN is English, the default language.
	LangEN Language = "en"
	// LangUK is Ukrainian.
	LangUK Language = "uk"
	// LangRU is Russian.
	LangRU Language = "ru"
)

// Languages lists every supported language in display order.
var Languages = []Language{LangEN, LangUK, LangRU}

// DefaultLanguage is used for users that have not chosen a language yet.
const DefaultLanguage = LangEN

// Valid reports whether l is one of the supported languages.
func (l Language) Valid() bool {
	for _, x := range Languages {
		if x == l {
			return true
		}
	}
	return false
}

// ParseLanguage converts a user supplied string ("en", "UA", "ru-RU") into a
// Language. Ukrainian accepts both the ISO code "uk" and the colloquial "ua".
func ParseLanguage(s string) (Language, bool) {
	s = strings.ToLower(strings.TrimSpace(s))
	if i := strings.IndexAny(s, "-_"); i > 0 {
		s = s[:i]
	}
	switch s {
	case "en":
		return LangEN, true
	case "uk", "ua":
		return LangUK, true
	case "ru":
		return LangRU, true
	}
	return "", false
}

// Currency is an ISO 4217 currency code.
type Currency string

const (
	CurrencyUAH Currency = "UAH"
	CurrencyUSD Currency = "USD"
	CurrencyEUR Currency = "EUR"
)

// Currencies lists the currencies offered in the onboarding wizard.
var Currencies = []Currency{CurrencyUAH, CurrencyUSD, CurrencyEUR}

// Valid reports whether c is one of the offered currencies.
func (c Currency) Valid() bool {
	for _, x := range Currencies {
		if x == c {
			return true
		}
	}
	return false
}

// Period is a calendar month. It is the unit for rent payments, meter
// readings and reports. Stored in PostgreSQL as a DATE (first day of month).
type Period struct {
	Year  int
	Month time.Month
}

// PeriodOf returns the period that contains t (in t's location).
func PeriodOf(t time.Time) Period {
	return Period{Year: t.Year(), Month: t.Month()}
}

// ParsePeriod parses "YYYY-MM".
func ParsePeriod(s string) (Period, error) {
	t, err := time.Parse("2006-01", strings.TrimSpace(s))
	if err != nil {
		return Period{}, fmt.Errorf("%w: bad period %q", ErrValidation, s)
	}
	return PeriodOf(t), nil
}

// String formats the period as "YYYY-MM".
func (p Period) String() string {
	return fmt.Sprintf("%04d-%02d", p.Year, p.Month)
}

// Start returns midnight of the first day of the month in loc.
func (p Period) Start(loc *time.Location) time.Time {
	if loc == nil {
		loc = time.UTC
	}
	return time.Date(p.Year, p.Month, 1, 0, 0, 0, 0, loc)
}

// Date returns the first day of the month at midnight UTC. This is the value
// persisted in the DATE columns.
func (p Period) Date() time.Time { return p.Start(time.UTC) }

// Days returns the number of days in the month.
func (p Period) Days() int {
	return time.Date(p.Year, p.Month+1, 0, 0, 0, 0, 0, time.UTC).Day()
}

// AddMonths returns the period n months after p (n may be negative).
func (p Period) AddMonths(n int) Period {
	t := time.Date(p.Year, p.Month, 1, 0, 0, 0, 0, time.UTC).AddDate(0, n, 0)
	return PeriodOf(t)
}

// Next returns the following month.
func (p Period) Next() Period { return p.AddMonths(1) }

// Prev returns the preceding month.
func (p Period) Prev() Period { return p.AddMonths(-1) }

// Before reports whether p is strictly earlier than o.
func (p Period) Before(o Period) bool {
	return p.Year < o.Year || (p.Year == o.Year && p.Month < o.Month)
}

// Equal reports whether both periods denote the same month.
func (p Period) Equal(o Period) bool { return p == o }

// IsZero reports whether p is the zero value.
func (p Period) IsZero() bool { return p.Year == 0 && p.Month == 0 }

// ClampDay clamps a day-of-month setting (1..31) into the month, so that
// "31" means "last day of the month" for short months.
func (p Period) ClampDay(day int) int {
	if day < 1 {
		return 1
	}
	if d := p.Days(); day > d {
		return d
	}
	return day
}

// DayInLocation returns midnight of the given (clamped) day in loc.
func (p Period) DayInLocation(day int, loc *time.Location) time.Time {
	if loc == nil {
		loc = time.UTC
	}
	return time.Date(p.Year, p.Month, p.ClampDay(day), 0, 0, 0, 0, loc)
}

// Money is an amount in minor units (kopecks, cents) plus a currency.
type Money struct {
	Amount   int64
	Currency Currency
}

// String renders the amount with two decimals and the currency code (logs,
// journal details; people get Format).
func (m Money) String() string {
	return FormatAmount(m.Amount) + " " + string(m.Currency)
}

// currencySigns are the signs amounts are shown with.
var currencySigns = map[Currency]string{CurrencyUAH: "₴", CurrencyUSD: "$", CurrencyEUR: "€"}

// Sign is the sign of the currency ("₴"), its code when it has none.
func (c Currency) Sign() string {
	if s, ok := currencySigns[c]; ok {
		return s
	}
	return string(c)
}

// Format renders the amount for people in lang: the thousands grouped, no
// ",00" on a whole amount, the currency as its sign. Russian and Ukrainian
// write "12 000 ₴", "850,50 ₴", "100 $"; English "₴12,000", "₴850.50",
// "$100". A currency without a sign keeps its code after the amount.
func (m Money) Format(lang Language) string {
	minor := m.Amount
	neg := minor < 0
	if neg {
		minor = -minor
	}
	group, decimal := " ", ","
	if lang == LangEN {
		group, decimal = ",", "."
	}
	whole := strconv.FormatInt(minor/100, 10)
	var sb strings.Builder
	for i, d := range whole {
		if i > 0 && (len(whole)-i)%3 == 0 {
			sb.WriteString(group)
		}
		sb.WriteRune(d)
	}
	n := sb.String()
	if cents := minor % 100; cents != 0 {
		n += decimal + fmt.Sprintf("%02d", cents)
	}
	if neg {
		n = "-" + n
	}
	sign, ok := currencySigns[m.Currency]
	switch {
	case !ok:
		return n + " " + string(m.Currency)
	case lang == LangEN:
		if neg {
			return "-" + sign + n[1:]
		}
		return sign + n
	default:
		return n + " " + sign
	}
}

// maxAmountWhole is the largest whole (major-unit) part ParseAmount accepts:
// anything bigger cannot be scaled to minor units without overflowing int64,
// which would silently wrap into a small or negative amount.
const maxAmountWhole = (math.MaxInt64 - 99) / 100

// ParseAmount parses a human entered amount ("1200", "1 200,50", "1200.5")
// into minor units. It accepts "," or "." as the decimal separator and
// ignores spaces used as thousands separators. Amounts whose minor-unit
// value does not fit into an int64 are rejected with ErrValidation.
func ParseAmount(s string) (int64, error) {
	s = strings.TrimSpace(s)
	s = strings.ReplaceAll(s, " ", "")
	s = strings.ReplaceAll(s, " ", "")
	s = strings.ReplaceAll(s, ",", ".")
	if s == "" {
		return 0, fmt.Errorf("%w: empty amount", ErrValidation)
	}
	neg := false
	if strings.HasPrefix(s, "-") {
		neg = true
		s = s[1:]
	}
	whole, frac, _ := strings.Cut(s, ".")
	if whole == "" {
		whole = "0"
	}
	w, err := strconv.ParseInt(whole, 10, 64)
	if err != nil || w < 0 {
		return 0, fmt.Errorf("%w: bad amount %q", ErrValidation, s)
	}
	if w > maxAmountWhole {
		return 0, fmt.Errorf("%w: amount too large %q", ErrValidation, s)
	}
	var f int64
	if frac != "" {
		if len(frac) > 2 {
			frac = frac[:2]
		}
		for len(frac) < 2 {
			frac += "0"
		}
		f, err = strconv.ParseInt(frac, 10, 64)
		if err != nil {
			return 0, fmt.Errorf("%w: bad amount %q", ErrValidation, s)
		}
	}
	v := w*100 + f
	if neg {
		v = -v
	}
	return v, nil
}

// FormatAmount renders minor units as "1234.56".
func FormatAmount(minor int64) string {
	neg := minor < 0
	if neg {
		minor = -minor
	}
	s := fmt.Sprintf("%d.%02d", minor/100, minor%100)
	if neg {
		return "-" + s
	}
	return s
}

// ParseFloat parses a decimal number typed by a human ("12345,678").
func ParseFloat(s string) (float64, error) {
	s = strings.TrimSpace(strings.ReplaceAll(strings.ReplaceAll(s, " ", ""), ",", "."))
	v, err := strconv.ParseFloat(s, 64)
	if err != nil {
		return 0, fmt.Errorf("%w: bad number %q", ErrValidation, s)
	}
	return v, nil
}

// Sentinel errors shared across layers. Wrap them with fmt.Errorf("%w") and
// test with errors.Is.
var (
	// ErrNotFound is returned by repositories when a row does not exist.
	ErrNotFound = errors.New("not found")
	// ErrValidation marks user input that failed validation.
	ErrValidation = errors.New("validation error")
	// ErrNotOnboarded is returned when a feature requires a finished wizard.
	ErrNotOnboarded = errors.New("user is not onboarded")
	// ErrDeviceUnreachable is returned when an inverter does not answer.
	ErrDeviceUnreachable = errors.New("device unreachable")
	// ErrUnsupportedProtocol is returned for unknown inverter protocols.
	ErrUnsupportedProtocol = errors.New("unsupported protocol")
	// ErrFeatureDisabled is returned when an optional integration (OCR) is off.
	ErrFeatureDisabled = errors.New("feature disabled")
)
