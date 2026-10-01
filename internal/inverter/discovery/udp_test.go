package discovery

import (
	"context"
	"net/netip"
	"testing"
	"time"
)

func TestParseSolarmanReply(t *testing.T) {
	tests := []struct {
		in   string
		want loggerInfo
		ok   bool
	}{
		{"192.168.1.50,E8FDF8A1B2C3,2345678901", loggerInfo{netip.MustParseAddr("192.168.1.50"), "E8:FD:F8:A1:B2:C3", 2345678901}, true},
		{" 10.0.0.7 , e8:fd:f8:a1:b2:c3 , 4011223344 \r\n", loggerInfo{netip.MustParseAddr("10.0.0.7"), "E8:FD:F8:A1:B2:C3", 4011223344}, true},
		{"192.168.1.50,E8FDF8A1B2C3,2345678901,extra,fields", loggerInfo{netip.MustParseAddr("192.168.1.50"), "E8:FD:F8:A1:B2:C3", 2345678901}, true},
		{"192.168.1.50,ZZ,2345678901", loggerInfo{netip.MustParseAddr("192.168.1.50"), "ZZ", 2345678901}, true},
		{"192.168.1.50,E8FDF8A1B2C3", loggerInfo{}, false},
		{"", loggerInfo{}, false},
		{"garbage", loggerInfo{}, false},
		{"192.168.1.50,E8FDF8A1B2C3,notanumber", loggerInfo{}, false},
		{"192.168.1.50,E8FDF8A1B2C3,0", loggerInfo{}, false},
		{"192.168.1.50,E8FDF8A1B2C3,5000000000", loggerInfo{}, false},
		{"nope,E8FDF8A1B2C3,2345678901", loggerInfo{}, false},
		{"fd00::1,E8FDF8A1B2C3,2345678901", loggerInfo{}, false},
	}
	for _, tc := range tests {
		t.Run(tc.in, func(t *testing.T) {
			got, ok := parseSolarmanReply(tc.in)
			if ok != tc.ok {
				t.Fatalf("ok = %v, want %v", ok, tc.ok)
			}
			if ok && got != tc.want {
				t.Fatalf("got %+v, want %+v", got, tc.want)
			}
		})
	}
}

func TestFormatMAC(t *testing.T) {
	tests := []struct{ in, want string }{
		{"E8FDF8A1B2C3", "E8:FD:F8:A1:B2:C3"},
		{"e8fdf8a1b2c3", "E8:FD:F8:A1:B2:C3"},
		{"e8:fd:f8:a1:b2:c3", "E8:FD:F8:A1:B2:C3"},
		{"e8-fd-f8-a1-b2-c3", "E8:FD:F8:A1:B2:C3"},
		{" e8fd.f8a1.b2c3 ", "E8:FD:F8:A1:B2:C3"},
		{"ZZ", "ZZ"},
		{"E8FDF8A1B2", "E8FDF8A1B2"},
		{"E8FDF8A1B2CG", "E8FDF8A1B2CG"},
		{"", ""},
	}
	for _, tc := range tests {
		if got := formatMAC(tc.in); got != tc.want {
			t.Errorf("formatMAC(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestDiscoverSolarman(t *testing.T) {
	r := startUDPResponder(t,
		"127.0.0.1,E8FDF8A1B2C3,2345678901",
		"not a discovery reply",
		"127.0.0.1,E8FDF8A1B2C3,2345678901", // duplicate
		"127.0.0.2,AABBCCDDEEFF,1122334455",
	)
	s := newTestScanner(t, Config{})
	s.udp.port = r.Port()
	s.udp.wait = 300 * time.Millisecond

	start := time.Now()
	found := s.discoverSolarman(context.Background(), []netip.Addr{netip.MustParseAddr("127.0.0.1")}, false)
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("discovery took %s", elapsed)
	}
	if r.Requests() != 1 {
		t.Fatalf("responder received %d valid requests, want 1", r.Requests())
	}
	if len(found) != 2 {
		t.Fatalf("found = %v, want 2 loggers", found)
	}
	li, ok := found[netip.MustParseAddr("127.0.0.1")]
	if !ok || li.Serial != 2345678901 || li.MAC != "E8:FD:F8:A1:B2:C3" {
		t.Fatalf("127.0.0.1 = %+v (ok %v)", li, ok)
	}
	if li := found[netip.MustParseAddr("127.0.0.2")]; li.Serial != 1122334455 || li.MAC != "AA:BB:CC:DD:EE:FF" {
		t.Fatalf("127.0.0.2 = %+v", li)
	}
}

func TestDiscoverSolarmanNoResponder(t *testing.T) {
	s := newTestScanner(t, Config{})
	s.udp.wait = 100 * time.Millisecond
	start := time.Now()
	found := s.discoverSolarman(context.Background(), []netip.Addr{netip.MustParseAddr("127.0.0.1")}, false)
	if len(found) != 0 {
		t.Fatalf("found = %v, want none", found)
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("discovery without responder took %s", elapsed)
	}
}

func TestDiscoverSolarmanCancel(t *testing.T) {
	s := newTestScanner(t, Config{})
	s.udp.wait = 5 * time.Second
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(50 * time.Millisecond)
		cancel()
	}()
	start := time.Now()
	found := s.discoverSolarman(ctx, []netip.Addr{netip.MustParseAddr("127.0.0.1")}, false)
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("cancelled discovery took %s", elapsed)
	}
	if len(found) != 0 {
		t.Fatalf("found = %v, want none", found)
	}

	// Already-cancelled context: nothing is sent at all.
	if found := s.discoverSolarman(ctx, []netip.Addr{netip.MustParseAddr("127.0.0.1")}, false); len(found) != 0 {
		t.Fatalf("found = %v, want none", found)
	}
}

func TestDiscoverSolarmanNoTargets(t *testing.T) {
	s := newTestScanner(t, Config{})
	if found := s.discoverSolarman(context.Background(), nil, false); len(found) != 0 {
		t.Fatalf("found = %v, want none", found)
	}
	s.udp.wait = 0
	if found := s.discoverSolarman(context.Background(), []netip.Addr{netip.MustParseAddr("127.0.0.1")}, false); len(found) != 0 {
		t.Fatalf("found = %v, want none", found)
	}
}
