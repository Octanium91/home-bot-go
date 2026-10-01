package discovery

import (
	"bytes"
	"errors"
	"net"
	"net/netip"
	"strings"
	"testing"

	"github.com/Octanium91/home-bot-go/internal/domain"
)

func TestParseSubnets(t *testing.T) {
	tests := []struct {
		name    string
		in      []string
		want    []string
		wantErr error
	}{
		{"single", []string{"192.168.1.0/24"}, []string{"192.168.1.0/24"}, nil},
		{"host bits cleared", []string{"10.1.2.3/8"}, []string{"10.0.0.0/8"}, nil},
		{"several with blanks", []string{" 192.168.1.0/24 ", "", "172.16.5.0/22"}, []string{"192.168.1.0/24", "172.16.4.0/22"}, nil},
		{"single host", []string{"127.0.0.1/32"}, []string{"127.0.0.1/32"}, nil},
		{"ipv4-mapped accepted", []string{"::ffff:192.168.1.0/120"}, []string{"192.168.1.0/24"}, nil},
		{"empty", nil, []string{}, nil},
		{"invalid", []string{"nope"}, nil, domain.ErrValidation},
		{"bad prefix length", []string{"192.168.1.0/33"}, nil, domain.ErrValidation},
		{"missing length", []string{"192.168.1.0"}, nil, domain.ErrValidation},
		{"ipv6 rejected", []string{"fd00::/64"}, nil, domain.ErrValidation},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ParseSubnets(tc.in)
			if tc.wantErr != nil {
				if !errors.Is(err, tc.wantErr) {
					t.Fatalf("err = %v, want %v", err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("ParseSubnets: %v", err)
			}
			if len(got) != len(tc.want) {
				t.Fatalf("got %v, want %v", got, tc.want)
			}
			for i, n := range got {
				if n.String() != tc.want[i] {
					t.Errorf("[%d] = %s, want %s", i, n, tc.want[i])
				}
				if len(n.IP) != 4 || len(n.Mask) != 4 {
					t.Errorf("[%d] not canonical 4-byte form: ip %d bytes, mask %d bytes", i, len(n.IP), len(n.Mask))
				}
			}
		})
	}
}

// hosts materialises hostSeq up to limit addresses; truncated reports
// whether the prefix had more.
func hosts(p netip.Prefix, limit int) (ips []netip.Addr, truncated bool) {
	for a := range hostSeq(p) {
		if len(ips) >= limit {
			return ips, true
		}
		ips = append(ips, a)
	}
	return ips, false
}

func TestHosts(t *testing.T) {
	tests := []struct {
		prefix      string
		limit       int
		wantN       int
		first, last string
		truncated   bool
	}{
		{"127.0.0.1/32", 10, 1, "127.0.0.1", "127.0.0.1", false},
		{"255.255.255.255/32", 10, 1, "255.255.255.255", "255.255.255.255", false},
		{"10.0.0.0/31", 10, 2, "10.0.0.0", "10.0.0.1", false},
		{"255.255.255.254/31", 10, 2, "255.255.255.254", "255.255.255.255", false},
		{"10.0.0.0/30", 10, 2, "10.0.0.1", "10.0.0.2", false},
		{"192.168.1.0/24", 1000, 254, "192.168.1.1", "192.168.1.254", false},
		{"192.168.1.77/24", 1000, 254, "192.168.1.1", "192.168.1.254", false},
		{"10.0.0.0/16", 4096, 4096, "10.0.0.1", "10.0.16.0", true},
		{"0.0.0.0/0", 5, 5, "0.0.0.1", "0.0.0.5", true},
		{"192.168.1.0/24", 0, 0, "", "", true},
	}
	for _, tc := range tests {
		t.Run(tc.prefix, func(t *testing.T) {
			ips, truncated := hosts(netip.MustParsePrefix(tc.prefix), tc.limit)
			if len(ips) != tc.wantN || truncated != tc.truncated {
				t.Fatalf("got %d hosts (truncated %v), want %d (truncated %v)", len(ips), truncated, tc.wantN, tc.truncated)
			}
			if tc.wantN == 0 {
				return
			}
			if ips[0].String() != tc.first || ips[len(ips)-1].String() != tc.last {
				t.Fatalf("range %s..%s, want %s..%s", ips[0], ips[len(ips)-1], tc.first, tc.last)
			}
		})
	}
}

func TestShrinkTo24(t *testing.T) {
	tests := []struct{ prefix, ip, want string }{
		{"192.168.0.0/16", "192.168.5.77", "192.168.5.0/24"},
		{"10.0.0.0/8", "10.20.30.40", "10.20.30.0/24"},
		{"172.16.0.0/12", "172.31.7.1", "172.31.7.0/24"},
		{"192.168.1.0/24", "192.168.1.9", "192.168.1.0/24"},
		{"192.168.1.128/25", "192.168.1.200", "192.168.1.128/25"},
		{"192.168.1.7/32", "192.168.1.7", "192.168.1.7/32"},
	}
	for _, tc := range tests {
		got := shrinkTo24(netip.MustParsePrefix(tc.prefix), netip.MustParseAddr(tc.ip))
		if got.String() != tc.want {
			t.Errorf("shrinkTo24(%s, %s) = %s, want %s", tc.prefix, tc.ip, got, tc.want)
		}
	}
}

func TestPrefixOf(t *testing.T) {
	tests := []struct {
		name string
		in   *net.IPNet
		want string
		ok   bool
	}{
		{"4-byte ip and mask", &net.IPNet{IP: net.IPv4(10, 1, 2, 3).To4(), Mask: net.CIDRMask(24, 32)}, "10.1.2.0/24", true},
		{"16-byte ip, 4-byte mask", &net.IPNet{IP: net.ParseIP("10.1.2.3"), Mask: net.CIDRMask(16, 32)}, "10.1.0.0/16", true},
		{"ipv4-mapped mask", &net.IPNet{IP: net.ParseIP("10.1.2.3"), Mask: net.CIDRMask(120, 128)}, "10.1.2.0/24", true},
		{"nil", nil, "", false},
		{"ipv6", &net.IPNet{IP: net.ParseIP("fd00::1"), Mask: net.CIDRMask(64, 128)}, "", false},
		{"non-canonical mask", &net.IPNet{IP: net.IPv4(10, 1, 2, 3), Mask: net.IPMask{0xff, 0xff}}, "", false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := prefixOf(tc.in)
			if ok != tc.ok {
				t.Fatalf("ok = %v, want %v", ok, tc.ok)
			}
			if ok && got.String() != tc.want {
				t.Fatalf("got %s, want %s", got, tc.want)
			}
		})
	}
}

func TestLocalSubnetsFrom(t *testing.T) {
	addrs := []net.Addr{
		&net.IPNet{IP: net.ParseIP("192.168.5.77"), Mask: net.CIDRMask(16, 32)},   // /16 -> shrunk
		&net.IPNet{IP: net.ParseIP("10.1.2.3").To4(), Mask: net.CIDRMask(24, 32)}, // kept
		&net.IPNet{IP: net.ParseIP("10.1.2.99"), Mask: net.CIDRMask(24, 32)},      // duplicate /24
		&net.IPNet{IP: net.ParseIP("8.8.8.8"), Mask: net.CIDRMask(24, 32)},        // public
		&net.IPNet{IP: net.ParseIP("127.0.0.1"), Mask: net.CIDRMask(8, 32)},       // loopback
		&net.IPNet{IP: net.ParseIP("169.254.10.2"), Mask: net.CIDRMask(16, 32)},   // link-local
		&net.IPNet{IP: net.ParseIP("fd00::1"), Mask: net.CIDRMask(64, 128)},       // ipv6
		&net.IPAddr{IP: net.ParseIP("192.168.9.9")},                               // not an IPNet
		&net.IPNet{IP: net.ParseIP("172.16.9.1"), Mask: net.CIDRMask(12, 32)},     // /12 -> shrunk
	}
	var buf bytes.Buffer
	got := localSubnetsFrom(addrs, bufferLogger(&buf))
	want := []string{"192.168.5.0/24", "10.1.2.0/24", "172.16.9.0/24"}
	if len(got) != len(want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	for i, n := range got {
		if n.String() != want[i] {
			t.Errorf("[%d] = %s, want %s", i, n, want[i])
		}
	}
	if c := strings.Count(buf.String(), "wider than /24"); c != 2 {
		t.Errorf("expected 2 shrink warnings, got %d:\n%s", c, buf.String())
	}
}

func TestLocalSubnets(t *testing.T) {
	nets, err := LocalSubnets()
	if err != nil {
		t.Fatalf("LocalSubnets: %v", err)
	}
	// The machine may have no private IPv4 interface at all (CI); only the
	// invariants of whatever came back can be checked.
	for _, n := range nets {
		p, ok := prefixOf(n)
		if !ok || !p.Addr().Is4() {
			t.Errorf("%s is not an IPv4 network", n)
		}
		if !p.Addr().IsPrivate() {
			t.Errorf("%s is not private", n)
		}
		if p.Bits() < 24 {
			t.Errorf("%s is wider than /24", n)
		}
	}
	t.Logf("local subnets: %v", nets)
}

func TestExpandHosts(t *testing.T) {
	t.Run("cap", func(t *testing.T) {
		var buf bytes.Buffer
		got := expandHosts([]netip.Prefix{netip.MustParsePrefix("10.0.0.0/16"), netip.MustParsePrefix("10.1.0.0/24")}, MaxHosts, bufferLogger(&buf))
		if len(got) != MaxHosts {
			t.Fatalf("got %d hosts, want %d", len(got), MaxHosts)
		}
		if !strings.Contains(buf.String(), "truncated") || !strings.Contains(buf.String(), "subnets_skipped=1") {
			t.Errorf("expected a truncation warning naming the skipped subnet count, got:\n%s", buf.String())
		}
	})
	t.Run("dedupe overlapping", func(t *testing.T) {
		var buf bytes.Buffer
		got := expandHosts([]netip.Prefix{netip.MustParsePrefix("192.168.1.0/24"), netip.MustParsePrefix("192.168.1.0/25"), netip.MustParsePrefix("192.168.1.10/32")}, MaxHosts, bufferLogger(&buf))
		if len(got) != 254 {
			t.Fatalf("got %d hosts, want 254", len(got))
		}
		if buf.Len() != 0 {
			t.Errorf("unexpected log output: %s", buf.String())
		}
	})
	t.Run("exactly at cap is not truncated", func(t *testing.T) {
		var buf bytes.Buffer
		got := expandHosts([]netip.Prefix{netip.MustParsePrefix("192.168.1.0/24")}, 254, bufferLogger(&buf))
		if len(got) != 254 || buf.Len() != 0 {
			t.Fatalf("got %d hosts, log %q", len(got), buf.String())
		}
	})
}

func TestBroadcastsOf(t *testing.T) {
	prefixes := []netip.Prefix{
		netip.MustParsePrefix("192.168.1.0/24"),
		netip.MustParsePrefix("10.0.0.0/30"),
		netip.MustParsePrefix("127.0.0.1/32"),
		netip.MustParsePrefix("10.0.0.0/31"),
		netip.MustParsePrefix("192.168.1.0/24"), // duplicate
	}
	got := broadcastsOf(prefixes)
	want := []string{"192.168.1.255", "10.0.0.3", "127.0.0.1", "10.0.0.0", "10.0.0.1"}
	if len(got) != len(want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	for i, a := range got {
		if a.String() != want[i] {
			t.Errorf("[%d] = %s, want %s", i, a, want[i])
		}
	}
}

func TestLastAddr(t *testing.T) {
	tests := []struct{ prefix, want string }{
		{"192.168.1.0/24", "192.168.1.255"},
		{"10.0.0.0/8", "10.255.255.255"},
		{"10.0.0.4/30", "10.0.0.7"},
		{"10.0.0.9/32", "10.0.0.9"},
		{"0.0.0.0/0", "255.255.255.255"},
	}
	for _, tc := range tests {
		if got := lastAddr(netip.MustParsePrefix(tc.prefix)); got.String() != tc.want {
			t.Errorf("lastAddr(%s) = %s, want %s", tc.prefix, got, tc.want)
		}
	}
}
