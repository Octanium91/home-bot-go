package telegram

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"

	"github.com/Octanium91/home-bot-go/internal/domain"
	"github.com/Octanium91/home-bot-go/internal/fsm"
	"github.com/Octanium91/home-bot-go/internal/ocr"
	"github.com/Octanium91/home-bot-go/internal/service"
)

// ocr.go turns a receipt read from a photo (or from the photos of an album,
// photos.go) into utility bills (spec 1.6). The receipt waits on the card
// of its photo (domain.Receipt): the total, its utility, the month it is for
// (printed on it, else the month before the payment: utilities are paid for
// the month behind), the payment date and, for a bill that lists several
// services with their own amounts, the services. The card saves it as one
// bill (pho:rs), as one bill per service (pho:ri: each with its category
// and the service as the note) or hands it to the bill dialogue with every
// recognised value a "Keep" button away (pho:re, bills.go). Bills keep the
// currency of the receipt (a note says when it is not the household one)
// and the source "ocr".
//
// The card is stateless, so any number of receipts can wait at the same
// time, and the photo is claimed before a bill is recorded
// (Photos.SaveReceipt): a double tap, or the card and the dialogue racing,
// saves a receipt once.

const (
	// maxOCRPhotoBytes caps a photo handed to the readers.
	maxOCRPhotoBytes = 10 << 20
	// ocrDownloadTimeout bounds the GetFile + download of one photo.
	ocrDownloadTimeout = 30 * time.Second
	// maxItemNote caps the service name kept as the note of its bill.
	maxItemNote = 100
)

// errPhotoTooLarge is returned by downloadPhoto for photos over the cap.
var errPhotoTooLarge = errors.New("telegram: photo exceeds the OCR size limit")

// downloadPhoto fetches a Telegram file within ocrDownloadTimeout and the
// maxOCRPhotoBytes cap.
func (b *Bot) downloadPhoto(ctx context.Context, fileID string) ([]byte, error) {
	return b.downloadFile(ctx, fileID, maxOCRPhotoBytes, errPhotoTooLarge)
}

// downloadFile fetches a Telegram file within ocrDownloadTimeout; a file
// over limit bytes is tooLarge.
func (b *Bot) downloadFile(ctx context.Context, fileID string, limit int, tooLarge error) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, ocrDownloadTimeout)
	defer cancel()
	f, err := b.api.GetFile(ctx, &bot.GetFileParams{FileID: fileID})
	if err != nil {
		// Files over the 20 MB of the Bot API are refused by getFile itself.
		if strings.Contains(strings.ToLower(err.Error()), "file is too big") {
			return nil, tooLarge
		}
		return nil, fmt.Errorf("telegram: getFile: %w", err)
	}
	if int(f.FileSize) > limit {
		return nil, tooLarge
	}
	link := b.api.FileDownloadLink(f)
	if link == "" {
		return nil, errors.New("telegram: empty file download link")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, link, nil)
	if err != nil {
		return nil, fmt.Errorf("telegram: build download request: %w", err)
	}
	resp, err := b.http.Do(req)
	if err != nil {
		// The transport error quotes the request URL, and the download link
		// embeds the bot token ("/file/bot<token>/..."): keep the cause only,
		// so the token never reaches the logs.
		var ue *url.Error
		if errors.As(err, &ue) && ue.Err != nil {
			err = ue.Err
		}
		return nil, fmt.Errorf("telegram: download file: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("telegram: download file: HTTP %d", resp.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, int64(limit)+1))
	if err != nil {
		return nil, fmt.Errorf("telegram: read file: %w", err)
	}
	if len(data) > limit {
		return nil, tooLarge
	}
	if len(data) == 0 {
		return nil, errors.New("telegram: downloaded file is empty")
	}
	return data, nil
}

// --- the receipt -----------------------------------------------------------------

// receiptOf turns a recognised receipt into what its card shows and saves,
// nil when ext is no receipt with something to pay. A printed date is kept
// when it lies within 13 months back and one month ahead (anything else is a
// misread: today), the printed month when it is plausible
// (receiptPeriodOK), else the month before the payment.
func (b *Bot) receiptOf(user *domain.User, s *domain.HomeSettings, ext *ocr.Extraction) *domain.Receipt {
	amount, ok := ext.TotalMinor()
	if !ext.IsReceipt() || !ok || amount <= 0 {
		return nil
	}
	r := &domain.Receipt{Amount: amount, Currency: homeCurrencyOf(s)}
	if cur, ok := ext.CurrencyCode(); ok {
		r.Currency = cur
	} else if printed := strings.TrimSpace(ext.Currency); printed != "" {
		r.Foreign = truncateRunes(printed, 8)
	}
	printedDate, hasDate := ext.ParsedDate()
	var printedPeriod *domain.Period
	if p, ok := ext.ParsedPeriod(); ok {
		printedPeriod = &p
	}
	r.Date, r.Period, r.PrintedDate = b.receiptWhen(user, printedDate, hasDate, printedPeriod)
	cat, ok := ext.UtilityCategory()
	if !ok {
		cat = domain.CategoryOther
	}
	switch items := ext.MinorItems(); {
	case len(items) >= 2:
		for _, it := range items {
			r.Items = append(r.Items, domain.ReceiptItem{Name: truncateRunes(it.Name, maxItemNote), Category: it.Category, Amount: it.Amount})
		}
		cat = commonCategory(r.Items)
	case len(items) == 1 && (cat == domain.CategoryOther || cat == domain.CategoryUtilities):
		cat = items[0].Category
	}
	r.Category = cat
	return r
}

// receiptWhen is the payment date and the month of a receipt, as the card
// keeps them ("2006-01-02", "2006-01"): the printed date when it lies
// within 13 months back and tomorrow (a day for the time zones), today
// otherwise, with the printed date returned as rejected; the printed month
// when it is plausible (receiptPeriodOK), else the month before the
// payment.
func (b *Bot) receiptWhen(user *domain.User, printed time.Time, hasDate bool, printedPeriod *domain.Period) (date, period, rejected string) {
	now := b.now().In(user.Location())
	today := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, now.Location())
	day := today
	if hasDate {
		d := time.Date(printed.Year(), printed.Month(), printed.Day(), 0, 0, 0, 0, now.Location())
		if !d.Before(today.AddDate(0, -13, 0)) && !d.After(today.AddDate(0, 0, 1)) {
			day = d
		} else {
			rejected = d.Format(isoDate)
		}
	}
	cur := domain.PeriodOf(now)
	p := domain.PeriodOf(day).Prev()
	if printedPeriod != nil && receiptPeriodOK(cur, *printedPeriod) {
		p = *printedPeriod
	} else if !receiptPeriodOK(cur, p) {
		p = cur.Prev()
	}
	return day.Format(isoDate), p.String(), rejected
}

// receiptPeriodOK accepts the month printed on a receipt when it is a year
// back at most and not after the next month (cur is the current one).
func receiptPeriodOK(cur, p domain.Period) bool {
	return !p.Before(cur.AddMonths(-12)) && !cur.Next().Before(p)
}

// commonCategory is the utility all the services share, CategoryUtilities
// when they are of several.
func commonCategory(items []domain.ReceiptItem) domain.UtilityCategory {
	for _, it := range items[1:] {
		if it.Category != items[0].Category {
			return domain.CategoryUtilities
		}
	}
	return items[0].Category
}

// itemsSum adds the services up.
func itemsSum(items []domain.ReceiptItem) int64 {
	var sum int64
	for _, it := range items {
		sum += it.Amount
	}
	return sum
}

// receiptPeriodOf is the month the bill of r is for (cur is the current
// month; a receipt without one is for the month before).
func receiptPeriodOf(r *domain.Receipt, cur domain.Period) domain.Period {
	if p, err := domain.ParsePeriod(r.Period); err == nil {
		return p
	}
	return cur.Prev()
}

// receiptDateOf is the payment date of r in loc (today when it has none).
func receiptDateOf(r *domain.Receipt, loc *time.Location, now time.Time) time.Time {
	if d, ok := parseISODate(r.Date, loc); ok {
		return d
	}
	now = now.In(loc)
	return time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, loc)
}

// homeCurrencyOf is the household currency of the settings s: the one of
// the rent, or of the payments of an owned home.
func homeCurrencyOf(s *domain.HomeSettings) domain.Currency {
	if s != nil && s.RentCurrency.Valid() {
		return s.RentCurrency
	}
	return domain.DefaultHomeSettings(0).RentCurrency
}

// truncateRunes trims s and cuts it to at most n characters.
func truncateRunes(s string, n int) string {
	s = strings.TrimSpace(s)
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	return strings.TrimSpace(string([]rune(s)[:n]))
}

// itemLines renders the services of a receipt, one per line: the category
// and, when it says more, the service as printed.
func (b *Bot) itemLines(lang domain.Language, items []domain.ReceiptItem, cur domain.Currency) string {
	lines := make([]string, 0, len(items))
	for _, it := range items {
		label := b.categoryName(lang, string(it.Category))
		if it.Name != "" && !strings.EqualFold(it.Name, label) {
			label += " (" + it.Name + ")"
		}
		if it.Fee > 0 {
			lines = append(lines, b.t(lang, "finance.ocr_item_line_fee", map[string]any{
				"Item": label, "Amount": money(lang, it.Amount, cur), "Fee": money(lang, it.Fee, cur),
			}))
			continue
		}
		lines = append(lines, b.t(lang, "finance.ocr_item_line", map[string]any{"Item": label, "Amount": money(lang, it.Amount, cur)}))
	}
	return strings.Join(lines, "\n")
}

// --- the card --------------------------------------------------------------------

// receiptCard shows the receipt read from p for the user's check: the
// services or the total, the month and the date, the notes on the currency
// and on how sure the reading is; saved as one bill or per service (the
// main row), edited or moved to another month, its currency set to the
// home's, read again, or dropped on a row of its own.
func (b *Bot) receiptCard(ctx context.Context, lang domain.Language, user *domain.User, s *domain.HomeSettings, p *domain.Photo) (string, *models.InlineKeyboardMarkup) {
	r := p.Receipt
	loc := user.Location()
	now := b.now()
	period := b.monthName(lang, receiptPeriodOf(r, domain.PeriodOf(now.In(loc))))
	date := b.shortDate(lang, receiptDateOf(r, loc, now))
	itemised := len(r.Items) >= 2
	var lines []string
	if itemised {
		lines = append(lines, b.t(lang, "finance.ocr_receipt_items", map[string]any{
			"Items": b.itemLines(lang, r.Items, r.Currency), "Total": money(lang, r.Amount, r.Currency), "Period": period, "Date": date,
		}))
		if sum := itemsSum(r.Items); sum != r.Amount {
			lines = append(lines, b.t(lang, "finance.ocr_items_mismatch", map[string]any{
				"Sum": money(lang, sum, r.Currency), "Total": money(lang, r.Amount, r.Currency),
			}))
		}
	} else {
		lines = append(lines, b.t(lang, "finance.ocr_receipt", map[string]any{
			"Amount": money(lang, r.Amount, r.Currency), "Category": b.categoryName(lang, string(r.Category)), "Period": period, "Date": date,
		}))
	}
	if r.Fee > 0 {
		lines = append(lines, b.t(lang, "finance.receipt_fee", map[string]any{"Fee": money(lang, r.Fee, r.Currency)}))
	}
	switch {
	case r.Photos > 1 && p.Purpose == domain.PhotoDocument:
		lines = append(lines, b.n(lang, "finance.receipt_files", r.Photos))
	case r.Photos > 1:
		lines = append(lines, b.n(lang, "finance.receipt_photos", r.Photos))
	}
	if printed, ok := parseISODate(r.PrintedDate, loc); ok {
		key := "finance.receipt_date_old"
		if printed.After(receiptDateOf(r, loc, now)) {
			key = "finance.receipt_date_future"
		}
		lines = append(lines, b.t(lang, key, map[string]any{"Printed": b.shortDate(lang, printed), "Date": date}))
	}
	id := strconv.FormatInt(p.ID, 10)
	// The same bill typed by hand before (or the same file sent twice) is
	// said on the card: saving it adds another payment, unless it replaces
	// the one recorded.
	var replaceRow []models.InlineKeyboardButton
	if dup := b.receiptDuplicate(ctx, user, r); dup != nil {
		billPeriod := receiptPeriodOf(r, domain.PeriodOf(now.In(loc)))
		lines = append(lines, b.t(lang, "finance.receipt_duplicate", map[string]any{
			"Period": b.monthName(lang, billPeriod), "Line": b.paymentLine(lang, dup, loc),
		}))
		replaceRow = row(btn(b.t(lang, "finance.btn_receipt_replace"), cbPhoto+"rr:"+id+":"+strconv.FormatInt(dup.ID, 10)))
	}
	var currencyRow []models.InlineKeyboardButton
	switch home := homeCurrencyOf(s); {
	case r.Foreign != "":
		lines = append(lines, b.t(lang, "finance.ocr_currency_unknown", map[string]any{"Printed": r.Foreign, "Currency": string(r.Currency)}))
	case r.Currency != home:
		// The bill keeps the currency of the receipt unless the user says
		// it is the home's; reports sum it apart from the household
		// currency.
		lines = append(lines, b.t(lang, "finance.ocr_currency_mismatch", map[string]any{"Recognised": string(r.Currency), "Home": string(home)}))
		currencyRow = row(btn(b.t(lang, "finance.btn_receipt_currency", map[string]any{"Currency": string(home)}), cbPhoto+"cur:"+id+":"+string(home)))
	}
	if p.Confidence > 0 && p.Confidence < 0.5 {
		lines = append(lines, b.t(lang, "finance.ocr_low_confidence"))
	}
	if notes := b.failureNotes(lang, user, p); notes != "" {
		lines = append(lines, notes)
	}
	var rows [][]models.InlineKeyboardButton
	if itemised {
		lines = append(lines, "", b.t(lang, "finance.receipt_save_items_q"))
		rows = append(rows, row(btn(b.t(lang, "finance.btn_save_items"), cbPhoto+"ri:"+id), btn(b.t(lang, "finance.btn_save_total"), cbPhoto+"rs:"+id)))
	} else {
		lines = append(lines, "", b.t(lang, "finance.receipt_save_q"))
		rows = append(rows, row(btn(b.t(lang, "finance.btn_save"), cbPhoto+"rs:"+id)))
	}
	if replaceRow != nil {
		rows = append(rows, replaceRow)
	}
	rows = append(rows, append(row(btn(b.t(lang, "finance.btn_edit"), cbPhoto+"re:"+id)), b.photoPeriodRow(lang, user, p)...))
	if len(receiptServices(p)) > 0 {
		// The utility of a service read from a file: set once, remembered.
		rows = append(rows, row(btn(b.t(lang, "finance.btn_receipt_categories"), cbPhoto+"cat:"+id)))
	}
	if currencyRow != nil {
		rows = append(rows, currencyRow)
	}
	if again, ok := b.rereadButton(lang, s, p); ok {
		rows = append(rows, row(again))
	}
	rows = append(rows, row(btn(b.t(lang, "finance.btn_photo_delete"), cbPhoto+"del:"+id)))
	return strings.Join(lines, "\n"), keyboard(rows...)
}

// receiptDuplicate is the bill of the same utility, amount and month the
// receipt r would record again, nil when there is none.
func (b *Bot) receiptDuplicate(ctx context.Context, user *domain.User, r *domain.Receipt) *domain.Payment {
	billPeriod := receiptPeriodOf(r, domain.PeriodOf(b.now().In(user.Location())))
	return b.duplicateBill(ctx, user.ID, r.Category, r.Amount, r.Currency, billPeriod)
}

// --- saving ----------------------------------------------------------------------

// saveReceipt records the receipt of p from its card: one bill for the
// total, or one per service (perService). When a bill cannot be stored the
// card comes back without the services saved already. replace, when set,
// is the bill recorded before that the receipt takes the place of: it is
// deleted once the receipt is saved, never before.
func (b *Bot) saveReceipt(ctx context.Context, c *call, s *domain.HomeSettings, p *domain.Photo, perService bool, replace *domain.Payment) error {
	perService = perService && len(p.Receipt.Items) >= 2
	pays, err := b.deps.Photos.SaveReceipt(ctx, p, b.receiptBills(c, p, perService), perService)
	if service.ValidationReason(err) == service.ReasonPhoto && len(pays) == 0 {
		b.answer(ctx, c, b.t(c.lang, "finance.photo_already"), false)
		return nil
	}
	if err != nil {
		// The receipt waits again, without the services saved already.
		if fresh, gerr := b.deps.Photos.Get(ctx, c.home.ID, p.ID); gerr == nil && fresh.Status == domain.PhotoReview {
			text, kb := b.photoCard(ctx, c.lang, c.home, s, fresh)
			b.edit(ctx, c, text, kb)
		}
		return err
	}
	b.log.Info("telegram: receipt saved", "user", c.home.ID, "photo", p.ID, "bills", len(pays), "period", pays[0].Period.String())
	replaced := ""
	if replace != nil {
		if err := b.deps.Bills.Replace(ctx, c.home.ID, replace, p.ID); err != nil {
			// The receipt is saved: the old bill stays, for the person to
			// undo from the reports.
			b.log.Error("telegram: delete the bill the receipt replaces", "user", c.home.ID, "payment", replace.ID, "err", err)
		} else {
			b.log.Info("telegram: bill replaced by a receipt", "user", c.home.ID, "payment", replace.ID, "photo", p.ID)
			replaced = b.t(c.lang, "finance.receipt_replaced", map[string]any{"Line": b.paymentLine(c.lang, replace, c.home.Location())}) + "\n"
		}
	}
	b.answer(ctx, c, b.t(c.lang, "finance.saved_toast"), false)
	if len(pays) == 1 {
		// The card of the payment: its month, date and note corrected, or
		// undone.
		text, kb := b.paymentCard(c, pays[0], false)
		b.edit(ctx, c, replaced+text, kb)
		return nil
	}
	b.edit(ctx, c, replaced+b.receiptSavedText(c, pays), nil)
	return nil
}

// receiptBills are the bills of the receipt of p: one per service, or one
// for the total (the caption is the note, as it is of a service without a
// name).
func (b *Bot) receiptBills(c *call, p *domain.Photo, perService bool) []service.ReceiptBill {
	r := p.Receipt
	period := receiptPeriodOf(r, b.currentPeriod(c))
	paidAt := receiptDateOf(r, c.home.Location(), b.now())
	if !perService {
		return []service.ReceiptBill{{Category: r.Category, Amount: r.Amount, Currency: r.Currency, Period: period, PaidAt: paidAt, Note: p.Caption}}
	}
	bills := make([]service.ReceiptBill, 0, len(r.Items))
	for _, it := range r.Items {
		note := it.Name
		if note == "" {
			note = p.Caption
		}
		bills = append(bills, service.ReceiptBill{Category: it.Category, Amount: it.Amount, Currency: r.Currency, Period: period, PaidAt: paidAt, Note: note})
	}
	return bills
}

// receiptSavedText confirms the bills recorded from a receipt.
func (b *Bot) receiptSavedText(c *call, pays []*domain.Payment) string {
	if len(pays) == 1 {
		return b.billSavedText(c, pays[0])
	}
	items := make([]domain.ReceiptItem, 0, len(pays))
	var total int64
	for _, pay := range pays {
		items = append(items, domain.ReceiptItem{Name: pay.Note, Category: domain.UtilityCategory(pay.Category), Amount: pay.Amount})
		total += pay.Amount
	}
	first := pays[0]
	return b.t(c.lang, "finance.bills_saved_items", map[string]any{
		"Period": b.monthName(c.lang, first.Period),
		"Total":  money(c.lang, total, first.Currency),
		"Date":   b.shortDate(c.lang, first.PaidAt.In(c.home.Location())),
		"Items":  b.itemLines(c.lang, items, first.Currency),
	})
}

// --- editing ---------------------------------------------------------------------

// editReceipt hands the receipt of p to the bill dialogue, every recognised
// value (its month and currency included) a "Keep" button away. The card
// keeps its buttons: the bill is recorded through the photo, so either of
// them saves it once, and the card says so.
func (b *Bot) editReceipt(ctx context.Context, c *call, p *domain.Photo) {
	if !b.dialogueGivesWay(ctx, c) {
		return
	}
	r := p.Receipt
	data := map[string]any{
		keyBillCategory:  string(r.Category),
		keyBillAmount:    r.Amount,
		keyBillCurrency:  string(r.Currency),
		keyBillPeriod:    r.Period,
		keyBillPeriodSet: true,
		keyBillDate:      r.Date,
		keyBillNote:      p.Caption,
		keyBillSource:    string(domain.SourceOCR),
		keyBillPrefilled: true,
		keyBillPhoto:     p.ID,
	}
	if err := b.fsm.Start(ctx, c.actor.ID, stBillCategory, data); err != nil {
		b.reportError(ctx, c, err)
		return
	}
	b.answer(ctx, c, "", false)
	s := &fsm.Session{UserID: c.home.ID, State: stBillCategory, Data: data}
	text, kb := b.billCategoryPrompt(ctx, c, s)
	b.reply(ctx, c, b.t(c.lang, "finance.ocr_edit_receipt")+"\n\n"+text, kb)
}

// dialogueGivesWay reports whether a card button may start a dialogue: the
// user is idle, answering the value prompt of a photo or waited on for more
// files of a receipt (both give way). Any other dialogue is not replaced:
// the user is asked to finish it first.
func (b *Bot) dialogueGivesWay(ctx context.Context, c *call) bool {
	sess, err := b.fsm.Current(ctx, c.actor.ID)
	if err != nil {
		b.reportError(ctx, c, err)
		return false
	}
	if sess == nil || sess.State == fsm.StateIdle || sess.State == stPhotoValue || sess.State == stBillReceipt {
		return true
	}
	b.dialogueBusy(ctx, c)
	return false
}

// dialogueBusy tells the user that a dialogue in progress keeps a button
// from starting another: as the alert of the button, or as a message when
// the button was answered already (a meter picked on the card).
func (b *Bot) dialogueBusy(ctx context.Context, c *call) {
	msg := b.t(c.lang, "bot.dialog_active")
	if c.in.kind == inputCallback && !c.answered {
		b.answer(ctx, c, msg, true)
		return
	}
	b.reply(ctx, c, msg, nil)
}
