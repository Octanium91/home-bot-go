package scan

import (
	"context"
	"log/slog"
	"net"
	"net/netip"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/net/dns/dnsmessage"

	"github.com/Octanium91/home-bot-go/internal/devices"
)

// responder is a fake mDNS responder on loopback. It answers legacy
// unicast queries to the sender from a zone of records; a PTR answer may
// carry other records in the additional section.
type responder struct {
	conn *net.UDPConn

	mu      sync.Mutex
	asked   []string // "name type" of every question
	noQU    int      // questions without the unicast-response bit
	answers map[string][]dnsmessage.Resource
	extra   map[string][]dnsmessage.Resource
}

func rr(name string, ttl uint32, body dnsmessage.ResourceBody) dnsmessage.Resource {
	var t dnsmessage.Type
	switch body.(type) {
	case *dnsmessage.PTRResource:
		t = dnsmessage.TypePTR
	case *dnsmessage.SRVResource:
		t = dnsmessage.TypeSRV
	case *dnsmessage.TXTResource:
		t = dnsmessage.TypeTXT
	case *dnsmessage.AResource:
		t = dnsmessage.TypeA
	}
	return dnsmessage.Resource{
		Header: dnsmessage.ResourceHeader{Name: dnsmessage.MustNewName(name), Type: t, Class: dnsmessage.ClassINET | 1<<15, TTL: ttl},
		Body:   body,
	}
}

func ptr(name, target string) dnsmessage.Resource {
	return rr(name, 4500, &dnsmessage.PTRResource{PTR: dnsmessage.MustNewName(target)})
}

func srvRR(name, host string, port uint16) dnsmessage.Resource {
	return rr(name, 120, &dnsmessage.SRVResource{Port: port, Target: dnsmessage.MustNewName(host)})
}

func txtRR(name string, ss ...string) dnsmessage.Resource {
	return rr(name, 4500, &dnsmessage.TXTResource{TXT: ss})
}

func aRR(name string, a [4]byte) dnsmessage.Resource {
	return rr(name, 120, &dnsmessage.AResource{A: a})
}

func key(name string, t dnsmessage.Type) string { return strings.ToLower(name) + " " + t.String() }

// newResponder starts the fake responder with a zone of three service
// types: _shelly._tcp answers everything at once, _http._tcp only the PTR
// (SRV, TXT and A come on their own questions), _miio._udp has no A record
// (the address is the sender's). A goodbye (TTL 0) for _hap._tcp is ignored.
func newResponder(t *testing.T) *responder {
	t.Helper()
	c, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	const (
		plug   = "Plug One._shelly._tcp.local."
		lamp   = "Lamp._http._tcp.local."
		vacuum = "Vacuum._miio._udp.local."
		gone   = "Gone._hap._tcp.local."
	)
	r := &responder{
		conn: c,
		answers: map[string][]dnsmessage.Resource{
			key("_shelly._tcp.local.", dnsmessage.TypePTR): {ptr("_shelly._tcp.local.", plug)},
			key("_http._tcp.local.", dnsmessage.TypePTR):   {ptr("_http._tcp.local.", lamp)},
			key(lamp, dnsmessage.TypeSRV):                  {srvRR(lamp, "lamp.local.", 8080)},
			key(lamp, dnsmessage.TypeTXT):                  {txtRR(lamp, "path=/", "Path=/other")},
			key("lamp.local.", dnsmessage.TypeA):           {aRR("lamp.local.", [4]byte{192, 0, 2, 11})},
			key("_miio._udp.local.", dnsmessage.TypePTR): {
				ptr("_miio._udp.local.", vacuum), srvRR(vacuum, "vac.local.", 54321), txtRR(vacuum, ""),
			},
			key("_hap._tcp.local.", dnsmessage.TypePTR): {rr("_hap._tcp.local.", 0, &dnsmessage.PTRResource{PTR: dnsmessage.MustNewName(gone)})},
		},
		extra: map[string][]dnsmessage.Resource{
			key("_shelly._tcp.local.", dnsmessage.TypePTR): {
				srvRR(plug, "plug-one.local.", 80),
				txtRR(plug, "gen=2", "app=Plus1", "flag"),
				aRR("plug-one.local.", [4]byte{192, 0, 2, 10}),
			},
		},
	}
	go r.serve()
	t.Cleanup(func() { _ = c.Close() })
	return r
}

func (r *responder) addr() *net.UDPAddr { return r.conn.LocalAddr().(*net.UDPAddr) }

func (r *responder) serve() {
	buf := make([]byte, 9000)
	for {
		n, src, err := r.conn.ReadFromUDP(buf)
		if err != nil {
			return
		}
		var q dnsmessage.Message
		if q.Unpack(buf[:n]) != nil || q.Response {
			continue
		}
		resp := dnsmessage.Message{
			Header:    dnsmessage.Header{ID: q.ID, Response: true, Authoritative: true},
			Questions: q.Questions,
		}
		r.mu.Lock()
		for _, qq := range q.Questions {
			k := key(qq.Name.String(), qq.Type)
			r.asked = append(r.asked, k)
			if qq.Class&(1<<15) == 0 {
				r.noQU++
			}
			resp.Answers = append(resp.Answers, r.answers[k]...)
			resp.Additionals = append(resp.Additionals, r.extra[k]...)
		}
		r.mu.Unlock()
		if len(resp.Answers) == 0 {
			continue
		}
		b, err := resp.Pack()
		if err != nil {
			panic(err)
		}
		_, _ = r.conn.WriteToUDP(b, src)
	}
}

func (r *responder) count(k string) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	n := 0
	for _, a := range r.asked {
		if a == k {
			n++
		}
	}
	return n
}

func TestBrowse(t *testing.T) {
	r := newResponder(t)
	types := []string{"_shelly._tcp", "_http._tcp", "_miio._udp", "_hap._tcp", "_matter._tcp"}
	got := browse(context.Background(), r.addr(), types, 2*time.Second, slog.Default())

	want := []devices.Service{
		{Type: "_shelly._tcp", Instance: "Plug One", Host: "plug-one.local", Addr: netip.MustParseAddr("192.0.2.10"), Port: 80,
			TXT: map[string]string{"gen": "2", "app": "Plus1", "flag": ""}},
		{Type: "_http._tcp", Instance: "Lamp", Host: "lamp.local", Addr: netip.MustParseAddr("192.0.2.11"), Port: 8080,
			TXT: map[string]string{"path": "/", "Path": "/other"}},
		{Type: "_miio._udp", Instance: "Vacuum", Host: "vac.local", Addr: netip.MustParseAddr("127.0.0.1"), Port: 54321,
			TXT: map[string]string{}},
	}
	byType := func(ss []devices.Service) map[string]devices.Service {
		m := make(map[string]devices.Service)
		for _, s := range ss {
			m[s.Type] = s
		}
		return m
	}
	if len(got) != len(want) || !reflect.DeepEqual(byType(got), byType(want)) {
		t.Fatalf("browse:\n got %+v\nwant %+v", got, want)
	}

	// The PTR queries are repeated; the follow-ups are capped.
	if n := r.count(key("_shelly._tcp.local.", dnsmessage.TypePTR)); n < 2 || n > mdnsRounds {
		t.Errorf("PTR _shelly asked %d times, want 2..%d", n, mdnsRounds)
	}
	if n := r.count(key("vac.local.", dnsmessage.TypeA)); n < 1 || n > mdnsAsks {
		t.Errorf("A of vac.local asked %d times, want 1..%d", n, mdnsAsks)
	}
	if n := r.count(key("Plug One._shelly._tcp.local.", dnsmessage.TypeSRV)); n != 0 {
		t.Errorf("SRV of a complete instance asked %d times", n)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.noQU != 0 {
		t.Errorf("%d questions without the unicast-response bit", r.noQU)
	}
}

func TestBrowseStopsWithContext(t *testing.T) {
	r := newResponder(t)
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	start := time.Now()
	browse(ctx, r.addr(), []string{"_shelly._tcp"}, 10*time.Second, slog.Default())
	if d := time.Since(start); d > 2*time.Second {
		t.Fatalf("browse took %v after the context ended", d)
	}
}

func TestParseTXT(t *testing.T) {
	tests := []struct {
		name string
		in   []string
		want map[string]string
	}{
		{"empty record", []string{""}, map[string]string{}},
		{"pairs", []string{"a=1", "b=x=y"}, map[string]string{"a": "1", "b": "x=y"}},
		{"flag", []string{"flag"}, map[string]string{"flag": ""}},
		{"empty value", []string{"a="}, map[string]string{"a": ""}},
		{"first wins", []string{"a=1", "a=2"}, map[string]string{"a": "1"}},
		{"case kept", []string{"Id=1", "id=2"}, map[string]string{"Id": "1", "id": "2"}},
		{"no key", []string{"=v"}, map[string]string{}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := parseTXT(tt.in); !reflect.DeepEqual(got, tt.want) {
				t.Errorf("parseTXT(%q) = %v, want %v", tt.in, got, tt.want)
			}
		})
	}
}

func TestQuery(t *testing.T) {
	b, err := query("_shelly._tcp.local.", dnsmessage.TypePTR)
	if err != nil {
		t.Fatal(err)
	}
	var m dnsmessage.Message
	if err := m.Unpack(b); err != nil {
		t.Fatal(err)
	}
	if m.Response || len(m.Questions) != 1 {
		t.Fatalf("query: %+v", m)
	}
	q := m.Questions[0]
	if q.Name.String() != "_shelly._tcp.local." || q.Type != dnsmessage.TypePTR || q.Class != dnsmessage.ClassINET|unicastResponse {
		t.Errorf("question: %+v", q)
	}
	if _, err := query("no-final-dot.local", dnsmessage.TypeA); err == nil {
		t.Error("a name without the final dot packed")
	}
}
