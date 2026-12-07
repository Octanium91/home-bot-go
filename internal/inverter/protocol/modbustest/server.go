// Package modbustest provides fake Modbus devices for tests: a Modbus TCP
// server and a Solarman V5 data-logger emulator, both serving FC03/FC04
// reads from an in-memory register map bound to 127.0.0.1:0.
//
// Typical use:
//
//	addr := modbustest.NewServer(t, map[uint16]uint16{0: 3, 184: 87})
//	tr := protocol.NewModbusTCP(addr, time.Second)
//
// or, when registers must change during the test:
//
//	srv := modbustest.Start(t, nil)
//	srv.Set(184, 42)
//	tr := protocol.NewModbusTCP(srv.Addr(), time.Second)
//
// Servers are closed automatically through t.Cleanup. Outside tests, Listen
// starts one without a testing.TB; its caller closes it.
package modbustest

import (
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/Octanium91/home-bot-go/internal/inverter/protocol"
)

// Server is a fake Modbus device listening on a loopback TCP port.
type Server struct {
	ln       net.Listener
	solarman bool
	serial   uint32

	mu         sync.RWMutex
	regs       map[uint16]uint16
	strict     bool
	stall      bool
	heartbeats int
	conns      map[net.Conn]struct{}

	requests  atomic.Int64
	onRequest atomic.Pointer[func(fc byte, addr, count uint16)]
	respSeq   atomic.Uint32
	wg        sync.WaitGroup
	closed    chan struct{}
}

// NewServer starts a Modbus TCP server serving regs and returns its
// "127.0.0.1:port" address. Unmapped registers read as 0 (see SetStrict).
func NewServer(t testing.TB, regs map[uint16]uint16) (addr string) {
	return Start(t, regs).Addr()
}

// NewSolarmanServer starts a Solarman V5 logger emulator with the given
// logger serial serving regs and returns its address.
func NewSolarmanServer(t testing.TB, serial uint32, regs map[uint16]uint16) (addr string) {
	return StartSolarman(t, serial, regs).Addr()
}

// Start starts a Modbus TCP server and returns the handle for runtime
// changes (Set, SetStall, ...).
func Start(t testing.TB, regs map[uint16]uint16) *Server {
	return start(t, regs, false, 0)
}

// StartSolarman starts a Solarman V5 logger emulator and returns its handle.
func StartSolarman(t testing.TB, serial uint32, regs map[uint16]uint16) *Server {
	return start(t, regs, true, serial)
}

func start(t testing.TB, regs map[uint16]uint16, solarman bool, serial uint32) *Server {
	t.Helper()
	s, err := Listen("127.0.0.1:0", regs, solarman, serial)
	if err != nil {
		t.Fatalf("modbustest: %v", err)
	}
	t.Cleanup(s.Close)
	return s
}

// Listen starts a server on addr ("127.0.0.1:0" or a fixed loopback
// address) without a test: a Solarman V5 logger emulator with the given
// logger serial when solarman is set, plain Modbus TCP otherwise. Errors are
// returned; the caller stops the server with Close.
func Listen(addr string, regs map[uint16]uint16, solarman bool, serial uint32) (*Server, error) {
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return nil, fmt.Errorf("listen %s: %w", addr, err)
	}
	s := &Server{
		ln:       ln,
		solarman: solarman,
		serial:   serial,
		regs:     make(map[uint16]uint16, len(regs)),
		conns:    make(map[net.Conn]struct{}),
		closed:   make(chan struct{}),
	}
	for k, v := range regs {
		s.regs[k] = v
	}
	s.wg.Add(1)
	go s.acceptLoop()
	return s, nil
}

// OnRequest sets f to be called with every Modbus request received, stalled
// ones included, before it is answered (nil removes it). f runs on the
// connection's goroutine and must not block.
func (s *Server) OnRequest(f func(fc byte, addr, count uint16)) {
	if f == nil {
		s.onRequest.Store(nil)
		return
	}
	s.onRequest.Store(&f)
}

// received counts a request and tells the OnRequest callback.
func (s *Server) received(pdu []byte) {
	s.requests.Add(1)
	f := s.onRequest.Load()
	if f == nil {
		return
	}
	var fc byte
	var addr, count uint16
	if len(pdu) > 0 {
		fc = pdu[0]
	}
	if len(pdu) >= 5 {
		addr = binary.BigEndian.Uint16(pdu[1:])
		count = binary.BigEndian.Uint16(pdu[3:])
	}
	(*f)(fc, addr, count)
}

// Addr returns "127.0.0.1:port".
func (s *Server) Addr() string { return s.ln.Addr().String() }

// Host returns the listening IP ("127.0.0.1").
func (s *Server) Host() string {
	h, _, _ := net.SplitHostPort(s.Addr())
	return h
}

// Port returns the listening TCP port.
func (s *Server) Port() int {
	_, p, _ := net.SplitHostPort(s.Addr())
	n, _ := strconv.Atoi(p)
	return n
}

// Serial returns the emulated logger serial (0 for plain Modbus TCP).
func (s *Server) Serial() uint32 { return s.serial }

// Set stores one register value.
func (s *Server) Set(addr, value uint16) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.regs[addr] = value
}

// SetAll stores every entry of regs.
func (s *Server) SetAll(regs map[uint16]uint16) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for k, v := range regs {
		s.regs[k] = v
	}
}

// SetU32 stores a 32-bit value as two registers, low word first (the
// Deye / Solarman convention for 32-bit values).
func (s *Server) SetU32(addr uint16, value uint32) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.regs[addr] = uint16(value)
	s.regs[addr+1] = uint16(value >> 16)
}

// SetI16 stores a signed 16-bit value.
func (s *Server) SetI16(addr uint16, value int16) {
	s.Set(addr, uint16(value))
}

// SetString stores an ASCII string two characters per register (first
// character in the high byte), padding the last register with 0.
func (s *Server) SetString(addr uint16, str string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := 0; i < len(str); i += 2 {
		hi := uint16(str[i]) << 8
		var lo uint16
		if i+1 < len(str) {
			lo = uint16(str[i+1])
		}
		s.regs[addr+uint16(i/2)] = hi | lo
	}
}

// Get returns a register value and whether it is mapped.
func (s *Server) Get(addr uint16) (uint16, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	v, ok := s.regs[addr]
	return v, ok
}

// Delete unmaps a register.
func (s *Server) Delete(addr uint16) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.regs, addr)
}

// SetStrict makes reads of unmapped registers fail with Modbus exception 2
// (illegal data address) instead of returning 0.
func (s *Server) SetStrict(strict bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.strict = strict
}

// SetStall makes the server swallow requests without answering (to test
// client timeouts). Requests are still counted.
func (s *Server) SetStall(stall bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.stall = stall
}

// SetHeartbeats makes the Solarman emulator send n unsolicited frames (a
// heartbeat 0x4710 and a data upload 0x4210, alternating) before every
// response, as real loggers do. Ignored for Modbus TCP.
func (s *Server) SetHeartbeats(n int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.heartbeats = n
}

// Requests returns how many Modbus requests were received.
func (s *Server) Requests() int64 { return s.requests.Load() }

// CloseClients drops every client connection (to test reconnects). The
// listener stays open.
func (s *Server) CloseClients() {
	s.mu.Lock()
	defer s.mu.Unlock()
	for c := range s.conns {
		_ = c.Close()
	}
}

// Close stops the server and waits for its goroutines. It is registered
// with t.Cleanup by the test constructors (not by Listen); calling it twice
// is harmless.
func (s *Server) Close() {
	select {
	case <-s.closed:
		return
	default:
		close(s.closed)
	}
	_ = s.ln.Close()
	s.CloseClients()
	s.wg.Wait()
}

func (s *Server) acceptLoop() {
	defer s.wg.Done()
	for {
		conn, err := s.ln.Accept()
		if err != nil {
			return
		}
		s.mu.Lock()
		select {
		case <-s.closed:
			// Close already swept the connection set; do not serve.
			s.mu.Unlock()
			_ = conn.Close()
			continue
		default:
		}
		s.conns[conn] = struct{}{}
		s.mu.Unlock()
		s.wg.Add(1)
		go func() {
			defer s.wg.Done()
			defer func() {
				_ = conn.Close()
				s.mu.Lock()
				delete(s.conns, conn)
				s.mu.Unlock()
			}()
			if s.solarman {
				s.serveSolarman(conn)
			} else {
				s.serveTCP(conn)
			}
		}()
	}
}

// serveTCP answers MBAP-framed requests until the connection breaks.
func (s *Server) serveTCP(conn net.Conn) {
	for {
		var hdr [7]byte
		if _, err := io.ReadFull(conn, hdr[:]); err != nil {
			return
		}
		length := int(binary.BigEndian.Uint16(hdr[4:]))
		if length < 2 || length > 260 {
			return
		}
		pdu := make([]byte, length-1)
		if _, err := io.ReadFull(conn, pdu); err != nil {
			return
		}
		s.received(pdu)
		if s.stalled() {
			continue
		}
		resp := s.handlePDU(pdu)
		out := make([]byte, 7, 7+len(resp))
		copy(out[0:], hdr[0:4]) // transaction id + protocol id echoed
		binary.BigEndian.PutUint16(out[4:], uint16(1+len(resp)))
		out[6] = hdr[6]
		out = append(out, resp...)
		if _, err := conn.Write(out); err != nil {
			return
		}
	}
}

// serveSolarman answers V5-framed requests until the connection breaks.
func (s *Server) serveSolarman(conn net.Conn) {
	for {
		raw, err := protocol.ReadSolarmanFrame(conn)
		if err != nil {
			return
		}
		f, err := protocol.ParseSolarmanFrame(raw)
		if err != nil {
			return
		}
		// Real loggers silently ignore frames that are not addressed to them.
		if f.Control != protocol.SolarmanControlRequest || f.Serial != s.serial {
			continue
		}
		rtu, err := protocol.SolarmanRequestRTU(f.Payload)
		if err != nil {
			continue
		}
		unit, pdu, err := protocol.ParseRTU(rtu)
		if err != nil {
			continue
		}
		s.received(pdu)
		if s.stalled() {
			continue
		}
		for i := 0; i < s.heartbeatCount(); i++ {
			var noise []byte
			if i%2 == 0 {
				// Heartbeat: one status byte.
				noise = protocol.BuildSolarmanFrame(protocol.SolarmanControlHeartbeat, uint16(s.respSeq.Add(1)<<8), s.serial, []byte{0x00})
			} else {
				// Data upload: an arbitrary blob, exercises variable-length skipping.
				blob := make([]byte, 40)
				blob[0] = 0x01
				noise = protocol.BuildSolarmanFrame(protocol.SolarmanControlData, uint16(s.respSeq.Add(1)<<8), s.serial, blob)
			}
			if _, err := conn.Write(noise); err != nil {
				return
			}
		}
		resp := protocol.BuildRTU(unit, s.handlePDU(pdu))
		// Sequence: low byte echoes the client counter, high byte is ours.
		seq := uint16(f.Seq&0xFF) | uint16(s.respSeq.Add(1)&0xFF)<<8
		out := protocol.BuildSolarmanFrame(protocol.SolarmanControlResponse, seq, s.serial, protocol.BuildSolarmanResponsePayload(0x01, resp))
		if _, err := conn.Write(out); err != nil {
			return
		}
	}
}

func (s *Server) stalled() bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.stall
}

func (s *Server) heartbeatCount() int {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.heartbeats
}

// handlePDU executes one request PDU against the register map and returns
// the response PDU (possibly an exception).
func (s *Server) handlePDU(pdu []byte) []byte {
	if len(pdu) == 0 {
		return nil
	}
	fc := pdu[0]
	exception := func(code byte) []byte { return []byte{fc | 0x80, code} }
	switch fc {
	case protocol.FCReadHolding, protocol.FCReadInput:
	default:
		return exception(1)
	}
	if len(pdu) < 5 {
		return exception(3)
	}
	addr := binary.BigEndian.Uint16(pdu[1:])
	count := binary.BigEndian.Uint16(pdu[3:])
	if count == 0 || count > protocol.MaxReadRegisters {
		return exception(3)
	}
	if int(addr)+int(count) > 0x10000 {
		return exception(2)
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	resp := make([]byte, 2, 2+2*int(count))
	resp[0] = fc
	resp[1] = byte(2 * count)
	for i := uint16(0); i < count; i++ {
		v, ok := s.regs[addr+i]
		if !ok && s.strict {
			return exception(2)
		}
		resp = append(resp, byte(v>>8), byte(v))
	}
	return resp
}
