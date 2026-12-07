//go:build loadtest

package miio

import (
	"bytes"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Octanium91/home-bot-go/internal/devices"
	"github.com/Octanium91/home-bot-go/internal/devices/wifi"
	"github.com/Octanium91/home-bot-go/internal/loadtest/simnet"
)

const (
	simTestToken = "00112233445566778899aabbccddeeff"
	simTestDID   = 123456789
)

func newTestSim(t *testing.T, model string, changing bool) *Sim {
	t.Helper()
	s, err := NewSim(SimOptions{
		Name: "xiaomi-test", Host: "127.0.0.1", Port: -1, DID: simTestDID, Token: simTestToken,
		Model: model, Changing: changing, Behaviour: simnet.NewBehaviour(nil),
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

// simSpecServer is SimSpecHandler counting its hits; down answers 502.
func simSpecServer(t *testing.T, down bool) (*httptest.Server, *atomic.Int32) {
	var hits atomic.Int32
	h := SimSpecHandler()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		if down {
			http.Error(w, "down", http.StatusBadGateway)
			return
		}
		h.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	return srv, &hits
}

func simReads(s *Sim) (int, []simnet.Act) {
	reads, acts, _ := s.Stats().Snapshot()
	return len(reads), acts
}

// The action tried on each model and the state it leaves.
var simTestActs = map[string]struct {
	action string
	params map[string]any
	state  string
	want   any
}{
	"chuangmi.plug.m3":      {"off_s2_p1", nil, "s2_p1", false},
	"yeelink.light.color1":  {"set_s2_p2", map[string]any{"value": 55.0}, "s2_p2", 55.0},
	"zhimi.airpurifier.ma4": {"set_s2_p4", map[string]any{"value": "Sleep"}, "s2_p4", "Sleep"},
}

func TestSimReadAct(t *testing.T) {
	for _, model := range SimModels {
		for _, seeded := range []bool{true, false} {
			name := model
			if !seeded {
				name += "/chat"
			}
			t.Run(name, func(t *testing.T) {
				s := newTestSim(t, model, false)
				srv, hits := simSpecServer(t, seeded)
				d := New()
				d.SetLoadtest(srv.URL, netip.Addr{})
				cfg := s.Config()
				if !seeded {
					cfg = devices.Config{Brand: devices.BrandXiaomi, Addr: s.Addr()}
				}
				m, state, err := d.Read(ctxFor(t, 5*time.Second), &cfg, s.Secret())
				if err != nil {
					t.Fatal(err)
				}
				if err := wifi.Check(m); err != nil {
					t.Fatal(err)
				}
				if m.Model != model || cfg.ID != s.MakerID() {
					t.Errorf("model %q id %q", m.Model, cfg.ID)
				}
				if len(state) != len(m.States) {
					t.Errorf("state %v of %d states", state, len(m.States))
				}
				if reads, _ := simReads(s); reads != 1 {
					t.Errorf("%d reads", reads)
				}
				if seeded {
					if hits.Load() != 0 {
						t.Errorf("%d fetches with the seeded config", hits.Load())
					}
				} else {
					want := s.Config()
					if !bytes.Equal(cfg.Mapping, want.Mapping) || cfg.Version != want.Version || cfg.Model != model {
						t.Errorf("cached %s, want %s", cfg.Mapping, want.Mapping)
					}
				}
				a := simTestActs[model]
				if _, ok := m.Action(a.action); !ok {
					t.Fatalf("no action %s", a.action)
				}
				r, err := d.Act(ctxFor(t, 5*time.Second), &cfg, s.Secret(), a.action, a.params)
				if err != nil || !r.OK {
					t.Fatalf("act %+v %v", r, err)
				}
				_, after, err := d.Read(ctxFor(t, 5*time.Second), &cfg, s.Secret())
				if err != nil {
					t.Fatal(err)
				}
				if after[a.state] != a.want {
					t.Errorf("%s = %v after %s", a.state, after[a.state], a.action)
				}
				reads, acts := simReads(s)
				if reads != 2 || len(acts) != 1 || acts[0].Action != a.action {
					t.Errorf("%d reads, acts %+v", reads, acts)
				}
			})
		}
	}
}

// TestSimToggle: a toggle switches the device.
func TestSimToggle(t *testing.T) {
	for _, model := range []string{"yeelink.light.color1", "zhimi.airpurifier.ma4"} {
		s := newTestSim(t, model, false)
		cfg := s.Config()
		if r, err := New().Act(ctxFor(t, 5*time.Second), &cfg, simTestToken, "a2_1", nil); err != nil || !r.OK {
			t.Fatalf("%s: %+v %v", model, r, err)
		}
		if s.Prop("2/1") != false {
			t.Errorf("%s: on = %v after a toggle", model, s.Prop("2/1"))
		}
	}
}

func TestSimChanging(t *testing.T) {
	for _, model := range SimModels {
		for _, changing := range []bool{true, false} {
			s := newTestSim(t, model, changing)
			cfg := s.Config()
			d := New()
			_, a, err := d.Read(ctxFor(t, 5*time.Second), &cfg, simTestToken)
			if err != nil {
				t.Fatal(err)
			}
			_, b, err := d.Read(ctxFor(t, 5*time.Second), &cfg, simTestToken)
			if err != nil {
				t.Fatal(err)
			}
			if (fmt.Sprint(a) == fmt.Sprint(b)) == changing {
				t.Errorf("%s changing %v: %v then %v", model, changing, a, b)
			}
		}
	}
}

// TestSimWrongToken: after SetSecret the device leaves the old token's
// packets unanswered and the driver says devices.ErrSilent, as for a
// wrong token.
func TestSimWrongToken(t *testing.T) {
	s := newTestSim(t, "chuangmi.plug.m3", false)
	cfg := s.Config()
	s.SetSecret("ffeeddccbbaa99887766554433221100")
	if _, _, err := New().Read(ctxFor(t, 5*time.Second), &cfg, simTestToken); !errors.Is(err, devices.ErrSilent) {
		t.Errorf("read: %v", err)
	}
	if _, err := New().Act(ctxFor(t, 5*time.Second), &cfg, simTestToken, "on_s2_p1", nil); !errors.Is(err, devices.ErrSilent) {
		t.Errorf("act: %v", err)
	}
	if _, _, err := New().Read(ctxFor(t, 5*time.Second), &cfg, s.Secret()); err != nil {
		t.Errorf("the new token: %v", err)
	}
}

func TestSimFaults(t *testing.T) {
	for _, f := range []simnet.Fault{simnet.FaultOffline, simnet.FaultStalled} {
		t.Run(string(f), func(t *testing.T) {
			s := newTestSim(t, "chuangmi.plug.m3", false)
			cfg := s.Config()
			s.Behaviour().SetFault(f)
			start := time.Now()
			_, _, err := New().Read(ctxFor(t, 700*time.Millisecond), &cfg, simTestToken)
			if !errors.Is(err, devices.ErrUnreachable) {
				t.Errorf("read: %v", err)
			}
			if el := time.Since(start); el > 1500*time.Millisecond {
				t.Errorf("took %v", el)
			}
			s.Behaviour().SetFault(simnet.FaultNone)
			if _, _, err := New().Read(ctxFor(t, 5*time.Second), &cfg, simTestToken); err != nil {
				t.Errorf("after the fault: %v", err)
			}
		})
	}
}

// TestSimHello: Discover finds the device by its Hello reply when the
// limited broadcast is pointed at it.
func TestSimHello(t *testing.T) {
	r := SimHelloReply(simTestDID, 4242)
	if h, ok := parseHeader(r); !ok || !isHello(r) || h.DID != simTestDID || h.Stamp != 4242 {
		t.Fatalf("hello reply %x", r)
	}
	s := newTestSim(t, "yeelink.light.color1", false)
	d := New()
	d.SetLoadtest("", netip.MustParseAddr("127.0.0.1"))
	d.port = int(netip.MustParseAddrPort(s.Addr()).Port())
	found, err := d.Discover(ctxFor(t, 1200*time.Millisecond), nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(found) != 1 || found[0].ID != s.MakerID() || found[0].Addr != s.Addr() || found[0].Need != devices.NeedToken {
		t.Fatalf("found %+v", found)
	}
}

func TestSimDevice(t *testing.T) {
	s := newTestSim(t, "chuangmi.plug.m3", false)
	if s.Brand() != devices.BrandXiaomi || s.MakerID() != "123456789" || s.Secret() != simTestToken {
		t.Errorf("device %s %s %s", s.Brand(), s.MakerID(), s.Secret())
	}
	for _, o := range []SimOptions{
		{Host: "127.0.0.1", Port: -1, DID: 1, Token: "short", Model: "chuangmi.plug.m3"},
		{Host: "127.0.0.1", Port: -1, DID: 1, Token: simTestToken, Model: "x.y.z"},
		{Host: "127.0.0.1", Port: -1, Token: simTestToken, Model: "chuangmi.plug.m3"},
	} {
		if s, err := NewSim(o); err == nil {
			s.Close()
			t.Errorf("%+v taken", o)
		}
	}
}
