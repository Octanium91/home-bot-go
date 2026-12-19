package telegram

import (
	"context"
	"time"

	"github.com/go-telegram/bot/models"

	"github.com/Octanium91/home-bot-go/internal/domain"
	"github.com/Octanium91/home-bot-go/internal/fsm"
)

// receipt_upload.go is "📄 Upload receipt": the person says first that the
// files to come are the receipt of a utilities payment, then sends them
// (PDF files of the bank, photos, several at once). The button is on the
// utilities screen of /pay (pay:receipt), at the amount step of the bill dialogue
// (pay:upload; the month picked there is kept) and under the utilities
// reminder (util:receipt:<YYYY-MM>, the month of the reminder).
//
//	bill_receipt   a photo or a PDF file      -> stored as a receipt, stays
//	               callback pay:back          -> bill_amount (or the utilities screen)
//	               callback pay:done          -> idle
//
// A file sent in that state is stored with what was said about it
// (domain.Photo.AsReceipt, BillPeriod), so nothing has to guess: the bot
// does not check whether a file looks like a receipt (documents.go), a
// model that has to describe its layout is told what the page is and
// cannot turn it away, a photo is read as a receipt and never as a meter,
// and the month chosen wins over the one worked out from the payment date.
// Everything after that is as for any receipt: the files sent together are
// one bill, the card asks for a check, a bill recorded already is offered
// to be replaced.

const (
	// stBillReceipt waits for the files of a receipt.
	stBillReceipt fsm.State = "bill_receipt"
	// keyReceiptSince is when the wait began or the latest file came (Unix
	// seconds); keyReceiptFiles how many files came.
	keyReceiptSince = "receipt_since"
	keyReceiptFiles = "receipt_files"
	// receiptWait is how long the bot takes what it is sent for a receipt
	// after the button (after the latest file): a photo sent later is an
	// ordinary one again.
	receiptWait = 30 * time.Minute
)

// receiptPeriod is the month chosen for the bill of the receipt awaited:
// the one of the reminder, or the one picked in the bill dialogue; ok is
// false when none was chosen.
func receiptPeriod(s *fsm.Session) (domain.Period, bool) {
	p, err := domain.ParsePeriod(s.String(keyBillPeriod))
	return p, err == nil && s.Bool(keyBillPeriodSet)
}

// receiptUploadPrompt asks for the files of the receipt; once one came the
// only button left says that this was all.
func (b *Bot) receiptUploadPrompt(c *call, s *fsm.Session) (string, *models.InlineKeyboardMarkup) {
	text := b.t(c.lang, "finance.receipt_upload_prompt")
	if p, ok := receiptPeriod(s); ok {
		text = b.t(c.lang, "finance.receipt_upload_prompt_for", map[string]any{"Period": b.monthName(c.lang, p)})
	}
	return text, b.receiptUploadKeyboard(c.lang, s)
}

func (b *Bot) receiptUploadKeyboard(lang domain.Language, s *fsm.Session) *models.InlineKeyboardMarkup {
	if s.Int(keyReceiptFiles) > 0 {
		return keyboard(row(btn(b.t(lang, "finance.btn_receipt_done"), cbPay+"done")))
	}
	return keyboard(b.backRow(lang, cbPay+"back"), b.cancelRow(lang, cbPay+"cancel"))
}

// startReceiptUpload begins the wait for a receipt from a button pressed
// outside the bill dialogue (the /pay screen, the utilities reminder); data
// may carry the month and what the bill dialogue needs to go on at "Back".
// Any running dialogue of the person is replaced.
func (b *Bot) startReceiptUpload(ctx context.Context, c *call, data map[string]any) {
	if b.deps.Photos == nil {
		b.answer(ctx, c, b.t(c.lang, "bot.err.feature_disabled"), true)
		return
	}
	if data == nil {
		data = map[string]any{}
	}
	data[keyReceiptSince] = b.now().Unix()
	if c.in.kind == inputCallback {
		data[keyPromptMsg] = c.in.messageID
	}
	if err := b.fsm.Start(ctx, c.actor.ID, stBillReceipt, data); err != nil {
		b.reportError(ctx, c, err)
		return
	}
	text, kb := b.receiptUploadPrompt(c, &fsm.Session{UserID: c.home.ID, State: stBillReceipt, Data: data})
	b.answer(ctx, c, "", false)
	b.edit(ctx, c, text, kb)
}

// billToReceipt turns the amount step of the bill dialogue into the wait
// for a receipt (pay:upload): the bill is read from the files and not
// typed. The month and the rest of the session stay.
func (b *Bot) billToReceipt(ctx context.Context, c *call, s *fsm.Session) (fsm.State, error) {
	if b.deps.Photos == nil {
		b.answer(ctx, c, b.t(c.lang, "bot.err.feature_disabled"), true)
		return s.State, nil
	}
	s.Set(keyReceiptSince, b.now().Unix())
	s.Del(keyReceiptFiles)
	s.Set(keyPromptMsg, c.in.messageID)
	text, kb := b.receiptUploadPrompt(c, s)
	b.answer(ctx, c, "", false)
	b.edit(ctx, c, text, kb)
	return stBillReceipt, nil
}

// cbUtilReceipt handles domain.CBUtilReceipt + "YYYY-MM": the receipt of
// the utilities of the period is sent next, from their reminder. "Back"
// leads to the amount of the bill, as "Paid, record it" does.
func (b *Bot) cbUtilReceipt(ctx context.Context, c *call, arg string) {
	p, ok := b.parsePeriodArg(ctx, c, arg)
	if !ok {
		return
	}
	b.startReceiptUpload(ctx, c, map[string]any{
		keyBillCategory: string(domain.CategoryUtilities), keyBillPeriod: p.String(), keyBillPeriodSet: true,
		keyBillSource: string(domain.SourceReminder), keyBillCurrency: string(b.homeCurrency(ctx, c)),
	})
}

// stBillReceipt takes the files of a receipt, any number of them: each is
// stored as the receipt it was said to be and read in the background (its
// card comes as a reply to it), and the wait goes on until "That is all",
// another dialogue, or receiptWait without a file.
func (b *Bot) stBillReceipt(ctx context.Context, c *call, s *fsm.Session, ev fsm.Event) (fsm.State, error) {
	switch {
	case ev.Kind == fsm.EventPhoto:
		if b.now().Sub(time.Unix(s.Int64(keyReceiptSince), 0)) > receiptWait {
			// Nobody remembers the button by now: an ordinary photo.
			b.setKeyboard(ctx, c.chatID, s.Int(keyPromptMsg), nil)
			b.handlePhoto(ctx, c)
			return fsm.StateIdle, nil
		}
		settings, err := b.deps.Home.Settings(ctx, c.home.ID)
		if err != nil {
			return s.State, err
		}
		purpose := domain.PhotoAuto
		if c.in.pdf {
			purpose = domain.PhotoDocument
		}
		bill, _ := receiptPeriod(s)
		b.savePhoto(ctx, c, settings, purpose, b.currentPeriod(c), "", func(p *domain.Photo) {
			p.AsReceipt, p.BillPeriod = true, bill
		})
		s.Set(keyReceiptSince, b.now().Unix())
		s.Set(keyReceiptFiles, s.Int(keyReceiptFiles)+1)
		if s.Int(keyReceiptFiles) == 1 {
			b.setKeyboard(ctx, c.chatID, s.Int(keyPromptMsg), b.receiptUploadKeyboard(c.lang, s))
		}
		return s.State, nil
	case ev.Kind == fsm.EventCallback && ev.Data == cbPay+"done":
		b.answer(ctx, c, "", false)
		b.edit(ctx, c, b.t(c.lang, "finance.receipt_upload_done"), nil)
		return fsm.StateIdle, nil
	case ev.Kind == fsm.EventCallback && ev.Data == cbPay+"back":
		b.answer(ctx, c, "", false)
		if !domain.UtilityCategory(s.String(keyBillCategory)).Valid() {
			text, kb := b.utilitiesPayScreen(c)
			b.edit(ctx, c, text, kb)
			return fsm.StateIdle, nil
		}
		s.Del(keyReceiptSince)
		s.Del(keyReceiptFiles)
		text, kb := b.billAmountPrompt(c, s)
		b.edit(ctx, c, text, kb)
		return stBillAmount, nil
	}
	b.answer(ctx, c, b.t(c.lang, "core.invalid_choice"), false)
	text, kb := b.receiptUploadPrompt(c, s)
	b.reply(ctx, c, text, kb)
	return s.State, nil
}

// sentAs applies what the sender said about the photos (the files) ps to
// the receipt rc read from them (nil: none was): the month chosen for the
// bill wins over the one worked out from the payment date.
func sentAs(rc *domain.Receipt, ps ...*domain.Photo) *domain.Receipt {
	if rc == nil {
		return nil
	}
	for _, p := range ps {
		if p.AsReceipt && !p.BillPeriod.IsZero() {
			rc.Period = p.BillPeriod.String()
			break
		}
	}
	return rc
}

// knownReceipts reports whether every one of ps was sent as a receipt.
func knownReceipts(ps []*domain.Photo) bool {
	for _, p := range ps {
		if !p.AsReceipt {
			return false
		}
	}
	return len(ps) > 0
}
