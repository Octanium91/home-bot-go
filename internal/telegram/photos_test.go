package telegram

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"

	"github.com/Octanium91/home-bot-go/internal/domain"
	"github.com/Octanium91/home-bot-go/internal/ocr"
)

// meterExt is what a reader returns for a meter photo.
func meterExt(v float64, m domain.MeterType) *ocr.Extraction {
	return &ocr.Extraction{Kind: ocr.KindMeter, Reading: f64(v), MeterType: string(m), Confidence: 0.9}
}

// TestPhotoMeterReview covers the main path: the photo is stored before it
// is read, Ollama reads it in the background, the card shows the value with
// the previous reading, and ✅ records it with the photo attached.
func TestPhotoMeterReview(t *testing.T) {
	tb := newTestBot(t)
	onboardWithoutInverter(t, tb)
	ctx := context.Background()
	if _, err := tb.deps.Meters.Record(ctx, tb.user(t).ID, period(time.February), domain.MeterElectricity, 12000, "", ""); err != nil {
		t.Fatal(err)
	}
	readers := setupOCR(t, tb, meterExt(12345.6, domain.MeterElectricity), nil)

	progress := tb.sendPhoto(t, "file-e", "")
	if progress.text != "📷 Got the photo, reading the numbers… Usually within a minute. You can send the next photos right away." || progress.markup != nil {
		t.Errorf("progress = %+v", progress)
	}
	p := tb.lastPhoto(t)
	if p.Status != domain.PhotoQueued || p.Purpose != domain.PhotoAuto || p.Period != period(time.March) ||
		p.FileID != "file-e" || p.ReplyID != progress.messageID || p.MessageID != progress.replyTo || p.Image != nil {
		t.Fatalf("photo before reading = %+v", p)
	}

	tb.readPhotos()
	card := tb.cardOf(t, progress)
	want := "⚡ Electricity · March\n" +
		"In the photo: 12,345.6\u00a0kWh\n" +
		"Previous reading (February): 12,000\u00a0kWh\n" +
		"Used: +345.6\u00a0kWh\n" +
		"\n" +
		"Check it against the photo. Is it right?"
	if card.text != want {
		t.Errorf("card =\n%s\nwant\n%s", card.text, want)
	}
	for _, d := range []string{photoData("ok", p.ID), photoData("fix", p.ID), photoData("meters", p.ID), photoData("p", p.ID, "2026-02"), photoData("retry", p.ID), photoData("del", p.ID)} {
		if !card.hasButton(d) {
			t.Errorf("card lacks %s: %v", d, card.inlineData())
		}
	}
	if card.hasButton(photoData("gemini", p.ID)) {
		t.Error("Gemini is not set up: another read asks the home server again")
	}
	if got := tb.buttonText(t, card, photoData("p", p.ID, "2026-02")); got != "📅 It is for February" {
		t.Errorf("month button = %q", got)
	}
	got := readers.ollama.got
	if len(got.Images) != 1 || string(got.Images[0]) != string(photoBytes) || got.Meter || len(got.Meters) != len(domain.MeterTypes) {
		t.Errorf("request = meter %v, meters %v, %d images", got.Meter, got.Meters, len(got.Images))
	}
	if !strings.HasPrefix(readers.lastAsked(), "ollama http://ollama.test:11434 vision-test") {
		t.Errorf("reader = %q", readers.lastAsked())
	}
	p = tb.storedPhoto(t, p.ID)
	if p.Status != domain.PhotoReview || string(p.Image) != string(photoBytes) || p.ReadBy != ocr.ReaderOllama ||
		*p.Value != 12345.6 || p.Meter != domain.MeterElectricity || strings.Join(p.Tried, ",") != "ollama" {
		t.Fatalf("photo after reading = %+v", p)
	}

	tb.press(t, card.messageID, photoData("ok", p.ID))
	done := tb.cardOf(t, progress)
	want = "✅ ⚡ Electricity for March: 12,345.6\u00a0kWh\n" +
		"Used: +345.6\u00a0kWh\n" +
		"Still needed for March: 🔥 Gas, 💧 Cold water, ♨️ Hot water, 🌡 Heating"
	if done.text != want || strings.Join(done.inlineData(), " ") != cbMtr+"start:2026-03" {
		t.Errorf("done card =\n%s\nwant\n%s (keyboard %v)", done.text, want, done.inlineData())
	}
	rs := tb.readings(t)
	if len(rs) != 2 || rs[1].Value != 12345.6 || rs[1].Source != domain.SourceOCR || rs[1].PhotoFileID != "file-e" || rs[1].Period != period(time.March) {
		t.Fatalf("readings = %+v", rs)
	}
	if p = tb.storedPhoto(t, p.ID); p.Status != domain.PhotoDone || p.ReadingID != rs[1].ID {
		t.Errorf("photo after confirm = %+v", p)
	}
	// A second press records nothing.
	tb.press(t, card.messageID, photoData("ok", p.ID))
	if got := tb.lastAnswer(); !strings.Contains(got, "Already saved") || len(tb.readings(t)) != 2 {
		t.Errorf("second press: %q, %d readings", got, len(tb.readings(t)))
	}
}

// TestPhotoFixValue: ✏️ asks for the right value, which is recorded as
// typed (source manual) with the photo; Cancel leaves the card waiting.
func TestPhotoFixValue(t *testing.T) {
	tb := newTestBot(t)
	onboardWithoutInverter(t, tb)
	setupOCR(t, tb, meterExt(12345.6, domain.MeterElectricity), nil)
	card := tb.photoAndRead(t, "file-f", "")
	p := tb.lastPhoto(t)

	tb.press(t, card.messageID, photoData("fix", p.ID))
	prompt := tb.expectLast(t, "✏️ ⚡ Electricity · March\nType the reading, e.g. 12345 or 12345.6.\nRead in the photo: 12,345.6\u00a0kWh\nThis is the first reading of this meter.")
	if !prompt.hasButton(photoData("stop", p.ID)) || tb.state(t) != string(stPhotoValue) {
		t.Fatalf("prompt = %+v, state %q", prompt, tb.state(t))
	}
	tb.press(t, prompt.messageID, photoData("stop", p.ID))
	tb.expectLast(t, "Cancelled")
	if tb.state(t) != "" || tb.storedPhoto(t, p.ID).Status != domain.PhotoReview {
		t.Fatalf("cancel: state %q, photo %+v", tb.state(t), tb.storedPhoto(t, p.ID))
	}

	tb.press(t, card.messageID, photoData("fix", p.ID))
	prompt = tb.api.last()
	tb.text(t, "twelve")
	tb.expectLast(t, "valid meter value")
	if tb.state(t) != string(stPhotoValue) {
		t.Fatalf("state after a bad value = %q", tb.state(t))
	}
	marks := len(tb.api.markups)
	tb.text(t, "12345,7")
	reply := tb.expectLast(t, "✅ ⚡ Electricity for March: 12,345.7\u00a0kWh\nStill needed for March:")
	if reply.edit || !reply.hasButton(cbMtr+"start:2026-03") {
		t.Errorf("the typed value must be answered with a new message: %+v", reply)
	}
	if c := tb.cardOf(t, card); c.text != "✅ ⚡ Electricity for March: 12,345.7\u00a0kWh" || c.markup != nil {
		t.Errorf("card after the typed value = %+v", c)
	}
	if m := tb.api.markups[marks:]; len(m) != 1 || m[0].messageID != prompt.messageID || len(m[0].inlineData()) != 0 {
		t.Errorf("the prompt keeps its Cancel: %+v", m)
	}
	rs := tb.readings(t)
	if len(rs) != 1 || rs[0].Value != 12345.7 || rs[0].Source != domain.SourceManual || rs[0].PhotoFileID != "file-f" {
		t.Fatalf("readings = %+v", rs)
	}
	if tb.state(t) != "" {
		t.Errorf("state = %q", tb.state(t))
	}
}

// TestPhotoMeterAndMonth changes the meter and the month of a reading
// before confirming it: readings handed over on the 1st belong to the
// previous month.
func TestPhotoMeterAndMonth(t *testing.T) {
	tb := newTestBot(t)
	onboardWithoutInverter(t, tb)
	setupOCR(t, tb, meterExt(321.5, domain.MeterGas), nil)
	card := tb.photoAndRead(t, "file-w", "")
	p := tb.lastPhoto(t)
	if !strings.HasPrefix(card.text, "🔥 Gas · March\nIn the photo: 321.5") {
		t.Fatalf("card = %q", card.text)
	}

	tb.press(t, card.messageID, photoData("meters", p.ID))
	picker := tb.cardOf(t, card)
	if !picker.hasButton(photoData("m", p.ID, "water_cold")) || !picker.hasButton(photoData("back", p.ID)) {
		t.Fatalf("picker = %v", picker.inlineData())
	}
	tb.press(t, card.messageID, photoData("m", p.ID, "water_cold"))
	if c := tb.cardOf(t, card); !strings.HasPrefix(c.text, "💧 Cold water · March\nIn the photo: 321.5") || !c.hasButton(photoData("ok", p.ID)) {
		t.Fatalf("card after the meter = %+v", c)
	}
	tb.press(t, card.messageID, photoData("p", p.ID, "2026-02"))
	c := tb.cardOf(t, card)
	if !strings.HasPrefix(c.text, "💧 Cold water · February\nIn the photo: 321.5") || !c.hasButton(photoData("p", p.ID, "2026-03")) || c.hasButton(photoData("p", p.ID, "2026-02")) {
		t.Fatalf("card after the month = %q %v", c.text, c.inlineData())
	}
	if got := tb.lastAnswer(); got != "📅 Now for February" {
		t.Errorf("toast = %q", got)
	}
	// Months outside the previous / current / next one are refused.
	tb.press(t, card.messageID, photoData("p", p.ID, "2025-11"))
	if tb.storedPhoto(t, p.ID).Period != period(time.February) {
		t.Error("a far month must be refused")
	}

	tb.press(t, card.messageID, photoData("ok", p.ID))
	rs := tb.readings(t)
	if len(rs) != 1 || rs[0].Meter != domain.MeterColdWater || rs[0].Period != period(time.February) || rs[0].Source != domain.SourceOCR {
		t.Fatalf("readings = %+v", rs)
	}
}

// TestPhotoGemini covers Gemini as the fallback of a failing Ollama, as the
// second opinion the user asks for, and a failed second opinion that keeps
// the first value.
func TestPhotoGemini(t *testing.T) {
	tb := newTestBot(t)
	onboardWithoutInverter(t, tb)
	readers := setupReaders(t, tb, nil, fmt.Errorf("dial: %w", ocr.ErrUnavailable), true)
	readers.gemini.set(meterExt(77.5, domain.MeterHotWater), nil)

	card := tb.photoAndRead(t, "file-g1", "")
	want := "♨️ Hot water · March\n" +
		"In the photo: 77.5\u00a0m³\n" +
		"Why:\n" +
		"• 🏠 Home server: does not answer\n" +
		"\n" +
		"Check it against the photo. Is it right?"
	if card.text != want {
		t.Errorf("fallback card =\n%s\nwant\n%s", card.text, want)
	}
	p := tb.lastPhoto(t)
	if card.hasButton(photoData("gemini", p.ID)) || !card.hasButton(photoData("retry", p.ID)) || strings.Join(p.Tried, ",") != "ollama,gemini" {
		t.Errorf("read by Gemini: buttons %v, tried %v", card.inlineData(), p.Tried)
	}

	// Ollama reads a wrong value; the user asks Gemini.
	readers.ollama.set(meterExt(1000, domain.MeterElectricity), nil)
	readers.gemini.set(meterExt(1001, domain.MeterElectricity), nil)
	card = tb.photoAndRead(t, "file-g2", "")
	p = tb.lastPhoto(t)
	if !strings.Contains(card.text, "In the photo: 1,000") || !card.hasButton(photoData("gemini", p.ID)) || card.hasButton(photoData("retry", p.ID)) {
		t.Fatalf("Ollama card = %q %v", card.text, card.inlineData())
	}
	geminiCalls := readers.gemini.callCount()
	tb.press(t, card.messageID, photoData("gemini", p.ID))
	if c := tb.cardOf(t, card); c.text != "🔁 Reading the photo again…" || c.markup != nil {
		t.Errorf("rereading card = %+v", c)
	}
	tb.press(t, card.messageID, photoData("ok", p.ID))
	if got := tb.lastAnswer(); !strings.Contains(got, "Still reading") {
		t.Errorf("press while reading = %q", got)
	}
	ollamaCalls := readers.ollama.callCount()
	tb.readPhotos()
	if c := tb.cardOf(t, card); !strings.Contains(c.text, "In the photo: 1,001") {
		t.Errorf("Gemini card = %q", c.text)
	}
	if readers.ollama.callCount() != ollamaCalls || readers.gemini.callCount() != geminiCalls+1 {
		t.Error("asking Gemini must not ask Ollama again")
	}

	// Gemini fails on the second opinion: the first value stays.
	readers.ollama.set(meterExt(5, domain.MeterElectricity), nil)
	readers.gemini.set(nil, fmt.Errorf("429: %w", ocr.ErrQuota))
	card = tb.photoAndRead(t, "file-g3", "")
	p = tb.lastPhoto(t)
	tb.press(t, card.messageID, photoData("gemini", p.ID))
	tb.readPhotos()
	c := tb.cardOf(t, card)
	if !strings.Contains(c.text, "In the photo: 5") || !strings.Contains(c.text, "Why:\n• ☁️ Google: limits the requests for now: try later") || !c.hasButton(photoData("ok", p.ID)) {
		t.Errorf("failed second opinion = %q %v", c.text, c.inlineData())
	}
}

// TestPhotoManualEntry: with both readers off the photo is kept and its
// value typed; the receipt hint points at /pay.
func TestPhotoManualEntry(t *testing.T) {
	tb := newTestBot(t)
	onboardWithoutInverter(t, tb)
	readers := setupOCR(t, tb, meterExt(1, domain.MeterGas), nil)
	tb.setOCR(t, func(o *domain.OCRSettings) { o.OllamaEnabled = false })

	card := tb.photoAndRead(t, "file-m", "")
	p := tb.lastPhoto(t)
	for _, want := range []string{"📷 Could not read the numbers automatically.", "Automatic reading is off", "Which meter is in the photo?", "/pay"} {
		if !strings.Contains(card.text, want) {
			t.Errorf("card lacks %q: %q", want, card.text)
		}
	}
	if card.hasButton(photoData("retry", p.ID)) || !card.hasButton(photoData("m", p.ID, "gas")) || readers.ollama.callCount() != 0 {
		t.Fatalf("buttons %v, Ollama calls %d", card.inlineData(), readers.ollama.callCount())
	}
	if string(tb.storedPhoto(t, p.ID).Image) != string(photoBytes) {
		t.Error("the photo must be kept even when nobody reads it")
	}

	tb.press(t, card.messageID, photoData("m", p.ID, "gas"))
	if c := tb.cardOf(t, card); !strings.Contains(c.text, "🔥 Gas · March\nTap «✏️ Type the number»") {
		t.Errorf("card after the meter = %q", c.text)
	}
	tb.expectLast(t, "✏️ 🔥 Gas · March")
	tb.text(t, "2345,678")
	rs := tb.readings(t)
	if len(rs) != 1 || rs[0].Meter != domain.MeterGas || rs[0].Value != 2345.678 || rs[0].Source != domain.SourceManual || rs[0].PhotoFileID != "file-m" {
		t.Fatalf("readings = %+v", rs)
	}
}

// TestPhotoNothingReadAndRetry: a reader that finds nothing leaves the
// value to the user, and "Try again" queues the photo once more.
func TestPhotoNothingReadAndRetry(t *testing.T) {
	tb := newTestBot(t)
	onboardWithoutInverter(t, tb)
	readers := setupOCR(t, tb, &ocr.Extraction{Kind: ocr.KindUnknown, Text: "blurry"}, nil)
	card := tb.photoAndRead(t, "file-n", "")
	p := tb.lastPhoto(t)
	if !strings.HasPrefix(card.text, "📷 Could not read the numbers automatically.\n💡 Shoot closer") ||
		!strings.Contains(card.text, "Why:\n• 🏠 Home server: no numbers to be seen") || !card.hasButton(photoData("retry", p.ID)) {
		t.Fatalf("card = %q %v", card.text, card.inlineData())
	}
	if p.Status != domain.PhotoManual || p.Kind != ocr.KindUnknown || strings.Join(p.Failures, ",") != "ollama:nothing" {
		t.Errorf("photo = %+v", p)
	}

	readers.ollama.set(meterExt(42, domain.MeterElectricity), nil)
	tb.press(t, card.messageID, photoData("retry", p.ID))
	if c := tb.cardOf(t, card); c.text != "🔁 Reading the photo again…" {
		t.Errorf("retry card = %q", c.text)
	}
	tb.readPhotos()
	if c := tb.cardOf(t, card); !strings.HasPrefix(c.text, "⚡ Electricity · March\nIn the photo: 42") {
		t.Errorf("card after the retry = %q", c.text)
	}
	if p = tb.storedPhoto(t, p.ID); p.Status != domain.PhotoReview || len(p.Failures) != 0 {
		t.Errorf("photo after the retry = %+v", p)
	}
}

// TestPhotoWaitsForTelegram: a photo that cannot be downloaded because
// Telegram is unreachable stays in the queue and is read later.
func TestPhotoWaitsForTelegram(t *testing.T) {
	tb := newTestBot(t)
	onboardWithoutInverter(t, tb)
	setupOCR(t, tb, meterExt(9, domain.MeterElectricity), nil)
	files := tb.Bot.api.(*fileAPI)
	link := files.link
	files.link = "http://127.0.0.1:1/photo.jpg"

	progress := tb.sendPhoto(t, "file-t", "")
	processed, retry := tb.nextPhoto(context.Background())
	if !processed || !retry {
		t.Fatalf("nextPhoto = %v, %v; want a retry", processed, retry)
	}
	p := tb.lastPhoto(t)
	if p.Status != domain.PhotoQueued || p.Image != nil || p.Attempts != 1 || !p.RetryAt.Equal(tb.Bot.now().Add(photoRetryDelay)) {
		t.Fatalf("photo after a failed download = %+v", p)
	}
	files.link = link
	tb.readPhotos()
	if tb.lastPhoto(t).Status != domain.PhotoQueued {
		t.Fatal("the photo waits for its retry time")
	}
	tb.later(photoRetryDelay)
	tb.readPhotos()
	// The photo waited long: its card comes as a new reply (that notifies)
	// and the progress message goes.
	c := tb.replyTo(t, p.MessageID)
	if c.messageID == progress.messageID || !strings.HasPrefix(c.text, "⚡ Electricity · March\nIn the photo: 9") || tb.lastPhoto(t).ReplyID != c.messageID {
		t.Errorf("card = %+v", c)
	}
	tb.api.mu.Lock()
	deleted := append([]int(nil), tb.api.deleted...)
	tb.api.mu.Unlock()
	if len(deleted) != 1 || deleted[0] != progress.messageID {
		t.Errorf("deleted = %v, want the progress message %d", deleted, progress.messageID)
	}
}

// TestPhotoSingleMeterHome: in a home with one meter every reading is that
// meter's, and the last missing reading brings the summary with the
// submission button.
func TestPhotoSingleMeterHome(t *testing.T) {
	tb := newTestBot(t)
	onboardWithoutInverter(t, tb)
	tb.setSettings(t, func(s *domain.HomeSettings) { s.Meters = []domain.MeterType{domain.MeterElectricity} })
	readers := setupOCR(t, tb, &ocr.Extraction{Kind: ocr.KindMeter, Reading: f64(10)}, nil)
	card := tb.photoAndRead(t, "file-s", "")
	p := tb.lastPhoto(t)
	if p.Meter != domain.MeterElectricity || !strings.HasPrefix(card.text, "⚡ Electricity · March\nIn the photo: 10") {
		t.Fatalf("photo %+v, card %q", p, card.text)
	}
	if got := readers.ollama.got.Meters; len(got) != 1 || got[0] != domain.MeterElectricity {
		t.Errorf("the reader must be told the meters of the home: %v", got)
	}
	tb.press(t, card.messageID, photoData("ok", p.ID))
	if c := tb.cardOf(t, card); strings.Contains(c.text, "Still needed") {
		t.Errorf("nothing is missing: %q", c.text)
	}
	summary := tb.expectLast(t, "Readings for March 2026:")
	if !summary.hasButton(domain.CBMeterSubmit + "2026-03") {
		t.Errorf("summary buttons = %v", summary.inlineData())
	}
}

// TestPhotoDoubleTapRecordsOnce delivers two presses of ✅ at once.
func TestPhotoDoubleTapRecordsOnce(t *testing.T) {
	tb := newTestBot(t)
	onboardWithoutInverter(t, tb)
	setupOCR(t, tb, meterExt(10, domain.MeterGas), nil)
	card := tb.photoAndRead(t, "file-d", "")
	p := tb.lastPhoto(t)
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
				Data: photoData("ok", p.ID),
				Message: models.MaybeInaccessibleMessage{
					Type:    models.MaybeInaccessibleMessageTypeMessage,
					Message: &models.Message{ID: card.messageID, Chat: models.Chat{ID: tgChat}},
				},
			}})
		}(i)
	}
	close(start)
	wg.Wait()
	if rs := tb.readings(t); len(rs) != 1 {
		t.Fatalf("double tap recorded %d readings", len(rs))
	}
}

// TestPhotoDelete forgets a photo.
func TestPhotoDelete(t *testing.T) {
	tb := newTestBot(t)
	onboardWithoutInverter(t, tb)
	setupOCR(t, tb, meterExt(10, domain.MeterGas), nil)
	card := tb.photoAndRead(t, "file-x", "")
	p := tb.lastPhoto(t)
	tb.press(t, card.messageID, photoData("del", p.ID))
	if c := tb.cardOf(t, card); c.text != "🗑 Photo dropped, nothing recorded." || c.markup != nil {
		t.Errorf("card = %+v", c)
	}
	tb.press(t, card.messageID, photoData("ok", p.ID))
	if got := tb.lastAnswer(); got != "This photo was deleted." || len(tb.readings(t)) != 0 {
		t.Errorf("press on a deleted photo: %q", got)
	}
}

// TestMeterDialoguePhotos: photos sent in the meter dialogue are meter
// photos of the dialogue's month, of its meter when it asked for one.
func TestMeterDialoguePhotos(t *testing.T) {
	tb := newTestBot(t)
	onboardWithoutInverter(t, tb)
	readers := setupOCR(t, tb, meterExt(123, domain.MeterElectricity), nil)

	tb.text(t, "/meters")
	over := tb.expectLast(t, "Meter readings for March 2026")
	if !strings.Contains(over.text, "or send its photo") || !over.hasButton(cbMtr+"period:2026-02") {
		t.Fatalf("overview = %q %v", over.text, over.inlineData())
	}
	tb.press(t, over.messageID, cbMtr+"period:2026-02")
	over = tb.expectLast(t, "Meter readings for February 2026")
	if !over.hasButton(cbMtr + "period:2026-03") {
		t.Errorf("February overview = %v", over.inlineData())
	}

	tb.sendPhoto(t, "file-d1", "")
	first := tb.lastPhoto(t)
	if first.Purpose != domain.PhotoMeter || first.Period != period(time.February) || first.MeterChosen || tb.state(t) != string(stMeterPick) {
		t.Fatalf("first photo = %+v, state %q", first, tb.state(t))
	}
	tb.press(t, over.messageID, cbMtr+"pick:gas")
	tb.expectLast(t, "Or just send a photo of this meter.")
	tb.photo(t, "file-d2", "")
	second := tb.lastPhoto(t)
	if second.Meter != domain.MeterGas || !second.MeterChosen || second.Period != period(time.February) {
		t.Fatalf("second photo = %+v", second)
	}
	tb.expectLast(t, "Tap a meter to type its reading")
	if tb.state(t) != string(stMeterPick) {
		t.Errorf("state = %q", tb.state(t))
	}

	tb.readPhotos()
	if !readers.ollama.got.Meter {
		t.Error("the reader must be told that the photo shows a meter")
	}
	if p := tb.storedPhoto(t, first.ID); p.Meter != domain.MeterElectricity {
		t.Errorf("first photo meter = %q, want the recognised one", p.Meter)
	}
	if p := tb.storedPhoto(t, second.ID); p.Meter != domain.MeterGas {
		t.Errorf("second photo meter = %q, want the chosen one", p.Meter)
	}
}

// TestMetersOverviewHomeMeters lists the meters of the home only (plus any
// meter already read for the month), and explains a home without meters.
func TestMetersOverviewHomeMeters(t *testing.T) {
	tb := newTestBot(t)
	onboardWithoutInverter(t, tb)
	tb.setSettings(t, func(s *domain.HomeSettings) {
		s.Meters = []domain.MeterType{domain.MeterElectricity, domain.MeterColdWater}
	})
	if _, err := tb.deps.Meters.Record(context.Background(), tb.user(t).ID, period(time.March), domain.MeterGas, 5, "", ""); err != nil {
		t.Fatal(err)
	}
	tb.text(t, "/meters")
	over := tb.expectLast(t, "Meter readings for March 2026")
	for _, m := range []string{"electricity", "water_cold", "gas"} {
		if !over.hasButton(cbMtr + "pick:" + m) {
			t.Errorf("overview lacks %s: %v", m, over.inlineData())
		}
	}
	for _, m := range []string{"water_hot", "heating"} {
		if over.hasButton(cbMtr + "pick:" + m) {
			t.Errorf("overview shows %s, which the home does not have", m)
		}
	}

	tb.text(t, "/cancel")
	tb.setSettings(t, func(s *domain.HomeSettings) { s.Meters = nil })
	tb.text(t, "/meters")
	over = tb.expectLast(t, "Meter readings for March 2026")
	if !strings.Contains(over.text, "✅ 🔥 Gas: 5") {
		t.Errorf("a reading on record stays visible: %q", over.text)
	}
	tb.press(t, over.messageID, cbMtr+"period:2026-02")
	over = tb.expectLast(t, "No meters are selected")
	if !over.hasButton(cbMtr + "settings") {
		t.Fatalf("no-meters overview = %v", over.inlineData())
	}
	// The button ends the dialogue and opens the meters of the home.
	tb.press(t, over.messageID, cbMtr+"settings")
	if m := tb.cardOf(t, over); !m.hasButton(cbSet+"meters:t:gas") || tb.state(t) != "" {
		t.Errorf("meters settings = %v, state %q", m.inlineData(), tb.state(t))
	}
}

// TestSettingsMeters toggles the meters of the home.
func TestSettingsMeters(t *testing.T) {
	tb := newTestBot(t)
	onboardWithoutInverter(t, tb)
	tb.text(t, "/settings")
	menu := tb.expectLast(t, "⚙️ Settings")
	tb.press(t, menu.messageID, cbSet+"meters")
	sub := tb.expectLast(t, "🧮 Meters of your home: ⚡ Electricity, 🔥 Gas, 💧 Cold water, ♨️ Hot water, 🌡 Heating")
	if !sub.hasButton(cbSet + "meters:t:water_hot") {
		t.Fatalf("meters menu = %v", sub.inlineData())
	}
	tb.press(t, sub.messageID, cbSet+"meters:t:water_hot")
	tb.press(t, sub.messageID, cbSet+"meters:t:gas")
	tb.expectLast(t, "🧮 Meters of your home: ⚡ Electricity, 💧 Cold water, 🌡 Heating")
	tb.press(t, sub.messageID, cbSet+"meters:t:gas")
	tb.expectLast(t, "🧮 Meters of your home: ⚡ Electricity, 🔥 Gas, 💧 Cold water, 🌡 Heating")
	s, _ := tb.deps.Home.Settings(context.Background(), tb.user(t).ID)
	if fmt.Sprint(s.Meters) != "[electricity gas water_cold heating]" {
		t.Errorf("meters = %v", s.Meters)
	}
	// Every switch flips: only hot water is left, then nothing.
	for _, m := range domain.MeterTypes {
		tb.press(t, sub.messageID, cbSet+"meters:t:"+string(m))
	}
	tb.expectLast(t, "🧮 Meters of your home: ♨️ Hot water\n")
	tb.press(t, sub.messageID, cbSet+"meters:t:water_hot")
	tb.expectLast(t, "🧮 Meters of your home: none (no readings are submitted)")
}

// TestSettingsPhotoRecognition walks the photo recognition menu: the
// Google key (its message deleted, shown masked, checked at once), the
// readers' switches (one switched on is checked), the check, and the
// address and models of the advanced menu.
func TestSettingsPhotoRecognition(t *testing.T) {
	tb := newTestBot(t)
	onboardWithoutInverter(t, tb)
	readers := setupOCR(t, tb, meterExt(1, domain.MeterGas), nil)
	tb.text(t, "/settings")
	tb.press(t, tb.api.last().messageID, cbSet+"ai")
	if got := tb.buttonText(t, tb.api.last(), cbSet+"ocr"); got != "📷 Photos: 🏠 Home server" {
		t.Errorf("photo button = %q", got)
	}
	tb.press(t, tb.api.last().messageID, cbSet+"ocr")
	menu := tb.expectLast(t, "🏠 Home server: ✅ on\n    Photos stay at home.")
	if !strings.Contains(menu.text, "☁️ Google Gemini, the fallback: ❌ off") || strings.Contains(menu.text, "ollama.test") {
		t.Errorf("menu = %q", menu.text)
	}
	// The key and the address are in 🔑 Keys and servers.
	if menu.hasButton(cbSet+"ocr:key") || lastButton(menu) != cbSet+"ai" {
		t.Errorf("menu = %v", menu.inlineData())
	}
	for _, d := range []string{"ocr:ollama", "ocr:gemini", "ocr:check", "ocr:adv"} {
		if !menu.hasButton(cbSet + d) {
			t.Fatalf("menu lacks %s: %v", d, menu.inlineData())
		}
	}

	// Switching Gemini on without a key asks for the key.
	tb.press(t, menu.messageID, cbSet+"ocr:gemini")
	tb.expectLast(t, "🔑 The Google key is free")
	tb.text(t, "short")
	tb.expectLast(t, "does not look like an API key")
	keyMsg := tb.nextMsg + 1
	tb.text(t, " AIzaSyTest0123456789abcdefghijklmnopq ")
	saved := tb.expectLast(t, "✅ Saved.")
	if !strings.Contains(saved.text, "☁️ Google Gemini, the fallback: ✅ on") || !strings.Contains(saved.text, "✅ 🏠 Home server: works\n✅ ☁️ Google: works") {
		t.Errorf("after the key = %q", saved.text)
	}
	tb.api.mu.Lock()
	deleted := append([]int(nil), tb.api.deleted...)
	tb.api.mu.Unlock()
	if len(deleted) != 2 || deleted[1] != keyMsg {
		t.Errorf("deleted messages = %v, want both key messages (the last %d)", deleted, keyMsg)
	}
	s, _ := tb.deps.Home.Settings(context.Background(), tb.user(t).ID)
	if s.OCR.GeminiKey != "AIzaSyTest0123456789abcdefghijklmnopq" || !s.OCR.GeminiEnabled {
		t.Fatalf("ocr settings = %+v", s.OCR)
	}
	for _, m := range tb.api.all() {
		if strings.Contains(m.text, "AIzaSyTest0123456789") {
			t.Errorf("the key was shown in full: %q", m.text)
		}
	}

	// The home server off; the check covers the readers that are on.
	menu = tb.api.last()
	tb.press(t, menu.messageID, cbSet+"ocr:ollama")
	tb.expectLast(t, "🏠 Home server: ❌ off")
	tb.press(t, menu.messageID, cbSet+"ocr:check")
	tb.expectLast(t, "\n\n✅ ☁️ Google: works")
	readers.gemini.checkErr = fmt.Errorf("400: %w", ocr.ErrAuth)
	tb.press(t, menu.messageID, cbSet+"ocr:check")
	if c := tb.expectLast(t, "❌ ☁️ Google: refused the key\nEnter the key again: ⚙️ Settings → 🤖 AI → 🔑 Keys and servers."); strings.Contains(c.text, "🏠 Home server: works") {
		t.Errorf("a reader that is off is not checked: %q", c.text)
	}
	// Switched on again, the home server is checked at once.
	tb.press(t, menu.messageID, cbSet+"ocr:ollama")
	tb.expectLast(t, "✅ 🏠 Home server: works")

	// A custom Ollama address, in the advanced menu; "-" goes back to the
	// default one.
	tb.press(t, menu.messageID, cbSet+"ocr:adv")
	adv := tb.expectLast(t, "🛠 For technicians\n\n🏠 Ollama: http://ollama.test:11434 · model vision-test\n☁️ Gemini: key AIza…nopq · model gemini-3.5-flash")
	// The address is asked for in 🔑 Keys and servers; the button the
	// advanced menu had in earlier builds still asks and comes back here.
	if adv.hasButton(cbSet + "ocr:url") {
		t.Errorf("advanced = %v", adv.inlineData())
	}
	tb.press(t, adv.messageID, cbSet+"ocr:url")
	tb.text(t, "192.168.1.5:11434")
	tb.expectLast(t, "not an http:// or https:// address")
	tb.text(t, "http://192.168.1.5:11434/")
	tb.expectLast(t, "🏠 Ollama: http://192.168.1.5:11434 · model vision-test")
	tb.photoAndRead(t, "file-u", "")
	if !readers.wasAsked("ollama http://192.168.1.5:11434 vision-test") {
		t.Errorf("readers asked = %v", readers.asked)
	}
	tb.press(t, adv.messageID, cbSet+"ocr:omodel")
	tb.text(t, "gemma3:12b")
	tb.expectLast(t, "🏠 Ollama: http://192.168.1.5:11434 · model gemma3:12b")
	tb.press(t, adv.messageID, cbSet+"ocr:url")
	tb.text(t, "-")
	tb.expectLast(t, "🏠 Ollama: http://host.docker.internal:11434 · model gemma3:12b")

	// "-" removes the key and switches Gemini off.
	tb.press(t, adv.messageID, cbSet+"ocr:key")
	tb.text(t, "-")
	tb.expectLast(t, "☁️ Google Gemini, the fallback: ❌ off")
	tb.press(t, adv.messageID, cbSet+"ocr:adv")
	tb.expectLast(t, "☁️ Gemini: key not set")
}

// TestPhotoDownloadGivesUp: a photo whose download keeps failing while
// Telegram answers is tried again later and later, and after
// maxDownloadAttempts the card asks for the value.
func TestPhotoDownloadGivesUp(t *testing.T) {
	tb := newTestBot(t)
	onboardWithoutInverter(t, tb)
	setupOCR(t, tb, meterExt(9, domain.MeterElectricity), nil)
	tb.Bot.api.(*fileAPI).link = "http://127.0.0.1:1/photo.jpg"
	progress := tb.sendPhoto(t, "file-lost", "")
	for i := 1; i < maxDownloadAttempts; i++ {
		if _, retry := tb.nextPhoto(context.Background()); !retry {
			t.Fatalf("attempt %d gave up", i)
		}
		p := tb.lastPhoto(t)
		if p.Attempts != i || !p.RetryAt.Equal(tb.Bot.now().Add(downloadBackoff(i))) {
			t.Fatalf("after attempt %d: %+v", i, p)
		}
		tb.later(downloadBackoff(i))
	}
	if _, retry := tb.nextPhoto(context.Background()); retry {
		t.Fatal("the last attempt must give up")
	}
	if c := tb.replyTo(t, progress.replyTo); !strings.Contains(c.text, "the photo could not be downloaded") || tb.lastPhoto(t).Status != domain.PhotoManual {
		t.Errorf("card = %q", c.text)
	}
	if downloadBackoff(1) != photoRetryDelay || downloadBackoff(3) != 4*photoRetryDelay || downloadBackoff(20) != maxDownloadBackoff {
		t.Error("the backoff doubles up to its cap")
	}
}

// TestPhotoCardDeliveredLater: a card that cannot reach Telegram stays
// pending and goes out once Telegram answers again.
func TestPhotoCardDeliveredLater(t *testing.T) {
	tb := newTestBot(t)
	onboardWithoutInverter(t, tb)
	setupOCR(t, tb, meterExt(77, domain.MeterGas), nil)
	progress := tb.sendPhoto(t, "file-p", "")
	down := &url.Error{Op: "Post", URL: "https://api.telegram.org", Err: &net.OpError{Op: "dial", Net: "tcp", Err: errors.New("network is unreachable")}}
	tb.api.failEdits(down)
	tb.api.fail(down, nil)
	tb.readPhotos()
	p := tb.lastPhoto(t)
	if p.Status != domain.PhotoReview || !p.CardPending {
		t.Fatalf("photo while Telegram is down = %+v", p)
	}
	// Too many requests: still pending.
	busy := &bot.TooManyRequestsError{Message: "too many requests", RetryAfter: 3}
	tb.api.failEdits(busy)
	tb.api.fail(busy, nil)
	tb.deliverPendingCards(context.Background())
	if p := tb.lastPhoto(t); !p.CardPending {
		t.Fatalf("a card refused for a while must stay pending: %+v", p)
	}
	tb.api.failEdits(nil)
	tb.api.fail(nil, nil)
	tb.deliverPendingCards(context.Background())
	if c := tb.cardOf(t, progress); !strings.HasPrefix(c.text, "🔥 Gas · March\nIn the photo: 77") {
		t.Errorf("card = %q", c.text)
	}
	if p := tb.lastPhoto(t); p.CardPending || p.ReplyID != progress.messageID {
		t.Errorf("photo after the delivery = %+v", p)
	}

	// A card Telegram refuses for good is given up.
	tb.sendPhoto(t, "file-blocked", "")
	blocked := fmt.Errorf("%w, Forbidden: bot was blocked by the user", bot.ErrorForbidden)
	tb.api.failEdits(blocked)
	tb.api.fail(blocked, nil)
	tb.readPhotos()
	if p := tb.lastPhoto(t); p.CardPending {
		t.Errorf("a refused card must not be retried: %+v", p)
	}
	tb.api.failEdits(nil)
	tb.api.fail(nil, nil)
}

// TestPhotoValueInMeterDialogue: ✏️ pressed during the meter dialogue asks
// for the value and then goes back to the dialogue; in any other dialogue it
// is refused; the Cancel of an old prompt only loses its button.
func TestPhotoValueInMeterDialogue(t *testing.T) {
	tb := newTestBot(t)
	onboardWithoutInverter(t, tb)
	setupOCR(t, tb, meterExt(500, domain.MeterGas), nil)
	card := tb.photoAndRead(t, "file-v", "")
	p := tb.lastPhoto(t)

	tb.text(t, "/settings")
	menu := tb.expectLast(t, "Settings")
	tb.press(t, menu.messageID, cbSet+"hour:other")
	tb.press(t, card.messageID, photoData("fix", p.ID))
	if got := tb.lastAnswer(); !strings.Contains(got, "finish the current step") || tb.state(t) != string(stSettingsNotifyHour) {
		t.Fatalf("✏️ in the settings: %q, state %q", got, tb.state(t))
	}
	tb.text(t, "/cancel")

	tb.text(t, "/meters")
	tb.press(t, tb.api.last().messageID, cbMtr+"period:2026-02")
	tb.press(t, card.messageID, photoData("fix", p.ID))
	prompt := tb.expectLast(t, "✏️ 🔥 Gas · March")
	if tb.state(t) != string(stPhotoValue) {
		t.Fatalf("state = %q", tb.state(t))
	}
	tb.text(t, "501")
	over := tb.expectLast(t, "Meter readings for February 2026")
	if tb.state(t) != string(stMeterPick) || !strings.Contains(over.text, "Tap a meter to type its reading") {
		t.Errorf("after the value: state %q, overview %q", tb.state(t), over.text)
	}
	if rs := tb.readings(t); len(rs) != 1 || rs[0].Value != 501 {
		t.Fatalf("readings = %+v", rs)
	}

	// The Cancel of the old prompt does not touch the dialogue.
	tb.press(t, prompt.messageID, photoData("stop", p.ID))
	if tb.state(t) != string(stMeterPick) {
		t.Errorf("old prompt cancel changed the state to %q", tb.state(t))
	}
}

// TestPhotoSecondOpinionOfAnotherKind: a second opinion that reads a
// receipt on a meter photo keeps the value read before and says so.
func TestPhotoSecondOpinionOfAnotherKind(t *testing.T) {
	tb := newTestBot(t)
	onboardWithoutInverter(t, tb)
	readers := setupReaders(t, tb, meterExt(321, domain.MeterGas), nil, true)
	card := tb.photoAndRead(t, "file-k", "")
	p := tb.lastPhoto(t)
	readers.gemini.set(receiptExt(), nil)
	tb.press(t, card.messageID, photoData("gemini", p.ID))
	tb.readPhotos()
	c := tb.cardOf(t, card)
	if !strings.HasPrefix(c.text, "🔥 Gas · March\nIn the photo: 321") || !strings.Contains(c.text, "• ☁️ Google: no numbers to be seen") {
		t.Fatalf("card = %q", c.text)
	}
	if p := tb.storedPhoto(t, p.ID); p.Receipt != nil || p.Value == nil || *p.Value != 321 {
		t.Errorf("photo = %+v", p)
	}
}

// TestPhotoValueWhileReadingAgain: a value typed while the photo is read
// again waits for the new card.
func TestPhotoValueWhileReadingAgain(t *testing.T) {
	tb := newTestBot(t)
	onboardWithoutInverter(t, tb)
	setupReaders(t, tb, meterExt(10, domain.MeterGas), nil, true)
	card := tb.photoAndRead(t, "file-w", "")
	p := tb.lastPhoto(t)
	tb.press(t, card.messageID, photoData("fix", p.ID))
	tb.press(t, card.messageID, photoData("gemini", p.ID))
	tb.text(t, "11")
	tb.expectLast(t, "Still reading")
	if tb.state(t) != string(stPhotoValue) || len(tb.readings(t)) != 0 {
		t.Fatalf("state %q, readings %d", tb.state(t), len(tb.readings(t)))
	}
}

// TestTwoZoneMeter: a day/night electricity meter is switched on in the
// meters menu; its day and night readings are submitted apart, the
// readings of the one-zone meter before it stay in their months.
func TestTwoZoneMeter(t *testing.T) {
	tb := newTestBot(t)
	onboardWithoutInverter(t, tb)
	ctx := context.Background()
	uid := tb.user(t).ID
	if _, err := tb.deps.Meters.Record(ctx, uid, period(time.February), domain.MeterElectricity, 12000, "", ""); err != nil {
		t.Fatal(err)
	}

	tb.text(t, "/settings")
	tb.press(t, tb.api.last().messageID, cbSet+"meters")
	sub := tb.api.last()
	// The zones sit next to the electricity, on its row.
	kb := sub.markup.(*models.InlineKeyboardMarkup)
	if first := kb.InlineKeyboard[0]; len(first) != 2 || first[0].CallbackData != cbSet+"meters:t:electricity" ||
		first[1].CallbackData != cbSet+"meters:zones" || first[1].Text != "⬜ 🌗 Day/night" {
		t.Fatalf("the electricity row = %+v", first)
	}
	tb.press(t, sub.messageID, cbSet+"meters:zones")
	tb.expectLast(t, "🧮 Meters of your home: ⚡ Electricity (day/night), 🔥 Gas")
	if got := tb.buttonText(t, tb.api.last(), cbSet+"meters:zones"); got != "✅ 🌗 Day/night" {
		t.Errorf("switch after = %q", got)
	}
	if got := tb.buttonText(t, tb.api.last(), cbSet+"meters:t:electricity"); got != "✅ ⚡ Electricity" {
		t.Errorf("electricity toggle = %q", got)
	}
	// Only the meters of the list switch: a zone is not one of them.
	tb.press(t, sub.messageID, cbSet+"meters:t:electricity_day")
	if got := tb.lastAnswer(); !strings.Contains(got, "pick one") {
		t.Errorf("a zone switched alone: %q", got)
	}

	// The readings: day and night apart, each a meter of its own.
	tb.text(t, "🔢 Readings")
	over := tb.expectLast(t, "Meter readings for March 2026")
	for _, want := range []string{"⚡ Electricity, day: not yet", "⚡ Electricity, night: not yet"} {
		if !strings.Contains(over.text, want) {
			t.Errorf("overview lacks %q:\n%s", want, over.text)
		}
	}
	if over.hasButton(cbMtr+"pick:electricity") || !over.hasButton(cbMtr+"pick:electricity_day") || !over.hasButton(cbMtr+"pick:electricity_night") {
		t.Fatalf("meter buttons = %v", over.inlineData())
	}
	tb.press(t, over.messageID, cbMtr+"pick:electricity_day")
	prompt := tb.expectLast(t, "✏️ ⚡ Electricity, day · March")
	if strings.Contains(prompt.text, "12,000") {
		t.Errorf("the day zone compared with the old meter: %q", prompt.text)
	}
	tb.text(t, "150.5")
	tb.press(t, tb.api.last().messageID, cbMtr+"pick:electricity_night")
	tb.text(t, "75")
	rs, err := tb.deps.Meters.Readings(ctx, uid, period(time.March))
	if err != nil {
		t.Fatal(err)
	}
	got := map[domain.MeterType]float64{}
	for _, r := range rs {
		got[r.Meter] = r.Value
	}
	if got[domain.MeterElectricityDay] != 150.5 || got[domain.MeterElectricityNight] != 75 || len(got) != 2 {
		t.Errorf("readings of March = %v", got)
	}
	for _, want := range []string{"⚡ Electricity, day: 150.5\u00a0kWh", "⚡ Electricity, night: 75\u00a0kWh"} {
		if !strings.Contains(tb.api.last().text, want) {
			t.Errorf("after the night reading lacks %q:\n%s", want, tb.api.last().text)
		}
	}

	// Back to one zone: the meter of the list again.
	tb.text(t, "/settings")
	tb.press(t, tb.api.last().messageID, cbSet+"meters")
	tb.press(t, tb.api.last().messageID, cbSet+"meters:zones")
	tb.expectLast(t, "🧮 Meters of your home: ⚡ Electricity, 🔥 Gas")
}

// The case that made the check: the photo of a gas meter showing
// 01234,567 read as 1234567. The card doubts it and offers the reading with
// its decimal point back.
func TestPhotoMeterDoubted(t *testing.T) {
	tb := newTestBot(t)
	onboardWithoutInverter(t, tb)
	ctx := context.Background()
	for m, v := range map[time.Month]float64{time.January: 1000, time.February: 1150.5} {
		if _, err := tb.deps.Meters.Record(ctx, tb.user(t).ID, period(m), domain.MeterGas, v, "", ""); err != nil {
			t.Fatal(err)
		}
	}
	setupOCR(t, tb, meterExt(1234567, domain.MeterGas), nil)
	progress := tb.sendPhoto(t, "file-g", "")
	p := tb.lastPhoto(t)
	tb.readPhotos()
	card := tb.cardOf(t, progress)
	if !strings.Contains(card.text, "far more than this meter uses (up to 2,000 m³). The decimal point may be lost: 1,234.567 m³?") {
		t.Errorf("card =\n%s", card.text)
	}
	suggest := photoData("okv", p.ID, "1234.567")
	if got := tb.buttonText(t, card, suggest); got != "✏️ It is 1,234.567 m³" || !card.hasButton(photoData("ok", p.ID)) {
		t.Errorf("suggest button = %q, %v", got, card.inlineData())
	}
	tb.press(t, card.messageID, suggest)
	rs := tb.readings(t)
	if last := rs[len(rs)-1]; last.Value != 1234.567 || last.Period != period(time.March) || last.PhotoFileID != "file-g" {
		t.Errorf("recorded = %+v", last)
	}
}
