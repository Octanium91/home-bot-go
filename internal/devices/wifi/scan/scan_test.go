package scan

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"reflect"
	"sync"
	"testing"
	"time"

	"github.com/Octanium91/home-bot-go/internal/devices"
)

// fakeDriver is a driver whose Discover is a func.
type fakeDriver struct {
	brand    string
	discover func(ctx context.Context, env *devices.ScanEnv) ([]devices.Found, error)
}

func (d fakeDriver) Brand() string { return d.brand }

func (d fakeDriver) Discover(ctx context.Context, env *devices.ScanEnv) ([]devices.Found, error) {
	return d.discover(ctx, env)
}

func (d fakeDriver) Probe(context.Context, string) (devices.Found, error) {
	return devices.Found{}, devices.ErrNotThis
}

func (d fakeDriver) Read(context.Context, *devices.Config, string) (*devices.Manifest, map[string]any, error) {
	return nil, nil, devices.ErrUnsupported
}

func (d fakeDriver) Act(context.Context, *devices.Config, string, string, map[string]any) (devices.Result, error) {
	return devices.Result{}, devices.ErrUnsupported
}

// syncBuffer is a log sink safe for concurrent writes.
type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

func mustNet(t *testing.T, cidr string) *net.IPNet {
	t.Helper()
	_, n, err := net.ParseCIDR(cidr)
	if err != nil {
		t.Fatal(err)
	}
	return n
}

// webPort starts an HTTP server on loopback and returns its port.
func webPort(t *testing.T) int {
	t.Helper()
	srv := httptest.NewServer(http.NotFoundHandler())
	t.Cleanup(srv.Close)
	return srv.Listener.Addr().(*net.TCPAddr).Port
}

func TestScan(t *testing.T) {
	r := newResponder(t)
	var logs syncBuffer
	opt := Options{
		Nets:        []*net.IPNet{mustNet(t, "127.0.0.1/32")},
		Duration:    1500 * time.Millisecond,
		Log:         slog.New(slog.NewTextHandler(&logs, nil)),
		mdnsGroup:   r.addr(),
		mdnsWindow:  time.Second,
		webPort:     webPort(t),
		dialTimeout: 200 * time.Millisecond,
	}

	var sawNets, sawBroadcasts bool
	drivers := []devices.Driver{
		// Shelly reads the shared mDNS browse.
		fakeDriver{devices.BrandShelly, func(ctx context.Context, env *devices.ScanEnv) ([]devices.Found, error) {
			sawNets = len(env.Nets) == 1
			sawBroadcasts = reflect.DeepEqual(env.Broadcasts, []netip.Addr{netip.MustParseAddr("127.0.0.1")})
			var out []devices.Found
			for _, s := range env.Services(ctx) {
				if s.Type == "_shelly._tcp" {
					out = append(out, devices.Found{ID: s.Instance, Addr: s.Addr.String(), Need: devices.NeedPassword})
				}
			}
			return out, nil
		}},
		// Tasmota reads the sweep; its devices have no ID of their own.
		fakeDriver{devices.BrandTasmota, func(ctx context.Context, env *devices.ScanEnv) ([]devices.Found, error) {
			var out []devices.Found
			for _, h := range env.WebHosts(ctx) {
				out = append(out, devices.Found{Addr: h.String()})
			}
			return out, nil
		}},
		// Sonoff listens until the end and reports the context's error.
		fakeDriver{devices.BrandSonoff, func(ctx context.Context, env *devices.ScanEnv) ([]devices.Found, error) {
			<-ctx.Done()
			return []devices.Found{{ID: "s1", Addr: "10.0.0.5"}}, ctx.Err()
		}},
		// Tuya panics.
		fakeDriver{devices.BrandTuya, func(ctx context.Context, env *devices.ScanEnv) ([]devices.Found, error) {
			panic("boom")
		}},
		// Matter fails.
		fakeDriver{devices.BrandMatter, func(ctx context.Context, env *devices.ScanEnv) ([]devices.Found, error) {
			return nil, errors.New("no socket")
		}},
		// Xiaomi finds one device twice and the Yeelight bulb's miIO.
		fakeDriver{devices.BrandXiaomi, func(ctx context.Context, env *devices.ScanEnv) ([]devices.Found, error) {
			return []devices.Found{
				{ID: "d1", Addr: "10.0.0.20", Need: devices.NeedToken},
				{ID: "d1", Model: "vacuum.v1", Extra: map[string]string{"k": "v"}},
				{ID: "y", Addr: "10.0.0.3", Need: devices.NeedToken},
			}, nil
		}},
		fakeDriver{devices.BrandYeelight, func(ctx context.Context, env *devices.ScanEnv) ([]devices.Found, error) {
			return []devices.Found{{ID: "y1", Addr: "10.0.0.3:55443"}}, nil
		}},
	}

	start := time.Now()
	got, err := Scan(context.Background(), drivers, opt)
	if err != nil {
		t.Fatal(err)
	}
	if d := time.Since(start); d > opt.Duration+time.Second {
		t.Errorf("Scan took %v with Duration %v", d, opt.Duration)
	}
	want := []devices.Found{
		{Brand: devices.BrandXiaomi, ID: "d1", Addr: "10.0.0.20", Model: "vacuum.v1", Need: devices.NeedToken, Extra: map[string]string{"k": "v"}},
		{Brand: devices.BrandShelly, ID: "Plug One", Addr: "192.0.2.10", Need: devices.NeedPassword},
		{Brand: devices.BrandTasmota, ID: "127.0.0.1", Addr: "127.0.0.1"},
		{Brand: devices.BrandYeelight, ID: "y1", Addr: "10.0.0.3:55443"},
		{Brand: devices.BrandSonoff, ID: "s1", Addr: "10.0.0.5"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("Scan:\n got %+v\nwant %+v", got, want)
	}
	if !sawNets || !sawBroadcasts {
		t.Errorf("env: nets %v, broadcasts %v", sawNets, sawBroadcasts)
	}
	for _, s := range []string{"driver panicked", "brand=tuya", "driver failed", "brand=matter"} {
		if !bytes.Contains([]byte(logs.String()), []byte(s)) {
			t.Errorf("log lacks %q:\n%s", s, logs.String())
		}
	}
}

func TestScanParentContext(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	opt := Options{
		Nets:      []*net.IPNet{mustNet(t, "127.0.0.1/32")},
		Duration:  time.Minute,
		Log:       slog.New(slog.DiscardHandler),
		mdnsGroup: &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 9}, // nobody answers
	}
	slow := fakeDriver{devices.BrandTuya, func(ctx context.Context, env *devices.ScanEnv) ([]devices.Found, error) {
		<-ctx.Done()
		return []devices.Found{{ID: "t1", Addr: "10.0.0.1"}}, ctx.Err()
	}}
	start := time.Now()
	got, err := Scan(ctx, []devices.Driver{slow}, opt)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("err = %v, want the parent's deadline", err)
	}
	if len(got) != 1 {
		t.Errorf("found %+v, want what the driver had", got)
	}
	if d := time.Since(start); d > 2*time.Second {
		t.Errorf("Scan took %v after the parent context ended", d)
	}
}

func TestSweepWeb(t *testing.T) {
	port := webPort(t)
	tests := []struct {
		name  string
		hosts []string
		port  int
		want  []netip.Addr
	}{
		{"open", []string{"127.0.0.1"}, port, []netip.Addr{netip.MustParseAddr("127.0.0.1")}},
		{"only the listening host", []string{"127.0.0.2", "127.0.0.1", "127.0.0.3"}, port, []netip.Addr{netip.MustParseAddr("127.0.0.1")}},
		{"closed", []string{"127.0.0.1"}, closedPort(t), nil},
		{"no hosts", nil, port, nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var hosts []netip.Addr
			for _, h := range tt.hosts {
				hosts = append(hosts, netip.MustParseAddr(h))
			}
			got := sweepWeb(context.Background(), hosts, tt.port, 300*time.Millisecond, 2)
			if !reflect.DeepEqual(got, tt.want) {
				t.Errorf("sweepWeb = %v, want %v", got, tt.want)
			}
		})
	}
}

// closedPort returns a loopback port nobody listens on.
func closedPort(t *testing.T) int {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	p := l.Addr().(*net.TCPAddr).Port
	_ = l.Close()
	return p
}

func TestHostsAndBroadcasts(t *testing.T) {
	tests := []struct {
		cidr       string
		first      string
		last       string
		count      int
		broadcasts []string
	}{
		{"192.168.1.0/24", "192.168.1.1", "192.168.1.254", 254, []string{"192.168.1.255"}},
		{"192.168.1.77/24", "192.168.1.1", "192.168.1.254", 254, []string{"192.168.1.255"}},
		{"10.0.0.0/30", "10.0.0.1", "10.0.0.2", 2, []string{"10.0.0.3"}},
		{"10.0.0.0/31", "10.0.0.0", "10.0.0.1", 2, []string{"10.0.0.0", "10.0.0.1"}},
		{"10.0.0.9/32", "10.0.0.9", "10.0.0.9", 1, []string{"10.0.0.9"}},
		{"172.16.0.0/22", "172.16.0.1", "172.16.3.254", 1022, []string{"172.16.3.255"}},
	}
	for _, tt := range tests {
		t.Run(tt.cidr, func(t *testing.T) {
			ps := prefixesOf([]*net.IPNet{mustNet(t, tt.cidr)})
			hs := expandHosts(ps, 4096, slog.New(slog.DiscardHandler))
			if len(hs) != tt.count || hs[0].String() != tt.first || hs[len(hs)-1].String() != tt.last {
				t.Errorf("hosts: %d from %v to %v", len(hs), hs[0], hs[len(hs)-1])
			}
			var bs []string
			for _, b := range broadcastsOf(ps) {
				bs = append(bs, b.String())
			}
			if !reflect.DeepEqual(bs, tt.broadcasts) {
				t.Errorf("broadcasts = %v, want %v", bs, tt.broadcasts)
			}
		})
	}
}

func TestExpandHostsCapAndOverlap(t *testing.T) {
	ps := prefixesOf([]*net.IPNet{mustNet(t, "10.0.0.0/24"), mustNet(t, "10.0.0.0/30"), mustNet(t, "10.0.1.0/24")})
	if hs := expandHosts(ps, 4096, slog.New(slog.DiscardHandler)); len(hs) != 508 {
		t.Errorf("overlap: %d hosts, want 508", len(hs))
	}
	if hs := expandHosts(ps, 300, slog.New(slog.DiscardHandler)); len(hs) != 300 {
		t.Errorf("cap: %d hosts, want 300", len(hs))
	}
	if ps := prefixesOf([]*net.IPNet{mustNet(t, "fe80::/64"), nil}); len(ps) != 0 {
		t.Errorf("IPv6 kept: %v", ps)
	}
}

func TestMerge(t *testing.T) {
	f := func(brand, id, addr string, need devices.Need) devices.Found {
		return devices.Found{Brand: brand, ID: id, Addr: addr, Need: need}
	}
	tests := []struct {
		name string
		in   []devices.Found
		want []devices.Found
	}{
		{"empty", nil, nil},
		{
			"id from addr",
			[]devices.Found{f(devices.BrandTasmota, "", "10.0.0.2", "")},
			[]devices.Found{f(devices.BrandTasmota, "10.0.0.2", "10.0.0.2", "")},
		},
		{
			"same brand and id merged, first value wins",
			[]devices.Found{
				{Brand: devices.BrandShelly, ID: "a", Addr: "10.0.0.2", Name: "one", Extra: map[string]string{"gen": "2"}},
				{Brand: devices.BrandShelly, ID: "a", Addr: "10.0.0.9", Name: "two", Model: "plus1", Need: devices.NeedPassword, Extra: map[string]string{"gen": "1", "x": "y"}},
			},
			[]devices.Found{
				{Brand: devices.BrandShelly, ID: "a", Addr: "10.0.0.2", Name: "one", Model: "plus1", Need: devices.NeedPassword, Extra: map[string]string{"gen": "2", "x": "y"}},
			},
		},
		{
			"same address, other brands kept",
			[]devices.Found{f(devices.BrandTasmota, "t", "10.0.0.2", ""), f(devices.BrandShelly, "s", "10.0.0.2", "")},
			[]devices.Found{f(devices.BrandShelly, "s", "10.0.0.2", ""), f(devices.BrandTasmota, "t", "10.0.0.2", "")},
		},
		{
			"token dropped next to a device without one",
			[]devices.Found{f(devices.BrandXiaomi, "x", "10.0.0.3", devices.NeedToken), f(devices.BrandYeelight, "y", "10.0.0.3:55443", "")},
			[]devices.Found{f(devices.BrandYeelight, "y", "10.0.0.3:55443", "")},
		},
		{
			"token dropped next to a password",
			[]devices.Found{f(devices.BrandXiaomi, "x", "10.0.0.3:54321", devices.NeedToken), f(devices.BrandShelly, "s", "10.0.0.3", devices.NeedPassword)},
			[]devices.Found{f(devices.BrandShelly, "s", "10.0.0.3", devices.NeedPassword)},
		},
		{
			"token kept next to a key",
			[]devices.Found{f(devices.BrandXiaomi, "x", "10.0.0.3", devices.NeedToken), f(devices.BrandTuya, "t", "10.0.0.3", devices.NeedKey)},
			[]devices.Found{f(devices.BrandTuya, "t", "10.0.0.3", devices.NeedKey), f(devices.BrandXiaomi, "x", "10.0.0.3", devices.NeedToken)},
		},
		{
			"sorted by brand, then address in numeric order",
			[]devices.Found{
				f("acme", "z", "10.0.0.1", ""),
				f(devices.BrandMatter, "m", "10.0.0.1", ""),
				f(devices.BrandShelly, "c", "host.local", ""),
				f(devices.BrandShelly, "b", "10.0.0.10", ""),
				f(devices.BrandShelly, "a", "10.0.0.9:8080", ""),
				f(devices.BrandShelly, "d", "10.0.0.9:80", ""),
				f(devices.BrandTuya, "t", "192.168.1.2", devices.NeedKey),
			},
			[]devices.Found{
				f(devices.BrandTuya, "t", "192.168.1.2", devices.NeedKey),
				f(devices.BrandShelly, "d", "10.0.0.9:80", ""),
				f(devices.BrandShelly, "a", "10.0.0.9:8080", ""),
				f(devices.BrandShelly, "b", "10.0.0.10", ""),
				f(devices.BrandShelly, "c", "host.local", ""),
				f(devices.BrandMatter, "m", "10.0.0.1", ""),
				f("acme", "z", "10.0.0.1", ""),
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := merge(tt.in); !reflect.DeepEqual(got, tt.want) {
				t.Errorf("merge:\n got %+v\nwant %+v", got, tt.want)
			}
		})
	}
}

func TestServicesAreCopies(t *testing.T) {
	in := []devices.Service{{Type: "_http._tcp", TXT: map[string]string{"a": "1"}}}
	out := cloneServices(in)
	out[0].TXT["a"] = "2"
	out[0].Type = "x"
	if in[0].TXT["a"] != "1" || in[0].Type != "_http._tcp" {
		t.Error("the copy shares the original")
	}
}

func TestIsVirtual(t *testing.T) {
	tests := []struct {
		name string
		want bool
	}{
		{"eth0", false},
		{"enp3s0", false},
		{"wlan0", false},
		{"br0", false},
		{"Wi-Fi", false},
		{"docker0", true},
		{"br-0123456789ab", true},
		{"veth1a2b3c", true},
		{"virbr0", true},
		{"tailscale0", true},
		{"wg0", true},
	}
	for _, tt := range tests {
		if got := isVirtual(tt.name); got != tt.want {
			t.Errorf("isVirtual(%q) = %v, want %v", tt.name, got, tt.want)
		}
	}
}
