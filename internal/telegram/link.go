package telegram

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/go-telegram/bot"

	"github.com/Octanium91/home-bot-go/internal/domain"
	"github.com/Octanium91/home-bot-go/internal/inverter/monitor"
	"github.com/Octanium91/home-bot-go/internal/journal"
)

// Delivery while Telegram is unreachable.
//
// The monitor and the scheduler deliver through Bot.Send. When Telegram
// cannot be reached the notification is kept in the outbox table instead, so
// it survives restarts and power cuts, and once the failures persist the
// period is recorded as an "offline" outage. A heartbeat in the database
// reveals the periods the bot did not run at all: a "down" outage, found at
// the next start together with the last inverter readings before the gap.
//
// As soon as Telegram answers again every user gets one digest: the bot is
// back, the outages, and the kept notifications with their times. Kept
// notifications with action buttons (reminders) follow one by one so their
// buttons still work; the inverter Status button is dropped, the digest
// tells what happened and /status shows the present.

const (
	// probeInterval is how often Telegram is probed (getMe).
	probeInterval = 30 * time.Second
	// probeTimeout bounds one probe.
	probeTimeout = 10 * time.Second
	// offlineAfter consecutive failed requests (probes or sends) open an
	// offline outage, so one dropped request is not reported as an outage.
	offlineAfter = 2
	// heartbeatInterval is how often the heartbeat is stored.
	heartbeatInterval = time.Minute
	// downtimeGap is the heartbeat age beyond which a start ends a downtime;
	// a restart for a deploy stays well below it.
	downtimeGap = 2 * time.Minute
	// storeTimeout bounds one database write of the delivery bookkeeping.
	storeTimeout = 10 * time.Second
	// minToldOutage is the shortest outage worth telling the people about;
	// a shorter one is journaled only (the digest and the home status leave
	// it out).
	minToldOutage = time.Minute
	// maxRetryAfter is the longest wait a flush grants Telegram when it asks
	// to slow down (429); a longer one ends the flush until the next probe.
	maxRetryAfter = 30 * time.Second
)

// link is the connection state shared by Send and the watcher.
type link struct {
	mu sync.Mutex
	// failures counts consecutive requests that did not reach Telegram;
	// failedSince is the time of the first of them.
	failures    int
	failedSince time.Time
	// offlineID is the open offline outage, 0 while Telegram is reachable;
	// offlineSince is its start.
	offlineID    int64
	offlineSince time.Time
	// queued is set while the outbox may hold notifications: new ones then
	// queue behind them to keep the order. gen counts kept notifications so
	// a flush does not clear queued for one kept while it ran.
	queued bool
	gen    int64
	// reportDue is set while outages may wait to be reported.
	reportDue bool
	// flushing serialises flushes; the fields below belong to the flush.
	// told keeps, until the outages are marked reported, the chats that got
	// the digest of each, so that a flush cut short does not tell them
	// twice; dropFailed is set when a delivered notification could not be
	// removed from the outbox; stalls counts the flushes in a row a send cut
	// short.
	flushing   sync.Mutex
	told       map[int64]map[int64]bool
	dropFailed bool
	stalls     int
}

// holding reports whether a notification has to wait in the outbox.
func (l *link) holding() bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.offlineID != 0 || l.queued
}

// offline reports whether an offline outage is open.
func (l *link) offline() bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.offlineID != 0
}

// delivery reports whether notifications go through the outbox; without the
// repositories (tests, minimal wiring) they are sent directly.
func (b *Bot) delivery() bool {
	r := b.deps.Repos
	return r != nil && r.Outbox != nil && r.Outages != nil
}

// isNetworkError reports whether err means Telegram could not be reached at
// all (DNS, connect, TLS, timeout) rather than an answer of the Bot API.
func isNetworkError(err error) bool {
	var ne net.Error
	return errors.As(err, &ne)
}

// storeCtx returns a context for the delivery bookkeeping that outlives the
// caller's (a handler giving up must not lose a notification) but is bounded.
func storeCtx(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), storeTimeout)
}

// keep stores a notification in the outbox for delivery with the digest.
func (b *Bot) keep(ctx context.Context, chatID int64, text string, buttons [][]domain.InlineButton) error {
	sctx, cancel := storeCtx(ctx)
	defer cancel()
	m := &domain.OutboxMessage{ChatID: chatID, Text: text, Buttons: buttons, CreatedAt: b.now()}
	if err := b.deps.Repos.Outbox.Add(sctx, m); err != nil {
		return fmt.Errorf("telegram: keep notification for later: %w", err)
	}
	b.link.mu.Lock()
	b.link.queued = true
	b.link.gen++
	b.link.mu.Unlock()
	b.log.Info("telegram: notification kept until Telegram is reachable", "chat", chatID, "outbox_id", m.ID)
	return nil
}

// linkFailed counts a request that did not reach Telegram; offlineAfter of
// them in a row open an offline outage dated from the first.
func (b *Bot) linkFailed(ctx context.Context, err error) {
	since, opened := b.openOffline(ctx, err)
	if !opened {
		return
	}
	b.log.Warn("telegram: Telegram unreachable, notifications are kept until it answers", "since", since, "err", err)
	journal.Record(ctx, b.deps.Repos.Journal, domain.JournalEntry{
		Category: domain.JournalConnectivity, Type: domain.EntryTelegramOffline, OccurredAt: since,
		Details: map[string]any{"error": err.Error()},
	})
}

// openOffline is the locked part of linkFailed: it counts the failure and
// opens the outage once offlineAfter failures came in a row. It reports the
// outage start and whether this call opened it.
func (b *Bot) openOffline(ctx context.Context, err error) (time.Time, bool) {
	l := b.link
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.failures == 0 {
		l.failedSince = b.now()
	}
	l.failures++
	if l.offlineID != 0 || l.failures < offlineAfter {
		return time.Time{}, false
	}
	sctx, cancel := storeCtx(ctx)
	defer cancel()
	o := &domain.Outage{Kind: domain.OutageOffline, StartedAt: l.failedSince}
	if cerr := b.deps.Repos.Outages.Create(sctx, o); cerr != nil {
		b.log.Error("telegram: record offline outage", "err", cerr, "cause", err)
		return time.Time{}, false
	}
	l.offlineID, l.offlineSince = o.ID, l.failedSince
	return l.failedSince, true
}

// linkUp records that Telegram answered: an open offline outage ends now and
// whatever waits is delivered.
func (b *Bot) linkUp(ctx context.Context) {
	l := b.link
	l.mu.Lock()
	l.failures = 0
	id, since := l.offlineID, l.offlineSince
	l.mu.Unlock()
	if id != 0 {
		now := b.now()
		if err := b.deps.Repos.Outages.End(ctx, id, now); err != nil {
			// Stay offline: the next probe tries again.
			b.log.Error("telegram: end offline outage", "err", err)
			return
		}
		l.mu.Lock()
		l.offlineID = 0
		l.reportDue = true
		l.mu.Unlock()
		b.log.Info("telegram: Telegram reachable again")
		// Photos and cards that waited for Telegram go now.
		b.wakePhotos()
		journal.Record(ctx, b.deps.Repos.Journal, domain.JournalEntry{
			Category: domain.JournalConnectivity, Type: domain.EntryTelegramOnline, OccurredAt: now,
			Details: map[string]any{"since": since.UTC().Format(time.RFC3339), "minutes": int(now.Sub(since) / time.Minute)},
		})
	}
	l.mu.Lock()
	pending := l.queued || l.reportDue
	l.mu.Unlock()
	if pending {
		b.flush(ctx)
	}
}

// checkLink probes Telegram once. An error answer of the Bot API still
// proves that Telegram is reachable.
func (b *Bot) checkLink(ctx context.Context) {
	pctx, cancel := context.WithTimeout(ctx, probeTimeout)
	_, err := b.api.GetMe(pctx)
	cancel()
	if ctx.Err() != nil {
		return
	}
	if err != nil && isNetworkError(err) {
		b.linkFailed(ctx, err)
		return
	}
	if errors.Is(err, bot.ErrorUnauthorized) {
		b.refuseToken()
		return
	}
	if err != nil {
		b.log.Warn("telegram: getMe failed", "err", err)
	}
	b.linkUp(ctx)
}

// beat stores the heartbeat.
func (b *Bot) beat(ctx context.Context) {
	if err := b.deps.Repos.Outages.Heartbeat(ctx, b.now()); err != nil && ctx.Err() == nil {
		b.log.Warn("telegram: store heartbeat", "err", err)
	}
}

// watchLink probes Telegram every probeInterval and stores the heartbeat
// every heartbeatInterval until ctx ends; the last heartbeat is written on
// the way out so a quick restart is not taken for a downtime.
func (b *Bot) watchLink(ctx context.Context) {
	probe := time.NewTicker(probeInterval)
	defer probe.Stop()
	heartbeat := time.NewTicker(heartbeatInterval)
	defer heartbeat.Stop()
	b.checkLink(ctx)
	for {
		select {
		case <-ctx.Done():
			sctx, cancel := storeCtx(ctx)
			b.beat(sctx)
			cancel()
			return
		case <-heartbeat.C:
			b.beat(ctx)
		case <-probe.C:
			b.checkLink(ctx)
		}
	}
}

// RecordStartup must run once before the background workers start. A
// heartbeat older than downtimeGap means the bot did not run in between
// (server off, container stopped): that period is stored as a "down" outage
// with the last inverter readings before it, which is why this has to run
// before the monitor takes its first sample. A heartbeat in the future (a
// clock that ran ahead) tells no gap. An offline outage left open by the
// previous run ends where the bot stopped when there was a downtime, and
// continues otherwise, notifications waiting, until the first probe
// succeeds. Notifications kept and outages left unreported by an earlier run
// wait for the first successful probe; without them new notifications go
// out at once. Failures are only logged: this bookkeeping must not keep the
// bot from starting.
func (b *Bot) RecordStartup(ctx context.Context) {
	if !b.delivery() {
		return
	}
	repo := b.deps.Repos.Outages
	now := b.now()
	var stopped time.Time
	last, err := repo.LastHeartbeat(ctx)
	switch {
	case errors.Is(err, domain.ErrNotFound):
		// First start with this database.
	case err != nil:
		b.log.Warn("telegram: read heartbeat", "err", err)
	case last.After(now.Add(time.Minute)):
		b.log.Warn("telegram: the last heartbeat lies in the future, a downtime cannot be told", "heartbeat", last, "now", now)
	case now.Sub(last) > downtimeGap:
		stopped = last
		end := now
		o := &domain.Outage{Kind: domain.OutageDown, StartedAt: last, EndedAt: &end, Readings: b.lastReadings(ctx)}
		if err := repo.Create(ctx, o); err != nil {
			b.log.Error("telegram: record downtime", "err", err)
		} else {
			b.log.Info("telegram: downtime recorded", "from", last, "to", now)
		}
		journal.Record(ctx, b.deps.Repos.Journal, domain.JournalEntry{
			Category: domain.JournalConnectivity, Type: domain.EntryBotDown, OccurredAt: last,
			Details: map[string]any{"until": now.UTC().Format(time.RFC3339), "minutes": int(now.Sub(last) / time.Minute)},
		})
	}
	b.beat(ctx)

	l := b.link
	o, err := repo.Open(ctx, domain.OutageOffline)
	switch {
	case err == nil && !stopped.IsZero() && b.endOffline(ctx, o, stopped):
		// The downtime takes over where the offline outage ends.
	case err == nil:
		l.mu.Lock()
		l.offlineID, l.offlineSince = o.ID, o.StartedAt
		l.mu.Unlock()
		b.log.Info("telegram: Telegram was unreachable when the bot stopped", "since", o.StartedAt)
	case !errors.Is(err, domain.ErrNotFound):
		b.log.Warn("telegram: read open offline outage", "err", err)
	}

	kept, kerr := b.deps.Repos.Outbox.List(ctx)
	unreported, uerr := repo.Unreported(ctx)
	l.mu.Lock()
	l.queued = kerr != nil || len(kept) > 0
	l.reportDue = uerr != nil || len(unreported) > 0
	l.mu.Unlock()
}

// endOffline ends an offline outage left open by a run that then stopped at
// stopped, so that it does not overlap the downtime after it. It reports
// whether the end was stored.
func (b *Bot) endOffline(ctx context.Context, o *domain.Outage, stopped time.Time) bool {
	end := stopped
	if end.Before(o.StartedAt) {
		end = o.StartedAt
	}
	if err := b.deps.Repos.Outages.End(ctx, o.ID, end); err != nil {
		b.log.Error("telegram: end the offline outage where the bot stopped", "err", err)
		return false
	}
	journal.Record(ctx, b.deps.Repos.Journal, domain.JournalEntry{
		Category: domain.JournalConnectivity, Type: domain.EntryTelegramOnline, OccurredAt: end,
		Details: map[string]any{"since": o.StartedAt.UTC().Format(time.RFC3339), "minutes": int(end.Sub(o.StartedAt) / time.Minute)},
	})
	return true
}

// lastReadings returns the last stored sample of every enabled inverter.
func (b *Bot) lastReadings(ctx context.Context) []domain.OutageReading {
	repos := b.deps.Repos
	if repos.Inverters == nil || repos.InverterStates == nil {
		return nil
	}
	invs, err := repos.Inverters.ListEnabled(ctx)
	if err != nil {
		b.log.Warn("telegram: list inverters for the downtime record", "err", err)
		return nil
	}
	var out []domain.OutageReading
	for _, inv := range invs {
		st, err := repos.InverterStates.Get(ctx, inv.ID)
		if err != nil || st.Last == nil {
			continue
		}
		at := st.Last.TakenAt
		if st.LastSeenAt != nil {
			at = *st.LastSeenAt
		}
		out = append(out, domain.OutageReading{
			UserID: inv.UserID, Name: inv.Name, At: at,
			GridPresent: st.Last.GridPresent, BatterySOC: st.Last.BatterySOC,
		})
	}
	return out
}

// flush delivers what waits: every onboarded user (and every chat with kept
// notifications) gets one digest with the unreported outages of a minute or
// more (minToldOutage) and the kept informational notifications, then the
// kept notifications with action buttons one by one. A send that has to stop
// the flush (deliverKept) leaves what was not delivered for the next one; a
// chat that got the digest of an outage does not get it again. Shorter
// outages are marked reported without a word.
func (b *Bot) flush(ctx context.Context) {
	l := b.link
	l.flushing.Lock()
	defer l.flushing.Unlock()
	l.mu.Lock()
	gen := l.gen
	l.mu.Unlock()
	l.dropFailed = false

	repos := b.deps.Repos
	outages, err := repos.Outages.Unreported(ctx)
	if err != nil {
		b.log.Warn("telegram: list unreported outages", "err", err)
		return
	}
	kept, err := repos.Outbox.List(ctx)
	if err != nil {
		b.log.Warn("telegram: list kept notifications", "err", err)
		return
	}
	told := make([]*domain.Outage, 0, len(outages))
	for _, o := range outages {
		if b.outageLength(o) >= minToldOutage {
			told = append(told, o)
		}
	}
	if len(told) > 0 || len(kept) > 0 {
		users, err := repos.Users.ListOnboarded(ctx)
		if err != nil {
			b.log.Warn("telegram: list users for the digest", "err", err)
			return
		}
		for _, r := range digestRecipients(users, kept) {
			if !b.flushChat(ctx, r, told, kept) {
				return
			}
		}
		b.log.Info("telegram: digest delivered", "outages", len(told), "notifications", len(kept))
	}
	if len(outages) > 0 {
		ids := make([]int64, 0, len(outages))
		for _, o := range outages {
			ids = append(ids, o.ID)
		}
		if err := repos.Outages.MarkReported(ctx, ids); err != nil {
			b.log.Warn("telegram: mark outages reported", "err", err)
			return
		}
		for _, id := range ids {
			delete(l.told, id)
		}
	}
	l.stalls = 0
	l.mu.Lock()
	if l.gen == gen && !l.dropFailed {
		l.queued = false
	}
	l.reportDue = false
	l.mu.Unlock()
}

// outageLength is how long o lasted (until now while it goes on).
func (b *Bot) outageLength(o *domain.Outage) time.Duration {
	end := b.now()
	if o.EndedAt != nil {
		end = *o.EndedAt
	}
	return end.Sub(o.StartedAt)
}

// recipient is one chat the digest goes to; user is nil for a chat with kept
// notifications whose user is gone (the digest is then in the default
// language and UTC).
type recipient struct {
	chatID int64
	user   *domain.User
}

// digestRecipients lists the onboarded users' chats followed by any other
// chat that has kept notifications.
func digestRecipients(users []*domain.User, kept []*domain.OutboxMessage) []recipient {
	seen := map[int64]bool{}
	var out []recipient
	for _, u := range users {
		if u.ChatID != 0 && !seen[u.ChatID] {
			seen[u.ChatID] = true
			out = append(out, recipient{chatID: u.ChatID, user: u})
		}
	}
	for _, m := range kept {
		if !seen[m.ChatID] {
			seen[m.ChatID] = true
			out = append(out, recipient{chatID: m.ChatID})
		}
	}
	return out
}

// flushChat delivers the digest and the kept notifications of one chat. It
// reports false when the flush has to stop (deliverKept).
func (b *Bot) flushChat(ctx context.Context, r recipient, outages []*domain.Outage, kept []*domain.OutboxMessage) bool {
	var info, action, stale []*domain.OutboxMessage
	for _, m := range kept {
		switch {
		case m.ChatID != r.chatID:
		case r.user == nil:
			// Nobody of a home reads this chat any more (removed, blocked,
			// reset): what was kept for it goes, the money with it.
			stale = append(stale, m)
		case actionable(m) && !r.user.Role.Records():
			// A reminder for somebody who no longer records.
			stale = append(stale, m)
		case actionable(m):
			action = append(action, m)
		default:
			info = append(info, m)
		}
	}
	b.dropKept(ctx, stale)
	if r.user == nil {
		return true
	}
	// The inverters in the digest are those of the recipient's home.
	lang, loc, userID := r.user.Lang(), r.user.Location(), r.user.Home()
	send := func(text string, buttons [][]domain.InlineButton, done []*domain.OutboxMessage) bool {
		if !b.deliverKept(ctx, r.chatID, text, buttons) {
			return false
		}
		b.dropKept(ctx, done)
		return true
	}
	fresh := b.untold(r.chatID, outages)
	if len(fresh) > 0 || len(info) > 0 {
		text := b.digestText(lang, loc, userID, fresh, info)
		var buttons [][]domain.InlineButton
		if len(fresh) > 0 {
			// What the home is like now, and the home status a tap away (a
			// new message: a refresh would overwrite the digest).
			if now := b.nowLines(ctx, lang, userID); now != "" {
				text += "\n\n" + now
			}
			buttons = [][]domain.InlineButton{{{Text: b.t(lang, "bot.menu.status"), Data: cbHomePrefix + "new"}}}
		}
		if !send(text, buttons, info) {
			return false
		}
		b.markTold(r.chatID, fresh)
	}
	for _, m := range action {
		text := b.t(lang, "bot.link.sent_late", map[string]any{"At": b.clock(lang, loc, m.CreatedAt)}) + "\n" + m.Text
		if !send(text, m.Buttons, []*domain.OutboxMessage{m}) {
			return false
		}
	}
	return true
}

// deliverKept sends what waited to chatID and reports whether the flush may
// go on. Telegram asking to slow down (429, a digest and the reminders go
// out back to back) is waited out once, up to maxRetryAfter. A chat Telegram
// refuses for good (bot blocked, chat gone) counts as delivered: it would
// fail forever. Anything else stops the flush and what waits stays for the
// next probe: no connection, a longer wait, a server error.
func (b *Bot) deliverKept(ctx context.Context, chatID int64, text string, buttons [][]domain.InlineButton) bool {
	err := b.sendText(ctx, chatID, text, keyboardFrom(buttons))
	if wait, ok := retryAfter(err); ok {
		t := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			t.Stop()
			return false
		case <-t.C:
		}
		err = b.sendText(ctx, chatID, text, keyboardFrom(buttons))
	}
	switch {
	case err == nil:
		return true
	case refused(err):
		b.log.Warn("telegram: kept notification refused, dropped", "chat", chatID, "err", err)
		return true
	case isNetworkError(err):
		b.linkFailed(ctx, err)
	}
	b.link.stalls++
	b.log.Warn("telegram: delivery stopped, the rest waits for the next probe",
		"chat", chatID, "in_a_row", b.link.stalls, "err", err)
	return false
}

// retryAfter returns how long Telegram asked to wait (429) when that is
// within maxRetryAfter.
func retryAfter(err error) (time.Duration, bool) {
	var tm *bot.TooManyRequestsError
	if !errors.As(err, &tm) {
		return 0, false
	}
	d := time.Duration(tm.RetryAfter) * time.Second
	if d < time.Second {
		d = time.Second
	}
	return d, d <= maxRetryAfter
}

// untold returns the outages whose digest chatID has not got yet.
func (b *Bot) untold(chatID int64, outages []*domain.Outage) []*domain.Outage {
	var out []*domain.Outage
	for _, o := range outages {
		if !b.link.told[o.ID][chatID] {
			out = append(out, o)
		}
	}
	return out
}

// markTold records that chatID got the digest of outages.
func (b *Bot) markTold(chatID int64, outages []*domain.Outage) {
	l := b.link
	if l.told == nil {
		l.told = map[int64]map[int64]bool{}
	}
	for _, o := range outages {
		if l.told[o.ID] == nil {
			l.told[o.ID] = map[int64]bool{}
		}
		l.told[o.ID][chatID] = true
	}
}

// dropKept removes delivered notifications from the outbox.
func (b *Bot) dropKept(ctx context.Context, msgs []*domain.OutboxMessage) {
	if len(msgs) == 0 {
		return
	}
	ids := make([]int64, 0, len(msgs))
	for _, m := range msgs {
		ids = append(ids, m.ID)
	}
	sctx, cancel := storeCtx(ctx)
	defer cancel()
	if err := b.deps.Repos.Outbox.Delete(sctx, ids); err != nil {
		// They would go out again: new notifications keep queueing behind.
		b.link.dropFailed = true
		b.log.Warn("telegram: drop delivered notifications", "err", err)
	}
}

// actionable reports whether a kept notification carries buttons that act
// (reminders); the inverter Status button only shows the present state.
func actionable(m *domain.OutboxMessage) bool {
	for _, row := range m.Buttons {
		for _, bt := range row {
			if !strings.HasPrefix(bt.Data, domain.CBInverterStatus) {
				return true
			}
		}
	}
	return false
}

// digestText renders the digest of one chat: the header, each outage (with
// the user's last inverter readings before a downtime) and the kept
// informational notifications with their times.
func (b *Bot) digestText(lang domain.Language, loc *time.Location, userID int64, outages []*domain.Outage, info []*domain.OutboxMessage) string {
	var sb strings.Builder
	if len(outages) > 0 {
		sb.WriteString(b.t(lang, "bot.link.back"))
	} else {
		sb.WriteString(b.t(lang, "bot.link.delayed"))
	}
	for _, o := range outages {
		end := o.StartedAt.Add(b.outageLength(o))
		id := "bot.link.offline"
		if o.Kind == domain.OutageDown {
			id = "bot.link.down"
		}
		sb.WriteString("\n" + b.t(lang, id, map[string]any{
			"From":     b.clock(lang, loc, o.StartedAt),
			"To":       b.clock(lang, loc, end),
			"Duration": monitor.HumanDuration(b.tr, lang, end.Sub(o.StartedAt)),
		}))
		for _, r := range o.Readings {
			if r.UserID != userID {
				continue
			}
			grid := b.t(lang, "bot.link.grid_off")
			if r.GridPresent {
				grid = b.t(lang, "bot.link.grid_on")
			}
			sb.WriteString("\n" + b.t(lang, "bot.link.last_reading", map[string]any{
				"Name": r.Name, "At": b.clock(lang, loc, r.At), "Grid": grid, "SOC": r.BatterySOC,
			}))
		}
	}
	if len(info) > 0 {
		if len(outages) > 0 {
			sb.WriteString("\n\n" + b.t(lang, "bot.link.events"))
		}
		for _, m := range info {
			sb.WriteString("\n" + b.clock(lang, loc, m.CreatedAt) + " " + m.Text)
		}
	}
	return sb.String()
}

// nowLines say what the inverters of the home show now ("" without a
// reading): the power and the battery, each by its name in a home with
// several.
func (b *Bot) nowLines(ctx context.Context, lang domain.Language, homeID int64) string {
	invs, err := b.deps.Inverters.List(ctx, homeID)
	if err != nil {
		b.log.Warn("telegram: list the inverters for the digest", "home", homeID, "err", err)
		return ""
	}
	var lines []string
	for _, inv := range invs {
		st, ok := b.deps.Monitor.State(inv.ID)
		if !ok || st == nil || st.Last == nil || !st.Online {
			continue
		}
		grid := b.t(lang, "bot.link.now_off")
		if st.Last.GridPresent {
			grid = b.t(lang, "bot.link.now_on")
		}
		line := b.t(lang, "bot.link.now", map[string]any{"Grid": grid, "SOC": st.Last.BatterySOC})
		if len(invs) > 1 {
			line += " · " + inv.Name
		}
		lines = append(lines, line)
	}
	return strings.Join(lines, "\n")
}

// clock renders t for the digest: the time of day, with the date in front
// when t is not today (both in loc).
func (b *Bot) clock(lang domain.Language, loc *time.Location, t time.Time) string {
	lt, now := t.In(loc), b.now().In(loc)
	if lt.Year() == now.Year() && lt.YearDay() == now.YearDay() {
		return lt.Format("15:04")
	}
	return b.formatDate(lang, lt) + " " + lt.Format("15:04")
}

// serverTimeTransport tells server the time of Telegram's servers, the Date
// header of every answer (domain.ServerTime). A clock far enough off makes
// TLS refuse Telegram's certificate: no answer, no time, which is as it
// should be.
type serverTimeTransport struct {
	next   http.RoundTripper
	server *domain.ServerTime
}

func (t serverTimeTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	resp, err := t.next.RoundTrip(r)
	if err == nil {
		if d, perr := http.ParseTime(resp.Header.Get("Date")); perr == nil {
			t.server.Observe(d)
		}
	}
	return resp, err
}
