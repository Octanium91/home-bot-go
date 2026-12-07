//go:build loadtest

package simmqtt

import (
	"context"
	"encoding/json"
	"errors"
	"math/rand/v2"
	"net"
	"testing"
	"time"

	"github.com/Octanium91/home-bot-go/internal/devices"
)

var allSpecs = []Spec{
	{ID: "relay-1", Class: ClassRelay},
	{ID: "sensor-1", Class: ClassSensor},
	{ID: "boiler-1", Class: ClassBoiler},
	{ID: "bad-flood", Class: ClassBad, Bad: BadFlood},
	{ID: "bad-wrongkey", Class: ClassBad, Bad: BadWrongKey},
	{ID: "bad-oversize", Class: ClassBad, Bad: BadOversize},
	{ID: "bad-foreign", Class: ClassBad, Bad: BadForeignResult},
	{ID: "bad-storm", Class: ClassBad, Bad: BadNotifyStorm},
}

func TestManifestsParse(t *testing.T) {
	for _, s := range allSpecs {
		m, err := newModel(s)
		if err != nil {
			t.Fatalf("%s: %v", s.ID, err)
		}
		body, err := json.Marshal(m.manifest())
		if err != nil {
			t.Fatal(err)
		}
		man, err := devices.ParseManifest(body)
		if err != nil {
			t.Fatalf("%s: %v\n%s", s.ID, err, body)
		}
		// Every state the device publishes is in its manifest.
		var st map[string]any
		if err := json.Unmarshal(m.state(), &st); err != nil {
			t.Fatal(err)
		}
		delete(st, "v")
		if len(st) != len(man.States) {
			t.Errorf("%s: state %v, manifest states %d", s.ID, st, len(man.States))
		}
		for _, d := range man.States {
			if _, ok := st[d.ID]; !ok {
				t.Errorf("%s: state %s missing", s.ID, d.ID)
			}
		}
	}
}

func TestRelayManifestShape(t *testing.T) {
	m, _ := newModel(Spec{ID: "relay-1", Class: ClassRelay})
	man := m.manifest()
	if len(man.States) != 2 || len(man.Actions) != 3 || len(man.Notifications) != 1 {
		t.Fatalf("states %d actions %d notifications %d", len(man.States), len(man.Actions), len(man.Notifications))
	}
	confirms, params := 0, 0
	for _, a := range man.Actions {
		if a.Confirm {
			confirms++
		}
		params += len(a.Params)
	}
	if confirms != 1 || params != 2 {
		t.Fatalf("confirms %d params %d", confirms, params)
	}
}

func TestBadSpec(t *testing.T) {
	for _, s := range []Spec{{ID: "x-1", Class: "lamp"}, {ID: "x-1", Class: ClassBad, Bad: "noisy"}} {
		if _, err := newModel(s); err == nil {
			t.Errorf("%+v taken", s)
		}
	}
}

func TestSignedOpens(t *testing.T) {
	key, _ := devices.NewKey()
	for _, kind := range []string{devices.KindManifest, devices.KindState, devices.KindResult, devices.KindNotify, devices.KindPing} {
		topic := devices.Topic("relay-1", kind)
		body := []byte(`{"v":1}`)
		got, ok := devices.Open(key, topic, devices.Sign(key, topic, body))
		if !ok || string(got) != string(body) {
			t.Errorf("%s: does not open", kind)
		}
		if _, ok := devices.Open(wrongKey(key), topic, devices.Sign(key, topic, body)); ok {
			t.Errorf("%s: opens with the wrong key", kind)
		}
		if _, ok := devices.Open(key, topic, devices.Sign(wrongKey(key), topic, body)); ok {
			t.Errorf("%s: the wrong key's message opens", kind)
		}
	}
}

func TestUnanswered(t *testing.T) {
	const n = 20000
	for _, seed := range []uint64{0, 1, 42, 1 << 40} {
		dropped := 0
		for i := uint64(0); i < n; i++ {
			if Unanswered(seed, i) != Unanswered(seed, i) {
				t.Fatal("not deterministic")
			}
			if Unanswered(seed, i) {
				dropped++
			}
		}
		if pct := float64(dropped) * 100 / n; pct < 1.5 || pct > 2.5 {
			t.Errorf("seed %d: %.2f%% unanswered", seed, pct)
		}
	}
	same := 0
	for i := uint64(0); i < 1000; i++ {
		if Unanswered(1, i) == Unanswered(2, i) {
			same++
		}
	}
	if same == 1000 {
		t.Error("the seed changes nothing")
	}
}

func TestOversize(t *testing.T) {
	key, _ := devices.NewKey()
	for i, kind := range []string{devices.KindState, devices.KindNotify, devices.KindResult} {
		body := OversizeBody(kind, i)
		if len(body) <= devices.MaxMessageBytes {
			t.Errorf("%s: %d bytes, not over %d", kind, len(body), devices.MaxMessageBytes)
		}
		if !json.Valid(body) {
			t.Errorf("%s: not JSON", kind)
		}
		topic := devices.Topic("bad-oversize", kind)
		got, ok := devices.Open(key, topic, devices.Sign(key, topic, body))
		if !ok || len(got) <= devices.MaxMessageBytes {
			t.Errorf("%s: signed body does not open over the limit", kind)
		}
	}
}

func TestFloodSequence(t *testing.T) {
	m, _ := newModel(Spec{ID: "bad-flood", Class: ClassBad, Bad: BadFlood})
	for i := int64(1); i <= 100; i++ {
		body := m.nextSeq()
		if got := seqOf(body); got != i {
			t.Fatalf("seq %d, want %d", got, i)
		}
	}
	if seqOf(m.state()) != 100 {
		t.Fatal("the periodic state lost the sequence")
	}
}

func TestBoilerGrid(t *testing.T) {
	m, _ := newModel(Spec{ID: "boiler-1", Class: ClassBoiler})
	if !m.heating() {
		t.Fatal("starts off")
	}
	if m.grid(true) {
		t.Fatal("switched on a grid it had")
	}
	if !m.grid(false) || m.heating() {
		t.Fatal("not off without the grid")
	}
	if m.grid(false) {
		t.Fatal("switched twice")
	}
	if !m.grid(true) || !m.heating() {
		t.Fatal("not on with the grid back")
	}
	if _, changed, _ := m.act("power", map[string]any{"on": false}); !changed || m.heating() {
		t.Fatal("power off")
	}
	if m.grid(false) {
		t.Fatal("switched while off")
	}
	if res, changed, _ := m.act("power", map[string]any{"on": true}); !res.OK || m.heating() || !changed {
		t.Fatalf("power on without the grid: %+v", res)
	}
}

func TestRelayActions(t *testing.T) {
	m, _ := newModel(Spec{ID: "relay-1", Class: ClassRelay})
	if res, changed, _ := m.act("toggle", nil); !res.OK || !changed || !m.relay {
		t.Fatal("toggle")
	}
	res, changed, a := m.act("door", map[string]any{"to": "open"})
	if !res.OK || !changed || m.door != "open" || a.notify != "opened" {
		t.Fatalf("door: %+v %+v", res, a)
	}
	m.relay = false
	if res, changed, a := m.act("pulse", map[string]any{"seconds": 2.0}); !res.OK || !changed || a.revert == 0 {
		t.Fatalf("pulse: %+v", res)
	}
	if !m.revert() || m.relay {
		t.Fatal("revert")
	}
	if res, _, _ := m.act(devices.ActionPing, map[string]any{}); !res.OK {
		t.Fatal("ping")
	}
	if res, _, _ := m.act("nope", nil); res.OK {
		t.Fatal("unknown action ok")
	}
}

func TestSensorTicks(t *testing.T) {
	m, _ := newModel(Spec{ID: "sensor-1", Class: ClassSensor, Seed: 7})
	first := string(m.state())
	r := rand.New(rand.NewPCG(7, 7))
	changed := false
	for range 5 {
		m.tick(r)
		if string(m.state()) != first {
			changed = true
		}
	}
	if !changed {
		t.Fatal("the values do not change")
	}
}

func TestStartFails(t *testing.T) {
	key, _ := devices.NewKey()
	if _, err := Start(context.Background(), Spec{ID: "-x", Class: ClassRelay, Key: key, Broker: "tcp://127.0.0.1:1"}); !errors.Is(err, ErrSpec) {
		t.Fatalf("a bad id: %v", err)
	}
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := l.Addr().String()
	l.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if _, err := Start(ctx, Spec{ID: "relay-1", Class: ClassRelay, Key: key, Broker: "tcp://" + addr}); err == nil {
		t.Fatal("started without a broker")
	}
}
