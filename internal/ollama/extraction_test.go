package ollama

import (
	"math"
	"strings"
	"testing"
	"time"

	"github.com/Octanium91/home-bot-go/internal/domain"
)

func f(v float64) *float64 { return &v }

func TestExtraction_AmountMinor(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		in   *float64
		want int64
		ok   bool
	}{
		{"nil", nil, 0, false},
		{"zero", f(0), 0, true},
		{"exact", f(1234.56), 123456, true},
		{"rounds half up", f(12.345), 1235, true},
		{"float noise", f(0.1 + 0.2), 30, true},
		{"negative", f(-1), 0, false},
		{"nan", f(math.NaN()), 0, false},
		{"inf", f(math.Inf(1)), 0, false},
		{"huge", f(1e300), 0, false},
	}
	for _, tc := range tests {
		e := &Extraction{Amount: tc.in}
		got, ok := e.AmountMinor()
		if ok != tc.ok || got != tc.want {
			t.Errorf("%s: AmountMinor() = %d,%v want %d,%v", tc.name, got, ok, tc.want, tc.ok)
		}
	}
	var nilExt *Extraction
	if _, ok := nilExt.AmountMinor(); ok {
		t.Error("nil extraction must report no amount")
	}
}

func TestExtraction_ReadingValue(t *testing.T) {
	t.Parallel()
	if _, ok := (&Extraction{}).ReadingValue(); ok {
		t.Error("nil reading must report false")
	}
	if v, ok := (&Extraction{Reading: f(123.4)}).ReadingValue(); !ok || v != 123.4 {
		t.Errorf("got %v,%v", v, ok)
	}
	if _, ok := (&Extraction{Reading: f(-1)}).ReadingValue(); ok {
		t.Error("negative reading must report false")
	}
	if _, ok := (&Extraction{Reading: f(math.NaN())}).ReadingValue(); ok {
		t.Error("NaN reading must report false")
	}
}

func TestExtraction_EnumHelpers(t *testing.T) {
	t.Parallel()
	e := &Extraction{Kind: KindReceipt, Currency: "UAH", Category: "heating", MeterType: "water_hot"}

	if c, ok := e.CurrencyCode(); !ok || c != domain.CurrencyUAH {
		t.Errorf("CurrencyCode: %q,%v", c, ok)
	}
	if c, ok := e.UtilityCategory(); !ok || c != domain.CategoryHeating {
		t.Errorf("UtilityCategory: %q,%v", c, ok)
	}
	if m, ok := e.Meter(); !ok || m != domain.MeterHotWater {
		t.Errorf("Meter: %q,%v", m, ok)
	}
	if !e.IsReceipt() || e.IsMeter() {
		t.Errorf("IsReceipt/IsMeter wrong for %q", e.Kind)
	}

	bad := &Extraction{Kind: KindMeter, Currency: "PLN", Category: "phone", MeterType: "water"}
	if _, ok := bad.CurrencyCode(); ok {
		t.Error("PLN must not validate")
	}
	if _, ok := bad.UtilityCategory(); ok {
		t.Error("phone must not validate")
	}
	if _, ok := bad.Meter(); ok {
		t.Error("water must not validate")
	}
	if bad.IsReceipt() || !bad.IsMeter() {
		t.Errorf("IsReceipt/IsMeter wrong for %q", bad.Kind)
	}

	var nilExt *Extraction
	if nilExt.IsReceipt() || nilExt.IsMeter() {
		t.Error("nil extraction is neither receipt nor meter")
	}
	if _, ok := nilExt.CurrencyCode(); ok {
		t.Error("nil extraction has no currency")
	}
	if _, ok := nilExt.UtilityCategory(); ok {
		t.Error("nil extraction has no category")
	}
	if _, ok := nilExt.Meter(); ok {
		t.Error("nil extraction has no meter")
	}
}

func TestExtraction_ParsedDate(t *testing.T) {
	t.Parallel()
	if _, ok := (&Extraction{}).ParsedDate(); ok {
		t.Error("empty date must report false")
	}
	if _, ok := (&Extraction{Date: "05.03.2024"}).ParsedDate(); ok {
		t.Error("non-ISO date (never produced by the parser) must report false")
	}
	d, ok := (&Extraction{Date: "2024-03-05"}).ParsedDate()
	if !ok || !d.Equal(time.Date(2024, 3, 5, 0, 0, 0, 0, time.UTC)) {
		t.Errorf("got %v,%v", d, ok)
	}
	if domain.PeriodOf(d).String() != "2024-03" {
		t.Errorf("period of parsed date: %s", domain.PeriodOf(d))
	}
}

func TestExtraction_String(t *testing.T) {
	t.Parallel()
	var nilExt *Extraction
	if nilExt.String() != "<nil>" {
		t.Errorf("nil String: %q", nilExt.String())
	}
	e := &Extraction{Kind: KindReceipt, Amount: f(12.5), Currency: "UAH", Date: "2024-03-05", Category: "gas", Confidence: 0.75}
	s := e.String()
	for _, part := range []string{"receipt", "amount=12.50", "UAH", "date=2024-03-05", "category=gas", "confidence=0.75"} {
		if !strings.Contains(s, part) {
			t.Errorf("String() = %q lacks %q", s, part)
		}
	}
	m := &Extraction{Kind: KindMeter, Reading: f(123.4), MeterType: "gas"}
	if s := m.String(); !strings.Contains(s, "reading=123.4") || !strings.Contains(s, "meter=gas") {
		t.Errorf("String() = %q", s)
	}
}
