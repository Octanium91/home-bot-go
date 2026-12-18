package scheduler

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"testing/fstest"
	"time"

	"github.com/Octanium91/home-bot-go/internal/domain"
	"github.com/Octanium91/home-bot-go/internal/i18n"
)

// This file holds the in-memory fakes used by the scheduler tests. Only the
// methods the scheduler calls carry real behaviour; the rest satisfy the
// interfaces with "not implemented" answers so that an accidental call is
// noticed.

var errNotImplemented = errors.New("fake: not implemented")

// fakeUsers implements domain.UserRepository.
type fakeUsers struct {
	users   []*domain.User
	listErr error
}

func (f *fakeUsers) GetByTelegramID(context.Context, int64) (*domain.User, error) {
	return nil, errNotImplemented
}
func (f *fakeUsers) GetByID(_ context.Context, id int64) (*domain.User, error) {
	for _, u := range f.users {
		if u.ID == id {
			return u, nil
		}
	}
	return nil, domain.ErrNotFound
}
func (f *fakeUsers) Create(context.Context, *domain.User) error { return errNotImplemented }
func (f *fakeUsers) Update(context.Context, *domain.User) error { return errNotImplemented }
func (f *fakeUsers) HasSuperuser(context.Context) (bool, error) { return len(f.users) > 0, nil }
func (f *fakeUsers) SetProfile(context.Context, int64, int64, string, string) error {
	return errNotImplemented
}
func (f *fakeUsers) SetRole(context.Context, int64, domain.Role) error { return errNotImplemented }
func (f *fakeUsers) SetBlocked(context.Context, int64, bool) error     { return errNotImplemented }
func (f *fakeUsers) SetEvening(context.Context, int64, bool, int, []domain.DigestPart) error {
	return errNotImplemented
}
func (f *fakeUsers) SetNewsOff(context.Context, int64, bool) error { return errNotImplemented }
func (f *fakeUsers) SetDigestStyle(context.Context, int64, domain.DigestStyle) error {
	return errNotImplemented
}
func (f *fakeUsers) SetDigest(context.Context, int64, bool, int, []domain.DigestPart) error {
	return errNotImplemented
}
func (f *fakeUsers) SetAlerts(context.Context, int64, domain.AlertLevel, bool) error {
	return errNotImplemented
}
func (f *fakeUsers) Remove(context.Context, int64, time.Time) error { return errNotImplemented }
func (f *fakeUsers) Rejoin(context.Context, *domain.User) error     { return errNotImplemented }

// ListHomes returns the onboarded users that are no member of another home.
func (f *fakeUsers) ListHomes(context.Context) ([]*domain.User, error) {
	if f.listErr != nil {
		return nil, f.listErr
	}
	var out []*domain.User
	for _, u := range f.users {
		if u.Onboarded && u.HomeID == 0 {
			out = append(out, u)
		}
	}
	return out, nil
}

// Members returns the home's user (a superuser when the fixture names no
// role) and its members.
func (f *fakeUsers) Members(_ context.Context, homeID int64, _ bool) ([]*domain.User, error) {
	var out []*domain.User
	for _, u := range f.users {
		if u.ID == homeID || u.HomeID == homeID {
			c := *u
			if c.HomeID == 0 && c.Role == "" {
				c.Role = domain.RoleSuperuser
			}
			out = append(out, &c)
		}
	}
	return out, nil
}
func (f *fakeUsers) DeleteAllData(context.Context, int64) error { return errNotImplemented }
func (f *fakeUsers) ListOnboarded(context.Context) ([]*domain.User, error) {
	if f.listErr != nil {
		return nil, f.listErr
	}
	var out []*domain.User
	for _, u := range f.users {
		if u.Onboarded {
			out = append(out, u)
		}
	}
	return out, nil
}

// fakeSettings implements domain.HomeSettingsRepository.
type fakeSettings struct {
	byUser map[int64]*domain.HomeSettings
	getErr error
}

func (f *fakeSettings) Get(_ context.Context, userID int64) (*domain.HomeSettings, error) {
	if f.getErr != nil {
		return nil, f.getErr
	}
	s, ok := f.byUser[userID]
	if !ok {
		return nil, domain.ErrNotFound
	}
	return s, nil
}
func (f *fakeSettings) Upsert(context.Context, *domain.HomeSettings) error { return errNotImplemented }

// fakePayments implements domain.PaymentRepository; only HasRentForPeriod matters.
// A period is paid only when a test marked it so: periods before the user's
// registration day are kept out of the picture by fixture.onboardedOn, not
// by pretending they were paid.
type fakePayments struct {
	rentPaid map[string]bool // key: userID/period
	// utilities: the periods with a utility bill (key: userID/period).
	utilities map[string]bool
	err       error
}

func paidKey(userID int64, p domain.Period) string { return fmt.Sprintf("%d/%s", userID, p) }

func (f *fakePayments) markPaid(userID int64, p domain.Period) {
	if f.rentPaid == nil {
		f.rentPaid = map[string]bool{}
	}
	f.rentPaid[paidKey(userID, p)] = true
}
func (f *fakePayments) Create(context.Context, *domain.Payment) error { return errNotImplemented }
func (f *fakePayments) List(_ context.Context, pf domain.PaymentFilter) ([]*domain.Payment, error) {
	if pf.Kind != domain.PaymentUtility || pf.From != pf.To {
		return nil, errNotImplemented
	}
	if f.utilities[paidKey(pf.UserID, pf.From)] {
		return []*domain.Payment{{Kind: domain.PaymentUtility, Period: pf.From}}, nil
	}
	return nil, nil
}
func (f *fakePayments) HasRentForPeriod(_ context.Context, userID int64, p domain.Period) (bool, error) {
	if f.err != nil {
		return false, f.err
	}
	return f.rentPaid[paidKey(userID, p)], nil
}
func (f *fakePayments) Totals(context.Context, int64, domain.Period, domain.Period) ([]domain.MonthTotals, error) {
	return nil, errNotImplemented
}
func (f *fakePayments) Delete(context.Context, int64, int64) error { return errNotImplemented }
func (f *fakePayments) Get(context.Context, int64, int64) (*domain.Payment, error) {
	return nil, errNotImplemented
}
func (f *fakePayments) Update(context.Context, *domain.Payment) error { return errNotImplemented }

// fakeMeters implements domain.MeterReadingRepository; only HasSubmittedForPeriod matters.
type fakeMeters struct {
	submitted map[string]bool
	err       error
}

func (f *fakeMeters) markSubmitted(userID int64, p domain.Period) {
	if f.submitted == nil {
		f.submitted = map[string]bool{}
	}
	f.submitted[paidKey(userID, p)] = true
}
func (f *fakeMeters) Create(context.Context, *domain.MeterReading) error { return errNotImplemented }
func (f *fakeMeters) ListByPeriod(context.Context, int64, domain.Period) ([]*domain.MeterReading, error) {
	return nil, errNotImplemented
}
func (f *fakeMeters) Latest(context.Context, int64, domain.MeterType) (*domain.MeterReading, error) {
	return nil, errNotImplemented
}
func (f *fakeMeters) MarkSubmitted(context.Context, int64, domain.Period, time.Time, int64) error {
	return errNotImplemented
}
func (f *fakeMeters) HasSubmittedForPeriod(_ context.Context, userID int64, p domain.Period) (bool, error) {
	if f.err != nil {
		return false, f.err
	}
	return f.submitted[paidKey(userID, p)], nil
}
func (f *fakeMeters) History(context.Context, int64, domain.MeterType, int) ([]*domain.MeterReading, error) {
	return nil, errNotImplemented
}

// fakeLog implements domain.ReminderLogRepository as a set of tuples. Like
// the pgx-backed repository it fails immediately when the context it is
// called with is already cancelled.
type fakeLog struct {
	mu      sync.Mutex
	sent    map[string]bool
	markErr error
	wasErr  error
}

func logKey(userID int64, kind domain.ReminderKind, p domain.Period, stage domain.ReminderStage) string {
	return fmt.Sprintf("%d/%s/%s/%s", userID, kind, p, stage)
}

func (f *fakeLog) WasSent(ctx context.Context, userID int64, kind domain.ReminderKind, p domain.Period, stage domain.ReminderStage) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if f.wasErr != nil {
		return false, f.wasErr
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.sent[logKey(userID, kind, p, stage)], nil
}
func (f *fakeLog) MarkSent(ctx context.Context, userID int64, kind domain.ReminderKind, p domain.Period, stage domain.ReminderStage) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if f.markErr != nil {
		return f.markErr
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.sent == nil {
		f.sent = map[string]bool{}
	}
	f.sent[logKey(userID, kind, p, stage)] = true
	return nil
}
func (f *fakeLog) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.sent)
}

// sentMsg is one message captured by the recording notifier.
type sentMsg struct {
	ChatID  int64
	Text    string
	Buttons [][]domain.InlineButton
}

// recorder implements domain.Notifier and records every message. When err is
// set every Send fails with it (and nothing is recorded).
type recorder struct {
	mu   sync.Mutex
	msgs []sentMsg
	err  error
	// block, when non-nil, makes Send wait until it is closed (overlap and
	// shutdown tests); blocked, when non-nil, is closed by the first Send
	// that starts waiting so a test knows the delivery is in flight.
	block     chan struct{}
	blocked   chan struct{}
	blockOnce sync.Once
}

// blockSends makes every Send wait until release is called and returns a
// channel that is closed once the first Send is waiting.
func (r *recorder) blockSends() <-chan struct{} {
	r.block = make(chan struct{})
	r.blocked = make(chan struct{})
	return r.blocked
}

// release lets the Sends held by blockSends proceed.
func (r *recorder) release() { close(r.block) }

func (r *recorder) Send(ctx context.Context, chatID int64, text string, buttons [][]domain.InlineButton) error {
	if r.block != nil {
		if r.blocked != nil {
			r.blockOnce.Do(func() { close(r.blocked) })
		}
		select {
		case <-r.block:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	if r.err != nil {
		return r.err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.msgs = append(r.msgs, sentMsg{ChatID: chatID, Text: text, Buttons: buttons})
	return nil
}

func (r *recorder) messages() []sentMsg {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]sentMsg, len(r.msgs))
	copy(out, r.msgs)
	return out
}

func (r *recorder) reset() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.msgs = nil
}

// fixture bundles a scheduler with its fakes for one test.
type fixture struct {
	users    *fakeUsers
	settings *fakeSettings
	payments *fakePayments
	meters   *fakeMeters
	log      *fakeLog
	journal  *fakeJournal
	notifier *recorder
	sched    *Scheduler
}

// fakeJournal records journal entries in memory.
type fakeJournal struct {
	mu      sync.Mutex
	entries []domain.JournalEntry
}

func (j *fakeJournal) Add(_ context.Context, e *domain.JournalEntry) error {
	j.mu.Lock()
	defer j.mu.Unlock()
	j.entries = append(j.entries, *e)
	return nil
}

func (j *fakeJournal) List(context.Context, int64, time.Time, time.Time, ...string) ([]*domain.JournalEntry, error) {
	return nil, nil
}

func (j *fakeJournal) Prune(context.Context, time.Time) (int64, error) { return 0, nil }

func (j *fakeJournal) recorded() []domain.JournalEntry {
	j.mu.Lock()
	defer j.mu.Unlock()
	return append([]domain.JournalEntry(nil), j.entries...)
}

// newFixture builds a scheduler with one onboarded user (ID 1, chat 100) in
// Europe/Kyiv using the given settings.
func newFixture(t *testing.T, lang domain.Language, settings *domain.HomeSettings) *fixture {
	t.Helper()
	settings.UserID = 1
	f := &fixture{
		users: &fakeUsers{users: []*domain.User{{
			ID: 1, TelegramID: 42, ChatID: 100, Language: lang, Timezone: "Europe/Kyiv", Onboarded: true,
		}}},
		settings: &fakeSettings{byUser: map[int64]*domain.HomeSettings{1: settings}},
		payments: &fakePayments{},
		meters:   &fakeMeters{},
		log:      &fakeLog{},
		journal:  &fakeJournal{},
		notifier: &recorder{},
	}
	repos := &domain.Repositories{
		Users:         f.users,
		HomeSettings:  f.settings,
		Payments:      f.payments,
		MeterReadings: f.meters,
		ReminderLog:   f.log,
		Journal:       f.journal,
	}
	f.sched = New(repos, notifyTranslator(t), f.notifier, nil)
	return f
}

// onboardedOn sets the day the fixture user registered with the bot (local
// noon in the user's zone). Rent periods whose due date lies before that day
// are not tracked, so the test observes only the periods it is about.
func (f *fixture) onboardedOn(y int, m time.Month, d int) {
	u := f.users.users[0]
	u.CreatedAt = time.Date(y, m, d, 12, 0, 0, 0, u.Location())
}

// rentOnly returns settings where meter reminders can never fire in the
// tested window (meter day far from the dates used), so that rent tests
// observe rent messages only.
func rentOnly(rentDay, remind, notifyHour int) *domain.HomeSettings {
	return &domain.HomeSettings{
		RentAmount: 1250050, RentCurrency: domain.CurrencyUAH, RentEnabled: true,
		RentDay: rentDay, RentRemindDays: remind,
		MeterDay: 15, MeterRemindDays: 0,
		NotifyHour: notifyHour,
	}
}

// metersOnly returns settings where rent reminders cannot fire around the
// end of the month (rent due mid-month, no overdue at the dates tested).
func metersOnly(meterDay, remind, notifyHour int) *domain.HomeSettings {
	return &domain.HomeSettings{
		RentAmount: 100, RentCurrency: domain.CurrencyUAH, RentEnabled: true,
		RentDay: 15, RentRemindDays: 0,
		MeterDay: meterDay, MeterRemindDays: remind,
		NotifyHour: notifyHour,
		Meters:     domain.MeterTypes,
	}
}

// notifyTranslator loads only the notify.*.json catalogues of this area so
// that the test does not depend on sibling areas being complete while other
// packages are under construction.
func notifyTranslator(t *testing.T) *i18n.Translator {
	t.Helper()
	dir := filepath.Join("..", "i18n", "locales")
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("read locales dir: %v", err)
	}
	mfs := fstest.MapFS{}
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() || !(strings.HasPrefix(name, "notify.") || strings.HasPrefix(name, "lively.")) || !strings.HasSuffix(name, ".json") {
			continue
		}
		data, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			t.Fatalf("read %s: %v", name, err)
		}
		mfs["locales/"+name] = &fstest.MapFile{Data: data}
	}
	tr, err := i18n.NewFromFS(mfs, "locales")
	if err != nil {
		t.Fatalf("load notify catalogues: %v", err)
	}
	return tr
}

// at builds an instant in the given zone name.
func at(t *testing.T, zone string, y int, m time.Month, d, hour, min int) time.Time {
	t.Helper()
	loc, err := time.LoadLocation(zone)
	if err != nil {
		t.Skipf("zone %s not available: %v", zone, err)
	}
	return time.Date(y, m, d, hour, min, 0, 0, loc)
}
