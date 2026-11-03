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
	Items      flexItems  `json:"items"`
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

// rawItem is one service of a bill as the model writes it.
type rawItem struct {
	Name     flexString `json:"name"`
	Category flexString `json:"category"`
	Amount   flexNumber `json:"amount"`
}

// flexItems decodes the items array, skipping entries that are not
// objects; anything but an array counts as no items.
type flexItems []rawItem

// UnmarshalJSON implements json.Unmarshaler.
func (f *flexItems) UnmarshalJSON(b []byte) error {
	*f = nil
	var arr []json.RawMessage
	if err := json.Unmarshal(bytes.TrimSpace(b), &arr); err != nil {
		return nil
	}
	for _, raw := range arr {
		var it rawItem
		if err := json.Unmarshal(raw, &it); err == nil {
			*f = append(*f, it)
		}
	}
	return nil
}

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

// dateLayouts are the date shapes normalizeDate looks for, one regexp per
// separator so that both separators of a date are the same: a range such as
// "01.09.2026-05.09.2026" must not yield "2026-05-09". The guards keep the
// groups from being cut out of longer digit runs or of a neighbouring date
// while allowing a trailing time part ("2024-03-05T10:20:30Z").
// dateLayout is one date shape; ymd tells the order of its groups.
type dateLayout struct {
	re  *regexp.Regexp
	ymd bool
}

var dateLayouts = func() []dateLayout {
	var out []dateLayout
	for _, sep := range []string{`-`, `\.`, `/`} {
		out = append(out,
			dateLayout{regexp.MustCompile(`(?:^|[^\d./-])(\d{4})` + sep + `(\d{1,2})` + sep + `(\d{1,2})(?:[^\d./-]|$|T|-\d{4})`), true},
			dateLayout{regexp.MustCompile(`(?:^|[^\d./-])(\d{1,2})` + sep + `(\d{1,2})` + sep + `(\d{4}|\d{2})(?:[^\d./]|$|-\d)`), false},
		)
	}
	return out
}()

// normalizeDate converts the many ways a model writes a date into
// "YYYY-MM-DD": the first valid calendar date of the text, "" when there is
// none. Day/month order defaults to the European DD.MM.YYYY; an obviously
// American MM/DD/YYYY (month > 12) is swapped.
func normalizeDate(s string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return ""
	}
	best, bestAt := "", len(s)+1
	for _, l := range dateLayouts {
		for _, m := range l.re.FindAllStringSubmatchIndex(s, -1) {
			if m[0] >= bestAt {
				break
			}
			g := func(i int) string { return s[m[2*i]:m[2*i+1]] }
			var date string
			if l.ymd {
				date = formatDate(atoi(g(1)), atoi(g(2)), atoi(g(3)))
			} else {
				day, month, year := atoi(g(1)), atoi(g(2)), atoi(g(3))
				if len(g(3)) == 2 {
					year += 2000
				}
				if month > 12 && day <= 12 {
					day, month = month, day
				}
				date = formatDate(year, month, day)
			}
			if date != "" {
				best, bestAt = date, m[0]
				break
			}
		}
	}
	return best
}

// Period layouts recognised by normalizePeriod anywhere in the text:
// YYYY-MM, MM.YYYY (also with "/" or "-"), a full date (its month is taken)
// and a month name followed by the year ("вересень 2026", "сентября 2026",
// "September 2026").
var (
	periodYMRe   = regexp.MustCompile(`(?:^|[^\d./-])(\d{4})[-./](\d{1,2})(?:[-./]\d{1,2})?(?:[^\d]|$)`)
	periodMYRe   = regexp.MustCompile(`(?:^|[^\d./-])(?:\d{1,2}[-./])?(\d{1,2})[-./](\d{4})(?:[^\d]|$)`)
	periodNameRe = regexp.MustCompile(`(?i)(\pL+)\s+(\d{4})`)
)

// monthNames maps month names (Ukrainian, Russian, English; nominative and
// genitive) to their numbers.
var monthNames = map[string]int{
	"січень": 1, "січня": 1, "лютий": 2, "лютого": 2, "березень": 3, "березня": 3, "квітень": 4, "квітня": 4,
	"травень": 5, "травня": 5, "червень": 6, "червня": 6, "липень": 7, "липня": 7, "серпень": 8, "серпня": 8,
	"вересень": 9, "вересня": 9, "жовтень": 10, "жовтня": 10, "листопад": 11, "листопада": 11, "грудень": 12, "грудня": 12,
	"январь": 1, "января": 1, "февраль": 2, "февраля": 2, "март": 3, "марта": 3, "апрель": 4, "апреля": 4,
	"май": 5, "мая": 5, "июнь": 6, "июня": 6, "июль": 7, "июля": 7, "август": 8, "августа": 8,
	"сентябрь": 9, "сентября": 9, "октябрь": 10, "октября": 10, "ноябрь": 11, "ноября": 11, "декабрь": 12, "декабря": 12,
	"january": 1, "february": 2, "march": 3, "april": 4, "may": 5, "june": 6, "july": 7, "august": 8,
	"september": 9, "october": 10, "november": 11, "december": 12,
}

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
		for _, m := range periodNameRe.FindAllStringSubmatch(s, -1) {
			if n, ok := monthNames[strings.ToLower(m[1])]; ok {
				year, month = atoi(m[2]), n
				break
			}
		}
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
	ext.Items = parseItems(raw.Items, ext.Amount)
	// A missing / unrecognised kind is inferred from what was extracted. An
	// explicit "unknown" from the model is respected.
	if ext.Kind == "" {
		ext.Kind = inferKind(ext)
	}
	return ext, nil
}

// parseItems keeps the services of a bill that have a positive amount, at
// most maxItems of them. A line that is the total itself ("Всього до
// сплати"), or that equals the printed total while the others add up to it,
// is not a service.
func parseItems(raw []rawItem, total *float64) []Item {
	var items []Item
	for _, it := range raw {
		name := strings.TrimSpace(it.Name.String())
		if !it.Amount.Valid || it.Amount.Value <= 0 || isTotalLine(name) {
			continue
		}
		// The category, else what the name says ("Водопостачання").
		cat := normalizeCategory(it.Category.String())
		if cat == "" || cat == string(domain.CategoryOther) {
			if byName := categoryOfService(name); byName != "" {
				cat = byName
			}
		}
		if cat == "" || cat == string(domain.CategoryUtilities) {
			cat = string(domain.CategoryOther)
		}
		items = append(items, Item{Name: truncateRunes(name, maxItemNameRunes), Category: cat, Amount: it.Amount.Value})
		if len(items) == maxItems {
			break
		}
	}
	if total != nil && len(items) >= 2 {
		for i, it := range items {
			var rest float64
			for j, other := range items {
				if j != i {
					rest += other.Amount
				}
			}
			if math.Abs(it.Amount-*total) < 0.005 && math.Abs(rest-*total) < 0.005 {
				return append(items[:i:i], items[i+1:]...)
			}
		}
	}
	return items
}

// totalWords mark the line of a bill that is the total, not a service.
var totalWords = []string{"всього", "разом", "до сплати", "до оплати", "итого", "всего", "к оплате", "total", "sum due"}

// isTotalLine reports whether a service name is the total line of the bill.
func isTotalLine(name string) bool {
	n := strings.ToLower(name)
	for _, w := range totalWords {
		if strings.Contains(n, w) {
			return true
		}
	}
	return false
}

// serviceStems map words found in the names of services to their category,
// in the order they are tried: heat before energy ("теплова енергія").
var serviceStems = []struct {
	stem string
	cat  domain.UtilityCategory
}{
	{"тепл", domain.CategoryHeating}, {"опал", domain.CategoryHeating}, {"отопл", domain.CategoryHeating}, {"heat", domain.CategoryHeating},
	{"газ", domain.CategoryGas}, {"gas", domain.CategoryGas},
	{"електр", domain.CategoryElectricity}, {"электр", domain.CategoryElectricity}, {"енерг", domain.CategoryElectricity},
	{"энерг", domain.CategoryElectricity}, {"світло", domain.CategoryElectricity}, {"свет", domain.CategoryElectricity}, {"electr", domain.CategoryElectricity},
	{"вод", domain.CategoryWater}, {"water", domain.CategoryWater}, {"каналіз", domain.CategoryWater}, {"канализ", domain.CategoryWater},
	{"інтернет", domain.CategoryInternet}, {"интернет", domain.CategoryInternet}, {"internet", domain.CategoryInternet},
}

// categoryOfService guesses the category of a service from its name: a
// known category name, else a word stem; "other" for anything else, ""
// for no name.
func categoryOfService(name string) string {
	if strings.TrimSpace(name) == "" {
		return ""
	}
	if cat := normalizeCategory(name); cat != string(domain.CategoryOther) {
		return cat
	}
	n := strings.ToLower(name)
	for _, s := range serviceStems {
		if strings.Contains(n, s.stem) {
			return string(s.cat)
		}
	}
	return string(domain.CategoryOther)
}

// inferKind guesses the photo kind from the populated fields.
func inferKind(e *Extraction) string {
	switch {
	case len(e.Items) > 0 && e.Reading == nil:
		return KindReceipt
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
	case "electric", "electrical", "power", "energy", "electricity_bill", "світло", "електроенергія", "електрика", "электроэнергия", "электричество", "свет",
		"електропостачання", "розподіл_електроенергії", "электроснабжение":
		return string(domain.CategoryElectricity)
	case "natural_gas", "газ", "газопостачання", "газоснабжение", "розподіл_газу", "доставка_газу", "распределение_газа":
		return string(domain.CategoryGas)
	case "water_cold", "water_hot", "cold_water", "hot_water", "water_supply", "sewage", "вода", "водопостачання", "водоснабжение",
		"водовідведення", "водоотведение", "гаряча_вода", "холодна_вода", "горячая_вода", "холодная_вода":
		return string(domain.CategoryWater)
	case "heat", "heating_bill", "опалення", "отопление", "тепло", "теплопостачання", "теплоснабжение":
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
	case "electricity_t1", "t1", "day", "electricity_daytime", "день", "денний", "дневной":
		return string(domain.MeterElectricityDay)
	case "electricity_t2", "t2", "night", "electricity_nighttime", "ніч", "нічний", "ночь", "ночной":
		return string(domain.MeterElectricityNight)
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
