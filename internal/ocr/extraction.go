package ocr

import (
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/Octanium91/home-bot-go/internal/domain"
)

// Values of Extraction.Kind.
const (
	// KindReceipt means the photo shows a bill / receipt / invoice.
	KindReceipt = "receipt"
	// KindMeter means the photo shows a utility meter display.
	KindMeter = "meter"
	// KindUnknown means the model could not classify the photo.
	KindUnknown = "unknown"
)

// Extraction is the structured result of reading one photo.
//
// String fields are already normalised (lower-case enum values, ISO date,
// upper-case currency) but NOT validated against the domain enums: use the
// typed helpers (UtilityCategory, Meter, CurrencyCode, ParsedDate,
// AmountMinor) which report whether the value is usable. Nil pointers mean
// "not present on the photo".
type Extraction struct {
	// Kind is KindReceipt, KindMeter or KindUnknown.
	Kind string
	// Amount is the receipt total in major units (123.45); nil when absent.
	Amount *float64
	// Currency is an upper-case code ("UAH"); "" when absent.
	Currency string
	// Date is "YYYY-MM-DD"; "" when absent or unparsable.
	Date string
	// Period is the month the bill is for, "YYYY-MM"; "" when not printed.
	Period string
	// Items are the services of a bill (or of a message) that lists several
	// with their own amounts; empty otherwise.
	Items []Item
	// Category is a utility category name ("electricity"); "" when absent.
	Category string
	// Reading is the meter value; nil when absent.
	Reading *float64
	// MeterType is a meter type name ("water_cold"); "" when absent.
	MeterType string
	// Confidence is the model's self-reported confidence in 0..1.
	Confidence float64
	// Text is a short transcription of the photo (may be empty).
	Text string

	// Model is the model that produced the answer.
	Model string
	// Elapsed is the wall-clock time of the request.
	Elapsed time.Duration
	// PromptTokens and OutputTokens are what the request cost, as the
	// model reported it (0 when it did not).
	PromptTokens, OutputTokens int
}

// Item is one service of a bill that lists several (electricity, water,
// garbage, building maintenance, ...).
type Item struct {
	// Name is the service as printed ("Водопостачання").
	Name string
	// Category is a utility category name, "other" when it fits none.
	Category string
	// Amount is in major units (always positive).
	Amount float64
}

// MinorItem is an Item ready to be stored: a domain category and minor units.
type MinorItem struct {
	Name     string
	Category domain.UtilityCategory
	Amount   int64
}

// MinorItems returns the items with their amounts in minor units.
func (e *Extraction) MinorItems() []MinorItem {
	if e == nil {
		return nil
	}
	out := make([]MinorItem, 0, len(e.Items))
	for _, it := range e.Items {
		amount, ok := minorUnits(it.Amount)
		if !ok || amount <= 0 {
			continue
		}
		cat := domain.UtilityCategory(it.Category)
		if !cat.Valid() || cat == domain.CategoryUtilities {
			cat = domain.CategoryOther
		}
		out = append(out, MinorItem{Name: it.Name, Category: cat, Amount: amount})
	}
	return out
}

// TotalMinor is the amount to pay in minor units: the printed total, else
// the sum of the items.
func (e *Extraction) TotalMinor() (int64, bool) {
	if amount, ok := e.AmountMinor(); ok && amount > 0 {
		return amount, true
	}
	var sum int64
	for _, it := range e.MinorItems() {
		sum += it.Amount
	}
	return sum, sum > 0
}

// Usable reports whether the extraction holds something to save: a meter
// reading, or a receipt amount (its total or its items) unless meterOnly
// (the photo is known to show a meter, so whatever the model calls it, only
// the reading counts).
func (e *Extraction) Usable(meterOnly bool) bool {
	if _, ok := e.ReadingValue(); ok && (meterOnly || e.IsMeter()) {
		return true
	}
	if meterOnly {
		return false
	}
	_, ok := e.TotalMinor()
	return e.IsReceipt() && ok
}

// IsReceipt reports whether the photo was classified as a bill / receipt.
func (e *Extraction) IsReceipt() bool { return e != nil && e.Kind == KindReceipt }

// IsMeter reports whether the photo was classified as a meter display.
func (e *Extraction) IsMeter() bool { return e != nil && e.Kind == KindMeter }

// AmountMinor converts Amount to minor units (kopecks / cents) as stored in
// the payments table. It reports false when the amount is absent, negative,
// not finite or too large for int64.
func (e *Extraction) AmountMinor() (int64, bool) {
	if e == nil || e.Amount == nil {
		return 0, false
	}
	return minorUnits(*e.Amount)
}

// minorUnits converts an amount in major units to minor units; false for a
// negative, non-finite or absurdly large value.
func minorUnits(v float64) (int64, bool) {
	if math.IsNaN(v) || math.IsInf(v, 0) || v < 0 {
		return 0, false
	}
	minor := math.Round(v * 100)
	// Guard the float -> int64 conversion; anything near the limit is garbage.
	if minor >= math.MaxInt64/2 {
		return 0, false
	}
	return int64(minor), true
}

// ReadingValue returns the meter reading and whether one is present, finite
// and positive (a 0 is what a model writes when it could not read the
// digits, and the next reader gets the photo then).
func (e *Extraction) ReadingValue() (float64, bool) {
	if e == nil || e.Reading == nil {
		return 0, false
	}
	v := *e.Reading
	if math.IsNaN(v) || math.IsInf(v, 0) || v <= 0 {
		return 0, false
	}
	return v, true
}

// UtilityCategory returns Category as a domain enum and whether it is valid.
func (e *Extraction) UtilityCategory() (domain.UtilityCategory, bool) {
	if e == nil {
		return "", false
	}
	c := domain.UtilityCategory(e.Category)
	return c, c.Valid()
}

// Meter returns MeterType as a domain enum and whether it is valid.
func (e *Extraction) Meter() (domain.MeterType, bool) {
	if e == nil {
		return "", false
	}
	m := domain.MeterType(e.MeterType)
	return m, m.Valid()
}

// CurrencyCode returns Currency as a domain enum and whether it is one of the
// supported currencies.
func (e *Extraction) CurrencyCode() (domain.Currency, bool) {
	if e == nil {
		return "", false
	}
	c := domain.Currency(e.Currency)
	return c, c.Valid()
}

// ParsedDate returns Date as midnight UTC and whether a date is present.
func (e *Extraction) ParsedDate() (time.Time, bool) {
	if e == nil || e.Date == "" {
		return time.Time{}, false
	}
	t, err := time.Parse("2006-01-02", e.Date)
	if err != nil {
		return time.Time{}, false
	}
	return t, true
}

// ParsedPeriod returns Period as a domain.Period and whether one is present.
func (e *Extraction) ParsedPeriod() (domain.Period, bool) {
	if e == nil || e.Period == "" {
		return domain.Period{}, false
	}
	p, err := domain.ParsePeriod(e.Period)
	if err != nil {
		return domain.Period{}, false
	}
	return p, true
}

// String renders a compact one-line summary for logs (not for users).
func (e *Extraction) String() string {
	if e == nil {
		return "<nil>"
	}
	var b strings.Builder
	b.WriteString(e.Kind)
	if e.Amount != nil {
		fmt.Fprintf(&b, " amount=%.2f", *e.Amount)
	}
	if e.Currency != "" {
		b.WriteString(" " + e.Currency)
	}
	if e.Date != "" {
		b.WriteString(" date=" + e.Date)
	}
	if e.Period != "" {
		b.WriteString(" period=" + e.Period)
	}
	if len(e.Items) > 0 {
		fmt.Fprintf(&b, " items=%d", len(e.Items))
	}
	if e.Category != "" {
		b.WriteString(" category=" + e.Category)
	}
	if e.Reading != nil {
		fmt.Fprintf(&b, " reading=%g", *e.Reading)
	}
	if e.MeterType != "" {
		b.WriteString(" meter=" + e.MeterType)
	}
	fmt.Fprintf(&b, " confidence=%.2f", e.Confidence)
	return b.String()
}
