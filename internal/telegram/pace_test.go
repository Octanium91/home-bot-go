package telegram

import (
	"context"
	"testing"
	"time"

	"github.com/go-telegram/bot"
)

// TestPacer: a burst of three to a chat goes at once, the rest a second
// apart; another chat is not held up by it beyond the overall pace.
func TestPacer(t *testing.T) {
	now := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	p := newPacer()
	p.now = func() time.Time { return now }
	var waits []time.Duration
	for range 5 {
		waits = append(waits, p.reserve(1))
	}
	want := []time.Duration{0, 0, 0, time.Second, 2 * time.Second}
	for i := range want {
		if d := waits[i] - want[i]; d < -paceAll || d > paceAll {
			t.Errorf("message %d waits %v, want about %v (all %v)", i, waits[i], want[i], waits)
		}
	}
	if d := p.reserve(2); d > 5*paceAll {
		t.Errorf("another chat waits %v", d)
	}

	// Quiet for a while: the burst is back.
	now = now.Add(10 * time.Second)
	for i := range 3 {
		if d := p.reserve(1); d > 3*paceAll {
			t.Errorf("after a pause, message %d waits %v", i, d)
		}
	}

	// In all: 60 chats at once, 30 go now and 30 a second later.
	now = now.Add(10 * time.Second)
	var last time.Duration
	for c := int64(100); c < 160; c++ {
		last = p.reserve(c)
	}
	if last < time.Second || last > 1100*time.Millisecond {
		t.Errorf("the 60th chat waits %v", last)
	}
}

// TestPacerBusy: a chat is busy once its burst is used up, and free again
// when its turn has come.
func TestPacerBusy(t *testing.T) {
	now := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	p := newPacer()
	p.now = func() time.Time { return now }
	for i := range paceBurst {
		if p.busy(1) {
			t.Fatalf("busy after %d messages", i)
		}
		p.reserve(1)
	}
	if !p.busy(1) || p.busy(2) {
		t.Fatalf("after the burst: chat 1 busy %v, chat 2 busy %v", p.busy(1), p.busy(2))
	}
	now = now.Add(paceChat)
	if p.busy(1) {
		t.Error("still busy a second later")
	}
}

// TestSendWaitsOutTooManyRequests: a notification Telegram answers with 429
// is sent again after the wait it asks for, not lost.
func TestSendWaitsOutTooManyRequests(t *testing.T) {
	lb := newLinkBot(t)
	lb.api.failNext(&bot.TooManyRequestsError{Message: "too many requests", RetryAfter: 1})
	start := time.Now()
	if err := lb.Send(context.Background(), 42, "⚡ grid lost", nil); err != nil {
		t.Fatalf("Send: %v", err)
	}
	if time.Since(start) < time.Second || lb.api.last().text != "⚡ grid lost" {
		t.Errorf("after %v, last %q", time.Since(start), lb.api.last().text)
	}
}

// TestReplyWaitsOutTooManyRequests: a reply or an edit Telegram answers
// with 429 is made again after the wait, and a refused edit is not sent as
// a new message.
func TestReplyWaitsOutTooManyRequests(t *testing.T) {
	lb := newLinkBot(t)
	tooMany := &bot.TooManyRequestsError{Message: "too many requests", RetryAfter: 1}
	lb.api.failNext(tooMany)
	start := time.Now()
	if err := lb.sendText(context.Background(), 42, "📡 Devices", nil); err != nil {
		t.Fatalf("sendText: %v", err)
	}
	if time.Since(start) < time.Second || lb.api.last().text != "📡 Devices" {
		t.Errorf("after %v, last %q", time.Since(start), lb.api.last().text)
	}

	lb.api.mu.Lock()
	lb.api.nextEditErrs = []error{tooMany}
	lb.api.mu.Unlock()
	if id, err := lb.editText(context.Background(), 42, 7, "✅ Turn on: done", nil); err != nil || id != 7 {
		t.Fatalf("editText: %d %v", id, err)
	}
	if m := lb.api.last(); !m.edit || m.text != "✅ Turn on: done" {
		t.Errorf("last %+v", m)
	}

	lb.api.mu.Lock()
	lb.api.nextEditErrs = []error{tooMany, tooMany, tooMany}
	sent := len(lb.api.msgs)
	lb.api.mu.Unlock()
	if _, err := lb.editText(context.Background(), 42, 7, "✅ again", nil); err == nil {
		t.Fatal("an edit refused three times reported done")
	}
	lb.api.mu.Lock()
	defer lb.api.mu.Unlock()
	if len(lb.api.msgs) != sent {
		t.Errorf("a refused edit was sent as a new message: %+v", lb.api.msgs[sent:])
	}
}

// TestRepliesShareThePace: replies and edits to a chat wait their turn like
// notifications do, and a notification's own message is not paced twice.
func TestRepliesShareThePace(t *testing.T) {
	lb := newLinkBot(t)
	lb.pace = newPacer()
	start := time.Now()
	for range paceBurst {
		if err := lb.sendText(context.Background(), 42, "📡 Devices", nil); err != nil {
			t.Fatal(err)
		}
	}
	if d := time.Since(start); d > 500*time.Millisecond {
		t.Fatalf("the burst waited %v", d)
	}
	if _, err := lb.editText(context.Background(), 42, 7, "✅ done", nil); err != nil {
		t.Fatal(err)
	}
	if d := time.Since(start); d < 900*time.Millisecond {
		t.Fatalf("the reply past the burst went after %v", d)
	}
	start = time.Now()
	if err := lb.Send(context.Background(), 43, "⚡ grid lost", nil); err != nil {
		t.Fatal(err)
	}
	if d := time.Since(start); d > 500*time.Millisecond {
		t.Fatalf("a notification waited %v for its own turn", d)
	}
}
