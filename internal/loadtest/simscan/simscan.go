//go:build loadtest

// Package simscan answers the bot's network search on loopback
// (docs/LOADTEST.md, 5.6): an mDNS responder for many devices (the bot is
// pointed at it with HOMEBOT_SCAN_MDNS, so no multicast is needed), an SSDP
// responder for Yeelight bulbs (HOMEBOT_YEELIGHT_SEARCH), and Tuya beacons
// sent from each Tuya device's own address to UDP 6667 on 127.0.0.1. The
// miIO hello goes straight to a simulated device (HOMEBOT_MIIO_HELLO).
package simscan

import (
	"errors"
	"fmt"
	"net"
	"net/netip"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/net/dns/dnsmessage"

	"github.com/Octanium91/home-bot-go/internal/devices"
)

// MDNSPort is the port of the mDNS stand-in.
const MDNSPort = 15353

// Responder is the mDNS and SSDP stand-in.
type Responder struct {
	mdns *net.UDPConn
	ssdp *net.UDPConn

	mu       sync.Mutex
	services []devices.Service
	bulbs    [][]byte

	// Queries counts the mDNS questions and SSDP searches answered.
	Queries  atomic.Int64
	Searches atomic.Int64
}

// Start listens for mDNS on host:MDNSPort (Windows holds 5353 for its own
// mDNS; the search sends unicast to any port) and SSDP on host:1982.
func Start(host string) (*Responder, error) {
	ip := net.ParseIP(host)
	m, err := net.ListenUDP("udp4", &net.UDPAddr{IP: ip, Port: MDNSPort})
	if err != nil {
		return nil, fmt.Errorf("simscan: mDNS: %w", err)
	}
	s, err := net.ListenUDP("udp4", &net.UDPAddr{IP: ip, Port: 1982})
	if err != nil {
		m.Close()
		return nil, fmt.Errorf("simscan: SSDP: %w", err)
	}
	r := &Responder{mdns: m, ssdp: s}
	go r.serveMDNS()
	go r.serveSSDP()
	return r, nil
}

// MDNSAddr and SSDPAddr are what the bot is given.
func (r *Responder) MDNSAddr() string { return r.mdns.LocalAddr().String() }
func (r *Responder) SSDPAddr() string { return r.ssdp.LocalAddr().String() }

// AddService announces a service.
func (r *Responder) AddService(s devices.Service) {
	r.mu.Lock()
	r.services = append(r.services, s)
	r.mu.Unlock()
}

// AddBulb answers every search with reply too.
func (r *Responder) AddBulb(reply []byte) {
	r.mu.Lock()
	r.bulbs = append(r.bulbs, reply)
	r.mu.Unlock()
}

// Matter returns the service of a simulated Matter device i at addr.
func Matter(i int, addr netip.Addr) devices.Service {
	return devices.Service{
		Type: "_matter._tcp", Instance: fmt.Sprintf("%016X-%016X", 0xA1B2C3D4E5F60000+uint64(i), 0x1000+uint64(i)),
		Host: fmt.Sprintf("matter-%02d.local", i), Addr: addr, Port: 5540,
		TXT: map[string]string{"VP": "4447+" + fmt.Sprint(8000+i), "DN": fmt.Sprintf("Matter %02d", i), "DT": "266"},
	}
}

// Close stops it.
func (r *Responder) Close() error {
	return errors.Join(r.mdns.Close(), r.ssdp.Close())
}

func name(s string) dnsmessage.Name {
	if !strings.HasSuffix(s, ".") {
		s += "."
	}
	return dnsmessage.MustNewName(s)
}

func hdr(n string, t dnsmessage.Type, ttl uint32) dnsmessage.ResourceHeader {
	return dnsmessage.ResourceHeader{Name: name(n), Type: t, Class: dnsmessage.ClassINET | 1<<15, TTL: ttl}
}

// records are the answers for one service: a PTR, and SRV, TXT and A as
// additionals.
func records(s devices.Service) (dnsmessage.Resource, []dnsmessage.Resource) {
	typ := s.Type + ".local."
	inst := s.Instance + "." + typ
	host := s.Host
	if host == "" {
		host = strings.ReplaceAll(s.Instance, " ", "-") + ".local"
	}
	host = strings.TrimSuffix(host, ".") + "."
	ptr := dnsmessage.Resource{Header: hdr(typ, dnsmessage.TypePTR, 4500), Body: &dnsmessage.PTRResource{PTR: name(inst)}}
	var txt []string
	for k, v := range s.TXT {
		txt = append(txt, k+"="+v)
	}
	if len(txt) == 0 {
		txt = []string{""}
	}
	extra := []dnsmessage.Resource{
		{Header: hdr(inst, dnsmessage.TypeSRV, 120), Body: &dnsmessage.SRVResource{Port: uint16(s.Port), Target: name(host)}},
		{Header: hdr(inst, dnsmessage.TypeTXT, 4500), Body: &dnsmessage.TXTResource{TXT: txt}},
	}
	if s.Addr.Is4() {
		extra = append(extra, dnsmessage.Resource{Header: hdr(host, dnsmessage.TypeA, 120), Body: &dnsmessage.AResource{A: s.Addr.As4()}})
	}
	return ptr, extra
}

func (r *Responder) serveMDNS() {
	buf := make([]byte, 9000)
	for {
		n, src, err := r.mdns.ReadFromUDP(buf)
		if err != nil {
			if errors.Is(err, net.ErrClosed) {
				return
			}
			continue
		}
		var q dnsmessage.Message
		if q.Unpack(buf[:n]) != nil || q.Response {
			continue
		}
		r.mu.Lock()
		list := append([]devices.Service(nil), r.services...)
		r.mu.Unlock()
		for _, qq := range q.Questions {
			if qq.Type != dnsmessage.TypePTR {
				continue
			}
			asked := strings.ToLower(qq.Name.String())
			for _, s := range list {
				if strings.ToLower(s.Type+".local.") != asked {
					continue
				}
				r.Queries.Add(1)
				ptr, extra := records(s)
				resp := dnsmessage.Message{
					Header:      dnsmessage.Header{ID: q.ID, Response: true, Authoritative: true},
					Answers:     []dnsmessage.Resource{ptr},
					Additionals: extra,
				}
				b, err := resp.Pack()
				if err != nil {
					continue
				}
				_, _ = r.mdns.WriteToUDP(b, src)
			}
		}
	}
}

func (r *Responder) serveSSDP() {
	buf := make([]byte, 2048)
	for {
		n, src, err := r.ssdp.ReadFromUDP(buf)
		if err != nil {
			if errors.Is(err, net.ErrClosed) {
				return
			}
			continue
		}
		if !strings.Contains(string(buf[:n]), "M-SEARCH") {
			continue
		}
		r.Searches.Add(1)
		r.mu.Lock()
		bulbs := append([][]byte(nil), r.bulbs...)
		r.mu.Unlock()
		for _, b := range bulbs {
			_, _ = r.ssdp.WriteToUDP(b, src)
		}
	}
}

// Beacon is one Tuya device announcing itself.
type Beacon struct {
	Host    string
	Payload []byte
}

// Beacons sends every beacon from its device's address to 127.0.0.1:6667
// every period until stop is closed; as the real devices do, without
// waiting to be asked. It returns how many were sent.
func Beacons(list []Beacon, period time.Duration, stop <-chan struct{}) *atomic.Int64 {
	sent := &atomic.Int64{}
	conns := map[string]*net.UDPConn{}
	for _, b := range list {
		if conns[b.Host] != nil {
			continue
		}
		c, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.ParseIP(b.Host)})
		if err != nil {
			continue
		}
		conns[b.Host] = c
	}
	dst := &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 6667}
	go func() {
		defer func() {
			for _, c := range conns {
				c.Close()
			}
		}()
		t := time.NewTicker(period)
		defer t.Stop()
		for {
			for _, b := range list {
				if c := conns[b.Host]; c != nil {
					if _, err := c.WriteToUDP(b.Payload, dst); err == nil {
						sent.Add(1)
					}
				}
			}
			select {
			case <-stop:
				return
			case <-t.C:
			}
		}
	}()
	return sent
}
