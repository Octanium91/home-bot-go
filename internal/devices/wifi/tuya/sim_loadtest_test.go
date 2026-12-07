//go:build loadtest

package tuya

import (
	"context"
	"errors"
	"net"
	"reflect"
	"testing"
	"time"

	"github.com/Octanium91/home-bot-go/internal/devices"
	"github.com/Octanium91/home-bot-go/internal/devices/wifi"
	"github.com/Octanium91/home-bot-go/internal/loadtest/simnet"
)

const (
	simTestID  = "bf1234567890abcdefgh"
	simTestKey = "0123456789abcdef"
)

func newTestSim(t *testing.T, version, kind string, gangs int, changing bool) *Sim {
	t.Helper()
	s, err := NewSim(SimOptions{
		Name: "tuya-test", ID: simTestID, Host: "127.0.0.1", Port: -1, Version: version,
		Key: simTestKey, Kind: kind, Gangs: gangs, Changing: changing,
		Behaviour: simnet.NewBehaviour(nil),
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

func simCtx(t *testing.T, d time.Duration) context.Context {
	ctx, cancel := context.WithTimeout(context.Background(), d)
	t.Cleanup(cancel)
	return ctx
}

func simCounts(s *Sim) (int, []simnet.Act) {
	reads, acts, _ := s.Stats().Snapshot()
	return len(reads), acts
}

// TestSimReadAct: the driver reads and controls every kind at every
// version, with the seeded config and without a mapping.
func TestSimReadAct(t *testing.T) {
	type tc struct {
		kind   string
		gangs  int
		action string
		params map[string]any
		state  string
		want   any
	}
	cases := []tc{
		{"plug", 0, "turn_off", nil, "on", false},
		{"switch", 1, "turn_off", nil, "on", false},
		{"switch", 3, "turn_on_2", nil, "on_2", true},
		{"dimmer", 0, "set_brightness", map[string]any{"brightness": float64(40)}, "brightness", float64(40)},
	}
	for _, v := range []string{"3.1", "3.3", "3.4", "3.5"} {
		for _, c := range cases {
			for _, seeded := range []bool{true, false} {
				name := v + "/" + c.kind
				if c.gangs > 1 {
					name += "3"
				}
				if !seeded {
					name += "/nomapping"
				}
				t.Run(name, func(t *testing.T) {
					s := newTestSim(t, v, c.kind, c.gangs, false)
					cfg := s.Config()
					if !seeded {
						cfg = devices.Config{Brand: devices.BrandTuya, ID: s.MakerID(), Addr: s.Addr(), Version: v}
					}
					d := New()
					m, state, err := d.Read(simCtx(t, 5*time.Second), &cfg, s.Secret())
					if err != nil {
						t.Fatal(err)
					}
					if err := wifi.Check(m); err != nil {
						t.Fatal(err)
					}
					if p, err := planFor(&cfg, nil); seeded && (err != nil || p.kind != c.kind) {
						t.Errorf("kind of the mapping: %v", err)
					}
					if reads, _ := simCounts(s); reads != 1 {
						t.Errorf("%d reads", reads)
					}
					action := c.action
					if !seeded && c.kind == "switch" && c.gangs == 1 {
						// Without a mapping a one-gang switch reads as a plug.
						action = "turn_off"
					}
					if _, ok := m.Action(action); !ok {
						t.Fatalf("no action %s in %+v", action, m.Actions)
					}
					res, err := d.Act(simCtx(t, 5*time.Second), &cfg, s.Secret(), action, c.params)
					if err != nil || !res.OK {
						t.Fatalf("act %+v, %v", res, err)
					}
					_, acts := simCounts(s)
					if len(acts) != 1 || acts[0].Action != action {
						t.Errorf("acts %+v", acts)
					}
					_, after, err := d.Read(simCtx(t, 5*time.Second), &cfg, s.Secret())
					if err != nil {
						t.Fatal(err)
					}
					if after[c.state] != c.want {
						t.Errorf("%s = %v after %s (before %v)", c.state, after[c.state], action, state[c.state])
					}
				})
			}
		}
	}
}

// TestSimPlugState: the seeded plug reads as the template does.
func TestSimPlugState(t *testing.T) {
	s := newTestSim(t, "3.4", "plug", 0, false)
	cfg := s.Config()
	_, state, err := New().Read(simCtx(t, 5*time.Second), &cfg, simTestKey)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]any{"on": true, "power": 57.5, "voltage": 230.1, "current": 0.25, "countdown": float64(0)}
	if !reflect.DeepEqual(state, want) {
		t.Errorf("state %v", state)
	}
}

func TestSimChanging(t *testing.T) {
	for _, kind := range []string{"plug", "switch", "dimmer"} {
		t.Run(kind, func(t *testing.T) {
			for _, changing := range []bool{true, false} {
				s := newTestSim(t, "3.5", kind, 0, changing)
				cfg := s.Config()
				d := New()
				_, a, err := d.Read(simCtx(t, 5*time.Second), &cfg, simTestKey)
				if err != nil {
					t.Fatal(err)
				}
				_, b, err := d.Read(simCtx(t, 5*time.Second), &cfg, simTestKey)
				if err != nil {
					t.Fatal(err)
				}
				if reflect.DeepEqual(a, b) == changing {
					t.Errorf("changing %v: %v then %v", changing, a, b)
				}
			}
		})
	}
}

// TestSimWrongKey: after SetSecret the driver gets what it gets for a
// wrong key, devices.ErrAuth.
func TestSimWrongKey(t *testing.T) {
	for _, v := range []string{"3.3", "3.4", "3.5"} {
		t.Run(v, func(t *testing.T) {
			s := newTestSim(t, v, "plug", 0, false)
			cfg := s.Config()
			s.SetSecret("fedcba9876543210")
			if _, _, err := New().Read(simCtx(t, 5*time.Second), &cfg, simTestKey); !errors.Is(err, devices.ErrAuth) {
				t.Errorf("read: %v", err)
			}
			if _, err := New().Act(simCtx(t, 5*time.Second), &cfg, simTestKey, "turn_on", nil); !errors.Is(err, devices.ErrAuth) {
				t.Errorf("act: %v", err)
			}
			if _, _, err := New().Read(simCtx(t, 5*time.Second), &cfg, s.Secret()); err != nil {
				t.Errorf("the new key: %v", err)
			}
		})
	}
}

func TestSimFaults(t *testing.T) {
	for _, f := range []simnet.Fault{simnet.FaultOffline, simnet.FaultStalled} {
		t.Run(string(f), func(t *testing.T) {
			s := newTestSim(t, "3.3", "plug", 0, false)
			cfg := s.Config()
			s.Behaviour().SetFault(f)
			start := time.Now()
			_, _, err := New().Read(simCtx(t, 700*time.Millisecond), &cfg, simTestKey)
			if !errors.Is(err, devices.ErrUnreachable) {
				t.Errorf("read: %v", err)
			}
			if el := time.Since(start); el > 1500*time.Millisecond {
				t.Errorf("took %v", el)
			}
			s.Behaviour().SetFault(simnet.FaultNone)
			ok := false
			for i := 0; i < 20 && !ok; i++ {
				_, _, err = New().Read(simCtx(t, 2*time.Second), &cfg, simTestKey)
				ok = err == nil
				if !ok {
					time.Sleep(50 * time.Millisecond)
				}
			}
			if !ok {
				t.Errorf("after the fault: %v", err)
			}
		})
	}
}

// TestSimOneConnection: a second connection while one is open is closed.
func TestSimOneConnection(t *testing.T) {
	s := newTestSim(t, "3.3", "plug", 0, false)
	c, err := net.Dial("tcp", s.Addr())
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; ; i++ {
		s.mu.Lock()
		busy := s.busy
		s.mu.Unlock()
		if busy {
			break
		}
		if i > 100 {
			t.Fatal("the connection was not taken")
		}
		time.Sleep(10 * time.Millisecond)
	}
	cfg := s.Config()
	if _, _, err := New().Read(simCtx(t, 2*time.Second), &cfg, simTestKey); err == nil {
		t.Error("a second connection was served")
	}
	c.Close()
	for i := 0; ; i++ {
		_, _, err := New().Read(simCtx(t, 2*time.Second), &cfg, simTestKey)
		if err == nil {
			break
		}
		if i > 20 {
			t.Fatalf("after the first closed: %v", err)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestSimBeacon(t *testing.T) {
	for _, v := range []string{"3.1", "3.3", "3.4", "3.5"} {
		b, err := SimBeacon(simTestID, "127.10.0.17", v, "simplugmeter0001")
		if err != nil {
			t.Fatal(err)
		}
		got, err := decodeBeacon(b)
		if err != nil {
			t.Fatalf("%s: %v", v, err)
		}
		f, ok := got.found("127.0.0.1")
		if !ok || f.ID != simTestID || f.Addr != "127.10.0.17" || f.Version != v || f.Model != "simplugmeter0001" || f.Need != devices.NeedKey {
			t.Errorf("%s: %+v", v, f)
		}
	}
	if _, err := SimBeacon(simTestID, "127.0.0.1", "2.0", ""); err == nil {
		t.Error("version 2.0 taken")
	}
}

func TestSimDevice(t *testing.T) {
	s := newTestSim(t, "3.3", "plug", 0, false)
	if s.Brand() != devices.BrandTuya || s.MakerID() != simTestID || s.Secret() != simTestKey || s.Name() != "tuya-test" {
		t.Errorf("device %s %s %s %s", s.Brand(), s.MakerID(), s.Secret(), s.Name())
	}
	if _, err := NewSim(SimOptions{ID: simTestID, Host: "127.0.0.1", Port: -1, Key: "short"}); err == nil {
		t.Error("a short key taken")
	}
}
