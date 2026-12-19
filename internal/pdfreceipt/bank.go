package pdfreceipt

import (
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/Octanium91/home-bot-go/internal/domain"
)

// bank.go holds what reading a receipt needs whatever its layout: amounts
// and dates as printed, the service a purpose names and its utility. The
// bank names a service in its own shorthand, in capitals and with Latin
// letters among the Cyrillic ones ("ВИВІЗ СМІТТЯ" with a Latin I), so
// everything is compared folded (fold). The payer and the account of a
// purpose are not kept.

// maxServiceRunes caps the name of a service.
const maxServiceRunes = 60

// Payment is one payment of a receipt.
type Payment struct {
	// Service is what was paid for, as printed ("ГАЗРОЗПОДІЛ"), without the
	// account and the payer; Category its utility (CategoryOther when Known
	// is false: the words of the service name none).
	Service  string
	Category domain.UtilityCategory
	Known    bool
	// Amount is what was paid with the commission Fee, in minor units of
	// Currency ("UAH"; "" when the receipt prints none the bot knows).
	Amount   int64
	Fee      int64
	Currency string
	// Date is the day and time of the payment as printed (UTC stands for
	// the local time of the receipt).
	Date time.Time
}

var (
	moneyRe = regexp.MustCompile(`^[\s:]*(\d{1,3}(?:[ ']\d{3})+|\d+)(?:[.,](\d{1,2}))?(?:\s*(UAH|USD|EUR|грн|₴|\$|€))?`)
	dateRe  = regexp.MustCompile(`(\d{1,2})[/.\-](\d{1,2})[/.\-](\d{4})(?:[ T,]+(\d{1,2}):(\d{2}))?`)
	// payerRe is where the payer starts in a purpose ("... від <name>"),
	// folded.
	payerRe = regexp.MustCompile(`\s(?:від|от)\s`)
)

// moneyLine reads a line that holds an amount and nothing else ("7 250,75
// UAH").
func moneyLine(line string) (minor int64, currency string, ok bool) {
	if hasLetterWord(line) {
		return 0, "", false
	}
	return parseMoney(line)
}

// parseMoney reads "7 250,75 UAH" at the start of s.
func parseMoney(s string) (minor int64, currency string, ok bool) {
	m := moneyRe.FindStringSubmatch(s)
	if m == nil {
		return 0, "", false
	}
	whole, err := strconv.ParseInt(strings.NewReplacer(" ", "", "'", "").Replace(m[1]), 10, 64)
	if err != nil || whole > 1e12 {
		return 0, "", false
	}
	minor = whole * 100
	switch len(m[2]) {
	case 1:
		minor += int64(m[2][0]-'0') * 10
	case 2:
		minor += int64(m[2][0]-'0')*10 + int64(m[2][1]-'0')
	}
	switch m[3] {
	case "UAH", "грн", "₴":
		currency = "UAH"
	case "USD", "$":
		currency = "USD"
	case "EUR", "€":
		currency = "EUR"
	}
	return minor, currency, true
}

// dateIn finds a printed date ("09/11/2026 10:15", "14.12.2026") in s.
func dateIn(s string) (time.Time, bool) {
	m := dateRe.FindStringSubmatch(s)
	if m == nil {
		return time.Time{}, false
	}
	n := func(s string) int { v, _ := strconv.Atoi(s); return v }
	day, month, year := n(m[1]), n(m[2]), n(m[3])
	d := time.Date(year, time.Month(month), day, n(m[4]), n(m[5]), 0, 0, time.UTC)
	if d.Day() != day || int(d.Month()) != month || year < 2000 || n(m[4]) > 23 || n(m[5]) > 59 {
		return time.Time{}, false
	}
	return d, true
}

// hasLetterWord reports whether line holds a word of three letters or more
// that is no currency: "100200 ГАЗ ..." is a purpose, "93,40 UAH" a value.
func hasLetterWord(line string) bool {
	for _, w := range strings.Fields(line) {
		letters := 0
		for _, r := range w {
			if unicode.IsLetter(r) {
				letters++
			}
		}
		switch w {
		case "UAH", "USD", "EUR", "грн", "грн.":
			continue
		}
		if letters >= 3 {
			return true
		}
	}
	return false
}

// serviceOf is the service named by a purpose: without the payer ("... від
// <name>") and the account in front, its look-alike letters put right.
func serviceOf(purpose string) string {
	runes := []rune(purpose)
	if loc := payerRe.FindAllStringIndex(fold(purpose), -1); len(loc) > 0 {
		runes = runes[:len([]rune(fold(purpose)[:loc[len(loc)-1][0]]))]
	}
	words := strings.Fields(string(runes))
	for len(words) > 1 && isAccount(words[0]) {
		words = words[1:]
	}
	for i, w := range words {
		words[i] = cyrillicWord(w)
	}
	s := strings.Trim(strings.Join(words, " "), " ,;:")
	if r := []rune(s); len(r) > maxServiceRunes {
		s = strings.TrimSpace(string(r[:maxServiceRunes]))
	}
	return s
}

// isAccount reports whether w is a personal account or another number: no
// letters, three digits at least.
func isAccount(w string) bool {
	digits := 0
	for _, r := range w {
		switch {
		case unicode.IsLetter(r):
			return false
		case unicode.IsDigit(r):
			digits++
		}
	}
	return digits >= 3
}

// --- look-alike letters ----------------------------------------------------------

// latinToCyrillic maps the Latin letters that look like Cyrillic ones,
// capitals and small letters apart (a capital "H" is "Н", a small "h" is
// nothing Cyrillic).
var latinToCyrillic = map[rune]rune{
	'A': 'А', 'B': 'В', 'C': 'С', 'E': 'Е', 'H': 'Н', 'I': 'І', 'K': 'К', 'M': 'М', 'O': 'О', 'P': 'Р', 'T': 'Т', 'X': 'Х', 'Y': 'У',
	'a': 'а', 'c': 'с', 'e': 'е', 'i': 'і', 'o': 'о', 'p': 'р', 'x': 'х', 'y': 'у',
}

// ServiceKey is the name of a service as it is compared and remembered:
// folded, its spaces single.
func ServiceKey(service string) string {
	return strings.Join(strings.Fields(fold(service)), " ")
}

// fold makes s comparable: the Latin look-alikes become Cyrillic, capitals
// small, every space a plain one. The result has as many characters as s.
func fold(s string) string {
	return strings.Map(func(r rune) rune {
		if c, ok := latinToCyrillic[r]; ok {
			r = c
		}
		switch {
		case r == 'ё' || r == 'Ё':
			return 'е'
		case r != '\n' && unicode.IsSpace(r):
			return ' '
		}
		return unicode.ToLower(r)
	}, s)
}

func foldAll(ss ...string) []string {
	out := make([]string, len(ss))
	for i, s := range ss {
		out[i] = fold(s)
	}
	return out
}

// cyrillicWord puts the Latin look-alikes of a word with Cyrillic letters
// right; a Latin word stays as it is.
func cyrillicWord(w string) string {
	if !strings.ContainsFunc(w, func(r rune) bool { return unicode.Is(unicode.Cyrillic, r) }) {
		return w
	}
	return strings.Map(func(r rune) rune {
		if c, ok := latinToCyrillic[r]; ok {
			return c
		}
		return r
	}, w)
}

// --- services --------------------------------------------------------------------

// serviceWords name the utilities in the purposes of payments, in the order
// they are tried: "ВОДОВІДВЕДЕННЯ" (the subscription fee of the water supply)
// is water before it is a fee. A word counts at the start of a word only
// ("газ" is no part of "магазин").
var serviceWords = []struct {
	category domain.UtilityCategory
	words    []string
}{
	{domain.CategoryWater, foldAll("водо", "вода", "води", "воду", "водп", "водв", "водк", "каналіз", "канализ", "стоки", "стічн")},
	{domain.CategoryGas, foldAll("газ", "нафтогаз", "нефтегаз")},
	{domain.CategoryElectricity, foldAll("електр", "электр", "ел.ен", "е/е", "э/э", "світло", "обленерго", "облэнерго", "енергозбут", "энергосбыт", "дтек", "дтэк", "yasno")},
	{domain.CategoryHeating, foldAll("опален", "отоплен", "тепло", "теплов", "цо ", "гвп")},
	{domain.CategoryInternet, foldAll("інтернет", "интернет", "internet", "телеком", "telecom", "провайдер")},
	{domain.CategoryOther, foldAll("вивіз", "вывоз", "сміт", "мусор", "тпв", "тбо", "побутов", "відход", "отход",
		"утриман", "содержан", "квартплат", "осбб", "осмд", "ліфт", "лифт", "домофон", "прибудинк", "будинк", "управит",
		"аб/пл", "або/пл", "абон", "комунал", "коммунал", "жкг", "жкх", "жек")},
}

// CategoryOf is the utility a purpose (a service name) is about; ok is
// false when it names none the bot knows (CategoryOther then).
func CategoryOf(purpose string) (domain.UtilityCategory, bool) {
	f := []rune(fold(purpose) + " ")
	for _, set := range serviceWords {
		for _, w := range set.words {
			if hasWordStart(f, []rune(w)) {
				return set.category, true
			}
		}
	}
	return domain.CategoryOther, false
}

// hasWordStart reports whether w starts a word of s (after anything that is
// no letter).
func hasWordStart(s, w []rune) bool {
	for i := 0; i+len(w) <= len(s); i++ {
		if i > 0 && unicode.IsLetter(s[i-1]) {
			continue
		}
		match := true
		for j := range w {
			if s[i+j] != w[j] {
				match = false
				break
			}
		}
		if match {
			return true
		}
	}
	return false
}
