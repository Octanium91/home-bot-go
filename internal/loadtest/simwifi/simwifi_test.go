//go:build loadtest

package simwifi

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/Octanium91/home-bot-go/internal/devices"
	"github.com/Octanium91/home-bot-go/internal/devices/wifi"
	"github.com/Octanium91/home-bot-go/internal/devices/wifi/shelly"
	"github.com/Octanium91/home-bot-go/internal/devices/wifi/sonoff"
	"github.com/Octanium91/home-bot-go/internal/devices/wifi/tasmota"
	"github.com/Octanium91/home-bot-go/internal/devices/wifi/yeelight"
	"github.com/Octanium91/home-bot-go/internal/loadtest/simnet"
)

type sim interface {
	simnet.Device
	Config() devices.Config
}

// step is an action and what the next read must show.
type step struct {
	action string
	params map[string]any
	key    string
	want   any
}

type tcase struct {
	name   string
	spec   Spec
	start  func(Spec) (sim, error)
	driver func() devices.Driver
	// probeID is the id Probe finds ("" = MakerID; "addr" = the address;
	// "host" = the host).
	probeID string
	// off is the state key that is false before the first step.
	off   string
	steps []step
}

func shellySim(s Spec) (sim, error)   { return NewShelly(s) }
func tasmotaSim(s Spec) (sim, error)  { return NewTasmota(s) }
func sonoffSim(s Spec) (sim, error)   { return NewSonoff(s) }
func yeelightSim(s Spec) (sim, error) { return NewYeelight(s) }

func cases() []tcase {
	shellyD := func() devices.Driver { return shelly.New() }
	tasmotaD := func() devices.Driver { return tasmota.New() }
	sonoffD := func() devices.Driver { return sonoff.New() }
	yeelightD := func() devices.Driver { return yeelight.New() }
	on := func(a, key string) step { return step{action: a, key: key, want: true} }
	return []tcase{
		{name: "shelly gen1", spec: Spec{Name: "shelly-001", Variant: "gen1", ID: "AA:BB:CC:00:00:01"},
			start: shellySim, driver: shellyD, off: "on", steps: []step{on("turn_on", "on")}},
		{name: "shelly gen1 password", spec: Spec{Name: "shelly-002", Variant: "gen1", ID: "AA:BB:CC:00:00:02", Secret: "pw1"},
			start: shellySim, driver: shellyD, off: "on", steps: []step{on("turn_on", "on")}},
		{name: "shelly gen1 2ch", spec: Spec{Name: "shelly-003", Variant: "gen1-2ch", ID: "shelly-003"},
			start: shellySim, driver: shellyD, off: "on_2", steps: []step{on("turn_on_2", "on_2")}},
		{name: "shelly gen2", spec: Spec{Name: "shelly-004", Variant: "gen2", ID: "AA:BB:CC:00:00:04"},
			start: shellySim, driver: shellyD, off: "on", steps: []step{on("turn_on", "on")}},
		{name: "shelly gen2 password", spec: Spec{Name: "shelly-005", Variant: "gen2", ID: "shellyplus1pm-aabbcc000005", Secret: "pw2"},
			start: shellySim, driver: shellyD, off: "on", steps: []step{on("turn_on", "on")}},
		{name: "shelly gen2 2ch", spec: Spec{Name: "shelly-006", Variant: "gen2-2ch", ID: "AA:BB:CC:00:00:06", Secret: "pw"},
			start: shellySim, driver: shellyD, off: "on_1", steps: []step{on("turn_on_1", "on_1")}},
		{name: "tasmota relay", spec: Spec{Name: "tasmota-001", Variant: "relay", ID: "AA:BB:CC:00:01:01"},
			start: tasmotaSim, driver: tasmotaD, off: "on", steps: []step{on("turn_on", "on")}},
		{name: "tasmota energy", spec: Spec{Name: "tasmota-002", Variant: "energy", ID: "AA:BB:CC:00:01:02"},
			start: tasmotaSim, driver: tasmotaD, off: "on", steps: []step{on("turn_on", "on")}},
		{name: "tasmota bulb password", spec: Spec{Name: "tasmota-003", Variant: "bulb", ID: "AA:BB:CC:00:01:03", Secret: "web"},
			start: tasmotaSim, driver: tasmotaD, probeID: "host", off: "on", steps: []step{
				on("turn_on", "on"),
				{action: "set_brightness", params: map[string]any{"brightness": 30.0}, key: "brightness", want: 30.0},
				{action: "set_color_temp", params: map[string]any{"color_temp": 2700.0}, key: "color_temp", want: 2703.0},
			}},
		{name: "sonoff", spec: Spec{Name: "sonoff-001", ID: "AA:BB:CC:00:02:01"},
			start: sonoffSim, driver: sonoffD, off: "on", steps: []step{on("turn_on", "on")}},
		{name: "yeelight white", spec: Spec{Name: "yeelight-001", Variant: "white", ID: "AA:BB:CC:00:03:01"},
			start: yeelightSim, driver: yeelightD, probeID: "addr", off: "on", steps: []step{
				on("turn_on", "on"),
				{action: "set_brightness", params: map[string]any{"brightness": 42.0}, key: "brightness", want: 42.0},
			}},
		{name: "yeelight color", spec: Spec{Name: "yeelight-002", Variant: "color", ID: "AA:BB:CC:00:03:02"},
			start: yeelightSim, driver: yeelightD, probeID: "addr", off: "on", steps: []step{
				on("turn_on", "on"),
				{action: "set_color_temp", params: map[string]any{"color_temp": 2700.0}, key: "color_temp", want: 2700.0},
			}},
	}
}

func ctxFor(t *testing.T, d time.Duration) context.Context {
	ctx, cancel := context.WithTimeout(context.Background(), d)
	t.Cleanup(cancel)
	return ctx
}

func start(t *testing.T, tc tcase, changing bool) sim {
	t.Helper()
	s := tc.spec
	s.Host, s.Port, s.Changing = "127.0.0.1", -1, changing
	s.Behaviour = simnet.NewBehaviour(nil)
	d, err := tc.start(s)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { d.Close() })
	return d
}

func reads(d sim) int {
	r, _, _ := d.Stats().Snapshot()
	return len(r)
}

func TestDevices(t *testing.T) {
	for _, tc := range cases() {
		t.Run(tc.name, func(t *testing.T) {
			d := start(t, tc, false)
			drv := tc.driver()
			if drv.Brand() != d.Brand() {
				t.Fatalf("brand %s, driver %s", d.Brand(), drv.Brand())
			}

			// Probe by address.
			f, err := drv.Probe(ctxFor(t, 5*time.Second), d.Addr())
			if err != nil {
				t.Fatalf("probe: %v", err)
			}
			want := d.MakerID()
			switch tc.probeID {
			case "addr":
				want = d.Addr()
			case "host":
				want, _, _ = net.SplitHostPort(d.Addr())
			}
			if f.ID != want || f.Brand != d.Brand() || f.Addr != d.Addr() {
				t.Errorf("probe found %+v, want id %s", f, want)
			}
			if d.Secret() != "" && f.Need != devices.NeedPassword {
				t.Errorf("probe need %q", f.Need)
			}
			if tc.probeID == "" {
				// (A Sonoff probe does not tell the model.)
				pc := devices.ConfigOf(f)
				if c := d.Config(); pc.ID != c.ID || pc.Model != "" && pc.Model != c.Model || pc.Extra["gen"] != c.Extra["gen"] {
					t.Errorf("probe config %+v, seeded %+v", pc, c)
				}
			}

			// Read the seeded config; one read is counted.
			cfg := d.Config()
			if cfg.Brand != d.Brand() || cfg.ID != d.MakerID() || cfg.Addr != d.Addr() {
				t.Fatalf("config %+v", cfg)
			}
			n := reads(d)
			m, v, err := drv.Read(ctxFor(t, 5*time.Second), &cfg, d.Secret())
			if err != nil {
				t.Fatalf("read: %v", err)
			}
			if got := reads(d) - n; got != 1 {
				t.Errorf("%d reads counted for one Read", got)
			}
			if err := wifi.Check(m); err != nil {
				t.Fatalf("manifest: %v", err)
			}
			if v[tc.off] != false {
				t.Fatalf("%s = %v before the action, values %v", tc.off, v[tc.off], v)
			}
			ids := map[string]bool{}
			for _, a := range m.Actions {
				ids[a.ID] = true
			}

			// A device that does not change reads the same twice.
			_, v2, err := drv.Read(ctxFor(t, 5*time.Second), &cfg, d.Secret())
			if err != nil || fmt.Sprint(v) != fmt.Sprint(v2) {
				t.Errorf("not changing: %v then %v (%v)", v, v2, err)
			}

			// Actions change what the next read returns.
			for i, s := range tc.steps {
				if !ids[s.action] {
					t.Fatalf("no action %s in %v", s.action, ids)
				}
				res, err := drv.Act(ctxFor(t, 5*time.Second), &cfg, d.Secret(), s.action, s.params)
				if err != nil || !res.OK {
					t.Fatalf("act %s: %+v %v", s.action, res, err)
				}
				_, acts, _ := d.Stats().Snapshot()
				if len(acts) != i+1 || acts[i].Action != s.action {
					t.Errorf("acts %+v", acts)
				}
				_, v, err := drv.Read(ctxFor(t, 5*time.Second), &cfg, d.Secret())
				if err != nil {
					t.Fatal(err)
				}
				if v[s.key] != s.want {
					t.Errorf("after %s: %s = %v, want %v", s.action, s.key, v[s.key], s.want)
				}
			}

			// Faults: a read fails within its context, and works again
			// when the fault clears.
			for _, fault := range []simnet.Fault{simnet.FaultOffline, simnet.FaultStalled, simnet.FaultGarbage} {
				d.Behaviour().SetFault(fault)
				began := time.Now()
				if _, _, err := drv.Read(ctxFor(t, 700*time.Millisecond), &cfg, d.Secret()); err == nil {
					t.Errorf("%s: read worked", fault)
				}
				if el := time.Since(began); el > 2*time.Second {
					t.Errorf("%s: read took %v", fault, el)
				}
				d.Behaviour().SetFault(simnet.FaultNone)
				var err error
				for i := 0; i < 20; i++ {
					if _, _, err = drv.Read(ctxFor(t, 2*time.Second), &cfg, d.Secret()); err == nil {
						break
					}
					time.Sleep(50 * time.Millisecond)
				}
				if err != nil {
					t.Fatalf("after %s: %v", fault, err)
				}
			}

			// A changed password: the driver reports the auth error.
			if old := d.Secret(); old != "" {
				d.SetSecret(old + "-new")
				if _, _, err := drv.Read(ctxFor(t, 5*time.Second), &cfg, old); !errors.Is(err, devices.ErrAuth) {
					t.Errorf("old password: %v", err)
				}
				if _, _, err := drv.Read(ctxFor(t, 5*time.Second), &cfg, d.Secret()); err != nil {
					t.Errorf("new password: %v", err)
				}
			}
		})
	}
}

func TestChanging(t *testing.T) {
	for _, tc := range cases() {
		t.Run(tc.name, func(t *testing.T) {
			d := start(t, tc, true)
			drv := tc.driver()
			cfg := d.Config()
			var prev string
			for i := 0; i < 4; i++ {
				// Every second time with the device switched on.
				if i == 2 {
					if _, err := drv.Act(ctxFor(t, 5*time.Second), &cfg, d.Secret(), tc.steps[0].action, tc.steps[0].params); err != nil {
						t.Fatal(err)
					}
				}
				_, v, err := drv.Read(ctxFor(t, 5*time.Second), &cfg, d.Secret())
				if err != nil {
					t.Fatal(err)
				}
				s := fmt.Sprint(v)
				if s == prev {
					t.Errorf("read %d same as before: %s", i, s)
				}
				prev = s
			}
		})
	}
}

func TestDefaults(t *testing.T) {
	s := Spec{Name: "x", ID: "shellyplus1pm-aabbcc000099", Variant: "gen2"}
	if got := s.listenAddr(portHTTP); got != "127.0.0.1:80" {
		t.Errorf("addr %s", got)
	}
	s.Host, s.Port = "127.12.0.12", -1
	if got := s.listenAddr(portHTTP); got != "127.12.0.12:0" {
		t.Errorf("addr %s", got)
	}
	if s.behaviour() == nil {
		t.Error("no behaviour")
	}
	if macOf("AA-bb-cc-00-00-01") != "AABBCC000001" || len(macOf("shelly-012")) != 12 || macOf("a") == macOf("b") {
		t.Error("macOf")
	}
	for _, v := range []struct {
		f    func(Spec) (sim, error)
		spec Spec
	}{
		{shellySim, Spec{Variant: "gen3"}}, {tasmotaSim, Spec{Variant: "x"}},
		{sonoffSim, Spec{Variant: "x"}}, {yeelightSim, Spec{Variant: "x"}},
	} {
		if _, err := v.f(v.spec); err == nil {
			t.Errorf("variant %q taken", v.spec.Variant)
		}
	}
}

func TestDiscoverMDNS(t *testing.T) {
	cs := cases()
	var shellies []*Shelly
	for _, i := range []int{0, 3, 4} {
		sh, err := NewShelly(Spec{Name: cs[i].spec.Name, Host: "127.0.0.1", Port: -1, Variant: cs[i].spec.Variant,
			ID: cs[i].spec.ID, Secret: cs[i].spec.Secret, Behaviour: simnet.NewBehaviour(nil)})
		if err != nil {
			t.Fatal(err)
		}
		defer sh.Close()
		shellies = append(shellies, sh)
	}
	so, err := NewSonoff(Spec{Name: "sonoff-009", Host: "127.0.0.1", Port: -1, ID: "AA:BB:CC:00:02:09", Behaviour: simnet.NewBehaviour(nil)})
	if err != nil {
		t.Fatal(err)
	}
	defer so.Close()
	env := &devices.ScanEnv{Services: func(context.Context) []devices.Service {
		out := []devices.Service{so.Service()}
		for _, sh := range shellies {
			out = append(out, sh.Service())
		}
		return out
	}}

	found, err := shelly.New().Discover(ctxFor(t, 5*time.Second), env)
	if err != nil {
		t.Fatal(err)
	}
	var got, want []string
	for _, f := range found {
		got = append(got, f.ID+"@"+f.Addr)
	}
	for _, sh := range shellies {
		want = append(want, sh.MakerID()+"@"+sh.Addr())
	}
	sort.Strings(got)
	sort.Strings(want)
	if strings.Join(got, " ") != strings.Join(want, " ") {
		t.Errorf("shelly found %v, want %v", got, want)
	}

	found, err = sonoff.New().Discover(ctxFor(t, 5*time.Second), env)
	if err != nil {
		t.Fatal(err)
	}
	if len(found) != 1 || found[0].ID != so.MakerID() || found[0].Addr != so.Addr() || found[0].Need != devices.NeedNone ||
		found[0].Version != so.Config().Version || found[0].Model != so.Config().Model {
		t.Errorf("sonoff found %+v", found)
	}
}

func TestDiscoverTasmotaPort80(t *testing.T) {
	ta, err := NewTasmota(Spec{Name: "tasmota-080", Host: "127.77.0.80", Variant: "energy", ID: "AA:BB:CC:00:01:80",
		Behaviour: simnet.NewBehaviour(nil)})
	if err != nil {
		t.Skipf("port 80 on loopback: %v", err)
	}
	defer ta.Close()
	env := &devices.ScanEnv{WebHosts: func(context.Context) []netip.Addr {
		return []netip.Addr{netip.MustParseAddr("127.77.0.80")}
	}}
	found, err := tasmota.New().Discover(ctxFor(t, 5*time.Second), env)
	if err != nil {
		t.Fatal(err)
	}
	if len(found) != 1 || found[0].ID != ta.MakerID() || found[0].Addr != "127.77.0.80" {
		t.Errorf("found %+v", found)
	}
}

func TestDiscoverYeelight(t *testing.T) {
	var bulbs []*Yeelight
	for i, v := range []string{"white", "color"} {
		y, err := NewYeelight(Spec{Name: fmt.Sprintf("yeelight-01%d", i), Host: "127.0.0.1", Port: -1, Variant: v,
			ID: fmt.Sprintf("AA:BB:CC:00:03:1%d", i), Behaviour: simnet.NewBehaviour(nil)})
		if err != nil {
			t.Fatal(err)
		}
		defer y.Close()
		bulbs = append(bulbs, y)
	}
	pc, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer pc.Close()
	go func() {
		buf := make([]byte, 2048)
		for {
			n, from, err := pc.ReadFromUDP(buf)
			if err != nil {
				return
			}
			if !strings.Contains(string(buf[:n]), "ST: wifi_bulb") {
				continue
			}
			for _, y := range bulbs {
				pc.WriteToUDP(YeelightSearchReply(y), from)
			}
		}
	}()
	d := yeelight.New()
	d.SetLoadtestSearch(pc.LocalAddr().String())
	found, err := d.Discover(ctxFor(t, 700*time.Millisecond), nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(found) != 2 {
		t.Fatalf("found %+v", found)
	}
	byID := map[string]*Yeelight{}
	for _, y := range bulbs {
		byID[y.MakerID()] = y
	}
	for _, f := range found {
		y := byID[f.ID]
		if y == nil {
			t.Fatalf("found %+v", f)
		}
		c := y.Config()
		if f.ID != y.MakerID() || f.Addr != y.Addr() || f.Model != c.Model || f.Name != c.Name || f.Extra["support"] != c.Extra["support"] {
			t.Errorf("found %+v, config %+v", f, c)
		}
		// The found config reads.
		fc := devices.ConfigOf(f)
		if _, _, err := d.Read(ctxFor(t, 5*time.Second), &fc, ""); err != nil {
			t.Error(err)
		}
	}
}
