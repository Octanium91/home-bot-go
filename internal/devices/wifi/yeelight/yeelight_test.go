package yeelight

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Octanium91/home-bot-go/internal/devices"
	"github.com/Octanium91/home-bot-go/internal/devices/wifi"
)

var _ devices.Driver = (*Driver)(nil)

// reply is the search response of section 3.1, for a light at loc.
func reply(id, loc string) string {
	return "HTTP/1.1 200 OK\r\nCache-Control: max-age=3600\r\nDate: \r\nExt: \r\n" +
		"Location: yeelight://" + loc + "\r\nServer: POSIX UPnP/1.0 YGLC/1\r\n" +
		"id: " + id + "\r\nmodel: color\r\nfw_ver: 18\r\n" +
		"support: get_prop set_default set_power toggle set_bright start_cf stop_cf set_scene cron_add cron_get cron_del set_ct_abx set_rgb\r\n" +
		"power: on\r\nbright: 100\r\ncolor_mode: 2\r\nct: 4000\r\nrgb: 16711680\r\nhue: 100\r\nsat: 35\r\nname: my_bulb\r\n"
}

func TestDiscover(t *testing.T) {
	pc, err := net.ListenPacket("udp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer pc.Close()
	got := make(chan string, 8)
	go func() {
		buf := make([]byte, 2048)
		for {
			n, from, err := pc.ReadFrom(buf)
			if err != nil {
				return
			}
			got <- string(buf[:n])
			// Two lights answer every search; one of them twice.
			pc.WriteTo([]byte(reply("0x000000000015243f", "192.0.2.40:55443")), from)
			pc.WriteTo([]byte(reply("0x000000000015243f", "192.0.2.40:55443")), from)
			pc.WriteTo([]byte(reply("0x0000000000aaaaaa", "192.0.2.41:55443")), from)
			pc.WriteTo([]byte("HTTP/1.1 200 OK\r\nST: upnp:rootdevice\r\n\r\n"), from)
		}
	}()
	d := New()
	d.search = pc.LocalAddr().String()
	d.resend = 50 * time.Millisecond
	ctx, cancel := context.WithTimeout(context.Background(), 400*time.Millisecond)
	defer cancel()
	found, err := d.Discover(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(found) != 2 {
		t.Fatalf("found %+v", found)
	}
	want := devices.Found{Brand: "yeelight", ID: "0x000000000015243f", Addr: "192.0.2.40:55443", Model: "color", Name: "my_bulb", Version: "18",
		Extra: map[string]string{"support": "get_prop set_default set_power toggle set_bright start_cf stop_cf set_scene cron_add cron_get cron_del set_ct_abx set_rgb"}}
	if fmt.Sprint(found[0]) != fmt.Sprint(want) {
		t.Errorf("got %+v\nwant %+v", found[0], want)
	}
	msg := <-got
	for _, h := range []string{"M-SEARCH * HTTP/1.1\r\n", "MAN: \"ssdp:discover\"\r\n", "ST: wifi_bulb\r\n"} {
		if !strings.Contains(msg, h) {
			t.Errorf("search %q lacks %q", msg, h)
		}
	}
	if n := len(got) + 1; n < 2 || n > d.repeats {
		t.Errorf("%d searches", n)
	}
}

// light is a fake light's control port.
type light struct {
	props []any
	ln    net.Listener
	mu    sync.Mutex
	cmds  []string
	fail  string // a method answered with an error
}

func newLight(t *testing.T, props ...any) *light {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	l := &light{props: props, ln: ln}
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go l.serve(c)
		}
	}()
	t.Cleanup(func() { ln.Close() })
	return l
}

func (l *light) serve(c net.Conn) {
	defer c.Close()
	r := bufio.NewReader(c)
	for {
		line, err := r.ReadString('\n')
		if err != nil {
			return
		}
		if !strings.HasSuffix(line, "\r\n") {
			return
		}
		var cmd struct {
			ID     int    `json:"id"`
			Method string `json:"method"`
			Params []any  `json:"params"`
		}
		if json.Unmarshal([]byte(line), &cmd) != nil {
			return
		}
		p, _ := json.Marshal(cmd.Params)
		l.mu.Lock()
		l.cmds = append(l.cmds, cmd.Method+" "+string(p))
		l.mu.Unlock()
		// A notification comes first, as section 4.3 allows.
		fmt.Fprintf(c, "{\"method\":\"props\",\"params\":{\"power\":\"on\"}}\r\n")
		switch {
		case cmd.Method == l.fail:
			fmt.Fprintf(c, "{\"id\":%d, \"error\":{\"code\":-1, \"message\":\"unsupported method\"}}\r\n", cmd.ID)
		case cmd.Method == "get_prop":
			b, _ := json.Marshal(l.props)
			fmt.Fprintf(c, "{\"id\":%d, \"result\":%s}\r\n", cmd.ID, b)
		default:
			fmt.Fprintf(c, "{\"id\":%d, \"result\":[\"ok\"]}\r\n", cmd.ID)
		}
	}
}

func (l *light) last() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.cmds[len(l.cmds)-1]
}

func TestProbe(t *testing.T) {
	l := newLight(t, "on", "100", "4000", "16711680", "2", "my_bulb")
	d := New()
	f, err := d.Probe(context.Background(), l.ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	if f.ID != l.ln.Addr().String() || f.Name != "my_bulb" || f.Brand != "yeelight" {
		t.Errorf("found %+v", f)
	}
	// The default port is the control port.
	_, port, _ := net.SplitHostPort(l.ln.Addr().String())
	d.port = port
	if _, err := d.Probe(context.Background(), "127.0.0.1"); err != nil {
		t.Errorf("without a port: %v", err)
	}
	// A closed port: LAN control off, or not a Yeelight.
	ln, _ := net.Listen("tcp", "127.0.0.1:0")
	closed := ln.Addr().String()
	ln.Close()
	if _, err := d.Probe(context.Background(), closed); !errors.Is(err, devices.ErrNotThis) {
		t.Errorf("closed: %v", err)
	}
}

func TestRead(t *testing.T) {
	full := "get_prop set_power toggle set_bright set_ct_abx set_rgb"
	tests := []struct {
		name    string
		props   []any
		support string
		want    map[string]any
		actions string
	}{
		{"color", []any{"on", "100", "4000", "16711680", "2", "my_bulb"}, full,
			map[string]any{"on": true, "brightness": 100.0, "color_temp": 4000.0, "color": "#ff0000"},
			"turn_on,turn_off,set_brightness,set_color_temp"},
		{"mono", []any{"off", "30", "", "", "", ""}, "get_prop set_power toggle set_bright",
			map[string]any{"on": false, "brightness": 30.0},
			"turn_on,turn_off,set_brightness"},
		{"support unknown", []any{"on", "50", "2700", "", "2", ""}, "",
			map[string]any{"on": true, "brightness": 50.0, "color_temp": 2700.0},
			"turn_on,turn_off,set_brightness,set_color_temp"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			l := newLight(t, tt.props...)
			cfg := &devices.Config{Brand: "yeelight", Addr: l.ln.Addr().String(), Model: "color"}
			if tt.support != "" {
				cfg.Extra = map[string]string{"support": tt.support}
			}
			m, v, err := New().Read(context.Background(), cfg, "")
			if err != nil {
				t.Fatal(err)
			}
			if err := wifi.Check(m); err != nil {
				t.Fatalf("manifest: %v", err)
			}
			if fmt.Sprint(v) != fmt.Sprint(tt.want) {
				t.Errorf("values %v, want %v", v, tt.want)
			}
			var ids []string
			for _, a := range m.Actions {
				ids = append(ids, a.ID)
			}
			if strings.Join(ids, ",") != tt.actions {
				t.Errorf("actions %v", ids)
			}
			if got := l.last(); got != `get_prop ["power","bright","ct","rgb","color_mode","name"]` {
				t.Errorf("command %s", got)
			}
		})
	}
}

func TestAct(t *testing.T) {
	tests := []struct {
		action  string
		params  map[string]any
		support string
		fail    string
		cmd     string
		ok      bool
		err     bool
	}{
		{action: "turn_on", cmd: `set_power ["on","smooth",500]`, ok: true},
		{action: "turn_off", cmd: `set_power ["off","smooth",500]`, ok: true},
		{action: "set_brightness", params: map[string]any{"brightness": 42.0}, cmd: `set_bright [42,"smooth",500]`, ok: true},
		{action: "set_color_temp", params: map[string]any{"color_temp": 2700.0}, cmd: `set_ct_abx [2700,"smooth",500]`, ok: true},
		{action: "set_color_temp", params: map[string]any{"color_temp": 2700.0}, fail: "set_ct_abx", cmd: `set_ct_abx [2700,"smooth",500]`, ok: false},
		{action: "set_color_temp", params: map[string]any{"color_temp": 2700.0}, support: "get_prop set_power set_bright", err: true},
		{action: "set_mode", err: true},
	}
	for _, tt := range tests {
		t.Run(tt.action+tt.fail+tt.support, func(t *testing.T) {
			l := newLight(t)
			l.fail = tt.fail
			cfg := &devices.Config{Addr: l.ln.Addr().String()}
			if tt.support != "" {
				cfg.Extra = map[string]string{"support": tt.support}
			}
			res, err := New().Act(context.Background(), cfg, "", tt.action, tt.params)
			if tt.err {
				if err == nil {
					t.Error("no error")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if res.OK != tt.ok || l.last() != tt.cmd {
				t.Errorf("result %+v, command %s, want %s", res, l.last(), tt.cmd)
			}
		})
	}
}
