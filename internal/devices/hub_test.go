package devices

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Octanium91/home-bot-go/internal/domain"
	"github.com/Octanium91/home-bot-go/internal/i18n"
)

// memDevices is an in-memory DeviceRepository.
type memDevices struct {
	mu   sync.Mutex
	rows map[int64]*domain.Device
	next int64
}

func (r *memDevices) Create(_ context.Context, d *domain.Device) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, x := range r.rows {
		if x.DeviceID == d.DeviceID {
			return domain.ErrValidation
		}
	}
	r.next++
	d.ID, d.CreatedAt = r.next, time.Now()
	c := *d
	r.rows[d.ID] = &c
	return nil
}

func (r *memDevices) ListAll(context.Context) ([]*domain.Device, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []*domain.Device
	for _, d := range r.rows {
		c := *d
		out = append(out, &c)
	}
	return out, nil
}

func (r *memDevices) with(id int64, f func(*domain.Device)) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	d, ok := r.rows[id]
	if !ok {
		return domain.ErrNotFound
	}
	f(d)
	return nil
}

func (r *memDevices) SetKey(_ context.Context, id int64, key string) error {
	return r.with(id, func(d *domain.Device) { d.Key = key })
}

func (r *memDevices) SetManifest(_ context.Context, id int64, m []byte, at time.Time) error {
	return r.with(id, func(d *domain.Device) { d.Manifest, d.ManifestAt = m, at })
}

func (r *memDevices) SetState(_ context.Context, id int64, s []byte, at time.Time) error {
	return r.with(id, func(d *domain.Device) { d.State, d.StateAt = s, at })
}

func (r *memDevices) SetOnline(_ context.Context, id int64, online bool, at time.Time) error {
	return r.with(id, func(d *domain.Device) { d.Online, d.StatusAt = online, at })
}

func (r *memDevices) SetHelpers(_ context.Context, id int64, actions []string) error {
	return r.with(id, func(d *domain.Device) { d.Helpers = actions })
}

func (r *memDevices) SetConfig(_ context.Context, id int64, config []byte) error {
	return r.with(id, func(d *domain.Device) { d.Config = config })
}

func (r *memDevices) Delete(_ context.Context, homeID, id int64) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if d, ok := r.rows[id]; !ok || d.HomeID != homeID {
		return domain.ErrNotFound
	}
	delete(r.rows, id)
	return nil
}

// memJournal keeps the entries.
type memJournal struct {
	domain.JournalRepository
	mu      sync.Mutex
	entries []domain.JournalEntry
}

func (j *memJournal) Add(_ context.Context, e *domain.JournalEntry) error {
	j.mu.Lock()
	j.entries = append(j.entries, *e)
	j.mu.Unlock()
	return nil
}

func (j *memJournal) types() []string {
	j.mu.Lock()
	defer j.mu.Unlock()
	var out []string
	for _, e := range j.entries {
		out = append(out, e.Type)
	}
	return out
}

func (j *memJournal) last(typ string) *domain.JournalEntry {
	j.mu.Lock()
	defer j.mu.Unlock()
	for i := len(j.entries) - 1; i >= 0; i-- {
		if j.entries[i].Type == typ {
			e := j.entries[i]
			return &e
		}
	}
	return nil
}

// memUsers are the people of the home.
type memUsers struct {
	domain.UserRepository
	people []*domain.User
	// fail makes GetByID fail.
	fail error
}

func (u *memUsers) Members(context.Context, int64, bool) ([]*domain.User, error) {
	return u.people, nil
}

func (u *memUsers) GetByID(_ context.Context, id int64) (*domain.User, error) {
	if u.fail != nil {
		return nil, u.fail
	}
	for _, p := range u.people {
		if p.ID == id {
			return p, nil
		}
	}
	return nil, domain.ErrNotFound
}

// sent is a message a notifier sent.
type sent struct {
	chat    int64
	text    string
	buttons [][]domain.InlineButton
	quiet   bool
}

type fakeNotifier struct {
	mu   sync.Mutex
	sent []sent
}

func (n *fakeNotifier) Send(ctx context.Context, chat int64, text string, buttons [][]domain.InlineButton) error {
	n.mu.Lock()
	n.sent = append(n.sent, sent{chat, text, buttons, domain.Quiet(ctx)})
	n.mu.Unlock()
	return nil
}

func (n *fakeNotifier) all() []sent {
	n.mu.Lock()
	defer n.mu.Unlock()
	return slices.Clone(n.sent)
}

// published is a message the hub published.
type published struct {
	topic   string
	retain  bool
	payload []byte
}

// fakeBroker is the broker the hub dials: it keeps what is published and
// lets the test deliver messages.
type fakeBroker struct {
	mu        sync.Mutex
	h         Handlers
	out       []published
	onPublish func(published)
	closed    bool
}

func (f *fakeBroker) dial(_ Broker, _ string, h Handlers) (Conn, error) {
	f.mu.Lock()
	f.h = h
	f.mu.Unlock()
	return f, nil
}

func (f *fakeBroker) Publish(topic string, retain bool, payload []byte) error {
	p := published{topic, retain, slices.Clone(payload)}
	f.mu.Lock()
	f.out = append(f.out, p)
	hook := f.onPublish
	f.mu.Unlock()
	if hook != nil {
		go hook(p)
	}
	return nil
}

func (f *fakeBroker) Close() {
	f.mu.Lock()
	f.closed = true
	f.mu.Unlock()
}

func (f *fakeBroker) handlers() Handlers {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.h
}

func (f *fakeBroker) on(topic string) []published {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []published
	for _, p := range f.out {
		if p.topic == topic {
			out = append(out, p)
		}
	}
	return out
}

const homeID = 1

type rig struct {
	hub      *Hub
	repos    *domain.Repositories
	tr       *i18n.Translator
	broker   *fakeBroker
	devs     *memDevices
	journal  *memJournal
	notifier *fakeNotifier
	owner    *domain.User
	helper   *domain.User
	viewer   *domain.User
	now      time.Time
	cancel   context.CancelFunc
	done     chan struct{}
}

func newRig(t *testing.T) *rig {
	t.Helper()
	tr, err := i18n.New()
	if err != nil {
		t.Fatal(err)
	}
	r := &rig{
		broker:   &fakeBroker{},
		devs:     &memDevices{rows: map[int64]*domain.Device{}},
		journal:  &memJournal{},
		notifier: &fakeNotifier{},
		owner:    &domain.User{ID: homeID, Role: domain.RoleSuperuser, ChatID: 101, Onboarded: true, Language: "en"},
		helper:   &domain.User{ID: 2, Role: domain.RoleAdmin, ChatID: 102, Onboarded: true, Language: "uk", Alerts: domain.AlertsImportant},
		viewer:   &domain.User{ID: 3, Role: domain.RoleObserver, ChatID: 103, Onboarded: true, Language: "ru", Alerts: domain.AlertsNone},
		now:      time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC),
		done:     make(chan struct{}),
	}
	repos := &domain.Repositories{Devices: r.devs, Journal: r.journal,
		Users: &memUsers{people: []*domain.User{r.owner, r.helper, r.viewer}}}
	r.repos, r.tr = repos, tr
	grid := true
	home := func(context.Context) *HomeState { return &HomeState{Grid: &grid} }
	r.hub = New(repos, tr, &Broker{Server: "tcp://x:1883", Host: "x:1883", User: "homebot"}, r.broker.dial, home, nil)
	r.hub.now = func() time.Time { return r.now }
	r.hub.resultTimeout = 200 * time.Millisecond
	r.hub.SetNotifier(r.notifier)
	ctx, cancel := context.WithCancel(context.Background())
	r.cancel = cancel
	go func() {
		_ = r.hub.Run(ctx)
		close(r.done)
	}()
	waitFor(t, "the dial", func() bool { return r.broker.handlers().Message != nil })
	r.broker.handlers().Connected()
	t.Cleanup(func() {
		cancel()
		<-r.done
	})
	return r
}

func waitFor(t *testing.T, what string, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for !ok() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// send delivers a message signed with key to the hub.
func (r *rig) send(key []byte, id, kind, body string) {
	topic := Topic(id, kind)
	r.broker.handlers().Message(topic, Sign(key, topic, []byte(body)))
}

// added adds gate-1, registers it with gateManifest and brings it online.
func (r *rig) added(t *testing.T) (View, []byte) {
	t.Helper()
	v, enc, err := r.hub.Add(context.Background(), homeID, "gate-1", r.owner.ID)
	if err != nil {
		t.Fatal(err)
	}
	key, err := DecodeKey(enc)
	if err != nil {
		t.Fatal(err)
	}
	r.send(key, "gate-1", KindManifest, gateManifest)
	r.broker.handlers().Message(Topic("gate-1", KindStatus), []byte(StatusOnline))
	v, _ = r.hub.Get(homeID, v.ID)
	if v.Manifest == nil || !v.Online {
		t.Fatalf("gate-1 not registered: %+v", v)
	}
	return v, key
}

func TestHubConnects(t *testing.T) {
	r := newRig(t)
	if got := r.broker.on(TopicBotStatus); len(got) != 1 || string(got[0].payload) != StatusOnline || !got[0].retain {
		t.Errorf("bot status: %+v", got)
	}
	home := r.broker.on(TopicHomeState)
	if len(home) != 1 || !home[0].retain {
		t.Fatalf("home state: %+v", home)
	}
	var st map[string]any
	if err := json.Unmarshal(home[0].payload, &st); err != nil || st["v"] != float64(1) || st["grid"] != true || st["ts"] != float64(r.now.Unix()) {
		t.Errorf("home state %s: %v", home[0].payload, err)
	}
	if configured, name, connected := r.hub.Broker(); !configured || name != "homebot@x:1883" || !connected {
		t.Errorf("Broker() = %v %q %v", configured, name, connected)
	}
	// The same state is not published again before homeRefresh.
	r.hub.publishHome(context.Background(), false)
	if n := len(r.broker.on(TopicHomeState)); n != 1 {
		t.Errorf("an unchanged home state published again: %d", n)
	}
	r.now = r.now.Add(homeRefresh)
	r.hub.publishHome(context.Background(), false)
	if n := len(r.broker.on(TopicHomeState)); n != 2 {
		t.Errorf("the home state not refreshed after %v: %d", homeRefresh, n)
	}
}

func TestHubRegisters(t *testing.T) {
	r := newRig(t)
	v, key := r.added(t)
	if v.Name("uk") != "Ворота" || len(v.Manifest.Actions) != 6 {
		t.Errorf("view: %q, %d actions", v.Name("uk"), len(v.Manifest.Actions))
	}
	r.send(key, "gate-1", KindState, `{"v":1,"door":"closed","temp":21.5,"note":"a\nb"}`)
	v, _ = r.hub.Get(homeID, v.ID)
	if v.State["door"] != "closed" || v.State["temp"] != 21.5 || v.State["note"] != "a b" || v.State["v"] != nil {
		t.Errorf("state: %v", v.State)
	}
	if !v.StateAt.Equal(r.now) {
		t.Errorf("state at %v", v.StateAt)
	}
	// The repository has it all: a restart loads it back.
	tr, _ := i18n.New()
	again := New(&domain.Repositories{Devices: r.devs}, tr, nil, nil, nil, nil)
	if err := again.Load(context.Background()); err != nil {
		t.Fatal(err)
	}
	w, ok := again.Get(homeID, v.ID)
	if !ok || w.Manifest == nil || w.Name("en") != "Gate" || w.State["door"] != "closed" || !w.Online {
		t.Errorf("loaded: %+v", w)
	}
	types := r.journal.types()
	for _, want := range []string{domain.EntryDeviceAdded, domain.EntryDeviceRegistered, domain.EntryDeviceOnline} {
		if !slices.Contains(types, want) {
			t.Errorf("journal %v: no %s", types, want)
		}
	}
	// Offline (the last will) is journaled; the same status again is not.
	r.broker.handlers().Message(Topic("gate-1", KindStatus), []byte(StatusOffline))
	r.broker.handlers().Message(Topic("gate-1", KindStatus), []byte(StatusOffline))
	if v, _ = r.hub.Get(homeID, v.ID); v.Online {
		t.Error("still online")
	}
	n := 0
	for _, typ := range r.journal.types() {
		if typ == domain.EntryDeviceOffline {
			n++
		}
	}
	if n != 1 {
		t.Errorf("%d offline entries, want 1", n)
	}
}

func TestHubRefuses(t *testing.T) {
	r := newRig(t)
	v, key := r.added(t)
	other := make([]byte, KeySize)
	// A message signed with another key changes nothing and is journaled once.
	r.send(other, "gate-1", KindState, `{"v":1,"door":"open"}`)
	r.send(other, "gate-1", KindState, `{"v":1,"door":"open"}`)
	if v, _ = r.hub.Get(homeID, v.ID); v.State != nil {
		t.Errorf("a forged state taken: %v", v.State)
	}
	n := 0
	for _, typ := range r.journal.types() {
		if typ == domain.EntryDeviceRejected {
			n++
		}
	}
	if n != 1 {
		t.Errorf("%d rejected entries, want 1 an hour", n)
	}
	// A message moved from another device's topic does not open.
	topic := Topic("gate-2", KindState)
	r.broker.handlers().Message(Topic("gate-1", KindState), Sign(key, topic, []byte(`{"v":1,"door":"open"}`)))
	if v, _ = r.hub.Get(homeID, v.ID); v.State != nil {
		t.Errorf("a moved state taken: %v", v.State)
	}
	// A device nobody added is not there.
	r.send(other, "ghost-1", KindManifest, gateManifest)
	if len(r.hub.List(homeID, "en")) != 1 {
		t.Error("a device nobody added appeared")
	}
	// A bad manifest keeps the old one.
	r.send(key, "gate-1", KindManifest, `{"v":1}`)
	if v, _ = r.hub.Get(homeID, v.ID); v.Manifest == nil || v.Manifest.Name != "Gate" {
		t.Error("a bad manifest replaced the good one")
	}
	// The taken id.
	if _, _, err := r.hub.Add(context.Background(), homeID, "gate-1", r.owner.ID); !errors.Is(err, ErrTaken) {
		t.Errorf("Add of a taken id: %v", err)
	}
	if _, _, err := r.hub.Add(context.Background(), homeID, "Gate 1", r.owner.ID); !errors.Is(err, domain.ErrValidation) {
		t.Errorf("Add of a bad id: %v", err)
	}
}

// answer makes gate-1 answer every command with ok and text.
func (r *rig) answer(key []byte, ok bool, text string) chan Command {
	cmds := make(chan Command, 4)
	r.broker.mu.Lock()
	r.broker.onPublish = func(p published) {
		if p.topic != Topic("gate-1", KindCmd) {
			return
		}
		body, good := Open(key, p.topic, p.payload)
		if !good {
			return
		}
		var c Command
		_ = json.Unmarshal(body, &c)
		cmds <- c
		res, _ := json.Marshal(Result{V: 1, Req: c.Req, OK: ok, Text: text})
		r.send(key, "gate-1", KindResult, string(res))
	}
	r.broker.mu.Unlock()
	return cmds
}

func TestHubAct(t *testing.T) {
	r := newRig(t)
	v, key := r.added(t)
	cmds := r.answer(key, true, "Kept open\nuntil 18:40")
	ctx := context.Background()
	res, err := r.hub.Act(ctx, r.owner, homeID, v.ID, "hold", map[string]any{"minutes": float64(15)})
	if err != nil || !res.OK || res.Text != "Kept open until 18:40" {
		t.Fatalf("Act = %+v, %v", res, err)
	}
	c := <-cmds
	if c.Action != "hold" || c.Params["minutes"] != float64(15) || c.By != "owner" || c.TS != r.now.Unix() || c.Exp != r.now.Add(commandTTL).Unix() || c.Req == "" {
		t.Errorf("command: %+v", c)
	}
	if p := r.broker.on(Topic("gate-1", KindCmd)); len(p) != 1 || p[0].retain {
		t.Errorf("the command was retained or sent twice: %+v", p)
	}
	e := r.journal.last(domain.EntryDeviceAction)
	if e == nil || e.Details["action"] != "hold" || e.Details["ok"] != true || e.Details["device"] != "gate-1" || e.UserID != homeID {
		t.Errorf("journal: %+v", e)
	}

	// Helpers: only the actions the owner allows; viewers never.
	if _, err := r.hub.Act(ctx, r.helper, homeID, v.ID, "pulse", nil); !errors.Is(err, ErrNotAllowed) {
		t.Errorf("a helper without leave: %v", err)
	}
	if err := r.hub.SetHelpers(ctx, homeID, v.ID, []string{"pulse"}); err != nil {
		t.Fatal(err)
	}
	if _, err := r.hub.Act(ctx, r.helper, homeID, v.ID, "pulse", nil); err != nil {
		t.Errorf("a helper with leave: %v", err)
	}
	if c := <-cmds; c.By != "helper" {
		t.Errorf("by = %q", c.By)
	}
	if _, err := r.hub.Act(ctx, r.viewer, homeID, v.ID, "pulse", nil); !errors.Is(err, ErrNotAllowed) {
		t.Errorf("a viewer: %v", err)
	}
	if r.devs.rows[v.ID].Helpers[0] != "pulse" {
		t.Error("helpers not stored")
	}

	// Bad params, an unknown action, another home: nothing is sent.
	before := len(r.broker.on(Topic("gate-1", KindCmd)))
	if _, err := r.hub.Act(ctx, r.owner, homeID, v.ID, "hold", map[string]any{"minutes": float64(500)}); !errors.Is(err, ErrParam) {
		t.Errorf("bad params: %v", err)
	}
	if _, err := r.hub.Act(ctx, r.owner, homeID, v.ID, "explode", nil); !errors.Is(err, ErrNoAction) {
		t.Errorf("an unknown action: %v", err)
	}
	if _, err := r.hub.Act(ctx, r.owner, 99, v.ID, "pulse", nil); !errors.Is(err, domain.ErrNotFound) {
		t.Errorf("another home: %v", err)
	}
	if after := len(r.broker.on(Topic("gate-1", KindCmd))); after != before {
		t.Errorf("%d commands sent for refused actions", after-before)
	}
}

func TestHubActNoAnswer(t *testing.T) {
	r := newRig(t)
	v, key := r.added(t)
	ctx := context.Background()
	if _, err := r.hub.Act(ctx, r.owner, homeID, v.ID, "pulse", nil); !errors.Is(err, ErrNoAnswer) {
		t.Fatalf("no answer: %v", err)
	}
	if n := len(r.broker.on(Topic("gate-1", KindCmd))); n != 1 {
		t.Errorf("the command was sent %d times", n)
	}
	if e := r.journal.last(domain.EntryDeviceAction); e == nil || e.Details["error"] != "no answer" {
		t.Errorf("journal: %+v", e)
	}
	// A result of a req nobody waits for, or signed by another device, is
	// dropped; gate-2 cannot answer gate-1's command.
	_, enc2, err := r.hub.Add(ctx, homeID, "gate-2", r.owner.ID)
	if err != nil {
		t.Fatal(err)
	}
	key2, _ := DecodeKey(enc2)
	r.broker.mu.Lock()
	r.broker.onPublish = func(p published) {
		body, _ := Open(key, p.topic, p.payload)
		var c Command
		_ = json.Unmarshal(body, &c)
		res, _ := json.Marshal(Result{V: 1, Req: c.Req, OK: true})
		r.send(key2, "gate-2", KindResult, string(res))
	}
	r.broker.mu.Unlock()
	if _, err := r.hub.Act(ctx, r.owner, homeID, v.ID, "pulse", nil); !errors.Is(err, ErrNoAnswer) {
		t.Errorf("answered by another device: %v", err)
	}
	// Offline: nothing is sent.
	r.broker.handlers().Message(Topic("gate-1", KindStatus), []byte(StatusOffline))
	if _, err := r.hub.Act(ctx, r.owner, homeID, v.ID, "pulse", nil); !errors.Is(err, ErrOffline) {
		t.Errorf("offline: %v", err)
	}
	// Without the broker: not connected.
	r.broker.handlers().Message(Topic("gate-1", KindStatus), []byte(StatusOnline))
	r.broker.handlers().Lost(errors.New("gone"))
	if _, err := r.hub.Act(ctx, r.owner, homeID, v.ID, "pulse", nil); !errors.Is(err, ErrNotConnected) {
		t.Errorf("not connected: %v", err)
	}
}

func TestHubNotifies(t *testing.T) {
	r := newRig(t)
	_, key := r.added(t)
	// info: only the owner (all alerts); the helper wants the important
	// ones, the viewer none.
	r.send(key, "gate-1", KindNotify, `{"v":1,"id":"opened","text":"by the remote"}`)
	got := r.notifier.all()
	if len(got) != 1 || got[0].chat != 101 || got[0].text != "📡 Gate: Opened\nby the remote" || !got[0].quiet {
		t.Fatalf("info: %+v", got)
	}
	if b := got[0].buttons; len(b) != 1 || !strings.HasPrefix(b[0][0].Data, domain.CBDevice) {
		t.Errorf("buttons: %+v", b)
	}
	// important: the owner and the helper, in their languages, not quiet.
	r.send(key, "gate-1", KindNotify, `{"v":1,"id":"left_open"}`)
	got = r.notifier.all()[1:]
	if len(got) != 2 || got[0].quiet || got[1].chat != 102 || got[1].text != "📡 Ворота: Left open" {
		t.Errorf("important: %+v", got)
	}
	if e := r.journal.last(domain.EntryDeviceNotified); e == nil || e.Details["id"] != "left_open" {
		t.Errorf("journal: %+v", e)
	}
	// An unknown notification is refused; at most notifyPerMinute a minute.
	r.send(key, "gate-1", KindNotify, `{"v":1,"id":"nope"}`)
	for range 10 {
		r.send(key, "gate-1", KindNotify, `{"v":1,"id":"opened"}`)
	}
	// 2 sent before, the unknown one counted, so 3 more of "opened".
	if n := len(r.notifier.all()); n != 3+notifyPerMinute-3 {
		t.Errorf("%d notifications sent", n)
	}
	r.now = r.now.Add(time.Minute)
	r.send(key, "gate-1", KindNotify, `{"v":1,"id":"opened"}`)
	if n := len(r.notifier.all()); n != notifyPerMinute+1 {
		t.Errorf("a minute later: %d notifications", n)
	}
}

func TestHubKeysAndRemoval(t *testing.T) {
	r := newRig(t)
	v, old := r.added(t)
	ctx := context.Background()
	enc, err := r.hub.RenewKey(ctx, homeID, v.ID)
	if err != nil {
		t.Fatal(err)
	}
	key, _ := DecodeKey(enc)
	r.send(old, "gate-1", KindState, `{"v":1,"door":"open"}`)
	if v, _ = r.hub.Get(homeID, v.ID); v.State != nil {
		t.Error("the old key still trusted")
	}
	r.send(key, "gate-1", KindState, `{"v":1,"door":"open"}`)
	if v, _ = r.hub.Get(homeID, v.ID); v.State["door"] != "open" {
		t.Error("the new key not trusted")
	}
	if r.devs.rows[v.ID].Key != enc {
		t.Error("the new key not stored")
	}
	if err := r.hub.Remove(ctx, homeID, v.ID); err != nil {
		t.Fatal(err)
	}
	if _, ok := r.hub.Get(homeID, v.ID); ok || len(r.devs.rows) != 0 {
		t.Error("still there")
	}
	for _, kind := range []string{KindManifest, KindState, KindStatus} {
		p := r.broker.on(Topic("gate-1", kind))
		if len(p) != 1 || !p[0].retain || len(p[0].payload) != 0 {
			t.Errorf("%s not cleared: %+v", kind, p)
		}
	}
	if err := r.hub.Remove(ctx, homeID, v.ID); !errors.Is(err, domain.ErrNotFound) {
		t.Errorf("removed twice: %v", err)
	}
	// The broker's empty retained message of the status is not "offline"
	// news for a device that is gone.
	r.broker.handlers().Message(Topic("gate-1", KindStatus), nil)
}

func TestHubWithoutBroker(t *testing.T) {
	tr, _ := i18n.New()
	h := New(&domain.Repositories{Devices: &memDevices{rows: map[int64]*domain.Device{}}, Journal: &memJournal{}}, tr, nil, nil, nil, nil)
	if configured, _, _ := h.Broker(); configured {
		t.Error("configured without a broker")
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { _ = h.Run(ctx); close(done) }()
	cancel()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("Run did not end")
	}
}

// TestHubManifestAgain: the manifest a device sends again after a restart
// of the bot, kept by the database with its keys in another order, is no
// news; a changed one is.
func TestHubManifestAgain(t *testing.T) {
	r := newRig(t)
	v, key := r.added(t)
	// What JSONB gives back: the same, other spacing and key order.
	reordered, _ := json.Marshal(v.Manifest)
	r.devs.rows[v.ID].Manifest = reordered
	tr, _ := i18n.New()
	again := New(&domain.Repositories{Devices: r.devs, Journal: r.journal}, tr, nil, nil, nil, nil)
	if err := again.Load(context.Background()); err != nil {
		t.Fatal(err)
	}
	count := func() int {
		n := 0
		for _, typ := range r.journal.types() {
			if typ == domain.EntryDeviceRegistered {
				n++
			}
		}
		return n
	}
	before := count()
	topic := Topic("gate-1", KindManifest)
	again.message(context.Background(), topic, Sign(key, topic, []byte(gateManifest)))
	if count() != before {
		t.Error("the same manifest journaled again")
	}
	changed := strings.Replace(gateManifest, `"fw": "1.2.0"`, `"fw": "1.3.0"`, 1)
	again.message(context.Background(), topic, Sign(key, topic, []byte(changed)))
	if count() != before+1 {
		t.Error("a new firmware not journaled")
	}
	if w, _ := again.Get(homeID, v.ID); w.Manifest.FW != "1.3.0" {
		t.Errorf("fw %q", w.Manifest.FW)
	}
}

func TestHubPing(t *testing.T) {
	r := newRig(t)
	v, key := r.added(t)
	r.send(key, "gate-1", KindState, `{"v":1,"door":"closed"}`)
	pongs := func() []Pong {
		var out []Pong
		for _, p := range r.broker.on(Topic("gate-1", KindPong)) {
			body, ok := Open(key, p.topic, p.payload)
			if !ok || p.retain {
				t.Fatalf("a pong not signed or retained: %+v", p)
			}
			var pg Pong
			_ = json.Unmarshal(body, &pg)
			out = append(out, pg)
		}
		return out
	}
	r.send(key, "gate-1", KindPing, `{"v":1,"req":"a1"}`)
	got := pongs()
	if len(got) != 1 {
		t.Fatalf("%d pongs", len(got))
	}
	if p := got[0]; p.Req != "a1" || !p.Registered || !p.Online || p.StateAt != r.now.Unix() || p.TS != r.now.Unix() || p.Problem != "" {
		t.Errorf("pong %+v", p)
	}
	// At most one a pingEvery.
	r.send(key, "gate-1", KindPing, `{"v":1,"req":"a2"}`)
	if n := len(pongs()); n != 1 {
		t.Errorf("%d pongs within %v", n, pingEvery)
	}
	// A refused message is told in the next pong.
	r.send(key, "gate-1", KindManifest, `{"v":1}`)
	r.now = r.now.Add(pingEvery)
	r.send(key, "gate-1", KindPing, `{"v":1,"req":"a3"}`)
	got = pongs()
	if len(got) != 2 || got[1].Req != "a3" || !strings.HasPrefix(got[1].Problem, "manifest: devices: bad manifest") {
		t.Errorf("pongs %+v", got)
	}
	// A ping with another key gets no answer; the bot's own pong coming
	// back from the broker is not a refused message.
	r.now = r.now.Add(pingEvery)
	r.send(make([]byte, KeySize), "gate-1", KindPing, `{"v":1,"req":"x"}`)
	if n := len(pongs()); n != 2 {
		t.Errorf("a forged ping answered")
	}
	last := r.broker.on(Topic("gate-1", KindPong))[1]
	before := len(r.journal.types())
	r.broker.handlers().Message(last.topic, last.payload)
	if len(r.journal.types()) != before {
		t.Error("the bot's own pong was refused")
	}
	_ = v
}

func TestHubCheck(t *testing.T) {
	r := newRig(t)
	v, key := r.added(t)
	cmds := r.answer(key, false, "unknown action")
	ctx := context.Background()
	// Firmware that does not know the check still answers: it is alive.
	res, took, err := r.hub.Check(ctx, r.helper, homeID, v.ID)
	if err != nil || res.OK || res.Text != "unknown action" || took < 0 {
		t.Fatalf("Check = %+v %v %v", res, took, err)
	}
	if c := <-cmds; c.Action != ActionPing || c.By != "helper" || len(c.Params) != 0 {
		t.Errorf("command %+v", c)
	}
	if e := r.journal.last(domain.EntryDeviceChecked); e == nil || e.Details["ok"] != false || e.Details["ms"] == nil {
		t.Errorf("journal %+v", e)
	}
	if _, _, err := r.hub.Check(ctx, r.viewer, homeID, v.ID); !errors.Is(err, ErrNotAllowed) {
		t.Errorf("a viewer: %v", err)
	}
	// Offline as far as the bot knows: checked anyway.
	r.broker.handlers().Message(Topic("gate-1", KindStatus), []byte(StatusOffline))
	if _, _, err := r.hub.Check(ctx, r.owner, homeID, v.ID); err != nil {
		t.Errorf("an offline device: %v", err)
	}
	<-cmds
	// No answer.
	r.broker.mu.Lock()
	r.broker.onPublish = nil
	r.broker.mu.Unlock()
	if _, _, err := r.hub.Check(ctx, r.owner, homeID, v.ID); !errors.Is(err, ErrNoAnswer) {
		t.Errorf("no answer: %v", err)
	}
	if e := r.journal.last(domain.EntryDeviceChecked); e == nil || e.Details["error"] != "no answer" {
		t.Errorf("journal %+v", e)
	}
	if _, _, err := r.hub.Check(ctx, r.owner, 99, v.ID); !errors.Is(err, domain.ErrNotFound) {
		t.Errorf("another home: %v", err)
	}
}
