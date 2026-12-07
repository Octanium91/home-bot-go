package miio

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Octanium91/home-bot-go/internal/devices"
	"github.com/Octanium91/home-bot-go/internal/devices/wifi"
)

func init() { tryWait = 300 * time.Millisecond }

const (
	devToken = "0123456789abcdef0123456789abcdef"
	devDID   = 287654321
)

// fakeDevice is a miIO device on 127.0.0.1: it answers Hello, miIO.info,
// get_properties, set_properties and action, and ignores packets signed
// with another token.
type fakeDevice struct {
	t     *testing.T
	conn  *net.UDPConn
	keys  *cipherKeys
	model string
	mu    sync.Mutex
	props map[string]any // "siid/piid" → value
	codes map[string]int // "siid/piid" → code a set answers
	calls []string
	ran   []string
	// slow delays the answer to a set or an action.
	slow time.Duration
}

func newFakeDevice(t *testing.T, model string) *fakeDevice {
	t.Helper()
	conn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	keys, _ := parseToken(devToken)
	f := &fakeDevice{t: t, conn: conn, keys: keys, model: model, props: map[string]any{}, codes: map[string]int{}}
	t.Cleanup(func() { conn.Close() })
	go f.serve()
	return f
}

func (f *fakeDevice) addr() string { return f.conn.LocalAddr().String() }

func (f *fakeDevice) port() int { return f.conn.LocalAddr().(*net.UDPAddr).Port }

func (f *fakeDevice) serve() {
	buf := make([]byte, maxPacket)
	for {
		n, from, err := f.conn.ReadFromUDP(buf)
		if err != nil {
			return
		}
		p := buf[:n]
		if isHello(p) {
			r := make([]byte, headerSize)
			binary.BigEndian.PutUint16(r, magic)
			binary.BigEndian.PutUint16(r[2:], headerSize)
			binary.BigEndian.PutUint32(r[8:], devDID)
			binary.BigEndian.PutUint32(r[12:], 5000)
			for i := 16; i < 32; i++ {
				r[i] = 0xff
			}
			f.conn.WriteToUDP(r, from)
			continue
		}
		h, plain, err := f.keys.unpack(p)
		if err != nil {
			continue
		}
		if h.DID != devDID || h.Stamp <= 5000 {
			f.t.Errorf("a packet for %d at %d", h.DID, h.Stamp)
		}
		var req struct {
			ID     int             `json:"id"`
			Method string          `json:"method"`
			Params json.RawMessage `json:"params"`
		}
		if err := json.Unmarshal(plain, &req); err != nil {
			f.t.Errorf("payload %s: %v", plain, err)
			continue
		}
		result := f.handle(req.Method, req.Params)
		f.mu.Lock()
		slow := f.slow
		f.mu.Unlock()
		if slow > 0 && (req.Method == "set_properties" || req.Method == "action") {
			time.Sleep(slow)
		}
		body, _ := json.Marshal(map[string]any{"id": req.ID, "result": result})
		f.conn.WriteToUDP(f.keys.pack(devDID, h.Stamp, append(body, 0)), from)
	}
}

type fakeProp struct {
	DID   string `json:"did"`
	SIID  int    `json:"siid"`
	PIID  int    `json:"piid"`
	Value any    `json:"value"`
}

func (f *fakeDevice) handle(method string, params json.RawMessage) any {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, method)
	switch method {
	case "miIO.info":
		return map[string]any{"model": f.model, "fw_ver": "2.1.7", "token": strings.Repeat("0", 32)}
	case "get_properties":
		var ps []fakeProp
		json.Unmarshal(params, &ps)
		if len(ps) > batch {
			f.t.Errorf("%d properties in one get_properties", len(ps))
		}
		out := []map[string]any{}
		for _, p := range ps {
			if p.DID != strconv.Itoa(devDID) {
				f.t.Errorf("did %q", p.DID)
			}
			k := fmt.Sprintf("%d/%d", p.SIID, p.PIID)
			v, ok := f.props[k]
			if !ok {
				out = append(out, map[string]any{"did": p.DID, "siid": p.SIID, "piid": p.PIID, "code": -4003})
				continue
			}
			out = append(out, map[string]any{"did": p.DID, "siid": p.SIID, "piid": p.PIID, "code": 0, "value": v})
		}
		return out
	case "set_properties":
		var ps []fakeProp
		json.Unmarshal(params, &ps)
		out := []map[string]any{}
		for _, p := range ps {
			k := fmt.Sprintf("%d/%d", p.SIID, p.PIID)
			code := f.codes[k]
			if code == 0 {
				f.props[k] = p.Value
			}
			out = append(out, map[string]any{"did": p.DID, "siid": p.SIID, "piid": p.PIID, "code": code})
		}
		return out
	case "action":
		var a struct {
			SIID int   `json:"siid"`
			AIID int   `json:"aiid"`
			In   []any `json:"in"`
		}
		json.Unmarshal(params, &a)
		f.ran = append(f.ran, fmt.Sprintf("%d/%d", a.SIID, a.AIID))
		return map[string]any{"code": 0, "out": []any{}}
	}
	return nil
}

// log is a copy of the actions run and the methods called so far.
func (f *fakeDevice) log() (ran, calls []string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.ran...), append([]string(nil), f.calls...)
}

// setProps replaces what the device holds; the serve goroutine reads it.
func (f *fakeDevice) setProps(props map[string]any) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.props = props
}

func (f *fakeDevice) prop(k string) any {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.props[k]
}

// specServer serves miot-spec.org's index and the instances of testdata.
type specServer struct {
	*httptest.Server
	hits atomic.Int32
	down atomic.Bool
}

func newSpecServer(t *testing.T) *specServer {
	t.Helper()
	models := map[string]string{
		"yeelink.light.color1": "urn:miot-spec-v2:device:light:0000A001:yeelink-color1:1",
		"chuangmi.plug.m3":     "urn:miot-spec-v2:device:outlet:0000A002:chuangmi-m3:1",
	}
	s := &specServer{}
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.hits.Add(1)
		if s.down.Load() {
			http.Error(w, "down", http.StatusBadGateway)
			return
		}
		switch r.URL.Path {
		case "/instances":
			if r.URL.Query().Get("status") != "released" {
				t.Errorf("index %s", r.URL)
			}
			type inst struct {
				Model   string `json:"model"`
				Version int    `json:"version"`
				Type    string `json:"type"`
				TS      int64  `json:"ts"`
			}
			idx := struct {
				Instances []inst `json:"instances"`
			}{}
			for m, urn := range models {
				idx.Instances = append(idx.Instances, inst{m, 1, urn, 1600000000})
			}
			// An older version of the plug is not taken.
			idx.Instances = append(idx.Instances, inst{"chuangmi.plug.m3", 0, "urn:old", 1})
			json.NewEncoder(w).Encode(idx)
		case "/instance":
			urn := r.URL.Query().Get("type")
			for m, u := range models {
				if u == urn {
					body, err := os.ReadFile("testdata/" + m + ".json")
					if err != nil {
						t.Error(err)
					}
					w.Write(body)
					return
				}
			}
			http.NotFound(w, r)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(s.Close)
	return s
}

func testDriver(srv *specServer) *Driver {
	d := New()
	d.specBase = srv.URL
	d.client = srv.Client()
	return d
}

func ctxFor(t *testing.T, d time.Duration) context.Context {
	ctx, cancel := context.WithTimeout(context.Background(), d)
	t.Cleanup(cancel)
	return ctx
}

func TestProbeAndDiscover(t *testing.T) {
	dev := newFakeDevice(t, "yeelink.light.color1")
	d := New()
	f, err := d.Probe(ctxFor(t, 3*time.Second), dev.addr())
	if err != nil {
		t.Fatal(err)
	}
	want := devices.Found{Brand: devices.BrandXiaomi, ID: strconv.Itoa(devDID), Addr: dev.addr(), Need: devices.NeedToken}
	if fmt.Sprint(f) != fmt.Sprint(want) {
		t.Fatalf("probe %+v", f)
	}

	// Nothing answers on a closed port.
	dead, _ := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	deadAddr := dead.LocalAddr().String()
	dead.Close()
	if _, err := d.Probe(ctxFor(t, 3*time.Second), deadAddr); !errors.Is(err, devices.ErrNotThis) {
		t.Fatalf("dead probe: %v", err)
	}

	d.port = dev.port()
	d.limited = netip.Addr{}
	env := &devices.ScanEnv{
		Broadcasts: []netip.Addr{netip.MustParseAddr("127.0.0.1")},
		Services: func(ctx context.Context) []devices.Service {
			return []devices.Service{
				{Type: "_miio._udp", Instance: "yeelink-light-color1_miio" + strconv.Itoa(devDID), Addr: netip.MustParseAddr("127.0.0.1")},
				{Type: "_miio._udp", Instance: "zhimi-airpurifier-ma2_miio77", Addr: netip.MustParseAddr("127.0.0.9")},
				{Type: "_shelly._tcp", Instance: "shelly1-abc", Addr: netip.MustParseAddr("127.0.0.8")},
			}
		},
	}
	got, err := d.Discover(ctxFor(t, 1500*time.Millisecond), env)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 {
		t.Fatalf("found %+v", got)
	}
	want.Model = "yeelink.light.color1"
	if fmt.Sprint(got[0]) != fmt.Sprint(want) {
		t.Fatalf("found %+v", got[0])
	}
	if got[1].ID != "77" || got[1].Addr != "127.0.0.9" || got[1].Model != "zhimi.airpurifier.ma2" || got[1].Need != devices.NeedToken {
		t.Fatalf("found by mDNS %+v", got[1])
	}
}

func TestParseInstance(t *testing.T) {
	tests := []struct {
		in, model, did string
		ok             bool
	}{
		{"yeelink-light-color1_miio12345678", "yeelink.light.color1", "12345678", true},
		{"lumi-gateway-mgl03_miio5", "lumi.gateway.mgl03", "5", true},
		{"chuangmi-plug-m3_miio0", "", "", false},
		{"yeelink-light_miio12", "", "", false},
		{"_miio12", "", "", false},
		{"printer", "", "", false},
	}
	for _, tt := range tests {
		model, did, ok := parseInstance(tt.in)
		if model != tt.model || did != tt.did || ok != tt.ok {
			t.Errorf("%s: %q %q %v", tt.in, model, did, ok)
		}
	}
}

func TestReadLight(t *testing.T) {
	dev := newFakeDevice(t, "yeelink.light.color1")
	dev.setProps(map[string]any{"2/1": true, "2/2": 80, "2/3": 16711680, "2/4": 4000, "2/5": 2})
	srv := newSpecServer(t)
	d := testDriver(srv)
	cfg := &devices.Config{Brand: devices.BrandXiaomi, ID: strconv.Itoa(devDID), Addr: dev.addr()}

	m, state, err := d.Read(ctxFor(t, 5*time.Second), cfg, devToken)
	if err != nil {
		t.Fatal(err)
	}
	if err := wifi.Check(m); err != nil {
		t.Fatal(err)
	}
	if m.Name != "Light Xiaomi" || m.Model != "yeelink.light.color1" || m.FW != "2.1.7" || cfg.Model != "yeelink.light.color1" || cfg.Version != "2.1.7" {
		t.Fatalf("manifest %+v cfg %+v", m, cfg)
	}
	wantState := map[string]any{"s2_p1": true, "s2_p2": 80.0, "s2_p3": 16711680.0, "s2_p4": 4000.0, "s2_p5": "Day"}
	if fmt.Sprint(state) != fmt.Sprint(wantState) {
		t.Fatalf("state %v", state)
	}
	var states, actions []string
	for _, s := range m.States {
		states = append(states, s.ID+"="+s.Title+"/"+s.Unit)
	}
	for _, a := range m.Actions {
		actions = append(actions, a.ID+"="+a.Title)
	}
	wantStates := "s2_p1=Switched on/ s2_p2=Brightness/% s2_p3=Color/ s2_p4=Color temperature/K s2_p5=Mode/"
	if strings.Join(states, " ") != wantStates {
		t.Fatalf("states %v", states)
	}
	wantActions := "on_s2_p1=Turn on|off_s2_p1=Turn off|set_s2_p2=Set brightness|set_s2_p3=Set Color|set_s2_p4=Set color temperature|" +
		"set_s2_p5=Set mode|a2_1=Toggle|set_s3_p1=Set Adjust brightness|set_s3_p2=Set Adjust Color Temperature|set_s3_p3=Set Alexa Adjust Color Temperature"
	if strings.Join(actions, "|") != wantActions {
		t.Fatalf("actions %v", strings.Join(actions, "|"))
	}
	mode, _ := m.Action("set_s2_p5")
	if fmt.Sprint(mode.Params[0].Values) != "[Color Day]" || m.States[4].Values[1] != "Day" {
		t.Fatalf("mode %+v", mode.Params)
	}
	ct, _ := m.Action("set_s2_p4")
	if *ct.Params[0].Min != 1700 || *ct.Params[0].Max != 6500 || ct.Params[0].Unit != "K" {
		t.Fatalf("color temperature %+v", ct.Params[0])
	}
	if m.States[0].I18n["uk"].Title != "Увімкнено" {
		t.Fatalf("i18n %+v", m.States[0].I18n)
	}

	// The spec is cached in Mapping: the next Read does not fetch it.
	var cached spec
	if err := json.Unmarshal(cfg.Mapping, &cached); err != nil || cached.Model != "yeelink.light.color1" || len(cached.Services) != 2 {
		t.Fatalf("mapping %s: %v", cfg.Mapping, err)
	}
	if srv.hits.Load() != 2 {
		t.Fatalf("%d fetches", srv.hits.Load())
	}
	srv.down.Store(true)
	if _, _, err := d.Read(ctxFor(t, 5*time.Second), cfg, devToken); err != nil {
		t.Fatal(err)
	}
	if srv.hits.Load() != 2 {
		t.Fatalf("%d fetches with a cache", srv.hits.Load())
	}

	// Another model at the device: the cache is not of it and miot-spec.org
	// is down.
	dev.mu.Lock()
	dev.model = "chuangmi.plug.m3"
	dev.mu.Unlock()
	if _, _, err := d.Read(ctxFor(t, 5*time.Second), cfg, devToken); !errors.Is(err, devices.ErrNoSpec) {
		t.Fatalf("no spec: %v", err)
	}
	srv.down.Store(false)
	m, _, err = d.Read(ctxFor(t, 5*time.Second), cfg, devToken)
	if err != nil || m.Model != "chuangmi.plug.m3" || !strings.Contains(string(cfg.Mapping), `"chuangmi.plug.m3"`) {
		t.Fatalf("refetch: %v %s", err, cfg.Mapping)
	}
}

func TestReadPlug(t *testing.T) {
	dev := newFakeDevice(t, "chuangmi.plug.m3")
	dev.setProps(map[string]any{"2/1": false, "2/2": 41.5})
	d := testDriver(newSpecServer(t))
	cfg := &devices.Config{Brand: devices.BrandXiaomi, Addr: dev.addr(), Name: "Kettle"}
	m, state, err := d.Read(ctxFor(t, 5*time.Second), cfg, devToken)
	if err != nil {
		t.Fatal(err)
	}
	if err := wifi.Check(m); err != nil {
		t.Fatal(err)
	}
	if cfg.ID != strconv.Itoa(devDID) || m.Name != "Kettle" {
		t.Fatalf("cfg %+v name %q", cfg, m.Name)
	}
	// The indicator light's property answered -4003: not in the state.
	if fmt.Sprint(state) != "map[s2_p1:false s2_p2:41.5]" {
		t.Fatalf("state %v", state)
	}
	var titles []string
	for _, s := range m.States {
		titles = append(titles, s.Title)
	}
	for _, a := range m.Actions {
		titles = append(titles, a.Title)
	}
	if strings.Join(titles, "|") != "Switched on|Temperature|Indicator Light: Switch Status|Turn on|Turn off|Turn on Indicator Light|Turn off Indicator Light" {
		t.Fatalf("titles %v", titles)
	}
	if m.States[1].Unit != "°C" {
		t.Fatalf("unit %q", m.States[1].Unit)
	}
}

func TestAct(t *testing.T) {
	dev := newFakeDevice(t, "yeelink.light.color1")
	dev.setProps(map[string]any{"2/1": false, "2/2": 10, "2/3": 1, "2/4": 2700, "2/5": 1})
	dev.mu.Lock()
	dev.codes["3/1"] = -4004
	dev.mu.Unlock()
	srv := newSpecServer(t)
	d := testDriver(srv)
	cfg := &devices.Config{Addr: dev.addr()}

	// Without a cached spec, Act asks the device what it is and fetches it.
	tests := []struct {
		action string
		params map[string]any
		prop   string
		want   any
		result devices.Result
	}{
		{"on_s2_p1", nil, "2/1", true, devices.Result{OK: true}},
		{"off_s2_p1", nil, "2/1", false, devices.Result{OK: true}},
		{"set_s2_p2", map[string]any{"value": 55.0}, "2/2", 55.0, devices.Result{OK: true}},
		{"set_s2_p5", map[string]any{"value": "Day"}, "2/5", 2.0, devices.Result{OK: true}},
		{"a2_1", nil, "", nil, devices.Result{OK: true}},
		{"set_s3_p1", map[string]any{"value": -10.0}, "", nil, devices.Result{OK: false, Text: "code -4004"}},
	}
	for _, tt := range tests {
		t.Run(tt.action, func(t *testing.T) {
			r, err := d.Act(ctxFor(t, 5*time.Second), cfg, devToken, tt.action, tt.params)
			if err != nil {
				t.Fatal(err)
			}
			if r != tt.result {
				t.Fatalf("result %+v", r)
			}
			if tt.prop != "" && dev.prop(tt.prop) != tt.want {
				t.Fatalf("%s = %v", tt.prop, dev.prop(tt.prop))
			}
		})
	}
	ran, calls := dev.log()
	if fmt.Sprint(ran) != "[2/1]" {
		t.Fatalf("actions run %v", ran)
	}
	if srv.hits.Load() != 2 {
		t.Fatalf("%d fetches", srv.hits.Load())
	}
	info := 0
	for _, c := range calls {
		if c == "miIO.info" {
			info++
		}
	}
	if info != 1 {
		t.Fatalf("miIO.info %d times: %v", info, calls)
	}
	if _, err := d.Act(ctxFor(t, 5*time.Second), cfg, devToken, "nope", nil); err == nil {
		t.Fatal("an unknown action taken")
	}
}

// A device slow to answer gets an action once, and the answer to the first
// try of a set counts while the second try waits.
func TestActSlowDevice(t *testing.T) {
	dev := newFakeDevice(t, "yeelink.light.color1")
	dev.setProps(map[string]any{"2/1": false, "2/2": 10, "2/3": 1, "2/4": 2700, "2/5": 1})
	d := testDriver(newSpecServer(t))
	cfg := &devices.Config{Addr: dev.addr()}
	if _, err := d.Act(ctxFor(t, 5*time.Second), cfg, devToken, "on_s2_p1", nil); err != nil {
		t.Fatal(err)
	}
	dev.mu.Lock()
	dev.slow = 2*tryWait + tryWait/3
	dev.mu.Unlock()
	for _, action := range []string{"a2_1", "off_s2_p1"} {
		r, err := d.Act(ctxFor(t, 5*time.Second), cfg, devToken, action, nil)
		if err != nil || !r.OK {
			t.Fatalf("%s: %+v %v", action, r, err)
		}
	}
	ran, _ := dev.log()
	if fmt.Sprint(ran) != "[2/1]" {
		t.Fatalf("actions run %v", ran)
	}
	if dev.prop("2/1") != false {
		t.Fatalf("2/1 = %v", dev.prop("2/1"))
	}
}

func TestErrors(t *testing.T) {
	dev := newFakeDevice(t, "yeelink.light.color1")
	d := testDriver(newSpecServer(t))
	cfg := &devices.Config{Addr: dev.addr()}

	// A device given a wrong token stays silent: the hub tells that from a
	// lost answer (devices.ErrSilent).
	if _, _, err := d.Read(ctxFor(t, 5*time.Second), cfg, "ffeeddccbbaa99887766554433221100"); !errors.Is(err, devices.ErrSilent) {
		t.Fatalf("wrong token: %v", err)
	}
	if _, _, err := d.Read(ctxFor(t, 5*time.Second), cfg, "not a token"); !errors.Is(err, devices.ErrAuth) {
		t.Fatalf("bad token: %v", err)
	}
	if _, err := d.Act(ctxFor(t, 5*time.Second), cfg, "ffeeddccbbaa99887766554433221100", "on_s2_p1", nil); !errors.Is(err, devices.ErrSilent) {
		t.Fatalf("act with a wrong token: %v", err)
	}

	other := &devices.Config{Addr: dev.addr(), ID: "12"}
	if _, _, err := d.Read(ctxFor(t, 5*time.Second), other, devToken); !errors.Is(err, devices.ErrUnreachable) {
		t.Fatalf("another device: %v", err)
	}

	dead, _ := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	deadCfg := &devices.Config{Addr: dead.LocalAddr().String()}
	dead.Close()
	if _, _, err := d.Read(ctxFor(t, 5*time.Second), deadCfg, devToken); !errors.Is(err, devices.ErrUnreachable) {
		t.Fatalf("nothing there: %v", err)
	}

	legacy := newFakeDevice(t, "rockrobo.vacuum.v1")
	if _, _, err := d.Read(ctxFor(t, 5*time.Second), &devices.Config{Addr: legacy.addr()}, devToken); !errors.Is(err, devices.ErrUnsupported) {
		t.Fatalf("legacy: %v", err)
	}
}

func TestBuildLimitsAndEnums(t *testing.T) {
	sp := &spec{Model: "x.sensor.big", Type: "urn:miot-spec-v2:device:temperature-humidity-sensor:0000A00A:x-big:1"}
	s := service{IID: 2, Name: "environment", Desc: "Environment"}
	for i := 1; i <= 40; i++ {
		s.Props = append(s.Props, prop{IID: i, Name: "level", Desc: fmt.Sprintf("Level %d", i), Format: "uint8", Access: "rw", Range: []float64{0, 10, 1}})
	}
	s.Props = append(s.Props,
		prop{IID: 41, Name: "x", Desc: "Dup", Format: "uint8", Access: "r", List: []choice{{1, "Same"}, {2, "Same"}, {3, ""}}},
		prop{IID: 42, Name: "y", Desc: "Many", Format: "uint8", Access: "r", List: make([]choice, 30)})
	sp.Services = []service{s}
	md := build(sp, &devices.Config{}, "")
	if err := wifi.Check(md.m); err != nil {
		t.Fatal(err)
	}
	if len(md.m.States) != 32 || len(md.m.Actions) != 32 || len(md.states) != 32 || len(md.actions) != 32 {
		t.Fatalf("%d states, %d actions", len(md.m.States), len(md.m.Actions))
	}
	if md.m.Name != "Sensor Xiaomi" {
		t.Fatalf("name %q", md.m.Name)
	}

	tests := []struct {
		p    prop
		want []string
		ok   bool
	}{
		{prop{Format: "uint8", List: []choice{{1, "Same"}, {2, "Same"}, {3, ""}}}, []string{"Same", "Same 2", "3"}, true},
		{prop{Format: "uint8", List: []choice{{0, "A very long description of a mode that goes on"}}}, []string{"A very long description of a mo…"}, true},
		{prop{Format: "uint8", List: make([]choice, 25)}, nil, false},
		{prop{Format: "bool", List: []choice{{0, "Off"}}}, nil, false},
	}
	for _, tt := range tests {
		got, ok := enumOf(&tt.p)
		if fmt.Sprint(got) != fmt.Sprint(tt.want) || ok != tt.ok {
			t.Errorf("%+v: %q %v", tt.p.List, got, ok)
		}
	}

	big := &prop{Format: "uint8", List: []choice{{1, "One"}}}
	for i := 2; i <= 30; i++ {
		big.List = append(big.List, choice{float64(i), ""})
	}
	if v, _ := stateValue(big, 1.0); v != "One" {
		t.Fatalf("a long list: %v", v)
	}
	if v, _ := stateValue(big, 7.0); v != "7" {
		t.Fatalf("a long list without a description: %v", v)
	}
}

func TestMultiGang(t *testing.T) {
	sp := &spec{Model: "x.switch.b3", Type: "urn:miot-spec-v2:device:switch:0000A003:x-b3:1"}
	for i := 2; i <= 4; i++ {
		sp.Services = append(sp.Services, service{IID: i, Name: "switch", Desc: "Switch", Props: []prop{{IID: 1, Name: "on", Format: "bool", Access: "rwn"}}})
	}
	md := build(sp, &devices.Config{}, "")
	if err := wifi.Check(md.m); err != nil {
		t.Fatal(err)
	}
	var titles []string
	for _, s := range md.m.States {
		titles = append(titles, s.Title)
	}
	for _, a := range md.m.Actions[:2] {
		titles = append(titles, a.Title)
	}
	if strings.Join(titles, "|") != "Switched on 1|Switched on 2|Switched on 3|Turn on 1|Turn off 1" {
		t.Fatalf("titles %v", titles)
	}
}
