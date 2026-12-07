package scan

// mdns.go browses mDNS (RFC 6762, DNS-SD of RFC 6763) for the service
// types the drivers want. The queries go from an ephemeral port with the
// unicast-response bit set, so responders answer to that port (a "legacy
// unicast" query) even when avahi owns port 5353 on the host.

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"log/slog"
	"net"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"time"

	"golang.org/x/net/dns/dnsmessage"

	"github.com/Octanium91/home-bot-go/internal/devices"
)

const (
	// mdnsTick is how often the browse sends: the PTR queries every other
	// tick, the follow-up queries every tick.
	mdnsTick = 500 * time.Millisecond
	// mdnsRounds is how many times the PTR queries are sent.
	mdnsRounds = 3
	// mdnsAsks caps the follow-up queries for one name.
	mdnsAsks = 3
	// unicastResponse is the QU bit of a question's class.
	unicastResponse = 1 << 15
)

// packet is one datagram received.
type packet struct {
	data []byte
	src  netip.Addr
}

// browse asks for the services of every type in types and returns those
// resolved to an IPv4 address, after window or when ctx ends.
func browse(ctx context.Context, group *net.UDPAddr, types []string, window time.Duration, log *slog.Logger) []devices.Service {
	conns := openMDNS(group, log)
	if len(conns) == 0 {
		log.Warn("devices scan: no interface to send mDNS queries on")
		return nil
	}

	pkts := make(chan packet, 64)
	done := make(chan struct{})
	var readers sync.WaitGroup
	for _, c := range conns {
		readers.Go(func() {
			buf := make([]byte, 9000)
			for {
				n, src, err := c.ReadFromUDPAddrPort(buf)
				if err != nil {
					return
				}
				select {
				case pkts <- packet{data: slices.Clone(buf[:n]), src: src.Addr().Unmap()}:
				case <-done:
					return
				}
			}
		})
	}
	defer func() {
		close(done)
		for _, c := range conns {
			_ = c.Close()
		}
		readers.Wait()
	}()

	b := newBrowser(types)
	send := func(name string, t dnsmessage.Type) {
		msg, err := query(name, t)
		if err != nil {
			return // a name that cannot be packed; nothing to ask
		}
		for _, c := range conns {
			_, _ = c.WriteToUDP(msg, group)
		}
	}
	sendPTR := func() {
		for _, t := range types {
			send(t+".local.", dnsmessage.TypePTR)
		}
	}

	timer := time.NewTimer(window)
	defer timer.Stop()
	ticker := time.NewTicker(mdnsTick)
	defer ticker.Stop()
	sendPTR()
	for tick := 1; ; {
		select {
		case <-ctx.Done():
			return b.services()
		case <-timer.C:
			return b.services()
		case p := <-pkts:
			b.handle(p)
		case <-ticker.C:
			if tick%2 == 0 && tick/2 < mdnsRounds {
				sendPTR()
			}
			for _, q := range b.followUps() {
				send(q.name, q.typ)
			}
			tick++
		}
	}
}

// openMDNS opens a socket on every home interface (homeInterfaces) that can
// multicast and has an IPv4 address, bound to the interface's address: Linux and Windows
// send a multicast datagram out of the interface that owns its source
// address, so no IP_MULTICAST_IF is needed. When group
// is not a multicast address (the tests), it opens one socket on loopback.
func openMDNS(group *net.UDPAddr, log *slog.Logger) []*net.UDPConn {
	if !group.IP.IsMulticast() {
		c, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
		if err != nil {
			log.Warn("devices scan: mDNS socket", "err", err)
			return nil
		}
		return []*net.UDPConn{c}
	}
	var conns []*net.UDPConn
	for _, ifi := range homeInterfaces() {
		if ifi.Flags&net.FlagMulticast == 0 {
			continue
		}
		ip := ipv4Of(&ifi)
		if ip == nil {
			continue
		}
		c, err := net.ListenUDP("udp4", &net.UDPAddr{IP: ip})
		if err != nil {
			log.Debug("devices scan: mDNS socket", "interface", ifi.Name, "err", err)
			continue
		}
		conns = append(conns, c)
	}
	return conns
}

// ipv4Of returns the first IPv4 address of an interface, nil when none.
func ipv4Of(ifi *net.Interface) net.IP {
	addrs, err := ifi.Addrs()
	if err != nil {
		return nil
	}
	for _, a := range addrs {
		if n, ok := a.(*net.IPNet); ok {
			if ip := n.IP.To4(); ip != nil && !ip.IsLinkLocalUnicast() {
				return ip
			}
		}
	}
	return nil
}

// query packs a question for name of type t with the QU bit set.
func query(name string, t dnsmessage.Type) ([]byte, error) {
	n, err := dnsmessage.NewName(name)
	if err != nil {
		return nil, err
	}
	var id [2]byte
	_, _ = rand.Read(id[:])
	b := dnsmessage.NewBuilder(nil, dnsmessage.Header{ID: binary.BigEndian.Uint16(id[:])})
	if err := b.StartQuestions(); err != nil {
		return nil, err
	}
	if err := b.Question(dnsmessage.Question{Name: n, Type: t, Class: dnsmessage.ClassINET | unicastResponse}); err != nil {
		return nil, err
	}
	return b.Finish()
}

// srv is the target of an SRV record.
type srv struct {
	host string // as received, with the final dot
	port int
}

// browser gathers the records of the answers. Names are kept by their
// lower-cased form, as DNS names compare without case.
type browser struct {
	types     map[string]string            // "_shelly._tcp.local." -> "_shelly._tcp"
	instances map[string]string            // instance name -> its type
	names     map[string]string            // instance name -> as received
	srvs      map[string]srv               // instance name -> SRV
	txts      map[string]map[string]string // instance name -> TXT
	addrs     map[string]netip.Addr        // host name -> IPv4
	srcs      map[string]netip.Addr        // instance name -> who sent its SRV
	asked     map[question]int             // follow-up questions sent
	order     []string                     // instance names as first seen
}

// question is a follow-up query.
type question struct {
	name string
	typ  dnsmessage.Type
}

// newBrowser makes a browser for the service types.
func newBrowser(types []string) *browser {
	b := &browser{
		types:     make(map[string]string, len(types)),
		instances: make(map[string]string),
		names:     make(map[string]string),
		srvs:      make(map[string]srv),
		txts:      make(map[string]map[string]string),
		addrs:     make(map[string]netip.Addr),
		srcs:      make(map[string]netip.Addr),
		asked:     make(map[question]int),
	}
	for _, t := range types {
		b.types[strings.ToLower(t)+".local."] = t
	}
	return b
}

// handle takes the records of one response; anything that does not parse
// is dropped.
func (b *browser) handle(p packet) {
	var ps dnsmessage.Parser
	h, err := ps.Start(p.data)
	if err != nil || !h.Response {
		return
	}
	if err := ps.SkipAllQuestions(); err != nil {
		return
	}
	if !b.section(&ps, p.src, ps.AnswerHeader, ps.SkipAnswer) {
		return
	}
	if err := ps.SkipAllAuthorities(); err != nil {
		return
	}
	b.section(&ps, p.src, ps.AdditionalHeader, ps.SkipAdditional)
}

// section reads the records of one section; false when it did not parse.
func (b *browser) section(ps *dnsmessage.Parser, src netip.Addr, header func() (dnsmessage.ResourceHeader, error), skip func() error) bool {
	for {
		h, err := header()
		if err == dnsmessage.ErrSectionDone {
			return true
		}
		if err != nil {
			return false
		}
		name := strings.ToLower(h.Name.String())
		if h.TTL == 0 {
			// A goodbye: the record is withdrawn.
			if skip() != nil {
				return false
			}
			continue
		}
		switch h.Type {
		case dnsmessage.TypePTR:
			r, err := ps.PTRResource()
			if err != nil {
				return false
			}
			if t, ok := b.types[name]; ok {
				b.addInstance(r.PTR.String(), t)
			}
		case dnsmessage.TypeSRV:
			r, err := ps.SRVResource()
			if err != nil {
				return false
			}
			b.srvs[name] = srv{host: r.Target.String(), port: int(r.Port)}
			if src.Is4() {
				b.srcs[name] = src
			}
		case dnsmessage.TypeTXT:
			r, err := ps.TXTResource()
			if err != nil {
				return false
			}
			b.txts[name] = parseTXT(r.TXT)
		case dnsmessage.TypeA:
			r, err := ps.AResource()
			if err != nil {
				return false
			}
			b.addrs[name] = netip.AddrFrom4(r.A)
		default:
			if skip() != nil {
				return false
			}
		}
	}
}

// addInstance notes an instance of a service type.
func (b *browser) addInstance(name, typ string) {
	key := strings.ToLower(name)
	if _, ok := b.instances[key]; ok {
		return
	}
	b.instances[key] = typ
	b.names[key] = name
	b.order = append(b.order, key)
}

// followUps returns the questions for what is still missing: the SRV and
// TXT of an instance, the address of a host. Each is asked a few times at
// most.
func (b *browser) followUps() []question {
	var qs []question
	ask := func(q question) {
		if b.asked[q] < mdnsAsks {
			b.asked[q]++
			qs = append(qs, q)
		}
	}
	for _, key := range b.order {
		name := b.names[key]
		s, ok := b.srvs[key]
		if !ok {
			ask(question{name, dnsmessage.TypeSRV})
		}
		if _, ok := b.txts[key]; !ok {
			ask(question{name, dnsmessage.TypeTXT})
		}
		if ok {
			if _, ok := b.addrs[strings.ToLower(s.host)]; !ok {
				ask(question{s.host, dnsmessage.TypeA})
			}
		}
	}
	return qs
}

// services returns the instances found with their SRV, in the order they
// were found. The address is the host's A record or, when it never came,
// the address the SRV came from; instances with neither are left out.
func (b *browser) services() []devices.Service {
	var out []devices.Service
	for _, key := range b.order {
		typ := b.instances[key]
		s, ok := b.srvs[key]
		if !ok {
			continue
		}
		addr, ok := b.addrs[strings.ToLower(s.host)]
		if !ok {
			addr, ok = b.srcs[key]
		}
		if !ok {
			continue
		}
		name := b.names[key]
		instance := name
		if suffix := "." + strings.ToLower(typ) + ".local."; strings.HasSuffix(key, suffix) {
			instance = name[:len(name)-len(suffix)]
		}
		out = append(out, devices.Service{
			Type:     typ,
			Instance: instance,
			Host:     strings.TrimSuffix(s.host, "."),
			Addr:     addr,
			Port:     s.port,
			TXT:      b.txts[key],
		})
	}
	return out
}

// parseTXT turns the strings of a TXT record into key=value pairs (RFC 6763
// section 6). Keys are kept as sent; a key without "=" has the value "",
// and the first of a repeated key wins (6.4). An empty record ("") gives an
// empty map.
func parseTXT(ss []string) map[string]string {
	m := make(map[string]string, len(ss))
	for _, s := range ss {
		k, v, _ := strings.Cut(s, "=")
		if k == "" {
			continue
		}
		if _, dup := m[k]; !dup {
			m[k] = v
		}
	}
	return m
}
