package telegram

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/Octanium91/home-bot-go/internal/domain"
	"github.com/Octanium91/home-bot-go/internal/ocr"
	"github.com/Octanium91/home-bot-go/internal/pdfreceipt"
	"github.com/Octanium91/home-bot-go/internal/pdfreceipt/pdftest"
)

// receipt_upload_test.go covers "📄 Upload receipt": files sent after the
// button are the receipt of a utilities payment because the person said
// so. Every receipt here is invented (internal/pdfreceipt/pdftest).

// plainPage is a page of an invented provider that prints the amount sent
// and a separate commission, no sum of the two, and no word about paying:
// sent on its own it does not look like a payment receipt.
func plainPage(service, amount, fee string) []pdftest.Cell {
	return []pdftest.Cell{
		{X: 20, Y: 400, Text: "DEMO NET"},
		{X: 20, Y: 380, Text: "Документ"},
		{X: 20, Y: 360, Text: "Коли"}, {X: 300, Y: 360, Text: "05/03/2026 10:15"},
		{X: 20, Y: 340, Text: "Послуга"}, {X: 300, Y: 340, Text: service},
		{X: 20, Y: 320, Text: "Нараховано"}, {X: 300, Y: 320, Text: amount + " UAH"},
		{X: 20, Y: 300, Text: "Збір"}, {X: 300, Y: 300, Text: fee + " UAH"},
	}
}

// plainLayout is what a model answers about plainPage when it was not
// asked whether the page is a receipt: the amount and the commission, no
// total.
func plainLayout(paid string) string {
	return `{"issuer": "Demo Net", "labels": [0, 1, 2, 4, 6, 8], "date": {"label": 2, "value": 3},
 "total": null, "amount": {"label": 6, "value": 7}, "fee": {"label": 8, "value": 9},
 "purpose": {"label": 4, "value": 5}, "service": null, "paid": ` + paid + `}`
}

// TestUploadReceiptPDF: a file sent after "Upload receipt" of the /pay
// screen is a receipt without any check (the same file sent on its own is
// turned away), the model that describes its layout is told so, and the
// layout learned reads the next file with no model.
func TestUploadReceiptPDF(t *testing.T) {
	d := newDocBot(t)
	chat := &docChat{layout: plainLayout("105")}
	d.withModel(t, chat)
	file := pdftest.Build(plainPage("ІНТЕРНЕТ", "100,00", "5,00"))

	// On its own: no receipt by its looks, no model asked.
	if card := d.pdfAndRead(t, "doc-0", file); !strings.Contains(card.text, "It does not look like a payment receipt") || chat.calls() != 0 {
		t.Fatalf("a file sent on its own: %q, model calls %d", card.text, chat.calls())
	}

	d.text(t, "/pay")
	d.press(t, d.expectLast(t, "What did you pay?").messageID, cbPay+"util")
	menu := d.expectLast(t, "Which utilities were paid?")
	if got := d.buttonText(t, menu, cbPay+"receipt"); got != "📄 Upload receipt" {
		t.Fatalf("button = %q in %v", got, menu.inlineData())
	}
	d.press(t, menu.messageID, cbPay+"receipt")
	prompt := d.expectLast(t, "📄 Send the receipt: PDF files from the bank or photos, several at once is fine.")
	if d.state(t) != string(stBillReceipt) || !prompt.hasButton(cbPay+"back") || !prompt.hasButton(cbPay+"cancel") {
		t.Fatalf("state %q, buttons %v", d.state(t), prompt.inlineData())
	}

	card := d.pdfAndRead(t, "doc-1", file)
	if !strings.HasPrefix(card.text, "🧾 Bill: 🌐 Internet, ₴105\n") || !strings.Contains(card.text, "For February · paid Mar 5") {
		t.Fatalf("card =\n%s", card.text)
	}
	p := d.lastPhoto(t)
	if !p.AsReceipt || !p.BillPeriod.IsZero() || p.Purpose != domain.PhotoDocument || p.Receipt.Fee != 500 {
		t.Errorf("photo = %+v, receipt %+v", p, p.Receipt)
	}
	if chat.calls() != 1 || chat.asked[0] != "layout" {
		t.Fatalf("the model was asked %v", chat.asked)
	}
	// Told, not asked: no question about what the page is.
	if sys := chat.systems[0]; sys != pdfreceipt.LearnSystemKnown || strings.Contains(sys, `"receipt":`) ||
		!strings.Contains(sys, "says it is the receipt of a payment they made for their home utilities") {
		t.Errorf("instructions of a known receipt:\n%s", sys)
	}
	if read := d.journaled(domain.EntryPhotoRead); len(read) != 2 || read[0]["as_receipt"] != nil || read[1]["as_receipt"] != true {
		t.Errorf("journal = %+v", read)
	}
	// The wait gives way to the card: its receipt can be edited at once.
	d.press(t, card.messageID, photoData("re", p.ID))
	if d.state(t) != string(stBillCategory) {
		t.Fatalf("editing the receipt while the bot waits for more: state %q", d.state(t))
	}
	d.press(t, d.api.last().messageID, cbPay+"cancel")
	d.pressOn(t, d.cardOf(t, menu), cbPay+"receipt")
	prompt = d.api.last()
	d.pdfAndRead(t, "doc-1b", file)
	// The wait goes on (the next file may follow): the prompt offers the end.
	d.api.mu.Lock()
	markups := append([]sentMessage(nil), d.api.markups...)
	d.api.mu.Unlock()
	if n := len(markups); d.state(t) != string(stBillReceipt) || n == 0 || markups[n-1].messageID != prompt.messageID || !markups[n-1].hasButton(cbPay+"done") {
		t.Fatalf("state %q, keyboards %+v", d.state(t), markups)
	}
	d.press(t, prompt.messageID, cbPay+"done")
	d.expectLast(t, "📄 Got it. Check each receipt on its card and save it there.")
	if d.state(t) != "" {
		t.Errorf("state after the end = %q", d.state(t))
	}

	// The layout is the home's now: the next file needs no button, no model.
	next := pdftest.Build(plainPage("ІНТЕРНЕТ", "200,00", "0,00"))
	if card = d.pdfAndRead(t, "doc-2", next); !strings.HasPrefix(card.text, "🧾 Bill: 🌐 Internet, ₴200\n") || chat.calls() != 1 || d.lastPhoto(t).AsReceipt {
		t.Errorf("the next file: %q, model calls %d", card.text, chat.calls())
	}
}

// TestUploadReceiptNotRefused: a model cannot turn a file away that was
// sent as a receipt: an answer that calls it none is as invalid as any
// other that makes no sense, and nothing is learned.
func TestUploadReceiptNotRefused(t *testing.T) {
	d := newDocBot(t)
	chat := &docChat{layout: `{"receipt": false, "issuer": "Demo Net", "labels": null, "paid": 105}`}
	d.withModel(t, chat)
	d.text(t, "/pay")
	d.press(t, d.api.last().messageID, cbPay+"receipt")
	card := d.pdfAndRead(t, "doc-1", pdftest.Build(plainPage("ІНТЕРНЕТ", "100,00", "5,00")))
	want := "📄 Could not read a bill from this file.\nI do not know receipts of this kind yet.\nWhy:\n• ☁️ Google: the answer made no sense\nRecord the bill with /pay."
	if card.text != want {
		t.Errorf("card =\n%s", card.text)
	}
	discarded := d.journaled(domain.EntryReceiptTemplateDiscarded)
	rows, _ := d.receipts.Templates(context.Background(), d.user(t).ID)
	if len(rows) != 0 || len(discarded) != 1 || !strings.Contains(discarded[0]["reason"].(string), "a known receipt called no receipt") {
		t.Errorf("templates %d, discarded %+v", len(rows), discarded)
	}
}

// TestUploadReceiptMonth: the month of the reminder (or the one picked in
// the bill dialogue) wins over the month before the payment date, for the
// files sent together as for one; "Back" returns to the amount of the
// bill.
func TestUploadReceiptMonth(t *testing.T) {
	d := newKnowingBot(t)
	if err := d.Send(context.Background(), tgChat, "🧾 The utilities for January", [][]domain.InlineButton{
		{{Text: "Upload", Data: domain.CBUtilReceipt + "2026-01"}},
	}); err != nil {
		t.Fatal(err)
	}
	reminder := d.api.last()
	d.pressOn(t, reminder, domain.CBUtilReceipt+"2026-01")
	d.expectLast(t, "📄 Send the receipt of the utilities for January: PDF files from the bank or photos, several at once is fine.")
	if d.state(t) != string(stBillReceipt) {
		t.Fatalf("state = %q", d.state(t))
	}

	// Two files of one message: one bill, for January.
	d.pdf(t, "doc-a", "group-1", pdftest.Build(pdftest.OtherPage(bankPay("ГАЗ", "1 000,00", "1 000,00", "0,00"))))
	progress := d.api.last()
	d.pdf(t, "doc-b", "group-1", pdftest.Build(pdftest.OtherPage(bankPay("ВИВIЗ СМIТТЯ", "110,00", "100,00", "10,00"))))
	d.later(albumSettle + time.Second)
	d.readPhotos()
	card := d.cardOf(t, progress)
	for _, want := range []string{"🧾 Bill for January: ₴1,110 · paid Mar 5\n", "📎 Put together from 2 files."} {
		if !strings.Contains(card.text, want) {
			t.Errorf("card lacks %q:\n%s", want, card.text)
		}
	}
	lead := d.storedPhoto(t, 1)
	if !lead.AsReceipt || lead.BillPeriod != period(time.January) || !d.storedPhoto(t, 2).AsReceipt {
		t.Fatalf("lead = %+v", lead)
	}
	d.press(t, card.messageID, photoData("rs", lead.ID))
	if pays := d.payments(t); len(pays) != 1 || pays[0].Amount != 111000 || pays[0].Period != period(time.January) {
		t.Fatalf("payments = %+v", pays)
	}

	// The same bill again: recorded already, as for any receipt.
	again := d.pdfAndRead(t, "doc-c", pdftest.Build(
		pdftest.OtherPage(bankPay("ГАЗ", "1 000,00", "1 000,00", "0,00")),
		pdftest.OtherPage(bankPay("ВИВIЗ СМIТТЯ", "110,00", "100,00", "10,00"))))
	if !strings.Contains(again.text, "🤔 Already recorded for January: ") {
		t.Errorf("the second card =\n%s", again.text)
	}

	// Back: the amount of the bill of the reminder, as "Paid, record it".
	d.pressOn(t, reminder, domain.CBUtilReceipt+"2026-01")
	d.pressOn(t, d.api.last(), cbPay+"back")
	amount := d.expectLast(t, "🧾 Utilities (one sum): the bill for January")
	if d.state(t) != string(stBillAmount) || !amount.hasButton(cbPay+"upload") {
		t.Fatalf("state %q, buttons %v", d.state(t), amount.inlineData())
	}

	// The month picked at the amount step goes with the files too.
	d.pressOn(t, amount, cbPay+"per:2026-03")
	d.pressOn(t, d.api.last(), cbPay+"upload")
	d.expectLast(t, "📄 Send the receipt of the utilities for March:")
	d.pdfAndRead(t, "doc-d", pdftest.Build(pdftest.OtherPage(bankPay("ІНТЕРНЕТ", "300,00", "300,00", "0,00"))))
	if p := d.lastPhoto(t); p.BillPeriod != period(time.March) || p.Receipt == nil || p.Receipt.Period != "2026-03" {
		t.Errorf("photo = %+v, receipt %+v", p, p.Receipt)
	}

	// From the utilities of /pay "Back" is that screen again, and nothing
	// waits.
	d.text(t, "/pay")
	d.press(t, d.api.last().messageID, cbPay+"util")
	d.press(t, d.api.last().messageID, cbPay+"receipt")
	d.pressOn(t, d.api.last(), cbPay+"back")
	d.expectLast(t, "Which utilities were paid?")
	if d.state(t) != "" {
		t.Errorf("state after Back = %q", d.state(t))
	}
	// A stale button of the dialogue does nothing.
	d.pressOn(t, amount, cbPay+"upload")
	if d.state(t) != "" {
		t.Errorf("a stale Upload started %q", d.state(t))
	}
}

// TestUploadReceiptExpires: the button is forgotten half an hour after it
// (after the latest file): what comes then is an ordinary file, checked as
// any other. Text sent while the bot waits repeats what it waits for.
func TestUploadReceiptExpires(t *testing.T) {
	d := newDocBot(t)
	chat := &docChat{layout: plainLayout("105")}
	d.withModel(t, chat)
	d.text(t, "/pay")
	d.press(t, d.api.last().messageID, cbPay+"receipt")
	d.text(t, "hello")
	if m := d.expectLast(t, "📄 Send the receipt: PDF files"); d.state(t) != string(stBillReceipt) || !m.hasButton(cbPay+"cancel") {
		t.Fatalf("state %q after text", d.state(t))
	}
	d.later(receiptWait + time.Minute)
	card := d.pdfAndRead(t, "doc-1", pdftest.Build(plainPage("ІНТЕРНЕТ", "100,00", "5,00")))
	if !strings.Contains(card.text, "It does not look like a payment receipt") || d.lastPhoto(t).AsReceipt || d.state(t) != "" || chat.calls() != 0 {
		t.Errorf("a late file: %q, photo %+v, state %q", card.text, d.lastPhoto(t), d.state(t))
	}
}

// TestUploadReceiptPhoto: a photo sent after "Upload receipt" is read as a
// receipt whatever the reader calls it (the reader is told what it is and
// nothing about meters), for the month chosen; one nobody could read does
// not ask for a meter.
func TestUploadReceiptPhoto(t *testing.T) {
	tb := newTestBot(t)
	onboardWithoutInverter(t, tb)
	amount := 250.0
	readers := setupReaders(t, tb, &ocr.Extraction{Kind: ocr.KindUnknown, Amount: &amount, Confidence: 0.9}, nil, false)
	if err := tb.Send(context.Background(), tgChat, "🧾 The utilities for January", [][]domain.InlineButton{
		{{Text: "Upload", Data: domain.CBUtilReceipt + "2026-01"}},
	}); err != nil {
		t.Fatal(err)
	}
	tb.pressOn(t, tb.api.last(), domain.CBUtilReceipt+"2026-01")
	card := tb.photoAndRead(t, "photo-1", "")
	if !strings.HasPrefix(card.text, "🧾 Bill: ") || !strings.Contains(card.text, "₴250") || !strings.Contains(card.text, "For January") {
		t.Fatalf("card =\n%s", card.text)
	}
	if got := readers.ollama.got; !got.Receipt || got.Meter {
		t.Errorf("request = %+v", got)
	}
	if p := tb.lastPhoto(t); !p.AsReceipt || p.Kind != ocr.KindReceipt || p.Purpose != domain.PhotoAuto || p.Receipt.Period != "2026-01" {
		t.Errorf("photo = %+v", p)
	}

	// Nothing to read on it: no meter to pick, no value to type.
	reading := 42.0
	readers.ollama.set(&ocr.Extraction{Kind: ocr.KindMeter, Reading: &reading}, nil)
	card = tb.photoAndRead(t, "photo-2", "")
	if !strings.HasPrefix(card.text, "🧾 Could not read the receipt from this photo.") || !strings.HasSuffix(card.text, "Record the bill with /pay.") {
		t.Errorf("card =\n%s", card.text)
	}
	p := tb.lastPhoto(t)
	for _, data := range card.inlineData() {
		if strings.HasPrefix(data, cbPhoto+"m:") || strings.HasPrefix(data, cbPhoto+"fix:") {
			t.Errorf("a receipt asks for a meter: %v", card.inlineData())
		}
	}
	if p.Value != nil || p.Meter != "" || !card.hasButton(photoData("del", p.ID)) {
		t.Errorf("photo = %+v, buttons %v", p, card.inlineData())
	}
}

// TestLearnedLayoutCommission: a page that prints the amount sent and a
// separate commission is charged their sum. The template is kept only when
// it reads what the model itself read as paid, so a description that takes
// the amount for the total (the commission would be lost) is thrown away,
// as is one whose "paid" leaves the commission out.
func TestLearnedLayoutCommission(t *testing.T) {
	pages, err := pdfreceipt.Text(pdftest.Build(plainPage("ІНТЕРНЕТ", "100,00", "5,00")))
	if err != nil {
		t.Fatal(err)
	}
	tpl, payments, err := learnedLayout(plainLayout("105"), pages, true)
	if err != nil || tpl.Total != nil || tpl.Amount == nil || tpl.Fee == nil || payments[0].Amount != 10500 || payments[0].Fee != 500 {
		t.Fatalf("amount and commission: %+v %+v %v", tpl, payments, err)
	}
	asTotal := strings.Replace(plainLayout("105"), `"total": null, "amount": {"label": 6, "value": 7}`, `"total": {"label": 6, "value": 7}, "amount": null`, 1)
	if _, _, err := learnedLayout(asTotal, pages, true); err == nil || !strings.Contains(err.Error(), "another amount than the model") {
		t.Errorf("the amount taken for the total: %v", err)
	}
	if _, _, err := learnedLayout(plainLayout("100"), pages, true); err == nil {
		t.Error("paid without the commission was accepted")
	}
	// Unknown files are still asked about: no answer, no template.
	if _, _, err := learnedLayout(plainLayout("105"), pages, false); err == nil {
		t.Error("a file nobody vouched for needs the model's word that it is a receipt")
	}
}
