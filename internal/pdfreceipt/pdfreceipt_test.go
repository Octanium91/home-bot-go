package pdfreceipt

import (
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Octanium91/home-bot-go/internal/domain"
	"github.com/Octanium91/home-bot-go/internal/pdfreceipt/pdftest"
)

// Every receipt here is invented: the payer, the accounts, the amounts.

func pay(service, total, amount, fee string) pdftest.Payment {
	return pdftest.Payment{Service: service, Total: total, Amount: amount, Fee: fee, When: "09/11/2026 10:15"}
}

func pagesOf(t *testing.T, pages ...[]pdftest.Cell) []Page {
	t.Helper()
	out, err := Text(pdftest.Build(pages...))
	if err != nil {
		t.Fatalf("Text: %v", err)
	}
	return out
}

// TestText: the text comes out piece by piece, top to bottom and left to
// right, with its Cyrillic letters.
func TestText(t *testing.T) {
	pages := pagesOf(t, []pdftest.Cell{
		{X: 20, Y: 50, Text: "Сума платежу"}, {X: 300, Y: 50, Text: "88,40 UAH"},
		{X: 20, Y: 100, Text: "Квитанція електронна"},
		{X: 20, Y: 75, Text: "Їжак ґедзь є"},
	}, []pdftest.Cell{{X: 20, Y: 100, Text: "one"}, {X: 20, Y: 80, Text: "two"}, {X: 20, Y: 60, Text: "three"}})
	want := []string{"Квитанція електронна", "Їжак ґедзь є", "Сума платежу", "88,40 UAH"}
	if len(pages) != 2 || !slices.Equal(pages[0].Lines, want) || !slices.Equal(pages[1].Lines, []string{"one", "two", "three"}) {
		t.Fatalf("pages = %+v", pages)
	}
}

// TestTextErrors: what is no PDF, a PDF without text and a broken one are
// told apart, and none of them panics.
func TestTextErrors(t *testing.T) {
	if _, err := Text([]byte("\xff\xd8\xff\xe0 a photo")); !errors.Is(err, ErrNotPDF) {
		t.Errorf("a photo: %v", err)
	}
	if _, err := Text(pdftest.Build([]pdftest.Cell{})); !errors.Is(err, ErrNoText) {
		t.Errorf("a page without text: %v", err)
	}
	whole := pdftest.Build(pdftest.BankPage(pay("ГАЗ", "1,00", "1,00", "0,00")))
	for _, cut := range []int{20, len(whole) / 2, len(whole) - 30} {
		if _, err := Text(whole[:cut]); err == nil {
			t.Errorf("a file cut at %d was read", cut)
		}
	}
	many := make([][]pdftest.Cell, MaxPages+1)
	for i := range many {
		many[i] = []pdftest.Cell{{X: 1, Y: 1, Text: "x"}}
	}
	if _, err := Text(pdftest.Build(many...)); !errors.Is(err, ErrTooLong) {
		t.Errorf("too many pages: %v", err)
	}
}

// TestBuiltinReceipt: the pages of a bank receipt are its payments: the
// service without the account and the payer, its utility, the total with
// the commission, the day and time.
func TestBuiltinReceipt(t *testing.T) {
	pages := pagesOf(t,
		pdftest.BankPage(pay("ГАЗ ПОСТАЧ", "1 500,25", "1 500,25", "0,00")),
		// A Latin I among the Cyrillic letters, as the bank prints it.
		pdftest.BankPage(pay("ВИВІЗ СМІТТЯ", "93,40", "88,40", "5,00")),
		pdftest.BankPage(pay("ВОДОВІДВЕДЕННЯ", "21,50", "21,50", "0,00")),
		pdftest.BankPage(pay("ЕЛЕКТРОЕНЕРГІЯ", "300,00", "300,00", "0,00")),
		pdftest.BankPage(pay("ПОСЛУГА ХХХ", "10,00", "9,50", "0,50")),
	)
	got, tpl, err := ParseBuiltin(pages)
	if err != nil || tpl == nil || tpl.Name != "Testbank" {
		t.Fatalf("ParseBuiltin: %v %v", tpl, err)
	}
	at := time.Date(2026, 11, 9, 10, 15, 0, 0, time.UTC)
	want := []Payment{
		{Service: "ГАЗ ПОСТАЧ", Category: domain.CategoryGas, Known: true, Amount: 150025, Currency: "UAH", Date: at},
		{Service: "ВИВІЗ СМІТТ", Category: domain.CategoryOther, Known: true, Amount: 9340, Fee: 500, Currency: "UAH", Date: at},
		{Service: "ВОДОВІДВЕДЕННЯ", Category: domain.CategoryWater, Known: true, Amount: 2150, Currency: "UAH", Date: at},
		{Service: "ЕЛЕКТРОЕНЕРГІЯ", Category: domain.CategoryElectricity, Known: true, Amount: 30000, Currency: "UAH", Date: at},
		{Service: "ПОСЛУГА ХХХ", Category: domain.CategoryOther, Amount: 1000, Fee: 50, Currency: "UAH", Date: at},
	}
	if !slices.Equal(got, want) {
		t.Errorf("payments =\n%+v\nwant\n%+v", got, want)
	}
}

// edit returns the page with fn applied to its cells.
func edit(page []pdftest.Cell, fn func(c *pdftest.Cell) bool) []pdftest.Cell {
	var out []pdftest.Cell
	for _, c := range page {
		if fn(&c) {
			out = append(out, c)
		}
	}
	return out
}

// TestBuiltinStrict: a page is read only when it carries every label of
// the layout, in its order, and its values make a payment.
func TestBuiltinStrict(t *testing.T) {
	good := func() []pdftest.Cell { return pdftest.BankPage(pay("ДОСТАВКА ГАЗУ", "93,40", "88,40", "5,00")) }
	layout := map[string][]pdftest.Cell{
		"a label missing": edit(good(), func(c *pdftest.Cell) bool { return c.Text != "Код діяльності" }),
		"labels swapped": edit(good(), func(c *pdftest.Cell) bool {
			switch c.Text {
			case "Сума платежу":
				c.Text = "Сума комісії"
			case "Сума комісії":
				c.Text = "Сума платежу"
			}
			return true
		}),
		"another issuer": edit(good(), func(c *pdftest.Cell) bool {
			if c.Text == "АТ КБ Тестбанк" {
				c.Text = "АТ Інший Банк"
			}
			return true
		}),
		"a label twice":  append(good(), pdftest.Cell{X: 20, Y: 10, Text: "Платіж"}),
		"another layout": pdftest.OtherPage(pay("ГАЗ", "93,40", "88,40", "5,00")),
	}
	for name, page := range layout {
		if _, tpl, err := ParseBuiltin(pagesOf(t, page)); tpl != nil || err != nil {
			t.Errorf("%s: read with %v (%v)", name, tpl, err)
		}
		// One such page among good ones spoils the file.
		if _, tpl, _ := ParseBuiltin(pagesOf(t, good(), page, good())); tpl != nil {
			t.Errorf("%s as the second page: the file was read", name)
		}
	}
	values := map[string][][]pdftest.Cell{
		"the total is not the sum":    {pdftest.BankPage(pay("ГАЗ", "93,40", "88,40", "3,00"))},
		"no amount":                   {pdftest.BankPage(pay("ГАЗ", "0,00", "0,00", "0,00"))},
		"an amount that is no number": {pdftest.BankPage(pay("ГАЗ", "93,40", "abc", "5,00"))},
		"no date":                     {pdftest.BankPage(pdftest.Payment{Service: "ГАЗ", Total: "1,00", Amount: "1,00", Fee: "0,00", When: "yesterday"})},
		"no service": {edit(good(), func(c *pdftest.Cell) bool {
			if strings.HasPrefix(c.Text, "100200") {
				c.Text = "100200"
			}
			return true
		})},
		"two days":        {good(), pdftest.BankPage(pdftest.Payment{Service: "ГАЗ", Total: "1,00", Amount: "1,00", Fee: "0,00", When: "15/12/2026 09:00"})},
		"a value missing": {edit(good(), func(c *pdftest.Cell) bool { return c.Text != "5,00 UAH" })},
	}
	for name, pages := range values {
		got, tpl, err := ParseBuiltin(pagesOf(t, pages...))
		if tpl == nil || !errors.Is(err, ErrValues) || got != nil {
			t.Errorf("%s: %v, template %v, err %v", name, got, tpl != nil, err)
		}
	}
}

// TestSignature: the look-alike letters and the capitals do not make
// another layout; another label, or another order, does.
func TestSignature(t *testing.T) {
	a := &Template{Labels: []string{"Сума платежу", "Сума комісії", "Дата", "Платник"}}
	b := &Template{Labels: []string{"CУМА ПЛАТЕЖУ", "Сума комiсiї", "дата", "Платник"}} // Latin C, i
	c := &Template{Labels: []string{"Сума комісії", "Сума платежу", "Дата", "Платник"}}
	d := &Template{Labels: []string{"Сума платежу", "Сума комісії", "Дата", "Отримувач"}}
	if a.Signature() != b.Signature() || a.Signature() == c.Signature() || a.Signature() == d.Signature() || len(a.Signature()) != 32 {
		t.Errorf("signatures: %s %s %s %s", a.Signature(), b.Signature(), c.Signature(), d.Signature())
	}
}

// otherDraft is what a model answers for a page of pdftest.OtherPage.
const otherDraft = "```json\n" + `{"issuer": "Тестбанк", "labels": [0, 1, 2, 4, 6, 8, 10, 12, 14],
 "date": {"label": 4, "value": 5}, "total": {"label": 14, "value": 15}, "amount": {"label": 10, "value": 11},
 "fee": {"label": 12, "value": 13}, "purpose": {"label": 8, "value": 9}, "service": null, "paid": 93.4}` + "\n```"

// TestLearnTemplate: the model's numbers become a template that reads the
// page it was made from and the next receipts of the layout, and nothing
// else.
func TestLearnTemplate(t *testing.T) {
	first := pagesOf(t, pdftest.OtherPage(pay("ВИВIЗ СМIТТЯ", "93,40", "88,40", "5,00")))
	if text := LearnText(first[0]); !strings.HasPrefix(text, "0: ТЕСТБАНК ОНЛАЙН\n1: Платіжна інструкція\n2: Номер\n3: TB-000001\n") {
		t.Fatalf("LearnText =\n%s", text)
	}
	d, err := ParseDraft(otherDraft)
	if err != nil {
		t.Fatal(err)
	}
	if paid, ok := d.PaidMinor(); !ok || paid != 9340 {
		t.Errorf("paid = %d %v", paid, ok)
	}
	tpl, err := d.Template(first[0])
	if err != nil {
		t.Fatal(err)
	}
	wantLabels := []string{"ТЕСТБАНК ОНЛАЙН", "Платіжна інструкція", "Номер", "Дата операції", "Платник", "Послуга", "Сума", "Комісія банку", "Разом до сплати"}
	if tpl.Name != "Тестбанк" || !slices.Equal(tpl.Labels, wantLabels) || *tpl.Total != (Field{Label: 8, Offset: 1}) || *tpl.Purpose != (Field{Label: 5, Offset: 1}) {
		t.Fatalf("template = %+v", tpl)
	}
	got, err := tpl.Parse(first)
	if err != nil || len(got) != 1 || got[0].Amount != 9340 || got[0].Fee != 500 || got[0].Service != "ВИВІЗ СМІТТЯ" ||
		got[0].Category != domain.CategoryOther || !got[0].Known || got[0].Currency != "UAH" || got[0].Date.Day() != 9 {
		t.Fatalf("the first receipt: %+v %v", got, err)
	}
	next := pagesOf(t,
		pdftest.OtherPage(pdftest.Payment{Service: "ВОДОПОСТАЧАННЯ", Total: "200,00", Amount: "200,00", Fee: "0,00", When: "10.01.2027 08:00"}),
		pdftest.OtherPage(pdftest.Payment{Service: "ІНТЕРНЕТ", Total: "301,00", Amount: "300,00", Fee: "1,00", When: "10.01.2027 08:01"}))
	got, err = tpl.Parse(next)
	if err != nil || len(got) != 2 || got[0].Category != domain.CategoryWater || got[1].Category != domain.CategoryInternet || got[1].Amount != 30100 {
		t.Fatalf("the next receipt: %+v %v", got, err)
	}
	if tpl.Match(pagesOf(t, pdftest.BankPage(pay("ГАЗ", "1,00", "1,00", "0,00")))) {
		t.Error("the template matched another layout")
	}
	if _, err := tpl.Parse(pagesOf(t, pdftest.OtherPage(pay("ГАЗ", "1,00", "1,00", "0,00")), pdftest.BankPage(pay("ГАЗ", "1,00", "1,00", "0,00")))); !errors.Is(err, ErrLayout) {
		t.Errorf("a page of another layout: %v", err)
	}
}

// TestLearnInvalid: an answer that does not describe the page is no
// template.
func TestLearnInvalid(t *testing.T) {
	page := pagesOf(t, pdftest.OtherPage(pay("ГАЗ", "93,40", "88,40", "5,00")))[0]
	for name, reply := range map[string]string{
		"no JSON":                    "I cannot read this.",
		"broken JSON":                `{"labels": [0, 1,`,
		"a label off the page":       `{"labels": [0, 1, 2, 99], "date": {"label": 4, "value": 5}, "total": {"label": 14, "value": 15}, "service": "Gas"}`,
		"a value before its caption": `{"labels": [0, 1, 2, 4, 14], "date": {"label": 4, "value": 3}, "total": {"label": 14, "value": 15}, "service": "Gas"}`,
		"a value that is a label":    `{"labels": [0, 1, 2, 4, 5, 14], "date": {"label": 4, "value": 5}, "total": {"label": 14, "value": 15}, "service": "Gas"}`,
		"no date":                    `{"labels": [0, 1, 2, 4, 14], "total": {"label": 14, "value": 15}, "service": "Gas"}`,
		"no amount":                  `{"labels": [0, 1, 2, 4, 14], "date": {"label": 4, "value": 5}, "service": "Gas"}`,
		"no purpose":                 `{"labels": [0, 1, 2, 4, 14], "date": {"label": 4, "value": 5}, "total": {"label": 14, "value": 15}}`,
		"too few labels":             `{"labels": [4], "date": {"label": 4, "value": 5}, "total": {"label": 14, "value": 15}, "service": "Gas"}`,
		"a value too far":            `{"labels": [0, 1, 2, 4, 14], "date": {"label": 4, "value": 5}, "total": {"label": 2, "value": 15}, "service": "Gas"}`,
	} {
		d, err := ParseDraft(reply)
		if err == nil {
			_, err = d.Template(page)
		}
		if !errors.Is(err, ErrTemplate) {
			t.Errorf("%s: %v", name, err)
		}
	}
	// A layout that prints no purpose is for one service.
	d, _ := ParseDraft(`{"issuer": "Net", "labels": [0, 1, 2, 4, 14], "date": {"label": 4, "value": 5}, "total": {"label": 14, "value": 15}, "service": "Інтернет"}`)
	tpl, err := d.Template(page)
	if err != nil {
		t.Fatal(err)
	}
	got, err := tpl.Parse([]Page{page})
	if err != nil || got[0].Service != "Інтернет" || got[0].Category != domain.CategoryInternet || got[0].Amount != 9340 || got[0].Fee != 0 {
		t.Errorf("one service: %+v %v", got, err)
	}
}

func TestCategoryOf(t *testing.T) {
	for service, want := range map[string]domain.UtilityCategory{
		"ГАЗ ПОСТАЧ": domain.CategoryGas, "ДОСТАВКА ГАЗУ": domain.CategoryGas, "ЕЛЕКТРОЕНЕРГІЯ": domain.CategoryElectricity,
		"ВОДА": domain.CategoryWater, "ВОДОВIДВЕД.": domain.CategoryWater, "ВОДОВІДВЕДЕННЯ": domain.CategoryWater,
		"ВОДОВІДВЕДЕННЯ": domain.CategoryWater, "ВИВІЗ СМІТТЯ": domain.CategoryOther, "ПОСЛУГА ТЕСТ": domain.CategoryOther,
		"Опалення": domain.CategoryHeating, "Интернет": domain.CategoryInternet, "вывоз мусора": domain.CategoryOther,
		"электроэнергия": domain.CategoryElectricity, "Internet 100": domain.CategoryInternet,
	} {
		if got, ok := CategoryOf(service); got != want || !ok {
			t.Errorf("CategoryOf(%q) = %s %v, want %s", service, got, ok, want)
		}
	}
	for _, service := range []string{"МАГАЗИН", "переказ коштів", "", "Проводка"} {
		if got, ok := CategoryOf(service); ok || got != domain.CategoryOther {
			t.Errorf("CategoryOf(%q) = %s %v", service, got, ok)
		}
	}
}

func TestServiceOf(t *testing.T) {
	for purpose, want := range map[string]string{
		"100200 ВИВІЗ СМІТТЯ від ТЕСТЕНКО Т.Т.": "ВИВІЗ СМІТТ",
		"ГАЗ ПОСТАЧ":                          "ГАЗ ПОСТАЧ",
		"12-345/6 100200 Internet від Test":    "Internet",
		"оплата от Тестенко за воду от ТЕСТ":   "оплата от Тестенко за воду",
		"100200": "100200",
	} {
		if got := serviceOf(purpose); got != want {
			t.Errorf("serviceOf(%q) = %q, want %q", purpose, got, want)
		}
	}
	if ServiceKey(" ВИВIЗ   СМIТТ ") != "вивіз сміт"+"т" {
		t.Errorf("ServiceKey = %q", ServiceKey(" ВИВIЗ   СМIТТ "))
	}
}

func TestMoneyAndDates(t *testing.T) {
	for line, want := range map[string]int64{"93,40 UAH": 9340, "7 250,75 UAH": 725075, "1'000.5": 100050, "7 грн": 700, "0,00 UAH": 0} {
		if got, _, ok := moneyLine(line); !ok || got != want {
			t.Errorf("moneyLine(%q) = %d %v", line, got, ok)
		}
	}
	for _, line := range []string{"", "abc", "100200 ГАЗ від ТЕСТ", "UA00"} {
		if _, _, ok := moneyLine(line); ok {
			t.Errorf("moneyLine(%q) read an amount", line)
		}
	}
	if _, cur, _ := moneyLine("5,00 EUR"); cur != "EUR" {
		t.Errorf("currency = %q", cur)
	}
	if d, ok := dateIn("09/11/2026 10:15"); !ok || !d.Equal(time.Date(2026, 11, 9, 10, 15, 0, 0, time.UTC)) {
		t.Errorf("dateIn = %v %v", d, ok)
	}
	if d, ok := dateIn("від 03.01.2027"); !ok || d.Month() != time.January || d.Day() != 3 {
		t.Errorf("dateIn = %v %v", d, ok)
	}
	for _, s := range []string{"31/02/2026", "14/13/2026 10:00", "no date", "01.01.1999"} {
		if _, ok := dateIn(s); ok {
			t.Errorf("dateIn(%q) read a date", s)
		}
	}
}

func TestParseCategories(t *testing.T) {
	got := ParseCategories("Here: {\"0\": \"water\", \"1\": \"Gas\", \"2\": \"utilities\", \"7\": \"gas\", \"x\": \"gas\", \"3\": \"pizza\"}", 4)
	if len(got) != 2 || got[0] != domain.CategoryWater || got[1] != domain.CategoryGas {
		t.Errorf("ParseCategories = %v", got)
	}
	if text := CategoriesText([]string{"А", "Б"}); text != "0: А\n1: Б\n" {
		t.Errorf("CategoriesText = %q", text)
	}
}
