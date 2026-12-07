package shelly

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

// fake2 is a Gen2 device: /shelly and /rpc with the digest auth of the
// Gen2 docs when a password is set.
type fake2 struct {
	id, password string
	status       string // testdata file of Shelly.GetStatus
	refuse       string // a method answered with an RPC error

	mu    sync.Mutex
	calls []string // "method params"
}

func (f *fake2) handler(t *testing.T) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /shelly", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, `{"id":%q,"mac":"A8032ABE54DC","model":"SNSW-102P16EU","gen":2,"fw_id":"20230912-082039/1.0.3-g6176478","ver":"1.0.3","app":"Plus2PM","auth_en":%v,"auth_domain":null}`,
			f.id, f.password != "")
	})
	mux.HandleFunc("POST /rpc", func(w http.ResponseWriter, r *http.Request) {
		if f.password != "" && !f.authorized(r) {
			w.Header().Set("WWW-Authenticate", fmt.Sprintf(`Digest qop="auth", realm=%q, nonce="AAAAAABnTEST", algorithm=SHA-256`, f.id))
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		var req struct {
			ID     int             `json:"id"`
			Method string          `json:"method"`
			Params json.RawMessage `json:"params"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Errorf("rpc body: %v", err)
		}
		f.mu.Lock()
		f.calls = append(f.calls, strings.TrimSpace(req.Method+" "+string(req.Params)))
		f.mu.Unlock()
		var result string
		switch req.Method {
		case f.refuse:
			fmt.Fprintf(w, `{"id":%d,"src":%q,"error":{"code":-103,"message":"Invalid argument"}}`, req.ID, f.id)
			return
		case "Shelly.GetDeviceInfo":
			result = fmt.Sprintf(`{"name":null,"id":%q,"mac":"A8032ABE54DC","model":"SNSW-102P16EU","gen":2,"fw_id":"x","ver":"1.0.3","app":"Plus2PM","auth_en":true,"auth_domain":%q}`, f.id, f.id)
		case "Shelly.GetStatus":
			b, err := os.ReadFile("testdata/" + f.status)
			if err != nil {
				t.Fatal(err)
			}
			result = string(b)
		default:
			result = `{"was_on":false}`
		}
		fmt.Fprintf(w, `{"id":%d,"src":%q,"result":%s}`, req.ID, f.id, result)
	})
	return mux
}

// authorized checks a digest as the Gen2 Authentication doc defines it.
func (f *fake2) authorized(r *http.Request) bool {
	h, ok := cutPrefixFold(r.Header.Get("Authorization"), "Digest ")
	if !ok {
		return false
	}
	p := parseChallenge("Digest " + h)
	if p == nil || p["username"] != "admin" || p["realm"] != f.id || p["uri"] != "/rpc" || p["algorithm"] != "SHA-256" {
		return false
	}
	ha1 := sha("admin:" + f.id + ":" + f.password)
	ha2 := sha(r.Method + ":/rpc")
	return p["response"] == sha(ha1+":"+p["nonce"]+":"+p["nc"]+":"+p["cnonce"]+":auth:"+ha2)
}

func (f *fake2) last() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.calls) == 0 {
		return ""
	}
	return f.calls[len(f.calls)-1]
}

func addrOf(s *httptest.Server) string { return strings.TrimPrefix(s.URL, "http://") }

func checkManifest(t *testing.T, m *devices.Manifest) {
	t.Helper()
	if err := wifi.Check(m); err != nil {
		t.Fatalf("manifest: %v", err)
	}
}

func hasAction(m *devices.Manifest, id string) *devices.ActionDef {
	for i := range m.Actions {
		if m.Actions[i].ID == id {
			return &m.Actions[i]
		}
	}
	return nil
}

func TestProbe(t *testing.T) {
	gen2 := httptest.NewServer((&fake2{id: "shellyplus2pm-a8032abe54dc", password: "pw"}).handler(t))
	defer gen2.Close()
	gen1 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/shelly" {
			http.NotFound(w, r)
			return
		}
		io.WriteString(w, `{"type":"SHSW-25","mac":"AABBCCDDEEFF","auth":false,"fw":"20230913-112003/v1.14.0-gcb84623","longid":1,"num_outputs":2,"num_meters":2,"mode":"relay"}`)
	}))
	defer gen1.Close()
	other := httptest.NewServer(http.NotFoundHandler())
	defer other.Close()
	notJSON := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, "<html></html>") }))
	defer notJSON.Close()
	closed := httptest.NewServer(http.NotFoundHandler())
	closedAddr := addrOf(closed)
	closed.Close()

	tests := []struct {
		name string
		addr string
		want devices.Found
		err  error
	}{
		{"gen2", addrOf(gen2), devices.Found{Brand: "shelly", ID: "shellyplus2pm-a8032abe54dc", Addr: addrOf(gen2), Model: "SNSW-102P16EU", Version: "1.0.3", Need: devices.NeedPassword, Extra: map[string]string{"gen": "2"}}, nil},
		{"gen1", addrOf(gen1), devices.Found{Brand: "shelly", ID: "AABBCCDDEEFF", Addr: addrOf(gen1), Model: "SHSW-25", Version: "20230913-112003/v1.14.0-gcb84623", Extra: map[string]string{"gen": "1"}}, nil},
		{"404", addrOf(other), devices.Found{}, devices.ErrNotThis},
		{"not json", addrOf(notJSON), devices.Found{}, devices.ErrNotThis},
		{"closed", closedAddr, devices.Found{}, devices.ErrUnreachable},
	}
	d := New()
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := d.Probe(context.Background(), tt.addr)
			if !errors.Is(err, tt.err) {
				t.Fatalf("err %v, want %v", err, tt.err)
			}
			if fmt.Sprint(got) != fmt.Sprint(tt.want) {
				t.Errorf("got %+v\nwant %+v", got, tt.want)
			}
		})
	}
}

func TestDigest(t *testing.T) {
	h := `Digest qop="auth", realm="shellypro4pm-f008d1d8b8b8", nonce="60dc59c6", algorithm=SHA-256`
	c := parseChallenge(h)
	if c["realm"] != "shellypro4pm-f008d1d8b8b8" || c["nonce"] != "60dc59c6" || c["algorithm"] != "SHA-256" || c["qop"] != "auth" {
		t.Fatalf("challenge %v", c)
	}
	if parseChallenge(`Basic realm="x"`) != nil {
		t.Error("basic taken as digest")
	}
	// The worked numbers: ha1 = SHA256("admin:realm:password").
	if got := sha("admin:shellypro4pm-f008d1d8b8b8:pw"); len(got) != 64 {
		t.Errorf("ha1 %q", got)
	}
}

func TestReadGen2(t *testing.T) {
	const id = "shellyplus2pm-a8032abe54dc"
	tests := []struct {
		name     string
		password string
		secret   string
		err      error
	}{
		{"open", "", "", nil},
		{"auth", "secret", "secret", nil},
		{"wrong password", "secret", "nope", devices.ErrAuth},
		{"no password", "secret", "", devices.ErrAuth},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := &fake2{id: id, password: tt.password, status: "gen2_status.json"}
			s := httptest.NewServer(f.handler(t))
			defer s.Close()
			cfg := &devices.Config{Brand: "shelly", ID: id, Addr: addrOf(s), Extra: map[string]string{"gen": "2"}}
			m, v, err := New().Read(context.Background(), cfg, tt.secret)
			if !errors.Is(err, tt.err) {
				t.Fatalf("err %v, want %v", err, tt.err)
			}
			if err != nil {
				return
			}
			checkManifest(t, m)
			want := map[string]any{
				"on_1": false, "on_2": true, "power_1": 0.0, "power_2": 12.5, "voltage_1": 225.9,
				"energy_1": 11.679, "energy_2": 0.501, "input": false, "humidity": 45.2, "signal": -58.0,
			}
			for k, w := range want {
				if v[k] != w {
					t.Errorf("%s = %v, want %v", k, v[k], w)
				}
			}
			for _, s := range m.States {
				if _, ok := v[s.ID]; !ok {
					t.Errorf("state %s without a value", s.ID)
				}
			}
			if hasAction(m, "turn_on_2") == nil || hasAction(m, "turn_off_1") == nil {
				t.Errorf("actions %+v", m.Actions)
			}
			if m.Model != "SNSW-102P16EU" || m.FW != "1.0.3" || !strings.Contains(m.Name, "Shelly") {
				t.Errorf("manifest %q %q %q", m.Name, m.Model, m.FW)
			}
		})
	}
}

func TestActGen2(t *testing.T) {
	const id = "shellyplus2pm-a8032abe54dc"
	tests := []struct {
		name, status, action string
		params               map[string]any
		refuse               string
		call                 string
		ok                   bool
	}{
		{"switch on", "gen2_status.json", "turn_on_2", nil, "", `Switch.Set {"id":1,"on":true}`, true},
		{"switch off", "gen2_status.json", "turn_off_1", nil, "", `Switch.Set {"id":0,"on":false}`, true},
		{"cover position", "gen2_cover.json", "set_position", map[string]any{"position": 40.0}, "", `Cover.GoToPosition {"id":0,"pos":40}`, true},
		{"cover stop", "gen2_cover.json", "stop", nil, "", `Cover.Stop {"id":0}`, true},
		{"refused", "gen2_cover.json", "open", nil, "Cover.Open", `Cover.Open {"id":0}`, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := &fake2{id: id, password: "pw", status: tt.status, refuse: tt.refuse}
			s := httptest.NewServer(f.handler(t))
			defer s.Close()
			cfg := &devices.Config{Brand: "shelly", ID: id, Addr: addrOf(s), Extra: map[string]string{"gen": "2"}}
			res, err := New().Act(context.Background(), cfg, "pw", tt.action, tt.params)
			if err != nil {
				t.Fatal(err)
			}
			if res.OK != tt.ok {
				t.Errorf("result %+v", res)
			}
			if got := f.last(); got != tt.call {
				t.Errorf("call %q, want %q", got, tt.call)
			}
		})
	}
	t.Run("unknown action", func(t *testing.T) {
		s := httptest.NewServer((&fake2{id: id, status: "gen2_status.json"}).handler(t))
		defer s.Close()
		cfg := &devices.Config{Addr: addrOf(s), Extra: map[string]string{"gen": "2"}}
		if _, err := New().Act(context.Background(), cfg, "", "set_position", nil); err == nil {
			t.Error("no error")
		}
	})
}

func TestReadGen2Cover(t *testing.T) {
	s := httptest.NewServer((&fake2{id: "shellyplus2pm-x", status: "gen2_cover.json"}).handler(t))
	defer s.Close()
	cfg := &devices.Config{Addr: addrOf(s)} // no gen: asks /shelly
	m, v, err := New().Read(context.Background(), cfg, "")
	if err != nil {
		t.Fatal(err)
	}
	checkManifest(t, m)
	if cfg.Extra["gen"] != "2" {
		t.Errorf("extra %v", cfg.Extra)
	}
	if v["state"] != "open" || v["position"] != 100.0 || v["energy"] != 48.996 || v["input"] != true {
		t.Errorf("values %v", v)
	}
	if _, ok := v["input_1"]; ok {
		t.Error("a null input read")
	}
	if a := hasAction(m, "set_position"); a == nil || !a.Confirm || len(a.Params) != 1 {
		t.Errorf("set_position %+v", a)
	}
}

// fake1 is a Gen1 device with basic auth.
type fake1 struct {
	user, password, status string
	mu                     sync.Mutex
	last                   string
}

func (f *fake1) handler(t *testing.T) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if f.password != "" {
			u, p, ok := r.BasicAuth()
			if !ok || u != f.user || p != f.password {
				w.WriteHeader(http.StatusUnauthorized)
				io.WriteString(w, "401 Unauthorized")
				return
			}
		}
		switch {
		case r.URL.Path == "/status":
			b, err := os.ReadFile("testdata/" + f.status)
			if err != nil {
				t.Fatal(err)
			}
			w.Write(b)
		case strings.HasPrefix(r.URL.Path, "/relay/"), strings.HasPrefix(r.URL.Path, "/light/"), strings.HasPrefix(r.URL.Path, "/roller/"):
			f.mu.Lock()
			f.last = r.URL.Path + "?" + r.URL.RawQuery
			f.mu.Unlock()
			if r.URL.Query().Get("brightness") == "77" {
				w.WriteHeader(http.StatusBadRequest)
				io.WriteString(w, "Bad brightness")
				return
			}
			io.WriteString(w, `{"ison":true}`)
		default:
			http.NotFound(w, r)
		}
	})
}

func TestGen1(t *testing.T) {
	tests := []struct {
		name, user, password, secret, status string
		action                               string
		params                               map[string]any
		want                                 map[string]any
		call                                 string
		ok                                   bool
		err                                  error
	}{
		{name: "relay", status: "gen1_status.json", action: "turn_off_2",
			want: map[string]any{"on_1": true, "on_2": false, "power_1": 42.5, "energy_1": 1.0, "input_1": true, "temperature": 50.3, "signal": -66.0},
			call: "/relay/1?turn=off", ok: true},
		{name: "default user", user: "admin", password: "pw", secret: "pw", status: "gen1_status.json", action: "turn_on_1",
			call: "/relay/0?turn=on", ok: true},
		{name: "own user", user: "me", password: "p:w", secret: "me:p:w", status: "gen1_status.json", action: "turn_on_1",
			call: "/relay/0?turn=on", ok: true},
		{name: "wrong password", user: "admin", password: "pw", secret: "no", status: "gen1_status.json", action: "turn_on_1", err: devices.ErrAuth},
		{name: "dimmer", status: "gen1_dimmer.json", action: "set_brightness", params: map[string]any{"brightness": 30.0},
			want: map[string]any{"on": false, "brightness": 50.0, "power": 0.0},
			call: "/light/0?brightness=30&turn=on", ok: true},
		{name: "refused", status: "gen1_dimmer.json", action: "set_brightness", params: map[string]any{"brightness": 77.0},
			call: "/light/0?brightness=77&turn=on", ok: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := &fake1{user: tt.user, password: tt.password, status: tt.status}
			s := httptest.NewServer(f.handler(t))
			defer s.Close()
			cfg := &devices.Config{Addr: addrOf(s), Model: "SHSW-25", Extra: map[string]string{"gen": "1"}}
			d := New()
			m, v, err := d.Read(context.Background(), cfg, tt.secret)
			if !errors.Is(err, tt.err) {
				t.Fatalf("err %v, want %v", err, tt.err)
			}
			if err != nil {
				return
			}
			checkManifest(t, m)
			for k, w := range tt.want {
				if v[k] != w {
					t.Errorf("%s = %v, want %v", k, v[k], w)
				}
			}
			res, err := d.Act(context.Background(), cfg, tt.secret, tt.action, tt.params)
			if err != nil {
				t.Fatal(err)
			}
			if res.OK != tt.ok || f.last != tt.call {
				t.Errorf("result %+v, call %q, want %q", res, f.last, tt.call)
			}
		})
	}
}

func TestDiscover(t *testing.T) {
	a := httptest.NewServer((&fake2{id: "shellyplus1-a"}).handler(t))
	defer a.Close()
	b := httptest.NewServer((&fake2{id: "shellyplus1-b"}).handler(t))
	defer b.Close()
	other := httptest.NewServer(http.NotFoundHandler())
	defer other.Close()
	ap, _ := strconv.Atoi(a.URL[strings.LastIndex(a.URL, ":")+1:])
	bp, _ := strconv.Atoi(b.URL[strings.LastIndex(b.URL, ":")+1:])
	lo := netip.MustParseAddr("127.0.0.1")
	env := &devices.ScanEnv{
		Services: func(context.Context) []devices.Service {
			return []devices.Service{
				{Type: "_shelly._tcp", Instance: "ShellyPlus1-A", Addr: lo, Port: ap},
				{Type: "_http._tcp", Instance: "printer", Addr: lo, Port: ap},
			}
		},
		WebHosts: func(context.Context) []netip.Addr { return []netip.Addr{lo} },
	}
	d := New()
	d.webPort = bp
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	found, err := d.Discover(ctx, env)
	if err != nil {
		t.Fatal(err)
	}
	if len(found) != 2 || found[0].ID != "shellyplus1-a" || found[1].ID != "shellyplus1-b" ||
		found[0].Addr != net.JoinHostPort("127.0.0.1", strconv.Itoa(ap)) {
		t.Errorf("found %+v", found)
	}
	// The web host of a device mDNS found is not asked again.
	d.webPort = ap
	found, _ = d.Discover(ctx, env)
	if len(found) != 1 {
		t.Errorf("found %+v", found)
	}
}
