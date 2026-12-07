package scan

import (
	"context"
	"encoding/binary"
	"log/slog"
	"net"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"time"

	"golang.org/x/sync/errgroup"
)

// virtualPrefixes start the names of the interfaces of containers, VMs and
// VPNs: no device of the home is behind them, and a Docker host has dozens.
var virtualPrefixes = []string{
	"docker", "br-", "veth", "virbr", "cni", "flannel", "cali", "vxlan", "lxc", "lxd",
	"podman", "vboxnet", "vmnet", "tun", "tap", "wg", "zt", "tailscale",
}

// homeInterfaces returns the interfaces a scan uses: up, not loopback, not
// point-to-point and not virtual.
func homeInterfaces() []net.Interface {
	ifaces, err := net.Interfaces()
	if err != nil {
		return nil
	}
	return slices.DeleteFunc(ifaces, func(ifi net.Interface) bool {
		if ifi.Flags&net.FlagUp == 0 || ifi.Flags&(net.FlagLoopback|net.FlagPointToPoint) != 0 {
			return true
		}
		return isVirtual(ifi.Name)
	})
}

// isVirtual tells whether an interface name is one of virtualPrefixes.
func isVirtual(name string) bool {
	name = strings.ToLower(name)
	return slices.ContainsFunc(virtualPrefixes, func(p string) bool { return strings.HasPrefix(name, p) })
}

// localNets returns the private IPv4 networks of the home interfaces, each
// at most a /24 (the one around the interface's address), the network of
// the default route first. Nil when there are none.
func localNets() []*net.IPNet {
	var ps []netip.Prefix
	for _, ifi := range homeInterfaces() {
		addrs, err := ifi.Addrs()
		if err != nil {
			continue
		}
		for _, a := range addrs {
			n, ok := a.(*net.IPNet)
			if !ok {
				continue
			}
			p := prefixesOf([]*net.IPNet{n})
			if len(p) == 0 {
				continue
			}
			ip := netip.AddrFrom4([4]byte(n.IP.To4()))
			if !ip.IsPrivate() {
				continue
			}
			if p[0].Bits() < 24 {
				p[0] = netip.PrefixFrom(ip, 24).Masked()
			}
			if !slices.Contains(ps, p[0]) {
				ps = append(ps, p[0])
			}
		}
	}
	if gw := defaultSource(); gw.IsValid() {
		slices.SortStableFunc(ps, func(a, b netip.Prefix) int {
			switch {
			case a.Contains(gw) && !b.Contains(gw):
				return -1
			case b.Contains(gw) && !a.Contains(gw):
				return 1
			}
			return 0
		})
	}
	var out []*net.IPNet
	for _, p := range ps {
		a := p.Addr().As4()
		out = append(out, &net.IPNet{IP: net.IP(a[:]), Mask: net.CIDRMask(p.Bits(), 32)})
	}
	return out
}

// defaultSource returns the local address of the default route. Connecting
// a UDP socket only looks the route up; nothing is sent.
func defaultSource() netip.Addr {
	c, err := net.Dial("udp4", "192.0.2.1:9")
	if err != nil {
		return netip.Addr{}
	}
	defer c.Close()
	if a, ok := c.LocalAddr().(*net.UDPAddr); ok {
		ip, _ := netip.AddrFromSlice(a.IP.To4())
		return ip
	}
	return netip.Addr{}
}

// prefixesOf turns the networks into masked IPv4 prefixes, dropping the
// rest.
func prefixesOf(nets []*net.IPNet) []netip.Prefix {
	out := make([]netip.Prefix, 0, len(nets))
	for _, n := range nets {
		if n == nil {
			continue
		}
		ip4 := n.IP.To4()
		if ip4 == nil {
			continue
		}
		ones, bits := n.Mask.Size()
		switch {
		case bits == 32:
		case bits == 128 && ones >= 96:
			ones -= 96
		default:
			continue
		}
		out = append(out, netip.PrefixFrom(netip.AddrFrom4([4]byte(ip4)), ones).Masked())
	}
	return out
}

// lastAddr returns the highest address of p.
func lastAddr(p netip.Prefix) netip.Addr {
	a := p.Masked().Addr().As4()
	u := binary.BigEndian.Uint32(a[:])
	if p.Bits() < 32 {
		u |= ^uint32(0) >> uint(p.Bits())
	}
	binary.BigEndian.PutUint32(a[:], u)
	return netip.AddrFrom4(a)
}

// hosts calls yield with the host addresses of p in ascending order: all
// but the network and broadcast addresses for /30 and wider, every address
// of a /31 or /32. It stops when yield returns false.
func hosts(p netip.Prefix, yield func(netip.Addr) bool) {
	first, last := p.Masked().Addr(), lastAddr(p)
	if p.Bits() <= 30 {
		first, last = first.Next(), last.Prev()
	}
	for a := first; a.IsValid() && a.Compare(last) <= 0; a = a.Next() {
		if !yield(a) {
			return
		}
	}
}

// expandHosts lists the hosts of every prefix once, at most limit of them;
// hitting the limit is logged.
func expandHosts(prefixes []netip.Prefix, limit int, log *slog.Logger) []netip.Addr {
	seen := make(map[netip.Addr]bool)
	var out []netip.Addr
	for _, p := range prefixes {
		full := false
		hosts(p, func(a netip.Addr) bool {
			if seen[a] {
				return true
			}
			if len(out) >= limit {
				full = true
				return false
			}
			seen[a] = true
			out = append(out, a)
			return true
		})
		if full {
			log.Warn("devices scan: host cap reached, the sweep of port 80 is truncated", "cap", limit, "subnet", p.String())
			break
		}
	}
	return out
}

// broadcastsOf returns the directed broadcast address of every prefix (the
// hosts of a /31 or /32, which have none).
func broadcastsOf(prefixes []netip.Prefix) []netip.Addr {
	var out []netip.Addr
	add := func(a netip.Addr) bool {
		if !slices.Contains(out, a) {
			out = append(out, a)
		}
		return true
	}
	for _, p := range prefixes {
		if p.Bits() >= 31 {
			hosts(p, add)
			continue
		}
		add(lastAddr(p))
	}
	return out
}

// sweepWeb connects to port of every host, at most concurrency at a time,
// and returns in ascending order the hosts that accepted. It stops early
// when ctx ends.
func sweepWeb(ctx context.Context, hosts []netip.Addr, port int, timeout time.Duration, concurrency int) []netip.Addr {
	var (
		g    errgroup.Group
		mu   sync.Mutex
		open []netip.Addr
	)
	g.SetLimit(concurrency)
	d := net.Dialer{Timeout: timeout}
	for _, h := range hosts {
		if ctx.Err() != nil {
			break
		}
		g.Go(func() error {
			c, err := d.DialContext(ctx, "tcp", netip.AddrPortFrom(h, uint16(port)).String())
			if err != nil {
				return nil
			}
			_ = c.Close()
			mu.Lock()
			open = append(open, h)
			mu.Unlock()
			return nil
		})
	}
	_ = g.Wait()
	slices.SortFunc(open, netip.Addr.Compare)
	return open
}
