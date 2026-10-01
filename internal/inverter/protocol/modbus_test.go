package protocol_test

import (
	"bytes"
	"errors"
	"testing"

	"github.com/Octanium91/home-bot-go/internal/inverter/protocol"
)

func TestCRC16Vectors(t *testing.T) {
	tests := []struct {
		name  string
		frame []byte
		crc   uint16
		wire  []byte
	}{
		{"read 10 holding from unit 1", []byte{0x01, 0x03, 0x00, 0x00, 0x00, 0x0A}, 0xCDC5, []byte{0xC5, 0xCD}},
		{"read 1 holding from unit 1", []byte{0x01, 0x03, 0x00, 0x00, 0x00, 0x01}, 0x0A84, []byte{0x84, 0x0A}},
		{"read input unit 17", []byte{0x11, 0x04, 0x00, 0x08, 0x00, 0x01}, 0x98B2, []byte{0xB2, 0x98}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := protocol.CRC16(tc.frame); got != tc.crc {
				t.Fatalf("CRC16 = 0x%04X, want 0x%04X", got, tc.crc)
			}
			full := protocol.AppendCRC(append([]byte(nil), tc.frame...))
			if !bytes.Equal(full[len(tc.frame):], tc.wire) {
				t.Fatalf("wire bytes = % X, want % X", full[len(tc.frame):], tc.wire)
			}
			if !protocol.CheckCRC(full) {
				t.Fatal("CheckCRC rejected a valid frame")
			}
			full[0] ^= 0xFF
			if protocol.CheckCRC(full) {
				t.Fatal("CheckCRC accepted a corrupted frame")
			}
		})
	}
}

func TestCRC16Empty(t *testing.T) {
	if got := protocol.CRC16(nil); got != 0xFFFF {
		t.Fatalf("CRC16(nil) = 0x%04X, want 0xFFFF (initial value)", got)
	}
	if protocol.CheckCRC([]byte{0xFF, 0xFF}) {
		t.Fatal("CheckCRC must reject frames without data")
	}
}

func TestBuildReadRequest(t *testing.T) {
	got := protocol.BuildReadRequest(protocol.FCReadHolding, 0x0102, 0x0304)
	want := []byte{0x03, 0x01, 0x02, 0x03, 0x04}
	if !bytes.Equal(got, want) {
		t.Fatalf("pdu = % X, want % X", got, want)
	}
}

func TestParseReadResponse(t *testing.T) {
	tests := []struct {
		name     string
		pdu      []byte
		fc       byte
		expected uint16
		want     []uint16
		wantErr  error
		wantExc  *protocol.ExceptionError
	}{
		{
			name:     "two registers",
			pdu:      []byte{0x03, 0x04, 0x00, 0x03, 0xFF, 0xFE},
			fc:       protocol.FCReadHolding,
			expected: 2,
			want:     []uint16{3, 0xFFFE},
		},
		{
			name:     "input registers",
			pdu:      []byte{0x04, 0x02, 0x12, 0x34},
			fc:       protocol.FCReadInput,
			expected: 1,
			want:     []uint16{0x1234},
		},
		{
			name:     "exception illegal address",
			pdu:      []byte{0x83, 0x02},
			fc:       protocol.FCReadHolding,
			expected: 2,
			wantExc:  &protocol.ExceptionError{Function: 3, Code: 2},
		},
		{
			name:     "byte count mismatch",
			pdu:      []byte{0x03, 0x02, 0x00, 0x03},
			fc:       protocol.FCReadHolding,
			expected: 2,
			wantErr:  protocol.ErrBadFrame,
		},
		{
			name:     "truncated data",
			pdu:      []byte{0x03, 0x04, 0x00, 0x03},
			fc:       protocol.FCReadHolding,
			expected: 2,
			wantErr:  protocol.ErrBadFrame,
		},
		{
			name:     "too short",
			pdu:      []byte{0x03},
			fc:       protocol.FCReadHolding,
			expected: 1,
			wantErr:  protocol.ErrBadFrame,
		},
		{
			// FC04 data for an FC03 request: right size, wrong function.
			name:     "function code mismatch",
			pdu:      []byte{0x04, 0x04, 0x00, 0x03, 0xFF, 0xFE},
			fc:       protocol.FCReadHolding,
			expected: 2,
			wantErr:  protocol.ErrBadFrame,
		},
		{
			// A write-single-register echo whose second byte happens to be
			// 2*count must not be decoded as a register value.
			name:     "foreign pdu with plausible byte count",
			pdu:      []byte{0x06, 0x02, 0x00, 0xBE, 0xEF},
			fc:       protocol.FCReadHolding,
			expected: 1,
			wantErr:  protocol.ErrBadFrame,
		},
		{
			// An exception for another function is not an exception to
			// this request.
			name:     "exception for another function",
			pdu:      []byte{0x90, 0x02},
			fc:       protocol.FCReadHolding,
			expected: 1,
			wantErr:  protocol.ErrBadFrame,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := protocol.ParseReadResponse(tc.pdu, tc.fc, tc.expected)
			if tc.wantExc != nil {
				var exc *protocol.ExceptionError
				if !errors.As(err, &exc) {
					t.Fatalf("err = %v, want ExceptionError", err)
				}
				if *exc != *tc.wantExc {
					t.Fatalf("exception = %+v, want %+v", exc, tc.wantExc)
				}
				if exc.Error() == "" {
					t.Fatal("empty error string")
				}
				return
			}
			if tc.wantErr != nil {
				if !errors.Is(err, tc.wantErr) {
					t.Fatalf("err = %v, want %v", err, tc.wantErr)
				}
				var exc *protocol.ExceptionError
				if errors.As(err, &exc) {
					t.Fatalf("err = %v, must not be an ExceptionError", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if len(got) != len(tc.want) {
				t.Fatalf("got %v, want %v", got, tc.want)
			}
			for i := range got {
				if got[i] != tc.want[i] {
					t.Fatalf("got %v, want %v", got, tc.want)
				}
			}
		})
	}
}

func TestRTURoundTrip(t *testing.T) {
	frame := protocol.BuildRTU(1, protocol.BuildReadRequest(protocol.FCReadHolding, 0, 10))
	want := []byte{0x01, 0x03, 0x00, 0x00, 0x00, 0x0A, 0xC5, 0xCD}
	if !bytes.Equal(frame, want) {
		t.Fatalf("rtu = % X, want % X", frame, want)
	}
	unit, pdu, err := protocol.ParseRTU(frame)
	if err != nil {
		t.Fatalf("ParseRTU: %v", err)
	}
	if unit != 1 || !bytes.Equal(pdu, want[1:6]) {
		t.Fatalf("unit=%d pdu=% X", unit, pdu)
	}
	frame[3] ^= 1
	if _, _, err := protocol.ParseRTU(frame); !errors.Is(err, protocol.ErrCRC) {
		t.Fatalf("err = %v, want ErrCRC", err)
	}
	if _, _, err := protocol.ParseRTU([]byte{1, 2}); !errors.Is(err, protocol.ErrBadFrame) {
		t.Fatalf("err = %v, want ErrBadFrame", err)
	}
}

func TestRTUResponseLength(t *testing.T) {
	if n := protocol.RTUResponseLength([]byte{1, 3, 4, 0, 0, 0, 0, 0, 0}); n != 9 {
		t.Fatalf("read response length = %d, want 9", n)
	}
	if n := protocol.RTUResponseLength([]byte{1, 0x83, 2, 0, 0}); n != 5 {
		t.Fatalf("exception length = %d, want 5", n)
	}
	if n := protocol.RTUResponseLength([]byte{1}); n != 0 {
		t.Fatalf("short length = %d, want 0", n)
	}
}
