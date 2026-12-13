package telegram

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-telegram/bot"

	"github.com/Octanium91/home-bot-go/internal/domain"
)

// --- in-memory delivery repositories -------------------------------------------

type memOutbox struct {
	mu   sync.Mutex
	next int64
	msgs []*domain.OutboxMessage
}

func (r *memOutbox) Add(_ context.Context, m *domain.OutboxMessage) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.next++
	m.ID = r.next
	cp := *m
	r.msgs = append(r.msgs, &cp)
	return nil
}

func (r *memOutbox) List(context.Context) ([]*domain.OutboxMessage, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]*domain.OutboxMessage, 0, len(r.msgs))
	for _, m := range r.msgs {
		cp := *m
		out = append(out, &cp)
	}
	return out, nil
}

func (r *memOutbox) Delete(_ context.Context, ids []int64) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	drop := map[int64]bool{}
	for _, id := range ids {
		drop[id] = true
	}
	var kept []*domain.OutboxMessage
	for _, m := range r.msgs {
		if !drop[m.ID] {
			kept = append(kept, m)
		}
	}
	r.msgs = kept
	return nil
}

func (r *memOutbox) len() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.msgs)
}

type memOutages struct {
	mu        sync.Mutex
	next      int64
	outages   []*domain.Outage
	heartbeat time.Time
}

func (r *memOutages) Create(_ context.Context, o *domain.Outage) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.next++
	o.ID = r.next
	cp := *o
	r.outages = append(r.outages, &cp)
	return nil
}

func (r *memOutages) End(_ context.Context, id int64, at time.Time) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, o := range r.outages {
		if o.ID == id {
			end := at
			o.EndedAt = &end
			return nil
		}
	}
	return domain.ErrNotFound
}

func (r *memOutages) Open(_ context.Context, kind domain.OutageKind) (*domain.Outage, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for i := len(r.outages) - 1; i >= 0; i-- {
		if o := r.outages[i]; o.Kind == kind && o.EndedAt == nil {
			cp := *o
			return &cp, nil
		}
	}
	return nil, domain.ErrNotFound
}

func (r *memOutages) Unreported(context.Context) ([]*domain.Outage, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []*domain.Outage
	for _, o := range r.outages {
		if !o.Reported && o.EndedAt != nil {
			cp := *o
			out = append(out, &cp)
		}
	}
	return out, nil
}

func (r *memOutages) MarkReported(_ context.Context, ids []int64) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, id := range ids {
		for _, o := range r.outages {
			if o.ID == id {
				o.Reported = true
			}
		}
	}
	return nil
}

func (r *memOutages) Heartbeat(_ context.Context, at time.Time) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.heartbeat = at
	return nil
}

func (r *memOutages) LastHeartbeat(context.Context) (time.Time, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.heartbeat.IsZero() {
		return time.Time{}, domain.ErrNotFound
	}
	return r.heartbeat, nil
}

// memStates holds the persisted inverter states read by the downtime record.
type memStates struct {
	mu     sync.Mutex
	states map[int64]*domain.InverterState
}

func (r *memStates) Get(_ context.Context, id int64) (*domain.InverterState, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if st, ok := r.states[id]; ok {
		cp := *st
		return &cp, nil
	}
	return nil, domain.ErrNotFound
}

func (r *memStates) Save(_ context.Context, s *domain.InverterState) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	cp := *s
	r.states[s.InverterID] = &cp
	return nil
}

func (r *memStates) SaveTelemetry(context.Context, int64, *domain.Telemetry) error { return nil }

func (r *memStates) RollUpDay(context.Context, int64, time.Time, time.Time, time.Time) error {
	return nil
}

func (r *memStates) Discharges(context.Context, int64, time.Time, int) ([]domain.BatterySample, error) {
	return nil, nil
}

func (r *memStates) GridOutages(context.Context, int64, time.Time, time.Time, time.Time) ([]*domain.GridOutage, error) {
	return nil, nil
}

func (r *memStates) Days(context.Context, int64, time.Time, time.Time) ([]*domain.InverterDay, error) {
	return nil, nil
}

// memJournal records journal entries.
type memJournal struct {
	mu      sync.Mutex
	entries []domain.JournalEntry
}

func (r *memJournal) Add(_ context.Context, e *domain.JournalEntry) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.entries = append(r.entries, *e)
	return nil
}

func (r *memJournal) List(_ context.Context, userID int64, from, to time.Time, types ...string) ([]*domain.JournalEntry, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []*domain.JournalEntry
	for _, e := range r.entries {
		if (e.UserID == userID || e.UserID == 0) && !e.OccurredAt.Before(from) && e.OccurredAt.Before(to) &&
			(len(types) == 0 || slices.Contains(types, e.Type)) {
			cp := e
			out = append(out, &cp)
		}
	}
	return out, nil
}

func (r *memJournal) Prune(context.Context, time.Time) (int64, error) { return 0, nil }

func (r *memJournal) recorded() []domain.JournalEntry {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]domain.JournalEntry(nil), r.entries...)
}

// --- harness ------------------------------------------------------------------

// errUnreachable is how a request fails without a connection: go-telegram/bot
// wraps the *url.Error of net/http.
var errUnreachable = fmt.Errorf("error do request for method sendMessage, %w", &url.Error{
	Op:  "Post",
	URL: "https://api.telegram.org/bot***/sendMessage",
	Err: &net.OpError{Op: "dial", Net: "tcp", Err: errors.New("connect: network is unreachable")},
})

// linkBot is a test bot with the outbox enabled, a movable clock (14:00 in
// Kyiv at the start) and an onboarded Ukrainian-speaking user.
type linkBot struct {
	*testBot
	outbox  *memOutbox
	outages *memOutages
	states  *memStates
	journal *memJournal
	clock   time.Time
	userID  int64
}

func newLinkBot(t *testing.T) *linkBot {
	t.Helper()
	tb := newTestBot(t)
	lb := &linkBot{
		testBot: tb,
		outbox:  &memOutbox{},
		outages: &memOutages{},
		states:  &memStates{states: map[int64]*domain.InverterState{}},
		journal: &memJournal{},
		clock:   time.Date(2026, 3, 10, 12, 0, 0, 0, time.UTC),
	}
	tb.now = func() time.Time { return lb.clock }
	repos := tb.deps.Repos
	repos.Outbox, repos.Outages, repos.InverterStates, repos.Journal = lb.outbox, lb.outages, lb.states, lb.journal
	u := &domain.User{TelegramID: tgUser, ChatID: tgChat, Language: domain.LangUK, Timezone: "Europe/Kyiv", Onboarded: true}
	if err := repos.Users.Create(context.Background(), u); err != nil {
		t.Fatal(err)
	}
	lb.userID = u.ID
	return lb
}

func (f *fakeAPI) attempts() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.sendAttempts
}

func statusButton(id int64) [][]domain.InlineButton {
	return [][]domain.InlineButton{{{Text: "📊 Стан", Data: domain.CBInverterStatus + strconv.FormatInt(id, 10)}}}
}

// --- tests --------------------------------------------------------------------------

func TestLinkKeepsNotificationsUntilTelegramAnswers(t *testing.T) {
	lb := newLinkBot(t)
	ctx := context.Background()
	lb.api.fail(errUnreachable, errUnreachable)

	// The first alert fails and is kept; one failure is not an outage yet.
	if err := lb.Send(ctx, tgChat, "⚡ Зникла мережа", statusButton(1)); err != nil {
		t.Fatalf("Send while unreachable = %v, want nil (kept)", err)
	}
	if lb.outbox.len() != 1 || lb.link.offline() {
		t.Fatalf("after one failure: kept=%d offline=%v", lb.outbox.len(), lb.link.offline())
	}
	// The probe fails as well: offline, dated from the first failure.
	lb.clock = lb.clock.Add(30 * time.Second)
	lb.checkLink(ctx)
	open, err := lb.outages.Open(ctx, domain.OutageOffline)
	if !lb.link.offline() || err != nil || !open.StartedAt.Equal(time.Date(2026, 3, 10, 12, 0, 0, 0, time.UTC)) {
		t.Fatalf("offline=%v open=%v err=%v", lb.link.offline(), open, err)
	}

	// While offline notifications are kept without trying.
	attempts := lb.api.attempts()
	lb.clock = lb.clock.Add(10 * time.Minute)
	_ = lb.Send(ctx, tgChat, "🔋 Працює від батареї", statusButton(1))
	_ = lb.Send(ctx, tgChat, "💰 Нагадування про оренду", [][]domain.InlineButton{{{Text: "Сплачено", Data: domain.CBRentPaid + "2026-03"}}})
	if got := lb.api.attempts(); got != attempts || lb.outbox.len() != 3 {
		t.Fatalf("offline: %d send attempts, %d kept; want none and 3", got-attempts, lb.outbox.len())
	}

	// Telegram answers 90 minutes after the first failure: one digest with
	// the outage and the alerts, then the reminder with its button.
	lb.api.fail(nil, nil)
	lb.clock = time.Date(2026, 3, 10, 13, 30, 0, 0, time.UTC)
	lb.checkLink(ctx)
	msgs := lb.api.all()
	if lb.link.offline() || len(msgs) != 2 {
		t.Fatalf("online again: offline=%v, %d messages, want the digest and the reminder", lb.link.offline(), len(msgs))
	}
	want := "🟢 Зв'язок відновлено.\n" +
		"📵 У бота не було інтернету: 14:00 – 15:30 (1 год 30 хв).\n\n" +
		"Що було за цей час:\n" +
		"14:00 ⚡ Зникла мережа\n" +
		"14:10 🔋 Працює від батареї"
	if msgs[0].text != want || !msgs[0].hasButton(cbHomePrefix+"new") {
		t.Errorf("digest =\n%s\nbuttons %v\nwant\n%s", msgs[0].text, msgs[0].inlineData(), want)
	}
	if !strings.HasPrefix(msgs[1].text, "🕓 14:10, надіслано із запізненням:\n💰 Нагадування") || !msgs[1].hasButton(domain.CBRentPaid+"2026-03") {
		t.Errorf("reminder = %q %v", msgs[1].text, msgs[1].inlineData())
	}
	if unreported, _ := lb.outages.Unreported(ctx); lb.outbox.len() != 0 || len(unreported) != 0 {
		t.Errorf("after the digest: kept=%d unreported=%d", lb.outbox.len(), len(unreported))
	}

	// The outage is in the journal: when it began, when it ended and how long.
	entries := lb.journal.recorded()
	if len(entries) != 2 || entries[0].Type != domain.EntryTelegramOffline || entries[1].Type != domain.EntryTelegramOnline ||
		!entries[0].OccurredAt.Equal(time.Date(2026, 3, 10, 12, 0, 0, 0, time.UTC)) || entries[1].Details["minutes"] != 90 ||
		entries[0].Category != domain.JournalConnectivity || entries[0].UserID != 0 {
		t.Errorf("journal = %+v", entries)
	}

	// Back to normal: the next alert goes out at once.
	if err := lb.Send(ctx, tgChat, "✅ Мережу відновлено", statusButton(1)); err != nil || lb.api.last().text != "✅ Мережу відновлено" {
		t.Errorf("send after recovery: err=%v last=%q", err, lb.api.last().text)
	}
}

func TestRecordStartupReportsDowntimeWithLastReadings(t *testing.T) {
	lb := newLinkBot(t)
	ctx := context.Background()
	inv := &domain.Inverter{UserID: lb.userID, Name: "Garage", Host: "10.0.0.5", Port: 502, Protocol: domain.ProtocolModbusTCP, Enabled: true}
	if err := lb.deps.Repos.Inverters.Create(ctx, inv); err != nil {
		t.Fatal(err)
	}
	seen := time.Date(2026, 3, 10, 8, 55, 0, 0, time.UTC)
	lb.states.states[inv.ID] = &domain.InverterState{InverterID: inv.ID, LastSeenAt: &seen,
		Last: &domain.Telemetry{TakenAt: seen, GridPresent: false, BatterySOC: 4}}
	// The bot last ran at 11:00 Kyiv time and starts again at 14:00.
	lb.outages.heartbeat = time.Date(2026, 3, 10, 9, 0, 0, 0, time.UTC)

	lb.RecordStartup(ctx)
	if !lb.outages.heartbeat.Equal(lb.clock) {
		t.Errorf("heartbeat = %v, want renewed at %v", lb.outages.heartbeat, lb.clock)
	}
	// What the home is like now follows, with the home status a tap away.
	now := lb.clock
	lb.mon.states[inv.ID] = &domain.InverterState{InverterID: inv.ID, Online: true, LastSeenAt: &now,
		Last: &domain.Telemetry{TakenAt: now, GridPresent: true, BatterySOC: 60}}
	lb.checkLink(ctx)
	want := "🟢 Зв'язок відновлено.\n" +
		"🔌 Бот був вимкнений: 11:00 – 14:00 (3 год).\n" +
		"Останнє перед цим (10:55, Garage): світла не було, батарея 4%.\n\n" +
		"Зараз: 🟢 світло є, батарея 60%."
	digest := lb.api.last()
	if digest.text != want || !digest.hasButton(cbHomePrefix+"new") {
		t.Errorf("digest =\n%s\n%v\nwant\n%s", digest.text, digest.inlineData(), want)
	}
	n := len(lb.api.all())
	lb.press(t, digest.messageID, cbHomePrefix+"new")
	if home := lb.api.last(); len(lb.api.all()) != n+1 || home.edit || !strings.HasPrefix(home.text, "🏠 Дім · ") {
		t.Errorf("the home status from the digest = %+v", home)
	}
	entries := lb.journal.recorded()
	if len(entries) != 1 || entries[0].Type != domain.EntryBotDown || entries[0].Details["minutes"] != 180 ||
		!entries[0].OccurredAt.Equal(time.Date(2026, 3, 10, 9, 0, 0, 0, time.UTC)) {
		t.Errorf("journal = %+v", entries)
	}
}

func TestRecordStartupIgnoresQuickRestart(t *testing.T) {
	lb := newLinkBot(t)
	ctx := context.Background()
	lb.outages.heartbeat = lb.clock.Add(-40 * time.Second)
	lb.RecordStartup(ctx)
	lb.checkLink(ctx)
	if len(lb.outages.outages) != 0 || len(lb.api.all()) != 0 {
		t.Errorf("a quick restart produced outages %v and messages %v", lb.outages.outages, lb.api.all())
	}
}

func TestRecordStartupContinuesOfflineOutage(t *testing.T) {
	lb := newLinkBot(t)
	ctx := context.Background()
	// The previous run stopped while Telegram was unreachable.
	if err := lb.outages.Create(ctx, &domain.Outage{Kind: domain.OutageOffline, StartedAt: lb.clock.Add(-time.Hour)}); err != nil {
		t.Fatal(err)
	}
	lb.outages.heartbeat = lb.clock.Add(-30 * time.Second)
	lb.RecordStartup(ctx)

	_ = lb.Send(ctx, tgChat, "⚡ Зникла мережа", statusButton(1))
	if lb.api.attempts() != 0 || lb.outbox.len() != 1 {
		t.Fatalf("before the first probe: %d attempts, %d kept; want 0 and 1", lb.api.attempts(), lb.outbox.len())
	}
	lb.checkLink(ctx)
	want := "🟢 Зв'язок відновлено.\n" +
		"📵 У бота не було інтернету: 13:00 – 14:00 (1 год).\n\n" +
		"Що було за цей час:\n" +
		"14:00 ⚡ Зникла мережа"
	if got := lb.api.last().text; got != want {
		t.Errorf("digest =\n%s\nwant\n%s", got, want)
	}
}

func TestSendDoesNotKeepRefusedNotifications(t *testing.T) {
	lb := newLinkBot(t)
	lb.api.fail(fmt.Errorf("%w, Forbidden: bot was blocked by the user", bot.ErrorForbidden), nil)
	err := lb.Send(context.Background(), tgChat, "⚡ Зникла мережа", nil)
	if !errors.Is(err, bot.ErrorForbidden) || lb.outbox.len() != 0 || lb.link.offline() {
		t.Errorf("refused send: err=%v kept=%d offline=%v", err, lb.outbox.len(), lb.link.offline())
	}
}

func TestDelayedNotificationsWithoutOutage(t *testing.T) {
	lb := newLinkBot(t)
	ctx := context.Background()
	lb.api.fail(errUnreachable, nil)
	_ = lb.Send(ctx, tgChat, "⚡ Зникла мережа", statusButton(1))
	// A single dropped request: the next probe succeeds, no outage opened.
	lb.api.fail(nil, nil)
	lb.clock = lb.clock.Add(30 * time.Second)
	lb.checkLink(ctx)
	want := "📬 Повідомлення, які не вдалося надіслати одразу:\n14:00 ⚡ Зникла мережа"
	if got := lb.api.last().text; got != want || len(lb.outages.outages) != 0 || lb.outbox.len() != 0 {
		t.Errorf("digest = %q outages=%d kept=%d, want %q", got, len(lb.outages.outages), lb.outbox.len(), want)
	}
}

func TestFlushKeepsWhatCouldNotBeDelivered(t *testing.T) {
	lb := newLinkBot(t)
	ctx := context.Background()
	lb.api.fail(errUnreachable, errUnreachable)
	_ = lb.Send(ctx, tgChat, "⚡ Зникла мережа", statusButton(1))
	lb.checkLink(ctx)
	// getMe answers five minutes on but sending still fails: nothing is lost.
	lb.api.fail(errUnreachable, nil)
	lb.clock = lb.clock.Add(5 * time.Minute)
	lb.checkLink(ctx)
	if lb.outbox.len() != 1 {
		t.Fatalf("kept = %d after a failed digest, want 1", lb.outbox.len())
	}
	lb.api.fail(nil, nil)
	lb.checkLink(ctx)
	if got := lb.api.last().text; !strings.Contains(got, "У бота не було інтернету") || !strings.Contains(got, "⚡ Зникла мережа") || lb.outbox.len() != 0 {
		t.Errorf("digest after the retry = %q, kept=%d", got, lb.outbox.len())
	}
}

func TestIsNetworkError(t *testing.T) {
	cases := []struct {
		err  error
		want bool
	}{
		{errUnreachable, true},
		{&url.Error{Op: "Post", URL: "u", Err: context.DeadlineExceeded}, true},
		{fmt.Errorf("%w, Forbidden", bot.ErrorForbidden), false},
		{errors.New("error response from telegram for method sendMessage, 429 Too Many Requests"), false},
		{nil, false},
	}
	for _, tc := range cases {
		if got := isNetworkError(tc.err); got != tc.want {
			t.Errorf("isNetworkError(%v) = %v, want %v", tc.err, got, tc.want)
		}
	}
}

// TestKeptNotificationsFollowAccess: what was kept for a chat whose user is
// gone is dropped, and a kept reminder does not reach somebody who no
// longer records; their inverter alerts still do.
func TestKeptNotificationsFollowAccess(t *testing.T) {
	lb := newLinkBot(t)
	ctx := context.Background()
	repos := lb.deps.Repos
	observer := &domain.User{TelegramID: 77, ChatID: 7700, Language: domain.LangEN, Onboarded: true, Role: domain.RoleObserver, HomeID: lb.userID}
	if err := repos.Users.Create(ctx, observer); err != nil {
		t.Fatal(err)
	}
	reminder := [][]domain.InlineButton{{{Text: "Paid", Data: domain.CBRentPaid + "2026-03"}}}
	lb.api.fail(errUnreachable, nil)
	_ = lb.Send(ctx, 7700, "Rent 12000 UAH is due", reminder)
	_ = lb.Send(ctx, 7700, "⚡ Grid lost", statusButton(1))
	_ = lb.Send(ctx, 9900, "Rent for somebody who left", reminder)
	lb.api.fail(nil, nil)
	lb.clock = lb.clock.Add(30 * time.Second)
	lb.checkLink(ctx)
	if lb.outbox.len() != 0 {
		t.Fatalf("kept = %d after the flush", lb.outbox.len())
	}
	for _, m := range lb.api.all() {
		if strings.Contains(m.text, "Rent") {
			t.Errorf("a reminder reached chat %d: %q", m.chatID, m.text)
		}
	}
	if _, ok := lb.api.find("⚡ Grid lost"); !ok {
		t.Error("the observer's alert went missing")
	}
}

// TestShortOutageIsNotTold: an outage under a minute is no news: it is
// journaled and marked reported, but the digest leaves it out, and nothing is
// sent when nothing else waits.
func TestShortOutageIsNotTold(t *testing.T) {
	lb := newLinkBot(t)
	ctx := context.Background()
	lb.api.fail(errUnreachable, errUnreachable)
	lb.checkLink(ctx)
	lb.clock = lb.clock.Add(probeInterval)
	lb.checkLink(ctx)
	if !lb.link.offline() {
		t.Fatal("not offline after two failed probes")
	}
	lb.api.fail(nil, nil)
	lb.clock = lb.clock.Add(20 * time.Second)
	lb.checkLink(ctx)
	if msgs := lb.api.all(); len(msgs) != 0 {
		t.Errorf("told about a 50 s outage: %+v", msgs)
	}
	if unreported, _ := lb.outages.Unreported(ctx); len(unreported) != 0 {
		t.Errorf("unreported = %+v", unreported)
	}
	if entries := lb.journal.recorded(); len(entries) != 2 || entries[1].Type != domain.EntryTelegramOnline {
		t.Errorf("journal = %+v", entries)
	}

	// A notification kept during a short outage still comes, without it.
	lb.api.fail(errUnreachable, errUnreachable)
	_ = lb.Send(ctx, tgChat, "⚡ Зникла мережа", statusButton(1))
	lb.checkLink(ctx)
	lb.api.fail(nil, nil)
	lb.clock = lb.clock.Add(30 * time.Second)
	lb.checkLink(ctx)
	want := "📬 Повідомлення, які не вдалося надіслати одразу:\n14:00 ⚡ Зникла мережа"
	if got := lb.api.last().text; got != want || lb.outbox.len() != 0 {
		t.Errorf("digest = %q, kept %d; want %q", got, lb.outbox.len(), want)
	}
}

// keepReminder makes a rent reminder wait in the outbox for an outage of
// five minutes, Telegram answering again at its end.
func (lb *linkBot) keepReminder(t *testing.T) {
	t.Helper()
	ctx := context.Background()
	lb.api.fail(errUnreachable, errUnreachable)
	_ = lb.Send(ctx, tgChat, "💰 Нагадування про оренду", [][]domain.InlineButton{{{Text: "Сплачено", Data: domain.CBRentPaid + "2026-03"}}})
	lb.checkLink(ctx)
	if lb.outbox.len() != 1 || !lb.link.offline() {
		t.Fatalf("kept %d, offline %v", lb.outbox.len(), lb.link.offline())
	}
	lb.clock = lb.clock.Add(5 * time.Minute)
	lb.api.fail(nil, nil)
}

// TestFlushWaitsOutTooManyRequests: Telegram asking to slow down in the
// middle of a flush is waited out; nothing kept is lost.
func TestFlushWaitsOutTooManyRequests(t *testing.T) {
	lb := newLinkBot(t)
	lb.keepReminder(t)
	lb.api.failNext(nil, &bot.TooManyRequestsError{Message: "too many requests", RetryAfter: 1})
	lb.checkLink(context.Background())
	if lb.outbox.len() != 0 || !strings.Contains(lb.api.last().text, "💰 Нагадування про оренду") {
		t.Errorf("kept %d, last %q", lb.outbox.len(), lb.api.last().text)
	}
}

// TestFlushKeepsOnServerError: a server error stops the flush and leaves the
// reminder for the next probe, which delivers it.
func TestFlushKeepsOnServerError(t *testing.T) {
	lb := newLinkBot(t)
	ctx := context.Background()
	lb.keepReminder(t)
	badGateway := errors.New("error decode response body for method sendMessage, <html>502 Bad Gateway</html>, invalid character '<'")
	lb.api.failNext(nil, badGateway)
	lb.checkLink(ctx)
	if lb.outbox.len() != 1 {
		t.Fatalf("kept %d after a 502, want the reminder", lb.outbox.len())
	}
	lb.clock = lb.clock.Add(probeInterval)
	lb.checkLink(ctx)
	if lb.outbox.len() != 0 || !strings.Contains(lb.api.last().text, "💰 Нагадування про оренду") {
		t.Errorf("kept %d, last %q", lb.outbox.len(), lb.api.last().text)
	}
	digests := 0
	for _, m := range lb.api.all() {
		if strings.HasPrefix(m.text, "🟢") {
			digests++
		}
	}
	if digests != 1 {
		t.Errorf("%d digests, want the outage told once", digests)
	}
}

// TestDigestNotRepeatedAfterACutFlush: a flush cut short after one chat got
// the digest does not tell that chat again.
func TestDigestNotRepeatedAfterACutFlush(t *testing.T) {
	lb := newLinkBot(t)
	ctx := context.Background()
	member := &domain.User{TelegramID: 77, ChatID: 7700, Language: domain.LangEN, Onboarded: true, Role: domain.RoleAdmin, HomeID: lb.userID}
	if err := lb.deps.Repos.Users.Create(ctx, member); err != nil {
		t.Fatal(err)
	}
	lb.api.fail(errUnreachable, errUnreachable)
	lb.checkLink(ctx)
	lb.clock = lb.clock.Add(probeInterval)
	lb.checkLink(ctx)
	lb.clock = lb.clock.Add(5 * time.Minute)
	lb.api.fail(nil, nil)
	lb.api.failNext(nil, errUnreachable)
	lb.checkLink(ctx)
	lb.clock = lb.clock.Add(probeInterval)
	lb.checkLink(ctx)
	per := map[int64]int{}
	for _, m := range lb.api.all() {
		per[m.chatID]++
	}
	if per[tgChat] != 1 || per[7700] != 1 {
		t.Errorf("digests per chat = %v, want one each", per)
	}
	if unreported, _ := lb.outages.Unreported(ctx); len(unreported) != 0 {
		t.Errorf("unreported = %+v", unreported)
	}
}

// TestStartupWithNothingPendingSendsAtOnce: with no outbox and no outage to
// report, a notification right after the start goes out directly.
func TestStartupWithNothingPendingSendsAtOnce(t *testing.T) {
	lb := newLinkBot(t)
	lb.outages.heartbeat = lb.clock.Add(-40 * time.Second)
	lb.RecordStartup(context.Background())
	if err := lb.Send(context.Background(), tgChat, "⚡ Зникла мережа", statusButton(1)); err != nil {
		t.Fatal(err)
	}
	if lb.outbox.len() != 0 || lb.api.last().text != "⚡ Зникла мережа" || !lb.api.last().hasButton(domain.CBInverterStatus+"1") {
		t.Errorf("kept %d, last %+v", lb.outbox.len(), lb.api.last())
	}
}

// TestRecordStartupEndsOfflineAtTheDowntime: Telegram was unreachable when
// the bot stopped; the offline outage ends where the bot stopped and the
// downtime follows, without overlapping.
func TestRecordStartupEndsOfflineAtTheDowntime(t *testing.T) {
	lb := newLinkBot(t)
	ctx := context.Background()
	if err := lb.outages.Create(ctx, &domain.Outage{Kind: domain.OutageOffline, StartedAt: lb.clock.Add(-3 * time.Hour)}); err != nil {
		t.Fatal(err)
	}
	lb.outages.heartbeat = lb.clock.Add(-2 * time.Hour)
	lb.RecordStartup(ctx)
	if lb.link.offline() {
		t.Error("the offline outage goes on after the downtime")
	}
	lb.checkLink(ctx)
	want := "🟢 Зв'язок відновлено.\n" +
		"📵 У бота не було інтернету: 11:00 – 12:00 (1 год).\n" +
		"🔌 Бот був вимкнений: 12:00 – 14:00 (2 год)."
	if got := lb.api.last().text; got != want {
		t.Errorf("digest =\n%s\nwant\n%s", got, want)
	}
}

// TestRecordStartupFutureHeartbeat: a heartbeat stamped by a clock that ran
// ahead tells no downtime, and is stamped anew.
func TestRecordStartupFutureHeartbeat(t *testing.T) {
	lb := newLinkBot(t)
	lb.outages.heartbeat = time.Date(2028, 3, 10, 4, 32, 0, 0, time.UTC)
	lb.RecordStartup(context.Background())
	if len(lb.outages.outages) != 0 || !lb.outages.heartbeat.Equal(lb.clock) {
		t.Errorf("outages %v, heartbeat %v", lb.outages.outages, lb.outages.heartbeat)
	}
}

// TestServerTimeTransport: every answer of Telegram tells its time (the Date
// header); a failed request tells nothing.
func TestServerTimeTransport(t *testing.T) {
	server := &domain.ServerTime{}
	date := time.Date(2026, 10, 7, 19, 0, 0, 0, time.UTC)
	var fail error
	rt := serverTimeTransport{server: server, next: roundTripFunc(func(*http.Request) (*http.Response, error) {
		if fail != nil {
			return nil, fail
		}
		return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Date": {date.Format(http.TimeFormat)}}, Body: http.NoBody}, nil
	})}
	req := httptest.NewRequest(http.MethodPost, "https://api.telegram.org/bot0/getMe", nil)
	fail = errors.New("x509: certificate has expired or is not yet valid")
	if _, err := rt.RoundTrip(req); err == nil {
		t.Fatal("the error is lost")
	}
	if _, ok := server.Now(); ok {
		t.Fatal("a failed request told a time")
	}
	fail = nil
	if _, err := rt.RoundTrip(req); err != nil {
		t.Fatal(err)
	}
	if now, ok := server.Now(); !ok || now.Sub(date) < 0 || now.Sub(date) > time.Second {
		t.Errorf("Telegram's time = %v %v, want %v", now, ok, date)
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func (*memStates) VoltageBuckets(context.Context, int64, domain.VoltageQuery) ([]*domain.VoltageBucket, error) {
	return nil, nil
}
