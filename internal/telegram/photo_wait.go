package telegram

import (
	"context"
	"maps"
	"time"

	"github.com/go-telegram/bot"

	"github.com/Octanium91/home-bot-go/internal/domain"
)

// photo_wait.go keeps the person who waits for a photo informed: the
// progress message says how many photos are ahead of it in the queue (kept
// up to date as the queue moves) and that the photo is read again when the
// first reader could not; a card left without its check is brought back once
// a day for a few days.

const (
	// nudgeAfter is how long a card waits for its check, untouched, before
	// it is brought back; nudgeWithin how long it may have been untouched to
	// be brought back at all (an older one was given up). A card comes back
	// once a day at most, in the daytime of its home (from its reminder hour
	// to the night), maxNudges times.
	nudgeAfter  = 3 * time.Hour
	nudgeWithin = 7 * 24 * time.Hour
	maxNudges   = 3
	// nudgeEvery is how often the idle worker looks for such cards;
	// nudgeBatch caps the cards brought back in one go.
	nudgeEvery = 10 * time.Minute
	nudgeBatch = 20
)

// waitingNote is a progress message that shows a photo in the queue: the
// home of the photo and the text the message shows.
type waitingNote struct {
	userID int64
	text   string
}

// queueAhead counts the photos to be read before p (every queued one while
// p is not stored yet), the photos of its own album apart; 0 when it cannot
// tell.
func (b *Bot) queueAhead(ctx context.Context, p *domain.Photo) int {
	n, err := b.deps.Photos.Ahead(ctx, p.UserID, p.GroupID, p.ID)
	if err != nil {
		b.log.Debug("telegram: count the photos ahead", "photo", p.ID, "err", err)
		return 0
	}
	return n
}

// waitingText is the progress message of p with ahead photos before it in
// the queue; album is the number of photos of its album (0 for a photo of
// its own).
func (b *Bot) waitingText(lang domain.Language, s *domain.HomeSettings, p *domain.Photo, ahead, album int) string {
	if ahead > 0 && len(b.photoReaders(s, p.Readers)) > 0 {
		if album > 1 {
			return b.n(lang, "finance.album_queued", album, map[string]any{"Ahead": ahead})
		}
		return b.t(lang, "finance.photo_queued", map[string]any{"Ahead": ahead})
	}
	switch {
	case album > 1 && p.Purpose == domain.PhotoDocument:
		return b.n(lang, "finance.pdf_album_reading", album)
	case album > 1:
		return b.albumProgress(lang, s, album)
	}
	return b.photoProgress(lang, s, p)
}

// noteWaiting remembers that the progress message of p shows text, to be
// kept up to date while the photo waits in the queue (queued); a message
// that does not show the queue is forgotten.
func (b *Bot) noteWaiting(p *domain.Photo, text string, queued bool) {
	b.waitingMu.Lock()
	defer b.waitingMu.Unlock()
	if !queued {
		delete(b.waiting, p.ID)
		return
	}
	if b.waiting == nil {
		b.waiting = make(map[int64]waitingNote)
	}
	b.waiting[p.ID] = waitingNote{userID: p.UserID, text: text}
}

// refreshWaiting brings the progress messages that show a photo in the
// queue up to date: how many photos are ahead now, or that it is being read.
// A photo read, deleted or gone is forgotten. The worker calls it whenever it
// takes the next photo.
func (b *Bot) refreshWaiting(ctx context.Context) {
	b.waitingMu.Lock()
	notes := maps.Clone(b.waiting)
	b.waitingMu.Unlock()
	for id, note := range notes {
		p, err := b.deps.Photos.Get(ctx, note.userID, id)
		if err != nil || p.ReplyID == 0 || (p.Status != domain.PhotoQueued && p.Status != domain.PhotoReading) {
			b.noteWaiting(&domain.Photo{ID: id}, "", false)
			continue
		}
		_, settings, lang, err := b.photoOwner(ctx, p)
		if err != nil {
			continue
		}
		ahead := 0
		if p.Status == domain.PhotoQueued {
			ahead = b.queueAhead(ctx, p)
		}
		text := b.waitingText(lang, settings, p, ahead, b.albumWaiting(ctx, p))
		if text != note.text {
			if err := b.editOnly(ctx, p.ChatID, p.ReplyID, text, nil); err != nil {
				b.log.Debug("telegram: update the place of a photo in the queue", "photo", id, "err", err)
			}
		}
		b.noteWaiting(p, text, ahead > 0)
	}
}

// albumWaiting is the number of photos of the album of p still to be read
// (0 for a photo of its own).
func (b *Bot) albumWaiting(ctx context.Context, p *domain.Photo) int {
	if p.GroupID == "" {
		return 0
	}
	album, err := b.deps.Photos.Album(ctx, p.UserID, p.GroupID)
	if err != nil {
		return 0
	}
	n := 0
	for _, q := range album {
		if q.Status == domain.PhotoQueued || q.Status == domain.PhotoReading {
			n++
		}
	}
	return n
}

// fallbackProgress is what tells the person, when the first reader of the
// photo with the progress message of p could not read it, that another one
// tries; nil when there is no progress message.
func (b *Bot) fallbackProgress(ctx context.Context, lang domain.Language, p *domain.Photo) func(string) {
	if p == nil || p.ReplyID == 0 {
		return nil
	}
	return func(string) {
		if err := b.editOnly(ctx, p.ChatID, p.ReplyID, b.t(lang, "finance.photo_fallback"), nil); err != nil {
			b.log.Debug("telegram: tell that a photo is read again", "photo", p.ID, "err", err)
		}
	}
}

// nudgeCards brings back the cards that wait for their check: untouched for
// nudgeAfter (but not for longer than nudgeWithin), once a day at most, in
// the daytime of the home, maxNudges times. The card comes again as a new
// message, which notifies, and the old one goes.
func (b *Bot) nudgeCards(ctx context.Context) {
	if b.link.offline() {
		return
	}
	now := b.now()
	ps, err := b.deps.Photos.Waiting(ctx, now.Add(-nudgeWithin), now.Add(-nudgeAfter), maxNudges, nudgeBatch)
	if err != nil {
		if ctx.Err() == nil {
			b.log.Warn("telegram: load the photos waiting for a check", "err", err)
		}
		return
	}
	for _, p := range ps {
		if ctx.Err() != nil {
			return
		}
		b.nudgeCard(ctx, p, now)
	}
}

// nudgeCard brings the card of p back when it is time to, under the lock of
// its home (a button pressed meanwhile wins).
func (b *Bot) nudgeCard(ctx context.Context, p *domain.Photo, now time.Time) {
	unlock := b.lockUser(p.UserID)
	defer unlock()
	p, err := b.deps.Photos.Get(ctx, p.UserID, p.ID)
	if err != nil || p.ReplyID == 0 || p.CardPending || (p.Status != domain.PhotoReview && p.Status != domain.PhotoManual) {
		return
	}
	user, settings, lang, err := b.photoOwner(ctx, p)
	if err != nil {
		return
	}
	loc := user.Location()
	local := now.In(loc)
	if !nudgeHour(local, settings.NotifyHour) || (!p.NudgedAt.IsZero() && sameDay(p.NudgedAt.In(loc), local)) {
		return
	}
	if b.typingValueOf(ctx, p) {
		return
	}
	created := p.CreatedAt.In(loc)
	since := created.Format("15:04")
	if !sameDay(created, local) {
		since = b.shortDate(lang, created)
	}
	text, kb := b.photoCard(ctx, lang, user, settings, p)
	text = b.t(lang, "finance.photo_nudge", map[string]any{"Since": since}) + "\n\n" + text
	msg, err := b.sendReply(ctx, p.ChatID, p.MessageID, text, kb)
	if err != nil {
		b.log.Warn("telegram: bring back a photo card", "photo", p.ID, "err", err)
		return
	}
	old := p.ReplyID
	b.setPhotoCard(ctx, p, msg.ID)
	if err := b.deps.Photos.Nudged(ctx, p.ID, now); err != nil {
		b.log.Warn("telegram: record the nudge of a photo", "photo", p.ID, "err", err)
	}
	b.log.Info("telegram: a photo card brought back", "photo", p.ID, "nudge", p.Nudges+1)
	// The old card goes (a message older than two days cannot be deleted:
	// it points at the new one instead).
	if _, err := b.api.DeleteMessage(ctx, &bot.DeleteMessageParams{ChatID: p.ChatID, MessageID: old}); err != nil {
		if err := b.editOnly(ctx, p.ChatID, old, b.t(lang, "finance.photo_moved"), nil); err != nil {
			b.log.Debug("telegram: retire an old photo card", "photo", p.ID, "err", err)
		}
	}
}

// typingValueOf reports whether the sender of p is typing its value just now
// (the value prompt of the photo is open): the card is not brought back
// under their hands.
func (b *Bot) typingValueOf(ctx context.Context, p *domain.Photo) bool {
	sender := p.SentBy
	if sender == 0 {
		sender = p.UserID
	}
	sess, err := b.fsm.Current(ctx, sender)
	return err == nil && sess != nil && sess.State == stPhotoValue && sess.Int64(keyPhoto) == p.ID
}

// nudgeHour reports whether a card may be brought back at local time t of a
// home whose reminders come at hour: from that hour on, not at night (unless
// the reminders themselves come at night).
func nudgeHour(t time.Time, hour int) bool {
	if t.Hour() < hour {
		return false
	}
	return hour >= domain.QuietNightFrom || !domain.Night(t)
}

// sameDay reports whether a and b fall on the same calendar day (in their
// own locations, which the caller makes the same).
func sameDay(a, b time.Time) bool {
	return a.Year() == b.Year() && a.YearDay() == b.YearDay()
}
