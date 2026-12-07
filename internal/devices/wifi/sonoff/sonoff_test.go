package sonoff

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"sync"
	"testing"

	"github.com/Octanium91/home-bot-go/internal/devices"
	"github.com/Octanium91/home-bot-go/internal/devices/wifi"
)

var _ devices.Driver = (*Driver)(nil)

// The answers of /zeroconf/info in the docs: a BASICR3 and a MINIR3.
const (
	infoPlug = `{"seq":2,"error":0,"data":{"switch":"off","startup":"off","pulse":"off","pulseWidth":500,"ssid":"eWeLink","otaUnlock":false,"fwVersion":"3.5.0","deviceid":"100000140e","bssid":"ec:17:2f:3d:15:e","signalStrength":-25}}`
	infoR3   = `{"seq":2,"error":0,"data":{"switches":[{"switch":"on","outlet":0},{"switch":"off","outlet":1},{"switch":"off","outlet":2},{"switch":"off","outlet":3}],"configure":[{"outlet":0,"startup":"on"}],"sledOnline":"on","fwVersion":"3.4.1","deviceid":"100000140e","bssid":"xx:xx:xx:xx:xx:xx","signalStrength":-67}}`
)

type fake struct {
	info string
	err  int // an error code for every call

	mu   sync.Mutex
	path string
	body map[string]any
}

func (f *fake) handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || !strings.HasPrefix(r.URL.Path, "/zeroconf/") {
			http.NotFound(w, r)
			return
		}
		var body map[string]any
		b, _ := io.ReadAll(r.Body)
		if json.Unmarshal(b, &body) != nil {
			io.WriteString(w, `{"seq":1,"error":400}`)
			return
		}
		f.mu.Lock()
		f.path, f.body = r.URL.Path, body
		f.mu.Unlock()
		if f.err != 0 {
			fmt.Fprintf(w, `{"seq":1,"error":%d}`, f.err)
			return
		}
		if r.URL.Path == "/zeroconf/info" {
			io.WriteString(w, f.info)
			return
		}
		io.WriteString(w, `{"seq":3,"error":0}`)
	})
}

func addrOf(s *httptest.Server) string { return strings.TrimPrefix(s.URL, "http://") }

func TestDiscover(t *testing.T) {
	lo := netip.MustParseAddr("192.0.2.50")
	env := &devices.ScanEnv{Services: func(context.Context) []devices.Service {
		return []devices.Service{
			{Type: "_ewelink._tcp", Instance: "eWeLink_1000806ace", Addr: lo, Port: 8081, TXT: map[string]string{
				"txtvers": "1", "id": "1000806ace", "type": "diy_plug", "apivers": "1", "seq": "853",
				"data1": `{"switch":"off","startup":"off","pulse":"off",`, "data2": `"pulseWidth":500,"rssi":-70,"fwVersion":"3.6.0"}`}},
			{Type: "_ewelink._tcp", Instance: "eWeLink_1000aaaaaa", Addr: lo, Port: 8081, TXT: map[string]string{
				"txtvers": "1", "id": "1000aaaaaa", "type": "plug", "apivers": "1", "seq": "3", "encrypt": "true", "iv": "MTIzNDU2Nzg5MDEyMzQ1Ng==", "data1": "c2VjcmV0"}},
			{Type: "_http._tcp", Instance: "eWeLink_x", Addr: lo, Port: 80},
		}
	}}
	found, err := New().Discover(context.Background(), env)
	if err != nil {
		t.Fatal(err)
	}
	want := []devices.Found{
		{Brand: "sonoff", ID: "1000806ace", Addr: "192.0.2.50:8081", Model: "diy_plug", Version: "3.6.0"},
		{Brand: "sonoff", ID: "1000aaaaaa", Addr: "192.0.2.50:8081", Model: "plug", Need: devices.NeedUnsupported, Why: devices.WhySonoffStock},
	}
	if fmt.Sprint(found) != fmt.Sprint(want) {
		t.Errorf("got %+v\nwant %+v", found, want)
	}
}

func TestProbe(t *testing.T) {
	plug := httptest.NewServer((&fake{info: infoPlug}).handler())
	defer plug.Close()
	stock := httptest.NewServer((&fake{err: 401}).handler())
	defer stock.Close()
	other := httptest.NewServer(http.NotFoundHandler())
	defer other.Close()
	tests := []struct {
		name, addr string
		want       devices.Found
		err        error
	}{
		{"diy", addrOf(plug), devices.Found{Brand: "sonoff", ID: "100000140e", Addr: addrOf(plug), Version: "3.5.0"}, nil},
		{"stock", addrOf(stock), devices.Found{Brand: "sonoff", ID: addrOf(stock), Addr: addrOf(stock), Need: devices.NeedUnsupported, Why: devices.WhySonoffStock}, nil},
		{"other", addrOf(other), devices.Found{}, devices.ErrNotThis},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := New().Probe(context.Background(), tt.addr)
			if !errors.Is(err, tt.err) {
				t.Fatalf("err %v", err)
			}
			if fmt.Sprint(got) != fmt.Sprint(tt.want) {
				t.Errorf("got %+v\nwant %+v", got, tt.want)
			}
		})
	}
	// An address without a port is asked on 8081 (here: the test's port).
	d := New()
	host, port, _ := net.SplitHostPort(addrOf(plug))
	d.port = port
	if f, err := d.Probe(context.Background(), host); err != nil || f.Addr != addrOf(plug) {
		t.Errorf("without a port: %+v %v", f, err)
	}
}

func TestRead(t *testing.T) {
	tests := []struct {
		name, info string
		want       map[string]any
		actions    string
	}{
		{"plug", infoPlug, map[string]any{"on": false, "signal": -25.0}, "turn_on,turn_off"},
		{"minir3", infoR3, map[string]any{"on_1": true, "on_2": false, "on_3": false, "on_4": false, "signal": -67.0},
			"turn_on_1,turn_off_1,turn_on_2,turn_off_2,turn_on_3,turn_off_3,turn_on_4,turn_off_4"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := &fake{info: tt.info}
			s := httptest.NewServer(f.handler())
			defer s.Close()
			cfg := &devices.Config{Brand: "sonoff", ID: "100000140e", Addr: addrOf(s), Model: "diy_plug"}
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
			if f.body["deviceid"] != "100000140e" || f.path != "/zeroconf/info" {
				t.Errorf("request %s %v", f.path, f.body)
			}
		})
	}
	s := httptest.NewServer((&fake{err: 401}).handler())
	defer s.Close()
	if _, _, err := New().Read(context.Background(), &devices.Config{Addr: addrOf(s)}, ""); !errors.Is(err, devices.ErrUnsupported) {
		t.Errorf("encrypted: %v", err)
	}
}

func TestAct(t *testing.T) {
	tests := []struct {
		action string
		err    int
		path   string
		data   string
		ok     bool
		fails  bool
	}{
		{action: "turn_on", path: "/zeroconf/switch", data: `{"switch":"on"}`, ok: true},
		{action: "turn_off", path: "/zeroconf/switch", data: `{"switch":"off"}`, ok: true},
		{action: "turn_on_3", path: "/zeroconf/switches", data: `{"switches":[{"outlet":2,"switch":"on"}]}`, ok: true},
		{action: "turn_off_1", path: "/zeroconf/switches", data: `{"switches":[{"outlet":0,"switch":"off"}]}`, ok: true},
		{action: "turn_on", err: 422, path: "/zeroconf/switch", data: `{"switch":"on"}`, ok: false},
		{action: "turn_on_0", fails: true},
		{action: "set_mode", fails: true},
	}
	for _, tt := range tests {
		t.Run(tt.action, func(t *testing.T) {
			f := &fake{err: tt.err}
			s := httptest.NewServer(f.handler())
			defer s.Close()
			res, err := New().Act(context.Background(), &devices.Config{ID: "100000140e", Addr: addrOf(s)}, "", tt.action, nil)
			if tt.fails {
				if err == nil {
					t.Error("no error")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			data, _ := json.Marshal(f.body["data"])
			if res.OK != tt.ok || f.path != tt.path || string(data) != tt.data || f.body["deviceid"] != "100000140e" {
				t.Errorf("result %+v, %s %s", res, f.path, data)
			}
		})
	}
}
