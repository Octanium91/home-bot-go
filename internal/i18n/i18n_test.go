package i18n

import (
	"regexp"
	"strings"
	"testing"

	"github.com/Octanium91/home-bot-go/internal/domain"
)

// TestCatalogsComplete guarantees that every message id exists in all three
// languages so that no user ever sees a raw id.
func TestCatalogsComplete(t *testing.T) {
	tr, err := New()
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	en := tr.Keys(domain.LangEN)
	if len(en) == 0 {
		t.Fatalf("no English keys loaded")
	}
	for _, lang := range domain.Languages {
		if lang == domain.LangEN {
			continue
		}
		for _, k := range en {
			if !tr.Has(lang, k) {
				t.Errorf("%s: missing translation for %q", lang, k)
			}
		}
		for _, k := range tr.Keys(lang) {
			if !tr.Has(domain.LangEN, k) {
				t.Errorf("%s: key %q has no English counterpart", lang, k)
			}
		}
	}
}

func TestTranslate(t *testing.T) {
	tr, err := New()
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if got := tr.T(domain.LangEN, "core.language_name"); got != "English" {
		t.Errorf("core.language_name = %q", got)
	}
	if got := tr.T(domain.LangUK, "core.language_name"); got != "Українська" {
		t.Errorf("uk core.language_name = %q", got)
	}
	// Missing ids fall back to the id itself instead of panicking.
	if got := tr.T(domain.LangRU, "does.not.exist"); got != "does.not.exist" {
		t.Errorf("missing id fallback = %q", got)
	}
	// Plural forms.
	if got := tr.N(domain.LangEN, "core.days", 1); got != "1 day" {
		t.Errorf("core.days(1) = %q", got)
	}
	if got := tr.N(domain.LangEN, "core.days", 3); got != "3 days" {
		t.Errorf("core.days(3) = %q", got)
	}
	if got := tr.N(domain.LangUK, "core.days", 2); got != "2 дні" {
		t.Errorf("uk core.days(2) = %q", got)
	}
	if got := tr.N(domain.LangRU, "core.days", 5); got != "5 дней" {
		t.Errorf("ru core.days(5) = %q", got)
	}
}

// TestEnglishReminderCountsAreNumberNeutral guards against "reminder 1 days
// before": the reminder offsets are passed to the templates as raw integers
// (0..28), so the English texts must not hard-code the plural.
func TestEnglishReminderCountsAreNumberNeutral(t *testing.T) {
	tr, err := New()
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	cases := []struct {
		id   string
		data map[string]any
	}{
		{"bot.onb.saved_rent", map[string]any{"Rent": "12000.00 UAH", "RentDay": 5, "Remind": 1}},
		{"bot.onb.saved_meters", map[string]any{"Meters": "Gas", "MeterDay": 25, "MeterRmnd": 1}},
		{"bot.settings.rent_line", map[string]any{"Rent": "12000.00 UAH", "RentDay": 5, "RentRemind": 1}},
		{"bot.settings.summary", map[string]any{
			"Language": "English", "Timezone": "Europe/Kyiv", "Location": "Kyiv", "RentLine": "r",
			"MeterDay": 25, "MeterRemind": 1, "NotifyHour": 9, "Inverters": 0,
		}},
		{"bot.settings.rent.title", map[string]any{"Rent": "12000.00 UAH", "Day": 5, "Remind": 1}},
		{"bot.settings.meters.title", map[string]any{"Day": 25, "Remind": 1}},
	}
	for _, c := range cases {
		got := tr.T(domain.LangEN, c.id, c.data)
		if got == c.id {
			t.Errorf("%s: not translated", c.id)
			continue
		}
		if strings.Contains(got, "1 days") {
			t.Errorf("%s: hard-coded plural with count 1: %q", c.id, got)
		}
		if !strings.Contains(got, "1 day(s) before") {
			t.Errorf("%s: expected number-neutral \"day(s) before\", got %q", c.id, got)
		}
	}
}

// TestSlavicAmountExamplesUseComma keeps every uk/ru amount example on the
// locale decimal comma so the user is not shown both "450,50" and "850.50"
// within one language.
func TestSlavicAmountExamplesUseComma(t *testing.T) {
	tr, err := New()
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	dot := regexp.MustCompile(`\d\.\d`)
	comma := regexp.MustCompile(`\d,\d`)
	ids := []string{"bot.onb.rent_amount", "bot.validation.amount", "finance.bill_amount_prompt"}
	for _, lang := range []domain.Language{domain.LangUK, domain.LangRU} {
		for _, id := range ids {
			got := tr.T(lang, id, map[string]any{"Category": "Газ", "Currency": "UAH"})
			if dot.MatchString(got) {
				t.Errorf("%s %s: decimal example uses a dot: %q", lang, id, got)
			}
			if !comma.MatchString(got) {
				t.Errorf("%s %s: expected a comma decimal example, got %q", lang, id, got)
			}
		}
	}
}

// TestSlavicWording pins the gender-neutral and terminology fixes in the
// Ukrainian and Russian catalogues.
func TestSlavicWording(t *testing.T) {
	tr, err := New()
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	// The "paid a different amount" button must not assume a male user.
	for lang, bad := range map[domain.Language][]string{
		domain.LangUK: {"Сплатив", "Сплатила"},
		domain.LangRU: {"Оплатил", "Оплатила"},
	} {
		got := tr.T(lang, "finance.btn_rent_amount")
		for _, b := range bad {
			if strings.Contains(got, b) {
				t.Errorf("%s finance.btn_rent_amount is gendered: %q", lang, got)
			}
		}
	}
	// "serial" in the discovery line is a noun, not a dangling adjective.
	devData := map[string]any{
		"N": 1, "Model": "Deye SUN-6K", "Address": "192.168.1.50:502",
		"Protocol": "Modbus TCP", "Serial": "2712345678", "Watts": 6000,
	}
	for _, lang := range []domain.Language{domain.LangUK, domain.LangRU} {
		got := tr.T(lang, "bot.scan.dev_ok", devData)
		if !strings.Contains(got, "с/н 2712345678") {
			t.Errorf("%s bot.scan.dev_ok = %q, want \"с/н 2712345678\"", lang, got)
		}
		if strings.Contains(got, "серійний 27") || strings.Contains(got, "серийный 27") {
			t.Errorf("%s bot.scan.dev_ok uses a dangling adjective: %q", lang, got)
		}
	}
	// Ukrainian uses one term for "this installation" everywhere.
	for _, id := range []string{"bot.scan.disabled", "bot.err.feature_disabled"} {
		got := tr.T(domain.LangUK, id)
		if strings.Contains(got, "установц") {
			t.Errorf("uk %s uses \"установка\" instead of \"інсталяція\": %q", id, got)
		}
		if !strings.Contains(got, "інсталяції") {
			t.Errorf("uk %s: expected \"інсталяції\", got %q", id, got)
		}
	}
}
