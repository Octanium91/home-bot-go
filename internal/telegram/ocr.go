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
// receipt, the "Amount X CUR, category, date - save as a utility bill?"
// message replaces the photo's progress message with Save / Edit / Cancel
// buttons. Save records the bill with source "ocr", Edit starts the bill_*
// dialogue prefilled with the recognised values (bills.go). Bills are stored
// in the household currency (bills.go), so a receipt recognised in another
// currency offers Edit only, and the amount is then typed in the household
// currency.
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

// ocrKeyboard is the Save / Edit / Cancel row; Save is left out when the
// recognised values cannot be stored as they are (foreign currency).
func (b *Bot) ocrKeyboard(lang domain.Language, saveable bool) *models.InlineKeyboardMarkup {
	var buttons []models.InlineKeyboardButton
	if saveable {
		buttons = append(buttons, btn(b.t(lang, "finance.btn_save"), cbOCR+"save"))
	}
	buttons = append(buttons,
		btn(b.t(lang, "finance.btn_edit"), cbOCR+"edit"),
		btn(b.t(lang, "core.cancel"), cbOCR+"cancel"),
	)
	return keyboard(buttons)
}

// showExtraction turns a recognised receipt into the confirmation message.
// c.in carries the progress message (messageID), the photo (fileID) and its
// caption (text). The ocr_confirm dialogue is only started when the user is
// idle: a dialogue begun while the model was busy is not interrupted, the
// result is shown without buttons instead. The message is edited before the
// session is started so that the id stored under keyOCRMsg is the one that
// really carries the keyboard (the edit may fall back to a new message).
func (b *Bot) showExtraction(ctx context.Context, c *call, ext *ocr.Extraction) {
	data, text, saveable := b.pendingExtraction(ctx, c, ext)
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
	msgID := b.editOCR(ctx, c, text, b.ocrKeyboard(c.lang, saveable))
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
// yielded nothing to save; text then explains that. saveable reports
// whether the values can be stored as they are (a receipt in a currency
// other than the household one must go through Edit).
func (b *Bot) pendingExtraction(ctx context.Context, c *call, ext *ocr.Extraction) (data map[string]any, text string, saveable bool) {
	lang := c.lang
	amount, ok := ext.AmountMinor()
	if !ext.IsReceipt() || !ok || amount <= 0 {
		return nil, b.ocrNothingText(lang, ext), false
	}
	var sb strings.Builder
	data = map[string]any{keyOCRFile: c.in.fileID, keyOCRNote: c.in.text}
	saveable = true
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
	data[keyOCRKind] = ocr.KindReceipt
	data[keyOCRAmount] = amount
	data[keyOCRCurrency] = string(cur)
	data[keyOCRCategory] = string(cat)
	data[keyOCRDate] = date.Format(isoDate)
	sb.WriteString(b.t(lang, "finance.ocr_receipt", map[string]any{
		"Amount":   money(amount, cur),
		"Category": b.categoryName(lang, string(cat)),
		"Date":     b.formatDate(lang, date),
	}))
	if cur != home {
		// Reports sum one currency per household (bills.go): the amount
		// has to be entered in the household currency through Edit.
		saveable = false
		sb.WriteString("\n\n")
		sb.WriteString(b.t(lang, "finance.ocr_currency_mismatch", map[string]any{
			"Recognised": string(cur), "Home": string(home),
		}))
	}
	if ext.Confidence > 0 && ext.Confidence < 0.5 {
		sb.WriteString("\n")
		sb.WriteString(b.t(lang, "finance.ocr_low_confidence"))
	}
	return data, sb.String(), saveable
}

// ocrForeignCurrency reports whether the pending receipt was recognised in a
// currency other than the household one (home) and returns that currency.
func ocrForeignCurrency(s *fsm.Session, home domain.Currency) (domain.Currency, bool) {
	if s.String(keyOCRKind) != ocr.KindReceipt {
		return "", false
	}
	cur := domain.Currency(s.String(keyOCRCurrency))
	if !cur.Valid() || cur == home {
		return "", false
	}
	return cur, true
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
		_, foreign := ocrForeignCurrency(s, b.homeCurrency(ctx, c))
		msg, err := b.sendMarkup(ctx, c.chatID, b.t(c.lang, "finance.ocr_pending_hint"), b.ocrKeyboard(c.lang, !foreign))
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

// ocrSave stores the recognised receipt as it is. A receipt in a currency
// other than the household one cannot be saved blindly and goes through
// Edit instead (the user types the amount in the household currency).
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
	cur := b.homeCurrency(ctx, c)
	if _, foreign := ocrForeignCurrency(s, cur); foreign {
		return b.ocrEdit(ctx, c, s)
	}
	date, ok := parseISODate(s.String(keyOCRDate), loc)
	if !ok {
		date = b.today(c)
	}
	pay, err := b.deps.Bills.Add(ctx, c.user.ID, cat, s.Int64(keyOCRAmount), cur, domain.PeriodOf(date), date, s.String(keyOCRNote), domain.SourceOCR)
	if err != nil {
		return s.State, err
	}
	b.log.Info("telegram: OCR bill recorded", "user", c.user.ID, "category", cat, "amount", pay.Amount, "period", pay.Period.String())
	b.answer(ctx, c, b.t(c.lang, "finance.saved_toast"), false)
	b.edit(ctx, c, b.billSavedText(c, pay), nil)
	return fsm.StateIdle, nil
}

// ocrEdit hands the recognised receipt to the bill_* steps with "Keep"
// buttons. The FSM lock is held, so the handler switches the session data
// and returns the next state itself.
//
// The bill is always entered in the household currency; an amount
// recognised in another currency is in the wrong unit and is therefore not
// offered as a "Keep" value.
func (b *Bot) ocrEdit(ctx context.Context, c *call, s *fsm.Session) (fsm.State, error) {
	if s.String(keyOCRKind) != ocr.KindReceipt {
		b.answer(ctx, c, b.t(c.lang, "core.invalid_choice"), false)
		return fsm.StateIdle, nil
	}
	cur := b.homeCurrency(ctx, c)
	amount := s.Int64(keyOCRAmount)
	if _, foreign := ocrForeignCurrency(s, cur); foreign {
		amount = 0
	}
	s.Data = map[string]any{
		keyBillCategory:  s.String(keyOCRCategory),
		keyBillAmount:    amount,
		keyBillCurrency:  string(cur),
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
