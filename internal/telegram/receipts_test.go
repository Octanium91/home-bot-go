package telegram

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-telegram/bot/models"

	"github.com/Octanium91/home-bot-go/internal/domain"
	"github.com/Octanium91/home-bot-go/internal/ocr"
)

// receipts_test.go covers receipts read from photos: the card of a receipt,
// saving it as one bill or per service, editing it in the bill dialogue,
// several receipts at once, the currency notes and the albums of
// screenshots read as one receipt.

// receiptExt is an electricity receipt for ₴850.50 paid on Mar 5.
func receiptExt() *ocr.Extraction {
	return &ocr.Extraction{Kind: ocr.KindReceipt, Amount: f64(850.5), Currency: "UAH", Date: "2026-03-05", Category: "electricity", Confidence: 0.9}
}

// TestPhotoReceiptSave: a receipt waits on its card, with no dialogue, and
// Save records it with the caption as the note; the copy of the photo goes
// with the save and the buttons are dead afterwards.
func TestPhotoReceiptSave(t *testing.T) {
	tb := newTestBot(t)
	onboardWithoutInverter(t, tb)
	readers := setupOCR(t, tb, receiptExt(), nil)

	card := sendPhotoAndWait(t, tb, "file-42", "March bill", "🧾 Bill:")
	p := tb.lastPhoto(t)
	want := "🧾 Bill: ⚡ Electricity, ₴850.50\n" +
		"For February · paid Mar 5\n" +
		"\n" +
		"Is it right?"
	if card.text != want {
		t.Errorf("card =\n%s\nwant\n%s", card.text, want)
	}
	// Save first, the fixes, another read, then dropping it on its own row.
	if got := strings.Join(card.inlineData(), " "); got != "pho:rs:1 pho:re:1 pho:p:1:2026-03 pho:retry:1 pho:del:1" {
		t.Errorf("card buttons = %s", got)
	}
	if card.hasButton(photoData("ri", p.ID)) || card.hasButton(photoData("ok", p.ID)) {
		t.Errorf("a plain receipt is saved as one bill: %v", card.inlineData())
	}
	if got := readers.ollama.got; len(got.Images) != 1 || string(got.Images[0]) != string(photoBytes) || got.Meter {
		t.Errorf("request = %d images, meter %v", len(got.Images), got.Meter)
	}
	if p.Status != domain.PhotoReview || p.Kind != ocr.KindReceipt || p.Receipt == nil || string(p.Image) != string(photoBytes) {
		t.Fatalf("a receipt waits with its copy: %+v", p)
	}
	if tb.state(t) != "" {
		t.Errorf("the card needs no dialogue: state %q", tb.state(t))
	}

	tb.press(t, card.messageID, photoData("rs", p.ID))
	saved := tb.cardOf(t, card)
	pays := tb.payments(t)
	if saved.text != "✅ Recorded: ⚡ Electricity, ₴850.50\nThe bill for February · paid Mar 5\n📝 Note: March bill" ||
		len(pays) != 1 || !saved.hasButton(cbPay+"undo:"+strconv.FormatInt(pays[0].ID, 10)) {
		t.Errorf("saved card = %q %v", saved.text, saved.inlineData())
	}
	if len(pays) != 1 || pays[0].Source != domain.SourceOCR || pays[0].Amount != 85050 || pays[0].Category != "electricity" ||
		pays[0].Note != "March bill" || pays[0].Period != period(time.February) || pays[0].PaidAt.Day() != 5 {
		t.Fatalf("payments = %+v", pays)
	}
	if p := tb.storedPhoto(t, p.ID); p.Status != domain.PhotoDone || p.Image != nil {
		t.Errorf("a saved receipt drops its copy: %+v", p)
	}
	tb.press(t, card.messageID, photoData("rs", p.ID))
	if got := tb.lastAnswer(); !strings.Contains(got, "Already saved") || len(tb.payments(t)) != 1 {
		t.Errorf("second press: %q, %d payments", got, len(tb.payments(t)))
	}
}

// TestPhotoReceiptsAtOnce: receipts wait on their own cards, any number at
// a time; each card saves its own receipt, once even under a double tap.
func TestPhotoReceiptsAtOnce(t *testing.T) {
	tb := newTestBot(t)
	onboardWithoutInverter(t, tb)
	readers := setupOCR(t, tb, &ocr.Extraction{Kind: ocr.KindReceipt, Amount: f64(10), Currency: "UAH", Category: "gas", Date: "2026-03-05"}, nil)
	first := sendPhotoAndWait(t, tb, "file-a", "", "🧾 Bill: 🔥 Gas, ₴10")
	firstID := tb.lastPhoto(t).ID
	readers.ollama.set(&ocr.Extraction{Kind: ocr.KindReceipt, Amount: f64(20), Currency: "UAH", Category: "electricity", Date: "2026-03-06"}, nil)
	second := sendPhotoAndWait(t, tb, "file-b", "", "🧾 Bill: ⚡ Electricity, ₴20")
	secondID := tb.lastPhoto(t).ID

	tb.press(t, second.messageID, photoData("rs", secondID))
	if c := tb.cardOf(t, second); !strings.HasPrefix(c.text, "✅ Recorded: ⚡ Electricity, ₴20\nThe bill for February · paid Mar 6") {
		t.Fatalf("second card = %q", c.text)
	}
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			tb.handleUpdate(context.Background(), &models.Update{CallbackQuery: &models.CallbackQuery{
				ID:   fmt.Sprintf("tap%d", i),
				From: models.User{ID: tgUser, LanguageCode: "en"},
				Data: photoData("rs", firstID),
				Message: models.MaybeInaccessibleMessage{
					Type:    models.MaybeInaccessibleMessageTypeMessage,
					Message: &models.Message{ID: first.messageID, Chat: models.Chat{ID: tgChat}},
				},
			}})
		}(i)
	}
	close(start)
	wg.Wait()
	pays := tb.payments(t)
	if len(pays) != 2 || pays[0].Amount != 2000 || pays[1].Amount != 1000 || pays[1].Category != "gas" {
		t.Fatalf("payments = %+v", pays)
	}
}

// TestPhotoReceiptForeignCurrency covers a receipt in a currency other than
// the household one: the card says so, Edit goes through the bill dialogue
// in that currency (with buttons to switch it) and saves through the photo,
// so the card cannot save it again; Save stores the next one as it is.
func TestPhotoReceiptForeignCurrency(t *testing.T) {
	tb := newTestBot(t)
	onboardWithoutInverter(t, tb)
	tb.setSettings(t, func(s *domain.HomeSettings) { s.RentCurrency = domain.CurrencyUSD })
	setupOCR(t, tb, &ocr.Extraction{
		Kind: ocr.KindReceipt, Amount: f64(850.5), Currency: "UAH", Date: "2026-03-05", Period: "2026-01",
		Category: "electricity", Confidence: 0.9,
	}, nil)

	card := sendPhotoAndWait(t, tb, "file-usd", "", "🧾 Bill:")
	p := tb.lastPhoto(t)
	for _, want := range []string{"Bill: ⚡ Electricity, ₴850.50", "For January", "💱 Read in UAH, while you usually pay in USD."} {
		if !strings.Contains(card.text, want) {
			t.Errorf("card lacks %q: %q", want, card.text)
		}
	}
	if got := tb.buttonText(t, card, photoData("cur", p.ID, "USD")); got != "💱 It is USD" {
		t.Errorf("currency button = %q", got)
	}

	tb.press(t, card.messageID, photoData("re", p.ID))
	cat := tb.expectLast(t, "Which utility is the bill for")
	if !strings.HasPrefix(cat.text, "✏️ Let's go through the values") || tb.state(t) != string(stBillCategory) {
		t.Fatalf("edit = %q, state %q", cat.text, tb.state(t))
	}
	if c := tb.cardOf(t, card); !c.hasButton(photoData("rs", p.ID)) {
		t.Error("the card keeps its buttons while the receipt is edited")
	}
	tb.press(t, cat.messageID, cbPay+"keep")
	amount := tb.expectLast(t, "⚡ Electricity: the bill for January\n💰 How much did you pay, ₴?")
	if !amount.hasButton(cbPay+"keep") || !amount.hasButton(cbPay+"cur:USD") || amount.hasButton(cbPay+"cur:UAH") {
		t.Fatalf("amount buttons = %v", amount.inlineData())
	}
	tb.press(t, amount.messageID, cbPay+"cur:USD")
	tb.expectLast(t, "⚡ Electricity: the bill for January\n💰 How much did you pay, $?")
	tb.text(t, "22.5")
	date := tb.expectLast(t, "When was $22.50 paid")
	tb.press(t, date.messageID, cbPay+"keep")
	tb.press(t, tb.api.last().messageID, cbPay+"note:skip")
	tb.expectLast(t, "✅ Recorded: ⚡ Electricity, $22.50\nThe bill for January · paid Mar 5")
	if c := tb.cardOf(t, card); !strings.HasPrefix(c.text, "✅ Recorded: ⚡ Electricity, $22.50") || c.markup != nil {
		t.Errorf("card after the dialogue = %q %v", c.text, c.inlineData())
	}
	tb.press(t, card.messageID, photoData("rs", p.ID))
	if got := tb.lastAnswer(); !strings.Contains(got, "Already saved") {
		t.Errorf("Save after the dialogue = %q", got)
	}

	card = sendPhotoAndWait(t, tb, "file-uah", "", "🧾 Bill:")
	tb.press(t, card.messageID, photoData("rs", tb.lastPhoto(t).ID))
	if c := tb.cardOf(t, card); !strings.HasPrefix(c.text, "✅ Recorded: ⚡ Electricity, ₴850.50\nThe bill for January · paid Mar 5") {
		t.Errorf("saved card = %q", c.text)
	}
	// "It is USD": the receipt takes the household currency.
	card = sendPhotoAndWait(t, tb, "file-cur", "", "🧾 Bill:")
	p = tb.lastPhoto(t)
	tb.press(t, card.messageID, photoData("cur", p.ID, "USD"))
	if c := tb.cardOf(t, card); !strings.Contains(c.text, "Bill: ⚡ Electricity, $850.50") || strings.Contains(c.text, "💱") || c.hasButton(photoData("cur", p.ID, "USD")) {
		t.Errorf("card in the household currency = %q %v", c.text, c.inlineData())
	}
	tb.press(t, card.messageID, photoData("cur", p.ID, "XYZ"))
	if got := tb.lastAnswer(); !strings.Contains(got, "pick one") {
		t.Errorf("an unknown currency = %q", got)
	}
	tb.press(t, card.messageID, photoData("rs", p.ID))
	pays := tb.payments(t)
	if len(pays) != 3 || pays[0].Currency != domain.CurrencyUSD || pays[0].Amount != 2250 || pays[0].Source != domain.SourceOCR ||
		pays[1].Currency != domain.CurrencyUAH || pays[1].Amount != 85050 || pays[1].Period != period(time.January) ||
		pays[2].Currency != domain.CurrencyUSD || pays[2].Amount != 85050 {
		t.Fatalf("payments = %+v", pays)
	}
}

// TestPhotoReceiptEdit: an unknown currency and category fall back to the
// household currency (with a note) and "other"; Edit keeps what is right
// and records what was typed.
func TestPhotoReceiptEdit(t *testing.T) {
	tb := newTestBot(t)
	onboardWithoutInverter(t, tb)
	setupOCR(t, tb, &ocr.Extraction{
		Kind: ocr.KindReceipt, Amount: f64(99), Currency: "PLN", Date: "2026-03-05", Category: "weird", Confidence: 0.3,
	}, nil)

	card := sendPhotoAndWait(t, tb, "file-7", "No. 7", "🧾 Bill:")
	for _, want := range []string{"Bill: 📦 Other, ₴99", "Not read for sure", "The receipt is in PLN", "taken as UAH"} {
		if !strings.Contains(card.text, want) {
			t.Errorf("card lacks %q: %q", want, card.text)
		}
	}
	p := tb.lastPhoto(t)
	tb.press(t, card.messageID, photoData("re", p.ID))
	cat := tb.expectLast(t, "Which utility is the bill for")
	if !cat.hasButton(cbPay + "keep") {
		t.Fatalf("category prompt should offer Keep: %v", cat.inlineData())
	}
	tb.press(t, cat.messageID, cbPay+"keep")
	amount := tb.expectLast(t, "📦 Other: the bill for February\n💰 How much did you pay, ₴?")
	keep := false
	for _, r := range amount.markup.(*models.InlineKeyboardMarkup).InlineKeyboard {
		for _, b := range r {
			if b.CallbackData == cbPay+"keep" && strings.Contains(b.Text, "₴99") {
				keep = true
			}
		}
	}
	if !keep {
		t.Fatalf("amount prompt should offer Keep ₴99: %v", amount.inlineData())
	}
	tb.text(t, "120")
	date := tb.expectLast(t, "When was ₴120 paid")
	tb.press(t, date.messageID, cbPay+"keep")
	note := tb.expectLast(t, "Add a note")
	if got := tb.buttonText(t, note, cbPay+"keep"); got != "✔️ Keep: No. 7" {
		t.Errorf("the caption is offered as the note: %q", got)
	}
	tb.press(t, note.messageID, cbPay+"keep")
	tb.expectLast(t, "✅ Recorded: 📦 Other, ₴120\nThe bill for February · paid Mar 5\n📝 Note: No. 7")
	pays := tb.payments(t)
	if len(pays) != 1 || pays[0].Source != domain.SourceOCR || pays[0].Amount != 12000 || pays[0].Category != "other" || pays[0].PaidAt.Day() != 5 || pays[0].Note != "No. 7" {
		t.Fatalf("payments = %+v", pays)
	}
	if p := tb.storedPhoto(t, p.ID); p.Status != domain.PhotoDone {
		t.Errorf("photo after the dialogue = %+v", p)
	}
}

// TestPhotoReceiptEditWaitsForDialogue: Edit does not replace a dialogue in
// progress; a receipt with a misread date is dated today.
func TestPhotoReceiptEditWaitsForDialogue(t *testing.T) {
	tb := newTestBot(t)
	onboardWithoutInverter(t, tb)
	setupOCR(t, tb, &ocr.Extraction{Kind: ocr.KindReceipt, Amount: f64(50), Currency: "UAH", Date: "2019-03-05", Category: "water"}, nil)
	card := sendPhotoAndWait(t, tb, "file-old", "", "paid Mar 10")
	p := tb.lastPhoto(t)

	tb.text(t, "/settings")
	menu := tb.expectLast(t, "Settings")
	tb.press(t, menu.messageID, cbSet+"hour:other")
	tb.press(t, card.messageID, photoData("re", p.ID))
	if got := tb.lastAnswer(); !strings.Contains(got, "finish the current step") || tb.state(t) != string(stSettingsNotifyHour) {
		t.Fatalf("Edit during another dialogue: %q, state %q", got, tb.state(t))
	}
	// A photo meanwhile is stored and the dialogue goes on.
	tb.sendPhoto(t, "file-in-dialogue", "")
	if tb.state(t) != string(stSettingsNotifyHour) || tb.lastPhoto(t).FileID != "file-in-dialogue" {
		t.Errorf("photo in a dialogue: state %q, photo %+v", tb.state(t), tb.lastPhoto(t))
	}
}

// TestPhotoUtilityBillItems: a bill that lists several services is shown
// per service and saved as one bill per service (or as one total).
func TestPhotoUtilityBillItems(t *testing.T) {
	tb := newTestBot(t)
	onboardWithoutInverter(t, tb)
	readers := setupOCR(t, tb, utilityBill(1042.5), nil)

	card := sendPhotoAndWait(t, tb, "file-bill", "", "🧾 Bill for")
	want := "🧾 Bill for ₴1,042.50\n" +
		"• ⚡ Electricity (Електроенергія): ₴512.40\n" +
		"• 💧 Water (Водопостачання): ₴230.10\n" +
		"• 🔥 Gas (Газ): ₴180\n" +
		"• 📦 Other (Вивіз сміття): ₴120\n" +
		"For February · paid Mar 10\n" +
		"\n" +
		"Is it right? Save it per service or as one sum?"
	if card.text != want {
		t.Errorf("card =\n%s\nwant\n%s", card.text, want)
	}
	p := tb.lastPhoto(t)
	for _, d := range []string{photoData("ri", p.ID), photoData("rs", p.ID), photoData("re", p.ID), photoData("del", p.ID)} {
		if !card.hasButton(d) {
			t.Errorf("card lacks %s: %v", d, card.inlineData())
		}
	}
	tb.press(t, card.messageID, photoData("ri", p.ID))
	done := tb.cardOf(t, card)
	if !strings.HasPrefix(done.text, "✅ Recorded per service: ₴1,042.50\n") || !strings.HasSuffix(done.text, "\nFor February · paid Mar 10") ||
		!strings.Contains(done.text, "• 📦 Other (Вивіз сміття): ₴120") {
		t.Errorf("confirmation = %q", done.text)
	}
	pays := tb.payments(t)
	if len(pays) != 4 {
		t.Fatalf("payments = %+v", pays)
	}
	for i, want := range []struct {
		cat    string
		amount int64
		note   string
	}{{"electricity", 51240, "Електроенергія"}, {"water", 23010, "Водопостачання"}, {"gas", 18000, "Газ"}, {"other", 12000, "Вивіз сміття"}} {
		p := pays[i]
		if p.Category != want.cat || p.Amount != want.amount || p.Note != want.note || p.Source != domain.SourceOCR || p.Period != period(time.February) {
			t.Errorf("payment %d = %+v", i, p)
		}
	}
	tb.text(t, "/status")
	if got := tb.api.last().text; !strings.Contains(got, "🧾 Utilities for February: ✅ paid ₴1,042.50") {
		t.Errorf("status:\n%s", got)
	}

	// The same bill as one total; a total that does not match the services
	// is pointed out.
	readers.ollama.set(utilityBill(1100), nil)
	card = sendPhotoAndWait(t, tb, "file-bill2", "", "🧾 Bill for")
	if !strings.Contains(card.text, "The services add up to ₴1,042.50, not ₴1,100") {
		t.Errorf("mismatch not shown: %q", card.text)
	}
	tb.press(t, card.messageID, photoData("rs", tb.lastPhoto(t).ID))
	if c := tb.cardOf(t, card); !strings.HasPrefix(c.text, "✅ Recorded: 🧾 Utilities (one sum), ₴1,100") {
		t.Errorf("saved card = %q", c.text)
	}
	if pays := tb.payments(t); len(pays) != 5 || pays[4].Category != string(domain.CategoryUtilities) || pays[4].Amount != 110000 {
		t.Fatalf("payments = %+v", pays)
	}

	// Services of one utility make a bill of that utility.
	readers.ollama.set(&ocr.Extraction{Kind: ocr.KindReceipt, Currency: "UAH", Category: "utilities", Items: []ocr.Item{
		{Name: "Газопостачання", Category: "gas", Amount: 300}, {Name: "Розподіл газу", Category: "gas", Amount: 95.5},
	}}, nil)
	card = sendPhotoAndWait(t, tb, "file-gas", "", "🧾 Bill for ₴395.50")
	tb.press(t, card.messageID, photoData("rs", tb.lastPhoto(t).ID))
	if pays := tb.payments(t); len(pays) != 6 || pays[5].Category != "gas" || pays[5].Amount != 39550 {
		t.Fatalf("payments = %+v", pays)
	}
}

// TestScreenshotAsFile: an image sent as a file is a photo like any other;
// an image the readers cannot take is refused with a hint, other files are
// ignored (a PDF is read as a bill: documents_test.go).
func TestScreenshotAsFile(t *testing.T) {
	tb := newTestBot(t)
	onboardWithoutInverter(t, tb)
	setupOCR(t, tb, utilityBill(1042.5), nil)
	document := func(mime string) {
		tb.nextMsg++
		tb.handleUpdate(context.Background(), &models.Update{Message: &models.Message{
			ID:       tb.nextMsg,
			From:     &models.User{ID: tgUser, LanguageCode: "en"},
			Chat:     models.Chat{ID: tgChat},
			Document: &models.Document{FileID: "doc-" + mime, FileUniqueID: "u-" + mime, MimeType: mime},
		}})
	}
	before := len(tb.api.all())
	document("application/zip")
	if len(tb.api.all()) != before {
		t.Errorf("an archive is not a photo: %+v", tb.api.last())
	}
	document("image/heic")
	if m := tb.api.last(); !strings.Contains(m.text, "This image format cannot be read") {
		t.Errorf("HEIC = %+v", m)
	}
	document("image/png")
	progress := tb.api.last()
	if progress.replyTo != tb.nextMsg || !strings.Contains(progress.text, "Got the photo") {
		t.Fatalf("screenshot reply = %+v", progress)
	}
	if p := tb.lastPhoto(t); p.FileID != "doc-image/png" || p.FileUniqueID != "u-image/png" {
		t.Errorf("photo = %+v", p)
	}
	tb.readPhotos()
	if c := tb.cardOf(t, progress); !strings.Contains(c.text, "🧾 Bill for") {
		t.Errorf("card = %q", c.text)
	}
}

// --- albums ----------------------------------------------------------------------

// album delivers photos as one album (a Telegram media group): one message
// per photo, all of the same group.
func (tb *testBot) album(t *testing.T, group string, fileIDs ...string) []int {
	t.Helper()
	var ids []int
	for _, id := range fileIDs {
		tb.nextMsg++
		ids = append(ids, tb.nextMsg)
		tb.handleUpdate(context.Background(), &models.Update{Message: &models.Message{
			ID:           tb.nextMsg,
			From:         &models.User{ID: tgUser, LanguageCode: "en"},
			Chat:         models.Chat{ID: tgChat},
			MediaGroupID: group,
			Photo:        []models.PhotoSize{{FileID: id, Width: 800, Height: 600}},
		}})
	}
	return ids
}

// later moves the bot clock on by d.
func (tb *testBot) later(d time.Duration) {
	now := tb.Bot.now().Add(d)
	tb.Bot.now = func() time.Time { return now }
}

// replyTo returns the newest message that replies to message id.
func (tb *testBot) replyTo(t *testing.T, id int) sentMessage {
	t.Helper()
	msgs := tb.api.all()
	for i := len(msgs) - 1; i >= 0; i-- {
		if msgs[i].replyTo == id && !msgs[i].edit {
			return msgs[i]
		}
	}
	t.Fatalf("no reply to message %d", id)
	return sentMessage{}
}

// TestPhotoAlbumReceipt: the screenshots of one bill sent as an album share
// one progress message, are read together once the album is complete and
// give one receipt card; the other photos follow it (saved, read again and
// deleted with it).
func TestPhotoAlbumReceipt(t *testing.T) {
	tb := newTestBot(t)
	onboardWithoutInverter(t, tb)
	readers := setupReaders(t, tb, utilityBill(1042.5), nil, true)

	ids := tb.album(t, "album-1", "shot-1", "shot-2", "shot-3")
	progress := tb.replyTo(t, ids[0])
	for _, id := range ids[1:] {
		for _, m := range tb.api.all() {
			if m.replyTo == id {
				t.Errorf("photo %d got a message of its own: %+v", id, m)
			}
		}
	}
	if c := tb.cardOf(t, progress); c.text != "📷 Got 3 photos, reading…" {
		t.Errorf("album progress = %q", c.text)
	}
	tb.readPhotos()
	if readers.ollama.callCount() != 0 {
		t.Fatal("the album is read once it is complete")
	}
	tb.later(albumSettle + time.Second)
	tb.readPhotos()
	if n := readers.ollama.callCount(); n != 1 || len(readers.ollama.got.Images) != 3 || readers.ollama.got.Meter {
		t.Fatalf("Ollama asked %d times, last with %d images", n, len(readers.ollama.got.Images))
	}
	card := tb.cardOf(t, progress)
	if !strings.HasPrefix(card.text, "🧾 Bill for") || !strings.Contains(card.text, "📎 Put together from 3 photos.") {
		t.Fatalf("album card = %q", card.text)
	}
	lead := tb.storedPhoto(t, 1)
	for _, id := range []int64{2, 3} {
		if p := tb.storedPhoto(t, id); p.Status != domain.PhotoDone || p.LeadID != lead.ID || p.GroupID != "album-1" {
			t.Errorf("album photo %d = %+v", id, p)
		}
	}
	if lead.Receipt == nil || lead.Receipt.Photos != 3 || lead.ReplyID != progress.messageID {
		t.Fatalf("lead = %+v", lead)
	}

	// A second opinion that sees a meter keeps the receipt and says so.
	tb.press(t, card.messageID, photoData("gemini", lead.ID))
	readers.gemini.set(meterExt(42, domain.MeterGas), nil)
	tb.readPhotos()
	if readers.gemini.callCount() != 0 {
		t.Fatal("the album is released once all of it is queued again")
	}
	tb.later(2 * time.Second)
	tb.readPhotos()
	kept := tb.cardOf(t, card)
	if !strings.HasPrefix(kept.text, "🧾 Bill for") || !strings.Contains(kept.text, "• ☁️ Google: found no receipt") {
		t.Fatalf("card after a second opinion that saw a meter = %q", kept.text)
	}

	// Gemini reads the whole album again.
	tb.press(t, card.messageID, photoData("gemini", lead.ID))
	readers.gemini.set(utilityBill(1042.5), nil)
	tb.later(2 * time.Second)
	tb.readPhotos()
	if len(readers.gemini.got.Images) != 3 || !strings.HasPrefix(tb.cardOf(t, card).text, "🧾 Bill for") {
		t.Fatalf("Gemini got %d images, card %q", len(readers.gemini.got.Images), tb.cardOf(t, card).text)
	}
	for _, id := range []int64{2, 3} {
		if p := tb.storedPhoto(t, id); p.LeadID != lead.ID || p.Status != domain.PhotoDone {
			t.Errorf("album photo %d after the second opinion = %+v", id, p)
		}
	}

	tb.press(t, card.messageID, photoData("ri", lead.ID))
	if pays := tb.payments(t); len(pays) != 4 {
		t.Fatalf("payments = %+v", pays)
	}
	for _, id := range []int64{1, 2, 3} {
		if p := tb.storedPhoto(t, id); p.Image != nil {
			t.Errorf("photo %d keeps its copy after the save", id)
		}
	}
}

// TestPhotoAlbumDelete: deleting the card of an album deletes its photos.
func TestPhotoAlbumDelete(t *testing.T) {
	tb := newTestBot(t)
	onboardWithoutInverter(t, tb)
	setupOCR(t, tb, utilityBill(1042.5), nil)
	ids := tb.album(t, "album-d", "d-1", "d-2")
	progress := tb.replyTo(t, ids[0])
	tb.later(albumSettle + time.Second)
	tb.readPhotos()
	tb.press(t, progress.messageID, photoData("del", 1))
	tb.db.mu.Lock()
	left := len(tb.db.photos)
	tb.db.mu.Unlock()
	if left != 0 {
		t.Errorf("%d photos left after the album was deleted", left)
	}
}

// TestPhotoAlbumMeters: an album of meter photos read together yields no
// receipt, so every photo is read on its own and gets its own card; an
// album sent in the meter dialogue is read photo by photo right away.
func TestPhotoAlbumMeters(t *testing.T) {
	tb := newTestBot(t)
	onboardWithoutInverter(t, tb)
	readers := setupOCR(t, tb, meterExt(100, domain.MeterElectricity), nil)

	ids := tb.album(t, "album-m", "m-1", "m-2")
	progress := tb.replyTo(t, ids[0])
	tb.later(albumSettle + time.Second)
	tb.readPhotos()
	if n := readers.ollama.callCount(); n != 3 {
		t.Fatalf("Ollama asked %d times, want the album once and each photo once", n)
	}
	if c := tb.cardOf(t, progress); !strings.HasPrefix(c.text, "⚡ Electricity · March\nIn the photo: 100") {
		t.Errorf("first card = %q", c.text)
	}
	if c := tb.replyTo(t, ids[1]); !strings.HasPrefix(c.text, "⚡ Electricity · March\nIn the photo: 100") || !c.hasButton(photoData("ok", 2)) {
		t.Errorf("second card = %q %v", c.text, c.inlineData())
	}

	tb.text(t, "/meters")
	tb.album(t, "album-d", "d-1", "d-2")
	tb.later(albumSettle + time.Second)
	calls := readers.ollama.callCount()
	tb.readPhotos()
	if n := readers.ollama.callCount() - calls; n != 2 || !readers.ollama.got.Meter || len(readers.ollama.got.Images) != 1 {
		t.Errorf("meter dialogue album: %d reads, meter %v", n, readers.ollama.got.Meter)
	}
}

// TestPhotoAlbumInParallel: the photos of an album arrive as updates handled
// in parallel and still share one progress message.
func TestPhotoAlbumInParallel(t *testing.T) {
	tb := newTestBot(t)
	onboardWithoutInverter(t, tb)
	setupOCR(t, tb, utilityBill(1042.5), nil)
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := 1; i <= 4; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			tb.handleUpdate(context.Background(), &models.Update{Message: &models.Message{
				ID:           1000 + i,
				From:         &models.User{ID: tgUser, LanguageCode: "en"},
				Chat:         models.Chat{ID: tgChat},
				MediaGroupID: "album-p",
				Photo:        []models.PhotoSize{{FileID: fmt.Sprintf("p-%d", i), Width: 800, Height: 600}},
			}})
		}(i)
	}
	close(start)
	wg.Wait()
	var progress []sentMessage
	for _, m := range tb.api.all() {
		if !m.edit && m.replyTo > 1000 {
			progress = append(progress, m)
		}
	}
	if len(progress) != 1 {
		t.Fatalf("%d progress messages for one album: %+v", len(progress), progress)
	}
	if c := tb.cardOf(t, progress[0]); c.text != "📷 Got 4 photos, reading…" {
		t.Errorf("album progress = %q", c.text)
	}
	tb.later(albumSettle + time.Second)
	tb.readPhotos()
	if c := tb.cardOf(t, progress[0]); !strings.Contains(c.text, "📎 Put together from 4 photos.") {
		t.Errorf("album card = %q", c.text)
	}
}

// TestPhotoReceiptEditWhileReadingAgain: a receipt read again while its
// edit is open keeps the dialogue at its last step; the bill is saved once
// the photo is back.
func TestPhotoReceiptEditWhileReadingAgain(t *testing.T) {
	tb := newTestBot(t)
	onboardWithoutInverter(t, tb)
	readers := setupReaders(t, tb, receiptExt(), nil, true)
	card := sendPhotoAndWait(t, tb, "file-r", "", "🧾 Bill:")
	p := tb.lastPhoto(t)

	tb.press(t, card.messageID, photoData("re", p.ID))
	tb.press(t, tb.api.last().messageID, cbPay+"keep")
	tb.text(t, "900")
	tb.press(t, tb.api.last().messageID, cbPay+"keep")
	note := tb.api.last()
	tb.press(t, card.messageID, photoData("gemini", p.ID))
	tb.press(t, note.messageID, cbPay+"note:skip")
	if got := tb.lastAnswer(); !strings.Contains(got, "being read again") {
		t.Errorf("answer = %q", got)
	}
	if tb.state(t) != string(stBillNote) || len(tb.payments(t)) != 0 {
		t.Fatalf("state %q, %d payments", tb.state(t), len(tb.payments(t)))
	}
	readers.gemini.set(receiptExt(), nil)
	tb.readPhotos()
	tb.press(t, note.messageID, cbPay+"note:skip")
	tb.expectLast(t, "✅ Recorded: ⚡ Electricity, ₴900")
	if pays := tb.payments(t); len(pays) != 1 || pays[0].Amount != 90000 || tb.state(t) != "" {
		t.Fatalf("payments = %+v, state %q", pays, tb.state(t))
	}
	if c := tb.cardOf(t, card); !strings.HasPrefix(c.text, "✅ Recorded: ⚡ Electricity, ₴900") {
		t.Errorf("card = %q", c.text)
	}
}

// TestPhotoInRemovedDialogue: a photo sent while the stored dialogue is one
// this version no longer has is still stored.
func TestPhotoInRemovedDialogue(t *testing.T) {
	tb := newTestBot(t)
	onboardWithoutInverter(t, tb)
	setupOCR(t, tb, receiptExt(), nil)
	uid := tb.user(t).ID
	tb.db.mu.Lock()
	tb.db.dialogs[uid] = &domain.DialogState{UserID: uid, State: "ocr_confirm", Data: map[string]any{"ocr_msg": 7}}
	tb.db.mu.Unlock()
	tb.photo(t, "file-late", "")
	if _, ok := tb.api.find("Cancelled"); !ok || tb.lastPhoto(t).FileID != "file-late" || tb.state(t) != "" {
		t.Errorf("photo in a removed dialogue: messages %+v", tb.api.all())
	}
}

// TestPhotoAlbumLatePage: a page of an album that comes after the album was
// read as one receipt follows that receipt instead of making a receipt of its
// own, and reading the receipt again takes it in.
func TestPhotoAlbumLatePage(t *testing.T) {
	tb := newTestBot(t)
	onboardWithoutInverter(t, tb)
	readers := setupReaders(t, tb, utilityBill(1042.5), nil, true)
	ids := tb.album(t, "album-1", "shot-1", "shot-2")
	progress := tb.replyTo(t, ids[0])
	tb.later(albumSettle + time.Second)
	tb.readPhotos()
	if card := tb.cardOf(t, progress); !strings.Contains(card.text, "Put together from 2 photos") {
		t.Fatalf("album card = %q", card.text)
	}
	lead := tb.storedPhoto(t, 1)
	if lead.Receipt == nil || lead.Receipt.Photos != 2 {
		t.Fatalf("lead = %+v", lead)
	}

	late := tb.album(t, "album-1", "shot-3")
	lateMsg := tb.replyTo(t, late[0])
	if !strings.HasPrefix(lateMsg.text, "📎 This page came after the others.") || !lateMsg.hasButton(photoData("retry", lead.ID)) {
		t.Errorf("reply to the late page = %q %v", lateMsg.text, lateMsg.inlineData())
	}
	if p := tb.storedPhoto(t, 3); p.Status != domain.PhotoDone || p.LeadID != lead.ID {
		t.Fatalf("late page = %+v", p)
	}
	tb.later(albumSettle + time.Second)
	tb.readPhotos()
	if n := readers.ollama.callCount(); n != 1 {
		t.Errorf("the late page was read on its own: %d reads", n)
	}

	// Its button reads the receipt again, the late page with it; the card
	// is where the button was pressed.
	tb.press(t, lateMsg.messageID, photoData("retry", lead.ID))
	tb.later(2 * time.Second)
	tb.readPhotos()
	if len(readers.ollama.got.Images) != 3 || !strings.Contains(tb.cardOf(t, lateMsg).text, "Put together from 3 photos") {
		t.Errorf("read again with %d images, card %q", len(readers.ollama.got.Images), tb.cardOf(t, lateMsg).text)
	}
}
