package telegram

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"

	"github.com/Octanium91/home-bot-go/internal/domain"
	"github.com/Octanium91/home-bot-go/internal/llm"
	"github.com/Octanium91/home-bot-go/internal/ocr"
	"github.com/Octanium91/home-bot-go/internal/pdfreceipt"
	"github.com/Octanium91/home-bot-go/internal/pdfreceipt/pdftest"
	"github.com/Octanium91/home-bot-go/internal/service"
)

// documents_test.go covers the PDF receipts: read by the bot itself into
// the card of a receipt, several files as one bill, a file that is no
// payment receipt turned away, a layout learned from a model once and read
// without one afterwards, the utilities of services remembered. Every
// receipt is invented, its bank included (internal/pdfreceipt/pdftest).

// --- fakes -----------------------------------------------------------------------

// memReceipts is what the homes learned about their receipts, in memory.
type memReceipts struct {
	mu        sync.Mutex
	next      int64
	templates []*domain.ReceiptTemplate
	services  map[int64]map[string]domain.UtilityCategory
	sources   map[string]string
}

func (r *memReceipts) SaveTemplate(_ context.Context, t *domain.ReceiptTemplate) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.templates = slices.DeleteFunc(r.templates, func(q *domain.ReceiptTemplate) bool {
		return q.UserID == t.UserID && q.Signature == t.Signature
	})
	r.next++
	t.ID = r.next
	cp := *t
	r.templates = append(r.templates, &cp)
	return nil
}

func (r *memReceipts) Templates(_ context.Context, userID int64) ([]*domain.ReceiptTemplate, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []*domain.ReceiptTemplate
	for _, t := range r.templates {
		if t.UserID == userID {
			cp := *t
			out = append(out, &cp)
		}
	}
	return out, nil
}

func (r *memReceipts) TemplateUsed(_ context.Context, userID, id int64, at time.Time) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, t := range r.templates {
		if t.UserID == userID && t.ID == id {
			t.Hits++
			t.LastUsedAt = at
			return nil
		}
	}
	return domain.ErrNotFound
}

func (r *memReceipts) DeleteTemplate(_ context.Context, userID, id int64) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	n := len(r.templates)
	r.templates = slices.DeleteFunc(r.templates, func(q *domain.ReceiptTemplate) bool { return q.UserID == userID && q.ID == id })
	if len(r.templates) == n {
		return domain.ErrNotFound
	}
	return nil
}

func (r *memReceipts) Services(_ context.Context, userID int64) (map[string]domain.UtilityCategory, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := map[string]domain.UtilityCategory{}
	for k, v := range r.services[userID] {
		out[k] = v
	}
	return out, nil
}

func (r *memReceipts) SetService(_ context.Context, userID int64, name string, c domain.UtilityCategory, source string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.services == nil {
		r.services, r.sources = map[int64]map[string]domain.UtilityCategory{}, map[string]string{}
	}
	if r.services[userID] == nil {
		r.services[userID] = map[string]domain.UtilityCategory{}
	}
	if source == domain.ServiceFromModel && r.sources[name] == domain.ServiceFromUser {
		return nil
	}
	r.services[userID][name], r.sources[name] = c, source
	return nil
}

// docChat is a model asked about files: it answers the question about a
// layout with layout and the one about services with services, and keeps
// what it was sent.
type docChat struct {
	mu               sync.Mutex
	layout, services string
	err              error
	asked            []string
	sent             []string
	// systems are the instructions of the questions, in their order.
	systems []string
}

func (f *docChat) Name() string  { return ocr.ReaderGemini }
func (f *docChat) Model() string { return "fake-doc-model" }
func (f *docChat) Chat(_ context.Context, msgs []llm.Message, _ []llm.Tool, _ llm.Options) (*llm.Reply, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	answer, what := f.services, "services"
	if strings.Contains(msgs[0].Content, "layout of a payment receipt") {
		answer, what = f.layout, "layout"
	}
	f.asked = append(f.asked, what)
	f.sent = append(f.sent, msgs[len(msgs)-1].Content)
	f.systems = append(f.systems, msgs[0].Content)
	if f.err != nil {
		return nil, f.err
	}
	return &llm.Reply{Message: llm.Message{Role: llm.RoleAssistant, Content: answer}, Usage: llm.Usage{PromptTokens: 100, OutputTokens: 20}}, nil
}

func (f *docChat) calls() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.asked)
}

type docChats struct{ chat *docChat }

func (f docChats) OllamaChat(string, string) llm.Chatter { return f.chat }
func (f docChats) GeminiChat(string, string) llm.Chatter { return f.chat }

// docAPI serves the files of the test by their file id.
type docAPI struct {
	*fakeAPI
	base string
}

func (f *docAPI) GetFile(_ context.Context, p *bot.GetFileParams) (*models.File, error) {
	return &models.File{FileID: p.FileID, FilePath: p.FileID}, nil
}

func (f *docAPI) FileDownloadLink(file *models.File) string { return f.base + "/" + file.FilePath }

// docBot is a test bot with a home, a journal, the store of what is
// learned and files to download.
type docBot struct {
	*testBot
	journal  *memJournal
	receipts *memReceipts
	files    map[string][]byte
}

func newDocBot(t *testing.T) *docBot {
	t.Helper()
	tb := newTestBot(t)
	onboardWithoutInverter(t, tb)
	d := &docBot{testBot: tb, journal: &memJournal{}, receipts: &memReceipts{}, files: map[string][]byte{}}
	tb.deps.Repos.Journal, tb.deps.Repos.Receipts = d.journal, d.receipts
	// The photo service was built before the journal was there.
	tb.deps.Photos = service.NewPhotos(tb.deps.Repos, tb.deps.Meters, tb.deps.Bills)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		data, ok := d.files[strings.TrimPrefix(r.URL.Path, "/")]
		if !ok {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write(data)
	}))
	t.Cleanup(srv.Close)
	tb.Bot.api = &docAPI{fakeAPI: tb.api, base: srv.URL}
	// No photo reader at all, unless a test sets one up.
	tb.setOCR(t, func(o *domain.OCRSettings) { o.OllamaEnabled = false })
	return d
}

// withModel sets Gemini up as a reader and makes it the model asked about
// files.
func (d *docBot) withModel(t *testing.T, chat *docChat) *memAssistantLog {
	t.Helper()
	d.setOCR(t, func(o *domain.OCRSettings) {
		o.GeminiEnabled, o.GeminiKey = true, "AIzaSyTest0123456789abcdefghijklmnopq"
	})
	d.deps.Chats = docChats{chat}
	log := &memAssistantLog{}
	d.deps.Repos.AssistantLog = log
	return log
}

// pdf delivers a PDF file (of the media group, "" for none) and returns the
// id of its message.
func (d *docBot) pdf(t *testing.T, fileID, group string, data []byte) int {
	t.Helper()
	d.files[fileID] = data
	d.nextMsg++
	d.handleUpdate(context.Background(), &models.Update{Message: &models.Message{
		ID:           d.nextMsg,
		From:         &models.User{ID: tgUser, LanguageCode: "en"},
		Chat:         models.Chat{ID: tgChat},
		MediaGroupID: group,
		Document:     &models.Document{FileID: fileID, FileUniqueID: "u-" + fileID, FileName: "receipt.pdf", MimeType: "application/pdf", FileSize: int64(len(data))},
	}})
	return d.nextMsg
}

// pdfAndRead sends one PDF file, runs the worker and returns its card.
func (d *docBot) pdfAndRead(t *testing.T, fileID string, data []byte) sentMessage {
	t.Helper()
	d.pdf(t, fileID, "", data)
	progress := d.api.last()
	if progress.text != "📄 Got the file, reading…" {
		t.Fatalf("progress = %q", progress.text)
	}
	d.readPhotos()
	return d.cardOf(t, progress)
}

// journaled returns the details of the journal entries of a kind.
func (d *docBot) journaled(kind string) []map[string]any {
	d.journal.mu.Lock()
	defer d.journal.mu.Unlock()
	var out []map[string]any
	for _, e := range d.journal.entries {
		if e.Type == kind {
			out = append(out, e.Details)
		}
	}
	return out
}

func bankPay(service, total, amount, fee string) pdftest.Payment {
	return pdftest.Payment{Service: service, Total: total, Amount: amount, Fee: fee, When: "05/03/2026 10:15"}
}

// newKnowingBot is a docBot whose home has learned the layout of
// pdftest.OtherPage before (as "Testbank"): its files are read with no
// model.
func newKnowingBot(t *testing.T) *docBot {
	t.Helper()
	d := newDocBot(t)
	pages, err := pdfreceipt.Text(pdftest.Build(pdftest.OtherPage(bankPay("ГАЗ", "110,00", "100,00", "10,00"))))
	if err != nil {
		t.Fatal(err)
	}
	tpl, _, err := learnedLayout(otherLayout("110"), pages, false)
	if err != nil {
		t.Fatal(err)
	}
	spec, _ := json.Marshal(tpl)
	if err := d.receipts.SaveTemplate(context.Background(), &domain.ReceiptTemplate{
		UserID: d.user(t).ID, Name: tpl.Name, Signature: tpl.Signature(), Spec: spec, Model: "fake-doc-model", CreatedAt: d.now(),
	}); err != nil {
		t.Fatal(err)
	}
	return d
}

// brochure is a PDF file with text that is no payment receipt.
func brochure() []byte {
	return pdftest.Build([]pdftest.Cell{
		{X: 20, Y: 100, Text: "Літня школа програмування"},
		{X: 20, Y: 80, Text: "Початок 01.06.2026"},
		{X: 20, Y: 60, Text: "Запрошуємо всіх охочих"},
	})
}

// --- a layout the home knows -----------------------------------------------------

// TestPDFReceipt: a PDF receipt of a bank whose layout the home has learned
// becomes the card of a bill, its pages the services with their
// commissions, read without any model; saved
// as one bill it is one utilities payment for the total, paid on the day
// of the receipt for the month before.
func TestPDFReceipt(t *testing.T) {
	d := newKnowingBot(t)
	card := d.pdfAndRead(t, "doc-1", pdftest.Build(
		pdftest.OtherPage(bankPay("ГАЗ", "1 500,00", "1 500,00", "0,00")),
		pdftest.OtherPage(bankPay("ВИВIЗ СМIТТЯ", "110,00", "100,00", "10,00")),
		pdftest.OtherPage(bankPay("ВОДА", "20,50", "20,50", "0,00")),
	))
	want := "🧾 Bill for February: ₴1,630.50 · paid Mar 5\n" +
		"• 🔥 Gas (ГАЗ): ₴1,500\n" +
		"• 📦 Other (ВИВІЗ СМІТТЯ): ₴110 (incl. ₴10 commission)\n" +
		"• 💧 Water (ВОДА): ₴20.50\n" +
		"💳 Including the bank commission: ₴10\n" +
		"\n" +
		"Is it right? Save it per service or as one sum?"
	if card.text != want {
		t.Errorf("card =\n%s\nwant\n%s", card.text, want)
	}
	p := d.lastPhoto(t)
	if p.Purpose != domain.PhotoDocument || p.Status != domain.PhotoReview || p.ReadBy != readerPDF || p.Model != "Testbank" || p.Receipt == nil {
		t.Fatalf("photo = %+v", p)
	}
	// Per service or as one bill, the fixes, the categories; no other read.
	if got := strings.Join(card.inlineData(), " "); got != "pho:ri:1 pho:rs:1 pho:re:1 pho:p:1:2026-03 pho:cat:1 pho:del:1" {
		t.Errorf("card buttons = %s", got)
	}
	read := d.journaled(domain.EntryPhotoRead)
	if len(read) != 1 || read[0]["reader"] != readerPDF || read[0]["purpose"] != "document" || read[0]["amount"] != int64(163050) || read[0]["items"] != 3 {
		t.Errorf("photo_read = %+v", read)
	}

	d.press(t, card.messageID, photoData("rs", p.ID))
	pays := d.payments(t)
	if len(pays) != 1 || pays[0].Category != string(domain.CategoryUtilities) || pays[0].Amount != 163050 || pays[0].Currency != domain.CurrencyUAH ||
		pays[0].Period != period(time.February) || pays[0].PaidAt.Month() != time.March || pays[0].PaidAt.Day() != 5 || pays[0].Source != domain.SourceOCR {
		t.Fatalf("payments = %+v", pays)
	}
	if q := d.storedPhoto(t, p.ID); q.Status != domain.PhotoDone || q.Image != nil {
		t.Errorf("a saved receipt drops its file: %+v", q)
	}
}

// TestPDFReceiptPerService: saved per service, every page is a bill of its
// utility, the commission included.
func TestPDFReceiptPerService(t *testing.T) {
	d := newKnowingBot(t)
	card := d.pdfAndRead(t, "doc-1", pdftest.Build(
		pdftest.OtherPage(bankPay("ЕЛЕКТРОЕНЕРГІЯ", "300,00", "300,00", "0,00")),
		pdftest.OtherPage(bankPay("ВИВIЗ СМIТТЯ", "110,00", "100,00", "10,00")),
	))
	d.press(t, card.messageID, photoData("ri", d.lastPhoto(t).ID))
	pays := d.payments(t)
	if len(pays) != 2 {
		t.Fatalf("payments = %+v", pays)
	}
	byCat := map[string]*domain.Payment{}
	for _, p := range pays {
		byCat[p.Category] = p
	}
	if e, o := byCat["electricity"], byCat["other"]; e == nil || o == nil || e.Amount != 30000 || o.Amount != 11000 || o.Note != "ВИВІЗ СМІТТЯ" {
		t.Errorf("payments = %+v %+v", e, o)
	}
}

// TestPDFSinglePayment: a file of one page is a plain bill of its utility.
func TestPDFSinglePayment(t *testing.T) {
	d := newKnowingBot(t)
	card := d.pdfAndRead(t, "doc-1", pdftest.Build(pdftest.OtherPage(bankPay("ВОДА", "210,00", "200,00", "10,00"))))
	want := "🧾 Bill: 💧 Water, ₴210\nFor February · paid Mar 5\n💳 Including the bank commission: ₴10\n\nIs it right?"
	if card.text != want {
		t.Errorf("card =\n%s\nwant\n%s", card.text, want)
	}
	d.press(t, card.messageID, photoData("rs", d.lastPhoto(t).ID))
	if pays := d.payments(t); len(pays) != 1 || pays[0].Category != "water" || pays[0].Amount != 21000 {
		t.Errorf("payments = %+v", pays)
	}
}

// TestPDFGroupOneBill: the PDF files sent together are one bill, as the
// photos of an album are.
func TestPDFGroupOneBill(t *testing.T) {
	d := newKnowingBot(t)
	first := d.pdf(t, "doc-a", "group-1", pdftest.Build(
		pdftest.OtherPage(bankPay("ГАЗ", "1 000,00", "1 000,00", "0,00")),
		pdftest.OtherPage(bankPay("ДОСТАВКА ГАЗУ", "20,00", "20,00", "0,00"))))
	progress := d.api.last()
	d.pdf(t, "doc-b", "group-1", pdftest.Build(
		pdftest.OtherPage(bankPay("ЕЛЕКТРОЕНЕРГІЯ", "500,00", "500,00", "0,00")),
		pdftest.OtherPage(bankPay("ВИВIЗ СМIТТЯ", "110,00", "100,00", "10,00"))))
	if got := d.cardOf(t, progress).text; got != "📄 Got 2 files, reading…" || progress.replyTo != first {
		t.Errorf("progress = %q (reply to %d)", got, progress.replyTo)
	}
	d.later(albumSettle + time.Second)
	d.readPhotos()
	card := d.cardOf(t, progress)
	for _, want := range []string{"🧾 Bill for February: ₴1,630 · paid Mar 5\n", "• 🔥 Gas (ДОСТАВКА ГАЗУ): ₴20\n", "• ⚡ Electricity (ЕЛЕКТРОЕНЕРГІЯ): ₴500\n",
		"💳 Including the bank commission: ₴10\n", "📎 Put together from 2 files."} {
		if !strings.Contains(card.text, want) {
			t.Errorf("card lacks %q:\n%s", want, card.text)
		}
	}
	lead := d.storedPhoto(t, 1)
	if lead.Receipt == nil || lead.Receipt.Photos != 2 || len(lead.Receipt.Items) != 4 || d.storedPhoto(t, 2).LeadID != lead.ID {
		t.Fatalf("album = %+v / %+v", lead, d.storedPhoto(t, 2))
	}
	d.press(t, card.messageID, photoData("rs", lead.ID))
	if pays := d.payments(t); len(pays) != 1 || pays[0].Amount != 163000 || pays[0].Category != string(domain.CategoryUtilities) || pays[0].Period != period(time.February) {
		t.Errorf("payments = %+v", pays)
	}
}

// TestPDFDuplicate: the card says when the bill is recorded already (typed
// by hand before the receipt came).
func TestPDFDuplicate(t *testing.T) {
	d := newKnowingBot(t)
	file := pdftest.Build(
		pdftest.OtherPage(bankPay("ГАЗ", "1 000,00", "1 000,00", "0,00")),
		pdftest.OtherPage(bankPay("ЕЛЕКТРОЕНЕРГІЯ", "500,00", "500,00", "0,00")))
	if card := d.pdfAndRead(t, "doc-1", file); strings.Contains(card.text, "Already recorded") {
		t.Fatalf("a first bill is no duplicate:\n%s", card.text)
	}
	loc := d.user(t).Location()
	if _, err := d.deps.Bills.Add(context.Background(), d.user(t).ID, domain.CategoryUtilities, 150000, domain.CurrencyUAH, period(time.February),
		time.Date(2026, 3, 5, 0, 0, 0, 0, loc), "", domain.SourceManual); err != nil {
		t.Fatal(err)
	}
	card := d.pdfAndRead(t, "doc-2", file)
	if !strings.Contains(card.text, "🤔 Already recorded for February: ") || !strings.Contains(card.text, "🔄 Replace puts this receipt in its place.") {
		t.Errorf("card =\n%s", card.text)
	}
	old := d.payments(t)[0]
	replace := photoData("rr", d.lastPhoto(t).ID, strconv.FormatInt(old.ID, 10))
	if got := d.buttonText(t, card, replace); got != "🔄 Replace the recorded one" {
		t.Fatalf("replace button = %q in %v", got, card.inlineData())
	}

	// A stale button (the bill is gone meanwhile) saves nothing.
	if err := d.deps.Bills.Remove(context.Background(), d.user(t).ID, old); err != nil {
		t.Fatal(err)
	}
	d.press(t, card.messageID, replace)
	if len(d.payments(t)) != 0 {
		t.Fatalf("a stale replace saved: %+v", d.payments(t))
	}
	if a := d.api.answers; len(a) == 0 || !strings.Contains(a[len(a)-1], "no longer there") {
		t.Errorf("answers = %q", a)
	}

	// Replaced: the services in the place of the sum typed by hand.
	old, err := d.deps.Bills.Add(context.Background(), d.user(t).ID, domain.CategoryUtilities, 150000, domain.CurrencyUAH, period(time.February),
		time.Date(2026, 3, 5, 0, 0, 0, 0, loc), "", domain.SourceManual)
	if err != nil {
		t.Fatal(err)
	}
	d.press(t, card.messageID, photoData("rr", d.lastPhoto(t).ID, strconv.FormatInt(old.ID, 10)))
	pays := d.payments(t)
	if len(pays) != 2 || pays[0].ID == old.ID || pays[1].ID == old.ID || pays[0].Amount+pays[1].Amount != 150000 || pays[0].Source != domain.SourceOCR {
		t.Errorf("payments = %+v", pays)
	}
	if done := d.api.last(); !strings.HasPrefix(done.text, "🔄 Replaced: ") {
		t.Errorf("saved =\n%s", done.text)
	}
	deleted := d.journaled(domain.EntryPaymentDeleted)
	if n := len(deleted); n != 2 || deleted[1]["payment_id"] != old.ID || deleted[1]["replaced_by_photo"] != d.lastPhoto(t).ID {
		t.Errorf("deleted = %+v", deleted)
	}
}

// TestPDFDateImpossible: a payment date in the future (or over a year back)
// is not taken: the card puts down today and says what was printed.
func TestPDFDateImpossible(t *testing.T) {
	d := newKnowingBot(t)
	for when, want := range map[string]string{
		"05/03/2027 10:15": "a day that has not come yet",
		"05/01/2025 10:15": "over a year ago",
	} {
		pay := bankPay("ГАЗ", "100,00", "100,00", "0,00")
		pay.When = when
		card := d.pdfAndRead(t, "doc-"+when[6:10], pdftest.Build(pdftest.OtherPage(pay)))
		if !strings.Contains(card.text, "⚠️ The receipt says it was paid ") || !strings.Contains(card.text, want) {
			t.Errorf("%s: card =\n%s", when, card.text)
		}
		if r := d.lastPhoto(t).Receipt; r == nil || r.PrintedDate == "" || r.Date == r.PrintedDate {
			t.Errorf("%s: receipt = %+v", when, r)
		}
	}
	// Tomorrow is still today somewhere: taken as printed.
	pay := bankPay("ГАЗ", "100,00", "100,00", "0,00")
	pay.When = d.now().AddDate(0, 0, 1).Format("02/01/2006") + " 10:15"
	card := d.pdfAndRead(t, "doc-tomorrow", pdftest.Build(pdftest.OtherPage(pay)))
	if strings.Contains(card.text, "⚠️ The receipt says") {
		t.Errorf("tomorrow:\n%s", card.text)
	}
}

// TestPDFNotRead: a file no bill can be read from says why and waits for
// nothing; a file too large is refused at once; any other document is not
// a request.
func TestPDFNotRead(t *testing.T) {
	d := newDocBot(t)
	for fileID, c := range map[string]struct {
		data []byte
		want string
	}{
		"broken":   {[]byte("%PDF-1.4 and then nothing of a file"), "The file is damaged or protected with a password."},
		"scan":     {pdftest.Build([]pdftest.Cell{}), "It is a scan without text: send it as a photo or a screenshot."},
		"unknown":  {pdftest.Build(pdftest.OtherPage(bankPay("ГАЗ", "110,00", "100,00", "10,00"))), "I do not know receipts of this kind yet."},
		"brochure": {brochure(), "It does not look like a payment receipt: I read only receipts of utility payments."},
	} {
		card := d.pdfAndRead(t, fileID, c.data)
		if want := "📄 Could not read a bill from this file.\n" + c.want + "\nRecord the bill with /pay."; card.text != want || len(card.inlineData()) != 0 {
			t.Errorf("%s: card = %q %v", fileID, card.text, card.inlineData())
		}
		if p := d.lastPhoto(t); p.Status != domain.PhotoDone || p.Kind != ocr.KindUnknown || d.storedPhoto(t, p.ID).Image != nil {
			t.Errorf("%s: photo = %+v", fileID, p)
		}
	}
	if len(d.payments(t)) != 0 || len(d.journaled(domain.EntryPhotoRead)) != 4 {
		t.Errorf("payments %d, reads %d", len(d.payments(t)), len(d.journaled(domain.EntryPhotoRead)))
	}

	before := len(d.api.all())
	d.nextMsg++
	d.handleUpdate(context.Background(), &models.Update{Message: &models.Message{
		ID: d.nextMsg, From: &models.User{ID: tgUser, LanguageCode: "en"}, Chat: models.Chat{ID: tgChat},
		Document: &models.Document{FileID: "big", FileName: "big.pdf", MimeType: "application/pdf", FileSize: maxOCRPhotoBytes + 1},
	}})
	if got := d.api.last().text; got != "📄 This file is too large (10 MB at most)." {
		t.Errorf("too large: %q", got)
	}
	d.nextMsg++
	d.handleUpdate(context.Background(), &models.Update{Message: &models.Message{
		ID: d.nextMsg, From: &models.User{ID: tgUser, LanguageCode: "en"}, Chat: models.Chat{ID: tgChat},
		Document: &models.Document{FileID: "sheet", FileName: "sheet.xlsx", MimeType: "application/vnd.ms-excel", FileSize: 10},
	}})
	if got := len(d.api.all()); got != before+1 {
		t.Errorf("another document was answered: %d messages, want %d", got, before+1)
	}
}

// TestPDFInMeterDialogue: a PDF is a bill even while the meter dialogue
// takes photos of meters.
func TestPDFInMeterDialogue(t *testing.T) {
	d := newKnowingBot(t)
	d.text(t, "/meters")
	state := d.state(t)
	card := d.pdfAndRead(t, "doc-1", pdftest.Build(pdftest.OtherPage(bankPay("ГАЗ", "10,00", "10,00", "0,00"))))
	if !strings.HasPrefix(card.text, "🧾 Bill: 🔥 Gas, ₴10") || d.lastPhoto(t).Purpose != domain.PhotoDocument || d.state(t) != state {
		t.Errorf("card = %q, purpose %s, state %q (was %q)", card.text, d.lastPhoto(t).Purpose, d.state(t), state)
	}
}

// TestPDFNotAReceipt: a PDF that is no payment receipt is told so at once,
// in Go: no model is asked, nothing is learned or recorded. One that looks
// like a receipt and is not for a utility is turned away by the model that
// was to describe its layout, and nothing is learned from it either.
func TestPDFNotAReceipt(t *testing.T) {
	d := newDocBot(t)
	chat := &docChat{layout: otherLayout("110")}
	d.withModel(t, chat)
	card := d.pdfAndRead(t, "doc-1", brochure())
	want := "📄 Could not read a bill from this file.\nIt does not look like a payment receipt: I read only receipts of utility payments.\nRecord the bill with /pay."
	if card.text != want || len(card.inlineData()) != 0 {
		t.Errorf("card = %q %v", card.text, card.inlineData())
	}
	if p := d.lastPhoto(t); chat.calls() != 0 || p.Status != domain.PhotoDone || p.Receipt != nil || d.storedPhoto(t, p.ID).Image != nil {
		t.Errorf("model calls %d, photo %+v", chat.calls(), p)
	}

	// A receipt of a payment that is not for the home: the model says so.
	chat.layout = `{"receipt": false, "issuer": "Testbank", "labels": null, "paid": 110}`
	card = d.pdfAndRead(t, "doc-2", pdftest.Build(pdftest.OtherPage(bankPay("КВИТОК НА ПОТЯГ", "110,00", "100,00", "10,00"))))
	want = "📄 Could not read a bill from this file.\nIt is not a receipt of a utility payment (gas, electricity, water, internet and the like): I read only those.\nRecord the bill with /pay."
	if card.text != want || len(card.inlineData()) != 0 {
		t.Errorf("card = %q %v", card.text, card.inlineData())
	}
	discarded := d.journaled(domain.EntryReceiptTemplateDiscarded)
	if chat.calls() != 1 || chat.asked[0] != "layout" || len(discarded) != 1 || discarded[0]["reason"] != "not a utility payment receipt" || discarded[0]["model"] != "fake-doc-model" {
		t.Errorf("asked %v, discarded %+v", chat.asked, discarded)
	}
	// The same answer whatever else the model filled in.
	chat.layout = strings.Replace(otherLayout("110"), `"receipt": true`, `"receipt": false`, 1)
	if card = d.pdfAndRead(t, "doc-3", pdftest.Build(pdftest.OtherPage(bankPay("КВИТОК НА ПОТЯГ", "110,00", "100,00", "10,00")))); card.text != want {
		t.Errorf("card = %q", card.text)
	}
	rows, _ := d.receipts.Templates(context.Background(), d.user(t).ID)
	if len(rows) != 0 || len(d.payments(t)) != 0 || len(d.journaled(domain.EntryReceiptTemplateLearned)) != 0 {
		t.Errorf("templates %d, payments %d", len(rows), len(d.payments(t)))
	}
	if p := d.lastPhoto(t); p.Status != domain.PhotoDone || p.Receipt != nil || d.storedPhoto(t, p.ID).Image != nil {
		t.Errorf("photo = %+v", p)
	}
}

// --- layouts learned -------------------------------------------------------------

// otherLayout is what a model answers about a page of pdftest.OtherPage
// whose total is paid.
func otherLayout(paid string) string {
	return `{"receipt": true, "issuer": "Testbank", "labels": [0, 1, 2, 4, 6, 8, 10, 12, 14],
 "date": {"label": 4, "value": 5}, "total": {"label": 14, "value": 15}, "amount": {"label": 10, "value": 11},
 "fee": {"label": 12, "value": 13}, "purpose": {"label": 8, "value": 9}, "service": null, "paid": ` + paid + `}`
}

// TestPDFLayoutLearnedOnce: a layout the bot does not know is described by
// a model once, from the pieces of the first page; the next file of the
// layout is read with no model at all.
func TestPDFLayoutLearnedOnce(t *testing.T) {
	d := newDocBot(t)
	chat := &docChat{layout: otherLayout("110")}
	log := d.withModel(t, chat)

	card := d.pdfAndRead(t, "doc-1", pdftest.Build(
		pdftest.OtherPage(bankPay("ВИВIЗ СМIТТЯ", "110,00", "100,00", "10,00")),
		pdftest.OtherPage(bankPay("ВОДОПОСТАЧАННЯ", "200,00", "200,00", "0,00"))))
	if !strings.HasPrefix(card.text, "🧾 Bill for February: ₴310 · paid Mar 5\n• 📦 Other (ВИВІЗ СМІТТЯ): ₴110 (incl. ₴10 commission)\n• 💧 Water (ВОДОПОСТАЧАННЯ): ₴200\n") {
		t.Fatalf("card =\n%s", card.text)
	}
	if chat.calls() != 1 || chat.asked[0] != "layout" {
		t.Fatalf("the model was asked %v", chat.asked)
	}
	// The first page only, as numbered pieces: no file, no second page.
	if sent := chat.sent[0]; !strings.HasPrefix(sent, "0: ТЕСТБАНК ОНЛАЙН\n1: Платіжна інструкція\n") || strings.Contains(sent, "ВОДОПОСТАЧАННЯ") || strings.Contains(sent, "%PDF") {
		t.Errorf("sent to the model:\n%s", sent)
	}
	rows, _ := d.receipts.Templates(context.Background(), d.user(t).ID)
	if len(rows) != 1 || rows[0].Name != "Testbank" || rows[0].Model != "fake-doc-model" || rows[0].Hits != 0 || len(rows[0].Signature) != 32 || rows[0].CreatedBy == 0 {
		t.Fatalf("templates = %+v", rows)
	}
	learned := d.journaled(domain.EntryReceiptTemplateLearned)
	if len(learned) != 1 || learned[0]["template"] != "Testbank" || learned[0]["labels"] != 9 || learned[0]["model"] != "fake-doc-model" || learned[0]["template_id"] != rows[0].ID {
		t.Errorf("learned = %+v", learned)
	}
	if len(log.reqs) != 1 || log.reqs[0].Question != "[receipt] layout" || log.reqs[0].PromptTokens != 100 || log.reqs[0].Status != "ok" {
		t.Errorf("the question is logged with its tokens: %+v", log.reqs)
	}
	if p := d.lastPhoto(t); p.ReadBy != readerPDF || p.Model != "Testbank" {
		t.Errorf("photo read by %s / %s", p.ReadBy, p.Model)
	}

	// The next month: the same layout, other values.
	next := pdftest.Build(pdftest.OtherPage(pdftest.Payment{Service: "ІНТЕРНЕТ", Total: "301,00", Amount: "300,00", Fee: "1,00", When: "07/03/2026 09:00"}))
	card = d.pdfAndRead(t, "doc-2", next)
	if !strings.HasPrefix(card.text, "🧾 Bill: 🌐 Internet, ₴301\nFor February · paid Mar 7\n") {
		t.Errorf("card =\n%s", card.text)
	}
	if chat.calls() != 1 || len(log.reqs) != 1 {
		t.Errorf("the model was asked again: %v", chat.asked)
	}
	if rows := d.aiRows(); len(rows) != 1 || rows[0].Feature != domain.AILearning || rows[0].PromptTokens != 100 || rows[0].ActorID == 0 {
		t.Errorf("ledger = %+v", rows)
	}
	used := d.journaled(domain.EntryReceiptTemplateUsed)
	if len(used) != 1 || used[0]["template"] != "Testbank" || used[0]["pages"] != 1 || used[0]["hits"] != 1 {
		t.Errorf("used = %+v", used)
	}
	if rows, _ = d.receipts.Templates(context.Background(), d.user(t).ID); rows[0].Hits != 1 || rows[0].LastUsedAt.IsZero() {
		t.Errorf("template = %+v", rows[0])
	}
}

// TestPDFLayoutDiscarded: a description that does not read the very file
// it was made for is thrown away: nothing is kept, the file is not read.
func TestPDFLayoutDiscarded(t *testing.T) {
	file := pdftest.Build(pdftest.OtherPage(bankPay("ВОДОПОСТАЧАННЯ", "110,00", "100,00", "10,00")))
	for name, layout := range map[string]string{
		"another amount than the model read":  otherLayout("100"),
		"no amount read by the model":         otherLayout("null"),
		"the total taken from the commission": strings.Replace(otherLayout("110"), `"total": {"label": 14, "value": 15}`, `"total": {"label": 12, "value": 13}`, 1),
		"no JSON":                             "Sorry, I cannot help with that.",
		"too few labels":                      `{"receipt": true, "issuer": "x", "labels": [0], "paid": 1}`,
		"no word whether it is a receipt":     strings.Replace(otherLayout("110"), `"receipt": true, `, ``, 1),
	} {
		d := newDocBot(t)
		chat := &docChat{layout: layout}
		d.withModel(t, chat)
		card := d.pdfAndRead(t, "doc-1", file)
		want := "📄 Could not read a bill from this file.\nI do not know receipts of this kind yet.\nWhy:\n• ☁️ Google: the answer made no sense\nRecord the bill with /pay."
		if card.text != want {
			t.Errorf("%s: card =\n%s", name, card.text)
		}
		rows, _ := d.receipts.Templates(context.Background(), d.user(t).ID)
		discarded := d.journaled(domain.EntryReceiptTemplateDiscarded)
		if len(rows) != 0 || len(discarded) != 1 || discarded[0]["reason"] == "" || discarded[0]["model"] != "fake-doc-model" || len(d.journaled(domain.EntryReceiptTemplateLearned)) != 0 {
			t.Errorf("%s: templates %d, discarded %+v", name, len(rows), discarded)
		}
		if chat.calls() != 1 {
			t.Errorf("%s: the model was asked %d times", name, chat.calls())
		}
	}
}

// TestPDFLayoutStrict: a learned layout reads only files that have it
// exactly and whose values make payments; anything else is as unknown as
// before (and a file that has the layout and is still not read is
// journaled).
func TestPDFLayoutStrict(t *testing.T) {
	d := newDocBot(t)
	chat := &docChat{layout: otherLayout("110")}
	d.withModel(t, chat)
	d.pdfAndRead(t, "doc-1", pdftest.Build(pdftest.OtherPage(bankPay("ВОДОПОСТАЧАННЯ", "110,00", "100,00", "10,00"))))
	if rows, _ := d.receipts.Templates(context.Background(), d.user(t).ID); len(rows) != 1 {
		t.Fatalf("templates = %+v", rows)
	}
	// From here on the model answers nonsense: what is read is read in Go.
	chat.layout = "no idea"
	good := func() []pdftest.Cell {
		return pdftest.OtherPage(bankPay("ВОДОПОСТАЧАННЯ", "110,00", "100,00", "10,00"))
	}
	without := func(text string) []pdftest.Cell {
		return slices.DeleteFunc(good(), func(c pdftest.Cell) bool { return c.Text == text })
	}
	swapped := good()
	for i := range swapped {
		switch swapped[i].Text {
		case "Сума":
			swapped[i].Text = "Комісія банку"
		case "Комісія банку":
			swapped[i].Text = "Сума"
		}
	}
	for name, file := range map[string][]byte{
		"a label missing":          pdftest.Build(without("Платник")),
		"labels in another order":  pdftest.Build(swapped),
		"a page of another layout": pdftest.Build(good(), pdftest.SecondPage(bankPay("ГАЗ", "1,00", "1,00", "0,00"))),
	} {
		asked, used := chat.calls(), len(d.journaled(domain.EntryReceiptTemplateUsed))
		card := d.pdfAndRead(t, "strict-"+name, file)
		if !strings.HasPrefix(card.text, "📄 Could not read a bill from this file.") {
			t.Errorf("%s: read as\n%s", name, card.text)
		}
		// Another layout: the template is not used, a model is asked anew.
		if chat.calls() != asked+1 || len(d.journaled(domain.EntryReceiptTemplateUsed)) != used {
			t.Errorf("%s: model calls %d → %d, used %d", name, asked, chat.calls(), len(d.journaled(domain.EntryReceiptTemplateUsed)))
		}
	}
	if missed := d.journaled(domain.EntryReceiptTemplateMissed); len(missed) != 0 {
		t.Errorf("another layout is no miss: %+v", missed)
	}

	// The layout itself, with values that are no payment.
	for name, file := range map[string][]byte{
		"the total is not the sum": pdftest.Build(pdftest.OtherPage(bankPay("ГАЗ", "105,00", "100,00", "10,00"))),
		"two days":                 pdftest.Build(good(), pdftest.OtherPage(pdftest.Payment{Service: "ГАЗ", Total: "1,00", Amount: "1,00", Fee: "0,00", When: "06/03/2026 10:00"})),
	} {
		before := len(d.journaled(domain.EntryReceiptTemplateMissed))
		card := d.pdfAndRead(t, "values-"+name, file)
		missed := d.journaled(domain.EntryReceiptTemplateMissed)
		if !strings.HasPrefix(card.text, "📄 Could not read a bill from this file.") || len(missed) != before+1 ||
			missed[len(missed)-1]["template"] != "Testbank" || missed[len(missed)-1]["reason"] == "" {
			t.Errorf("%s: card %q, missed %+v", name, card.text, missed)
		}
	}
	if len(d.payments(t)) != 0 {
		t.Errorf("payments = %+v", d.payments(t))
	}
}

// --- the utilities of services ---------------------------------------------------

// TestPDFServiceAskedOnce: a service whose name says nothing is asked of a
// model once, with its name alone; the answer is remembered.
func TestPDFServiceAskedOnce(t *testing.T) {
	d := newKnowingBot(t)
	chat := &docChat{services: `{"0": "heating"}`}
	d.withModel(t, chat)
	file := pdftest.Build(
		pdftest.OtherPage(bankPay("ПОСЛУГА ХХХ", "100,00", "100,00", "0,00")),
		pdftest.OtherPage(bankPay("ГАЗ", "50,00", "50,00", "0,00")))
	card := d.pdfAndRead(t, "doc-1", file)
	if !strings.Contains(card.text, "• 🌡 Heating (ПОСЛУГА ХХХ): ₴100\n") {
		t.Errorf("card =\n%s", card.text)
	}
	if chat.calls() != 1 || chat.asked[0] != "services" || chat.sent[0] != "0: ПОСЛУГА ХХХ\n" {
		t.Fatalf("asked %v, sent %q", chat.asked, chat.sent)
	}
	card = d.pdfAndRead(t, "doc-2", file)
	if !strings.Contains(card.text, "• 🌡 Heating (ПОСЛУГА ХХХ): ₴100\n") || chat.calls() != 1 {
		t.Errorf("the second file: %d calls, card\n%s", chat.calls(), card.text)
	}
}

// TestPDFCategoryCorrected: without a model an unknown service is "other";
// the category set on the card is saved with the bill and remembered for
// the next receipts, also against what a model says later.
func TestPDFCategoryCorrected(t *testing.T) {
	d := newKnowingBot(t)
	file := pdftest.Build(
		pdftest.OtherPage(bankPay("ПОСЛУГА ХХХ", "100,00", "100,00", "0,00")),
		pdftest.OtherPage(bankPay("ВИВIЗ СМIТТЯ", "50,00", "50,00", "0,00")))
	card := d.pdfAndRead(t, "doc-1", file)
	p := d.lastPhoto(t)
	if !strings.Contains(card.text, "• 📦 Other (ПОСЛУГА ХХХ): ₴100\n") {
		t.Fatalf("card =\n%s", card.text)
	}
	d.press(t, card.messageID, photoData("cat", p.ID))
	pick := d.cardOf(t, card)
	if pick.text != "🏷 Which service is in the wrong category?" || !pick.hasButton(photoData("cat", p.ID, "0")) || !pick.hasButton(photoData("cat", p.ID, "1")) {
		t.Fatalf("picker = %q %v", pick.text, pick.inlineData())
	}
	d.press(t, card.messageID, photoData("cat", p.ID, "0"))
	if pick = d.cardOf(t, card); pick.text != "🏷 What is «ПОСЛУГА ХХХ»? I will remember it for the next receipts." || !pick.hasButton(photoData("cs", p.ID, "0.internet")) {
		t.Fatalf("categories = %q %v", pick.text, pick.inlineData())
	}
	d.press(t, card.messageID, photoData("cs", p.ID, "0.internet"))
	if got := d.cardOf(t, card).text; !strings.Contains(got, "• 🌐 Internet (ПОСЛУГА ХХХ): ₴100\n") || d.lastAnswer() != "Remembered" {
		t.Errorf("card =\n%s\nanswer %q", got, d.lastAnswer())
	}
	for _, bad := range []string{"9.gas", "0.utilities", "0.pizza", "x"} {
		d.press(t, card.messageID, photoData("cs", p.ID, bad))
		if !strings.Contains(d.lastAnswer(), "does not fit") {
			t.Errorf("cs %s: %q", bad, d.lastAnswer())
		}
	}
	d.press(t, card.messageID, photoData("ri", p.ID))
	if pays := d.payments(t); len(pays) != 2 || !slices.ContainsFunc(pays, func(q *domain.Payment) bool { return q.Category == "internet" && q.Amount == 10000 }) {
		t.Errorf("payments = %+v", pays)
	}

	// The next receipt knows, and no model is asked about it.
	chat := &docChat{services: `{"0": "gas"}`}
	d.withModel(t, chat)
	card = d.pdfAndRead(t, "doc-2", file)
	if !strings.Contains(card.text, "• 🌐 Internet (ПОСЛУГА ХХХ): ₴100\n") || chat.calls() != 0 {
		t.Errorf("the next receipt: %d calls, card\n%s", chat.calls(), card.text)
	}

	// One service: the categories come at once.
	single := d.pdfAndRead(t, "doc-3", pdftest.Build(pdftest.OtherPage(bankPay("ЩОСЬ НОВЕ", "10,00", "10,00", "0,00"))))
	q := d.lastPhoto(t)
	d.press(t, single.messageID, photoData("cat", q.ID))
	d.press(t, single.messageID, photoData("cs", q.ID, "0.water"))
	if got := d.cardOf(t, single).text; !strings.HasPrefix(got, "🧾 Bill: 💧 Water, ₴10\n") {
		t.Errorf("card =\n%s", got)
	}
}

// --- the settings ----------------------------------------------------------------

// TestSettingsReceiptTemplates: the owner sees the layouts the home has
// learned, with their labels, and can forget one.
func TestSettingsReceiptTemplates(t *testing.T) {
	d := newDocBot(t)
	d.withModel(t, &docChat{layout: otherLayout("110")})
	file := pdftest.Build(pdftest.OtherPage(bankPay("ВОДОПОСТАЧАННЯ", "110,00", "100,00", "10,00")))
	d.pdfAndRead(t, "doc-1", file)
	d.pdfAndRead(t, "doc-2", file)

	d.text(t, "/settings")
	menu := d.api.last()
	d.press(t, menu.messageID, cbSet+"ocr")
	if m := d.cardOf(t, menu); !slices.Contains(m.inlineButtons(), "📄 PDF receipt layouts (1)") {
		t.Fatalf("photo settings = %v", m.inlineButtons())
	}
	d.press(t, menu.messageID, cbSet+"ocr:tpl")
	list := d.cardOf(t, menu)
	if !strings.HasPrefix(list.text, "📄 PDF receipt layouts\n") || !strings.Contains(list.text, "• Testbank: learned ") ||
		!strings.Contains(list.text, ", read 1 file since, the last on ") || !list.hasButton(cbSet+"ocr:tpl:1") {
		t.Fatalf("list = %q %v", list.text, list.inlineData())
	}
	d.press(t, menu.messageID, cbSet+"ocr:tpl:1")
	one := d.cardOf(t, menu)
	if !strings.Contains(one.text, "Described by: fake-doc-model") ||
		!strings.Contains(one.text, "ТЕСТБАНК ОНЛАЙН · Платіжна інструкція · Номер · Дата операції · Платник · Послуга · Сума · Комісія банку · Разом до сплати") ||
		!one.hasButton(cbSet+"ocr:tpldel:1") {
		t.Fatalf("template = %q %v", one.text, one.inlineData())
	}
	d.press(t, menu.messageID, cbSet+"ocr:tpldel:1")
	if got := d.cardOf(t, menu).text; !strings.Contains(got, "Nothing learned yet.") || d.lastAnswer() != "Forgotten" {
		t.Errorf("after the delete: %q, answer %q", got, d.lastAnswer())
	}
	deleted := d.journaled(domain.EntryReceiptTemplateDeleted)
	if rows, _ := d.receipts.Templates(context.Background(), d.user(t).ID); len(rows) != 0 || len(deleted) != 1 || deleted[0]["template"] != "Testbank" {
		t.Errorf("templates %d, deleted %+v", len(rows), deleted)
	}
	d.press(t, menu.messageID, cbSet+"ocr:tpldel:1")
	if d.lastAnswer() != "This layout is gone already." {
		t.Errorf("a second delete: %q", d.lastAnswer())
	}
	d.press(t, menu.messageID, cbSet+"ocr")
	if m := d.cardOf(t, menu); slices.ContainsFunc(m.inlineButtons(), func(s string) bool { return strings.Contains(s, "PDF") }) {
		t.Errorf("no layouts, no button: %v", m.inlineButtons())
	}
}
