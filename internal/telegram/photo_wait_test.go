package telegram

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Octanium91/home-bot-go/internal/domain"
	"github.com/Octanium91/home-bot-go/internal/ocr"
)

// textsOf lists the texts message msg showed, oldest first.
func (tb *testBot) textsOf(msg sentMessage) []string {
	var out []string
	for _, m := range tb.api.all() {
		if m.messageID == msg.messageID {
			out = append(out, m.text)
		}
	}
	return out
}

const (
	readingText = "📷 Got the photo, reading the numbers… Usually within a minute. You can send the next photos right away."
	queuedText  = "⏳ The photo is in the queue, %d ahead of it. The card comes by itself; you can send the next photos right away."
)

// TestPhotoQueue: a photo sent while others wait says how many are ahead of
// it, and its progress message follows the queue until the photo is read.
func TestPhotoQueue(t *testing.T) {
	tb := newTestBot(t)
	onboardWithoutInverter(t, tb)
	setupOCR(t, tb, meterExt(100, domain.MeterElectricity), nil)
	ctx := context.Background()

	first := tb.sendPhoto(t, "file-q1", "")
	second := tb.sendPhoto(t, "file-q2", "")
	third := tb.sendPhoto(t, "file-q3", "")
	if first.text != readingText || second.text != fmt.Sprintf(queuedText, 1) || third.text != fmt.Sprintf(queuedText, 2) {
		t.Fatalf("progress = %q / %q / %q", first.text, second.text, third.text)
	}
	// One photo at a time: the next taken says it is read, the rest move up.
	for range 3 {
		tb.nextPhoto(ctx)
	}
	if got := tb.textsOf(second); len(got) != 3 || got[1] != readingText || !strings.HasPrefix(got[2], "⚡ Electricity · March") {
		t.Errorf("second photo showed %q", got)
	}
	if got := tb.textsOf(third); len(got) != 4 || got[1] != fmt.Sprintf(queuedText, 1) || got[2] != readingText || !strings.HasPrefix(got[3], "⚡ Electricity") {
		t.Errorf("third photo showed %q", got)
	}
	tb.waitingMu.Lock()
	left := len(tb.waiting)
	tb.waitingMu.Unlock()
	if left != 0 {
		t.Errorf("%d progress messages still followed", left)
	}

	// An album behind a photo counts its photos and the queue.
	tb.sendPhoto(t, "file-q4", "")
	tb.album(t, "album-q", "file-a1", "file-a2")
	holder := tb.storedPhoto(t, tb.lastPhoto(t).ID-1) // the first of the album carries the progress
	if got := tb.textsOf(sentMessage{messageID: holder.ReplyID}); got[len(got)-1] != "⏳ Got 2 photos, 1 ahead of them in the queue." {
		t.Errorf("album progress = %q", got)
	}
}

// TestPhotoFallbackProgress: when the first reader cannot read the photo,
// the progress message says it is read again.
func TestPhotoFallbackProgress(t *testing.T) {
	tb := newTestBot(t)
	onboardWithoutInverter(t, tb)
	readers := setupReaders(t, tb, nil, fmt.Errorf("dial: %w", ocr.ErrUnavailable), true)
	readers.gemini.set(meterExt(77.5, domain.MeterHotWater), nil)

	progress := tb.sendPhoto(t, "file-f1", "")
	tb.readPhotos()
	got := tb.textsOf(progress)
	if len(got) != 3 || got[1] != "🔁 The first try did not read it, reading again…" || !strings.HasPrefix(got[2], "♨️ Hot water · March") {
		t.Errorf("progress showed %q", got)
	}
	// With the home server reading it, nothing of the kind.
	readers.ollama.set(meterExt(5, domain.MeterGas), nil)
	progress = tb.sendPhoto(t, "file-f2", "")
	tb.readPhotos()
	if got := tb.textsOf(progress); len(got) != 2 {
		t.Errorf("a first-try read showed %q", got)
	}
}

// TestPhotoCardNudged: a card left without its check comes back as a new
// message in the daytime, once a day, three times at most; the old one goes.
func TestPhotoCardNudged(t *testing.T) {
	tb := newTestBot(t)
	onboardWithoutInverter(t, tb)
	setupOCR(t, tb, meterExt(4321, domain.MeterGas), nil)
	ctx := context.Background()

	card := tb.photoAndRead(t, "file-n", "") // 14:00 in Kyiv
	p := tb.lastPhoto(t)
	n := len(tb.api.all())
	tb.later(2 * time.Hour)
	tb.nudgeCards(ctx)
	if len(tb.api.all()) != n {
		t.Fatal("a card two hours old is brought back")
	}

	tb.later(time.Hour + time.Minute) // 17:01
	tb.nudgeCards(ctx)
	nudge := tb.api.last()
	if nudge.edit || nudge.replyTo != p.MessageID ||
		!strings.HasPrefix(nudge.text, "⏰ This photo has waited for your check since 14:00. Nothing is recorded until you confirm it.\n\n🔥 Gas · March") {
		t.Fatalf("nudge = %+v", nudge)
	}
	if !nudge.hasButton(photoData("ok", p.ID)) || !slices.Contains(tb.api.deleted, card.messageID) {
		t.Errorf("nudge buttons %v, deleted %v", nudge.inlineData(), tb.api.deleted)
	}
	if got := tb.storedPhoto(t, p.ID); got.ReplyID != nudge.messageID || got.Nudges != 1 {
		t.Errorf("photo after the nudge = reply %d, nudges %d", got.ReplyID, got.Nudges)
	}
	// Once a day.
	n = len(tb.api.all())
	tb.later(time.Hour)
	tb.nudgeCards(ctx)
	if len(tb.api.all()) != n {
		t.Fatal("brought back twice a day")
	}
	// Not at night (23:01), the next morning from the reminder hour on.
	tb.later(5 * time.Hour)
	tb.nudgeCards(ctx)
	tb.later(9 * time.Hour) // 08:01
	tb.nudgeCards(ctx)
	if len(tb.api.all()) != n {
		t.Fatal("brought back at night or before the reminder hour")
	}
	tb.later(time.Hour) // 09:01
	tb.nudgeCards(ctx)
	if got := tb.api.last(); !strings.HasPrefix(got.text, "⏰ This photo has waited for your check since Mar 10.") {
		t.Errorf("second nudge = %q", got.text)
	}
	tb.later(24 * time.Hour)
	tb.nudgeCards(ctx)
	n = len(tb.api.all())
	tb.later(24 * time.Hour)
	tb.nudgeCards(ctx)
	if got := tb.storedPhoto(t, p.ID); got.Nudges != maxNudges || len(tb.api.all()) != n {
		t.Errorf("nudges = %d, more after the last: %v", got.Nudges, len(tb.api.all()) != n)
	}

	// The card brought back works; a confirmed one is not brought back.
	last := tb.api.last()
	tb.press(t, last.messageID, photoData("ok", p.ID))
	if got := tb.storedPhoto(t, p.ID); got.Status != domain.PhotoDone {
		t.Fatalf("status after confirming = %s", got.Status)
	}
	card = tb.photoAndRead(t, "file-n2", "")
	q := tb.lastPhoto(t)
	tb.press(t, card.messageID, photoData("ok", q.ID))
	tb.later(5 * time.Hour)
	n = len(tb.api.all())
	tb.nudgeCards(ctx)
	if len(tb.api.all()) != n {
		t.Error("a confirmed card is brought back")
	}
}
