package telegram

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"runtime/debug"
	"strings"
	"time"

	"github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"

	"github.com/Octanium91/home-bot-go/internal/domain"
	"github.com/Octanium91/home-bot-go/internal/fsm"
	"github.com/Octanium91/home-bot-go/internal/ollama"
)

// ocr.go implements the photo path of spec 1.6: a photo sent outside any
// dialogue is downloaded and handed to the Ollama vision model (Deps.OCR).
// The recognised values are shown with Save / Edit / Cancel buttons:
//
//   - receipt: "Amount X CUR, category, date - save as a utility bill?";
//     Save records the bill with source "ocr", Edit starts the bill_*
//     dialogue prefilled with the recognised values (bills.go). Bills are
//     stored in the household currency (bills.go), so a receipt recognised
//     in another currency offers Edit only, and the amount is then typed in
//     the household currency;
//   - meter: "Meter <type> reading N - save?"; Save records the reading for
//     the current month with source "ocr" and the photo file id, Edit
//     starts the meter_input_* dialogue with the recognised value as a
//     "Keep" option (meters.go).
//
// Recognition runs in a goroutine with its own context (the Telegram update
// handler must not block for up to two minutes); the "processing…" message
// is edited with the outcome. The pending extraction lives in the FSM
// session of the ocr_confirm state, so a restart between the photo and the
// button press loses nothing. The session also remembers which message
// carries the live keyboard (keyOCRMsg): the button payloads are constant,
// so a Save left on an earlier, cancelled result must not act on a later
// extraction.

const (
	// maxOCRPhotoBytes caps a photo handed to the vision model.
	maxOCRPhotoBytes = 10 << 20
	// ocrDownloadTimeout bounds the GetFile + download of one photo.
	ocrDownloadTimeout = 30 * time.Second
	// defaultOCRTimeout is used when the configuration has no Ollama timeout.
	defaultOCRTimeout = 2 * time.Minute
)

// errPhotoTooLarge is returned by downloadPhoto for photos over the cap.
var errPhotoTooLarge = errors.New("telegram: photo exceeds the OCR size limit")

// ocrEnabled reports whether the OCR integration is configured.
func (b *Bot) ocrEnabled() bool {
	return b.deps.OCR != nil && b.deps.OCR.Enabled()
}

// handlePhoto is the router's entry point for photos outside a dialogue.
func (b *Bot) handlePhoto(ctx context.Context, c *call) {
	if !b.ocrEnabled() {
		b.replyT(ctx, c, "finance.ocr_disabled")
		return
	}
	msg, err := b.sendMarkup(ctx, c.chatID, b.t(c.lang, "finance.ocr_processing"), nil)
	if err != nil {
		b.log.Warn("telegram: send OCR placeholder", "chat", c.chatID, "err", err)
		return
	}
	b.typing(ctx, c.chatID)
	go b.runOCR(c.user, c.lang, c.chatID, msg.ID, c.in.fileID, c.in.text)
}

// ocrTimeout returns the overall budget of one recognition: download plus
// the configured Ollama request timeout.
func (b *Bot) ocrTimeout() time.Duration {
	t := defaultOCRTimeout
	if b.cfg != nil && b.cfg.OllamaTimeout > 0 {
		t = b.cfg.OllamaTimeout
	}
	return ocrDownloadTimeout + t
}

// runOCR downloads the photo, runs the extraction and edits the
// placeholder message with the result. It runs in its own goroutine.
func (b *Bot) runOCR(user *domain.User, lang domain.Language, chatID int64, msgID int, fileID, caption string) {
	defer func() {
		if r := recover(); r != nil {
			b.log.Error("telegram: OCR goroutine panicked", "panic", r, "stack", string(debug.Stack()))
		}
	}()
	ctx, cancel := context.WithTimeout(context.Background(), b.ocrTimeout())
	defer cancel()
	c := b.newCall(user, input{kind: inputText, chatID: chatID, messageID: msgID, fileID: fileID, text: caption})
	c.lang = lang

	image, err := b.downloadPhoto(ctx, fileID)
	if err != nil {
		b.log.Warn("telegram: OCR photo download failed", "user", user.ID, "err", err)
		id := "finance.ocr_download_failed"
		if errors.Is(err, errPhotoTooLarge) {
			id = "finance.ocr_too_large"
		}
		b.editOCR(ctx, c, b.t(lang, id), nil)
		return
	}
	started := time.Now()
	ext, err := b.deps.OCR.Extract(ctx, image)
	if err != nil {
		b.log.Warn("telegram: OCR extraction failed", "user", user.ID, "err", err)
		b.editOCR(ctx, c, b.ocrErrorText(lang, err), nil)
		return
	}
	b.log.Info("telegram: OCR extraction finished", "user", user.ID, "result", ext.String(), "elapsed", time.Since(started))
	b.showExtraction(ctx, c, ext)
}

// editOCR replaces the "processing…" placeholder (a plain edit by id: the
// call was built by runOCR, not from a callback). It returns the id of the
// message that carries the text, which differs from the placeholder when
// the edit was refused and the text had to be sent instead.
func (b *Bot) editOCR(ctx context.Context, c *call, text string, kb *models.InlineKeyboardMarkup) int {
	id, err := b.editText(ctx, c.chatID, c.in.messageID, text, kb)
	if err != nil {
		b.log.Warn("telegram: edit OCR result", "chat", c.chatID, "err", err)
		return c.in.messageID
	}
	return id
}

// ocrErrorText maps an extraction failure to the message shown to the user.
func (b *Bot) ocrErrorText(lang domain.Language, err error) string {
	switch {
	case errors.Is(err, ollama.ErrModelNotFound):
		model := ""
		if b.cfg != nil {
			model = b.cfg.OllamaModel
		}
		var mnf *ollama.ModelNotFoundError
		if errors.As(err, &mnf) && mnf.Model != "" {
			model = mnf.Model
		}
		return b.t(lang, "finance.ocr_model_missing", map[string]any{"Model": model})
	case errors.Is(err, domain.ErrFeatureDisabled):
		return b.t(lang, "finance.ocr_disabled")
	case errors.Is(err, ollama.ErrUnavailable):
		return b.t(lang, "finance.ocr_unavailable")
	case errors.Is(err, context.DeadlineExceeded):
		return b.t(lang, "finance.ocr_timeout")
	default:
		return b.t(lang, "finance.ocr_failed")
	}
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

// showExtraction turns the extraction into the confirmation message. The
// ocr_confirm dialogue is only started when the user is idle: a dialogue
// begun while the model was busy is not interrupted, the result is shown
// without buttons instead. The message is edited before the session is
// started so that the id stored under keyOCRMsg is the one that really
// carries the keyboard (the edit may fall back to a new message).
func (b *Bot) showExtraction(ctx context.Context, c *call, ext *ollama.Extraction) {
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

// pendingExtraction converts a usable extraction into the ocr_confirm
// session data and the confirmation text. data is nil when the photo
// yielded nothing to save; text then explains that. saveable reports
// whether the values can be stored as they are (a receipt in a currency
// other than the household one must go through Edit).
func (b *Bot) pendingExtraction(ctx context.Context, c *call, ext *ollama.Extraction) (data map[string]any, text string, saveable bool) {
	lang := c.lang
	var sb strings.Builder
	data = map[string]any{keyOCRFile: c.in.fileID, keyOCRNote: c.in.text}
	saveable = true
	switch {
	case ext.IsReceipt():
		amount, ok := ext.AmountMinor()
		if !ok || amount <= 0 {
			return nil, b.ocrNothingText(lang, ext), false
		}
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
		data[keyOCRKind] = ollama.KindReceipt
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
	case ext.IsMeter():
		value, ok := ext.ReadingValue()
		if !ok {
			return nil, b.ocrNothingText(lang, ext), false
		}
		meter, meterOK := ext.Meter()
		label := b.t(lang, "finance.ocr_meter_unknown")
		if meterOK {
			label = b.meterName(lang, meter)
			data[keyOCRMeter] = string(meter)
		}
		data[keyOCRKind] = ollama.KindMeter
		data[keyOCRReading] = value
		sb.WriteString(b.t(lang, "finance.ocr_meter", map[string]any{
			"Meter":  label,
			"Value":  formatReading(value),
			"Period": b.periodName(lang, b.currentPeriod(c)),
		}))
	default:
		return nil, b.ocrNothingText(lang, ext), false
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
	if s.String(keyOCRKind) != ollama.KindReceipt {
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
func (b *Bot) ocrNothingText(lang domain.Language, ext *ollama.Extraction) string {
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

// ocrSave stores the recognised values as they are. A meter photo whose
// meter type was not recognised, or a receipt in a currency other than the
// household one, cannot be saved blindly and goes through Edit instead
// (the user picks the meter / types the amount in the household currency).
func (b *Bot) ocrSave(ctx context.Context, c *call, s *fsm.Session) (fsm.State, error) {
	switch s.String(keyOCRKind) {
	case ollama.KindReceipt:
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
	case ollama.KindMeter:
		m := domain.MeterType(s.String(keyOCRMeter))
		if !m.Valid() {
			return b.ocrEdit(ctx, c, s)
		}
		p := b.currentPeriod(c)
		text, err := b.recordReading(ctx, c, p, m, s.Float(keyOCRReading), domain.SourceOCR, s.String(keyOCRFile))
		if err != nil {
			return s.State, err
		}
		b.answer(ctx, c, b.t(c.lang, "finance.saved_toast"), false)
		b.edit(ctx, c, text, keyboard(row(btn(b.t(c.lang, "finance.btn_meters_other"), cbMtr+"start:"+p.String()))))
		return fsm.StateIdle, nil
	default:
		b.answer(ctx, c, b.t(c.lang, "core.invalid_choice"), false)
		return fsm.StateIdle, nil
	}
}

// ocrEdit hands the recognised values to the manual dialogue: the bill_*
// steps with "Keep" buttons for a receipt, the meter_input_* steps with the
// value as a "Keep" option for a meter. The FSM lock is held, so the
// handler switches the session data and returns the next state itself.
//
// The bill is always entered in the household currency; an amount
// recognised in another currency is in the wrong unit and is therefore not
// offered as a "Keep" value.
func (b *Bot) ocrEdit(ctx context.Context, c *call, s *fsm.Session) (fsm.State, error) {
	switch s.String(keyOCRKind) {
	case ollama.KindReceipt:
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
	case ollama.KindMeter:
		p := b.currentPeriod(c)
		meter := domain.MeterType(s.String(keyOCRMeter))
		// The prompts are rendered from a scratch session first so that a
		// storage failure leaves the ocr_confirm data intact for a retry.
		next := &fsm.Session{UserID: s.UserID, State: stMeterPick, Data: map[string]any{
			keyPeriod:       p.String(),
			keyMeterSource:  string(domain.SourceOCR),
			keyMeterPhoto:   s.String(keyOCRFile),
			keyMeterPrefill: s.Float(keyOCRReading),
		}}
		if meter.Valid() {
			next.Set(keyMeter, string(meter))
			text, kb, err := b.meterValuePrompt(ctx, c, next)
			if err != nil {
				return s.State, err
			}
			s.Data = next.Data
			b.answer(ctx, c, "", false)
			b.edit(ctx, c, text, kb)
			return stMeterValue, nil
		}
		text, kb, err := b.meterOverview(ctx, c, next, false)
		if err != nil {
			return s.State, err
		}
		s.Data = next.Data
		b.answer(ctx, c, "", false)
		b.edit(ctx, c, b.t(c.lang, "finance.ocr_edit_meter"), nil)
		b.reply(ctx, c, text, kb)
		return stMeterPick, nil
	default:
		b.answer(ctx, c, b.t(c.lang, "core.invalid_choice"), false)
		return fsm.StateIdle, nil
	}
}
