package telegram

import (
	"context"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Octanium91/home-bot-go/internal/devices"
	"github.com/Octanium91/home-bot-go/internal/domain"
)

// fakeHub is the channel of the devices in memory.
type fakeHub struct {
	mu        sync.Mutex
	broker    string
	connected bool
	views     []devices.View
	acts      []fakeAct
	result    devices.Result
	actErr    error
	// Wi-Fi devices: the configs and secrets added, the secret each
	// device has, what a search told, the error AddWiFi gives.
	wifiAdded []devices.Config
	secrets   map[int64]string
	seen      []devices.Found
	addErr    error
}

type fakeAct struct {
	actor  domain.Role
	id     int64
	action string
	params map[string]any
}

func (h *fakeHub) Broker() (bool, string, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.broker != "", h.broker, h.connected
}

func (h *fakeHub) List(homeID int64, _ domain.Language) []devices.View {
	h.mu.Lock()
	defer h.mu.Unlock()
	var out []devices.View
	for _, v := range h.views {
		if v.HomeID == homeID {
			out = append(out, v)
		}
	}
	return out
}

func (h *fakeHub) Get(homeID, id int64) (devices.View, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, v := range h.views {
		if v.HomeID == homeID && v.ID == id {
			return v, true
		}
	}
	return devices.View{}, false
}

func (h *fakeHub) Add(_ context.Context, homeID int64, deviceID string, _ int64) (devices.View, string, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, v := range h.views {
		if v.DeviceID == deviceID {
			return devices.View{}, "", devices.ErrTaken
		}
	}
	v := devices.View{ID: int64(len(h.views) + 1), HomeID: homeID, DeviceID: deviceID}
	h.views = append(h.views, v)
	return v, "S2V5LW9mLXRoZS1kZXZpY2U=", nil
}

func (h *fakeHub) RenewKey(context.Context, int64, int64) (string, error) {
	return "TmV3LWtleQ==", nil
}

func (h *fakeHub) Remove(_ context.Context, homeID, id int64) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.views = slices.DeleteFunc(h.views, func(v devices.View) bool { return v.HomeID == homeID && v.ID == id })
	return nil
}

func (h *fakeHub) SetHelpers(_ context.Context, homeID, id int64, actions []string) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	for i := range h.views {
		if h.views[i].HomeID == homeID && h.views[i].ID == id {
			h.views[i].Helpers = actions
		}
	}
	return nil
}

func (h *fakeHub) Act(_ context.Context, actor *domain.User, homeID, id int64, action string, params map[string]any) (devices.Result, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.acts = append(h.acts, fakeAct{actor.Role, id, action, params})
	return h.result, h.actErr
}

func (h *fakeHub) AddWiFi(_ context.Context, homeID int64, cfg devices.Config, secret string, _ int64) (devices.View, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.addErr != nil {
		return devices.View{}, h.addErr
	}
	id := devices.WiFiDeviceID(cfg.Brand, cfg.ID)
	for _, v := range h.views {
		if v.DeviceID == id {
			return devices.View{}, devices.ErrTaken
		}
	}
	h.wifiAdded = append(h.wifiAdded, cfg)
	v := devices.View{ID: int64(100 + len(h.views)), HomeID: homeID, DeviceID: id, Kind: cfg.Brand, Addr: cfg.Addr, Online: true,
		Manifest: &devices.Manifest{V: devices.Version, Name: "Plug " + cfg.ID}}
	h.views = append(h.views, v)
	if h.secrets == nil {
		h.secrets = map[int64]string{}
	}
	h.secrets[v.ID] = secret
	return v, nil
}

func (h *fakeHub) SetSecret(_ context.Context, _ int64, id int64, secret string) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.addErr != nil {
		return h.addErr
	}
	if h.secrets == nil {
		h.secrets = map[int64]string{}
	}
	h.secrets[id] = secret
	return nil
}

func (h *fakeHub) Seen(_ context.Context, found []devices.Found) {
	h.mu.Lock()
	h.seen = append(h.seen, found...)
	h.mu.Unlock()
}

func (h *fakeHub) Check(_ context.Context, actor *domain.User, _, id int64) (devices.Result, time.Duration, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.acts = append(h.acts, fakeAct{actor.Role, id, devices.ActionPing, nil})
	return devices.Result{OK: true, Text: "uptime 3 d"}, 120 * time.Millisecond, h.actErr
}

func (h *fakeHub) lastAct(t *testing.T) fakeAct {
	t.Helper()
	h.mu.Lock()
	defer h.mu.Unlock()
	if len(h.acts) == 0 {
		t.Fatal("no action sent")
	}
	return h.acts[len(h.acts)-1]
}

const testManifest = `{
  "v": 1, "name": "Gate", "fw": "1.2.0",
  "states": [
    {"id": "door", "title": "Door", "type": "enum", "values": ["open", "closed"]},
    {"id": "temp", "title": "Temperature", "type": "number", "unit": "°C"},
    {"id": "lamp", "title": "Lamp", "type": "bool"}
  ],
  "actions": [
    {"id": "pulse", "title": "Open / close", "confirm": true},
    {"id": "mode", "title": "Mode", "params": [{"id": "mode", "type": "enum", "values": ["auto", "on", "off"]}]},
    {"id": "level", "title": "Level", "params": [{"id": "n", "title": "Level", "type": "number", "min": 1, "max": 3, "step": 1}]},
    {"id": "hold", "title": "Keep open", "params": [{"id": "minutes", "title": "Minutes", "type": "number", "min": 1, "max": 120, "step": 1}]}
  ],
  "notifications": []
}`

// withDevices gives the test bot a hub with gate-1 of the test user's home,
// registered and online.
func withDevices(t *testing.T, tb *testBot) *fakeHub {
	t.Helper()
	m, err := devices.ParseManifest([]byte(testManifest))
	if err != nil {
		t.Fatal(err)
	}
	h := &fakeHub{broker: "homebot@mqtt:1883", connected: true, result: devices.Result{OK: true, Text: "Fine"},
		views: []devices.View{{ID: 1, HomeID: tb.user(t).ID, DeviceID: "gate-1", Manifest: m, Online: true,
			State: map[string]any{"door": "closed", "temp": 21.5, "lamp": true}, StatusAt: tb.now(), StateAt: tb.now()}}}
	tb.deps.Devices = h
	return h
}

func TestDevicesList(t *testing.T) {
	tb := newTestBot(t)
	onboardWithoutInverter(t, tb)
	withDevices(t, tb)

	tb.text(t, "/devices")
	list := tb.expectLast(t, "📡 Devices of the home")
	if !strings.Contains(list.text, "Broker: homebot@mqtt:1883 · connected") {
		t.Errorf("list = %q", list.text)
	}
	for _, want := range []string{domain.CBDevice + "1", cbDevices + "add", cbDevices + "broker"} {
		if !list.hasButton(want) {
			t.Errorf("no button %s in %v", want, list.inlineData())
		}
	}
	tb.press(t, list.messageID, domain.CBDevice+"1")
	card := tb.expectLast(t, "📡 Gate")
	for _, want := range []string{"🟢 Online since 14:00", "fw 1.2.0", "Door: closed", "Temperature: 21.5 °C", "Lamp: Yes"} {
		if !strings.Contains(card.text, want) {
			t.Errorf("card %q: no %q", card.text, want)
		}
	}
	for _, a := range []string{"pulse", "mode", "level", "hold"} {
		if !card.hasButton(cbDevices + "a:1:" + a) {
			t.Errorf("no action %s in %v", a, card.inlineData())
		}
	}
	if !card.hasButton(cbDevices + "m:1") {
		t.Error("the owner has no Manage")
	}

	// The home status tells the devices.
	tb.text(t, "/status")
	status := tb.expectLast(t, "📡 Devices: 1 of 1 online")
	if !status.hasButton(cbDevices + "list") {
		t.Errorf("status buttons %v", status.inlineData())
	}
	// The devices open in the message of the home and go back to it.
	tb.press(t, status.messageID, cbDevices+"list")
	if list := tb.expectLast(t, "📡 Devices"); !list.edit || lastButton(list) != cbHomePrefix+"menu" {
		t.Errorf("devices from the home: edit=%v %v", list.edit, list.inlineData())
	}
	tb.press(t, status.messageID, cbHomePrefix+"menu")
	tb.expectLast(t, "🏠 Home · ")
}

// TestDevicesButtonForOwner: the owner has 📡 Devices on the home before
// the first device (they add it there); the others once there is one.
func TestDevicesButtonForOwner(t *testing.T) {
	tb := newTestBot(t)
	onboardWithoutInverter(t, tb)
	tb.text(t, "/status")
	if tb.api.last().hasButton(cbDevices + "list") {
		t.Error("a bot without the devices offers them")
	}
	hub := withDevices(t, tb)
	hub.views = nil
	tb.text(t, "/status")
	if status := tb.api.last(); !status.hasButton(cbDevices+"list") || strings.Contains(status.text, "📡") {
		t.Errorf("the owner of a home without devices: %q %v", status.text, status.inlineData())
	}
	if got := tb.commandsFor(domain.RoleSuperuser); !slices.Contains(got, cmdDevices) {
		t.Errorf("commands = %v", got)
	}
}

func TestDevicesActions(t *testing.T) {
	tb := newTestBot(t)
	onboardWithoutInverter(t, tb)
	h := withDevices(t, tb)
	tb.text(t, "/devices")
	tb.press(t, tb.api.last().messageID, domain.CBDevice+"1")
	card := tb.api.last()

	// confirm: asked first, sent on ✅.
	tb.press(t, card.messageID, cbDevices+"a:1:pulse")
	ask := tb.expectLast(t, "Send it?")
	var send string
	for _, d := range ask.inlineData() {
		if strings.HasPrefix(d, cbDevices+"y:") {
			send = d
		}
	}
	if send == "" {
		t.Fatalf("no send button: %v", ask.inlineData())
	}
	tb.press(t, ask.messageID, send)
	tb.expectLast(t, "✅ Open / close: done\nFine")
	if a := h.lastAct(t); a.action != "pulse" || len(a.params) != 0 || a.actor != domain.RoleSuperuser {
		t.Errorf("act = %+v", a)
	}
	// The same button again is out of date.
	tb.press(t, ask.messageID, send)
	if n := len(h.acts); n != 1 {
		t.Errorf("sent %d times", n)
	}

	// With the chat's messages queued, the command goes without its
	// "sending" line first.
	tb.pace = newPacer()
	for range paceBurst {
		tb.pace.reserve(tgUser)
	}
	tb.press(t, card.messageID, cbDevices+"a:1:pulse")
	ask = tb.expectLast(t, "Send it?")
	for _, d := range ask.inlineData() {
		if strings.HasPrefix(d, cbDevices+"y:") {
			send = d
		}
	}
	before := len(tb.api.msgs)
	tb.press(t, ask.messageID, send)
	tb.expectLast(t, "✅ Open / close: done\nFine")
	for _, m := range tb.api.msgs[before:] {
		if strings.HasPrefix(m.text, "⏳") {
			t.Errorf("a sending line while the chat is busy: %q", m.text)
		}
	}
	if n := len(h.acts); n != 2 {
		t.Errorf("sent %d times", n)
	}
	tb.pace = nil

	// An enum: a button per value, sent at once (no confirm).
	tb.press(t, card.messageID, cbDevices+"a:1:mode")
	pick := tb.expectLast(t, "mode?")
	var off string
	for _, d := range pick.inlineData() {
		if strings.HasPrefix(d, cbDevices+"v:") && strings.HasSuffix(d, ":2") {
			off = d
		}
	}
	tb.press(t, pick.messageID, off)
	if a := h.lastAct(t); a.action != "mode" || a.params["mode"] != "off" {
		t.Errorf("act = %+v", a)
	}

	// A small number: buttons; the value is a number.
	tb.press(t, card.messageID, cbDevices+"a:1:level")
	pick = tb.expectLast(t, "Level?")
	if len(pick.inlineData()) != 4 { // 1, 2, 3 and cancel
		t.Errorf("level buttons %v", pick.inlineData())
	}
	tb.press(t, pick.messageID, pick.inlineData()[1])
	if a := h.lastAct(t); a.params["n"] != float64(2) {
		t.Errorf("act = %+v", a)
	}

	// A wide number is typed, checked, then sent.
	tb.press(t, card.messageID, cbDevices+"a:1:hold")
	tb.expectLast(t, "Type a number from 1 to 120 (step 1).")
	if tb.state(t) != string(stDevParam) {
		t.Fatalf("state %q", tb.state(t))
	}
	tb.text(t, "500")
	tb.expectLast(t, "doesn't fit")
	tb.text(t, "15")
	if a := h.lastAct(t); a.action != "hold" || a.params["minutes"] != float64(15) {
		t.Errorf("act = %+v", a)
	}
	if tb.state(t) != "" {
		t.Errorf("state %q after the value", tb.state(t))
	}
	tb.expectLast(t, "✅ Keep open: done")

	// Cancel while typing ends the input.
	tb.press(t, card.messageID, cbDevices+"a:1:hold")
	var cancel string
	for _, d := range tb.api.last().inlineData() {
		if strings.HasPrefix(d, cbDevices+"x:") {
			cancel = d
		}
	}
	tb.press(t, tb.api.last().messageID, cancel)
	if tb.state(t) != "" {
		t.Errorf("state %q after cancel", tb.state(t))
	}

	// Errors of the hub are told.
	h.actErr = devices.ErrNoAnswer
	tb.press(t, card.messageID, cbDevices+"a:1:mode")
	tb.press(t, tb.api.last().messageID, tb.api.last().inlineData()[0])
	tb.expectLast(t, "did not answer in time")
	h.actErr = devices.ErrOffline
	tb.press(t, card.messageID, cbDevices+"a:1:mode")
	tb.press(t, tb.api.last().messageID, tb.api.last().inlineData()[0])
	tb.expectLast(t, "The device is offline")
}

func TestDevicesManage(t *testing.T) {
	tb := newTestBot(t)
	onboardWithoutInverter(t, tb)
	h := withDevices(t, tb)
	tb.text(t, "/devices")
	list := tb.api.last()

	// Add: a bad id, a taken one, then a new one with its key.
	tb.press(t, list.messageID, cbDevices+"add")
	tb.press(t, list.messageID, cbWiFi+"mqtt")
	tb.expectLast(t, "Send the ID of the new device")
	tb.text(t, "Gate 2")
	tb.expectLast(t, "3 to 32 characters")
	tb.text(t, "gate-1")
	tb.expectLast(t, "already there")
	tb.text(t, "gate-2")
	added := tb.expectLast(t, "Device gate-2 is added")
	if !strings.Contains(added.text, "S2V5LW9mLXRoZS1kZXZpY2U=") || !added.hasButton(domain.CBDevice+"2") {
		t.Errorf("added = %q %v", added.text, added.inlineData())
	}
	if tb.state(t) != "" {
		t.Errorf("state %q", tb.state(t))
	}

	// Helpers: a toggle per action.
	tb.press(t, list.messageID, cbDevices+"m:1")
	tb.expectLast(t, "Helpers may use the ticked actions")
	tb.press(t, list.messageID, cbDevices+"h:1:pulse")
	if v, _ := h.Get(tb.user(t).ID, 1); !slices.Equal(v.Helpers, []string{"pulse"}) {
		t.Errorf("helpers %v", v.Helpers)
	}
	tb.press(t, list.messageID, cbDevices+"h:1:pulse")
	if v, _ := h.Get(tb.user(t).ID, 1); len(v.Helpers) != 0 {
		t.Errorf("helpers %v", v.Helpers)
	}

	// A new key, then the removal.
	tb.press(t, list.messageID, cbDevices+"k:1")
	tb.expectLast(t, "Give Gate a new key?")
	tb.press(t, list.messageID, cbDevices+"ky:1")
	tb.expectLast(t, "TmV3LWtleQ==")
	tb.press(t, list.messageID, cbDevices+"rm:1")
	tb.expectLast(t, "Remove Gate?")
	tb.press(t, list.messageID, cbDevices+"rmy:1")
	if _, ok := h.Get(tb.user(t).ID, 1); ok {
		t.Error("not removed")
	}
	// A device that is gone.
	tb.press(t, list.messageID, domain.CBDevice+"1")
	tb.expectLast(t, "📡 Devices of the home")
}

// fakeBroker is the broker settings: a bundled broker that is there or
// not, in use or not.
type fakeBroker struct {
	bundled, active, fail bool
	enabled, disabled     int
	own, removed          []string
	logins                map[string]int
}

func (f *fakeBroker) Bundled() bool { return f.bundled }
func (f *fakeBroker) Active() bool  { return f.active }
func (f *fakeBroker) Port() string  { return "1883" }

func (f *fakeBroker) Enable(context.Context) error {
	if f.fail {
		return devices.ErrNoBundled
	}
	f.enabled++
	return nil
}

func (f *fakeBroker) Disable(context.Context) error { f.disabled++; return nil }

func (f *fakeBroker) SetOwn(_ context.Context, address string) error {
	f.own = append(f.own, address)
	return nil
}

func (f *fakeBroker) DevicePassword(_ context.Context, id string) (string, error) {
	if !f.active {
		return "", nil
	}
	if f.logins == nil {
		f.logins = map[string]int{}
	}
	f.logins[id]++
	return "pw-" + id + "-" + strconv.Itoa(f.logins[id]), nil
}

func (f *fakeBroker) RemoveDevice(_ context.Context, id string) error {
	f.removed = append(f.removed, id)
	return nil
}

func TestDevicesBroker(t *testing.T) {
	tb := newTestBot(t)
	onboardWithoutInverter(t, tb)
	h := withDevices(t, tb)
	h.broker = ""
	fb := &fakeBroker{}
	tb.deps.Broker = fb

	tb.text(t, "/devices")
	list := tb.expectLast(t, "Broker: not set")
	tb.press(t, list.messageID, cbDevices+"broker")
	tb.press(t, list.messageID, cbDevices+"bset")
	tb.expectLast(t, "Send the address of the broker")
	tb.text(t, "http://nope")
	tb.expectLast(t, "I don't understand the address")
	if len(fb.own) != 0 {
		t.Fatalf("saved %v", fb.own)
	}
	tb.text(t, "mqtt://homebot:secret@mqtt:1883")
	tb.expectLast(t, "Saved. The bot restarts")
	if len(fb.own) != 1 || fb.own[0] != "mqtt://homebot:secret@mqtt:1883" {
		t.Errorf("saved %v", fb.own)
	}
	if !tb.restartWanted.Load() {
		t.Error("no restart asked")
	}
	// The message with the password is deleted at once.
	if !slices.Contains(tb.api.deleted, tb.nextMsg) {
		t.Errorf("deleted %v, the address was message %d", tb.api.deleted, tb.nextMsg)
	}
	for _, m := range tb.api.all() {
		if strings.Contains(m.text, "secret") {
			t.Errorf("the password was shown: %q", m.text)
		}
	}
}

func TestDevicesViewer(t *testing.T) {
	tb := newTestBot(t)
	onboardWithoutInverter(t, tb)
	h := withDevices(t, tb)
	tb.join(t, olga, tb.invite(t, domain.RoleObserver))

	tb.send(t, olga, "/devices")
	list := tb.lastTo(t, olga.id)
	if !strings.Contains(list.text, "📡 Devices of the home") || list.hasButton(cbDevices+"add") ||
		list.hasButton(cbDevices+"broker") || strings.Contains(list.text, "Broker") {
		t.Errorf("a viewer sees the owner's buttons: %q %v", list.text, list.inlineData())
	}
	tb.tap(t, olga, list.messageID, domain.CBDevice+"1")
	card := tb.lastTo(t, olga.id)
	if !strings.Contains(card.text, "Door: closed") {
		t.Fatalf("card = %q", card.text)
	}
	for _, d := range card.inlineData() {
		if strings.HasPrefix(d, cbDevices+"a:") || strings.HasPrefix(d, cbDevices+"m:") {
			t.Errorf("a viewer has %s", d)
		}
	}
	// Pressing an old action button or an owner's one is refused.
	tb.tap(t, olga, card.messageID, cbDevices+"a:1:pulse")
	tb.tap(t, olga, card.messageID, cbDevices+"rmy:1")
	if len(h.acts) != 0 || len(h.views) != 1 {
		t.Errorf("a viewer acted: %v, %d devices", h.acts, len(h.views))
	}
}

func TestDevicesHelper(t *testing.T) {
	tb := newTestBot(t)
	onboardWithoutInverter(t, tb)
	h := withDevices(t, tb)
	h.views[0].Helpers = []string{"mode"}
	tb.join(t, olga, tb.invite(t, domain.RoleAdmin))

	tb.send(t, olga, "/devices")
	tb.tap(t, olga, tb.lastTo(t, olga.id).messageID, domain.CBDevice+"1")
	card := tb.lastTo(t, olga.id)
	if !card.hasButton(cbDevices+"a:1:mode") || card.hasButton(cbDevices+"a:1:pulse") || card.hasButton(cbDevices+"m:1") {
		t.Errorf("a helper's card: %v", card.inlineData())
	}
	tb.tap(t, olga, card.messageID, cbDevices+"a:1:mode")
	pick := tb.lastTo(t, olga.id)
	tb.tap(t, olga, pick.messageID, pick.inlineData()[0])
	if a := h.lastAct(t); a.actor != domain.RoleAdmin || a.params["mode"] != "auto" {
		t.Errorf("act = %+v", a)
	}
	// The owner's pending action is not the helper's to send.
	tb.text(t, "/devices")
	tb.press(t, tb.api.last().messageID, domain.CBDevice+"1")
	tb.press(t, tb.api.last().messageID, cbDevices+"a:1:pulse")
	var send string
	for _, d := range tb.api.last().inlineData() {
		if strings.HasPrefix(d, cbDevices+"y:") {
			send = d
		}
	}
	tb.tap(t, olga, card.messageID, send)
	if n := len(h.acts); n != 1 {
		t.Errorf("%d actions sent", n)
	}
}

func TestDevicesCheck(t *testing.T) {
	tb := newTestBot(t)
	onboardWithoutInverter(t, tb)
	h := withDevices(t, tb)
	tb.text(t, "/devices")
	tb.press(t, tb.api.last().messageID, domain.CBDevice+"1")
	card := tb.api.last()
	if !card.hasButton(cbDevices + "t:1") {
		t.Fatalf("no check button: %v", card.inlineData())
	}
	tb.press(t, card.messageID, cbDevices+"t:1")
	got := tb.expectLast(t, "🩺 The device answers: 120 ms\nuptime 3 d\n\n📡 Gate")
	if !got.hasButton(cbDevices + "t:1") {
		t.Errorf("the card after the check: %v", got.inlineData())
	}
	if a := h.lastAct(t); a.action != devices.ActionPing {
		t.Errorf("act = %+v", a)
	}
	h.actErr = devices.ErrNoAnswer
	tb.press(t, card.messageID, cbDevices+"t:1")
	tb.expectLast(t, "No answer in 10 s")

	// A viewer has no check.
	tb.join(t, olga, tb.invite(t, domain.RoleObserver))
	tb.send(t, olga, "/devices")
	tb.tap(t, olga, tb.lastTo(t, olga.id).messageID, domain.CBDevice+"1")
	if tb.lastTo(t, olga.id).hasButton(cbDevices + "t:1") {
		t.Error("a viewer may check")
	}
}

// TestDevicesBundled: the devices are turned on and off from the chat with
// the bundled broker, which gives each device its login.
func TestDevicesBundled(t *testing.T) {
	tb := newTestBot(t)
	onboardWithoutInverter(t, tb)
	h := withDevices(t, tb)
	h.broker = ""
	fb := &fakeBroker{bundled: true, fail: true}
	tb.deps.Broker = fb

	tb.text(t, "/devices")
	list := tb.expectLast(t, "Devices are off: turn them on")
	tb.press(t, list.messageID, cbDevices+"on")
	tb.expectLast(t, "The built-in broker does not answer")
	if tb.restartWanted.Load() {
		t.Error("a restart after a failure")
	}
	fb.fail = false
	tb.press(t, list.messageID, cbDevices+"on")
	tb.expectLast(t, "Devices are on")
	if fb.enabled != 1 || !tb.restartWanted.Load() {
		t.Errorf("enabled %d, restart %v", fb.enabled, tb.restartWanted.Load())
	}

	// After the restart: the bundled broker is in use.
	tb.restartWanted.Store(false)
	fb.active, h.broker = true, "homebot@127.0.0.1:1883"
	tb.text(t, "/devices")
	list = tb.expectLast(t, "Broker: built-in broker · connected")
	if list.hasButton(cbDevices + "on") {
		t.Error("turn on offered while on")
	}
	tb.press(t, list.messageID, cbDevices+"broker")
	tb.expectLast(t, "port 1883")
	tb.press(t, list.messageID, cbDevices+"add")
	tb.press(t, list.messageID, cbWiFi+"mqtt")
	tb.text(t, "gate-2")
	added := tb.expectLast(t, "Device gate-2 is added")
	if !strings.Contains(added.text, "user gate-2, password:\n\npw-gate-2-1") || !strings.Contains(added.text, "port 1883") {
		t.Errorf("added %q", added.text)
	}
	tb.press(t, list.messageID, cbDevices+"ky:1")
	if m := tb.expectLast(t, "TmV3LWtleQ=="); !strings.Contains(m.text, "pw-gate-1-1") {
		t.Errorf("new key %q", m.text)
	}
	tb.press(t, list.messageID, cbDevices+"rmy:2")
	if !slices.Equal(fb.removed, []string{"gate-2"}) {
		t.Errorf("removed logins %v", fb.removed)
	}

	// Off: the bundled broker lets nobody in.
	tb.press(t, list.messageID, cbDevices+"boff")
	tb.expectLast(t, "Switch the devices off?")
	tb.press(t, list.messageID, cbDevices+"boffy")
	tb.expectLast(t, "Saved. The bot restarts")
	if fb.disabled != 1 || len(fb.own) != 0 || !tb.restartWanted.Load() {
		t.Errorf("disabled %d, own %v", fb.disabled, fb.own)
	}
}

// TestDevicesOwnBrokerLogin: with the owner's broker the device's login is
// theirs to make.
func TestDevicesOwnBrokerLogin(t *testing.T) {
	tb := newTestBot(t)
	onboardWithoutInverter(t, tb)
	withDevices(t, tb)
	tb.deps.Broker = &fakeBroker{bundled: true}
	tb.text(t, "/devices")
	list := tb.api.last()
	if list.hasButton(cbDevices + "on") {
		t.Error("turn on offered with the owner's broker set")
	}
	tb.press(t, list.messageID, cbDevices+"add")
	tb.press(t, list.messageID, cbWiFi+"mqtt")
	tb.text(t, "gate-2")
	if m := tb.expectLast(t, "login with the user gate-2 in your broker"); strings.Contains(m.text, "password") {
		t.Errorf("added %q", m.text)
	}
}

// TestDevicesPages: a home of many devices gets its list page by page,
// so the keyboard stays within Telegram's limits; a device card leads back
// to its page.
func TestDevicesPages(t *testing.T) {
	tb := newTestBot(t)
	onboardWithoutInverter(t, tb)
	h := withDevices(t, tb)
	first := h.views[0]
	for i := 2; i <= 45; i++ {
		v := first
		v.ID, v.DeviceID = int64(i), "gate-"+strconv.Itoa(i)
		v.Online = i%2 == 0
		h.views = append(h.views, v)
	}

	tb.text(t, "/devices")
	list := tb.expectLast(t, "Page 1 of 3 · 45 devices, 23 online")
	buttons := list.inlineButtons()
	if len(buttons) > 30 || !list.hasButton(cbDevices+"list:1") || list.hasButton(cbDevices+"list:-1") {
		t.Fatalf("%d buttons: %v", len(buttons), buttons)
	}
	tb.press(t, list.messageID, cbDevices+"list:2")
	last := tb.expectLast(t, "Page 3 of 3")
	if !last.hasButton(domain.CBDevice+"45") || last.hasButton(domain.CBDevice+"1") || last.hasButton(cbDevices+"list:3") {
		t.Fatalf("the last page: %v", last.inlineButtons())
	}
	tb.press(t, list.messageID, domain.CBDevice+"45")
	if card := tb.expectLast(t, ""); !card.hasButton(cbDevices + "list:2") {
		t.Errorf("the card does not lead back to its page: %v", card.inlineButtons())
	}
}
