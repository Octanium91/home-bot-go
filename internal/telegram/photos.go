package telegram

import (
	"context"
	"errors"
	"runtime/debug"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"

	"github.com/Octanium91/home-bot-go/internal/aiusage"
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
//   - a receipt waits for the user's check too (ocr.go): saved as one bill,
//     one bill per service, or edited in the bill dialogue;
//   - a photo nobody could read (or that nobody may read: both readers off)
//     asks for the value (manual).
//
// The photos of an album (sent together as one message, a Telegram media
// group) share one progress message and are read once the whole album
// arrived (albumSettle): together first, as one receipt in several photos or
// screenshots, unless one of them is known to show a meter; one by one, each
// with its own card, when that yields no receipt (meter photos). The other
// photos of an album read as one receipt follow the photo whose card
// carries it (LeadID).
//
// A PDF file is stored and queued the same way (domain.PhotoDocument) and
// read from its text by the bot itself (documents.go); the PDF files sent
// together become one bill.
//
// The buttons carry the photo id, "pho:<action>:<id>[:<arg>]", so any number
// of photos can wait for the user at the same time:
//
//	ok      record the value as read
//	fix     type the value (photo_value)
//	meters  show the meter picker; m:<id>:<meter> picks one
//	p       move the reading (the bill) to another month (p:<id>:<YYYY-MM>)
//	gemini  read again with Gemini only; retry: with every reader
//	rs      save a receipt as one bill; ri: one bill per service
//	re      edit a receipt in the bill dialogue
//	cat     the services of a receipt read from a file (cat:<id>:<n>: the
//	        utilities for one of them); cs:<id>:<n>.<utility> sets it
//	del     forget the photo; back: show the card again
//	stop    cancel the value prompt
//
// A photo sent outside the meter dialogue may show a meter or a receipt
// (one sent in another dialogue is stored the same way and the dialogue goes
// on); one sent in the meter dialogue is a meter photo of that dialogue's
// month (and of its meter when the dialogue asked for one).

const (
	// photoRetryDelay is the pause after a photo could not be downloaded
	// (Telegram unreachable) or the queue could not be read.
	photoRetryDelay = 30 * time.Second
	// photoIdleCheck is how often an idle worker looks at the queue and at
	// the cards still to deliver without being woken up.
	photoIdleCheck = time.Minute
	// photoReadMargin is added to the readers' own timeouts to bound the
	// reading of one photo (of one album).
	photoReadMargin = 15 * time.Second
	// albumSettle is how long the photos of an album wait after the latest
	// of them arrived before they are read: the rest may be on its way.
	albumSettle = 3 * time.Second
	// slowCard is how long a photo may wait for its card before the card
	// comes as a new message rather than an edit of the progress one.
	slowCard = 15 * time.Second
	// maxDownloadAttempts bounds the downloads of a photo that fail while
	// Telegram answers otherwise; the user is then asked for the value.
	maxDownloadAttempts = 6
	// maxDownloadBackoff caps the pause between two downloads of a photo.
	maxDownloadBackoff = 30 * time.Minute
	// staleReading is the age at which a photo left in reading (a write
	// failed) is queued again; requeueEvery is how often the worker looks.
	staleReading = 15 * time.Minute
	requeueEvery = 5 * time.Minute
	// pendingCardsBatch caps the cards delivered late in one go.
	pendingCardsBatch = 20
)

// meterIcons decorate the meter names on the photo cards.
var meterIcons = map[domain.MeterType]string{
	domain.MeterElectricity:      "⚡",
	domain.MeterElectricityDay:   "⚡",
	domain.MeterElectricityNight: "⚡",
	domain.MeterGas:              "🔥",
	domain.MeterColdWater:        "💧",
	domain.MeterHotWater:         "♨️",
	domain.MeterHeating:          "🌡",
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
	if ol.url == "" {
		ol.url = ollama.DefaultURL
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

// readerName is the name of a reader people understand: the home server,
// Google (finance.reader.*).
func (b *Bot) readerName(lang domain.Language, name string) string {
	switch name {
	case ocr.ReaderOllama, ocr.ReaderGemini, readerPDF, "telegram":
		return b.t(lang, "finance.reader."+name)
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

// readWith asks the readers in turn within their timeouts; fallback (when
// not nil) runs when a reader takes over from one that could not read.
// Every request goes to the usage ledger of the home, on the person who
// sent the photo. A reader the limits of the home stop (ai_limits.go) is
// not asked: the others read, and when nobody did it is among the failures.
func (b *Bot) readWith(ctx context.Context, home *domain.User, s *domain.HomeSettings, sentBy int64, readers []ocr.Reader, req ocr.Request, fallback func(string)) ocr.Result {
	readers, stopped := b.withinLimits(ctx, home, s, sentBy, readers)
	for _, r := range readers {
		if r.Name() == ocr.ReaderOllama {
			// The home server's model works for one at a time.
			b.gpu.Lock()
			defer b.gpu.Unlock()
			break
		}
	}
	rctx, cancel := context.WithTimeout(ctx, b.readTimeout(readers))
	defer cancel()
	res := ocr.ReadChainNotify(rctx, readers, req, fallback)
	for _, call := range res.Calls {
		u := domain.AIUsage{HomeID: home.ID, ActorID: sentBy, Day: aiusage.Local(b.now(), home.Location()), Feature: domain.AIOCR,
			Provider: call.Reader, Model: call.Model, PromptTokens: int64(call.PromptTokens), OutputTokens: int64(call.OutputTokens)}
		if call.Failed {
			u.Failed = 1
		}
		aiusage.Record(ctx, b.deps.Repos.AIUsage, b.log, u)
	}
	if res.Extraction == nil {
		res.Failures = append(res.Failures, stopped...)
	}
	return res
}

// --- storing -------------------------------------------------------------------

// handlePhoto is the entry point for photos outside the meter dialogue: a
// meter or a receipt, the reader tells. A meter reading belongs to the
// current month; the card offers the previous one.
func (b *Bot) handlePhoto(ctx context.Context, c *call) {
	if !c.may(permRecord) {
		b.deny(ctx, c)
		return
	}
	settings, err := b.deps.Home.Settings(ctx, c.home.ID)
	if err != nil {
		b.reportError(ctx, c, err)
		return
	}
	purpose := domain.PhotoAuto
	if c.in.pdf {
		purpose = domain.PhotoDocument
	}
	b.savePhoto(ctx, c, settings, purpose, b.currentPeriod(c), "")
}

// saveMeterPhoto stores a photo sent in the meter dialogue: a meter photo of
// period p, of meter m when the dialogue asked for one.
func (b *Bot) saveMeterPhoto(ctx context.Context, c *call, p domain.Period, m domain.MeterType) {
	settings, err := b.deps.Home.Settings(ctx, c.home.ID)
	if err != nil {
		b.reportError(ctx, c, err)
		return
	}
	b.savePhoto(ctx, c, settings, domain.PhotoMeter, p, m)
}

// savePhoto stores the photo of the call before anything else happens to
// it, answers it with the progress message and wakes the worker up. The
// progress message goes out first so the stored photo already knows where
// its card is. The photos of an album share the progress message of the
// first one (it counts them) and are held until the album is complete;
// they arrive as separate updates handled in parallel, so the photos of a
// user are stored one at a time (the per-user lock). said sets what the
// sender said about the photo before sending it (receipt_upload.go).
func (b *Bot) savePhoto(ctx context.Context, c *call, settings *domain.HomeSettings, purpose domain.PhotoPurpose, period domain.Period, meter domain.MeterType, said ...func(*domain.Photo)) {
	if b.deps.Photos == nil {
		b.replyT(ctx, c, "bot.err.feature_disabled")
		return
	}
	unlock := b.lockUser(c.home.ID)
	defer unlock()
	p := &domain.Photo{
		UserID: c.home.ID, ChatID: c.chatID, MessageID: c.in.messageID,
		FileID: c.in.fileID, FileUniqueID: c.in.fileUniqueID, Caption: truncateRunes(c.in.text, service.MaxTextLen),
		GroupID: c.in.groupID, Purpose: purpose, Period: period, Meter: meter, MeterChosen: meter != "", SentBy: c.actor.ID,
	}
	for _, set := range said {
		set(p)
	}
	var (
		holder, lead *domain.Photo
		queued       int
	)
	if p.GroupID != "" {
		album, err := b.deps.Photos.Album(ctx, c.home.ID, p.GroupID)
		if err != nil {
			b.log.Warn("telegram: load the album of a photo", "user", c.home.ID, "err", err)
		}
		for _, q := range album {
			switch {
			case q.Status == domain.PhotoQueued:
				queued++
				if holder == nil && q.ReplyID != 0 {
					holder = q
				}
			case q.Status == domain.PhotoReview && q.Receipt != nil && q.LeadID == 0:
				lead = q
			}
		}
	}
	if holder == nil && lead != nil && !p.MeterPhoto() {
		b.saveLatePage(ctx, c, p, lead)
		return
	}
	// The progress message says how many photos are ahead in the queue.
	var (
		ahead    int
		progress string
	)
	if holder != nil {
		ahead = b.queueAhead(ctx, holder)
		progress = b.waitingText(c.lang, settings, holder, ahead, queued+1)
		if err := b.editOnly(ctx, holder.ChatID, holder.ReplyID, progress, nil); err != nil {
			b.log.Debug("telegram: count a photo into its album", "chat", c.chatID, "err", err)
		}
		b.noteWaiting(holder, progress, ahead > 0)
	} else {
		ahead = b.queueAhead(ctx, p)
		progress = b.waitingText(c.lang, settings, p, ahead, 0)
		if msg, err := b.sendReply(ctx, c.chatID, c.in.messageID, progress, nil); err != nil {
			b.log.Warn("telegram: send photo progress", "chat", c.chatID, "err", err)
		} else {
			p.ReplyID = msg.ID
		}
	}
	if p.GroupID != "" {
		// Stamped after the progress message: a slow round trip must not eat
		// the time the rest of the album has to arrive.
		p.RetryAt = b.now().Add(albumSettle)
	}
	if err := b.deps.Photos.Save(ctx, p); err != nil {
		b.log.Error("telegram: store photo", "user", c.home.ID, "err", err)
		if p.ReplyID != 0 {
			_, _ = b.editText(ctx, c.chatID, p.ReplyID, b.errorMessage(c.lang, err), nil)
			return
		}
		b.reportError(ctx, c, err)
		return
	}
	if p.GroupID != "" {
		if err := b.deps.Photos.Hold(ctx, c.home.ID, p.GroupID, p.RetryAt); err != nil {
			b.log.Warn("telegram: hold the album of a photo", "user", c.home.ID, "err", err)
		}
		time.AfterFunc(albumSettle+500*time.Millisecond, b.wakePhotos)
	}
	if holder == nil && p.ReplyID != 0 {
		b.noteWaiting(p, progress, ahead > 0)
	}
	b.log.Info("telegram: photo stored", "user", c.home.ID, "photo", p.ID, "purpose", purpose, "period", period.String(), "album", p.GroupID != "")
	b.wakePhotos()
}

// saveLatePage stores a page of an album that came after the album was read
// as one receipt (lead carries it): the page follows the receipt, and the
// user is told that reading the receipt again takes it in.
func (b *Bot) saveLatePage(ctx context.Context, c *call, p, lead *domain.Photo) {
	p.Status, p.LeadID = domain.PhotoDone, lead.ID
	again := keyboard(row(btn(b.t(c.lang, "finance.btn_album_reread"), cbPhoto+"retry:"+strconv.FormatInt(lead.ID, 10))))
	if msg, err := b.sendReply(ctx, c.chatID, c.in.messageID, b.t(c.lang, "finance.album_late"), again); err != nil {
		b.log.Warn("telegram: tell about a late page of an album", "chat", c.chatID, "err", err)
	} else {
		p.ReplyID = msg.ID
	}
	if err := b.deps.Photos.Save(ctx, p); err != nil {
		b.log.Error("telegram: store photo", "user", c.home.ID, "err", err)
		b.reportError(ctx, c, err)
		return
	}
	b.log.Info("telegram: a late page joined its album", "user", c.home.ID, "photo", p.ID, "lead", lead.ID)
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

// runPhotos reads the queued photos until ctx ends. Photos whose reading
// was cut short by a restart are queued again first, those left in reading
// by a failed write every requeueEvery; an idle worker delivers the cards
// that could not reach the user.
func (b *Bot) runPhotos(ctx context.Context) {
	b.requeuePhotos(ctx, b.now(), "telegram: photos queued again after a restart")
	lastRequeue := b.now()
	var lastNudge time.Time
	for {
		if b.now().Sub(lastRequeue) >= requeueEvery {
			b.requeuePhotos(ctx, b.now().Add(-staleReading), "telegram: abandoned photos queued again")
			lastRequeue = b.now()
		}
		processed, retry := b.nextPhoto(ctx)
		if ctx.Err() != nil {
			return
		}
		if processed && !retry {
			continue
		}
		if !processed && !retry {
			b.deliverPendingCards(ctx)
			if b.now().Sub(lastNudge) >= nudgeEvery {
				b.nudgeCards(ctx)
				lastNudge = b.now()
			}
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

// requeuePhotos puts the photos left in reading since before back in the
// queue.
func (b *Bot) requeuePhotos(ctx context.Context, before time.Time, msg string) {
	n, err := b.deps.Photos.Requeue(ctx, before)
	switch {
	case err != nil:
		if ctx.Err() == nil {
			b.log.Warn("telegram: requeue photos", "err", err)
		}
	case n > 0:
		b.log.Info(msg, "count", n)
	}
}

// nextPhoto reads the oldest queued photo that is due, with the rest of its
// album. processed is false when nothing was due; retry asks for a pause
// (the photo is back in the queue, or the queue could not be read).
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
	if p.GroupID != "" {
		if unit := b.claimAlbum(ctx, p); len(unit) > 1 {
			b.refreshWaiting(ctx)
			return true, b.readAlbum(ctx, unit)
		}
	}
	b.refreshWaiting(ctx)
	return true, b.readPhoto(ctx, p)
}

// drainPhotos reads queued photos until nothing is due or a photo has to
// wait (tests use it instead of the worker).
func (b *Bot) drainPhotos(ctx context.Context) {
	for {
		processed, retry := b.nextPhoto(ctx)
		if !processed || retry {
			return
		}
	}
}

// claimAlbum returns the claimed photo p with the other queued photos of its
// album, claimed for reading too, in the order they were sent.
func (b *Bot) claimAlbum(ctx context.Context, p *domain.Photo) []*domain.Photo {
	unit := []*domain.Photo{p}
	album, err := b.deps.Photos.Album(ctx, p.UserID, p.GroupID)
	if err != nil {
		b.log.Warn("telegram: load the album of a photo", "photo", p.ID, "err", err)
		return unit
	}
	for _, q := range album {
		if q.ID == p.ID || q.Status != domain.PhotoQueued {
			continue
		}
		ok, err := b.deps.Photos.Transition(ctx, q.ID, domain.PhotoReading, domain.PhotoQueued)
		if err != nil {
			b.log.Warn("telegram: claim an album photo", "photo", q.ID, "err", err)
			continue
		}
		if ok {
			q.Status = domain.PhotoReading
			unit = append(unit, q)
		}
	}
	sort.SliceStable(unit, func(i, j int) bool { return unit[i].MessageID < unit[j].MessageID })
	return unit
}

// readPhoto downloads and reads one claimed photo, stores the outcome and
// shows its card. It reports true when the photo went back to the queue to
// be tried again later (Telegram unreachable, the bot stopping).
func (b *Bot) readPhoto(ctx context.Context, p *domain.Photo) (retry bool) {
	defer b.recoverPhotos(ctx, &retry, p)
	user, settings, lang, err := b.photoOwner(ctx, p)
	if errors.Is(err, domain.ErrNotFound) {
		return false // the user reset everything, the photo went with it
	}
	if err != nil {
		return b.requeueLater(ctx, []*domain.Photo{p}, err)
	}
	img, failure, err := b.photoImage(ctx, p)
	switch {
	case err != nil:
		return b.requeueLater(ctx, []*domain.Photo{p}, err)
	case failure != "" && p.Purpose == domain.PhotoDocument:
		b.failDocument(ctx, user, settings, lang, p, []string{failure}, time.Now())
		return false
	case failure != "":
		b.finishRead(ctx, user, settings, lang, p, ocr.Result{}, []string{failure}, time.Now())
		return false
	}
	if p.Purpose == domain.PhotoDocument {
		return b.readDocuments(ctx, user, settings, lang, []*domain.Photo{p}, [][]byte{img})
	}
	return b.readOne(ctx, user, settings, lang, p, img)
}

// readOne reads one downloaded photo with the readers of its owner and
// shows the card; it reports true when the bot is stopping (the photo is
// queued again at the next start).
func (b *Bot) readOne(ctx context.Context, user *domain.User, settings *domain.HomeSettings, lang domain.Language, p *domain.Photo, img []byte) bool {
	start := time.Now()
	var res ocr.Result
	if readers := b.photoReaders(settings, p.Readers); len(readers) > 0 {
		res = b.readWith(ctx, user, settings, p.SentBy, readers, ocr.Request{Images: [][]byte{img}, Meter: p.MeterPhoto(), Meters: settings.Meters, Receipt: p.AsReceipt},
			b.fallbackProgress(ctx, lang, p))
		if ctx.Err() != nil {
			return true
		}
	}
	b.finishRead(ctx, user, settings, lang, p, res, failureCodes(res.Failures), start)
	return false
}

// readAlbum reads the photos of an album, claimed together and in the order
// they were sent: together first, as one receipt (unless one of them is
// known to show a meter), then, when that yields no receipt, one by one,
// each with its own card. It reports true when the album went back to the
// queue (Telegram unreachable, the bot stopping).
func (b *Bot) readAlbum(ctx context.Context, unit []*domain.Photo) (retry bool) {
	defer b.recoverPhotos(ctx, &retry, unit...)
	user, settings, lang, err := b.photoOwner(ctx, unit...)
	if errors.Is(err, domain.ErrNotFound) {
		return false
	}
	if err != nil {
		return b.requeueLater(ctx, unit, err)
	}
	var (
		ps, docs      []*domain.Photo
		images, files [][]byte
	)
	for _, p := range unit {
		img, failure, err := b.photoImage(ctx, p)
		if err != nil {
			return b.requeueLater(ctx, unit, err)
		}
		if failure != "" && p.Purpose == domain.PhotoDocument {
			b.failDocument(ctx, user, settings, lang, p, []string{failure}, time.Now())
			continue
		}
		if failure != "" {
			b.finishRead(ctx, user, settings, lang, p, ocr.Result{}, []string{failure}, time.Now())
			continue
		}
		if p.Purpose == domain.PhotoDocument {
			docs, files = append(docs, p), append(files, img)
			continue
		}
		ps, images = append(ps, p), append(images, img)
	}
	if len(docs) > 0 && b.readDocuments(ctx, user, settings, lang, docs, files) {
		return true
	}
	if len(ps) > 1 && !slices.ContainsFunc(ps, (*domain.Photo).MeterPhoto) {
		if readers := b.photoReaders(settings, albumReaders(ps)); len(readers) > 0 {
			start := time.Now()
			res := b.readWith(ctx, user, settings, ps[0].SentBy, readers, ocr.Request{Images: images, Meters: settings.Meters, Receipt: knownReceipts(ps)},
				b.fallbackProgress(ctx, lang, albumLead(ps, nil)))
			if ctx.Err() != nil {
				return true
			}
			if rc := sentAs(b.receiptOf(user, settings, res.Extraction), ps...); rc != nil {
				b.finishAlbum(ctx, user, settings, lang, ps, res, rc, failureCodes(res.Failures), start)
				return false
			}
			if prior := albumReceipt(ps); prior != nil {
				// A second opinion that found no receipt: the album keeps
				// the one read before, the card tells why.
				failures := failureCodes(res.Failures)
				if res.Extraction != nil {
					failures = append(failures, res.Reader+":not_receipt")
				}
				res.Extraction = nil
				b.finishAlbum(ctx, user, settings, lang, ps, res, prior, failures, start)
				return false
			}
			b.log.Info("telegram: album read one photo at a time", "photo", ps[0].ID, "photos", len(ps),
				"failures", strings.Join(failureCodes(res.Failures), ","))
		}
	}
	for i, p := range ps {
		if b.readOne(ctx, user, settings, lang, p, images[i]) {
			return true
		}
	}
	return false
}

// albumReaders are the readers an album is to be read with: those the user
// asked for (Gemini), else every reader.
func albumReaders(ps []*domain.Photo) []string {
	for _, p := range ps {
		if len(p.Readers) > 0 {
			return p.Readers
		}
	}
	return nil
}

// albumReceipt is the receipt an album was read as before (it is being read
// again), nil when there is none.
func albumReceipt(ps []*domain.Photo) *domain.Receipt {
	for _, p := range ps {
		if p.Receipt != nil && p.Receipt.Photos > 1 {
			return p.Receipt
		}
	}
	return nil
}

// recoverPhotos turns a panic while reading into manual cards for the
// photos still being read (delivered by deliverPendingCards): the user
// types the values.
func (b *Bot) recoverPhotos(ctx context.Context, retry *bool, ps ...*domain.Photo) {
	r := recover()
	if r == nil {
		return
	}
	b.log.Error("telegram: photo reader panicked", "photo", ps[0].ID, "panic", r, "stack", string(debug.Stack()))
	for _, p := range ps {
		if p.Status == domain.PhotoReading {
			p.Status, p.Failures, p.CardPending = domain.PhotoManual, []string{"telegram:failed"}, true
			b.storePhoto(ctx, p)
		}
	}
	*retry = false
}

// photoOwner loads the home the photos belong to (one, or one album), its
// settings and the language of the member who sent them (their cards are
// in that member's chat). Photos of a sender who no longer records for the
// home (removed, blocked, an observer now) go to the superuser instead:
// their cards would wait in a chat whose buttons are refused.
func (b *Bot) photoOwner(ctx context.Context, ps ...*domain.Photo) (*domain.User, *domain.HomeSettings, domain.Language, error) {
	p := ps[0]
	home, err := b.deps.Home.User(ctx, p.UserID)
	if err != nil {
		return nil, nil, "", err
	}
	settings, err := b.deps.Home.Settings(ctx, p.UserID)
	if err != nil {
		return nil, nil, "", err
	}
	if p.SentBy == 0 || p.SentBy == home.ID {
		return home, settings, home.Lang(), nil
	}
	sender, err := b.deps.Home.User(ctx, p.SentBy)
	switch {
	case err == nil && sender.HomeID == home.ID && sender.Active() && sender.Role.Records():
		return home, settings, sender.Lang(), nil
	case err != nil && !errors.Is(err, domain.ErrNotFound):
		return nil, nil, "", err
	}
	for _, q := range ps {
		b.log.Info("telegram: photo handed over to the superuser", "photo", q.ID, "sender", q.SentBy)
		q.ChatID, q.MessageID, q.ReplyID, q.SentBy = home.ChatID, 0, 0, home.ID
		b.storePhoto(ctx, q)
	}
	return home, settings, home.Lang(), nil
}

// photoImage returns the downloaded copy of p, downloading (and storing) it
// first when there is none. failure names why the photo cannot be read at
// all ("telegram:too_large", "telegram:download" once the downloads are
// used up); err is a failure worth retrying later (the download counts as
// an attempt unless Telegram is known to be unreachable).
func (b *Bot) photoImage(ctx context.Context, p *domain.Photo) (img []byte, failure string, err error) {
	if img, err = b.deps.Photos.Image(ctx, p.ID); err != nil || img != nil {
		return img, "", err
	}
	img, err = b.downloadPhoto(ctx, p.FileID)
	switch {
	case err == nil:
		sctx, cancel := storeCtx(ctx)
		defer cancel()
		if err := b.deps.Photos.SetImage(sctx, p.ID, img); err != nil {
			// Read it all the same; the next read downloads it again.
			b.log.Warn("telegram: store the copy of a photo", "photo", p.ID, "err", err)
		}
		p.Attempts, p.RetryAt = 0, time.Time{}
		return img, "", nil
	case errors.Is(err, errPhotoTooLarge):
		return nil, "telegram:too_large", nil
	case ctx.Err() != nil:
		return nil, "", err
	}
	if !b.link.offline() {
		p.Attempts++
	}
	if p.Attempts >= maxDownloadAttempts {
		b.log.Warn("telegram: photo download failed", "photo", p.ID, "attempts", p.Attempts, "err", err)
		return nil, "telegram:download", nil
	}
	return nil, "", err
}

// downloadBackoff is the pause before the next download of a photo whose
// downloads failed attempts times: photoRetryDelay, doubled every time,
// maxDownloadBackoff at most.
func downloadBackoff(attempts int) time.Duration {
	d := photoRetryDelay
	for i := 1; i < attempts && d < maxDownloadBackoff; i++ {
		d *= 2
	}
	return min(d, maxDownloadBackoff)
}

// requeueLater puts the photos still being read back in the queue after a
// failure worth retrying, due again after the download backoff of the most
// tried of them. It reports true (the worker pauses).
func (b *Bot) requeueLater(ctx context.Context, ps []*domain.Photo, err error) bool {
	if ctx.Err() == nil {
		b.log.Warn("telegram: photo will be read later", "photo", ps[0].ID, "err", err)
	}
	attempts := 0
	for _, p := range ps {
		attempts = max(attempts, p.Attempts)
	}
	at := b.now().Add(downloadBackoff(attempts))
	for _, p := range ps {
		if p.Status == domain.PhotoReading {
			p.Status, p.RetryAt = domain.PhotoQueued, at
			b.storePhoto(ctx, p)
		}
	}
	return true
}

// finishRead applies the outcome of reading p, stores and journals it and
// shows the card.
func (b *Bot) finishRead(ctx context.Context, user *domain.User, settings *domain.HomeSettings, lang domain.Language, p *domain.Photo, res ocr.Result, failures []string, start time.Time) {
	b.finishReceipt(ctx, user, settings, lang, p, res, sentAs(b.receiptOf(user, settings, res.Extraction), p), failures, start)
}

// finishReceipt is finishRead with the receipt rc that was read (nil for
// none).
func (b *Bot) finishReceipt(ctx context.Context, user *domain.User, settings *domain.HomeSettings, lang domain.Language, p *domain.Photo, res ocr.Result, rc *domain.Receipt, failures []string, start time.Time) {
	b.logFailures(p, res)
	applyRead(p, settings, res, failures, rc)
	p.CardPending = true
	if !b.storePhoto(ctx, p) {
		return
	}
	b.deps.Photos.RecordRead(ctx, p, time.Since(start))
	b.log.Info("telegram: photo read", "photo", p.ID, "status", p.Status, "kind", p.Kind, "reader", p.ReadBy,
		"meter", p.Meter, "failures", strings.Join(p.Failures, ","), "elapsed", time.Since(start).Round(time.Millisecond))
	b.showReadCard(ctx, user, settings, lang, p)
}

// finishAlbum stores an album read as one receipt rc: the photo with the
// progress message carries the receipt, the other photos follow it.
func (b *Bot) finishAlbum(ctx context.Context, user *domain.User, settings *domain.HomeSettings, lang domain.Language, ps []*domain.Photo, res ocr.Result, rc *domain.Receipt, failures []string, start time.Time) {
	lead := albumLead(ps, rc)
	rc.Photos = len(ps)
	b.logFailures(lead, res)
	for _, p := range ps {
		if p == lead {
			continue
		}
		applyRead(p, settings, res, failures, rc)
		p.Status, p.LeadID, p.Receipt, p.CardPending = domain.PhotoDone, lead.ID, nil, false
		if b.storePhoto(ctx, p) && p.ReplyID != 0 {
			// A photo of the album that came late had a progress message of
			// its own.
			_ = b.editOnly(ctx, p.ChatID, p.ReplyID, b.t(lang, "finance.album_part"), nil)
		}
	}
	applyRead(lead, settings, res, failures, rc)
	lead.CardPending = true
	if !b.storePhoto(ctx, lead) {
		return
	}
	b.deps.Photos.RecordRead(ctx, lead, time.Since(start))
	b.log.Info("telegram: album read as one receipt", "photo", lead.ID, "photos", len(ps), "reader", lead.ReadBy,
		"failures", strings.Join(lead.Failures, ","), "elapsed", time.Since(start).Round(time.Millisecond))
	b.showReadCard(ctx, user, settings, lang, lead)
}

// albumLead is the photo of an album that carries its receipt rc: the one
// that carried it before (the album is read again), else the one with the
// progress message, else the first.
func albumLead(ps []*domain.Photo, rc *domain.Receipt) *domain.Photo {
	for _, p := range ps {
		if p.Receipt == rc {
			return p
		}
	}
	for _, p := range ps {
		if p.ReplyID != 0 {
			return p
		}
	}
	return ps[0]
}

// logFailures logs why the readers failed on p (the card only shows the
// short reason).
func (b *Bot) logFailures(p *domain.Photo, res ocr.Result) {
	for _, f := range res.Failures {
		b.log.Warn("telegram: photo reader failed", "photo", p.ID, "reader", f.Reader, "err", f.Err)
	}
}

// applyRead stores the outcome of a read in p: the value of a meter or the
// receipt rc (the card asks the user to check either) or, when nothing was
// read, the reasons. What was read before stays when a later attempt fails
// or reads the other kind of thing (a second opinion that calls a receipt a
// meter, or the other way round, only says so).
func applyRead(p *domain.Photo, s *domain.HomeSettings, res ocr.Result, failures []string, rc *domain.Receipt) {
	p.Readers = nil
	for _, name := range res.Tried {
		if !slices.Contains(p.Tried, name) {
			p.Tried = append(p.Tried, name)
		}
	}
	p.Failures = failures
	ext := res.Extraction
	receipt := ext != nil && rc != nil && !p.MeterPhoto()
	switch {
	case receipt && p.Value == nil:
		p.Kind, p.Status, p.Receipt = ocr.KindReceipt, domain.PhotoReview, rc
		p.ReadBy, p.Model, p.Confidence = res.Reader, res.Model, ext.Confidence
		p.Meter = ""
	case ext != nil && !receipt && p.Receipt == nil:
		v, _ := ext.ReadingValue()
		p.Kind, p.Status, p.Value = ocr.KindMeter, domain.PhotoReview, &v
		p.ReadBy, p.Model, p.Confidence = res.Reader, res.Model, ext.Confidence
		if !p.MeterChosen {
			p.Meter = photoMeter(ext, s)
		}
	case ext != nil:
		p.Status = domain.PhotoReview
		if receipt {
			p.Failures = append(p.Failures, res.Reader+":nothing")
		} else {
			p.Failures = append(p.Failures, res.Reader+":not_receipt")
		}
	case p.Value != nil || p.Receipt != nil:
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
		out = append(out, f.Reader+":"+failureReason(f.Err))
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

// showCard puts the card of p in place of its progress message.
func (b *Bot) showCard(ctx context.Context, user *domain.User, settings *domain.HomeSettings, lang domain.Language, p *domain.Photo) {
	text, kb := b.photoCard(ctx, lang, user, settings, p)
	b.putPhotoCard(ctx, p, text, kb)
}

// showReadCard shows the card of a photo just read: in place of its
// progress message, or, when the photo waited long (slowCard), as a new
// reply that notifies (an edit does not) with the progress message removed.
func (b *Bot) showReadCard(ctx context.Context, user *domain.User, settings *domain.HomeSettings, lang domain.Language, p *domain.Photo) {
	if p.ReplyID == 0 || p.CreatedAt.IsZero() || b.now().Sub(p.CreatedAt) < slowCard {
		b.showCard(ctx, user, settings, lang, p)
		return
	}
	text, kb := b.photoCard(ctx, lang, user, settings, p)
	msg, err := b.sendReply(ctx, p.ChatID, p.MessageID, text, kb)
	if err != nil {
		b.putPhotoCard(ctx, p, text, kb)
		return
	}
	progress := p.ReplyID
	b.setPhotoCard(ctx, p, msg.ID)
	b.deleteMessage(ctx, p.ChatID, progress)
}

// putPhotoCard shows text in place of the progress message of p (a new
// reply when there is none or the edit fails) and records which message
// carries the card. A card that cannot reach Telegram stays pending and is
// delivered later (deliverPendingCards); one Telegram refuses is given up.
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
		if !refused(err) {
			// Unreachable, overloaded (429, 5xx) or a garbled answer: the
			// card goes out later.
			b.log.Warn("telegram: photo card will be sent later", "photo", p.ID, "err", err)
			return
		}
		b.log.Warn("telegram: show photo card", "photo", p.ID, "err", err)
		id = p.ReplyID
	}
	b.setPhotoCard(ctx, p, id)
}

// refused reports whether Telegram turned a request down for good (a bad
// request, the bot blocked), so that trying it again is pointless.
func refused(err error) bool {
	return errors.Is(err, bot.ErrorBadRequest) || errors.Is(err, bot.ErrorForbidden)
}

// setPhotoCard records that message id carries the card of p and that the
// card reached the user.
func (b *Bot) setPhotoCard(ctx context.Context, p *domain.Photo, id int) {
	sctx, cancel := storeCtx(ctx)
	defer cancel()
	if err := b.deps.Photos.SetCard(sctx, p.ID, id, false); err != nil && !errors.Is(err, domain.ErrNotFound) {
		b.log.Warn("telegram: store the card of a photo", "photo", p.ID, "err", err)
	}
	p.ReplyID, p.CardPending = id, false
}

// deliverPendingCards sends the cards that could not reach the user when
// their photo was read (Telegram unreachable, the bot stopping).
func (b *Bot) deliverPendingCards(ctx context.Context) {
	if b.link.offline() {
		return
	}
	ps, err := b.deps.Photos.PendingCards(ctx, pendingCardsBatch)
	if err != nil {
		if ctx.Err() == nil {
			b.log.Warn("telegram: load the photo cards to deliver", "err", err)
		}
		return
	}
	for _, p := range ps {
		if ctx.Err() != nil {
			return
		}
		b.deliverCard(ctx, p)
	}
}

// deliverCard sends the pending card of p; a card that cannot be rendered is
// given up.
func (b *Bot) deliverCard(ctx context.Context, p *domain.Photo) {
	defer func() {
		if r := recover(); r != nil {
			b.log.Error("telegram: render a photo card", "photo", p.ID, "panic", r, "stack", string(debug.Stack()))
			b.setPhotoCard(ctx, p, p.ReplyID)
		}
	}()
	user, settings, lang, err := b.photoOwner(ctx, p)
	if err != nil {
		if !errors.Is(err, domain.ErrNotFound) && ctx.Err() == nil {
			b.log.Warn("telegram: deliver a photo card", "photo", p.ID, "err", err)
		}
		return
	}
	b.showCard(ctx, user, settings, lang, p)
}

// --- cards ---------------------------------------------------------------------

// photoProgress is the text shown while the photo waits for the readers.
func (b *Bot) photoProgress(lang domain.Language, s *domain.HomeSettings, p *domain.Photo) string {
	readers := b.photoReaders(s, p.Readers)
	switch {
	case p.Purpose == domain.PhotoDocument:
		return b.t(lang, "finance.pdf_reading")
	case len(readers) == 0:
		return b.t(lang, "finance.photo_saved")
	case len(p.Readers) > 0 || len(p.Tried) > 0:
		return b.t(lang, "finance.photo_rereading")
	default:
		return b.t(lang, "finance.photo_reading")
	}
}

// albumProgress is the progress message of an album of n photos.
func (b *Bot) albumProgress(lang domain.Language, s *domain.HomeSettings, n int) string {
	if len(b.photoReaders(s, nil)) == 0 {
		return b.n(lang, "finance.album_saved", n)
	}
	return b.n(lang, "finance.album_reading", n)
}

// photoCard renders the card of p for its status, in lang; user is the
// home (its data, its time zone).
func (b *Bot) photoCard(ctx context.Context, lang domain.Language, user *domain.User, s *domain.HomeSettings, p *domain.Photo) (string, *models.InlineKeyboardMarkup) {
	switch {
	case p.Status == domain.PhotoQueued || p.Status == domain.PhotoReading:
		return b.photoProgress(lang, s, p), nil
	case p.Status == domain.PhotoReview && p.Receipt != nil:
		return b.receiptCard(ctx, lang, user, s, p)
	case p.Purpose == domain.PhotoDocument && p.Kind != ocr.KindReceipt:
		// A file no bill was read from: there is no value to type.
		return b.documentFailed(lang, user, p), nil
	case p.Status == domain.PhotoReview && p.Value != nil:
		return b.reviewCard(ctx, lang, user, s, p)
	case p.Status == domain.PhotoReview || p.Status == domain.PhotoManual:
		return b.manualCard(lang, user, s, p)
	case p.LeadID != 0:
		return b.t(lang, "finance.album_part"), nil
	case p.Kind == ocr.KindReceipt:
		return b.t(lang, "finance.receipt_done"), nil
	case p.Meter != "" && p.Value != nil:
		return b.t(lang, "finance.meter_recorded", map[string]any{
			"Meter": b.meterLabel(lang, p.Meter), "Value": b.readingValue(lang, p.Meter, *p.Value), "Period": b.monthName(lang, p.Period),
		}), nil
	default:
		return b.t(lang, "finance.photo_done", map[string]any{"Period": b.periodName(lang, p.Period)}), nil
	}
}

// reviewCard shows the value read from a meter photo for the user's check:
// the previous reading and the consumption, a warning when the value is
// lower than before or the month has one already; one main button records
// it, then the fixes, the month and another read, and the photo is dropped
// on a row of its own.
func (b *Bot) reviewCard(ctx context.Context, lang domain.Language, user *domain.User, s *domain.HomeSettings, p *domain.Photo) (string, *models.InlineKeyboardMarkup) {
	value := *p.Value
	month := b.monthName(lang, p.Period)
	var lines []string
	replace := false
	suggest := 0.0
	if p.Meter == "" {
		lines = append(lines, b.t(lang, "finance.photo_review_nometer", map[string]any{"Value": readingNumber(lang, value), "Period": month}))
	} else {
		lines = append(lines, b.t(lang, "finance.photo_review", map[string]any{
			"Meter": b.meterLabel(lang, p.Meter), "Value": b.readingValue(lang, p.Meter, value), "Period": month,
		}))
		if prev, err := b.deps.Meters.PreviousBefore(ctx, user.ID, p.Meter, p.Period); err == nil {
			lines = append(lines, b.t(lang, "finance.photo_prev", map[string]any{
				"Value": b.readingValue(lang, p.Meter, prev.Value), "Period": b.monthName(lang, prev.Period),
				"Delta": b.deltaValue(lang, p.Meter, value-prev.Value),
			}))
			if value < prev.Value {
				lines = append(lines, b.t(lang, "finance.photo_lower"))
			}
		}
		if d, err := b.deps.Meters.Doubt(ctx, user.ID, p.Meter, p.Period, value); err == nil && d != nil {
			lines = append(lines, b.doubtLine(lang, p.Meter, d))
			suggest = d.Suggest
		}
		if rs, err := b.deps.Meters.Readings(ctx, user.ID, p.Period); err == nil {
			if r, ok := latestByMeter(rs)[p.Meter]; ok {
				replace = true
				lines = append(lines, b.t(lang, "finance.photo_existing", map[string]any{"Value": b.readingValue(lang, p.Meter, r.Value), "Period": month}))
			}
		}
	}
	if p.Confidence > 0 && p.Confidence < 0.5 {
		lines = append(lines, b.t(lang, "finance.ocr_low_confidence"))
	}
	if notes := b.failureNotes(lang, user, p); notes != "" {
		lines = append(lines, notes)
	}
	id := strconv.FormatInt(p.ID, 10)
	var rows [][]models.InlineKeyboardButton
	if p.Meter == "" {
		rows = append(rows, b.photoMeterRows(lang, s, p)...)
	} else {
		ok := "finance.btn_photo_ok"
		if replace {
			ok = "finance.btn_photo_replace"
		}
		lines = append(lines, "", b.t(lang, "finance.photo_check"))
		if suggest > 0 {
			rows = append(rows, row(btn(b.t(lang, "finance.btn_reading_suggest", map[string]any{"Value": b.readingValue(lang, p.Meter, suggest)}),
				cbPhoto+"okv:"+id+":"+formatReading(suggest))))
		}
		rows = append(rows,
			row(btn(b.t(lang, ok), cbPhoto+"ok:"+id)),
			row(btn(b.t(lang, "finance.btn_photo_fix"), cbPhoto+"fix:"+id), btn(b.t(lang, "finance.btn_photo_meter"), cbPhoto+"meters:"+id)))
	}
	rows = append(rows, b.photoMoreRows(lang, user, s, p)...)
	return strings.Join(lines, "\n"), keyboard(rows...)
}

// manualCard asks for the value of a photo nobody read: a tip for the next
// photo, why it failed (for the owner, who can do something about it), the
// meter to pick or the value to type, the month and another read.
func (b *Bot) manualCard(lang domain.Language, user *domain.User, s *domain.HomeSettings, p *domain.Photo) (string, *models.InlineKeyboardMarkup) {
	if p.AsReceipt {
		return b.receiptUnread(lang, user, s, p)
	}
	lines := []string{b.t(lang, "finance.photo_manual")}
	readers := b.photoReaders(s, nil)
	for _, f := range p.Failures {
		if _, reason, _ := strings.Cut(f, ":"); reason == "nothing" || reason == "too_large" {
			lines = append(lines, b.t(lang, "finance.photo_tip"))
			break
		}
	}
	switch notes := b.failureNotes(lang, user, p); {
	case notes != "":
		lines = append(lines, notes)
	case len(readers) == 0:
		lines = append(lines, b.t(lang, "finance.photo_no_readers"))
	}
	id := strconv.FormatInt(p.ID, 10)
	var rows [][]models.InlineKeyboardButton
	if p.Meter == "" {
		lines = append(lines, "", b.t(lang, "finance.photo_pick_meter"))
		rows = append(rows, b.photoMeterRows(lang, s, p)...)
	} else {
		lines = append(lines, "", b.t(lang, "finance.photo_enter", map[string]any{
			"Meter": b.meterLabel(lang, p.Meter), "Period": b.monthName(lang, p.Period),
		}))
		rows = append(rows, row(btn(b.t(lang, "finance.btn_photo_enter"), cbPhoto+"fix:"+id)),
			row(btn(b.t(lang, "finance.btn_photo_meter"), cbPhoto+"meters:"+id)))
	}
	if p.Purpose == domain.PhotoAuto {
		lines = append(lines, b.t(lang, "finance.photo_receipt_hint"))
	}
	rows = append(rows, b.photoMoreRows(lang, user, s, p)...)
	return strings.Join(lines, "\n"), keyboard(rows...)
}

// receiptUnread is the card of a photo sent as a receipt that nobody could
// read: there is no meter to pick and no value to type, only why (for the
// owner), another read and the bill dialogue.
func (b *Bot) receiptUnread(lang domain.Language, user *domain.User, s *domain.HomeSettings, p *domain.Photo) (string, *models.InlineKeyboardMarkup) {
	lines := []string{b.t(lang, "finance.receipt_unread")}
	switch notes := b.failureNotes(lang, user, p); {
	case notes != "":
		lines = append(lines, notes)
	case len(b.photoReaders(s, nil)) == 0:
		lines = append(lines, b.t(lang, "finance.photo_no_readers"))
	}
	lines = append(lines, b.t(lang, "finance.pdf_manual_hint"))
	var rows [][]models.InlineKeyboardButton
	if again, ok := b.rereadButton(lang, s, p); ok {
		rows = append(rows, row(again))
	}
	rows = append(rows, row(btn(b.t(lang, "finance.btn_photo_delete"), cbPhoto+"del:"+strconv.FormatInt(p.ID, 10))))
	return strings.Join(lines, "\n"), keyboard(rows...)
}

// photoMoreRows are the last rows of a card: the other month and another
// read, then dropping the photo.
func (b *Bot) photoMoreRows(lang domain.Language, user *domain.User, s *domain.HomeSettings, p *domain.Photo) [][]models.InlineKeyboardButton {
	id := strconv.FormatInt(p.ID, 10)
	more := b.photoPeriodRow(lang, user, p)
	if again, ok := b.rereadButton(lang, s, p); ok {
		more = append(more, again)
	}
	var rows [][]models.InlineKeyboardButton
	if len(more) > 2 {
		rows = append(rows, more[:len(more)-1], more[len(more)-1:])
	} else if len(more) > 0 {
		rows = append(rows, more)
	}
	return append(rows, row(btn(b.t(lang, "finance.btn_photo_delete"), cbPhoto+"del:"+id)))
}

// rereadButton reads the photo again: Gemini, for a second opinion, after
// the home server read it; every reader otherwise. None without a reader.
func (b *Bot) rereadButton(lang domain.Language, s *domain.HomeSettings, p *domain.Photo) (models.InlineKeyboardButton, bool) {
	id := strconv.FormatInt(p.ID, 10)
	label := b.t(lang, "finance.btn_photo_reread")
	switch {
	case p.ReadBy == readerPDF:
		// The bot read the text itself: another read says the same.
	case p.ReadBy == ocr.ReaderOllama && b.readerReady(s, ocr.ReaderGemini):
		return btn(label, cbPhoto+"gemini:"+id), true
	case len(b.photoReaders(s, nil)) > 0:
		return btn(label, cbPhoto+"retry:"+id), true
	}
	return models.InlineKeyboardButton{}, false
}

// failureNotes says why the readers failed, for the owner of the home only
// (a reader is theirs to set up); others are not told about servers. A
// limit of the home that stopped a reader is told to everybody.
func (b *Bot) failureNotes(lang domain.Language, user *domain.User, p *domain.Photo) string {
	var notes []string
	if p.SentBy == 0 || p.SentBy == user.ID {
		if lines := b.failureLines(lang, p.Failures); lines != "" {
			notes = append(notes, b.t(lang, "finance.photo_failed"), lines)
		}
	}
	if limit := b.limitNote(lang, p.Failures); limit != "" {
		notes = append(notes, limit)
	}
	return strings.Join(notes, "\n")
}

// failureLines renders the reasons why the readers failed, one per line
// (a reader a limit stopped has a line of its own, limitNote).
func (b *Bot) failureLines(lang domain.Language, failures []string) string {
	lines := make([]string, 0, len(failures))
	for _, f := range failures {
		name, reason, _ := strings.Cut(f, ":")
		if strings.HasPrefix(reason, limitReason) {
			continue
		}
		lines = append(lines, b.t(lang, "finance.photo_fail_line", map[string]any{
			"Reader": b.readerName(lang, name), "Reason": b.t(lang, "finance.photo_fail."+reason),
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

// photoPeriodRow offers the months the reading (the bill of a receipt) may
// belong to besides its own: readings handed over at the start of a month
// belong to the previous one, as do most bills.
func (b *Bot) photoPeriodRow(lang domain.Language, user *domain.User, p *domain.Photo) []models.InlineKeyboardButton {
	cur := domain.PeriodOf(b.now().In(user.Location()))
	own := p.Period
	if p.Receipt != nil {
		own = receiptPeriodOf(p.Receipt, cur)
	}
	id := strconv.FormatInt(p.ID, 10)
	var out []models.InlineKeyboardButton
	for _, q := range periodsBesides(cur, own) {
		out = append(out, b.periodButton(lang, "finance.btn_photo_period", q, cbPhoto+"p:"+id+":"+q.String()))
	}
	return out
}

// --- buttons -------------------------------------------------------------------

// cbPhoto routes "pho:<action>:<id>[:<arg>]". The actions run under the
// per-user lock (a double tap must not record a reading twice); a dialogue
// an action leads to (the value prompt, the bill dialogue) starts after the
// lock is released, because the dialogue handlers take it after the FSM's
// own.
func (b *Bot) cbPhoto(ctx context.Context, c *call, arg string) {
	parts := splitArg(arg)
	id, err := strconv.ParseInt(part(parts, 1), 10, 64)
	if err != nil || id <= 0 {
		b.answer(ctx, c, b.t(c.lang, "core.invalid_choice"), false)
		return
	}
	if part(parts, 0) == "stop" {
		b.stopPhotoValue(ctx, c, id)
		return
	}
	next, err := b.lockedPhotoAction(ctx, c, part(parts, 0), id, part(parts, 2))
	if err != nil {
		b.reportError(ctx, c, err)
		return
	}
	if next != nil {
		next()
	}
}

// lockedPhotoAction runs photoAction under the per-user lock.
func (b *Bot) lockedPhotoAction(ctx context.Context, c *call, action string, id int64, arg string) (func(), error) {
	unlock := b.lockUser(c.home.ID)
	defer unlock()
	return b.photoAction(ctx, c, action, id, arg)
}

// photoAction performs one button of a photo card. It returns the dialogue
// to start once the lock is released (fix, a meter picked for a photo
// nobody read, the edit of a receipt).
func (b *Bot) photoAction(ctx context.Context, c *call, action string, id int64, arg string) (func(), error) {
	lang := c.lang
	p, err := b.deps.Photos.Get(ctx, c.home.ID, id)
	if errors.Is(err, domain.ErrNotFound) {
		b.answer(ctx, c, b.t(lang, "finance.photo_gone"), false)
		b.dropKeyboard(ctx, c)
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	settings, err := b.deps.Home.Settings(ctx, c.home.ID)
	if err != nil {
		return nil, err
	}
	switch p.Status {
	case domain.PhotoQueued, domain.PhotoReading:
		b.answer(ctx, c, b.t(lang, "finance.photo_busy"), false)
		return nil, nil
	case domain.PhotoDone:
		b.answer(ctx, c, b.t(lang, "finance.photo_already"), false)
		text, _ := b.photoCard(ctx, c.lang, c.home, settings, p)
		b.edit(ctx, c, text, nil)
		return nil, nil
	}
	if c.in.messageID != 0 && c.in.messageID != p.ReplyID {
		// The card is the message whose button was pressed.
		b.setPhotoCard(ctx, p, c.in.messageID)
	}
	show := func() {
		text, kb := b.photoCard(ctx, c.lang, c.home, settings, p)
		b.edit(ctx, c, text, kb)
	}
	invalidChoice := func() (func(), error) {
		b.answer(ctx, c, b.t(lang, "core.invalid_choice"), false)
		return nil, nil
	}
	receipt := p.Receipt != nil && p.Status == domain.PhotoReview
	switch action {
	case "ok":
		if receipt || p.Status != domain.PhotoReview || p.Meter == "" || p.Value == nil {
			return invalidChoice()
		}
		return nil, b.confirmPhoto(ctx, c, settings, p, *p.Value, false)
	case "okv":
		// The value of the card with its decimal point back (reviewCard).
		v, err := strconv.ParseFloat(arg, 64)
		if receipt || p.Status != domain.PhotoReview || p.Meter == "" || err != nil || !validReading(v) {
			return invalidChoice()
		}
		return nil, b.confirmPhoto(ctx, c, settings, p, v, false)
	case "fix":
		if receipt {
			return invalidChoice()
		}
		if p.Meter == "" {
			b.answer(ctx, c, b.t(lang, "finance.photo_pick_first"), false)
			return nil, nil
		}
		return func() { b.startPhotoValue(ctx, c, p) }, nil
	case "meters":
		if receipt {
			return invalidChoice()
		}
		b.answer(ctx, c, "", false)
		text, _ := b.photoCard(ctx, c.lang, c.home, settings, p)
		rows := append(b.photoMeterRows(lang, settings, p), b.backRow(lang, cbPhoto+"back:"+strconv.FormatInt(p.ID, 10)))
		b.edit(ctx, c, text, keyboard(rows...))
	case "m":
		m := domain.MeterType(arg)
		if receipt || !m.Valid() {
			return invalidChoice()
		}
		p.Meter, p.MeterChosen = m, true
		if !b.storePhoto(ctx, p) {
			return nil, errors.New("telegram: save the meter of the photo")
		}
		b.answer(ctx, c, "", false)
		show()
		if p.Status == domain.PhotoManual {
			return func() { b.startPhotoValue(ctx, c, p) }, nil
		}
	case "p":
		q, err := domain.ParsePeriod(arg)
		if err != nil || !periodNear(domain.PeriodOf(b.now().In(c.home.Location())), q) {
			return invalidChoice()
		}
		if receipt {
			p.Receipt.Period = q.String()
		} else {
			p.Period = q
		}
		if !b.storePhoto(ctx, p) {
			return nil, errors.New("telegram: save the month of the photo")
		}
		b.answer(ctx, c, b.t(lang, "finance.fix_month_toast", map[string]any{"Month": b.monthName(lang, q)}), false)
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
		if err := b.requeueRead(ctx, p, only); err != nil {
			return nil, err
		}
		b.answer(ctx, c, "", false)
		show()
		b.wakePhotos()
	case "cur":
		cur := domain.Currency(arg)
		if !receipt || !cur.Valid() {
			return invalidChoice()
		}
		p.Receipt.Currency, p.Receipt.Foreign = cur, ""
		if !b.storePhoto(ctx, p) {
			return nil, errors.New("telegram: save the currency of the receipt")
		}
		b.answer(ctx, c, "", false)
		show()
	case "cat":
		// The services of a receipt read from a file, then the utilities
		// for one of them.
		text, kb, ok := b.categoryPicker(lang, p, arg)
		if !receipt || !ok {
			return invalidChoice()
		}
		b.answer(ctx, c, "", false)
		b.edit(ctx, c, text, kb)
	case "cs":
		if !receipt || !b.setServiceCategory(ctx, p, arg) {
			return invalidChoice()
		}
		b.answer(ctx, c, b.t(lang, "finance.receipt_category_toast"), false)
		show()
	case "rs", "ri":
		if !receipt {
			return invalidChoice()
		}
		return nil, b.saveReceipt(ctx, c, settings, p, action == "ri", nil)
	case "rr":
		// The receipt in the place of the same bill recorded before: per
		// service when it lists several.
		if !receipt {
			return invalidChoice()
		}
		dup := b.receiptDuplicate(ctx, c.home, p.Receipt)
		if dup == nil || strconv.FormatInt(dup.ID, 10) != arg {
			b.answer(ctx, c, b.t(lang, "finance.receipt_replace_gone"), true)
			show()
			return nil, nil
		}
		return nil, b.saveReceipt(ctx, c, settings, p, len(p.Receipt.Items) >= 2, dup)
	case "re":
		if !receipt {
			return invalidChoice()
		}
		return func() { b.editReceipt(ctx, c, p) }, nil
	case "del":
		if err := b.deps.Photos.Delete(ctx, p); err != nil {
			return nil, err
		}
		b.log.Info("telegram: photo deleted", "user", c.home.ID, "photo", p.ID)
		b.answer(ctx, c, "", false)
		b.edit(ctx, c, b.t(lang, "finance.photo_deleted"), nil)
		if p.ReplyID != 0 && p.ReplyID != c.in.messageID {
			_ = b.editOnly(ctx, p.ChatID, p.ReplyID, b.t(lang, "finance.photo_deleted"), nil)
		}
	case "back":
		b.answer(ctx, c, "", false)
		show()
	default:
		return invalidChoice()
	}
	return nil, nil
}

// requeueRead queues p to be read again (only: by these readers); the
// photo that carries the receipt of an album is read again with the album.
// The photos of the album are held until all of them are queued, so the
// worker cannot take some of them for an album of their own.
func (b *Bot) requeueRead(ctx context.Context, p *domain.Photo, only []string) error {
	var hold time.Time
	if p.GroupID != "" && p.Receipt != nil {
		album, err := b.deps.Photos.Album(ctx, p.UserID, p.GroupID)
		if err != nil {
			return err
		}
		hold = b.now().Add(time.Second)
		for _, q := range album {
			if q.LeadID != p.ID {
				continue
			}
			q.Status, q.Readers, q.LeadID, q.RetryAt = domain.PhotoQueued, only, 0, hold
			if !b.storePhoto(ctx, q) {
				return errors.New("telegram: queue the album again")
			}
		}
		time.AfterFunc(1500*time.Millisecond, b.wakePhotos)
	}
	p.Status, p.Readers, p.RetryAt = domain.PhotoQueued, only, hold
	if !b.storePhoto(ctx, p) {
		return errors.New("telegram: queue the photo again")
	}
	return nil
}

// confirmPhoto records the reading of p with value and finishes its card;
// typed tells that the value came from the photo_value prompt (the card is
// then edited by id and the confirmation answers the typed value). The
// confirmation says which meters of the home still miss a reading for the
// month, with a button that enters them; once none is missing, the summary
// with the submission button is part of it.
func (b *Bot) confirmPhoto(ctx context.Context, c *call, s *domain.HomeSettings, p *domain.Photo, value float64, typed bool) error {
	lang := c.lang
	prev, err := b.deps.Meters.PreviousBefore(ctx, c.home.ID, p.Meter, p.Period)
	if err != nil && !errors.Is(err, domain.ErrNotFound) {
		return err
	}
	r, err := b.deps.Photos.Confirm(ctx, p, value)
	if service.ValidationReason(err) == service.ReasonPhoto {
		// Recorded already, or being read again meanwhile.
		msg := b.t(lang, "finance.photo_already")
		if fresh, gerr := b.deps.Photos.Get(ctx, c.home.ID, p.ID); gerr == nil &&
			(fresh.Status == domain.PhotoQueued || fresh.Status == domain.PhotoReading) {
			msg = b.t(lang, "finance.photo_busy")
		}
		if typed {
			b.reply(ctx, c, msg, nil)
		} else {
			b.answer(ctx, c, msg, false)
		}
		return nil
	}
	if err != nil {
		return err
	}
	b.log.Info("telegram: meter reading recorded from a photo", "user", c.home.ID, "photo", p.ID,
		"meter", r.Meter, "period", r.Period.String(), "value", r.Value, "source", r.Source)
	text := b.readingText(lang, r, prev)
	card := text
	readings, err := b.deps.Meters.Readings(ctx, c.home.ID, p.Period)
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
	var kb *models.InlineKeyboardMarkup
	switch submitted, err := b.deps.Meters.IsSubmitted(ctx, c.home.ID, p.Period); {
	case err != nil:
		return err
	case len(missing) > 0:
		text += "\n" + b.t(lang, "finance.photo_missing", map[string]any{
			"Period": b.monthName(lang, p.Period), "Meters": strings.Join(missing, ", "),
		})
		kb = keyboard(row(btn(b.t(lang, "finance.btn_meters_rest"), cbMtr+"start:"+p.Period.String())))
	case !submitted:
		summary, err := b.meterSummary(ctx, c, p.Period, readings)
		if err != nil {
			return err
		}
		text += "\n\n" + summary + "\n\n" + b.t(lang, "finance.meters_confirm_hint")
		kb = b.submitKeyboard(lang, p.Period)
	}
	b.answer(ctx, c, b.t(lang, "finance.saved_toast"), false)
	if typed {
		b.putPhotoCard(ctx, p, card, nil)
		b.reply(ctx, c, text, kb)
	} else {
		b.edit(ctx, c, text, kb)
	}
	return nil
}

// --- the value prompt ------------------------------------------------------------

// startPhotoValue asks for the value of photo p (photo_value). The meter
// dialogue it interrupts goes on once the value is in; the prompt of
// another photo gives way; any other dialogue is not replaced, the user is
// asked to finish it first.
func (b *Bot) startPhotoValue(ctx context.Context, c *call, p *domain.Photo) {
	sess, err := b.fsm.Current(ctx, c.actor.ID)
	if err != nil {
		b.reportError(ctx, c, err)
		return
	}
	data := map[string]any{keyPhoto: p.ID}
	if sess != nil {
		switch sess.State {
		case fsm.StateIdle, stBillReceipt:
		case stMeterPick, stMeterValue:
			data[keyReturnPeriod] = b.sessionPeriod(c, sess).String()
			data[keyReturnSubmit] = sess.Bool(keyAutoSubmit)
		case stPhotoValue:
			if back := sess.String(keyReturnPeriod); back != "" {
				data[keyReturnPeriod] = back
				data[keyReturnSubmit] = sess.Bool(keyReturnSubmit)
			}
		default:
			b.dialogueBusy(ctx, c)
			return
		}
	}
	b.answer(ctx, c, "", false)
	lang := c.lang
	lines := []string{b.t(lang, "finance.meter_value_prompt", map[string]any{
		"Meter": b.meterLabel(lang, p.Meter), "Period": b.monthName(lang, p.Period),
	})}
	if p.Value != nil {
		lines = append(lines, b.t(lang, "finance.meter_prefill", map[string]any{"Value": b.readingValue(lang, p.Meter, *p.Value)}))
	}
	prev, err := b.deps.Meters.PreviousBefore(ctx, c.home.ID, p.Meter, p.Period)
	switch {
	case err == nil:
		lines = append(lines, b.t(lang, "finance.meter_prev", map[string]any{
			"Value": b.readingValue(lang, p.Meter, prev.Value), "Period": b.monthName(lang, prev.Period),
		}))
	case errors.Is(err, domain.ErrNotFound):
		lines = append(lines, b.t(lang, "finance.meter_no_prev"))
	}
	id, err := b.sendTextID(ctx, c.chatID, strings.Join(lines, "\n"), keyboard(b.cancelRow(lang, cbPhoto+"stop:"+strconv.FormatInt(p.ID, 10))))
	if err != nil {
		b.log.Warn("telegram: send the value prompt of a photo", "chat", c.chatID, "err", err)
	} else {
		data[keyPromptMsg] = id
	}
	if err := b.fsm.Start(ctx, c.actor.ID, stPhotoValue, data); err != nil {
		b.reportError(ctx, c, err)
		if id != 0 {
			b.setKeyboard(ctx, c.chatID, id, nil)
		}
	}
}

// stPhotoValue records the value typed for a photo (photos sent meanwhile
// are stored like any other, see withCall) and returns to the meter
// dialogue the prompt interrupted, if any.
func (b *Bot) stPhotoValue(ctx context.Context, c *call, s *fsm.Session, ev fsm.Event) (fsm.State, error) {
	if ev.Kind != fsm.EventText {
		b.answer(ctx, c, b.t(c.lang, "core.invalid_choice"), false)
		return s.State, nil
	}
	v, err := domain.ParseFloat(ev.Text)
	if err != nil || !validReading(v) {
		return s.State, &service.ValidationError{Reason: service.ReasonValue}
	}
	unlock := b.lockUser(c.home.ID)
	defer unlock()
	p, err := b.deps.Photos.Get(ctx, c.home.ID, s.Int64(keyPhoto))
	if errors.Is(err, domain.ErrNotFound) {
		b.replyT(ctx, c, "finance.photo_gone")
		return b.leavePhotoValue(ctx, c, s)
	}
	if err != nil {
		return s.State, err
	}
	switch {
	case p.Status == domain.PhotoQueued || p.Status == domain.PhotoReading:
		// Being read again: the value waits for the new card.
		b.replyT(ctx, c, "finance.photo_busy")
		return s.State, nil
	case p.Status != domain.PhotoReview && p.Status != domain.PhotoManual:
		b.replyT(ctx, c, "finance.photo_already")
		return b.leavePhotoValue(ctx, c, s)
	case p.Receipt != nil:
		b.replyT(ctx, c, "finance.photo_is_receipt")
		return b.leavePhotoValue(ctx, c, s)
	case p.Meter == "":
		b.replyT(ctx, c, "finance.photo_pick_first")
		return b.leavePhotoValue(ctx, c, s)
	}
	settings, err := b.deps.Home.Settings(ctx, c.home.ID)
	if err != nil {
		return s.State, err
	}
	b.clearPrompt(ctx, c, s)
	if err := b.confirmPhoto(ctx, c, settings, p, v, true); err != nil {
		return s.State, err
	}
	return b.leavePhotoValue(ctx, c, s)
}

// leavePhotoValue ends the value prompt of s: back to the meter dialogue it
// interrupted (its overview follows), else idle.
func (b *Bot) leavePhotoValue(ctx context.Context, c *call, s *fsm.Session) (fsm.State, error) {
	next, data := photoValueReturn(s)
	if next == fsm.StateIdle {
		return next, nil
	}
	s.Data = data
	text, kb, err := b.meterOverview(ctx, c, s, "")
	if err != nil {
		b.log.Warn("telegram: show the meter overview again", "user", c.home.ID, "err", err)
		return next, nil
	}
	b.reply(ctx, c, text, kb)
	return next, nil
}

// photoValueReturn is where the value prompt of s leads: the meter dialogue
// it interrupted (state and data), else idle.
func photoValueReturn(s *fsm.Session) (fsm.State, map[string]any) {
	p := s.String(keyReturnPeriod)
	if p == "" {
		return fsm.StateIdle, nil
	}
	data := map[string]any{keyPeriod: p}
	if s.Bool(keyReturnSubmit) {
		data[keyAutoSubmit] = true
	}
	return stMeterPick, data
}

// stopPhotoValue is the Cancel button of the value prompt of photo id: the
// card of the photo keeps its buttons and the meter dialogue the prompt
// interrupted goes on. A prompt left over from before only loses its
// button.
func (b *Bot) stopPhotoValue(ctx context.Context, c *call, id int64) {
	sess, err := b.fsm.Current(ctx, c.actor.ID)
	if err != nil {
		b.reportError(ctx, c, err)
		return
	}
	if sess == nil || sess.State != stPhotoValue || sess.Int64(keyPhoto) != id {
		b.answer(ctx, c, "", false)
		b.dropKeyboard(ctx, c)
		return
	}
	next, data := photoValueReturn(sess)
	if next == fsm.StateIdle {
		err = b.fsm.Cancel(ctx, c.actor.ID)
	} else {
		err = b.fsm.Start(ctx, c.actor.ID, next, data)
	}
	if err != nil {
		b.reportError(ctx, c, err)
		return
	}
	b.answer(ctx, c, "", false)
	b.edit(ctx, c, b.t(c.lang, "core.cancelled"), nil)
	if next != fsm.StateIdle {
		s := &fsm.Session{UserID: c.home.ID, State: next, Data: data}
		if text, kb, err := b.meterOverview(ctx, c, s, ""); err == nil {
			b.reply(ctx, c, text, kb)
		}
	}
}
