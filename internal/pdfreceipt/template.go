package pdfreceipt

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"
)

// template.go reads receipts by a template: a description of one layout,
// plain data and no code. A layout is told by its labels, the pieces of
// text that are the same on every receipt of the kind (the captions of the
// fields, the headers, the name of the issuer), in the order the page
// places them. A page has the layout only when the labels it carries are
// exactly those, in that order: one missing, one more or two swapped and it
// is another layout (Signature is the hash that says so). Every other piece
// of the page is a value; a field is read from the piece a fixed number of
// pieces after its label.
//
// Each page is one payment. A page that has the layout is still checked:
// a date, a positive amount, a commission that is not negative, a total
// that is the amount plus the commission, a purpose; and the pages of one
// file are one operation, of one day and one currency. Anything else is not
// read at all (ErrValues): nothing is guessed.
//
// Builtin are the layouts the bot knows by itself; the others are learned
// once from a model (learn.go) and kept per home.

// Limits of a template.
const (
	minLabels      = 4
	maxLabels      = 80
	maxLabelRunes  = 120
	maxFieldOffset = 6
	maxNameRunes   = 60
)

// Errors of Template.Parse.
var (
	// ErrLayout: a page does not have the layout of the template.
	ErrLayout = errors.New("pdfreceipt: another layout")
	// ErrValues: the pages have the layout, but what stands where the
	// values should be does not make a payment.
	ErrValues = errors.New("pdfreceipt: the values do not make a payment")
	// ErrTemplate: the template itself is not usable.
	ErrTemplate = errors.New("pdfreceipt: invalid template")
)

// Field tells where a value is: Offset pieces after the label Labels[Label].
type Field struct {
	Label  int `json:"label"`
	Offset int `json:"offset"`
}

// Template describes one layout of receipts.
type Template struct {
	// Name is the issuer, for people ("Testbank").
	Name string `json:"name"`
	// Labels are the fixed pieces of a page, in its order, as printed.
	Labels []string `json:"labels"`
	// Date and Purpose are required (Purpose may be left out when Service
	// names what every receipt of the layout is for); of Total (what was
	// paid, the commission included), Amount (what the provider got) and
	// Fee (the commission) at least Total or Amount.
	Date    *Field `json:"date,omitempty"`
	Purpose *Field `json:"purpose,omitempty"`
	Total   *Field `json:"total,omitempty"`
	Amount  *Field `json:"amount,omitempty"`
	Fee     *Field `json:"fee,omitempty"`
	// Service is the service of a layout that prints no purpose (the
	// receipt of one provider).
	Service string `json:"service,omitempty"`
}

// privatBank is Testbank's "Квитанція електронна" (Testbank Online): the payer
// and the recipient side by side, then the payment.
var privatBank = Template{
	Name: "Testbank",
	Labels: []string{
		"Квитанція електронна",
		"Платник", "Отримувач",
		"Банк-еквайр", "Код отримувача",
		"АТ КБ Тестбанк",
		"Термінал", "Код діяльності",
		"ID платежу", "Рахунок отримувача",
		"Унікальний номер платіжного інструмента", "Унікальний ідентифікатор отримувача",
		"Платіж", "Загальна сума",
		"Призначення платежу",
		"Сума платежу",
		"Сума комісії",
		"Дата та час операції",
	},
	Total:   &Field{Label: 13, Offset: 1},
	Purpose: &Field{Label: 14, Offset: 1},
	Amount:  &Field{Label: 15, Offset: 1},
	Fee:     &Field{Label: 16, Offset: 1},
	Date:    &Field{Label: 17, Offset: 1},
}

// Builtin are the layouts the bot reads without having learned them.
var Builtin = []*Template{&privatBank}

// Check reports whether the template is usable (ErrTemplate otherwise).
func (t *Template) Check() error {
	bad := func(format string, args ...any) error {
		return fmt.Errorf("%w: %s", ErrTemplate, fmt.Sprintf(format, args...))
	}
	if n := len(t.Labels); n < minLabels || n > maxLabels {
		return bad("%d labels", n)
	}
	if utf8.RuneCountInString(t.Name) > maxNameRunes || utf8.RuneCountInString(t.Service) > maxServiceRunes {
		return bad("a name too long")
	}
	for _, l := range t.Labels {
		if n := utf8.RuneCountInString(l); strings.TrimSpace(l) == "" || n > maxLabelRunes || strings.ContainsAny(l, "\n\t") {
			return bad("a label empty or too long")
		}
	}
	for _, f := range []*Field{t.Date, t.Purpose, t.Total, t.Amount, t.Fee} {
		if f != nil && (f.Label < 0 || f.Label >= len(t.Labels) || f.Offset < 1 || f.Offset > maxFieldOffset) {
			return bad("field at label %d, offset %d", f.Label, f.Offset)
		}
	}
	switch {
	case t.Date == nil:
		return bad("no date")
	case t.Total == nil && t.Amount == nil:
		return bad("no amount")
	case t.Purpose == nil && strings.TrimSpace(t.Service) == "":
		return bad("no purpose")
	}
	return nil
}

// Signature identifies the layout: a hash of the labels in their order,
// folded (the look-alike letters and the capitals do not count).
func (t *Template) Signature() string {
	sum := sha256.Sum256([]byte(strings.Join(t.folded(), "\n")))
	return hex.EncodeToString(sum[:16])
}

func (t *Template) folded() []string {
	out := make([]string, len(t.Labels))
	for i, l := range t.Labels {
		out[i] = ServiceKey(l)
	}
	return out
}

// positions finds the labels on a page: where each of them is among the
// lines. ok is false unless the lines that are labels of the template are
// all of them, once each and in order.
func (t *Template) positions(lines []string) (pos []int, ok bool) {
	labels := t.folded()
	known := make(map[string]bool, len(labels))
	for _, l := range labels {
		known[l] = true
	}
	pos = make([]int, 0, len(labels))
	for i, line := range lines {
		f := ServiceKey(line)
		if !known[f] {
			continue
		}
		if len(pos) == len(labels) || labels[len(pos)] != f {
			return nil, false
		}
		pos = append(pos, i)
	}
	return pos, len(pos) == len(labels)
}

// Match reports whether every page has the layout of the template.
func (t *Template) Match(pages []Page) bool {
	if len(pages) == 0 || t.Check() != nil {
		return false
	}
	for _, p := range pages {
		if _, ok := t.positions(p.Lines); !ok {
			return false
		}
	}
	return true
}

// Parse reads the pages, one payment each: ErrLayout when a page has
// another layout, ErrValues when the values of a page (or the pages
// together) do not make a payment.
func (t *Template) Parse(pages []Page) ([]Payment, error) {
	if err := t.Check(); err != nil {
		return nil, err
	}
	if len(pages) == 0 {
		return nil, ErrLayout
	}
	payments := make([]Payment, 0, len(pages))
	for i, page := range pages {
		pos, ok := t.positions(page.Lines)
		if !ok {
			return nil, fmt.Errorf("%w: page %d", ErrLayout, i+1)
		}
		p, err := t.payment(page.Lines, pos)
		if err != nil {
			return nil, fmt.Errorf("%w: page %d: %s", ErrValues, i+1, err)
		}
		if i > 0 {
			first := payments[0]
			if p.Currency != first.Currency {
				return nil, fmt.Errorf("%w: page %d: another currency", ErrValues, i+1)
			}
			if y, m, d := p.Date.Date(); first.Date.Year() != y || first.Date.Month() != m || first.Date.Day() != d {
				return nil, fmt.Errorf("%w: page %d: another day", ErrValues, i+1)
			}
		}
		payments = append(payments, p)
	}
	return payments, nil
}

// payment reads the values of one page whose labels are at pos.
func (t *Template) payment(lines []string, pos []int) (Payment, error) {
	labelAt := make(map[int]bool, len(pos))
	for _, i := range pos {
		labelAt[i] = true
	}
	// value is the piece of a field: never a label, never off the page.
	value := func(f *Field) (string, bool) {
		i := pos[f.Label] + f.Offset
		if i >= len(lines) || labelAt[i] {
			return "", false
		}
		return lines[i], true
	}
	money := func(f *Field, name string) (int64, string, error) {
		line, ok := value(f)
		if !ok {
			return 0, "", errors.New("no " + name)
		}
		minor, cur, ok := moneyLine(line)
		if !ok {
			return 0, "", errors.New(name + " is no amount")
		}
		return minor, cur, nil
	}
	var (
		p                  Payment
		total, amount, fee int64
		err                error
	)
	if t.Total != nil {
		if total, p.Currency, err = money(t.Total, "total"); err != nil {
			return p, err
		}
	}
	if t.Amount != nil {
		var cur string
		if amount, cur, err = money(t.Amount, "amount"); err != nil {
			return p, err
		}
		if t.Total == nil {
			p.Currency = cur
		} else if cur != p.Currency {
			return p, errors.New("two currencies")
		}
	}
	if t.Fee != nil {
		if fee, _, err = money(t.Fee, "commission"); err != nil {
			return p, err
		}
	}
	switch {
	case t.Total != nil && t.Amount != nil && t.Fee != nil:
		if total != amount+fee {
			return p, errors.New("the total is not the amount plus the commission")
		}
	case t.Total != nil && t.Amount != nil:
		fee = total - amount
	case t.Total != nil:
		amount = total - fee
	default:
		total = amount + fee
	}
	if amount <= 0 || fee < 0 || total <= 0 {
		return p, errors.New("no positive amount")
	}
	p.Amount, p.Fee = total, fee

	line, ok := value(t.Date)
	if !ok {
		return p, errors.New("no date")
	}
	if p.Date, ok = dateIn(line); !ok {
		return p, errors.New("the date is no date")
	}

	p.Service = strings.TrimSpace(t.Service)
	if t.Purpose != nil {
		purpose, ok := value(t.Purpose)
		if _, _, isMoney := moneyLine(purpose); !ok || isMoney || strings.TrimSpace(purpose) == "" {
			return p, errors.New("no purpose")
		}
		if p.Service = serviceOf(purpose); p.Service == "" {
			return p, errors.New("no service in the purpose")
		}
	}
	// The utility is told by the service alone: the payer's name is no hint.
	p.Category, p.Known = CategoryOf(p.Service)
	return p, nil
}

// ParseBuiltin reads the pages with the built-in template whose layout
// they have. t is nil when they have none of those layouts; err is
// ErrValues when they have one and still make no payments.
func ParseBuiltin(pages []Page) (payments []Payment, t *Template, err error) {
	for _, t := range Builtin {
		if t.Match(pages) {
			payments, err = t.Parse(pages)
			return payments, t, err
		}
	}
	return nil, nil, nil
}
