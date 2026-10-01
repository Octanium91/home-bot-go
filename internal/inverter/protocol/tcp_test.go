package protocol_test

import (
	"context"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"testing"
	"time"

	"github.com/Octanium91/home-bot-go/internal/inverter/protocol"
	"github.com/Octanium91/home-bot-go/internal/inverter/protocol/modbustest"
)

func TestModbusTCPRoundTrip(t *testing.T) {
	srv := modbustest.Start(t, map[uint16]uint16{0: 3, 1: 1, 184: 87, 190: 0xFF38})
	tr := protocol.NewModbusTCP(srv.Addr(), 2*time.Second)
	defer tr.Close()

	ctx := context.Background()
	regs, err := tr.ReadRegisters(ctx, 1, protocol.FCReadHolding, 0, 2)
	if err != nil {
		t.Fatalf("ReadRegisters: %v", err)
	}
	if len(regs) != 2 || regs[0] != 3 || regs[1] != 1 {
		t.Fatalf("regs = %v", regs)
	}

	// Second call reuses the connection and gets a fresh transaction id.
	regs, err = tr.ReadRegisters(ctx, 1, protocol.FCReadInput, 184, 7)
	if err != nil {
		t.Fatalf("ReadRegisters #2: %v", err)
	}
	if regs[0] != 87 || regs[6] != 0xFF38 {
		t.Fatalf("regs = %v", regs)
	}

	// Runtime register update is visible to the next read.
	srv.Set(184, 42)
	regs, err = tr.ReadRegisters(ctx, 1, protocol.FCReadHolding, 184, 1)
	if err != nil {
		t.Fatalf("ReadRegisters #3: %v", err)
	}
	if regs[0] != 42 {
		t.Fatalf("regs = %v, want [42]", regs)
	}
	if got := srv.Requests(); got != 3 {
		t.Fatalf("server saw %d requests, want 3", got)
	}
}

func TestModbusTCPException(t *testing.T) {
	srv := modbustest.Start(t, map[uint16]uint16{0: 3})
	srv.SetStrict(true)
	tr := protocol.NewModbusTCP(srv.Addr(), 2*time.Second)
	defer tr.Close()

	_, err := tr.ReadRegisters(context.Background(), 1, protocol.FCReadHolding, 500, 2)
	var exc *protocol.ExceptionError
	if !errors.As(err, &exc) {
		t.Fatalf("err = %v, want ExceptionError", err)
	}
	if exc.Code != 2 || exc.Function != protocol.FCReadHolding {
		t.Fatalf("exception = %+v", exc)
	}
	// An exception must not drop the connection.
	if _, err := tr.ReadRegisters(context.Background(), 1, protocol.FCReadHolding, 0, 1); err != nil {
		t.Fatalf("read after exception: %v", err)
	}
}

func TestModbusTCPReconnect(t *testing.T) {
	srv := modbustest.Start(t, map[uint16]uint16{0: 5})
	tr := protocol.NewModbusTCP(srv.Addr(), 2*time.Second)
	defer tr.Close()

	if _, err := tr.ReadRegisters(context.Background(), 1, protocol.FCReadHolding, 0, 1); err != nil {
		t.Fatalf("first read: %v", err)
	}
	srv.CloseClients()
	// Give the kernel a moment to deliver the FIN so the next read fails
	// instead of racing; the transport must recover either way.
	time.Sleep(50 * time.Millisecond)

	var lastErr error
	for i := 0; i < 3; i++ {
		regs, err := tr.ReadRegisters(context.Background(), 1, protocol.FCReadHolding, 0, 1)
		if err == nil {
			if regs[0] != 5 {
				t.Fatalf("regs = %v", regs)
			}
			return
		}
		lastErr = err
	}
	t.Fatalf("transport did not reconnect: %v", lastErr)
}

func TestModbusTCPTimeout(t *testing.T) {
	srv := modbustest.Start(t, map[uint16]uint16{0: 5})
	srv.SetStall(true)
	tr := protocol.NewModbusTCP(srv.Addr(), 5*time.Second)
	defer tr.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, err := tr.ReadRegisters(ctx, 1, protocol.FCReadHolding, 0, 1)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err = %v, want context.DeadlineExceeded", err)
	}
	if el := time.Since(start); el > 2*time.Second {
		t.Fatalf("timeout took %s", el)
	}

	// Transport timeout (shorter than the context) also applies.
	tr2 := protocol.NewModbusTCP(srv.Addr(), 100*time.Millisecond)
	defer tr2.Close()
	_, err = tr2.ReadRegisters(context.Background(), 1, protocol.FCReadHolding, 0, 1)
	var nerr net.Error
	if !errors.As(err, &nerr) || !nerr.Timeout() {
		t.Fatalf("err = %v, want a timeout net.Error", err)
	}

	// After the stall is lifted the transport reconnects and works again.
	srv.SetStall(false)
	if _, err := tr.ReadRegisters(context.Background(), 1, protocol.FCReadHolding, 0, 1); err != nil {
		t.Fatalf("read after timeout: %v", err)
	}
}

func TestModbusTCPCancel(t *testing.T) {
	srv := modbustest.Start(t, map[uint16]uint16{0: 5})
	srv.SetStall(true)
	tr := protocol.NewModbusTCP(srv.Addr(), 5*time.Second)
	defer tr.Close()

	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(50 * time.Millisecond)
		cancel()
	}()
	start := time.Now()
	_, err := tr.ReadRegisters(ctx, 1, protocol.FCReadHolding, 0, 1)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
	if el := time.Since(start); el > 2*time.Second {
		t.Fatalf("cancel took %s", el)
	}
}

func TestModbusTCPDialFailure(t *testing.T) {
	// Reserve a port and close it so nothing listens there.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()

	tr := protocol.NewModbusTCP(addr, 500*time.Millisecond)
	if _, err := tr.ReadRegisters(context.Background(), 1, protocol.FCReadHolding, 0, 1); err == nil {
		t.Fatal("expected a dial error")
	}
	if err := tr.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
}

func TestModbusTCPBadCount(t *testing.T) {
	tr := protocol.NewModbusTCP("127.0.0.1:1", time.Second)
	for _, n := range []uint16{0, 126} {
		if _, err := tr.ReadRegisters(context.Background(), 1, protocol.FCReadHolding, 0, n); !errors.Is(err, protocol.ErrBadFrame) {
			t.Fatalf("count %d: err = %v, want ErrBadFrame", n, err)
		}
	}
}

func TestModbusTCPConcurrent(t *testing.T) {
	srv := modbustest.Start(t, map[uint16]uint16{7: 77})
	tr := protocol.NewModbusTCP(srv.Addr(), 2*time.Second)
	defer tr.Close()

	const n = 8
	errc := make(chan error, n)
	for i := 0; i < n; i++ {
		go func() {
			regs, err := tr.ReadRegisters(context.Background(), 1, protocol.FCReadHolding, 7, 1)
			if err == nil && regs[0] != 77 {
				err = errors.New("wrong value")
			}
			errc <- err
		}()
	}
	for i := 0; i < n; i++ {
		if err := <-errc; err != nil {
			t.Fatalf("concurrent read: %v", err)
		}
	}
}

// startRawModbusTCP starts a loopback server that answers every MBAP
// request with respPDU under the request's transaction and unit id. Unlike
// modbustest it does not look at the request, so it can emulate a device
// that answers with the wrong function code.
func startRawModbusTCP(t *testing.T, respPDU []byte) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer conn.Close()
				for {
					var hdr [7]byte
					if _, err := io.ReadFull(conn, hdr[:]); err != nil {
						return
					}
					length := int(binary.BigEndian.Uint16(hdr[4:]))
					if length < 1 || length > 260 {
						return
					}
					if _, err := io.ReadFull(conn, make([]byte, length-1)); err != nil {
						return
					}
					out := make([]byte, 7, 7+len(respPDU))
					copy(out, hdr[:4]) // transaction id + protocol id echoed
					binary.BigEndian.PutUint16(out[4:], uint16(1+len(respPDU)))
					out[6] = hdr[6]
					out = append(out, respPDU...)
					if _, err := conn.Write(out); err != nil {
						return
					}
				}
			}()
		}
	}()
	return ln.Addr().String()
}

func TestModbusTCPFunctionCodeMismatch(t *testing.T) {
	// A device answering an FC03 request with an FC04 PDU of the right size
	// must be rejected instead of having its data accepted as registers.
	tr := protocol.NewModbusTCP(startRawModbusTCP(t, []byte{protocol.FCReadInput, 0x04, 0xAB, 0xCD, 0xAB, 0xCD}), 2*time.Second)
	defer tr.Close()
	regs, err := tr.ReadRegisters(context.Background(), 1, protocol.FCReadHolding, 0, 2)
	if !errors.Is(err, protocol.ErrBadFrame) {
		t.Fatalf("regs = %v, err = %v, want ErrBadFrame", regs, err)
	}

	// An exception for another function code is a bad frame, not an
	// exception to this request.
	tr2 := protocol.NewModbusTCP(startRawModbusTCP(t, []byte{0x10 | 0x80, 0x02}), 2*time.Second)
	defer tr2.Close()
	_, err = tr2.ReadRegisters(context.Background(), 1, protocol.FCReadHolding, 0, 2)
	var exc *protocol.ExceptionError
	if !errors.Is(err, protocol.ErrBadFrame) || errors.As(err, &exc) {
		t.Fatalf("err = %v, want ErrBadFrame and no ExceptionError", err)
	}
}
