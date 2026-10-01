package telegram

import (
	"context"
	"errors"
	"runtime/debug"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"

	"github.com/Octanium91/home-bot-go/internal/domain"
	"github.com/Octanium91/home-bot-go/internal/fsm"
	"github.com/Octanium91/home-bot-go/internal/gemini"
	"github.com/Octanium91/home-bot-go/internal/ocr"
	"github.com/Octanium91/home-bot-go/internal/ollama"
	"github.com/Octanium91/home-bot-go/internal/service"
)

// photos.go handles the photos the user sends. Every photo is stored first
// (domain.Photo, with a downloaded copy) and answered with a progress
// message; a background worker (runPhotos) then reads the queued photos one
// at a time with the readers of the user (OCRSettings: the local Ollama,
// then Gemini as the fallback; ocr.ReadChain) and turns the progress
// message into the photo's card:
//
//   - a meter reading waits for the user's check (review): ✅ records it as
//     read, ✏️ asks for the right value (photo_value), the meter and the
//     month can be changed, and Gemini can read the photo again;
//   - a receipt goes to the bill confirmation (ocr.go);
//   - a photo nobody could read (or that nobody may read: both readers off)
//     asks for the value (manual).
//
// The buttons carry the photo id, "pho:<action>:<id>[:<arg>]", so any number
// of photos can wait for the user at the same time:
//
//	ok      record the value as read
//	fix     type the value (photo_value)
//	meters  show the meter picker; m:<id>:<meter> picks one
//	p       move the reading to another month (p:<id>:<YYYY-MM>)
//	gemini  read again with Gemini only; retry: with every reader
//	del     forget the photo; back: show the card again
//	stop    cancel the value prompt
//
// A photo outside any dialogue may show a meter or a receipt; one sent in
// the meter dialogue is a meter photo of that dialogue's month (and of its
// meter when the dialogue asked for one).

const (
	// photoRetryDelay is the pause after a photo could not be downloaded
	// (Telegram unreachable) or the queue could not be read.
	photoRetryDelay = 30 * time.Second
	// photoIdleCheck is how often an idle worker looks at the queue without
	// being woken up.
	photoIdleCheck = time.Minute
	// photoReadMargin is added to the readers' own timeouts to bound the
	// reading of one photo.
	photoReadMargin = 15 * time.Second
)

// meterIcons decorate the meter names on the photo cards.
var meterIcons = map[domain.MeterType]string{
	domain.MeterElectricity: "⚡",
	domain.MeterGas:         "🔥",
	domain.MeterColdWater:   "💧",
	domain.MeterHotWater:    "♨️",
	domain.MeterHeating:     "🌡",
}

// meterLabel is the meter name with its icon.
func (b *Bot) meterLabel(lang domain.Language, m domain.MeterType) string {
	if icon, ok := meterIcons[m]; ok {
		return icon + " " + b.meterName(lang, m)
	}
	return b.meterName(lang, m)
}

// --- readers -------------------------------------------------------------------

// readerConfig is the effective set-up of one photo reader: the user's
// settings over the defaults of the server.
type readerConfig struct {
	name string
	// on: switched on by the user; ready: has an address or a key.
	on, ready bool
	url, key  string
	model     string
}

// readerConfigs returns the set-up of every reader in the order they are
// asked: Ollama first, Gemini as the fallback.
func (b *Bot) readerConfigs(o domain.OCRSettings) []readerConfig {
	ol := readerConfig{name: ocr.ReaderOllama, on: o.OllamaEnabled, url: o.OllamaURL, model: o.OllamaModel}
	if ol.url == "" && b.cfg != nil {
		ol.url = b.cfg.OllamaURL
	}
	if ol.model == "" && b.cfg != nil {
		ol.model = b.cfg.OllamaModel
	}
	if ol.model == "" {
		ol.model = ollama.DefaultModel
	}
	ol.ready = ol.url != ""
	gm := readerConfig{name: ocr.ReaderGemini, on: o.GeminiEnabled, key: o.GeminiKey, model: o.GeminiModel}
	if gm.model == "" {
		gm.model = gemini.DefaultModel
	}
	gm.ready = gm.key != ""
	return []readerConfig{ol, gm}
}

// photoReaders returns the readers of the user's photos in order; only,
// when not empty, keeps those named in it.
func (b *Bot) photoReaders(s *domain.HomeSettings, only []string) []ocr.Reader {
	if b.deps.Readers == nil {
		return nil
	}
	var out []ocr.Reader
	for _, rc := range b.readerConfigs(s.OCR) {
		if !rc.on || !rc.ready || (len(only) > 0 && !slices.Contains(only, rc.name)) {
			continue
		}
		switch rc.name {
		case ocr.ReaderOllama:
			out = append(out, b.deps.Readers.Ollama(rc.url, rc.model))
		case ocr.ReaderGemini:
			out = append(out, b.deps.Readers.Gemini(rc.key, rc.model))
		}
	}
	return out
}

// readerReady reports whether the reader is switched on and set up.
func (b *Bot) readerReady(s *domain.HomeSettings, name string) bool {
	return len(b.photoReaders(s, []string{name})) > 0
}

// readerTitle is the display name of a reader.
func readerTitle(name string) string {
	switch name {
	case ocr.ReaderOllama:
		return "Ollama"
	case ocr.ReaderGemini:
		return "Gemini"
	case "telegram":
		return "Telegram"
	}
	return name
}

// readTimeout bounds reading one photo: the readers' own timeouts plus a
// margin.
func (b *Bot) readTimeout(readers []ocr.Reader) time.Duration {
	total := photoReadMargin
	for _, r := range readers {
		switch r.Name() {
		case ocr.ReaderOllama:
			t := ollama.DefaultTimeout
			if b.cfg != nil && b.cfg.OllamaTimeout > 0 {
				t = b.cfg.OllamaTimeout
			}
			total += t
		default:
			total += gemini.DefaultTimeout
		}
	}
	return total
}

// --- storing -------------------------------------------------------------------

// handlePhoto is the router's entry point for photos outside a dialogue: a
// meter or a receipt, the reader tells. A meter reading belongs to the
// current month; the card offers the previous one.
func (b *Bot) handlePhoto(ctx context.Context, c *call) {
	settings, err := b.deps.Home.Settings(ctx, c.user.ID)
	if err != nil {
		b.reportError(ctx, c, err)
		return
	}
	b.savePhoto(ctx, c, settings, domain.PhotoAuto, b.currentPeriod(c), "")
}

// saveMeterPhoto stores a photo sent in the meter dialogue: a meter photo of
// period p, of meter m when the dialogue asked for one.
func (b *Bot) saveMeterPhoto(ctx context.Context, c *call, p domain.Period, m domain.MeterType) {
	settings, err := b.deps.Home.Settings(ctx, c.user.ID)
	if err != nil {
		b.reportError(ctx, c, err)
		return
	}
	b.savePhoto(ctx, c, settings, domain.PhotoMeter, p, m)
}

// savePhoto stores the photo of the call before anything else happens to
// it, answers it with the progress message and wakes the worker up. The
// progress message goes out first so the stored photo already knows where
// its card is.
func (b *Bot) savePhoto(ctx context.Context, c *call, settings *domain.HomeSettings, purpose domain.PhotoPurpose, period domain.Period, meter domain.MeterType) {
	if b.deps.Photos == nil {
		b.replyT(ctx, c, "bot.err.feature_disabled")
		return
	}
	p := &domain.Photo{
		UserID: c.user.ID, ChatID: c.chatID, MessageID: c.in.messageID,
		FileID: c.in.fileID, FileUniqueID: c.in.fileUniqueID, Caption: c.in.text,
		Purpose: purpose, Period: period, Meter: meter, MeterChosen: meter != "",
	}
	if msg, err := b.sendReply(ctx, c.chatID, c.in.messageID, b.photoProgress(c.lang, settings, p), nil); err != nil {
		b.log.Warn("telegram: send photo progress", "chat", c.chatID, "err", err)
	} else {
		p.ReplyID = msg.ID
	}
	if err := b.deps.Photos.Save(ctx, p); err != nil {
		b.log.Error("telegram: store photo", "user", c.user.ID, "err", err)
		if p.ReplyID != 0 {
			_, _ = b.editText(ctx, c.chatID, p.ReplyID, b.errorMessage(c.lang, err), nil)
			return
		}
		b.reportError(ctx, c, err)
		return
	}
	b.log.Info("telegram: photo stored", "user", c.user.ID, "photo", p.ID, "purpose", purpose, "period", period.String())
	b.wakePhotos()
}

// sendReply sends text as a reply to the message replyTo (a plain message
// when that one is gone) and returns the message sent.
func (b *Bot) sendReply(ctx context.Context, chatID int64, replyTo int, text string, kb *models.InlineKeyboardMarkup) (*models.Message, error) {
	params := &bot.SendMessageParams{ChatID: chatID, Text: text}
	if replyTo != 0 {
		params.ReplyParameters = &models.ReplyParameters{MessageID: replyTo, AllowSendingWithoutReply: true}
	}
	if kb != nil {
		params.ReplyMarkup = kb
	}
	return b.api.SendMessage(ctx, params)
}

// --- the worker ----------------------------------------------------------------

// wakePhotos tells the worker that a photo waits.
func (b *Bot) wakePhotos() {
	select {
	case b.photoWake <- struct{}{}:
	default:
	}
}

// runPhotos reads the queued photos one at a time until ctx ends. Photos
// whose reading was cut short by a restart are queued again first.
func (b *Bot) runPhotos(ctx context.Context) {
	if n, err := b.deps.Photos.Requeue(ctx); err != nil {
		b.log.Warn("telegram: requeue photos", "err", err)
	} else if n > 0 {
		b.log.Info("telegram: photos queued again after a restart", "count", n)
	}
	for {
		processed, retry := b.nextPhoto(ctx)
		if ctx.Err() != nil {
			return
		}
		if processed && !retry {
			continue
		}
		wait := photoIdleCheck
		if retry {
			wait = photoRetryDelay
		}
		t := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			t.Stop()
			return
		case <-b.photoWake:
			t.Stop()
		case <-t.C:
		}
	}
}

// nextPhoto reads the oldest queued photo. processed is false when the
// queue was empty; retry asks for a pause (the photo is back in the queue,
// or the queue could not be read).
func (b *Bot) nextPhoto(ctx context.Context) (processed, retry bool) {
	p, err := b.deps.Photos.Next(ctx)
	if errors.Is(err, domain.ErrNotFound) {
		return false, false
	}
	if err != nil {
		if ctx.Err() == nil {
			b.log.Warn("telegram: take the next photo", "err", err)
		}
		return false, true
	}
	return true, b.readPhoto(ctx, p)
}

// drainPhotos reads queued photos until the queue is empty or a photo has
// to wait (tests use it instead of the worker).
func (b *Bot) drainPhotos(ctx context.Context) {
	for {
		processed, retry := b.nextPhoto(ctx)
		if !processed || retry {
			return
		}
	}
}

// readPhoto downloads and reads one claimed photo, stores the outcome and
// shows it. It reports true when the photo went back to the queue to be
// tried again later (Telegram unreachable, the bot stopping).
func (b *Bot) readPhoto(ctx context.Context, p *domain.Photo) (retry bool) {
	defer func() {
		if r := recover(); r != nil {
			b.log.Error("telegram: photo reader panicked", "photo", p.ID, "panic", r, "stack", string(debug.Stack()))
			p.Status, p.Failures = domain.PhotoManual, []string{"telegram:failed"}
			b.storePhoto(ctx, p)
			retry = false
		}
	}()
	user, err := b.deps.Home.User(ctx, p.UserID)
	if errors.Is(err, domain.ErrNotFound) {
		return false // the user reset everything, the photo went with it
	}
	if err != nil {
		return b.requeuePhoto(ctx, p, err)
	}
	settings, err := b.deps.Home.Settings(ctx, p.UserID)
	if err != nil {
		return b.requeuePhoto(ctx, p, err)
	}
	start := time.Now()
	if p.Image == nil {
		img, err := b.downloadPhoto(ctx, p.FileID)
		switch {
		case err == nil:
			p.Image = img
			if !b.storePhoto(ctx, p) {
				return false
			}
		case errors.Is(err, errPhotoTooLarge):
			return b.finishRead(ctx, user, settings, p, ocr.Result{}, []string{"telegram:too_large"}, start)
		case isNetworkError(err) || ctx.Err() != nil:
			return b.requeuePhoto(ctx, p, err)
		default:
			b.log.Warn("telegram: photo download failed", "photo", p.ID, "err", err)
			return b.finishRead(ctx, user, settings, p, ocr.Result{}, []string{"telegram:download"}, start)
		}
	}
	var res ocr.Result
	if readers := b.photoReaders(settings, p.Readers); len(readers) > 0 {
		rctx, cancel := context.WithTimeout(ctx, b.readTimeout(readers))
		res = ocr.ReadChain(rctx, readers, ocr.Request{Image: p.Image, Meter: p.MeterPhoto(), Meters: settings.Meters})
		cancel()
		if ctx.Err() != nil {
			return true // stopping: the photo is queued again at the next start
		}
	}
	return b.finishRead(ctx, user, settings, p, res, failureCodes(res.Failures), start)
}

// finishRead applies the outcome of reading p, stores and journals it and
// shows the card (a receipt goes to the bill confirmation instead).
func (b *Bot) finishRead(ctx context.Context, user *domain.User, settings *domain.HomeSettings, p *domain.Photo, res ocr.Result, failures []string, start time.Time) bool {
	applyRead(p, settings, res, failures)
	if !b.storePhoto(ctx, p) {
		return false
	}
	b.deps.Photos.RecordRead(ctx, p, time.Since(start))
	b.log.Info("telegram: photo read", "photo", p.ID, "status", p.Status, "kind", p.Kind, "reader", p.ReadBy,
		"meter", p.Meter, "failures", strings.Join(p.Failures, ","), "elapsed", time.Since(start).Round(time.Millisecond))
	if p.Kind == ocr.KindReceipt && p.Status == domain.PhotoDone {
		c := b.newCall(user, input{kind: inputText, chatID: p.ChatID, messageID: p.ReplyID, fileID: p.FileID, text: p.Caption})
		b.showExtraction(ctx, c, res.Extraction)
		return false
	}
	text, kb := b.photoCard(ctx, user, settings, p)
	b.putPhotoCard(ctx, p, text, kb)
	return false
}

// applyRead stores the outcome of a read in p: the value of a meter (the
// card asks the user to check it), a receipt (handed to the bill
// confirmation, the copy of the photo is dropped) or, when nothing was
// read, the reasons. A value read before stays when a later attempt fails.
func applyRead(p *domain.Photo, s *domain.HomeSettings, res ocr.Result, failures []string) {
	p.Readers = nil
	for _, name := range res.Tried {
		if !slices.Contains(p.Tried, name) {
			p.Tried = append(p.Tried, name)
		}
	}
	p.Failures = failures
	ext := res.Extraction
	switch {
	case ext != nil && !p.MeterPhoto() && ext.IsReceipt():
		p.Kind, p.Status, p.Image = ocr.KindReceipt, domain.PhotoDone, nil
		p.ReadBy, p.Model, p.Confidence = res.Reader, res.Model, ext.Confidence
	case ext != nil:
		v, _ := ext.ReadingValue()
		p.Kind, p.Status, p.Value = ocr.KindMeter, domain.PhotoReview, &v
		p.ReadBy, p.Model, p.Confidence = res.Reader, res.Model, ext.Confidence
		if !p.MeterChosen {
			p.Meter = photoMeter(ext, s)
		}
	case p.Value != nil:
		p.Status = domain.PhotoReview
	default:
		p.Status = domain.PhotoManual
		switch {
		case res.Last != nil && res.Last.Kind != "":
			p.Kind = res.Last.Kind
		case p.Kind == "":
			p.Kind = ocr.KindUnknown
		}
	}
}

// photoMeter is the meter a reading belongs to: the only meter of the home,
// or the recognised one when the home has it (any recognised one when the
// home lists none); "" lets the user pick.
func photoMeter(ext *ocr.Extraction, s *domain.HomeSettings) domain.MeterType {
	if len(s.Meters) == 1 {
		return s.Meters[0]
	}
	if m, ok := ext.Meter(); ok && (len(s.Meters) == 0 || s.HasMeter(m)) {
		return m
	}
	return ""
}

// failureCodes turns the failures of a read into "reader:reason" entries.
func failureCodes(fs []ocr.Failure) []string {
	out := make([]string, 0, len(fs))
	for _, f := range fs {
		out = append(out, f.Reader+":"+ocr.Reason(f.Err))
	}
	return out
}

// storePhoto saves p with a context that outlives a stopping worker. It
// reports false when the photo is gone (deleted meanwhile) or could not be
// saved.
func (b *Bot) storePhoto(ctx context.Context, p *domain.Photo) bool {
	sctx, cancel := storeCtx(ctx)
	defer cancel()
	if err := b.deps.Photos.Update(sctx, p); err != nil {
		if !errors.Is(err, domain.ErrNotFound) {
			b.log.Warn("telegram: save photo", "photo", p.ID, "err", err)
		}
		return false
	}
	return true
}

// requeuePhoto puts p back in the queue after a failure worth retrying.
func (b *Bot) requeuePhoto(ctx context.Context, p *domain.Photo, err error) bool {
	if ctx.Err() == nil {
		b.log.Warn("telegram: photo will be read later", "photo", p.ID, "err", err)
	}
	p.Status = domain.PhotoQueued
	b.storePhoto(ctx, p)
	return true
}

// putPhotoCard shows text in place of the progress message of p (a new
// reply when there is none or the edit fails) and remembers which message
// carries the card.
func (b *Bot) putPhotoCard(ctx context.Context, p *domain.Photo, text string, kb *models.InlineKeyboardMarkup) {
	var (
		id  int
		err error
	)
	if p.ReplyID == 0 {
		var msg *models.Message
		if msg, err = b.sendReply(ctx, p.ChatID, p.MessageID, text, kb); err == nil {
			id = msg.ID
		}
	} else {
		id, err = b.editText(ctx, p.ChatID, p.ReplyID, text, kb)
	}
	if err != nil {
		b.log.Warn("telegram: show photo card", "photo", p.ID, "err", err)
		return
	}
	if id != p.ReplyID {
		p.ReplyID = id
		b.storePhoto(ctx, p)
	}
}

// --- cards ---------------------------------------------------------------------

// photoProgress is the text shown while the photo waits for the readers;
// a photo read again names the reader that starts.
func (b *Bot) photoProgress(lang domain.Language, s *domain.HomeSettings, p *domain.Photo) string {
	readers := b.photoReaders(s, p.Readers)
	switch {
	case len(readers) == 0:
		return b.t(lang, "finance.photo_saved")
	case len(p.Readers) > 0 || len(p.Tried) > 0:
		return b.t(lang, "finance.photo_rereading", map[string]any{"Reader": readerTitle(readers[0].Name())})
	default:
		return b.t(lang, "finance.photo_reading")
	}
}

// photoCard renders the card of p for its status.
func (b *Bot) photoCard(ctx context.Context, user *domain.User, s *domain.HomeSettings, p *domain.Photo) (string, *models.InlineKeyboardMarkup) {
	lang := user.Lang()
	switch p.Status {
	case domain.PhotoQueued, domain.PhotoReading:
		return b.photoProgress(lang, s, p), nil
	case domain.PhotoReview:
		return b.reviewCard(ctx, user, s, p)
	case domain.PhotoManual:
		return b.manualCard(user, s, p)
	default:
		text := b.t(lang, "finance.photo_done", map[string]any{"Period": b.periodName(lang, p.Period)})
		if p.Meter != "" && p.Value != nil {
			text = b.t(lang, "finance.meter_recorded", map[string]any{
				"Meter": b.meterName(lang, p.Meter), "Value": formatReading(*p.Value), "Period": b.periodName(lang, p.Period),
			})
		}
		return text, nil
	}
}

// reviewCard shows the value read from a meter photo for the user's check:
// the previous reading and the consumption, a warning when the value is
// lower than before or the period already has one, who read it.
func (b *Bot) reviewCard(ctx context.Context, user *domain.User, s *domain.HomeSettings, p *domain.Photo) (string, *models.InlineKeyboardMarkup) {
	lang := user.Lang()
	value := *p.Value
	period := b.periodName(lang, p.Period)
	var sb strings.Builder
	if p.Meter == "" {
		sb.WriteString(b.t(lang, "finance.photo_review_nometer", map[string]any{"Value": formatReading(value), "Period": period}))
	} else {
		sb.WriteString(b.t(lang, "finance.photo_review", map[string]any{
			"Meter": b.meterLabel(lang, p.Meter), "Value": formatReading(value), "Period": period,
		}))
		if prev, err := b.deps.Meters.PreviousBefore(ctx, user.ID, p.Meter, p.Period); err == nil {
			sb.WriteString("\n" + b.t(lang, "finance.photo_prev", map[string]any{
				"Value": formatReading(prev.Value), "Period": b.periodName(lang, prev.Period), "Delta": formatDelta(value - prev.Value),
			}))
			if value < prev.Value {
				sb.WriteString("\n" + b.t(lang, "finance.photo_lower"))
			}
		}
		if rs, err := b.deps.Meters.Readings(ctx, user.ID, p.Period); err == nil {
			if r, ok := latestByMeter(rs)[p.Meter]; ok {
				sb.WriteString("\n" + b.t(lang, "finance.photo_existing", map[string]any{"Value": formatReading(r.Value), "Period": period}))
			}
		}
	}
	if p.Confidence > 0 && p.Confidence < 0.5 {
		sb.WriteString("\n" + b.t(lang, "finance.ocr_low_confidence"))
	}
	if p.ReadBy != "" {
		sb.WriteString("\n" + b.t(lang, "finance.photo_read_by", map[string]any{"Reader": readerTitle(p.ReadBy), "Model": p.Model}))
	}
	if notes := b.failureLines(lang, p.Failures); notes != "" {
		sb.WriteString("\n" + notes)
	}
	id := strconv.FormatInt(p.ID, 10)
	var rows [][]models.InlineKeyboardButton
	if p.Meter == "" {
		rows = append(rows, b.photoMeterRows(lang, s, p)...)
	} else {
		sb.WriteString("\n\n" + b.t(lang, "finance.photo_check"))
		rows = append(rows,
			row(btn(b.t(lang, "finance.btn_photo_ok"), cbPhoto+"ok:"+id), btn(b.t(lang, "finance.btn_photo_fix"), cbPhoto+"fix:"+id)),
			row(btn(b.t(lang, "finance.btn_photo_meter"), cbPhoto+"meters:"+id)))
	}
	rows = append(rows, b.photoPeriodRow(lang, user, p))
	if p.ReadBy != ocr.ReaderGemini && b.readerReady(s, ocr.ReaderGemini) {
		rows = append(rows, row(btn(b.t(lang, "finance.btn_photo_gemini"), cbPhoto+"gemini:"+id)))
	}
	rows = append(rows, row(btn(b.t(lang, "finance.btn_photo_delete"), cbPhoto+"del:"+id)))
	return sb.String(), keyboard(rows...)
}

// manualCard asks for the value of a photo nobody read: the reasons, the
// meter to pick, and another try when a reader is set up.
func (b *Bot) manualCard(user *domain.User, s *domain.HomeSettings, p *domain.Photo) (string, *models.InlineKeyboardMarkup) {
	lang := user.Lang()
	var sb strings.Builder
	sb.WriteString(b.t(lang, "finance.photo_manual", map[string]any{"Period": b.periodName(lang, p.Period)}))
	readers := b.photoReaders(s, nil)
	switch notes := b.failureLines(lang, p.Failures); {
	case notes != "":
		sb.WriteString("\n" + b.t(lang, "finance.photo_failed") + "\n" + notes)
	case len(readers) == 0:
		sb.WriteString("\n" + b.t(lang, "finance.photo_no_readers"))
	}
	id := strconv.FormatInt(p.ID, 10)
	var rows [][]models.InlineKeyboardButton
	if p.Meter == "" {
		sb.WriteString("\n\n" + b.t(lang, "finance.photo_pick_meter"))
		rows = append(rows, b.photoMeterRows(lang, s, p)...)
	} else {
		sb.WriteString("\n\n" + b.t(lang, "finance.photo_enter", map[string]any{"Meter": b.meterLabel(lang, p.Meter)}))
		rows = append(rows, row(btn(b.t(lang, "finance.btn_photo_enter"), cbPhoto+"fix:"+id),
			btn(b.t(lang, "finance.btn_photo_meter"), cbPhoto+"meters:"+id)))
	}
	if p.Purpose == domain.PhotoAuto {
		sb.WriteString("\n" + b.t(lang, "finance.photo_receipt_hint"))
	}
	rows = append(rows, b.photoPeriodRow(lang, user, p))
	var again []models.InlineKeyboardButton
	if len(readers) > 0 {
		again = append(again, btn(b.t(lang, "finance.btn_photo_retry"), cbPhoto+"retry:"+id))
	}
	if len(readers) > 1 && b.readerReady(s, ocr.ReaderGemini) {
		again = append(again, btn(b.t(lang, "finance.btn_photo_gemini"), cbPhoto+"gemini:"+id))
	}
	rows = append(rows, again, row(btn(b.t(lang, "finance.btn_photo_delete"), cbPhoto+"del:"+id)))
	return sb.String(), keyboard(rows...)
}

// failureLines renders the reasons why the readers failed, one per line.
func (b *Bot) failureLines(lang domain.Language, failures []string) string {
	lines := make([]string, 0, len(failures))
	for _, f := range failures {
		name, reason, _ := strings.Cut(f, ":")
		lines = append(lines, b.t(lang, "finance.photo_fail_line", map[string]any{
			"Reader": readerTitle(name), "Reason": b.t(lang, "finance.photo_fail."+reason),
		}))
	}
	return strings.Join(lines, "\n")
}

// photoMeterRows lets the user pick the meter on the photo: the meters of
// the home (every meter when the home lists none), two per row.
func (b *Bot) photoMeterRows(lang domain.Language, s *domain.HomeSettings, p *domain.Photo) [][]models.InlineKeyboardButton {
	choices := s.Meters
	if len(choices) == 0 {
		choices = domain.MeterTypes
	}
	id := strconv.FormatInt(p.ID, 10)
	var rows [][]models.InlineKeyboardButton
	var cur []models.InlineKeyboardButton
	for _, m := range choices {
		label := b.meterLabel(lang, m)
		if m == p.Meter {
			label = markOn + " " + label
		}
		cur = append(cur, btn(label, cbPhoto+"m:"+id+":"+string(m)))
		if len(cur) == 2 {
			rows = append(rows, cur)
			cur = nil
		}
	}
	if len(cur) > 0 {
		rows = append(rows, cur)
	}
	return rows
}

// photoPeriodRow offers the months the reading may belong to besides its
// own: readings handed over at the start of a month belong to the previous
// one.
func (b *Bot) photoPeriodRow(lang domain.Language, user *domain.User, p *domain.Photo) []models.InlineKeyboardButton {
	cur := domain.PeriodOf(b.now().In(user.Location()))
	id := strconv.FormatInt(p.ID, 10)
	var out []models.InlineKeyboardButton
	for _, q := range periodsBesides(cur, p.Period) {
		out = append(out, b.periodButton(lang, q, cbPhoto+"p:"+id+":"+q.String()))
	}
	return out
}

// --- buttons -------------------------------------------------------------------

// cbPhoto routes "pho:<action>:<id>[:<arg>]". The actions run under the
// per-user lock (a double tap must not record a reading twice); the value
// prompt starts after it is released, because the dialogue handler takes
// the lock after the FSM's own.
func (b *Bot) cbPhoto(ctx context.Context, c *call, arg string) {
	parts := splitArg(arg)
	id, err := strconv.ParseInt(part(parts, 1), 10, 64)
	if err != nil || id <= 0 {
		b.answer(ctx, c, b.t(c.lang, "core.invalid_choice"), false)
		return
	}
	if part(parts, 0) == "stop" {
		b.stopPhotoValue(ctx, c)
		return
	}
	unlock := b.lockUser(c.user.ID)
	ask, err := b.photoAction(ctx, c, part(parts, 0), id, part(parts, 2))
	unlock()
	if err != nil {
		b.reportError(ctx, c, err)
		return
	}
	if ask != nil {
		b.startPhotoValue(ctx, c, ask)
	}
}

// photoAction performs one button of a photo card. It returns the photo
// whose value the user is to type next (fix, or a meter picked for a photo
// nobody read).
func (b *Bot) photoAction(ctx context.Context, c *call, action string, id int64, arg string) (*domain.Photo, error) {
	lang := c.lang
	p, err := b.deps.Photos.Get(ctx, c.user.ID, id)
	if errors.Is(err, domain.ErrNotFound) {
		b.answer(ctx, c, b.t(lang, "finance.photo_gone"), false)
		b.dropKeyboard(ctx, c)
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	settings, err := b.deps.Home.Settings(ctx, c.user.ID)
	if err != nil {
		return nil, err
	}
	switch p.Status {
	case domain.PhotoQueued, domain.PhotoReading:
		b.answer(ctx, c, b.t(lang, "finance.photo_busy"), false)
		return nil, nil
	case domain.PhotoDone:
		b.answer(ctx, c, b.t(lang, "finance.photo_already"), false)
		text, _ := b.photoCard(ctx, c.user, settings, p)
		b.edit(ctx, c, text, nil)
		return nil, nil
	}
	// The card is the message whose button was pressed.
	if c.in.messageID != 0 && c.in.messageID != p.ReplyID {
		p.ReplyID = c.in.messageID
		b.storePhoto(ctx, p)
	}
	show := func() {
		text, kb := b.photoCard(ctx, c.user, settings, p)
		b.edit(ctx, c, text, kb)
	}
	switch action {
	case "ok":
		if p.Status != domain.PhotoReview || p.Meter == "" || p.Value == nil {
			b.answer(ctx, c, b.t(lang, "core.invalid_choice"), false)
			return nil, nil
		}
		return nil, b.confirmPhoto(ctx, c, settings, p, *p.Value, false)
	case "fix":
		if p.Meter == "" {
			b.answer(ctx, c, b.t(lang, "finance.photo_pick_first"), false)
			return nil, nil
		}
		b.answer(ctx, c, "", false)
		return p, nil
	case "meters":
		b.answer(ctx, c, "", false)
		text, _ := b.photoCard(ctx, c.user, settings, p)
		rows := append(b.photoMeterRows(lang, settings, p), b.backRow(lang, cbPhoto+"back:"+strconv.FormatInt(p.ID, 10)))
		b.edit(ctx, c, text, keyboard(rows...))
	case "m":
		m := domain.MeterType(arg)
		if !m.Valid() {
			b.answer(ctx, c, b.t(lang, "core.invalid_choice"), false)
			return nil, nil
		}
		p.Meter, p.MeterChosen = m, true
		if !b.storePhoto(ctx, p) {
			return nil, errors.New("telegram: save the meter of the photo")
		}
		b.answer(ctx, c, "", false)
		show()
		if p.Status == domain.PhotoManual {
			return p, nil
		}
	case "p":
		q, err := domain.ParsePeriod(arg)
		if err != nil || !periodNear(domain.PeriodOf(b.now().In(c.user.Location())), q) {
			b.answer(ctx, c, b.t(lang, "core.invalid_choice"), false)
			return nil, nil
		}
		p.Period = q
		if !b.storePhoto(ctx, p) {
			return nil, errors.New("telegram: save the month of the photo")
		}
		b.answer(ctx, c, b.periodName(lang, q), false)
		show()
	case "gemini", "retry":
		var only []string
		if action == "gemini" {
			only = []string{ocr.ReaderGemini}
		}
		if len(b.photoReaders(settings, only)) == 0 {
			b.answer(ctx, c, b.t(lang, "finance.photo_no_reader"), true)
			return nil, nil
		}
		p.Status, p.Readers = domain.PhotoQueued, only
		if !b.storePhoto(ctx, p) {
			return nil, errors.New("telegram: queue the photo again")
		}
		b.answer(ctx, c, "", false)
		show()
		b.wakePhotos()
	case "del":
		if err := b.deps.Photos.Delete(ctx, c.user.ID, p.ID); err != nil {
			return nil, err
		}
		b.log.Info("telegram: photo deleted", "user", c.user.ID, "photo", p.ID)
		b.answer(ctx, c, "", false)
		b.edit(ctx, c, b.t(lang, "finance.photo_deleted"), nil)
	case "back":
		b.answer(ctx, c, "", false)
		show()
	default:
		b.answer(ctx, c, b.t(lang, "core.invalid_choice"), false)
	}
	return nil, nil
}

// confirmPhoto records the reading of p with value and finishes its card;
// typed tells that the value came from the photo_value prompt (the card is
// then edited by id and the confirmation answers the typed value). Once
// every meter of the home has a reading for the month, the summary with
// the submission button follows.
func (b *Bot) confirmPhoto(ctx context.Context, c *call, s *domain.HomeSettings, p *domain.Photo, value float64, typed bool) error {
	lang := c.lang
	prev, err := b.deps.Meters.PreviousBefore(ctx, c.user.ID, p.Meter, p.Period)
	if err != nil && !errors.Is(err, domain.ErrNotFound) {
		return err
	}
	r, err := b.deps.Photos.Confirm(ctx, p, value)
	if service.ValidationReason(err) == service.ReasonPhoto {
		b.answer(ctx, c, b.t(lang, "finance.photo_already"), false)
		return nil
	}
	if err != nil {
		return err
	}
	b.log.Info("telegram: meter reading recorded from a photo", "user", c.user.ID, "photo", p.ID,
		"meter", r.Meter, "period", r.Period.String(), "value", r.Value, "source", r.Source)
	text := b.readingText(lang, r, prev)
	readings, err := b.deps.Meters.Readings(ctx, c.user.ID, p.Period)
	if err != nil {
		return err
	}
	latest := latestByMeter(readings)
	var missing []string
	for _, m := range s.Meters {
		if _, ok := latest[m]; !ok {
			missing = append(missing, b.meterLabel(lang, m))
		}
	}
	if len(missing) > 0 {
		text += "\n" + b.t(lang, "finance.photo_missing", map[string]any{
			"Period": b.periodName(lang, p.Period), "Meters": strings.Join(missing, ", "),
		})
	}
	b.answer(ctx, c, b.t(lang, "finance.saved_toast"), false)
	if typed {
		b.putPhotoCard(ctx, p, text, nil)
		b.reply(ctx, c, text, nil)
	} else {
		b.edit(ctx, c, text, nil)
	}
	if len(missing) > 0 {
		return nil
	}
	if submitted, err := b.deps.Meters.IsSubmitted(ctx, c.user.ID, p.Period); err != nil || submitted {
		return err
	}
	summary, err := b.meterSummary(ctx, c, p.Period, readings)
	if err != nil {
		return err
	}
	b.reply(ctx, c, summary+"\n\n"+b.t(lang, "finance.meters_confirm_hint"), b.submitKeyboard(lang, p.Period))
	return nil
}

// --- the value prompt ------------------------------------------------------------

// startPhotoValue asks for the value of photo p (photo_value).
func (b *Bot) startPhotoValue(ctx context.Context, c *call, p *domain.Photo) {
	if err := b.fsm.Start(ctx, c.user.ID, stPhotoValue, map[string]any{keyPhoto: p.ID}); err != nil {
		b.reportError(ctx, c, err)
		return
	}
	lang := c.lang
	var sb strings.Builder
	sb.WriteString(b.t(lang, "finance.meter_value_prompt", map[string]any{
		"Meter": b.meterName(lang, p.Meter), "Period": b.periodName(lang, p.Period),
	}))
	if p.Value != nil {
		sb.WriteString("\n" + b.t(lang, "finance.meter_prefill", map[string]any{"Value": formatReading(*p.Value)}))
	}
	prev, err := b.deps.Meters.PreviousBefore(ctx, c.user.ID, p.Meter, p.Period)
	switch {
	case err == nil:
		sb.WriteString("\n" + b.t(lang, "finance.meter_prev", map[string]any{
			"Value": formatReading(prev.Value), "Period": b.periodName(lang, prev.Period),
		}))
	case errors.Is(err, domain.ErrNotFound):
		sb.WriteString("\n" + b.t(lang, "finance.meter_no_prev"))
	}
	b.reply(ctx, c, sb.String(), keyboard(b.cancelRow(lang, cbPhoto+"stop:"+strconv.FormatInt(p.ID, 10))))
}

// stPhotoValue records the value typed for a photo. A new photo meanwhile
// is stored like any other.
func (b *Bot) stPhotoValue(ctx context.Context, c *call, s *fsm.Session, ev fsm.Event) (fsm.State, error) {
	switch ev.Kind {
	case fsm.EventPhoto:
		b.handlePhoto(ctx, c)
		return s.State, nil
	case fsm.EventText:
	default:
		b.answer(ctx, c, b.t(c.lang, "core.invalid_choice"), false)
		return s.State, nil
	}
	v, err := domain.ParseFloat(ev.Text)
	if err != nil || !validReading(v) {
		return s.State, &service.ValidationError{Reason: service.ReasonValue}
	}
	unlock := b.lockUser(c.user.ID)
	defer unlock()
	p, err := b.deps.Photos.Get(ctx, c.user.ID, s.Int64(keyPhoto))
	if errors.Is(err, domain.ErrNotFound) {
		b.replyT(ctx, c, "finance.photo_gone")
		return fsm.StateIdle, nil
	}
	if err != nil {
		return s.State, err
	}
	if (p.Status != domain.PhotoReview && p.Status != domain.PhotoManual) || p.Meter == "" {
		b.replyT(ctx, c, "finance.photo_already")
		return fsm.StateIdle, nil
	}
	settings, err := b.deps.Home.Settings(ctx, c.user.ID)
	if err != nil {
		return s.State, err
	}
	if err := b.confirmPhoto(ctx, c, settings, p, v, true); err != nil {
		return s.State, err
	}
	return fsm.StateIdle, nil
}

// stopPhotoValue is the Cancel button of the value prompt: the card of the
// photo keeps its buttons.
func (b *Bot) stopPhotoValue(ctx context.Context, c *call) {
	if sess, err := b.fsm.Current(ctx, c.user.ID); err == nil && sess != nil && sess.State == stPhotoValue {
		if err := b.fsm.Cancel(ctx, c.user.ID); err != nil {
			b.reportError(ctx, c, err)
			return
		}
	}
	b.answer(ctx, c, "", false)
	b.edit(ctx, c, b.t(c.lang, "core.cancelled"), nil)
}
