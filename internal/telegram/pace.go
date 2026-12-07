package telegram

import (
	"context"
	"sync"
	"time"
)

// Telegram lets a bot send about one message a second to a chat (a few at
// once are let through) and about 30 a second in all; past that it answers
// 429 and the message is lost unless sent again. Notifications come in
// bursts (ten inverters losing the grid at once, a batch of schedules), so
// they are paced to those figures instead of being refused.
const (
	paceChat  = time.Second
	paceBurst = 3
	paceAll   = time.Second / 30
	// paceTimeout bounds the wait of one notification for its turn.
	paceTimeout = 2 * time.Minute
	// pacePrune drops the chats idle for this long.
	pacePrune = time.Minute
)

// pacer hands out the times at which messages may go: per chat, a message
// every paceChat after a burst of paceBurst; in all, at most a second's
// worth (one per paceAll) in any second.
type pacer struct {
	mu   sync.Mutex
	chat map[int64]time.Time // the theoretical arrival time of the next message
	sent []time.Time         // the times handed out, sorted, the last second and on
	now  func() time.Time
}

func newPacer() *pacer {
	return &pacer{chat: map[int64]time.Time{}, now: time.Now}
}

// reserve returns how long to wait before a message to chatID may go and
// counts it as sent then.
func (p *pacer) reserve(chatID int64) time.Duration {
	p.mu.Lock()
	defer p.mu.Unlock()
	now := p.now()
	tat := p.chat[chatID]
	if tat.Before(now) {
		tat = now
	}
	at := tat.Add(-(paceBurst - 1) * paceChat)
	if at.Before(now) {
		at = now
	}
	at = p.slot(now, at)
	p.chat[chatID] = later(tat, at).Add(paceChat)
	if len(p.chat) > 256 {
		for id, t := range p.chat {
			if now.Sub(t) > pacePrune {
				delete(p.chat, id)
			}
		}
	}
	return at.Sub(now)
}

// busy reports whether a message to chatID would have to wait its turn now.
func (p *pacer) busy(chatID int64) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.chat[chatID].Add(-(paceBurst - 1) * paceChat).After(p.now())
}

// slot returns the first time from at on that leaves every second
// holding it within the overall limit, and keeps it.
func (p *pacer) slot(now, at time.Time) time.Time {
	keep := p.sent[:0]
	for _, t := range p.sent {
		if now.Sub(t) < time.Second {
			keep = append(keep, t)
		}
	}
	p.sent = keep
	for !p.fits(at) {
		at = at.Add(paceAll)
	}
	i := len(p.sent)
	for i > 0 && p.sent[i-1].After(at) {
		i--
	}
	p.sent = append(p.sent, time.Time{})
	copy(p.sent[i+1:], p.sent[i:])
	p.sent[i] = at
	return at
}

// fits reports whether a message at x keeps every second that holds it
// (the windows ending at x and at the times handed out within a second
// after it) below the limit.
func (p *pacer) fits(x time.Time) bool {
	limit := int(time.Second / paceAll)
	if p.count(x) >= limit {
		return false
	}
	for _, s := range p.sent {
		if s.After(x) && s.Sub(x) < time.Second && p.count(s) >= limit {
			return false
		}
	}
	return true
}

// count is how many times handed out fall in the second up to t.
func (p *pacer) count(t time.Time) int {
	n := 0
	for _, s := range p.sent {
		if t.Sub(s) < time.Second && !s.After(t) {
			n++
		}
	}
	return n
}

func later(a, b time.Time) time.Time {
	if a.After(b) {
		return a
	}
	return b
}

// wait blocks until a message to chatID may go (false: ctx ended first).
func (p *pacer) wait(ctx context.Context, chatID int64) bool {
	d := p.reserve(chatID)
	if d <= 0 {
		return ctx.Err() == nil
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}
