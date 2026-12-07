//go:build loadtest

// Package simmqtt is the 30 own devices of the load test that speak the
// bot's MQTT protocol (docs/LOADTEST.md, section 5.3; docs/DEVICES.md):
// gates and relays, sensors, boilers that follow the state of the home,
// and the bad citizens of event E7. Each device is one Paho client with its
// own login of the bundled broker (user = device id) and its own key.
package simmqtt

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"sync"
	"time"

	mqtt "github.com/eclipse/paho.mqtt.golang"

	"github.com/Octanium91/home-bot-go/internal/devices"
)

// Class is what a device is.
type Class string

// The classes of 5.3.
const (
	// ClassRelay is a gate or a relay: 2 states, 3 actions, 1 notification.
	ClassRelay Class = "relay"
	// ClassSensor publishes 4 numbers every 5 s and has no actions.
	ClassSensor Class = "sensor"
	// ClassBoiler switches its heating off while the home has no grid.
	ClassBoiler Class = "boiler"
	// ClassBad is quiet like a small relay until Trigger.
	ClassBad Class = "bad"
)

// Bad is what a bad citizen does when triggered.
type Bad string

// The bad citizens of 5.3 and E7.
const (
	// BadFlood publishes 50 states a second, each with a sequence number.
	BadFlood Bad = "flood"
	// BadWrongKey signs with a wrong key (and sends every third state
	// unsigned); it verifies commands with that key too, so it ignores
	// the bot's commands meanwhile.
	BadWrongKey Bad = "wrongkey"
	// BadOversize sends states, notifications and results over
	// devices.MaxMessageBytes, signed correctly.
	BadOversize Bad = "oversize"
	// BadForeignResult publishes results with random req ids.
	BadForeignResult Bad = "foreign_result"
	// BadNotifyStorm sends 10 notifications a second (the bot keeps 6 a
	// minute).
	BadNotifyStorm Bad = "notify_storm"
)

// Rates and timings of the devices.
const (
	// RelayEvery, BoilerEvery and QuietEvery: the state is published on
	// change and at least this often.
	RelayEvery  = 60 * time.Second
	BoilerEvery = 60 * time.Second
	QuietEvery  = 60 * time.Second
	// SensorEvery is how often a sensor publishes.
	SensorEvery = 5 * time.Second
	// PingEvery is how often a device pings the bot (also once after
	// every connection).
	PingEvery = 60 * time.Second
	// AnswerMin and AnswerMax bound how long a command takes.
	AnswerMin = 50 * time.Millisecond
	AnswerMax = 500 * time.Millisecond
	// NoAnswerPct is the share of commands never answered.
	NoAnswerPct = 2
	// FloodEvery is the interval of the flood (50 a second).
	FloodEvery = 20 * time.Millisecond
	// StormEvery is the interval of the notification storm (10 a second).
	StormEvery = 100 * time.Millisecond
	// ForeignEvery is the interval of the foreign results (5 a second).
	ForeignEvery = 200 * time.Millisecond
	// BadEvery is the interval of the wrong-key and oversize messages.
	BadEvery = time.Second

	connectTimeout = 30 * time.Second
	publishTimeout = 10 * time.Second
	seenReqs       = 16
)

// Spec is one device of the fleet.
type Spec struct {
	// ID is the device id (devices.ValidID) and its MQTT user and client id.
	ID    string
	Class Class
	// Bad is what a ClassBad device does when triggered.
	Bad Bad
	// Key is the device key the bot gave (devices.DecodeKey of what the
	// chat showed).
	Key []byte
	// Password is its login in the bundled broker.
	Password string
	// Broker is the address, e.g. "tcp://127.0.0.1:18831".
	Broker string
	// Seed makes the answer times, the unanswered commands and the sensor
	// values repeatable.
	Seed uint64
}

// Command is a command the device received (its signature verified).
type Command struct {
	At     time.Time
	Req    string
	Action string
	Params map[string]any
	// Ignored is why it was not done: "expired", "future", "repeat";
	// empty when it was taken.
	Ignored string
	// Dropped: taken, and left unanswered on purpose (NoAnswerPct).
	Dropped    bool
	Answered   bool
	AnsweredAt time.Time
	OK         bool
}

// HomeSeen is one message on homebot/home/state.
type HomeSeen struct {
	At   time.Time
	Size int
	// TS is the "ts" of the message (unix seconds).
	TS        int64
	Grid      *bool
	Inverters int
	// Bad: it did not parse as devices.HomeState.
	Bad bool
}

// Switch is a boiler switching its heating because of the grid.
type Switch struct {
	// At is when the home state arrived and the heating switched (the
	// new state is published right after).
	At time.Time
	// Grid is the grid the home state told.
	Grid bool
	// Heating is the heating after the switch.
	Heating bool
	// HomeTS is the "ts" of the home state that caused it.
	HomeTS int64
	// Published is when the new state was handed to the client (zero if
	// the publish failed).
	Published time.Time
}

// Stats is a snapshot of what a device did and saw.
type Stats struct {
	ID        string
	Class     Class
	Bad       Bad
	Connected bool
	// Connects counts successful connections; Reconnects those after the
	// first.
	Connects   int
	Reconnects int
	Commands   []Command
	// BadSignatures counts messages on cmd and pong that did not verify
	// with the key the device uses at the time.
	BadSignatures int
	StatesSent    int
	// LastState is the body (the JSON, without the signature) of the last
	// state published, LastStateAt when.
	LastState   []byte
	LastStateAt time.Time
	// Seq is the sequence number of the last state (bad devices).
	Seq          int64
	NotifiesSent int
	ResultsSent  int
	PingsSent    int
	Pongs        int
	// LastProblem is the "problem" of the last pong.
	LastProblem string
	HomeStates  []HomeSeen
	// Switches are a boiler's switches by the grid.
	Switches []Switch
	// Heating is a boiler's heating now.
	Heating bool
	// Triggers counts the events of a bad citizen; BadSent the messages
	// it sent misbehaving.
	Triggers      int
	BadSent       int
	PublishErrors int
	LastError     string
}

// Device is one simulated device.
type Device struct {
	spec   Spec
	client mqtt.Client
	ctx    context.Context
	cancel context.CancelFunc
	once   sync.Once
	// wgMu guards closing and the Add of wg: no goroutine starts once
	// Close waits for them.
	wgMu    sync.Mutex
	closing bool
	wg      sync.WaitGroup

	// pubMu orders the state publishes: LastState is the one handed to
	// the client last.
	pubMu sync.Mutex

	mu    sync.Mutex
	rng   *rand.Rand
	st    Stats
	m     *model
	seen  []string
	ncmd  uint64
	nping int
	wrong bool
	first chan struct{}
}

// ErrSpec is a Spec Start does not take.
var ErrSpec = errors.New("simmqtt: bad spec")

// Start connects the device and runs it until ctx is done or Close: a last
// will "offline" (retained) on its status topic, then "online" (retained),
// its signed manifest (retained), its first state and a ping, after every
// connection. It returns an error when the first connection fails (the
// broker is down or refuses the login); later the client reconnects by
// itself.
func Start(ctx context.Context, s Spec) (*Device, error) {
	if !devices.ValidID(s.ID) || len(s.Key) != devices.KeySize || s.Broker == "" {
		return nil, fmt.Errorf("%w: id %q, key of %d bytes, broker %q", ErrSpec, s.ID, len(s.Key), s.Broker)
	}
	m, err := newModel(s)
	if err != nil {
		return nil, err
	}
	dctx, cancel := context.WithCancel(ctx)
	d := &Device{
		spec: s, ctx: dctx, cancel: cancel, m: m,
		rng:   rand.New(rand.NewPCG(s.Seed, s.Seed^0x9e3779b97f4a7c15)),
		st:    Stats{ID: s.ID, Class: s.Class, Bad: s.Bad},
		first: make(chan struct{}),
	}
	d.st.Heating = m.heating()
	opts := mqtt.NewClientOptions().
		AddBroker(s.Broker).
		SetClientID(s.ID).
		SetUsername(s.ID).
		SetPassword(s.Password).
		SetCleanSession(true).
		SetKeepAlive(30*time.Second).
		SetConnectTimeout(10*time.Second).
		SetWriteTimeout(publishTimeout).
		SetAutoReconnect(true).
		SetConnectRetry(false).
		SetMaxReconnectInterval(10*time.Second).
		SetWill(devices.Topic(s.ID, devices.KindStatus), devices.StatusOffline, 1, true).
		SetOnConnectHandler(d.connected).
		SetConnectionLostHandler(d.lost)
	d.client = mqtt.NewClient(opts)
	t := d.client.Connect()
	cctx, ccancel := context.WithTimeout(ctx, connectTimeout)
	defer ccancel()
	select {
	case <-t.Done():
	case <-cctx.Done():
		cancel()
		d.client.Disconnect(0)
		return nil, fmt.Errorf("simmqtt: %s: connect: %w", s.ID, cctx.Err())
	}
	if err := t.Error(); err != nil {
		cancel()
		return nil, fmt.Errorf("simmqtt: %s: connect: %w", s.ID, err)
	}
	// The first round of messages is out before Start returns.
	select {
	case <-d.first:
	case <-cctx.Done():
	}
	d.async(d.loop)
	go func() {
		<-dctx.Done()
		d.Close()
	}()
	return d, nil
}

// ID returns the device id.
func (d *Device) ID() string { return d.spec.ID }

// Spec returns what the device was started with.
func (d *Device) Spec() Spec { return d.spec }

// Close publishes "offline" (retained) and disconnects; the last will is
// not sent then. It waits for the device's goroutines.
func (d *Device) Close() {
	d.once.Do(func() {
		d.wgMu.Lock()
		d.closing = true
		d.wgMu.Unlock()
		d.cancel()
		if d.client.IsConnectionOpen() {
			t := d.client.Publish(devices.Topic(d.spec.ID, devices.KindStatus), 1, true, devices.StatusOffline)
			t.WaitTimeout(2 * time.Second)
		}
		d.client.Disconnect(500)
		d.wg.Wait()
		d.mu.Lock()
		d.st.Connected = false
		d.mu.Unlock()
	})
}

// Stats returns a snapshot.
func (d *Device) Stats() Stats {
	d.mu.Lock()
	defer d.mu.Unlock()
	s := d.st
	s.Commands = make([]Command, len(d.st.Commands))
	for i, c := range d.st.Commands {
		c.Params = cloneMap(c.Params)
		s.Commands[i] = c
	}
	s.LastState = append([]byte(nil), d.st.LastState...)
	s.HomeStates = append([]HomeSeen(nil), d.st.HomeStates...)
	s.Switches = append([]Switch(nil), d.st.Switches...)
	return s
}

func cloneMap(m map[string]any) map[string]any {
	if m == nil {
		return nil
	}
	out := make(map[string]any, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}

// connected runs after every connection (in a goroutine of Paho's): it
// subscribes and publishes the first round in a goroutine of its own, as
// waiting on a token in a handler may block the client.
func (d *Device) connected(c mqtt.Client) {
	d.mu.Lock()
	d.st.Connected = true
	d.st.Connects++
	if d.st.Connects > 1 {
		d.st.Reconnects++
	}
	d.mu.Unlock()
	d.async(func() {
		id := d.spec.ID
		t := c.SubscribeMultiple(map[string]byte{
			devices.Topic(id, devices.KindCmd):  1,
			devices.Topic(id, devices.KindPong): 1,
			devices.TopicHomeState:              1,
			devices.TopicBotStatus:              1,
		}, d.message)
		if !t.WaitTimeout(publishTimeout) || t.Error() != nil {
			d.failed(fmt.Errorf("subscribe: %v", t.Error()))
		}
		d.publishAll()
		d.ping()
		select {
		case <-d.first:
		default:
			close(d.first)
		}
	})
}

func (d *Device) lost(_ mqtt.Client, err error) {
	d.mu.Lock()
	d.st.Connected = false
	if err != nil {
		d.st.LastError = err.Error()
	}
	d.mu.Unlock()
}

func (d *Device) failed(err error) {
	d.mu.Lock()
	d.st.PublishErrors++
	d.st.LastError = err.Error()
	d.mu.Unlock()
}

// key is the key the device signs and verifies with now.
func (d *Device) key() []byte {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.wrong {
		return wrongKey(d.spec.Key)
	}
	return d.spec.Key
}

// wrongKey is the key of the wrong-key device: not the bot's.
func wrongKey(k []byte) []byte {
	s := sha256.Sum256(append([]byte("simmqtt wrong key\n"), k...))
	return s[:]
}

// send publishes payload at QoS 1 and waits for it.
func (d *Device) send(topic string, retain bool, payload []byte) error {
	return d.wait(d.client.Publish(topic, 1, retain, payload))
}

func (d *Device) wait(t mqtt.Token) error {
	if !t.WaitTimeout(publishTimeout) {
		err := errors.New("publish timed out")
		d.failed(err)
		return err
	}
	if err := t.Error(); err != nil {
		d.failed(err)
		return err
	}
	return nil
}

// signed publishes body signed on the device's topic of kind.
func (d *Device) signed(kind string, retain bool, body []byte) error {
	topic := devices.Topic(d.spec.ID, kind)
	return d.send(topic, retain, devices.Sign(d.key(), topic, body))
}

// publishAll publishes "online", the manifest and the state.
func (d *Device) publishAll() {
	_ = d.send(devices.Topic(d.spec.ID, devices.KindStatus), true, []byte(devices.StatusOnline))
	if body, err := json.Marshal(d.m.manifest()); err == nil {
		_ = d.signed(devices.KindManifest, true, body)
	}
	_ = d.publishState(nil)
}

// publishState publishes the state (body nil: the model's now). The
// publishes are ordered: LastState is the body handed to the client last.
func (d *Device) publishState(body []byte) error {
	d.pubMu.Lock()
	if body == nil {
		d.mu.Lock()
		body = d.m.state()
		d.mu.Unlock()
	}
	topic := devices.Topic(d.spec.ID, devices.KindState)
	t := d.client.Publish(topic, 1, true, devices.Sign(d.key(), topic, body))
	now := time.Now()
	d.mu.Lock()
	d.st.StatesSent++
	d.st.LastState, d.st.LastStateAt = body, now
	d.st.Seq = seqOf(body)
	d.st.Heating = d.m.heating()
	d.mu.Unlock()
	d.pubMu.Unlock()
	return d.wait(t)
}

func seqOf(body []byte) int64 {
	var v struct {
		Seq int64 `json:"seq"`
	}
	_ = json.Unmarshal(body, &v)
	return v.Seq
}

func (d *Device) ping() {
	d.mu.Lock()
	d.nping++
	req := fmt.Sprintf("p%d", d.nping)
	d.mu.Unlock()
	body, _ := json.Marshal(devices.Ping{V: devices.Version, Req: req})
	if d.signed(devices.KindPing, false, body) == nil {
		d.mu.Lock()
		d.st.PingsSent++
		d.mu.Unlock()
	}
}

// loop publishes the state on the device's rhythm and pings the bot.
func (d *Device) loop() {
	every := d.m.every()
	tick := time.NewTicker(every)
	defer tick.Stop()
	ping := time.NewTicker(PingEvery)
	defer ping.Stop()
	for {
		select {
		case <-d.ctx.Done():
			return
		case <-tick.C:
			d.mu.Lock()
			d.m.tick(d.rng)
			d.mu.Unlock()
			_ = d.publishState(nil)
		case <-ping.C:
			d.ping()
		}
	}
}

// message handles a message of a subscription. Paho calls the handlers
// one at a time in the order received (OrderMatters), so this never waits
// on the broker: whatever publishes runs in a goroutine.
func (d *Device) message(_ mqtt.Client, m mqtt.Message) {
	now := time.Now()
	topic, payload := m.Topic(), m.Payload()
	switch topic {
	case devices.TopicBotStatus:
		if string(payload) == devices.StatusOnline {
			d.async(d.publishAll)
		}
	case devices.TopicHomeState:
		d.home(now, payload)
	case devices.Topic(d.spec.ID, devices.KindPong):
		body, ok := devices.Open(d.key(), topic, payload)
		var p devices.Pong
		d.mu.Lock()
		if !ok || json.Unmarshal(body, &p) != nil {
			d.st.BadSignatures++
		} else {
			d.st.Pongs++
			d.st.LastProblem = p.Problem
		}
		d.mu.Unlock()
	case devices.Topic(d.spec.ID, devices.KindCmd):
		d.command(now, topic, payload)
	}
}

// async runs f in a goroutine Close waits for; none starts once Close
// began.
func (d *Device) async(f func()) {
	d.wgMu.Lock()
	defer d.wgMu.Unlock()
	if d.closing {
		return
	}
	d.wg.Add(1)
	go func() {
		defer d.wg.Done()
		f()
	}()
}

// home records a home state; a boiler switches by its grid.
func (d *Device) home(now time.Time, payload []byte) {
	seen := HomeSeen{At: now, Size: len(payload)}
	var hs devices.HomeState
	if len(payload) == 0 {
		return // a retained message cleared
	}
	if err := json.Unmarshal(payload, &hs); err != nil {
		seen.Bad = true
	} else {
		seen.TS, seen.Grid, seen.Inverters = hs.TS, hs.Grid, len(hs.Inverters)
	}
	d.mu.Lock()
	d.st.HomeStates = append(d.st.HomeStates, seen)
	switched := false
	if !seen.Bad && seen.Grid != nil {
		switched = d.m.grid(*seen.Grid)
	}
	idx := -1
	if switched {
		d.st.Switches = append(d.st.Switches, Switch{At: now, Grid: *seen.Grid, Heating: d.m.heating(), HomeTS: seen.TS})
		idx = len(d.st.Switches) - 1
	}
	d.mu.Unlock()
	if !switched {
		return
	}
	d.async(func() {
		if d.publishState(nil) == nil {
			d.mu.Lock()
			d.st.Switches[idx].Published = time.Now()
			d.mu.Unlock()
		}
	})
}

// command checks and records a command and answers it after AnswerMin to
// AnswerMax, unless it is one of the NoAnswerPct.
func (d *Device) command(now time.Time, topic string, payload []byte) {
	body, ok := devices.Open(d.key(), topic, payload)
	var c devices.Command
	if !ok || json.Unmarshal(body, &c) != nil || c.Req == "" {
		d.mu.Lock()
		d.st.BadSignatures++
		d.mu.Unlock()
		return
	}
	rec := Command{At: now, Req: c.Req, Action: c.Action, Params: c.Params}
	switch {
	case now.Unix() > c.Exp:
		rec.Ignored = "expired"
	case c.TS > now.Unix()+60:
		rec.Ignored = "future"
	}
	d.mu.Lock()
	if rec.Ignored == "" {
		for _, r := range d.seen {
			if r == c.Req {
				rec.Ignored = "repeat"
			}
		}
	}
	if rec.Ignored == "" {
		d.seen = append(d.seen, c.Req)
		if len(d.seen) > seenReqs {
			d.seen = d.seen[len(d.seen)-seenReqs:]
		}
		rec.Dropped = Unanswered(d.spec.Seed, d.ncmd)
		d.ncmd++
	}
	d.st.Commands = append(d.st.Commands, rec)
	idx := len(d.st.Commands) - 1
	delay := AnswerMin + time.Duration(d.rng.Int64N(int64(AnswerMax-AnswerMin)+1))
	d.mu.Unlock()
	if rec.Ignored != "" || rec.Dropped {
		return
	}
	d.async(func() {
		t := time.NewTimer(delay)
		defer t.Stop()
		select {
		case <-d.ctx.Done():
			return
		case <-t.C:
		}
		d.answer(idx, c)
	})
}

// answer does the command, publishes its result and then the new state.
func (d *Device) answer(idx int, c devices.Command) {
	d.mu.Lock()
	res, changed, after := d.m.act(c.Action, c.Params)
	d.mu.Unlock()
	res.V, res.Req = devices.Version, c.Req
	body, _ := json.Marshal(res)
	if d.signed(devices.KindResult, false, body) == nil {
		d.mu.Lock()
		d.st.ResultsSent++
		d.st.Commands[idx].Answered = true
		d.st.Commands[idx].AnsweredAt = time.Now()
		d.st.Commands[idx].OK = res.OK
		d.mu.Unlock()
	}
	if changed {
		_ = d.publishState(nil)
	}
	if after.notify != "" {
		d.notify(after.notify, after.text)
	}
	if after.revert > 0 {
		d.async(func() {
			t := time.NewTimer(after.revert)
			defer t.Stop()
			select {
			case <-d.ctx.Done():
				return
			case <-t.C:
			}
			d.mu.Lock()
			changed := d.m.revert()
			d.mu.Unlock()
			if changed {
				_ = d.publishState(nil)
			}
		})
	}
}

func (d *Device) notify(id, text string) {
	body, _ := json.Marshal(devices.Notification{V: devices.Version, ID: id, Text: text})
	if d.signed(devices.KindNotify, false, body) == nil {
		d.mu.Lock()
		d.st.NotifiesSent++
		d.mu.Unlock()
	}
}

// Unanswered reports whether the n-th command taken (from 0) of a device
// with seed is left unanswered: NoAnswerPct of them, the same ones for the
// same seed.
func Unanswered(seed, n uint64) bool {
	return splitmix(seed^(n+1)*0x9e3779b97f4a7c15)%100 < NoAnswerPct
}

func splitmix(x uint64) uint64 {
	x += 0x9e3779b97f4a7c15
	x = (x ^ (x >> 30)) * 0xbf58476d1ce4e5b9
	x = (x ^ (x >> 27)) * 0x94d049bb133111eb
	return x ^ (x >> 31)
}
