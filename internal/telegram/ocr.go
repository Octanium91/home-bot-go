package telegram

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"

	"github.com/Octanium91/home-bot-go/internal/domain"
	"github.com/Octanium91/home-bot-go/internal/fsm"
	"github.com/Octanium91/home-bot-go/internal/ocr"
)

// ocr.go confirms a receipt read from a photo (spec 1.6). Photos reach the
// readers through the photo queue (photos.go); when a reader recognises a
// receipt, the "Amount X CUR, category, month, date - save as a utility
// bill?" message replaces the photo's progress message with Save / Edit /
// Cancel buttons. Save records the bill with source "ocr" in the currency
// of the receipt (a note says when it is not the household one) for the
// month printed on it, else the month before the payment; Edit starts the
// bill_* dialogue prefilled with the recognised values (bills.go).
//
// The pending receipt lives in the FSM session of the ocr_confirm state, so
// a restart between the photo and the button press loses nothing. The
// session also remembers which message carries the live keyboard
// (keyOCRMsg): the button payloads are constant, so a Save left on an
// earlier, cancelled result must not act on a later receipt.

const (
	// maxOCRPhotoBytes caps a photo handed to the readers.
	maxOCRPhotoBytes = 10 << 20
	// ocrDownloadTimeout bounds the GetFile + download of one photo.
	ocrDownloadTimeout = 30 * time.Second
)

// errPhotoTooLarge is returned by downloadPhoto for photos over the cap.
var errPhotoTooLarge = errors.New("telegram: photo exceeds the OCR size limit")

// editOCR replaces the progress message of a photo (a plain edit by id: the
// call was built by the photo reader, not from a callback). It returns the
// id of the message that carries the text, which differs from the progress
// message when the edit was refused and the text had to be sent instead.
func (b *Bot) editOCR(ctx context.Context, c *call, text string, kb *models.InlineKeyboardMarkup) int {
	id, err := b.editText(ctx, c.chatID, c.in.messageID, text, kb)
	if err != nil {
		b.log.Warn("telegram: edit OCR result", "chat", c.chatID, "err", err)
		return c.in.messageID
	}
	return id
}

// downloadPhoto fetches a Telegram file within ocrDownloadTimeout and the
// maxOCRPhotoBytes cap.
func (b *Bot) downloadPhoto(ctx context.Context, fileID string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, ocrDownloadTimeout)
	defer cancel()
	f, err := b.api.GetFile(ctx, &bot.GetFileParams{FileID: fileID})
	if err != nil {
		return nil, fmt.Errorf("telegram: getFile: %w", err)
	}
	if f.FileSize > maxOCRPhotoBytes {
		return nil, errPhotoTooLarge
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
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxOCRPhotoBytes+1))
	if err != nil {
		return nil, fmt.Errorf("telegram: read file: %w", err)
	}
	if len(data) > maxOCRPhotoBytes {
		return nil, errPhotoTooLarge
	}
	if len(data) == 0 {
		return nil, errors.New("telegram: downloaded file is empty")
	}
	return data, nil
}

// ocrKeyboard is the Save / Edit / Cancel row.
func (b *Bot) ocrKeyboard(lang domain.Language) *models.InlineKeyboardMarkup {
	return keyboard(row(
		btn(b.t(lang, "finance.btn_save"), cbOCR+"save"),
		btn(b.t(lang, "finance.btn_edit"), cbOCR+"edit"),
		btn(b.t(lang, "core.cancel"), cbOCR+"cancel"),
	))
}

// showExtraction turns a recognised receipt into the confirmation message.
// c.in carries the progress message (messageID), the photo (fileID) and its
// caption (text). The ocr_confirm dialogue is only started when the user is
// idle: a dialogue begun while the model was busy is not interrupted, the
// result is shown without buttons instead. The message is edited before the
// session is started so that the id stored under keyOCRMsg is the one that
// really carries the keyboard (the edit may fall back to a new message).
func (b *Bot) showExtraction(ctx context.Context, c *call, ext *ocr.Extraction) {
	data, text := b.pendingExtraction(ctx, c, ext)
	if data == nil {
		b.editOCR(ctx, c, text, nil)
		return
	}
	if sess, err := b.fsm.Current(ctx, c.user.ID); err != nil {
		b.log.Warn("telegram: load dialogue before OCR confirm", "user", c.user.ID, "err", err)
	} else if sess != nil && sess.State != fsm.StateIdle {
		b.editOCR(ctx, c, text+"\n\n"+b.t(c.lang, "finance.ocr_busy"), nil)
		return
	}
	msgID := b.editOCR(ctx, c, text, b.ocrKeyboard(c.lang))
	data[keyOCRMsg] = msgID
	if err := b.fsm.Start(ctx, c.user.ID, stOCRConfirm, data); err != nil {
		b.log.Error("telegram: start OCR confirmation", "user", c.user.ID, "err", err)
		c.in.messageID = msgID
		b.editOCR(ctx, c, b.t(c.lang, "core.error_generic"), nil)
		return
	}
}

// pendingExtraction converts a recognised receipt into the ocr_confirm
// session data and the confirmation text. data is nil when the photo
// yielded nothing to save; text then explains that.
func (b *Bot) pendingExtraction(ctx context.Context, c *call, ext *ocr.Extraction) (data map[string]any, text string) {
	lang := c.lang
	amount, ok := ext.AmountMinor()
	if !ext.IsReceipt() || !ok || amount <= 0 {
		return nil, b.ocrNothingText(lang, ext)
	}
	var sb strings.Builder
	data = map[string]any{keyOCRFile: c.in.fileID, keyOCRNote: c.in.text}
	home := b.homeCurrency(ctx, c)
	cur, ok := ext.CurrencyCode()
	if !ok {
		cur = home
	}
	cat, catOK := ext.UtilityCategory()
	if !catOK {
		cat = domain.CategoryOther
	}
	date, hasDate := ext.ParsedDate()
	if hasDate {
		date = time.Date(date.Year(), date.Month(), date.Day(), 0, 0, 0, 0, c.user.Location())
	} else {
		date = b.today(c)
	}
	// The month the bill is for: printed on it, else the month before the
	// payment (utilities are paid for the month behind).
	period := domain.PeriodOf(date).Prev()
	if p, ok := ext.ParsedPeriod(); ok && receiptPeriodOK(b.currentPeriod(c), p) {
		period = p
	}
	data[keyOCRKind] = ocr.KindReceipt
	data[keyOCRAmount] = amount
	data[keyOCRCurrency] = string(cur)
	data[keyOCRCategory] = string(cat)
	data[keyOCRDate] = date.Format(isoDate)
	data[keyOCRPeriod] = period.String()
	sb.WriteString(b.t(lang, "finance.ocr_receipt", map[string]any{
		"Amount":   money(amount, cur),
		"Category": b.categoryName(lang, string(cat)),
		"Period":   b.periodName(lang, period),
		"Date":     b.formatDate(lang, date),
	}))
	if cur != home {
		// The bill keeps the currency of the receipt; reports sum it apart
		// from the household currency.
		sb.WriteString("\n\n")
		sb.WriteString(b.t(lang, "finance.ocr_currency_mismatch", map[string]any{
			"Recognised": string(cur), "Home": string(home),
		}))
	}
	if ext.Confidence > 0 && ext.Confidence < 0.5 {
		sb.WriteString("\n")
		sb.WriteString(b.t(lang, "finance.ocr_low_confidence"))
	}
	return data, sb.String()
}

// receiptPeriodOK accepts the month printed on a receipt when it is a year
// back at most and not after the next month (cur is the current one).
func receiptPeriodOK(cur, p domain.Period) bool {
	return !p.Before(cur.AddMonths(-12)) && !cur.Next().Before(p)
}

// ocrCurrency is the currency of the pending receipt, the household one
// when none was recognised.
func (b *Bot) ocrCurrency(ctx context.Context, c *call, s *fsm.Session) domain.Currency {
	if cur := domain.Currency(s.String(keyOCRCurrency)); cur.Valid() {
		return cur
	}
	return b.homeCurrency(ctx, c)
}

// ocrNothingText explains that nothing usable was recognised, quoting the
// model's transcription when there is one.
func (b *Bot) ocrNothingText(lang domain.Language, ext *ocr.Extraction) string {
	text := b.t(lang, "finance.ocr_nothing")
	if ext != nil && strings.TrimSpace(ext.Text) != "" {
		text += "\n\n" + strings.TrimSpace(ext.Text)
	}
	return text
}

// stOCRConfirm handles the Save / Edit / Cancel buttons of ocr_confirm. Only
// the message recorded under keyOCRMsg carries the live keyboard: a press
// from any other message (an earlier result whose dialogue was cancelled)
// is refused as stale and loses its buttons. Unrelated input re-sends the
// buttons under a hint and moves the live keyboard to that message.
func (b *Bot) stOCRConfirm(ctx context.Context, c *call, s *fsm.Session, ev fsm.Event) (fsm.State, error) {
	if ev.Kind != fsm.EventCallback || !strings.HasPrefix(ev.Data, cbOCR) {
		b.answer(ctx, c, b.t(c.lang, "core.invalid_choice"), false)
		msg, err := b.sendMarkup(ctx, c.chatID, b.t(c.lang, "finance.ocr_pending_hint"), b.ocrKeyboard(c.lang))
		if err != nil || msg == nil {
			b.log.Warn("telegram: send OCR hint", "chat", c.chatID, "err", err)
			return s.State, nil
		}
		if old := s.Int(keyOCRMsg); old != 0 && old != msg.ID {
			b.setKeyboard(ctx, c.chatID, old, nil)
		}
		s.Set(keyOCRMsg, msg.ID)
		return s.State, nil
	}
	if live := s.Int(keyOCRMsg); live != 0 && ev.MessageID != live {
		b.answer(ctx, c, b.t(c.lang, "bot.callback_expired"), false)
		b.dropKeyboard(ctx, c)
		return s.State, nil
	}
	switch strings.TrimPrefix(ev.Data, cbOCR) {
	case "cancel":
		b.answer(ctx, c, "", false)
		b.edit(ctx, c, b.t(c.lang, "core.cancelled"), nil)
		return fsm.StateIdle, nil
	case "save":
		return b.ocrSave(ctx, c, s)
	case "edit":
		return b.ocrEdit(ctx, c, s)
	default:
		b.answer(ctx, c, b.t(c.lang, "core.invalid_choice"), false)
		return s.State, nil
	}
}

// ocrSave stores the recognised receipt as it is, in its currency and for
// its month.
func (b *Bot) ocrSave(ctx context.Context, c *call, s *fsm.Session) (fsm.State, error) {
	if s.String(keyOCRKind) != ocr.KindReceipt {
		b.answer(ctx, c, b.t(c.lang, "core.invalid_choice"), false)
		return fsm.StateIdle, nil
	}
	loc := c.user.Location()
	cat := domain.UtilityCategory(s.String(keyOCRCategory))
	if !cat.Valid() {
		cat = domain.CategoryOther
	}
	date, ok := parseISODate(s.String(keyOCRDate), loc)
	if !ok {
		date = b.today(c)
	}
	period, err := domain.ParsePeriod(s.String(keyOCRPeriod))
	if err != nil {
		period = domain.PeriodOf(date).Prev()
	}
	pay, err := b.deps.Bills.Add(ctx, c.user.ID, cat, s.Int64(keyOCRAmount), b.ocrCurrency(ctx, c, s), period, date, s.String(keyOCRNote), domain.SourceOCR)
	if err != nil {
		return s.State, err
	}
	b.log.Info("telegram: OCR bill recorded", "user", c.user.ID, "category", cat, "amount", pay.Amount, "period", pay.Period.String())
	b.answer(ctx, c, b.t(c.lang, "finance.saved_toast"), false)
	b.edit(ctx, c, b.billSavedText(c, pay), nil)
	return fsm.StateIdle, nil
}

// ocrEdit hands the recognised receipt to the bill_* steps with "Keep"
// buttons, for its month and in its currency (the amount step can switch
// both). The FSM lock is held, so the handler switches the session data and
// returns the next state itself.
func (b *Bot) ocrEdit(ctx context.Context, c *call, s *fsm.Session) (fsm.State, error) {
	if s.String(keyOCRKind) != ocr.KindReceipt {
		b.answer(ctx, c, b.t(c.lang, "core.invalid_choice"), false)
		return fsm.StateIdle, nil
	}
	s.Data = map[string]any{
		keyBillCategory:  s.String(keyOCRCategory),
		keyBillAmount:    s.Int64(keyOCRAmount),
		keyBillCurrency:  string(b.ocrCurrency(ctx, c, s)),
		keyBillPeriod:    s.String(keyOCRPeriod),
		keyBillDate:      s.String(keyOCRDate),
		keyBillNote:      s.String(keyOCRNote),
		keyBillSource:    string(domain.SourceOCR),
		keyBillPrefilled: true,
	}
	b.answer(ctx, c, "", false)
	b.edit(ctx, c, b.t(c.lang, "finance.ocr_edit_receipt"), nil)
	text, kb := b.billCategoryPrompt(ctx, c, s)
	b.reply(ctx, c, text, kb)
	return stBillCategory, nil
}
