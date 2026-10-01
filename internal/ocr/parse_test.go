package ocr

import (
	"errors"
	"strings"
	"testing"

	"github.com/Octanium91/home-bot-go/internal/domain"
)

func TestParseNumber(t *testing.T) {
	t.Parallel()
	tests := []struct {
		in   string
		want float64
		ok   bool
	}{
		{"1234.56", 1234.56, true},
		{"1234,56", 1234.56, true},
		{"1 234,56", 1234.56, true},
		{"1 234,56", 1234.56, true},  // NBSP thousands separator
		{"1 234 567", 1234567, true}, // thin spaces
		{"1.234,56", 1234.56, true},
		{"1,234.56", 1234.56, true},
		{"1,234,567", 1234567, true},
		{"1.234.567", 1234567, true},
		{"12.5 kWh", 12.5, true},
		{"₴ 850", 850, true},
		{"850 грн", 850, true},
		{"00123,4", 123.4, true},
		{"-15.5", -15.5, true},
		{"0", 0, true},
		{"", 0, false},
		{"null", 0, false},
		{"N/A", 0, false},
		{"—", 0, false},
		{"no digits here", 0, false},
	}
	for _, tc := range tests {
		got, ok := parseNumber(tc.in)
		if ok != tc.ok || (ok && got != tc.want) {
			t.Errorf("parseNumber(%q) = %v,%v want %v,%v", tc.in, got, ok, tc.want, tc.ok)
		}
	}
}

func TestNormalizeDate(t *testing.T) {
	t.Parallel()
	tests := []struct {
		in, want string
	}{
		{"2024-03-05", "2024-03-05"},
		{"2024-3-5", "2024-03-05"},
		{"2024.03.05", "2024-03-05"},
		{"2024/03/05", "2024-03-05"},
		{"2024-03-05T10:20:30Z", "2024-03-05"},
		{"05.03.2024", "2024-03-05"},
		{"5.3.2024", "2024-03-05"},
		{"05/03/2024", "2024-03-05"},
		{"05-03-2024", "2024-03-05"},
		{"05.03.24", "2024-03-05"},
		{"03/25/2024", "2024-03-25"}, // obviously American: swapped
		{"Дата: 31.01.2024 р.", "2024-01-31"},
		{"31.02.2024", ""}, // not a calendar date
		{"00.03.2024", ""},
		{"05.13.2024", "2024-05-13"}, // month > 12, day <= 12: American order, swapped
		{"13.13.2024", ""},           // month > 12 and day > 12: no valid reading
		{"20240305", ""},             // digit run without separators is not a date
		{"1999-01-01", ""},           // outside the sane window
		{"", ""},
		{"null", ""},
		{"March 2024", ""},
	}
	for _, tc := range tests {
		if got := normalizeDate(tc.in); got != tc.want {
			t.Errorf("normalizeDate(%q) = %q want %q", tc.in, got, tc.want)
		}
	}
}

func TestExtractJSONObject(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		in   string
		want string
		ok   bool
	}{
		{"plain", `{"a":1}`, `{"a":1}`, true},
		{"fenced", "```json\n{\"a\":1}\n```", `{"a":1}`, true},
		{"prose around", "Result: {\"a\":{\"b\":2}} thanks", `{"a":{"b":2}}`, true},
		{"braces in strings", `{"text":"a } b { c"}`, `{"text":"a } b { c"}`, true},
		{"escaped quote in string", `{"text":"say \"}\" ok"}`, `{"text":"say \"}\" ok"}`, true},
		{"truncated", `{"a":1,"b":{"c":2}`, `{"a":1,"b":{"c":2}`, true},
		{"no object", "nothing here", "", false},
		{"only open", "{", "", false},
	}
	for _, tc := range tests {
		got, ok := extractJSONObject(tc.in)
		if ok != tc.ok || got != tc.want {
			t.Errorf("%s: extractJSONObject(%q) = %q,%v want %q,%v", tc.name, tc.in, got, ok, tc.want, tc.ok)
		}
	}
}

func TestNormalizeKind(t *testing.T) {
	t.Parallel()
	tests := map[string]string{
		"receipt":   KindReceipt,
		"Receipt":   KindReceipt,
		"BILL":      KindReceipt,
		"invoice":   KindReceipt,
		"квитанція": KindReceipt,
		"meter":     KindMeter,
		"counter":   KindMeter,
		"лічильник": KindMeter,
		"unknown":   KindUnknown,
		"other":     KindUnknown,
		"":          "",
		"banana":    "",
	}
	for in, want := range tests {
		if got := normalizeKind(in); got != want {
			t.Errorf("normalizeKind(%q) = %q want %q", in, got, want)
		}
	}
}

func TestNormalizeCurrency(t *testing.T) {
	t.Parallel()
	tests := map[string]string{
		"UAH":     "UAH",
		"uah":     "UAH",
		"₴":       "UAH",
		"грн":     "UAH",
		"грн.":    "UAH",
		"гривня":  "UAH",
		"$":       "USD",
		"usd":     "USD",
		"dollars": "USD",
		"€":       "EUR",
		"euro":    "EUR",
		"євро":    "EUR",
		"PLN":     "PLN",
		"":        "",
	}
	for in, want := range tests {
		if got := normalizeCurrency(in); got != want {
			t.Errorf("normalizeCurrency(%q) = %q want %q", in, got, want)
		}
	}
}

func TestNormalizeCategory(t *testing.T) {
	t.Parallel()
	tests := map[string]string{
		"electricity":    "electricity",
		"Electricity":    "electricity",
		"electric":       "electricity",
		"електроенергія": "electricity",
		"gas":            "gas",
		"газ":            "gas",
		"water":          "water",
		"Cold water":     "water",
		"hot-water":      "water",
		"heating":        "heating",
		"опалення":       "heating",
		"internet":       "internet",
		"wifi":           "internet",
		"other":          "other",
		"phone":          "other",
		"":               "",
		"null":           "",
	}
	for in, want := range tests {
		if got := normalizeCategory(in); got != want {
			t.Errorf("normalizeCategory(%q) = %q want %q", in, got, want)
		}
	}
	// Every result but "" must be a valid domain category.
	for in := range tests {
		if got := normalizeCategory(in); got != "" && !domain.UtilityCategory(got).Valid() {
			t.Errorf("normalizeCategory(%q) = %q is not a valid category", in, got)
		}
	}
}

func TestNormalizeMeterType(t *testing.T) {
	t.Parallel()
	tests := map[string]string{
		"electricity":  "electricity",
		"Electric":     "electricity",
		"gas":          "gas",
		"water_cold":   "water_cold",
		"Cold water":   "water_cold",
		"cold":         "water_cold",
		"холодна вода": "water_cold",
		"water_hot":    "water_hot",
		"hot water":    "water_hot",
		"heating":      "heating",
		"heat":         "heating",
		"water":        "water", // ambiguous: kept, Meter() reports false
		"":             "",
		"null":         "",
	}
	for in, want := range tests {
		if got := normalizeMeterType(in); got != want {
			t.Errorf("normalizeMeterType(%q) = %q want %q", in, got, want)
		}
	}
}

func TestNormalizeConfidence(t *testing.T) {
	t.Parallel()
	tests := []struct {
		in   flexNumber
		want float64
	}{
		{flexNumber{}, 0},
		{flexNumber{Value: 0.5, Valid: true}, 0.5},
		{flexNumber{Value: 1, Valid: true}, 1},
		{flexNumber{Value: 85, Valid: true}, 0.85},
		{flexNumber{Value: 100, Valid: true}, 1},
		{flexNumber{Value: 250, Valid: true}, 1},
		{flexNumber{Value: -3, Valid: true}, 0},
	}
	for _, tc := range tests {
		if got := normalizeConfidence(tc.in); got != tc.want {
			t.Errorf("normalizeConfidence(%+v) = %v want %v", tc.in, got, tc.want)
		}
	}
}

func TestParseExtraction(t *testing.T) {
	t.Parallel()

	t.Run("full receipt", func(t *testing.T) {
		t.Parallel()
		ext, err := Parse(`{"kind":"receipt","amount":99.9,"currency":"EUR","date":"2024-12-01","category":"internet","reading":null,"meter_type":null,"confidence":1,"text":"  ISP invoice  "}`)
		if err != nil {
			t.Fatal(err)
		}
		if ext.Kind != KindReceipt || ext.Amount == nil || *ext.Amount != 99.9 || ext.Currency != "EUR" ||
			ext.Date != "2024-12-01" || ext.Category != "internet" || ext.Reading != nil || ext.MeterType != "" ||
			ext.Confidence != 1 || ext.Text != "ISP invoice" {
			t.Errorf("unexpected extraction: %s (%+v)", ext, ext)
		}
	})

	t.Run("explicit unknown is kept", func(t *testing.T) {
		t.Parallel()
		ext, err := Parse(`{"kind":"unknown","amount":12,"reading":null}`)
		if err != nil {
			t.Fatal(err)
		}
		if ext.Kind != KindUnknown {
			t.Errorf("kind: got %q want unknown", ext.Kind)
		}
	})

	t.Run("kind inferred from amount", func(t *testing.T) {
		t.Parallel()
		ext, err := Parse(`{"amount":"120,00"}`)
		if err != nil {
			t.Fatal(err)
		}
		if ext.Kind != KindReceipt {
			t.Errorf("kind: got %q want receipt", ext.Kind)
		}
	})

	t.Run("kind inferred from meter type", func(t *testing.T) {
		t.Parallel()
		ext, err := Parse(`{"kind":"photo","amount":5,"reading":5,"meter_type":"gas"}`)
		if err != nil {
			t.Fatal(err)
		}
		if ext.Kind != KindMeter {
			t.Errorf("kind: got %q want meter", ext.Kind)
		}
	})

	t.Run("nothing usable", func(t *testing.T) {
		t.Parallel()
		ext, err := Parse(`{}`)
		if err != nil {
			t.Fatal(err)
		}
		if ext.Kind != KindUnknown || ext.Amount != nil || ext.Reading != nil {
			t.Errorf("unexpected: %+v", ext)
		}
	})

	t.Run("odd field types do not fail", func(t *testing.T) {
		t.Parallel()
		ext, err := Parse(`{"kind":1,"amount":[1],"currency":true,"date":{"x":1},"reading":{"v":1},"confidence":"high","text":42}`)
		if err != nil {
			t.Fatal(err)
		}
		if ext.Amount != nil || ext.Reading != nil || ext.Confidence != 0 || ext.Text != "42" {
			t.Errorf("unexpected: %+v", ext)
		}
	})

	t.Run("long text is capped", func(t *testing.T) {
		t.Parallel()
		long := strings.Repeat("я", maxTextRunes+50)
		ext, err := Parse(`{"text":"` + long + `"}`)
		if err != nil {
			t.Fatal(err)
		}
		if n := len([]rune(ext.Text)); n != maxTextRunes+1 { // + ellipsis
			t.Errorf("text length: got %d runes", n)
		}
	})

	t.Run("no json", func(t *testing.T) {
		t.Parallel()
		_, err := Parse("cannot read")
		if !errors.Is(err, ErrInvalidResponse) {
			t.Errorf("got %v want ErrInvalidResponse", err)
		}
	})

	t.Run("broken json", func(t *testing.T) {
		t.Parallel()
		_, err := Parse(`{"kind": receipt}`)
		if !errors.Is(err, ErrInvalidResponse) {
			t.Errorf("got %v want ErrInvalidResponse", err)
		}
	})
}

func TestNormalizePeriod(t *testing.T) {
	t.Parallel()
	tests := map[string]string{
		"2026-09":    "2026-09",
		"2026.9":     "2026-09",
		"09.2026":    "2026-09",
		"9/2026":     "2026-09",
		"2026-09-01": "2026-09",
		"30.09.2026": "2026-09",
		"":           "",
		"вересень":   "",
		"2026-13":    "",
		"1999-05":    "",
	}
	for in, want := range tests {
		if got := normalizePeriod(in); got != want {
			t.Errorf("normalizePeriod(%q) = %q, want %q", in, got, want)
		}
	}
	ext, err := Parse(`{"kind":"receipt","amount":2150,"period":"09.2026","category":"комунальні послуги"}`)
	if err != nil {
		t.Fatal(err)
	}
	if p, ok := ext.ParsedPeriod(); !ok || p != (domain.Period{Year: 2026, Month: 9}) || ext.Category != "utilities" {
		t.Errorf("extraction = %+v", ext)
	}
	if _, ok := (&Extraction{}).ParsedPeriod(); ok {
		t.Error("no period expected")
	}
}
