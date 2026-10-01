package protocol_test

import (
	"bytes"
	"context"
	"errors"
	"net"
	"testing"
	"time"

	"github.com/Octanium91/home-bot-go/internal/inverter/protocol"
	"github.com/Octanium91/home-bot-go/internal/inverter/protocol/modbustest"
)

// TestSolarmanFrameVector checks the request frame for "read 1 holding
// register at 0 from unit 1" against a hand-computed byte layout.
func TestSolarmanFrameVector(t *testing.T) {
	rtu := protocol.BuildRTU(1, protocol.BuildReadRequest(protocol.FCReadHolding, 0, 1))
	// 01 03 00 00 00 01 84 0A
	payload := protocol.BuildSolarmanRequestPayload(rtu)
	frame := protocol.BuildSolarmanFrame(protocol.SolarmanControlRequest, 0x0001, 1234567890, payload)

	want := []byte{
		0xA5,       // start
		0x17, 0x00, // payload length = 15 + 8 = 23
		0x10, 0x45, // control 0x4510
		0x01, 0x00, // sequence
		0xD2, 0x02, 0x96, 0x49, // serial 1234567890 LE
		0x02,       // frame type
		0x00, 0x00, // sensor type
		0x00, 0x00, 0x00, 0x00, // total working time
		0x00, 0x00, 0x00, 0x00, // power on time
		0x00, 0x00, 0x00, 0x00, // offset time
		0x01, 0x03, 0x00, 0x00, 0x00, 0x01, 0x84, 0x0A, // RTU
		0x00, // checksum placeholder
		0x15, // end
	}
	// checksum = sum of bytes 1..len-3
	var sum byte
	for _, b := range want[1 : len(want)-2] {
		sum += b
	}
	want[len(want)-2] = sum
	if !bytes.Equal(frame, want) {
		t.Fatalf("frame:\n got % X\nwant % X", frame, want)
	}
	if got := protocol.SolarmanChecksum(frame); got != sum {
		t.Fatalf("checksum = 0x%02X, want 0x%02X", got, sum)
	}

	f, err := protocol.ParseSolarmanFrame(frame)
	if err != nil {
		t.Fatalf("ParseSolarmanFrame: %v", err)
	}
	if f.Control != protocol.SolarmanControlRequest || f.Seq != 1 || f.Serial != 1234567890 {
		t.Fatalf("parsed header = %+v", f)
	}
	gotRTU, err := protocol.SolarmanRequestRTU(f.Payload)
	if err != nil {
		t.Fatalf("SolarmanRequestRTU: %v", err)
	}
	if !bytes.Equal(gotRTU, rtu) {
		t.Fatalf("rtu = % X, want % X", gotRTU, rtu)
	}
}

func TestSolarmanChecksumVectors(t *testing.T) {
	// Known-good heartbeat-style frames captured from the framing definition.
	tests := []struct {
		name  string
		frame []byte
	}{
		{"heartbeat", []byte{0xA5, 0x01, 0x00, 0x10, 0x47, 0x00, 0x01, 0x78, 0x56, 0x34, 0x12, 0x00, 0x00, 0x15}},
		{"minimal", []byte{0xA5, 0x00, 0x00, 0x10, 0x15, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x15}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			sum := protocol.SolarmanChecksum(tc.frame)
			tc.frame[len(tc.frame)-2] = sum
			if _, err := protocol.ParseSolarmanFrame(tc.frame); err != nil {
				t.Fatalf("parse: %v", err)
			}
			// Corrupt one payload/header byte -> checksum fails.
			bad := append([]byte(nil), tc.frame...)
			bad[3] ^= 0x01
			if _, err := protocol.ParseSolarmanFrame(bad); !errors.Is(err, protocol.ErrBadFrame) {
				t.Fatalf("corrupted frame err = %v, want ErrBadFrame", err)
			}
		})
	}
	// The heartbeat vector: bytes 1..11 sum to 0x01+0x10+0x47+0x01+0x78+0x56+0x34+0x12 = 0x16D -> 0x6D.
	hb := tests[0].frame
	if got := protocol.SolarmanChecksum(hb); got != 0x6D {
		t.Fatalf("heartbeat checksum = 0x%02X, want 0x6D", got)
	}
}

func TestParseSolarmanFrameErrors(t *testing.T) {
	good := protocol.BuildSolarmanFrame(protocol.SolarmanControlResponse, 1, 42, []byte{1, 2, 3})
	tests := []struct {
		name   string
		mutate func([]byte) []byte
	}{
		{"short", func(b []byte) []byte { return b[:5] }},
		{"bad start", func(b []byte) []byte { b[0] = 0xA6; return b }},
		{"bad end", func(b []byte) []byte { b[len(b)-1] = 0x16; return b }},
		{"bad length", func(b []byte) []byte { b[1] = 9; return b }},
		{"bad checksum", func(b []byte) []byte { b[len(b)-2]++; return b }},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			b := tc.mutate(append([]byte(nil), good...))
			if _, err := protocol.ParseSolarmanFrame(b); !errors.Is(err, protocol.ErrBadFrame) {
				t.Fatalf("err = %v, want ErrBadFrame", err)
			}
		})
	}
}

func TestReadSolarmanFrame(t *testing.T) {
	a := protocol.BuildSolarmanFrame(protocol.SolarmanControlHeartbeat, 1, 7, []byte{0})
	b := protocol.BuildSolarmanFrame(protocol.SolarmanControlResponse, 2, 7, bytes.Repeat([]byte{9}, 30))
	r := bytes.NewReader(append(append([]byte(nil), a...), b...))
	got, err := protocol.ReadSolarmanFrame(r)
	if err != nil || !bytes.Equal(got, a) {
		t.Fatalf("first frame: %v % X", err, got)
	}
	got, err = protocol.ReadSolarmanFrame(r)
	if err != nil || !bytes.Equal(got, b) {
		t.Fatalf("second frame: %v % X", err, got)
	}
	if _, err := protocol.ReadSolarmanFrame(r); err == nil {
		t.Fatal("expected EOF error")
	}
	if _, err := protocol.ReadSolarmanFrame(bytes.NewReader([]byte{0x00, 1, 2, 3, 4, 5, 6, 7, 8, 9, 10})); !errors.Is(err, protocol.ErrBadFrame) {
		t.Fatalf("bad start err = %v", err)
	}
}

func TestSolarmanResponseRTUTrimsPadding(t *testing.T) {
	rtu := protocol.BuildRTU(1, []byte{0x03, 0x02, 0x00, 0x2A})
	payload := protocol.BuildSolarmanResponsePayload(1, append(append([]byte(nil), rtu...), 0xAA, 0xBB))
	got, err := protocol.SolarmanResponseRTU(payload)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, rtu) {
		t.Fatalf("rtu = % X, want % X", got, rtu)
	}
	if _, err := protocol.SolarmanResponseRTU([]byte{2, 1}); !errors.Is(err, protocol.ErrBadFrame) {
		t.Fatalf("short payload err = %v", err)
	}
}

func TestSolarmanV5RoundTrip(t *testing.T) {
	const serial = 2712345678
	srv := modbustest.StartSolarman(t, serial, map[uint16]uint16{0: 3, 3: 0x3132, 184: 55, 190: 0xFE0C})
	tr := protocol.NewSolarmanV5(srv.Addr(), serial, 2*time.Second)
	defer tr.Close()
	if tr.LoggerSerial() != serial {
		t.Fatalf("LoggerSerial = %d", tr.LoggerSerial())
	}

	ctx := context.Background()
	regs, err := tr.ReadRegisters(ctx, 1, protocol.FCReadHolding, 0, 4)
	if err != nil {
		t.Fatalf("ReadRegisters: %v", err)
	}
	if regs[0] != 3 || regs[3] != 0x3132 {
		t.Fatalf("regs = %v", regs)
	}
	regs, err = tr.ReadRegisters(ctx, 1, protocol.FCReadHolding, 184, 7)
	if err != nil {
		t.Fatalf("ReadRegisters #2: %v", err)
	}
	if regs[0] != 55 || regs[6] != 0xFE0C {
		t.Fatalf("regs = %v", regs)
	}

	// Exceptions travel through the RTU frame unchanged.
	srv.SetStrict(true)
	_, err = tr.ReadRegisters(ctx, 1, protocol.FCReadHolding, 900, 1)
	var exc *protocol.ExceptionError
	if !errors.As(err, &exc) || exc.Code != 2 {
		t.Fatalf("err = %v, want illegal data address exception", err)
	}
}

func TestSolarmanV5SkipsHeartbeats(t *testing.T) {
	const serial = 1700000001
	srv := modbustest.StartSolarman(t, serial, map[uint16]uint16{10: 1010})
	srv.SetHeartbeats(3) // heartbeat, data upload, heartbeat before every answer
	tr := protocol.NewSolarmanV5(srv.Addr(), serial, 2*time.Second)
	defer tr.Close()

	for i := 0; i < 3; i++ {
		regs, err := tr.ReadRegisters(context.Background(), 1, protocol.FCReadHolding, 10, 1)
		if err != nil {
			t.Fatalf("read %d: %v", i, err)
		}
		if regs[0] != 1010 {
			t.Fatalf("regs = %v", regs)
		}
	}
}

func TestSolarmanV5WrongSerialTimesOut(t *testing.T) {
	srv := modbustest.StartSolarman(t, 111, map[uint16]uint16{0: 1})
	// The emulator ignores frames for another serial, like a real logger.
	tr := protocol.NewSolarmanV5(srv.Addr(), 222, 200*time.Millisecond)
	defer tr.Close()
	_, err := tr.ReadRegisters(context.Background(), 1, protocol.FCReadHolding, 0, 1)
	if err == nil {
		t.Fatal("expected a timeout")
	}
}

func TestSolarmanV5ContextTimeout(t *testing.T) {
	srv := modbustest.StartSolarman(t, 5, map[uint16]uint16{0: 1})
	srv.SetStall(true)
	tr := protocol.NewSolarmanV5(srv.Addr(), 5, 5*time.Second)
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

	// Recovers once the logger answers again (new connection).
	srv.SetStall(false)
	if _, err := tr.ReadRegisters(context.Background(), 1, protocol.FCReadHolding, 0, 1); err != nil {
		t.Fatalf("read after timeout: %v", err)
	}
}

func TestSolarmanV5Reconnect(t *testing.T) {
	srv := modbustest.StartSolarman(t, 9, map[uint16]uint16{0: 6})
	tr := protocol.NewSolarmanV5(srv.Addr(), 9, 2*time.Second)
	defer tr.Close()

	if _, err := tr.ReadRegisters(context.Background(), 1, protocol.FCReadHolding, 0, 1); err != nil {
		t.Fatalf("first read: %v", err)
	}
	srv.CloseClients()
	time.Sleep(50 * time.Millisecond)
	var lastErr error
	for i := 0; i < 3; i++ {
		regs, err := tr.ReadRegisters(context.Background(), 1, protocol.FCReadHolding, 0, 1)
		if err == nil {
			if regs[0] != 6 {
				t.Fatalf("regs = %v", regs)
			}
			return
		}
		lastErr = err
	}
	t.Fatalf("transport did not reconnect: %v", lastErr)
}

// startRawSolarman starts a loopback V5 logger that answers every request
// for serial with respPDU wrapped in a correctly framed RTU response (unit
// id and sequence echoed). Unlike modbustest it ignores the request PDU, so
// it can emulate a device that answers with the wrong function code.
func startRawSolarman(t *testing.T, serial uint32, respPDU []byte) string {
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
					raw, err := protocol.ReadSolarmanFrame(conn)
					if err != nil {
						return
					}
					f, err := protocol.ParseSolarmanFrame(raw)
					if err != nil {
						return
					}
					rtu, err := protocol.SolarmanRequestRTU(f.Payload)
					if err != nil {
						return
					}
					unit, _, err := protocol.ParseRTU(rtu)
					if err != nil {
						return
					}
					resp := protocol.BuildRTU(unit, respPDU)
					out := protocol.BuildSolarmanFrame(protocol.SolarmanControlResponse, f.Seq&0xFF, serial, protocol.BuildSolarmanResponsePayload(0x01, resp))
					if _, err := conn.Write(out); err != nil {
						return
					}
				}
			}()
		}
	}()
	return ln.Addr().String()
}

func TestSolarmanV5FunctionCodeMismatch(t *testing.T) {
	const serial = 1234
	// FC04 data in reply to an FC03 request: right size, wrong function.
	tr := protocol.NewSolarmanV5(startRawSolarman(t, serial, []byte{protocol.FCReadInput, 0x02, 0x12, 0x34}), serial, 2*time.Second)
	defer tr.Close()
	regs, err := tr.ReadRegisters(context.Background(), 1, protocol.FCReadHolding, 0, 1)
	if !errors.Is(err, protocol.ErrBadFrame) {
		t.Fatalf("regs = %v, err = %v, want ErrBadFrame", regs, err)
	}
	var exc *protocol.ExceptionError
	if errors.As(err, &exc) {
		t.Fatalf("err = %v, must not be an ExceptionError", err)
	}
}
