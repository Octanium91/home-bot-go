package devices

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"sort"
	"strconv"
	"sync"
	"time"

	"github.com/Octanium91/home-bot-go/internal/domain"
	"github.com/Octanium91/home-bot-go/internal/i18n"
	"github.com/Octanium91/home-bot-go/internal/journal"
)

// Timings of the channel.
const (
	// ResultTimeout is how long the bot waits for the answer to a command.
	ResultTimeout = 10 * time.Second
	// commandTTL is how long a command is valid (Command.Exp).
	commandTTL = 30 * time.Second
	// homeEvery is how often the state of the home is looked at; it is
	// published when it changed, and at least every homeRefresh.
	homeEvery   = 30 * time.Second
	homeRefresh = 5 * time.Minute
	// notifyPerMinute bounds the notifications of a device.
	notifyPerMinute = 6
	// rejectEvery bounds the journal entries of messages refused.
	rejectEvery = time.Hour
	// pingEvery bounds the pings of a device the bot answers.
	pingEvery = 5 * time.Second
	// sendTimeout bounds the delivery of one notification.
	sendTimeout = 15 * time.Second
)

// The errors of an action.
var (
	ErrNotConnected = errors.New("devices: the broker is not connected")
	ErrOffline      = errors.New("devices: the device is offline")
	ErrNotAllowed   = errors.New("devices: not allowed")
	ErrNoAction     = errors.New("devices: no such action")
	ErrNoAnswer     = errors.New("devices: the device did not answer")
	ErrTaken        = errors.New("devices: the device id is taken")
)

// HomeSource tells the state of the home (nil fields: not known).
type HomeSource func(ctx context.Context) *HomeState

// View is what the bot shows of a device.
type View struct {
	ID       int64
	HomeID   int64
	DeviceID string
	// Manifest is nil until the device registered.
	Manifest *Manifest
	State    map[string]any
	StateAt  time.Time
	Online   bool
	StatusAt time.Time
	Helpers  []string
	// Kind is KindMQTT or the brand of a Wi-Fi device; Addr and Model are
	// a Wi-Fi device's address and model as its driver keeps them.
	Kind  string
	Addr  string
	Model string
}

// WiFi reports whether the device is a Wi-Fi device of a driver.
func (v *View) WiFi() bool { return v.Kind != "" && v.Kind != KindMQTT }

// Name is the device's name in lang, its id before it registered.
func (v *View) Name(lang domain.Language) string {
	if v.Manifest == nil {
		return v.DeviceID
	}
	return v.Manifest.NameIn(lang)
}

// MayUse reports whether u may use the action: the owner every one, a
// helper those the owner allowed, a viewer none.
func (v *View) MayUse(u *domain.User, action string) bool {
	switch u.Role {
	case domain.RoleSuperuser:
		return true
	case domain.RoleAdmin:
		return slices.Contains(v.Helpers, action)
	}
	return false
}

// device is a device as the hub keeps it.
type device struct {
	d        *domain.Device
	key      []byte
	m        *Manifest
	state    map[string]any
	rejected map[string]time.Time
	notified []time.Time
	// problem is the last message refused and why, told in a Pong.
	problem   string
	problemAt time.Time
	pingedAt  time.Time
	// wifi is set for a Wi-Fi device (wifihub.go).
	wifi *wifiState
}

func (d *device) view() View {
	v := View{ID: d.d.ID, HomeID: d.d.HomeID, DeviceID: d.d.DeviceID, Manifest: d.m, State: d.state,
		StateAt: d.d.StateAt, Online: d.d.Online, StatusAt: d.d.StatusAt, Helpers: slices.Clone(d.d.Helpers), Kind: KindMQTT}
	if d.wifi != nil {
		v.Kind, v.Addr, v.Model = d.wifi.cfg.Brand, d.wifi.cfg.Addr, d.wifi.cfg.Model
	}
	return v
}

// Hub runs the channel: it keeps the devices, takes their messages, sends
// them commands and publishes the state of the home.
type Hub struct {
	repos  *domain.Repositories
	tr     *i18n.Translator
	log    *slog.Logger
	broker *Broker
	dial   Dialer
	home   HomeSource

	mu        sync.Mutex
	drivers   map[string]Driver
	devs      map[string]*device
	conn      Conn
	connected bool
	waiters   map[string]waiter
	notifier  domain.Notifier
	lastHome  []byte
	homeAt    time.Time

	now           func() time.Time
	newReq        func() string
	resultTimeout time.Duration
}

// waiter is an Act waiting for the result of its command: only the device
// the command went to may answer it.
type waiter struct {
	device string
	ch     chan Result
}

// New returns a hub; broker nil leaves it without a connection (the
// devices can be kept, nothing goes out).
func New(repos *domain.Repositories, tr *i18n.Translator, broker *Broker, dial Dialer, home HomeSource, logger *slog.Logger) *Hub {
	if logger == nil {
		logger = slog.Default()
	}
	return &Hub{
		repos: repos, tr: tr, log: logger, broker: broker, dial: dial, home: home,
		devs: map[string]*device{}, waiters: map[string]waiter{},
		now: time.Now, newReq: randomReq, resultTimeout: ResultTimeout,
	}
}

func randomReq() string {
	b := make([]byte, 8)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// SetNotifier sets how notifications reach the people.
func (h *Hub) SetNotifier(n domain.Notifier) {
	h.mu.Lock()
	h.notifier = n
	h.mu.Unlock()
}

// Broker tells whether a broker is set, its name and whether it is
// connected.
func (h *Hub) Broker() (configured bool, name string, connected bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.broker == nil {
		return false, "", false
	}
	return true, h.broker.Name(), h.connected
}

// Load reads the devices.
func (h *Hub) Load(ctx context.Context) error {
	list, err := h.repos.Devices.ListAll(ctx)
	if err != nil {
		return err
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, d := range list {
		if d.Kind != "" && d.Kind != KindMQTT {
			dev, err := loadWiFi(d)
			if err != nil {
				h.log.Warn("devices: a Wi-Fi device the bot cannot read", "device", d.DeviceID, "err", err)
				continue
			}
			if d.Manifest != nil {
				if m, err := ParseManifest(d.Manifest); err == nil {
					dev.m = m
				}
			}
			if d.State != nil {
				dev.state = parseState(d.State)
			}
			h.devs[d.DeviceID] = dev
			continue
		}
		key, err := DecodeKey(d.Key)
		if err != nil {
			h.log.Warn("devices: a device without a key it can use", "device", d.DeviceID, "err", err)
			continue
		}
		dev := &device{d: d, key: key, rejected: map[string]time.Time{}}
		if d.Manifest != nil {
			if m, err := ParseManifest(d.Manifest); err == nil {
				dev.m = m
			}
		}
		if d.State != nil {
			dev.state = parseState(d.State)
		}
		h.devs[d.DeviceID] = dev
	}
	return nil
}

func parseState(body []byte) map[string]any {
	var st map[string]any
	if err := json.Unmarshal(body, &st); err != nil {
		return nil
	}
	delete(st, "v")
	return st
}

// Run reads the Wi-Fi devices, connects to the broker and publishes the
// state of the home until ctx is done. Without a broker it only reads the
// Wi-Fi devices.
func (h *Hub) Run(ctx context.Context) error {
	go h.runPolls(ctx)
	if h.broker == nil || h.dial == nil {
		<-ctx.Done()
		return nil
	}
	conn, err := h.dial(*h.broker, "homebot-"+randomReq()[:8], Handlers{
		Connected: func() { h.connectedNow(ctx) },
		Lost:      h.lost,
		Message:   func(topic string, payload []byte) { h.message(ctx, topic, payload) },
	})
	if err != nil {
		h.log.Warn("devices: connect to the broker", "broker", h.broker.Name(), "err", err)
		<-ctx.Done()
		return nil
	}
	h.mu.Lock()
	h.conn = conn
	early := h.connected
	h.mu.Unlock()
	if early {
		// Connected came before the connection was kept: say online now.
		h.connectedNow(ctx)
	}
	h.log.Info("devices: connecting to the broker", "broker", h.broker.Name())
	t := time.NewTicker(homeEvery)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			h.mu.Lock()
			h.connected = false
			h.mu.Unlock()
			conn.Close()
			return nil
		case <-t.C:
			h.publishHome(ctx, false)
		}
	}
}

func (h *Hub) connectedNow(ctx context.Context) {
	h.mu.Lock()
	h.connected = true
	conn := h.conn
	h.mu.Unlock()
	h.log.Info("devices: connected to the broker")
	if conn != nil {
		if err := conn.Publish(TopicBotStatus, true, []byte(StatusOnline)); err != nil {
			h.log.Warn("devices: say online", "err", err)
		}
	}
	h.publishHome(ctx, true)
}

func (h *Hub) lost(err error) {
	h.mu.Lock()
	was := h.connected
	h.connected = false
	h.mu.Unlock()
	if was {
		h.log.Warn("devices: the broker connection is lost", "err", err)
	}
}

func (h *Hub) publish(topic string, retain bool, payload []byte) error {
	h.mu.Lock()
	conn, ok := h.conn, h.connected
	h.mu.Unlock()
	if conn == nil || !ok {
		return ErrNotConnected
	}
	return conn.Publish(topic, retain, payload)
}

// HomeNow returns the state of the home now (nil when it is not known).
func (h *Hub) HomeNow(ctx context.Context) *HomeState {
	if h.home == nil {
		return nil
	}
	return h.home(ctx)
}

// publishHome publishes the state of the home when it changed (always with
// force) or homeRefresh passed.
func (h *Hub) publishHome(ctx context.Context, force bool) {
	if h.home == nil {
		return
	}
	st := h.home(ctx)
	if st == nil {
		return
	}
	st.V = Version
	ts := st.TS
	st.TS = 0
	same, _ := json.Marshal(st)
	now := h.now()
	h.mu.Lock()
	changed := !bytes.Equal(same, h.lastHome)
	due := force || changed || now.Sub(h.homeAt) >= homeRefresh
	h.mu.Unlock()
	if !due {
		return
	}
	st.TS = ts
	if st.TS == 0 {
		st.TS = now.Unix()
	}
	body, err := json.Marshal(st)
	if err != nil {
		return
	}
	if err := h.publish(TopicHomeState, true, body); err != nil {
		if !errors.Is(err, ErrNotConnected) {
			h.log.Warn("devices: publish the state of the home", "err", err)
		}
		return
	}
	h.mu.Lock()
	h.lastHome, h.homeAt = same, now
	h.mu.Unlock()
}

// message handles a message on a device's topic.
func (h *Hub) message(ctx context.Context, topic string, payload []byte) {
	id, kind, ok := ParseTopic(topic)
	if !ok || kind == KindCmd || kind == KindPong {
		return
	}
	h.mu.Lock()
	dev := h.devs[id]
	var key []byte
	if dev != nil {
		key = dev.key
	}
	h.mu.Unlock()
	if dev == nil {
		h.log.Debug("devices: a message of a device not added", "device", id, "kind", kind)
		return
	}
	if kind == KindStatus {
		h.status(ctx, dev, string(payload))
		return
	}
	if len(payload) == 0 {
		return // a retained message cleared
	}
	limit := MaxMessageBytes
	if kind == KindManifest {
		limit = MaxManifestBytes
	}
	body, ok := Open(key, topic, payload)
	if !ok || len(body) > limit {
		h.reject(ctx, dev, kind, "signature")
		return
	}
	switch kind {
	case KindManifest:
		h.manifest(ctx, dev, body)
	case KindState:
		h.state(ctx, dev, body)
	case KindResult:
		var r Result
		if json.Unmarshal(body, &r) != nil || r.Req == "" {
			h.reject(ctx, dev, kind, "format")
			return
		}
		r.Text = Clean(r.Text, MaxText)
		h.mu.Lock()
		w, found := h.waiters[r.Req]
		if found && w.device == id {
			delete(h.waiters, r.Req)
		}
		h.mu.Unlock()
		switch {
		case !found:
			// Late, or not for this bot: nothing waits for it.
		case w.device != id:
			h.reject(ctx, dev, kind, "not its command")
		default:
			w.ch <- r
		}
	case KindNotify:
		var n Notification
		if json.Unmarshal(body, &n) != nil {
			h.reject(ctx, dev, kind, "format")
			return
		}
		h.notify(ctx, dev, n)
	case KindPing:
		var p Ping
		if json.Unmarshal(body, &p) != nil || p.Req == "" || len(p.Req) > 64 {
			h.reject(ctx, dev, kind, "format")
			return
		}
		h.pong(ctx, dev, p)
	default:
		h.reject(ctx, dev, kind, "unknown kind")
	}
}

// pong answers a device's Ping with how the bot sees it, at most one a
// pingEvery.
func (h *Hub) pong(ctx context.Context, dev *device, p Ping) {
	now := h.now()
	h.mu.Lock()
	if !dev.pingedAt.IsZero() && now.Sub(dev.pingedAt) < pingEvery {
		h.mu.Unlock()
		return
	}
	dev.pingedAt = now
	answer := Pong{V: Version, Req: p.Req, TS: now.Unix(), Registered: dev.m != nil, Online: dev.d.Online}
	if !dev.d.StateAt.IsZero() {
		answer.StateAt = dev.d.StateAt.Unix()
	}
	if dev.problem != "" && now.Sub(dev.problemAt) < rejectEvery {
		answer.Problem = dev.problem
	}
	id, key := dev.d.DeviceID, dev.key
	h.mu.Unlock()
	body, err := json.Marshal(answer)
	if err != nil {
		return
	}
	topic := Topic(id, KindPong)
	if err := h.publish(topic, false, Sign(key, topic, body)); err != nil && !errors.Is(err, ErrNotConnected) {
		h.log.Warn("devices: answer a ping", "device", id, "err", err)
	}
}

// reject journals a refused message, at most once per rejectEvery per kind.
func (h *Hub) reject(ctx context.Context, dev *device, kind, why string) {
	now := h.now()
	h.mu.Lock()
	dev.problem, dev.problemAt = Clean(kind+": "+why, MaxText), now
	last := dev.rejected[kind]
	if now.Sub(last) < rejectEvery {
		h.mu.Unlock()
		return
	}
	dev.rejected[kind] = now
	h.mu.Unlock()
	h.log.Warn("devices: a message refused", "device", dev.d.DeviceID, "kind", kind, "why", why)
	h.record(ctx, dev, domain.EntryDeviceRejected, map[string]any{"kind": kind, "why": why})
}

func (h *Hub) record(ctx context.Context, dev *device, typ string, details map[string]any) {
	if details == nil {
		details = map[string]any{}
	}
	details["device"] = dev.d.DeviceID
	journal.Record(ctx, h.repos.Journal, domain.JournalEntry{
		UserID: dev.d.HomeID, Category: domain.JournalDevice, Type: typ, OccurredAt: h.now(), Details: details,
	})
}

func (h *Hub) status(ctx context.Context, dev *device, payload string) {
	var online bool
	switch payload {
	case StatusOnline:
		online = true
	case StatusOffline, "":
	default:
		return
	}
	now := h.now()
	h.mu.Lock()
	changed := dev.d.Online != online
	dev.d.Online = online
	if changed {
		dev.d.StatusAt = now
	}
	h.mu.Unlock()
	if !changed {
		return
	}
	if err := h.repos.Devices.SetOnline(ctx, dev.d.ID, online, now); err != nil {
		h.log.Warn("devices: store the status", "device", dev.d.DeviceID, "err", err)
	}
	typ := domain.EntryDeviceOffline
	if online {
		typ = domain.EntryDeviceOnline
	}
	h.record(ctx, dev, typ, nil)
}

func (h *Hub) manifest(ctx context.Context, dev *device, body []byte) {
	m, err := ParseManifest(body)
	if err != nil {
		h.log.Warn("devices: a manifest refused", "device", dev.d.DeviceID, "err", err)
		h.reject(ctx, dev, KindManifest, err.Error())
		return
	}
	now := h.now()
	h.mu.Lock()
	// Compared by what it says: the database keeps it as JSONB, which
	// orders the keys its own way, and the device sends it again after
	// every restart of the bot.
	same := dev.m != nil && sameManifest(dev.m, m)
	if !same {
		dev.m, dev.d.Manifest, dev.d.ManifestAt = m, body, now
	}
	h.mu.Unlock()
	if same {
		return
	}
	if err := h.repos.Devices.SetManifest(ctx, dev.d.ID, body, now); err != nil {
		h.log.Warn("devices: store the manifest", "device", dev.d.DeviceID, "err", err)
	}
	h.log.Info("devices: a device registered", "device", dev.d.DeviceID, "name", m.Name, "fw", m.FW)
	h.record(ctx, dev, domain.EntryDeviceRegistered, map[string]any{
		"name": m.Name, "fw": m.FW, "states": len(m.States), "actions": len(m.Actions), "notifications": len(m.Notifications),
	})
}

func (h *Hub) state(ctx context.Context, dev *device, body []byte) {
	st := parseState(body)
	if st == nil {
		h.reject(ctx, dev, KindState, "format")
		return
	}
	for k, v := range st {
		if s, ok := v.(string); ok {
			st[k] = Clean(s, MaxText)
		}
	}
	now := h.now()
	h.mu.Lock()
	same := bytes.Equal(dev.d.State, body)
	dev.state, dev.d.State, dev.d.StateAt = st, body, now
	h.mu.Unlock()
	if same {
		return
	}
	if err := h.repos.Devices.SetState(ctx, dev.d.ID, body, now); err != nil {
		h.log.Warn("devices: store the state", "device", dev.d.DeviceID, "err", err)
	}
}

// notify tells a notification of a device to the people whose alert level
// takes it.
func (h *Hub) notify(ctx context.Context, dev *device, n Notification) {
	now := h.now()
	h.mu.Lock()
	m := dev.m
	var recent []time.Time
	for _, t := range dev.notified {
		if now.Sub(t) < time.Minute {
			recent = append(recent, t)
		}
	}
	if len(recent) >= notifyPerMinute {
		dev.notified = recent
		h.mu.Unlock()
		h.reject(ctx, dev, KindNotify, "too many")
		return
	}
	dev.notified = append(recent, now)
	notifier := h.notifier
	view := dev.view()
	h.mu.Unlock()
	if m == nil {
		h.reject(ctx, dev, KindNotify, "not registered")
		return
	}
	def, ok := m.Notification(n.ID)
	if !ok {
		h.reject(ctx, dev, KindNotify, "unknown "+Clean(n.ID, 32))
		return
	}
	text := Clean(n.Text, MaxText)
	h.record(ctx, dev, domain.EntryDeviceNotified, map[string]any{"id": def.ID, "text": text})
	if notifier == nil {
		return
	}
	people, err := h.repos.Users.Members(ctx, dev.d.HomeID, false)
	if err != nil {
		h.log.Warn("devices: the people of the home", "device", dev.d.DeviceID, "err", err)
		return
	}
	important := def.Level == LevelImportant
	for _, u := range people {
		if !u.Active() || !u.Onboarded || u.ChatID == 0 {
			continue
		}
		switch u.Alerts.OrAll() {
		case domain.AlertsNone:
			continue
		case domain.AlertsImportant:
			if !important {
				continue
			}
		}
		lang := u.Lang()
		msg := h.tr.T(lang, "devices.notify", map[string]any{"Device": view.Name(lang), "Title": def.TitleIn(lang)})
		if text != "" {
			msg += "\n" + text
		}
		buttons := [][]domain.InlineButton{{{Text: h.tr.T(lang, "devices.btn_open"), Data: domain.CBDevice + strconv.FormatInt(dev.d.ID, 10)}}}
		sctx, cancel := context.WithTimeout(ctx, sendTimeout)
		if !important || (u.QuietNight && domain.Night(now.In(u.Location()))) {
			sctx = domain.WithQuiet(sctx)
		}
		if err := notifier.Send(sctx, u.ChatID, msg, buttons); err != nil {
			h.log.Warn("devices: send a notification", "device", dev.d.DeviceID, "chat", u.ChatID, "err", err)
		}
		cancel()
	}
}

// List returns the devices of the home, by name.
func (h *Hub) List(homeID int64, lang domain.Language) []View {
	h.mu.Lock()
	var out []View
	for _, d := range h.devs {
		if d.d.HomeID == homeID {
			out = append(out, d.view())
		}
	}
	h.mu.Unlock()
	sort.Slice(out, func(i, j int) bool {
		a, b := out[i].Name(lang), out[j].Name(lang)
		if a != b {
			return a < b
		}
		return out[i].ID < out[j].ID
	})
	return out
}

// Get returns a device of the home.
func (h *Hub) Get(homeID, id int64) (View, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, d := range h.devs {
		if d.d.HomeID == homeID && d.d.ID == id {
			return d.view(), true
		}
	}
	return View{}, false
}

func (h *Hub) find(homeID, id int64) *device {
	for _, d := range h.devs {
		if d.d.HomeID == homeID && d.d.ID == id {
			return d
		}
	}
	return nil
}

// Add adds a device to the home and returns it with its key (shown once).
func (h *Hub) Add(ctx context.Context, homeID int64, deviceID string, by int64) (View, string, error) {
	if !ValidID(deviceID) {
		return View{}, "", fmt.Errorf("%w: device id", domain.ErrValidation)
	}
	h.mu.Lock()
	_, taken := h.devs[deviceID]
	h.mu.Unlock()
	if taken {
		return View{}, "", ErrTaken
	}
	key, err := NewKey()
	if err != nil {
		return View{}, "", err
	}
	d := &domain.Device{HomeID: homeID, DeviceID: deviceID, Key: EncodeKey(key), CreatedBy: by}
	if err := h.repos.Devices.Create(ctx, d); err != nil {
		if errors.Is(err, domain.ErrValidation) {
			return View{}, "", ErrTaken
		}
		return View{}, "", err
	}
	dev := &device{d: d, key: key, rejected: map[string]time.Time{}}
	h.mu.Lock()
	h.devs[deviceID] = dev
	v := dev.view()
	h.mu.Unlock()
	h.record(ctx, dev, domain.EntryDeviceAdded, nil)
	return v, d.Key, nil
}

// RenewKey gives the device another key: the old one is trusted no more.
func (h *Hub) RenewKey(ctx context.Context, homeID, id int64) (string, error) {
	h.mu.Lock()
	dev := h.find(homeID, id)
	h.mu.Unlock()
	if dev == nil {
		return "", domain.ErrNotFound
	}
	if dev.wifi != nil {
		return "", ErrUnsupported // its secret is its maker's: SetSecret
	}
	key, err := NewKey()
	if err != nil {
		return "", err
	}
	enc := EncodeKey(key)
	if err := h.repos.Devices.SetKey(ctx, id, enc); err != nil {
		return "", err
	}
	h.mu.Lock()
	dev.key, dev.d.Key = key, enc
	h.mu.Unlock()
	h.record(ctx, dev, domain.EntryDeviceKeyRenewed, nil)
	return enc, nil
}

// Remove forgets the device and clears what the broker keeps of it.
func (h *Hub) Remove(ctx context.Context, homeID, id int64) error {
	h.mu.Lock()
	dev := h.find(homeID, id)
	h.mu.Unlock()
	if dev == nil {
		return domain.ErrNotFound
	}
	if err := h.repos.Devices.Delete(ctx, homeID, id); err != nil {
		return err
	}
	h.mu.Lock()
	delete(h.devs, dev.d.DeviceID)
	h.mu.Unlock()
	if dev.wifi == nil {
		for _, kind := range []string{KindManifest, KindState, KindStatus} {
			_ = h.publish(Topic(dev.d.DeviceID, kind), true, nil)
		}
	}
	h.record(ctx, dev, domain.EntryDeviceRemoved, nil)
	return nil
}

// SetHelpers sets the actions helpers may use.
func (h *Hub) SetHelpers(ctx context.Context, homeID, id int64, actions []string) error {
	h.mu.Lock()
	dev := h.find(homeID, id)
	h.mu.Unlock()
	if dev == nil {
		return domain.ErrNotFound
	}
	if err := h.repos.Devices.SetHelpers(ctx, id, actions); err != nil {
		return err
	}
	h.mu.Lock()
	dev.d.Helpers = slices.Clone(actions)
	h.mu.Unlock()
	return nil
}

// Act sends the action with its params to the device of the home and
// waits for the answer. The command is never repeated.
func (h *Hub) Act(ctx context.Context, actor *domain.User, homeID, id int64, action string, params map[string]any) (Result, error) {
	h.mu.Lock()
	dev := h.find(homeID, id)
	var (
		view View
		key  []byte
	)
	if dev != nil {
		view, key = dev.view(), dev.key
	}
	h.mu.Unlock()
	if dev == nil {
		return Result{}, domain.ErrNotFound
	}
	if view.Manifest == nil {
		return Result{}, ErrNoAction
	}
	def, ok := view.Manifest.Action(action)
	if !ok {
		return Result{}, ErrNoAction
	}
	if !view.MayUse(actor, action) {
		return Result{}, ErrNotAllowed
	}
	if params == nil {
		params = map[string]any{}
	}
	values, err := def.CheckParams(params)
	if err != nil {
		return Result{}, err
	}
	if dev.wifi != nil {
		// Tried even when the last read failed: the device may be back,
		// and the driver tells quickly when it is not.
		return h.actWiFi(ctx, dev, actor, action, values)
	}
	if !view.Online {
		return Result{}, ErrOffline
	}
	r, _, err := h.command(ctx, dev, view.DeviceID, key, actor, action, values, domain.EntryDeviceAction)
	return r, err
}

// Check is the test of a device: ActionPing as a command, and the time
// the answer took. Any answer means the device is alive and has its key
// (firmware that does not know the check answers ok: false). The owner
// and helpers may check, also a device the bot thinks offline or that
// has not registered yet.
func (h *Hub) Check(ctx context.Context, actor *domain.User, homeID, id int64) (Result, time.Duration, error) {
	if actor.Role != domain.RoleSuperuser && actor.Role != domain.RoleAdmin {
		return Result{}, 0, ErrNotAllowed
	}
	h.mu.Lock()
	dev := h.find(homeID, id)
	var (
		deviceID string
		key      []byte
	)
	if dev != nil {
		deviceID, key = dev.d.DeviceID, dev.key
	}
	h.mu.Unlock()
	if dev == nil {
		return Result{}, 0, domain.ErrNotFound
	}
	if dev.wifi != nil {
		return h.checkWiFi(ctx, dev)
	}
	return h.command(ctx, dev, deviceID, key, actor, ActionPing, map[string]any{}, domain.EntryDeviceChecked)
}

// command signs and sends a command, waits for its result and journals it
// as typ. It is never repeated.
func (h *Hub) command(ctx context.Context, dev *device, deviceID string, key []byte, actor *domain.User,
	action string, values map[string]any, typ string) (Result, time.Duration, error) {
	now := h.now()
	by := "helper"
	if actor.Role == domain.RoleSuperuser {
		by = "owner"
	}
	cmd := Command{V: Version, Req: h.newReq(), Action: action, Params: values, TS: now.Unix(), Exp: now.Add(commandTTL).Unix(), By: by}
	body, err := json.Marshal(cmd)
	if err != nil {
		return Result{}, 0, err
	}
	ch := make(chan Result, 1)
	h.mu.Lock()
	h.waiters[cmd.Req] = waiter{device: deviceID, ch: ch}
	h.mu.Unlock()
	defer func() {
		h.mu.Lock()
		delete(h.waiters, cmd.Req)
		h.mu.Unlock()
	}()
	details := map[string]any{"action": action, "params": values, "req": cmd.Req}
	if typ == domain.EntryDeviceChecked {
		details = map[string]any{"req": cmd.Req}
	}
	if id := scheduleFrom(ctx); id != 0 {
		details["schedule"] = id
	}
	topic := Topic(deviceID, KindCmd)
	sent := time.Now()
	if err := h.publish(topic, false, Sign(key, topic, body)); err != nil {
		details["error"] = err.Error()
		h.record(ctx, dev, typ, details)
		return Result{}, 0, err
	}
	t := time.NewTimer(h.resultTimeout)
	defer t.Stop()
	select {
	case r := <-ch:
		took := time.Since(sent)
		details["ok"], details["text"], details["ms"] = r.OK, r.Text, took.Milliseconds()
		h.record(ctx, dev, typ, details)
		return r, took, nil
	case <-t.C:
	case <-ctx.Done():
	}
	details["error"] = "no answer"
	h.record(ctx, dev, typ, details)
	return Result{}, 0, ErrNoAnswer
}

// sameManifest reports whether two manifests say the same.
func sameManifest(a, b *Manifest) bool {
	x, errA := json.Marshal(a)
	y, errB := json.Marshal(b)
	return errA == nil && errB == nil && bytes.Equal(x, y)
}
