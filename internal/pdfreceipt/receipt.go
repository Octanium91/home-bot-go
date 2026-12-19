package pdfreceipt

import "regexp"

// receipt.go tells a payment receipt from any other PDF file (a brochure, a
// contract, a ticket) before the file is read as a bill or shown to a
// model: the first page of a receipt, the one a layout is learned from,
// prints a date, an amount of money and says in words that it is about a
// payment. The check knows no bank and no layout; whether the payment is
// for a utility is the model's to say when it describes a layout (learn.go).

// printedAmountRe finds an amount of money as a receipt prints it: with its
// cents ("110,00", "1 500.00") or with its currency ("300 грн", "₴300").
var printedAmountRe = regexp.MustCompile(`(?i)(?:^|[^\d.,/:\-])\d{1,3}(?:[ ']?\d{3})*[.,]\d{2}(?:$|[^\d.,/:\-])` +
	`|\d\s*(?:UAH|USD|EUR|грн|₴|\$|€)` +
	`|[₴$€]\s*\d`)

// paymentWords say that a page is about a payment, in Ukrainian, Russian
// and English; each counts at the start of a word, folded.
var paymentWords = foldAll(
	"сума", "суми", "сплач", "сплат", "оплат", "платіж", "платеж", "квитанц", "комісі",
	"сумма", "сумму", "оплач", "комисси",
	"amount", "paid", "payment", "receipt", "fee", "total",
)

// LooksLikeReceipt reports whether the pages start like a payment receipt:
// their first page has a date that exists, an amount of money and a word
// about paying.
func LooksLikeReceipt(pages []Page) bool {
	if len(pages) == 0 {
		return false
	}
	var date, amount, words bool
	for _, line := range pages[0].Lines {
		if !date {
			_, date = dateIn(line)
		}
		amount = amount || printedAmountRe.MatchString(line)
		if !words {
			f := []rune(fold(line) + " ")
			for _, w := range paymentWords {
				if hasWordStart(f, []rune(w)) {
					words = true
					break
				}
			}
		}
		if date && amount && words {
			return true
		}
	}
	return false
}
