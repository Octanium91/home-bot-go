//go:build loadtest

// Package simnet is what every simulated device of the load test shares
// (docs/LOADTEST.md, section 5): how long it takes to answer, the faults of
// 5.5 switched per device, and the counters of its reads and actions that
// the measurements of 8.1 are made from. Listeners bind loopback addresses
// only.
package simnet

import (
	"context"
	"errors"
	"math/rand/v2"
	"net"
	"net/http"
	"sync"
	"time"
)

// Fault is what is wrong with a simulated device (5.5). A wrong key is not
// a Fault: the device changes the secret it accepts (Device.SetSecret).
type Fault string

const (
	// FaultNone: the device works.
	FaultNone Fault = ""
	// FaultOffline: connections are refused (the listener is closed) and
	// UDP packets are dropped.
	FaultOffline Fault = "offline"
	// FaultStalled: connections are accepted and never answered; UDP
	// packets are dropped.
	FaultStalled Fault = "stalled"
	// FaultSlow: every answer comes SlowBy later than usual.
	FaultSlow Fault = "slow"
	// FaultGarbage: a connection gets random bytes and is closed; a UDP
	// packet gets random bytes back.
	FaultGarbage Fault = "garbage"
)

// SlowBy is the extra delay of FaultSlow.
const SlowBy = 4 * time.Second

// Latency returns how long one answer takes.
type Latency func() time.Duration

// DefaultLatency is the answer time of 5.4: 5 to 80 ms, and in 2% of the
// answers 1 to 3 s. It is safe for concurrent use.
func DefaultLatency(seed uint64) Latency {
	var mu sync.Mutex
	r := rand.New(rand.NewPCG(seed, seed^0x9e3779b97f4a7c15))
	return func() time.Duration {
		mu.Lock()
		defer mu.Unlock()
		if r.IntN(100) < 2 {
			return time.Second + time.Duration(r.Int64N(int64(2*time.Second)))
		}
		return 5*time.Millisecond + time.Duration(r.Int64N(int64(75*time.Millisecond)))
	}
}

// Behaviour is how a device answers now: its fault and its latency. The
// listeners of this package apply it; a device may ask it too.
type Behaviour struct {
	mu      sync.Mutex
	fault   Fault
	latency Latency
	// changed is closed and replaced on every SetFault.
	changed chan struct{}
	// onChange are the listeners to tell of a change (offline closes and
	// reopens them).
	onChange []func(Fault)
}

// NewBehaviour returns a working device with latency (nil: no delay).
func NewBehaviour(latency Latency) *Behaviour {
	return &Behaviour{latency: latency, changed: make(chan struct{})}
}

// Fault returns the current fault.
func (b *Behaviour) Fault() Fault {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.fault
}

// SetFault switches the fault.
func (b *Behaviour) SetFault(f Fault) {
	b.mu.Lock()
	if b.fault == f {
		b.mu.Unlock()
		return
	}
	b.fault = f
	close(b.changed)
	b.changed = make(chan struct{})
	hooks := append([]func(Fault){}, b.onChange...)
	b.mu.Unlock()
	for _, h := range hooks {
		h(f)
	}
}

// Changed returns a channel closed at the next SetFault.
func (b *Behaviour) Changed() <-chan struct{} {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.changed
}

func (b *Behaviour) watch(h func(Fault)) {
	b.mu.Lock()
	b.onChange = append(b.onChange, h)
	b.mu.Unlock()
}

// Delay is how long the next answer waits: the latency, plus SlowBy when
// slow.
func (b *Behaviour) Delay() time.Duration {
	b.mu.Lock()
	lat, f := b.latency, b.fault
	b.mu.Unlock()
	var d time.Duration
	if lat != nil {
		d = lat()
	}
	if f == FaultSlow {
		d += SlowBy
	}
	return d
}

// Wait sleeps Delay, or until ctx ends (false then).
func (b *Behaviour) Wait(ctx context.Context) bool {
	d := b.Delay()
	if d <= 0 {
		return ctx.Err() == nil
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return true
	case <-ctx.Done():
		return false
	}
}

// Act is one action a device carried out.
type Act struct {
	At     time.Time `json:"at"`
	Action string    `json:"action"`
}

// Stats counts what the bot did to a device: every read (the request that
// returns its state) and every action, with their times.
type Stats struct {
	mu    sync.Mutex
	reads []time.Time
	acts  []Act
	other int64 // requests that were neither (probes, handshakes)
}

// Read counts a read now.
func (s *Stats) Read() {
	s.mu.Lock()
	s.reads = append(s.reads, time.Now())
	s.mu.Unlock()
}

// Acted counts an action now.
func (s *Stats) Acted(action string) {
	s.mu.Lock()
	s.acts = append(s.acts, Act{At: time.Now(), Action: action})
	s.mu.Unlock()
}

// Other counts any other request.
func (s *Stats) Other() {
	s.mu.Lock()
	s.other++
	s.mu.Unlock()
}

// Snapshot returns copies of the reads and actions so far.
func (s *Stats) Snapshot() (reads []time.Time, acts []Act, other int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]time.Time(nil), s.reads...), append([]Act(nil), s.acts...), s.other
}

// Device is a simulated Wi-Fi device as the harness drives it.
type Device interface {
	// Name is the device's id in the plan ("tuya-017").
	Name() string
	// Brand is the devices.Brand* of the bot.
	Brand() string
	// Addr is "host:port" where it answers; the bot is given it as is.
	Addr() string
	// MakerID is the maker's id the bot derives the device id from
	// (devices.WiFiDeviceID(Brand(), MakerID())).
	MakerID() string
	// Secret is what the bot must be given (a Tuya local key, a Xiaomi
	// token, a password; "" for none).
	Secret() string
	// SetSecret changes the secret the device accepts (the wrong-key
	// fault: the bot keeps the old one).
	SetSecret(s string)
	// Behaviour is its fault and latency.
	Behaviour() *Behaviour
	// Stats are its counters.
	Stats() *Stats
	// Close stops it.
	Close() error
}

// Listener is a TCP listener that applies a Behaviour: offline closes it
// and every connection it accepted (reopened when the fault clears),
// stalled holds new connections without answering, garbage answers them
// with random bytes, and every other connection is handed to handle after
// the delay of the behaviour.
type Listener struct {
	addr   string
	beh    *Behaviour
	handle func(net.Conn)

	mu     sync.Mutex
	ln     net.Listener
	conns  map[net.Conn]struct{}
	closed bool
}

// ListenTCP listens on addr (a loopback "host:port") and serves every
// connection with handle, which owns and closes it.
func ListenTCP(addr string, beh *Behaviour, handle func(net.Conn)) (*Listener, error) {
	l := &Listener{addr: addr, beh: beh, handle: handle, conns: map[net.Conn]struct{}{}}
	if err := l.open(); err != nil {
		return nil, err
	}
	beh.watch(l.faultChanged)
	return l, nil
}

// Addr returns the address it listens on.
func (l *Listener) Addr() string { return l.addr }

func (l *Listener) open() error {
	ln, err := net.Listen("tcp", l.addr)
	if err != nil {
		return err
	}
	l.mu.Lock()
	if l.closed {
		l.mu.Unlock()
		ln.Close()
		return net.ErrClosed
	}
	l.ln = ln
	l.addr = ln.Addr().String()
	l.mu.Unlock()
	go l.accept(ln)
	return nil
}

func (l *Listener) faultChanged(f Fault) {
	l.mu.Lock()
	ln := l.ln
	closed := l.closed
	l.mu.Unlock()
	if closed {
		return
	}
	switch {
	case f == FaultOffline && ln != nil:
		l.mu.Lock()
		l.ln = nil
		conns := l.conns
		l.conns = map[net.Conn]struct{}{}
		l.mu.Unlock()
		ln.Close()
		for c := range conns {
			c.Close()
		}
	case f != FaultOffline && ln == nil:
		// The port was ours a moment ago; retry briefly in case Windows
		// keeps it a little longer.
		for i := 0; i < 20; i++ {
			if err := l.open(); err == nil || errors.Is(err, net.ErrClosed) {
				return
			}
			time.Sleep(50 * time.Millisecond)
		}
	}
}

func (l *Listener) accept(ln net.Listener) {
	for {
		c, err := ln.Accept()
		if err != nil {
			var ne net.Error
			if errors.As(err, &ne) && ne.Timeout() {
				continue
			}
			return
		}
		l.mu.Lock()
		if l.ln != ln {
			l.mu.Unlock()
			c.Close()
			continue
		}
		l.conns[c] = struct{}{}
		l.mu.Unlock()
		go l.serve(c)
	}
}

func (l *Listener) forget(c net.Conn) {
	l.mu.Lock()
	delete(l.conns, c)
	l.mu.Unlock()
}

func (l *Listener) serve(c net.Conn) {
	switch l.beh.Fault() {
	case FaultStalled:
		// Hold it until the peer gives up or the fault changes.
		go func() {
			<-l.beh.Changed()
			c.Close()
		}()
		buf := make([]byte, 512)
		for {
			if _, err := c.Read(buf); err != nil {
				break
			}
		}
		c.Close()
		l.forget(c)
		return
	case FaultGarbage:
		c.Write(Garbage(64))
		c.Close()
		l.forget(c)
		return
	}
	if d := l.beh.Delay(); d > 0 {
		time.Sleep(d)
	}
	l.handle(&trackedConn{Conn: c, l: l})
}

type trackedConn struct {
	net.Conn
	l    *Listener
	once sync.Once
}

func (t *trackedConn) Close() error {
	t.once.Do(func() { t.l.forget(t.Conn) })
	return t.Conn.Close()
}

// Close stops the listener and its connections.
func (l *Listener) Close() error {
	l.mu.Lock()
	l.closed = true
	ln := l.ln
	l.ln = nil
	conns := l.conns
	l.conns = map[net.Conn]struct{}{}
	l.mu.Unlock()
	if ln != nil {
		ln.Close()
	}
	for c := range conns {
		c.Close()
	}
	return nil
}

// chanListener feeds the connections of a Listener to an http.Server.
type chanListener struct {
	addr  net.Addr
	ch    chan net.Conn
	done  chan struct{}
	close sync.Once
}

func (c *chanListener) Accept() (net.Conn, error) {
	select {
	case conn := <-c.ch:
		return conn, nil
	case <-c.done:
		return nil, net.ErrClosed
	}
}

func (c *chanListener) Close() error {
	c.close.Do(func() { close(c.done) })
	return nil
}

func (c *chanListener) Addr() net.Addr { return c.addr }

// HTTPServer is an HTTP device on a Listener.
type HTTPServer struct {
	*Listener
	srv *http.Server
	cl  *chanListener
}

// ServeHTTP serves h on addr with the behaviour's faults and delays (the
// delay applies per connection; the drivers connect for every call).
func ServeHTTP(addr string, beh *Behaviour, h http.Handler) (*HTTPServer, error) {
	tcp, err := net.ResolveTCPAddr("tcp", addr)
	if err != nil {
		return nil, err
	}
	cl := &chanListener{addr: tcp, ch: make(chan net.Conn), done: make(chan struct{})}
	s := &HTTPServer{cl: cl, srv: &http.Server{Handler: h, ReadHeaderTimeout: 10 * time.Second, IdleTimeout: 30 * time.Second}}
	l, err := ListenTCP(addr, beh, func(c net.Conn) {
		select {
		case cl.ch <- c:
		case <-cl.done:
			c.Close()
		}
	})
	if err != nil {
		return nil, err
	}
	s.Listener = l
	go s.srv.Serve(cl)
	return s, nil
}

// Close stops the server.
func (s *HTTPServer) Close() error {
	s.Listener.Close()
	s.cl.Close()
	return s.srv.Close()
}

// UDPHandler answers one packet; reply sends an answer to its sender.
type UDPHandler func(pkt []byte, from *net.UDPAddr, reply func([]byte))

// UDPListener is a UDP socket that applies a Behaviour: offline and
// stalled drop packets, garbage answers with random bytes, and every other
// packet is handed to handle after the delay.
type UDPListener struct {
	conn *net.UDPConn
	beh  *Behaviour
}

// ListenUDP listens on addr and serves every packet with handle (in its
// own goroutine).
func ListenUDP(addr string, beh *Behaviour, handle UDPHandler) (*UDPListener, error) {
	ua, err := net.ResolveUDPAddr("udp4", addr)
	if err != nil {
		return nil, err
	}
	conn, err := net.ListenUDP("udp4", ua)
	if err != nil {
		return nil, err
	}
	u := &UDPListener{conn: conn, beh: beh}
	go func() {
		buf := make([]byte, 64<<10)
		for {
			n, from, err := conn.ReadFromUDP(buf)
			if err != nil {
				if errors.Is(err, net.ErrClosed) {
					return
				}
				continue
			}
			pkt := append([]byte(nil), buf[:n]...)
			reply := func(b []byte) { conn.WriteToUDP(b, from) }
			switch beh.Fault() {
			case FaultOffline, FaultStalled:
				continue
			case FaultGarbage:
				reply(Garbage(48))
				continue
			}
			go func() {
				if d := beh.Delay(); d > 0 {
					time.Sleep(d)
				}
				handle(pkt, from, reply)
			}()
		}
	}()
	return u, nil
}

// Addr returns the address it listens on.
func (u *UDPListener) Addr() string { return u.conn.LocalAddr().String() }

// Close stops it.
func (u *UDPListener) Close() error { return u.conn.Close() }

// Garbage returns n random bytes.
func Garbage(n int) []byte {
	b := make([]byte, n)
	for i := range b {
		b[i] = byte(rand.IntN(256))
	}
	return b
}
