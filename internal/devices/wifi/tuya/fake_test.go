package tuya

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net"
	"reflect"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/Octanium91/home-bot-go/internal/devices"
	"github.com/Octanium91/home-bot-go/internal/devices/wifi"
)

// fakeDevice is the device side of the protocol on 127.0.0.1, with the
// codec of the package: it answers queries with its data points and takes
// controls. It drops a connection whose frames do not check with its key.
type fakeDevice struct {
	t       *testing.T
	version string
	key     []byte
	dev22   bool // answers DP_QUERY with "data unvalid"
	ln      net.Listener

	mu  sync.Mutex
	dps map[string]any
}

func newFake(t *testing.T, version, key string, dps map[string]any) *fakeDevice {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	f := &fakeDevice{t: t, version: version, key: []byte(key), ln: ln, dps: dps}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go f.serve(c)
		}
	}()
	return f
}

func (f *fakeDevice) addr() string { return f.ln.Addr().String() }

func (f *fakeDevice) get(dp string) any {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.dps[dp]
}

// fakeConn is one connection of the fake device.
type fakeConn struct {
	*fakeDevice
	c   net.Conn
	key []byte // the session key once negotiated
	seq uint32
	rn  []byte
	ln  []byte
}

func (f *fakeDevice) serve(c net.Conn) {
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(5 * time.Second))
	fc := &fakeConn{fakeDevice: f, c: c, key: f.key, rn: []byte("fedcba9876543210")}
	r := bufio.NewReader(c)
	for {
		b, err := readFrame(r)
		if err != nil {
			return
		}
		if !fc.handle(b) {
			return
		}
	}
}

// open reads a client's frame; false when it does not check with the key.
func (fc *fakeConn) open(b []byte) (frame, []byte, bool) {
	var k []byte
	if fc.version == "3.4" || fc.version == "3.5" {
		k = fc.key
	}
	fr, err := unpack(b, k, retNone)
	if err != nil {
		return frame{}, nil, false
	}
	p := fr.payload
	switch fc.version {
	case "3.1":
		if fr.cmd == cmdControl {
			if p, err = open31(fc.key, p); err != nil {
				return frame{}, nil, false
			}
		}
	case "3.3":
		p = trimHeader(p, "3.3", false)
		if p, err = decryptECB(fc.key, p); err != nil {
			return frame{}, nil, false
		}
	case "3.4":
		if p, err = decryptECB(fc.key, p); err != nil {
			return frame{}, nil, false
		}
		p = trimHeader(p, "3.4", false)
	case "3.5":
		p = trimHeader(p, "3.5", false)
	}
	return fr, p, true
}

// reply sends a device's frame; header puts the version header first.
func (fc *fakeConn) reply(cmd uint32, payload []byte, header bool) {
	fc.seq++
	var zero uint32
	var b []byte
	switch fc.version {
	case "3.1":
		b = pack55AA(fc.seq, cmd, &zero, payload, nil)
	case "3.3":
		var p []byte
		if len(payload) > 0 {
			p, _ = encryptECB(fc.key, payload, true)
			if header {
				p = append(versionHeader("3.3"), p...)
			}
		}
		b = pack55AA(fc.seq, cmd, &zero, p, nil)
	case "3.4":
		p := payload
		if len(p) > 0 {
			if header {
				p = append(versionHeader("3.4"), p...)
			}
			p, _ = encryptECB(fc.key, p, true)
		}
		b = pack55AA(fc.seq, cmd, &zero, p, fc.key)
	case "3.5":
		p := payload
		if header && len(p) > 0 {
			p = append(versionHeader("3.5"), p...)
		}
		b, _ = pack6699(fc.seq, cmd, &zero, p, fc.key, randomBytes(12))
	}
	_, _ = fc.c.Write(b)
}

func (fc *fakeConn) dpsJSON(want map[string]any) []byte {
	fc.mu.Lock()
	defer fc.mu.Unlock()
	dps := map[string]any{}
	for k, v := range fc.dps {
		if _, ok := want[k]; want == nil || ok {
			dps[k] = v
		}
	}
	if fc.version == "3.4" || fc.version == "3.5" {
		return marshal(map[string]any{"protocol": 4, "t": vecTime, "data": map[string]any{"dps": dps}})
	}
	return marshal(map[string]any{"devId": vecID, "dps": dps})
}

func (fc *fakeConn) set(dps map[string]any) {
	fc.mu.Lock()
	for k, v := range dps {
		fc.dps[k] = v
	}
	fc.mu.Unlock()
	fc.reply(cmdControl, nil, false)
	fc.reply(cmdStatus, fc.dpsJSON(dps), true)
}

// handle answers one frame; false drops the connection.
func (fc *fakeConn) handle(b []byte) bool {
	fr, p, ok := fc.open(b)
	if !ok {
		return false
	}
	switch fr.cmd {
	case cmdSessStart:
		fc.ln = p
		inner := append(bytes.Clone(fc.rn), hmacSHA256(fc.key, p)...)
		if fc.version == "3.4" {
			inner, _ = encryptECB(fc.key, inner, true)
			fc.seq++
			var zero uint32
			_, _ = fc.c.Write(pack55AA(fc.seq, cmdSessResp, &zero, inner, fc.key))
			return true
		}
		fc.seq++
		var zero uint32
		out, _ := pack6699(fc.seq, cmdSessResp, &zero, inner, fc.key, randomBytes(12))
		_, _ = fc.c.Write(out)
	case cmdSessFinish:
		if !bytes.Equal(p, hmacSHA256(fc.key, fc.rn)) {
			return false
		}
		k, err := sessionKey(fc.version, fc.key, fc.ln, fc.rn)
		if err != nil {
			return false
		}
		fc.key = k
	case cmdDPQuery, cmdDPQueryNew:
		if fc.dev22 {
			fc.reply(fr.cmd, []byte("json obj data unvalid"), false)
			return true
		}
		fc.reply(fr.cmd, nil, false) // an acknowledgement first, as some do
		fc.reply(fr.cmd, fc.dpsJSON(nil), false)
	case cmdControl, cmdControlNew:
		var m map[string]any
		if err := json.Unmarshal(p, &m); err != nil {
			return false
		}
		dps, _ := dpsOf(m)
		query := fr.cmd == cmdControlNew && m["data"] == nil
		for _, v := range dps {
			if v != nil {
				query = false
			}
		}
		if query {
			fc.reply(cmdStatus, fc.dpsJSON(dps), true)
			return true
		}
		fc.set(dps)
	default:
		return false
	}
	return true
}

func plugDPS() map[string]any {
	return map[string]any{"1": true, "9": float64(0), "18": float64(250), "19": float64(575), "20": float64(2301)}
}

func testCtx(t *testing.T) context.Context {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	t.Cleanup(cancel)
	return ctx
}

func TestReadAct(t *testing.T) {
	for _, v := range []string{"3.1", "3.3", "3.4", "3.5"} {
		t.Run(v, func(t *testing.T) {
			dev := newFake(t, v, vecKey, plugDPS())
			cfg := &devices.Config{Brand: devices.BrandTuya, ID: vecID, Addr: dev.addr(), Version: v}
			d := New()
			m, state, err := d.Read(testCtx(t), cfg, vecKey)
			if err != nil {
				t.Fatal(err)
			}
			if err := wifi.Check(m); err != nil {
				t.Fatal(err)
			}
			want := map[string]any{"on": true, "power": 57.5, "voltage": 230.1, "current": 0.25, "value_9": float64(0)}
			if !reflect.DeepEqual(state, want) {
				t.Errorf("state = %v", state)
			}
			if m.Name != "Smart plug Tuya" {
				t.Errorf("name = %q", m.Name)
			}
			res, err := d.Act(testCtx(t), cfg, vecKey, "turn_off", map[string]any{})
			if err != nil || !res.OK {
				t.Fatalf("act = %+v, %v", res, err)
			}
			if got := dev.get("1"); got != false {
				t.Errorf("dp 1 = %v after turn_off", got)
			}
		})
	}
}

func TestWrongKey(t *testing.T) {
	for _, v := range []string{"3.3", "3.4", "3.5"} {
		t.Run(v, func(t *testing.T) {
			dev := newFake(t, v, vecKey, plugDPS())
			cfg := &devices.Config{Brand: devices.BrandTuya, ID: vecID, Addr: dev.addr(), Version: v}
			_, _, err := New().Read(testCtx(t), cfg, "0123456789abcdef")
			if !errors.Is(err, devices.ErrAuth) {
				t.Errorf("read: %v", err)
			}
			_, err = New().Act(testCtx(t), cfg, "0123456789abcdef", "turn_on", map[string]any{})
			if !errors.Is(err, devices.ErrAuth) {
				t.Errorf("act: %v", err)
			}
		})
	}
	// A key that is not 16 characters.
	_, _, err := New().Read(testCtx(t), &devices.Config{Addr: "127.0.0.1", Version: "3.3"}, "short")
	if !errors.Is(err, devices.ErrAuth) {
		t.Errorf("short key: %v", err)
	}
}

func TestUnreachable(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()
	for _, v := range []string{"3.3", ""} {
		_, _, err = New().Read(testCtx(t), &devices.Config{ID: vecID, Addr: addr, Version: v}, vecKey)
		if !errors.Is(err, devices.ErrUnreachable) {
			t.Errorf("version %q: %v", v, err)
		}
	}
	// A device that takes the connection and says nothing.
	silent, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer silent.Close()
	go func() {
		for {
			c, err := silent.Accept()
			if err != nil {
				return
			}
			defer c.Close()
		}
	}()
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	_, _, err = New().Read(ctx, &devices.Config{ID: vecID, Addr: silent.Addr().String(), Version: "3.3"}, vecKey)
	if !errors.Is(err, devices.ErrUnreachable) {
		t.Errorf("silent: %v", err)
	}
}

// TestUnknownVersion: without a version the driver tries them in turn and
// keeps the one that answered.
func TestUnknownVersion(t *testing.T) {
	for _, v := range []string{"3.4", "3.5"} {
		dev := newFake(t, v, vecKey, plugDPS())
		cfg := &devices.Config{ID: vecID, Addr: dev.addr()}
		if _, _, err := New().Read(testCtx(t), cfg, vecKey); err != nil {
			t.Fatalf("%s: %v", v, err)
		}
		if cfg.Version != v {
			t.Errorf("version = %q, want %s", cfg.Version, v)
		}
	}
}

func TestDevice22(t *testing.T) {
	dev := newFake(t, "3.3", vecKey, map[string]any{"1": true, "2": true, "25": "abc", "101": float64(7)})
	dev.dev22 = true
	cfg := &devices.Config{ID: vecID, Addr: dev.addr(), Version: "3.3"}
	_, state, err := New().Read(testCtx(t), cfg, vecKey)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Extra[extraDevType] != "device22" || cfg.Extra[extraDPS] != "1,2,25,101" {
		t.Errorf("extra = %v", cfg.Extra)
	}
	if state["on_1"] != true || state["on_2"] != true || state["value_25"] != "abc" || state["value_101"] != float64(7) {
		t.Errorf("state = %v", state)
	}
	// The next time it is asked the device22 way at once, for the data
	// points it has.
	if _, err := New().Act(testCtx(t), cfg, vecKey, "turn_off_2", map[string]any{}); err != nil {
		t.Fatal(err)
	}
	if dev.get("2") != false {
		t.Errorf("dp 2 = %v", dev.get("2"))
	}
}

// TestActMapped: with a mapping the action is sent without a query first.
func TestActMapped(t *testing.T) {
	dev := newFake(t, "3.5", vecKey, map[string]any{"20": true, "22": float64(1000), "23": float64(500)})
	cfg := &devices.Config{ID: vecID, Addr: dev.addr(), Version: "3.5", Extra: map[string]string{"category": "dj"},
		Mapping: json.RawMessage(`{"20":{"code":"switch_led","type":"Boolean","values":{}},` +
			`"22":{"code":"bright_value_v2","type":"Integer","values":{"min":10,"max":1000,"scale":0,"step":1}},` +
			`"23":{"code":"temp_value_v2","type":"Integer","values":{"min":0,"max":1000,"scale":0,"step":1}}}`)}
	d := New()
	m, state, err := d.Read(testCtx(t), cfg, vecKey)
	if err != nil {
		t.Fatal(err)
	}
	if err := wifi.Check(m); err != nil {
		t.Fatal(err)
	}
	if want := map[string]any{"on": true, "brightness": float64(100), "color_temp": float64(50)}; !reflect.DeepEqual(state, want) {
		t.Errorf("state = %v", state)
	}
	if _, err := d.Act(testCtx(t), cfg, vecKey, "set_brightness", map[string]any{"brightness": float64(40)}); err != nil {
		t.Fatal(err)
	}
	if got := dev.get("22"); got != float64(400) {
		t.Errorf("dp 22 = %v", got)
	}
	if _, err := d.Act(testCtx(t), cfg, vecKey, "nope", nil); !errors.Is(err, devices.ErrParam) {
		t.Errorf("unknown action: %v", err)
	}
}

func TestProbe(t *testing.T) {
	if _, err := New().Probe(context.Background(), "192.168.1.5"); !errors.Is(err, devices.ErrNotThis) {
		t.Errorf("probe: %v", err)
	}
	if New().Brand() != devices.BrandTuya {
		t.Error("brand")
	}
}

// TestDiscover listens for a beacon sent to 6667 on this host. A port this
// host does not let the test bind is skipped.
func TestDiscover(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 700*time.Millisecond)
	defer cancel()
	done := make(chan []devices.Found)
	go func() {
		f, _ := New().Discover(ctx, &devices.ScanEnv{})
		done <- f
	}()
	frame := unhex(t, "beacon33")
	c, err := net.Dial("udp4", "127.0.0.1:"+strconv.Itoa(beaconPortCrypt))
	if err != nil {
		t.Skip(err)
	}
	defer c.Close()
	for i := 0; i < 5; i++ {
		time.Sleep(50 * time.Millisecond)
		_, _ = c.Write(frame)
	}
	found := <-done
	if len(found) == 0 {
		t.Skip("no beacon heard: the port is not free on this host")
	}
	if len(found) != 1 || found[0].ID != vecID || found[0].Need != devices.NeedKey {
		t.Errorf("found = %+v", found)
	}
}
