package discovery

import (
	"bytes"
	"io"
	"log/slog"
	"net"
	"sync"
	"testing"
	"time"
)

// newTestScanner builds a scanner with hermetic settings: the UDP discovery
// is aimed at a closed loopback port with a short wait and no limited
// broadcast, so tests never leave the machine or wait the full 2 s, and the
// identification timeout is short.
func newTestScanner(t *testing.T, cfg Config) *Scanner {
	t.Helper()
	if cfg.Logger == nil {
		cfg.Logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	s := New(cfg)
	s.udp = udpOptions{
		port:   closedUDPPort(t),
		wait:   50 * time.Millisecond,
		listen: "127.0.0.1:0",
		global: false,
	}
	s.identifyTimeout = time.Second
	return s
}

// bufferLogger returns a logger writing text records into buf.
func bufferLogger(buf *bytes.Buffer) *slog.Logger {
	return slog.New(slog.NewTextHandler(buf, &slog.HandlerOptions{Level: slog.LevelDebug}))
}

// closedTCPPort returns a loopback TCP port that nothing listens on.
func closedTCPPort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	_ = ln.Close()
	return port
}

// closedUDPPort returns a loopback UDP port that nothing listens on.
func closedUDPPort(t *testing.T) int {
	t.Helper()
	pc, err := net.ListenPacket("udp4", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen udp: %v", err)
	}
	port := pc.LocalAddr().(*net.UDPAddr).Port
	_ = pc.Close()
	return port
}

// udpResponder emulates the discovery service of Solarman loggers: every
// datagram equal to SolarmanDiscoveryRequest is answered with each reply.
type udpResponder struct {
	pc       net.PacketConn
	mu       sync.Mutex
	requests int
}

// startUDPResponder starts a responder on 127.0.0.1 and returns it.
func startUDPResponder(t *testing.T, replies ...string) *udpResponder {
	t.Helper()
	pc, err := net.ListenPacket("udp4", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen udp: %v", err)
	}
	r := &udpResponder{pc: pc}
	go func() {
		buf := make([]byte, 256)
		for {
			n, addr, err := pc.ReadFrom(buf)
			if err != nil {
				return
			}
			if string(buf[:n]) != SolarmanDiscoveryRequest {
				continue
			}
			r.mu.Lock()
			r.requests++
			r.mu.Unlock()
			for _, reply := range replies {
				_, _ = pc.WriteTo([]byte(reply), addr)
			}
		}
	}()
	t.Cleanup(func() { _ = pc.Close() })
	return r
}

// Port returns the responder's UDP port.
func (r *udpResponder) Port() int { return r.pc.LocalAddr().(*net.UDPAddr).Port }

// Requests returns how many valid discovery requests were received.
func (r *udpResponder) Requests() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.requests
}
