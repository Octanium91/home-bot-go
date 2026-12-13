package monitor

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"testing"
	"testing/fstest"
	"time"

	"github.com/Octanium91/home-bot-go/internal/domain"
	"github.com/Octanium91/home-bot-go/internal/i18n"
)

// ---------------------------------------------------------------------------
// Translator built from this package's own locale files only, so a sibling
// area's half-written catalogue cannot break these tests.
// ---------------------------------------------------------------------------

func newTestTranslator(t *testing.T) *i18n.Translator {
	t.Helper()
	fsys := fstest.MapFS{}
	for _, l := range []string{"en", "uk", "ru"} {
		name := "inverter." + l + ".json"
		b, err := os.ReadFile(filepath.Join("..", "..", "i18n", "locales", name))
		if err != nil {
			t.Fatalf("read locale %s: %v", name, err)
		}
		fsys["locales/"+name] = &fstest.MapFile{Data: b}
	}
	tr, err := i18n.NewFromFS(fsys, "locales")
	if err != nil {
		t.Fatalf("load translator: %v", err)
	}
	return tr
}

// ---------------------------------------------------------------------------
// Repositories
// ---------------------------------------------------------------------------

type fakeUsers struct {
	mu   sync.Mutex
	byID map[int64]*domain.User
}

func (f *fakeUsers) GetByTelegramID(context.Context, int64) (*domain.User, error) {
	return nil, domain.ErrNotFound
}

func (f *fakeUsers) GetByID(_ context.Context, id int64) (*domain.User, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	u, ok := f.byID[id]
	if !ok {
		return nil, domain.ErrNotFound
	}
	cp := *u
	return &cp, nil
}

func (f *fakeUsers) Create(context.Context, *domain.User) error            { return nil }
func (f *fakeUsers) Update(context.Context, *domain.User) error            { return nil }
func (f *fakeUsers) ListOnboarded(context.Context) ([]*domain.User, error) { return nil, nil }
func (f *fakeUsers) ListHomes(context.Context) ([]*domain.User, error)     { return nil, nil }
func (f *fakeUsers) HasSuperuser(context.Context) (bool, error)            { return true, nil }
func (f *fakeUsers) DeleteAllData(context.Context, int64) error            { return nil }
func (f *fakeUsers) SetProfile(context.Context, int64, int64, string, string) error {
	return nil
}
func (f *fakeUsers) SetRole(context.Context, int64, domain.Role) error { return nil }
func (f *fakeUsers) SetBlocked(context.Context, int64, bool) error     { return nil }
func (f *fakeUsers) SetEvening(context.Context, int64, bool, int, []domain.DigestPart) error {
	return nil
}

func (f *fakeUsers) SetNewsOff(context.Context, int64, bool) error { return nil }
func (f *fakeUsers) SetDigestStyle(context.Context, int64, domain.DigestStyle) error {
	return nil
}

func (f *fakeUsers) SetDigest(context.Context, int64, bool, int, []domain.DigestPart) error {
	return nil
}

func (f *fakeUsers) SetAlerts(context.Context, int64, domain.AlertLevel, bool) error {
	return nil
}
func (f *fakeUsers) Remove(context.Context, int64, time.Time) error { return nil }
func (f *fakeUsers) Rejoin(context.Context, *domain.User) error     { return nil }

// Members returns the home's user and its members, oldest first.
func (f *fakeUsers) Members(_ context.Context, homeID int64, _ bool) ([]*domain.User, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []*domain.User
	for _, u := range f.byID {
		if u.ID == homeID || u.HomeID == homeID {
			cp := *u
			out = append(out, &cp)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, nil
}

type fakeInverters struct {
	mu      sync.Mutex
	rows    map[int64]*domain.Inverter
	alerts  map[int64]map[domain.EventType]bool
	touched map[int64][]time.Time
	listErr error
}

func newFakeInverters() *fakeInverters {
	return &fakeInverters{
		rows:    map[int64]*domain.Inverter{},
		alerts:  map[int64]map[domain.EventType]bool{},
		touched: map[int64][]time.Time{},
	}
}

func (f *fakeInverters) Create(_ context.Context, inv *domain.Inverter) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if inv.ID == 0 {
		inv.ID = int64(len(f.rows) + 1)
	}
	cp := *inv
	f.rows[inv.ID] = &cp
	if _, ok := f.alerts[inv.ID]; !ok {
		f.alerts[inv.ID] = domain.DefaultAlertSettings()
	}
	return nil
}

func (f *fakeInverters) Update(_ context.Context, inv *domain.Inverter) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, ok := f.rows[inv.ID]; !ok {
		return domain.ErrNotFound
	}
	cp := *inv
	f.rows[inv.ID] = &cp
	return nil
}

func (f *fakeInverters) Get(_ context.Context, id int64) (*domain.Inverter, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	inv, ok := f.rows[id]
	if !ok {
		return nil, domain.ErrNotFound
	}
	cp := *inv
	return &cp, nil
}

func (f *fakeInverters) ListByUser(_ context.Context, userID int64) ([]*domain.Inverter, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []*domain.Inverter
	for _, inv := range f.rows {
		if inv.UserID == userID {
			cp := *inv
			out = append(out, &cp)
		}
	}
	return out, nil
}

func (f *fakeInverters) ListEnabled(context.Context) ([]*domain.Inverter, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.listErr != nil {
		return nil, f.listErr
	}
	var out []*domain.Inverter
	for _, inv := range f.rows {
		if inv.Enabled {
			cp := *inv
			out = append(out, &cp)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, nil
}

func (f *fakeInverters) Delete(_ context.Context, _ int64, id int64) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.rows, id)
	return nil
}

func (f *fakeInverters) TouchLastSeen(_ context.Context, id int64, at time.Time) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.touched[id] = append(f.touched[id], at)
	return nil
}

func (f *fakeInverters) GetAlerts(_ context.Context, id int64) (map[domain.EventType]bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	src, ok := f.alerts[id]
	if !ok {
		return domain.DefaultAlertSettings(), nil
	}
	out := make(map[domain.EventType]bool, len(src))
	for k, v := range src {
		out[k] = v
	}
	return out, nil
}

func (f *fakeInverters) SetAlert(_ context.Context, id int64, e domain.EventType, enabled bool) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, ok := f.alerts[id]; !ok {
		f.alerts[id] = domain.DefaultAlertSettings()
	}
	f.alerts[id][e] = enabled
	return nil
}

func (f *fakeInverters) SetAlerts(_ context.Context, id int64, m map[domain.EventType]bool) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	cp := make(map[domain.EventType]bool, len(m))
	for k, v := range m {
		cp[k] = v
	}
	f.alerts[id] = cp
	return nil
}

func (f *fakeInverters) touches(id int64) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.touched[id])
}

// fakeStates stores states as JSON to mimic the JSONB column, which also
// exercises the round trip of every timer field.
type fakeStates struct {
	mu      sync.Mutex
	states  map[int64][]byte
	history map[int64][]*domain.Telemetry
	rollUps []rollUp
	saves   int
	getErr  error
	// discharges are the history rows of the batteries (setDischarges);
	// dischargeReads counts the reads.
	discharges     map[int64][]domain.BatterySample
	dischargeReads int
}

func newFakeStates() *fakeStates {
	return &fakeStates{states: map[int64][]byte{}, history: map[int64][]*domain.Telemetry{}}
}

func (f *fakeStates) Get(_ context.Context, id int64) (*domain.InverterState, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.getErr != nil {
		return nil, f.getErr
	}
	b, ok := f.states[id]
	if !ok {
		return nil, domain.ErrNotFound
	}
	var st domain.InverterState
	if err := json.Unmarshal(b, &st); err != nil {
		return nil, err
	}
	return &st, nil
}

func (f *fakeStates) Save(_ context.Context, s *domain.InverterState) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	b, err := json.Marshal(s)
	if err != nil {
		return err
	}
	f.states[s.InverterID] = b
	f.saves++
	return nil
}

func (f *fakeStates) SaveTelemetry(_ context.Context, id int64, t *domain.Telemetry) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.history[id] = append(f.history[id], cloneTelemetry(t))
	return nil
}

// rollUp is one RollUpDay call.
type rollUp struct {
	inverterID     int64
	from, to, when time.Time
}

func (f *fakeStates) RollUpDay(_ context.Context, id int64, from, to, now time.Time) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.rollUps = append(f.rollUps, rollUp{inverterID: id, from: from, to: to, when: now})
	return nil
}

// Discharges returns the discharge rows the test gave (setDischarges).
func (f *fakeStates) Discharges(_ context.Context, id int64, _ time.Time, _ int) ([]domain.BatterySample, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.dischargeReads++
	return append([]domain.BatterySample(nil), f.discharges[id]...), nil
}

// setDischarges gives the history of the battery of inverter id.
func (f *fakeStates) setDischarges(id int64, samples []domain.BatterySample) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.discharges == nil {
		f.discharges = make(map[int64][]domain.BatterySample)
	}
	f.discharges[id] = samples
}

func (f *fakeStates) GridOutages(context.Context, int64, time.Time, time.Time, time.Time) ([]*domain.GridOutage, error) {
	return nil, nil
}

func (f *fakeStates) Days(context.Context, int64, time.Time, time.Time) ([]*domain.InverterDay, error) {
	return nil, nil
}

func (f *fakeStates) rolledUp() []rollUp {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]rollUp(nil), f.rollUps...)
}

func (f *fakeStates) lastHistory(id int64) *domain.Telemetry {
	f.mu.Lock()
	defer f.mu.Unlock()
	if h := f.history[id]; len(h) > 0 {
		return h[len(h)-1]
	}
	return nil
}

func (f *fakeStates) historyLen(id int64) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.history[id])
}

func (f *fakeStates) saveCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.saves
}

type fakeEvents struct {
	mu        sync.Mutex
	rows      []domain.InverterEvent
	createErr error
}

func (f *fakeEvents) Create(_ context.Context, e *domain.InverterEvent) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.createErr != nil {
		return f.createErr
	}
	e.ID = int64(len(f.rows) + 1)
	cp := *e
	cp.Details = make(map[string]any, len(e.Details))
	for k, v := range e.Details {
		cp.Details[k] = v
	}
	f.rows = append(f.rows, cp)
	return nil
}

func (f *fakeEvents) ListRecent(_ context.Context, id int64, limit int) ([]*domain.InverterEvent, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []*domain.InverterEvent
	for i := len(f.rows) - 1; i >= 0 && len(out) < limit; i-- {
		if f.rows[i].InverterID == id {
			cp := f.rows[i]
			out = append(out, &cp)
		}
	}
	return out, nil
}

func (f *fakeEvents) list() []domain.InverterEvent {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]domain.InverterEvent(nil), f.rows...)
}

func (f *fakeEvents) types() []domain.EventType {
	return eventTypes(f.list())
}

// ---------------------------------------------------------------------------
// Driver / factory
// ---------------------------------------------------------------------------

type readResult struct {
	t   *domain.Telemetry
	err error
}

// fakeDriver replays scripted results; once the script is exhausted the
// last result repeats so a running poller keeps seeing a stable sample.
type fakeDriver struct {
	mu     sync.Mutex
	queue  []readResult
	last   readResult
	reads  int
	closes int
	// info is what Info answers (an empty one when nil); infos counts the
	// calls.
	info  *domain.DeviceInfo
	infos int
	// fast and fastLast script ReadFast like queue and last; fastReads
	// counts the calls.
	fast      []readResult
	fastLast  readResult
	fastReads int
}

// scriptFast queues the answers of ReadFast; the last one repeats.
func (d *fakeDriver) scriptFast(rs ...readResult) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.fast = append(d.fast, rs...)
}

func (d *fakeDriver) ReadFast(ctx context.Context) (*domain.Telemetry, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	d.fastReads++
	r := d.fastLast
	if len(d.fast) > 0 {
		r = d.fast[0]
		d.fast = d.fast[1:]
		d.fastLast = r
	}
	if r.t == nil && r.err == nil {
		return nil, errors.New("fake driver: no fast script")
	}
	return cloneTelemetry(r.t), r.err
}

func (d *fakeDriver) fastCount() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.fastReads
}

// fakeTraces keeps the records of the grid.
type fakeTraces struct {
	mu   sync.Mutex
	list []*domain.GridTrace
}

func (f *fakeTraces) Create(_ context.Context, t *domain.GridTrace) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	t.ID = int64(len(f.list) + 1)
	cp := *t
	cp.Samples = append([]domain.TraceSample(nil), t.Samples...)
	f.list = append(f.list, &cp)
	return nil
}

func (f *fakeTraces) Finish(_ context.Context, t *domain.GridTrace) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, x := range f.list {
		if x.ID == t.ID {
			x.Samples = append([]domain.TraceSample(nil), t.Samples...)
			x.Done = true
			return nil
		}
	}
	return domain.ErrNotFound
}

func (f *fakeTraces) List(context.Context, int64, int) ([]*domain.GridTrace, error) { return nil, nil }

func (f *fakeTraces) Get(context.Context, int64, int64) (*domain.GridTrace, error) {
	return nil, domain.ErrNotFound
}

func (f *fakeTraces) all() []domain.GridTrace {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]domain.GridTrace, len(f.list))
	for i, t := range f.list {
		out[i] = *t
	}
	return out
}

func (d *fakeDriver) script(rs ...readResult) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.queue = append(d.queue, rs...)
}

// reset drops the remaining script and makes r the repeating result.
func (d *fakeDriver) reset(r readResult) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.queue = nil
	d.last = r
}

func (d *fakeDriver) Read(ctx context.Context) (*domain.Telemetry, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	d.reads++
	r := d.last
	if len(d.queue) > 0 {
		r = d.queue[0]
		d.queue = d.queue[1:]
		d.last = r
	}
	if r.t == nil && r.err == nil {
		return nil, errors.New("fake driver: no script")
	}
	return cloneTelemetry(r.t), r.err
}

func (d *fakeDriver) Info(context.Context) (*domain.DeviceInfo, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.infos++
	if d.info == nil {
		return &domain.DeviceInfo{}, nil
	}
	info := *d.info
	return &info, nil
}

func (d *fakeDriver) Close() error {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.closes++
	return nil
}

func (d *fakeDriver) stats() (reads, closes int) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.reads, d.closes
}

type fakeFactory struct {
	mu      sync.Mutex
	drivers map[int64]*fakeDriver
	opens   map[int64]int
	openErr error
}

func newFakeFactory() *fakeFactory {
	return &fakeFactory{drivers: map[int64]*fakeDriver{}, opens: map[int64]int{}}
}

func (f *fakeFactory) open(_ context.Context, inv *domain.Inverter) (domain.Driver, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.opens[inv.ID]++
	if f.openErr != nil {
		return nil, f.openErr
	}
	d, ok := f.drivers[inv.ID]
	if !ok {
		return nil, fmt.Errorf("%w: no fake driver for inverter %d", domain.ErrDeviceUnreachable, inv.ID)
	}
	return d, nil
}

func (f *fakeFactory) openCount(id int64) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.opens[id]
}

// ---------------------------------------------------------------------------
// Notifier
// ---------------------------------------------------------------------------

type sentMessage struct {
	chatID  int64
	text    string
	buttons [][]domain.InlineButton
	// quiet: sent without a sound (domain.Quiet).
	quiet bool
}

type recordingNotifier struct {
	mu      sync.Mutex
	sent    []sentMessage
	err     error
	doPanic bool
}

func (n *recordingNotifier) Send(ctx context.Context, chatID int64, text string, buttons [][]domain.InlineButton) error {
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.doPanic {
		panic("notifier exploded")
	}
	if n.err != nil {
		return n.err
	}
	n.sent = append(n.sent, sentMessage{chatID: chatID, text: text, buttons: buttons, quiet: domain.Quiet(ctx)})
	return nil
}

func (n *recordingNotifier) messages() []sentMessage {
	n.mu.Lock()
	defer n.mu.Unlock()
	return append([]sentMessage(nil), n.sent...)
}

// ---------------------------------------------------------------------------
// Harness
// ---------------------------------------------------------------------------

type harness struct {
	repos    *domain.Repositories
	users    *fakeUsers
	invs     *fakeInverters
	states   *fakeStates
	events   *fakeEvents
	factory  *fakeFactory
	notifier *recordingNotifier
	tr       *i18n.Translator
	mon      *Monitor
}

func newHarness(t *testing.T, cfg domain.MonitorConfig) *harness {
	t.Helper()
	h := &harness{
		users:    &fakeUsers{byID: map[int64]*domain.User{}},
		invs:     newFakeInverters(),
		states:   newFakeStates(),
		events:   &fakeEvents{},
		factory:  newFakeFactory(),
		notifier: &recordingNotifier{},
		tr:       newTestTranslator(t),
	}
	h.repos = &domain.Repositories{
		Users:          h.users,
		Inverters:      h.invs,
		InverterStates: h.states,
		InverterEvents: h.events,
	}
	h.mon = New(h.repos, h.tr, h.factory.open, cfg, testLogger())
	h.mon.SetNotifier(h.notifier)
	return h
}

func (h *harness) addUser(id, chatID int64, lang domain.Language) {
	h.users.mu.Lock()
	defer h.users.mu.Unlock()
	h.users.byID[id] = &domain.User{ID: id, TelegramID: id, ChatID: chatID, Language: lang, Onboarded: true}
}

func (h *harness) addInverter(inv *domain.Inverter, drv *fakeDriver) {
	_ = h.invs.Create(context.Background(), inv)
	h.factory.mu.Lock()
	h.factory.drivers[inv.ID] = drv
	h.factory.mu.Unlock()
}

// run starts Monitor.Run in the background; the returned stop cancels it
// and asserts that Run returned nil.
func (h *harness) run(t *testing.T) (stop func()) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- h.mon.Run(ctx) }()
	var once sync.Once
	stop = func() {
		once.Do(func() {
			cancel()
			select {
			case err := <-done:
				if err != nil {
					t.Errorf("Run returned %v, want nil", err)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("Run did not return after cancellation")
			}
		})
	}
	t.Cleanup(stop)
	return stop
}

// fastConfig keeps the integration tests quick.
func fastConfig() domain.MonitorConfig {
	return domain.MonitorConfig{
		PollInterval:       10 * time.Millisecond,
		HistoryInterval:    10 * time.Millisecond,
		OfflineAfterErrors: 3,
		OfflineAlertAfter:  time.Millisecond,
		ProlongedDuration:  time.Hour,
		// The second sample with the sun confirms the panels.
		SolarConfirm: time.Millisecond,
	}
}

// waitFor polls cond until it holds or timeout elapses.
func waitFor(t *testing.T, timeout time.Duration, desc string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", desc)
}

func eventTypes(evs []domain.InverterEvent) []domain.EventType {
	out := make([]domain.EventType, 0, len(evs))
	for _, e := range evs {
		out = append(out, e.Type)
	}
	return out
}

func countType(evs []domain.InverterEvent, e domain.EventType) int {
	n := 0
	for _, ev := range evs {
		if ev.Type == e {
			n++
		}
	}
	return n
}

// Race-free setters for failure injection while pollers are running.

func (n *recordingNotifier) setErr(err error) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.err = err
}

func (f *fakeFactory) setOpenErr(err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.openErr = err
}

func (f *fakeInverters) setListErr(err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.listErr = err
}

func (f *fakeStates) setGetErr(err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.getErr = err
}

func (*fakeStates) VoltageBuckets(context.Context, int64, domain.VoltageQuery) ([]*domain.VoltageBucket, error) {
	return nil, nil
}
