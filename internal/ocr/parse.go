package ocr

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/Octanium91/home-bot-go/internal/domain"
)

// rawExtraction is the JSON shape produced by the model. Every field is a
// tolerant type so that "amount": "1 234,56" or "date": "05.03.2024" still
// decode; normalisation happens in Parse.
type rawExtraction struct {
	Kind       flexString `json:"kind"`
	Amount     flexNumber `json:"amount"`
	Currency   flexString `json:"currency"`
	Date       flexString `json:"date"`
	Period     flexString `json:"period"`
	Category   flexString `json:"category"`
	Reading    flexNumber `json:"reading"`
	MeterType  flexString `json:"meter_type"`
	Confidence flexNumber `json:"confidence"`
	Text       flexString `json:"text"`
}

// flexString decodes a JSON string, null (-> "") or any scalar (kept as its
// literal text). It never fails so one odd field cannot sink the whole reply.
type flexString string

// UnmarshalJSON implements json.Unmarshaler.
func (f *flexString) UnmarshalJSON(b []byte) error {
	b = bytes.TrimSpace(b)
	if len(b) == 0 || bytes.Equal(b, []byte("null")) {
		*f = ""
		return nil
	}
	var s string
	if err := json.Unmarshal(b, &s); err == nil {
		*f = flexString(s)
		return nil
	}
	// Numbers, booleans, or (unexpectedly) arrays / objects: keep the text.
	*f = flexString(string(b))
	return nil
}

// String returns the trimmed value.
func (f flexString) String() string { return strings.TrimSpace(string(f)) }

// flexNumber decodes a JSON number, a numeric string ("1 234,56", "12.5 kWh")
// or null. Valid is false when no number could be recovered.
type flexNumber struct {
	Value float64
	Valid bool
}

// UnmarshalJSON implements json.Unmarshaler.
func (f *flexNumber) UnmarshalJSON(b []byte) error {
	b = bytes.TrimSpace(b)
	*f = flexNumber{}
	if len(b) == 0 || bytes.Equal(b, []byte("null")) {
		return nil
	}
	var v float64
	if err := json.Unmarshal(b, &v); err == nil {
		if !math.IsNaN(v) && !math.IsInf(v, 0) {
			*f = flexNumber{Value: v, Valid: true}
		}
		return nil
	}
	var s string
	if err := json.Unmarshal(b, &s); err == nil {
		if v, ok := parseNumber(s); ok {
			*f = flexNumber{Value: v, Valid: true}
		}
		return nil
	}
	// Anything else (array, object, bool) counts as "absent".
	return nil
}

// numberRe finds the first numeric token in a string once whitespace has
// been removed: an optional sign, digits and any mix of "." / "," groups.
var numberRe = regexp.MustCompile(`-?\d+(?:[.,]\d+)*`)

// parseNumber parses a human / model written number: "1 234,56", "1,234.56",
// "12.5 kWh", "₴ 850". It removes whitespace (including NBSP and thin
// spaces used as thousands separators), keeps the first numeric token and
// decides which of "," / "." is the decimal separator.
func parseNumber(s string) (float64, bool) {
	s = strings.TrimSpace(s)
	switch strings.ToLower(s) {
	case "", "null", "none", "nil", "n/a", "na", "-", "—", "unknown":
		return 0, false
	}
	s = strings.Map(func(r rune) rune {
		if unicode.IsSpace(r) {
			return -1
		}
		return r
	}, s)
	tok := numberRe.FindString(s)
	if tok == "" {
		return 0, false
	}
	tok = normalizeSeparators(tok)
	v, err := strconv.ParseFloat(tok, 64)
	if err != nil || math.IsNaN(v) || math.IsInf(v, 0) {
		return 0, false
	}
	return v, true
}

// normalizeSeparators turns a numeric token that may use "," or "." as the
// decimal or thousands separator into strconv.ParseFloat syntax:
//
//	"1234,56"   -> "1234.56"   (single comma: decimal)
//	"1.234,56"  -> "1234.56"   (comma after dot: comma is decimal)
//	"1,234.56"  -> "1234.56"   (dot after comma: dot is decimal)
//	"1,234,567" -> "1234567"   (several commas: thousands)
//	"1.234.567" -> "1234567"   (several dots: thousands)
func normalizeSeparators(tok string) string {
	lastComma := strings.LastIndexByte(tok, ',')
	lastDot := strings.LastIndexByte(tok, '.')
	switch {
	case lastComma >= 0 && lastDot >= 0:
		if lastComma > lastDot {
			tok = strings.ReplaceAll(tok, ".", "")
			tok = strings.ReplaceAll(tok, ",", ".")
		} else {
			tok = strings.ReplaceAll(tok, ",", "")
		}
	case lastComma >= 0:
		if strings.Count(tok, ",") > 1 {
			tok = strings.ReplaceAll(tok, ",", "")
		} else {
			tok = strings.ReplaceAll(tok, ",", ".")
		}
	case lastDot >= 0:
		if strings.Count(tok, ".") > 1 {
			tok = strings.ReplaceAll(tok, ".", "")
		}
	}
	return tok
}

// Date layouts recognised by normalizeDate. The (?:^|\D) / (?:\D|$) guards
// make sure the groups are not cut out of a longer digit run while still
// allowing a trailing time part ("2024-03-05T10:20:30Z").
var (
	// isoDateRe matches YYYY-MM-DD (also with "." or "/" separators).
	isoDateRe = regexp.MustCompile(`(?:^|\D)(\d{4})[-./](\d{1,2})[-./](\d{1,2})(?:\D|$)`)
	// dmyDateRe matches DD.MM.YYYY, DD/MM/YYYY, DD-MM-YYYY and two-digit years.
	dmyDateRe = regexp.MustCompile(`(?:^|\D)(\d{1,2})[-./](\d{1,2})[-./](\d{4}|\d{2})(?:\D|$)`)
)

// normalizeDate converts the many ways a model writes a date into
// "YYYY-MM-DD". It returns "" when no valid calendar date is found.
// Day/month order defaults to the European DD.MM.YYYY; an obviously
// American MM/DD/YYYY (month > 12) is swapped.
func normalizeDate(s string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return ""
	}
	if m := isoDateRe.FindStringSubmatch(s); m != nil {
		return formatDate(atoi(m[1]), atoi(m[2]), atoi(m[3]))
	}
	if m := dmyDateRe.FindStringSubmatch(s); m != nil {
		day, month, year := atoi(m[1]), atoi(m[2]), atoi(m[3])
		if len(m[3]) == 2 {
			year += 2000
		}
		if month > 12 && day <= 12 {
			day, month = month, day
		}
		return formatDate(year, month, day)
	}
	return ""
}

// Period layouts recognised by normalizePeriod: YYYY-MM, MM.YYYY (also with
// "/" or "-") and a full date, whose month is taken.
var (
	periodYMRe = regexp.MustCompile(`^(\d{4})[-./](\d{1,2})(?:[-./]\d{1,2})?(?:\D|$)`)
	periodMYRe = regexp.MustCompile(`^(?:\d{1,2}[-./])?(\d{1,2})[-./](\d{4})(?:\D|$)`)
)

// normalizePeriod converts the month a bill is for into "YYYY-MM"; "" when
// none is recognised.
func normalizePeriod(s string) string {
	s = strings.TrimSpace(s)
	var year, month int
	if m := periodYMRe.FindStringSubmatch(s); m != nil {
		year, month = atoi(m[1]), atoi(m[2])
	} else if m := periodMYRe.FindStringSubmatch(s); m != nil {
		year, month = atoi(m[2]), atoi(m[1])
	} else {
		return ""
	}
	if year < 2000 || year > 2100 || month < 1 || month > 12 {
		return ""
	}
	return fmt.Sprintf("%04d-%02d", year, month)
}

// formatDate validates the calendar date (rejecting 31.02 and years outside
// a sane window) and renders it as YYYY-MM-DD.
func formatDate(year, month, day int) string {
	if year < 2000 || year > 2100 || month < 1 || month > 12 || day < 1 || day > 31 {
		return ""
	}
	t := time.Date(year, time.Month(month), day, 0, 0, 0, 0, time.UTC)
	if t.Year() != year || int(t.Month()) != month || t.Day() != day {
		return ""
	}
	return t.Format("2006-01-02")
}

// atoi is strconv.Atoi for regexp digit groups (never fails on \d+).
func atoi(s string) int {
	n, _ := strconv.Atoi(s)
	return n
}

// extractJSONObject returns the first balanced {...} block in s, skipping
// Markdown fences and prose around it. Braces inside JSON strings are
// ignored. A truncated reply (missing closing brace) falls back to the last
// "}" so that a partially valid object still has a chance to decode.
func extractJSONObject(s string) (string, bool) {
	start := strings.IndexByte(s, '{')
	if start < 0 {
		return "", false
	}
	depth := 0
	inString := false
	escaped := false
	for i := start; i < len(s); i++ {
		ch := s[i]
		if inString {
			switch {
			case escaped:
				escaped = false
			case ch == '\\':
				escaped = true
			case ch == '"':
				inString = false
			}
			continue
		}
		switch ch {
		case '"':
			inString = true
		case '{':
			depth++
		case '}':
			depth--
			if depth == 0 {
				return s[start : i+1], true
			}
		}
	}
	if end := strings.LastIndexByte(s, '}'); end > start {
		return s[start : end+1], true
	}
	return "", false
}

// Parse converts the raw model reply (the "response" string of
// /api/generate) into a normalised Extraction.
func Parse(reply string) (*Extraction, error) {
	obj, ok := extractJSONObject(reply)
	if !ok {
		return nil, fmt.Errorf("%w: no JSON object in %q", ErrInvalidResponse, snippet(reply, 120))
	}
	var raw rawExtraction
	if err := json.Unmarshal([]byte(obj), &raw); err != nil {
		return nil, fmt.Errorf("%w: %v in %q", ErrInvalidResponse, err, snippet(obj, 120))
	}

	ext := &Extraction{
		Kind:       normalizeKind(raw.Kind.String()),
		Currency:   normalizeCurrency(raw.Currency.String()),
		Date:       normalizeDate(raw.Date.String()),
		Period:     normalizePeriod(raw.Period.String()),
		Category:   normalizeCategory(raw.Category.String()),
		MeterType:  normalizeMeterType(raw.MeterType.String()),
		Confidence: normalizeConfidence(raw.Confidence),
		Text:       truncateRunes(raw.Text.String(), maxTextRunes),
	}
	if raw.Amount.Valid {
		v := raw.Amount.Value
		ext.Amount = &v
	}
	if raw.Reading.Valid {
		v := raw.Reading.Value
		ext.Reading = &v
	}
	// A missing / unrecognised kind is inferred from what was extracted. An
	// explicit "unknown" from the model is respected.
	if ext.Kind == "" {
		ext.Kind = inferKind(ext)
	}
	return ext, nil
}

// inferKind guesses the photo kind from the populated fields.
func inferKind(e *Extraction) string {
	switch {
	case e.Amount != nil && e.Reading == nil:
		return KindReceipt
	case e.Reading != nil && e.Amount == nil:
		return KindMeter
	case e.MeterType != "" && e.Category == "":
		return KindMeter
	case e.Category != "":
		return KindReceipt
	}
	return KindUnknown
}

// normalizeKind maps the model's kind (including a few synonyms and
// Ukrainian / Russian words) onto KindReceipt / KindMeter / KindUnknown.
// It returns "" for unrecognised values so the caller can infer the kind.
func normalizeKind(s string) string {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case KindReceipt, "bill", "invoice", "payment", "check", "cheque", "utility bill",
		"чек", "квитанція", "квитанция", "рахунок", "счет", "счёт":
		return KindReceipt
	case KindMeter, "counter", "reading", "meter reading", "meter display",
		"лічильник", "счетчик", "счётчик":
		return KindMeter
	case KindUnknown, "none", "other", "null":
		return KindUnknown
	}
	return ""
}

// normalizeCurrency maps symbols and local spellings onto ISO codes. Unknown
// values are returned upper-cased so the caller can still show them.
func normalizeCurrency(s string) string {
	u := strings.ToUpper(strings.TrimSpace(s))
	u = strings.TrimRight(u, ".")
	switch u {
	case "":
		return ""
	case "UAH", "UAN", "₴", "ГРН", "HRN", "HRYVNIA", "HRYVNIAS", "ГРИВНЯ", "ГРИВНІ", "ГРИВЕНЬ", "ГРИВНА", "ГРИВНЫ", "ГРН.":
		return string(domain.CurrencyUAH)
	case "USD", "$", "US$", "DOLLAR", "DOLLARS", "ДОЛ", "ДОЛАР", "ДОЛЛАР":
		return string(domain.CurrencyUSD)
	case "EUR", "€", "EURO", "EUROS", "ЄВРО", "ЕВРО":
		return string(domain.CurrencyEUR)
	}
	return u
}

// normalizeEnumToken lower-cases s and replaces separators with "_" so that
// "Cold Water", "cold-water" and "cold_water" compare equal.
func normalizeEnumToken(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	s = strings.NewReplacer(" ", "_", "-", "_").Replace(s)
	return s
}

// normalizeCategory maps the model's category onto a domain.UtilityCategory
// name. Known synonyms are translated; any other non-empty value becomes
// "other" because a receipt always has some category.
func normalizeCategory(s string) string {
	t := normalizeEnumToken(s)
	if t == "" || t == "null" || t == "none" {
		return ""
	}
	if domain.UtilityCategory(t).Valid() {
		return t
	}
	switch t {
	case "utility", "communal", "communal_services", "housing", "комуналка", "комунальні_послуги", "комунальні", "коммуналка", "коммунальные_услуги", "коммунальные", "жкп", "жкх":
		return string(domain.CategoryUtilities)
	case "electric", "electrical", "power", "energy", "electricity_bill", "світло", "електроенергія", "електрика", "электроэнергия", "электричество", "свет":
		return string(domain.CategoryElectricity)
	case "natural_gas", "газ", "газопостачання", "газоснабжение":
		return string(domain.CategoryGas)
	case "water_cold", "water_hot", "cold_water", "hot_water", "water_supply", "вода", "водопостачання", "водоснабжение":
		return string(domain.CategoryWater)
	case "heat", "heating_bill", "опалення", "отопление", "тепло", "теплопостачання":
		return string(domain.CategoryHeating)
	case "wifi", "broadband", "isp", "інтернет", "интернет":
		return string(domain.CategoryInternet)
	}
	return string(domain.CategoryOther)
}

// normalizeMeterType maps the model's meter type onto a domain.MeterType
// name. Unrecognised values are kept (normalised) so that Meter() reports
// false and the bot can ask the user.
func normalizeMeterType(s string) string {
	t := normalizeEnumToken(s)
	if t == "" || t == "null" || t == "none" {
		return ""
	}
	if domain.MeterType(t).Valid() {
		return t
	}
	switch t {
	case "electric", "electrical", "power", "energy", "електроенергія", "електрика", "электроэнергия", "электричество":
		return string(domain.MeterElectricity)
	case "natural_gas", "газ":
		return string(domain.MeterGas)
	case "cold", "cold_water", "coldwater", "холодна_вода", "холодная_вода":
		return string(domain.MeterColdWater)
	case "hot", "hot_water", "hotwater", "гаряча_вода", "горячая_вода":
		return string(domain.MeterHotWater)
	case "heat", "опалення", "отопление", "тепло":
		return string(domain.MeterHeating)
	}
	return t
}

// normalizeConfidence clamps the confidence into 0..1, accepting percentages
// (85 -> 0.85) that some models produce despite the schema.
func normalizeConfidence(n flexNumber) float64 {
	if !n.Valid {
		return 0
	}
	v := n.Value
	if v > 1 && v <= 100 {
		v /= 100
	}
	return math.Max(0, math.Min(1, v))
}

// truncateRunes trims whitespace and caps s at n runes.
func truncateRunes(s string, n int) string {
	s = strings.TrimSpace(s)
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return strings.TrimSpace(string(r[:n])) + "…"
}
