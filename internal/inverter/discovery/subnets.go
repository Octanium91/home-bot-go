package discovery

import (
	"encoding/binary"
	"fmt"
	"iter"
	"log/slog"
	"net"
	"net/netip"
	"strings"

	"github.com/Octanium91/home-bot-go/internal/domain"
)

// MaxHosts caps the number of addresses one Scan sweeps. A /24 has 254
// hosts; the cap keeps a mis-configured /16 from turning the wizard's
// "scanning..." into a ten-minute wait. Truncation is logged.
const MaxHosts = 4096

// ParseSubnets parses CIDR strings ("192.168.1.0/24") into IPv4 networks.
// Host bits are cleared, so "192.168.1.5/24" becomes 192.168.1.0/24. Blank
// entries are skipped. IPv6 prefixes are rejected because the scanner only
// sweeps IPv4 LANs. Errors wrap domain.ErrValidation.
func ParseSubnets(cidrs []string) ([]*net.IPNet, error) {
	out := make([]*net.IPNet, 0, len(cidrs))
	for _, s := range cidrs {
		s = strings.TrimSpace(s)
		if s == "" {
			continue
		}
		_, n, err := net.ParseCIDR(s)
		if err != nil {
			return nil, fmt.Errorf("%w: bad subnet %q: %w", domain.ErrValidation, s, err)
		}
		p, ok := prefixOf(n)
		if !ok {
			return nil, fmt.Errorf("%w: subnet %q is not IPv4", domain.ErrValidation, s)
		}
		out = append(out, ipNetOf(p))
	}
	return out, nil
}

// LocalSubnets returns the IPv4 networks of every interface that is up and
// not loopback, keeping only private ranges (10/8, 172.16/12, 192.168/16).
// A prefix wider than /24 is shrunk to the /24 that contains the interface
// address (a warning is logged through slog.Default), and duplicates are
// removed. It is the fallback used by Scan when Config.Subnets is empty.
func LocalSubnets() ([]*net.IPNet, error) {
	addrs, err := interfaceAddrs()
	if err != nil {
		return nil, err
	}
	return localSubnetsFrom(addrs, slog.Default()), nil
}

// interfaceAddrs collects the unicast addresses of every up, non-loopback
// interface.
func interfaceAddrs() ([]net.Addr, error) {
	ifaces, err := net.Interfaces()
	if err != nil {
		return nil, fmt.Errorf("discovery: list interfaces: %w", err)
	}
	var addrs []net.Addr
	for _, ifi := range ifaces {
		if ifi.Flags&net.FlagUp == 0 || ifi.Flags&net.FlagLoopback != 0 {
			continue
		}
		as, err := ifi.Addrs()
		if err != nil {
			// A single misbehaving interface must not hide the others.
			continue
		}
		addrs = append(addrs, as...)
	}
	return addrs, nil
}

// localSubnetsFrom is the pure part of LocalSubnets: it filters interface
// addresses down to private IPv4 networks, shrinks anything wider than /24
// to the /24 around the interface address and removes duplicates.
func localSubnetsFrom(addrs []net.Addr, log *slog.Logger) []*net.IPNet {
	if log == nil {
		log = slog.Default()
	}
	seen := make(map[netip.Prefix]struct{})
	var out []*net.IPNet
	for _, a := range addrs {
		n, ok := a.(*net.IPNet)
		if !ok {
			continue
		}
		ip4 := n.IP.To4()
		if ip4 == nil {
			continue
		}
		ip := netip.AddrFrom4([4]byte(ip4))
		if !ip.IsPrivate() {
			// Public, link-local (169.254/16) and loopback addresses are not
			// LANs where an inverter could live.
			continue
		}
		p, ok := prefixOf(n)
		if !ok {
			continue
		}
		if clamped := shrinkTo24(p, ip); clamped != p {
			log.Warn("interface subnet is wider than /24, scanning only the /24 around the interface address",
				"interface_subnet", p.String(), "scan_subnet", clamped.String())
			p = clamped
		}
		if _, dup := seen[p]; dup {
			continue
		}
		seen[p] = struct{}{}
		out = append(out, ipNetOf(p))
	}
	return out
}

// shrinkTo24 returns p unchanged when it is /24 or narrower; otherwise it
// returns the /24 that contains ip (the interface address inside p).
func shrinkTo24(p netip.Prefix, ip netip.Addr) netip.Prefix {
	if p.Bits() >= 24 {
		return p.Masked()
	}
	return netip.PrefixFrom(ip, 24).Masked()
}

// prefixOf converts an IPv4 net.IPNet (4- or 16-byte IP, 4- or 16-byte
// mask) into a masked netip.Prefix.
func prefixOf(n *net.IPNet) (netip.Prefix, bool) {
	if n == nil {
		return netip.Prefix{}, false
	}
	ip4 := n.IP.To4()
	if ip4 == nil {
		return netip.Prefix{}, false
	}
	ones, bits := n.Mask.Size()
	switch bits {
	case 32:
	case 128:
		// IPv4-mapped IPv6 mask (::ffff:0:0/96 + 32 bits).
		if ones < 96 {
			return netip.Prefix{}, false
		}
		ones -= 96
	default:
		// Non-canonical mask.
		return netip.Prefix{}, false
	}
	return netip.PrefixFrom(netip.AddrFrom4([4]byte(ip4)), ones).Masked(), true
}

// ipNetOf converts a prefix back into the canonical 4-byte net.IPNet.
func ipNetOf(p netip.Prefix) *net.IPNet {
	p = p.Masked()
	a := p.Addr().As4()
	return &net.IPNet{IP: net.IP(a[:]), Mask: net.CIDRMask(p.Bits(), 32)}
}

// prefixesOf converts parsed networks into prefixes, dropping anything that
// is not IPv4 (ParseSubnets and localSubnetsFrom never produce such values,
// so this is only defensive).
func prefixesOf(nets []*net.IPNet) []netip.Prefix {
	out := make([]netip.Prefix, 0, len(nets))
	for _, n := range nets {
		if p, ok := prefixOf(n); ok {
			out = append(out, p)
		}
	}
	return out
}

// lastAddr returns the highest address of the prefix (the directed
// broadcast address for /30 and wider).
func lastAddr(p netip.Prefix) netip.Addr {
	a := p.Masked().Addr().As4()
	u := binary.BigEndian.Uint32(a[:])
	if p.Bits() < 32 {
		u |= ^uint32(0) >> uint(p.Bits())
	}
	binary.BigEndian.PutUint32(a[:], u)
	return netip.AddrFrom4(a)
}

// hostSeq yields, in ascending order, the addresses of p worth probing:
// everything except the network and broadcast addresses for /30 and wider,
// both addresses of a /31 (RFC 3021 point-to-point) and the single address
// of a /32.
func hostSeq(p netip.Prefix) iter.Seq[netip.Addr] {
	return func(yield func(netip.Addr) bool) {
		p = p.Masked()
		first, last := p.Addr(), lastAddr(p)
		if p.Bits() <= 30 {
			first, last = first.Next(), last.Prev()
		}
		// Next() of 255.255.255.255 is the invalid zero Addr, which ends the
		// loop for a /0 without wrapping around.
		for a := first; a.IsValid() && a.Compare(last) <= 0; a = a.Next() {
			if !yield(a) {
				return
			}
		}
	}
}

// expandHosts enumerates the hosts of every prefix, deduplicated across
// overlapping prefixes and capped at limit in total. Hitting the cap is
// logged as a warning because it means part of the LAN goes unscanned.
func expandHosts(prefixes []netip.Prefix, limit int, log *slog.Logger) []netip.Addr {
	seen := make(map[netip.Addr]struct{})
	out := make([]netip.Addr, 0, 256)
	for i, p := range prefixes {
		for a := range hostSeq(p) {
			if _, dup := seen[a]; dup {
				continue
			}
			if len(out) >= limit {
				log.Warn("scan host cap reached, scan truncated",
					"cap", limit, "subnet", p.String(), "subnets_skipped", len(prefixes)-i-1)
				return out
			}
			seen[a] = struct{}{}
			out = append(out, a)
		}
	}
	return out
}

// broadcastsOf returns the directed broadcast address of every prefix (for
// /31 and /32, which have no broadcast address, every host address), used
// as the destinations of the Solarman UDP discovery request.
func broadcastsOf(prefixes []netip.Prefix) []netip.Addr {
	seen := make(map[netip.Addr]struct{})
	var out []netip.Addr
	add := func(a netip.Addr) {
		if _, dup := seen[a]; dup {
			return
		}
		seen[a] = struct{}{}
		out = append(out, a)
	}
	for _, p := range prefixes {
		if p.Bits() >= 31 {
			for a := range hostSeq(p) {
				add(a)
			}
			continue
		}
		add(lastAddr(p))
	}
	return out
}
