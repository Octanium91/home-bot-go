package tasmota

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Octanium91/home-bot-go/internal/devices"
	"github.com/Octanium91/home-bot-go/internal/devices/wifi"
)

var _ devices.Driver = (*Driver)(nil)

// fake is a Tasmota's /cm, with the password check of HandleHttpCommand.
type fake struct {
	password string
	status   string // testdata file of Status 0
	answer   string // the answer to any other command

	mu   sync.Mutex
	last string
}

func (f *fake) handler(t *testing.T) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/cm" {
			http.NotFound(w, r)
			return
		}
		q := r.URL.Query()
		if f.password != "" && (q.Get("user") != "admin" || q.Get("password") != f.password) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusUnauthorized)
			io.WriteString(w, `{"WARNING":"Need user=<username>&password=<password>"}`)
			return
		}
		cmd := q.Get("cmnd")
		f.mu.Lock()
		f.last = cmd
		f.mu.Unlock()
		if cmd == "Status 0" {
			b, err := os.ReadFile("testdata/" + f.status)
			if err != nil {
				t.Fatal(err)
			}
			w.Write(b)
			return
		}
		io.WriteString(w, f.answer)
	})
}

func addrOf(s *httptest.Server) string { return strings.TrimPrefix(s.URL, "http://") }

func TestProbe(t *testing.T) {
	open := httptest.NewServer((&fake{status: "status0_relays.json"}).handler(t))
	defer open.Close()
	locked := httptest.NewServer((&fake{password: "pw", status: "status0_relays.json"}).handler(t))
	defer locked.Close()
	other := httptest.NewServer(http.NotFoundHandler())
	defer other.Close()
	html := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, "<html>") }))
	defer html.Close()

	lockedHost := addrOf(locked)[:strings.LastIndex(addrOf(locked), ":")]
	tests := []struct {
		name string
		addr string
		want devices.Found
		err  error
	}{
		{"open", addrOf(open), devices.Found{Brand: "tasmota", ID: "AA:BB:CC:AB:CD:EF", Addr: addrOf(open), Model: "Sonoff Dual R3", Name: "Boiler", Version: "14.3.0(release-tasmota32)"}, nil},
		{"password", addrOf(locked), devices.Found{Brand: "tasmota", ID: lockedHost, Addr: addrOf(locked), Need: devices.NeedPassword}, nil},
		{"404", addrOf(other), devices.Found{}, devices.ErrNotThis},
		{"html", addrOf(html), devices.Found{}, devices.ErrNotThis},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := New().Probe(context.Background(), tt.addr)
			if !errors.Is(err, tt.err) {
				t.Fatalf("err %v, want %v", err, tt.err)
			}
			if fmt.Sprint(got) != fmt.Sprint(tt.want) {
				t.Errorf("got %+v\nwant %+v", got, tt.want)
			}
		})
	}
}

func TestRead(t *testing.T) {
	tests := []struct {
		name, password, secret, status string
		want                           map[string]any
		actions                        []string
		err                            error
	}{
		{name: "relays", status: "status0_relays.json",
			want: map[string]any{
				"on_1": true, "on_2": false, "power_1": 25.0, "power_2": 0.0, "voltage": 230.0, "current_1": 0.13,
				"energy_today": 0.456, "energy": 12.345, "temperature_1": 20.5, "temperature_4": 55.0, "humidity": 48.3, "signal": -62.0,
			},
			actions: []string{"turn_on_1", "turn_off_1", "turn_on_2", "turn_off_2"}},
		{name: "bulb", password: "pw", secret: "pw", status: "status0_bulb.json",
			want:    map[string]any{"on": true, "brightness": 60.0, "color_temp": 4000.0, "signal": -40.0},
			actions: []string{"turn_on", "turn_off", "set_brightness", "set_color_temp"}},
		{name: "wrong password", password: "pw", secret: "no", status: "status0_bulb.json", err: devices.ErrAuth},
		{name: "no password", password: "pw", status: "status0_bulb.json", err: devices.ErrAuth},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := httptest.NewServer((&fake{password: tt.password, status: tt.status}).handler(t))
			defer s.Close()
			cfg := &devices.Config{Brand: "tasmota", Addr: addrOf(s)}
			m, v, err := New().Read(context.Background(), cfg, tt.secret)
			if !errors.Is(err, tt.err) {
				t.Fatalf("err %v, want %v", err, tt.err)
			}
			if err != nil {
				return
			}
			if err := wifi.Check(m); err != nil {
				t.Fatalf("manifest: %v", err)
			}
			for k, w := range tt.want {
				if v[k] != w {
					t.Errorf("%s = %v, want %v", k, v[k], w)
				}
			}
			for _, s := range m.States {
				if _, ok := v[s.ID]; !ok {
					t.Errorf("state %s without a value", s.ID)
				}
			}
			var ids []string
			for _, a := range m.Actions {
				ids = append(ids, a.ID)
			}
			if strings.Join(ids, ",") != strings.Join(tt.actions, ",") {
				t.Errorf("actions %v, want %v", ids, tt.actions)
			}
			if _, ok := v["pressure"]; ok {
				t.Error("pressure is not in the vocabulary")
			}
			if cfg.Version == "" {
				t.Error("version not learnt")
			}
		})
	}
}

func TestAct(t *testing.T) {
	tests := []struct {
		action string
		params map[string]any
		answer string
		cmd    string
		ok     bool
		err    bool
	}{
		{action: "turn_on_2", answer: `{"POWER2":"ON"}`, cmd: "Power2 ON", ok: true},
		{action: "turn_off", answer: `{"POWER":"OFF"}`, cmd: "Power OFF", ok: true},
		{action: "turn_on", answer: `{"POWER1":"ON"}`, cmd: "Power ON", ok: true},
		{action: "turn_on_1", answer: `{"POWER":"ON"}`, cmd: "Power1 ON", ok: true},
		{action: "turn_on_1", answer: `{"POWER1":"OFF"}`, cmd: "Power1 ON", ok: false},
		{action: "set_brightness", params: map[string]any{"brightness": 42.0}, answer: `{"POWER":"ON","Dimmer":42}`, cmd: "Dimmer 42", ok: true},
		{action: "set_color_temp", params: map[string]any{"color_temp": 2700.0}, answer: `{"CT":370}`, cmd: "CT 370", ok: true},
		{action: "set_color_temp", params: map[string]any{"color_temp": 6500.0}, answer: `{"CT":154}`, cmd: "CT 154", ok: true},
		{action: "turn_on_x", err: true},
		{action: "set_mode", err: true},
		{action: "turn_on_2", answer: `{"Command":"Unknown"}`, cmd: "Power2 ON", ok: false},
	}
	for _, tt := range tests {
		t.Run(tt.action+tt.cmd, func(t *testing.T) {
			f := &fake{password: "pw", answer: tt.answer}
			s := httptest.NewServer(f.handler(t))
			defer s.Close()
			res, err := New().Act(context.Background(), &devices.Config{Addr: addrOf(s)}, "pw", tt.action, tt.params)
			if tt.err {
				if err == nil {
					t.Error("no error")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if res.OK != tt.ok || f.last != tt.cmd {
				t.Errorf("result %+v, command %q, want %q", res, f.last, tt.cmd)
			}
		})
	}
	t.Run("wrong password", func(t *testing.T) {
		s := httptest.NewServer((&fake{password: "pw"}).handler(t))
		defer s.Close()
		if _, err := New().Act(context.Background(), &devices.Config{Addr: addrOf(s)}, "no", "turn_on", nil); !errors.Is(err, devices.ErrAuth) {
			t.Errorf("err %v", err)
		}
	})
}

func TestDiscover(t *testing.T) {
	s := httptest.NewServer((&fake{status: "status0_bulb.json"}).handler(t))
	defer s.Close()
	port, _ := strconv.Atoi(s.URL[strings.LastIndex(s.URL, ":")+1:])
	d := New()
	d.webPort = port
	env := &devices.ScanEnv{WebHosts: func(context.Context) []netip.Addr {
		// The same host twice is one device.
		return []netip.Addr{netip.MustParseAddr("127.0.0.1"), netip.MustParseAddr("127.0.0.1")}
	}}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	found, err := d.Discover(ctx, env)
	if err != nil {
		t.Fatal(err)
	}
	if len(found) != 1 || found[0].ID != "11:22:33:12:34:56" || found[0].Model != "Athom LB01" {
		t.Errorf("found %+v", found)
	}
	if f, _ := d.Discover(ctx, &devices.ScanEnv{}); f != nil {
		t.Errorf("without hosts %+v", f)
	}
}
