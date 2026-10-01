// Package protocol implements the transport layer used to talk to inverters:
// Modbus PDU encoding, the Modbus CRC16, plain Modbus TCP (MBAP framing) and
// Modbus RTU tunnelled through the Solarman V5 data-logger framing.
//
// The package knows nothing about any particular inverter: register maps and
// value decoding live in package deye. Everything here works with raw
// 16-bit registers and byte slices.
//
// Concurrency: both transports serialise calls with a mutex, so a single
// transport can be shared by several goroutines. Connections are dialled
// lazily on the first call and re-dialled after any I/O error.
package protocol

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
)

// Modbus function codes supported by the transports.
const (
	// FCReadHolding reads holding registers (4xxxx).
	FCReadHolding byte = 0x03
	// FCReadInput reads input registers (3xxxx).
	FCReadInput byte = 0x04
)

// MaxReadRegisters is the largest register count a single Modbus read may
// request (protocol limit: 125 registers = 250 data bytes).
const MaxReadRegisters = 125

// Sentinel errors returned by the framing helpers and transports.
var (
	// ErrBadFrame marks a malformed or unexpected frame.
	ErrBadFrame = errors.New("protocol: malformed frame")
	// ErrCRC marks a Modbus RTU frame whose CRC16 does not match.
	ErrCRC = errors.New("protocol: crc mismatch")
	// ErrTransactionMismatch marks a Modbus TCP response whose transaction id
	// does not match the request.
	ErrTransactionMismatch = errors.New("protocol: transaction id mismatch")
)

// ExceptionError is a Modbus exception response (function code | 0x80
// followed by the exception code). It means the device answered but
// rejected the request; the connection itself is fine.
type ExceptionError struct {
	// Function is the original function code (without the 0x80 flag).
	Function byte
	// Code is the Modbus exception code (1 = illegal function, 2 = illegal
	// data address, 3 = illegal data value, 4 = slave device failure, ...).
	Code byte
}

// Error implements error.
func (e *ExceptionError) Error() string {
	return fmt.Sprintf("protocol: modbus exception 0x%02X (%s) for function 0x%02X", e.Code, exceptionName(e.Code), e.Function)
}

// exceptionName returns the standard name of a Modbus exception code.
func exceptionName(code byte) string {
	switch code {
	case 1:
		return "illegal function"
	case 2:
		return "illegal data address"
	case 3:
		return "illegal data value"
	case 4:
		return "slave device failure"
	case 5:
		return "acknowledge"
	case 6:
		return "slave device busy"
	case 8:
		return "memory parity error"
	case 0x0A:
		return "gateway path unavailable"
	case 0x0B:
		return "gateway target device failed to respond"
	default:
		return "unknown"
	}
}

// Transport reads registers from a Modbus device over some framing.
// Implementations are safe for concurrent use.
type Transport interface {
	// ReadRegisters performs one read of count registers starting at addr
	// using function code fc (FCReadHolding or FCReadInput) on unitID.
	// Modbus exception responses are returned as *ExceptionError; any other
	// error means the request did not complete (I/O, timeout, bad frame).
	ReadRegisters(ctx context.Context, unitID uint8, fc byte, addr, count uint16) ([]uint16, error)
	// Close releases the underlying connection. The transport may still be
	// used afterwards; the next call re-dials.
	Close() error
}

// CRC16 computes the Modbus CRC16 (polynomial 0xA001 reflected, initial
// value 0xFFFF) of data. On the wire the result is sent low byte first, see
// AppendCRC.
func CRC16(data []byte) uint16 {
	crc := uint16(0xFFFF)
	for _, b := range data {
		crc ^= uint16(b)
		for i := 0; i < 8; i++ {
			if crc&1 != 0 {
				crc = (crc >> 1) ^ 0xA001
			} else {
				crc >>= 1
			}
		}
	}
	return crc
}

// AppendCRC appends the CRC16 of frame to frame (little-endian, as Modbus
// RTU transmits it) and returns the extended slice.
func AppendCRC(frame []byte) []byte {
	crc := CRC16(frame)
	return append(frame, byte(crc), byte(crc>>8))
}

// CheckCRC reports whether the last two bytes of frame are the correct
// little-endian CRC16 of the preceding bytes.
func CheckCRC(frame []byte) bool {
	if len(frame) < 3 {
		return false
	}
	want := binary.LittleEndian.Uint16(frame[len(frame)-2:])
	return CRC16(frame[:len(frame)-2]) == want
}

// BuildReadRequest encodes a read-registers PDU: function code, big-endian
// start address and big-endian register count (no unit id, no CRC).
func BuildReadRequest(fc byte, addr, count uint16) []byte {
	return []byte{fc, byte(addr >> 8), byte(addr), byte(count >> 8), byte(count)}
}

// ParseReadResponse decodes the response PDU (function code, byte count,
// big-endian register values) to a read request made with function code fc
// for expected registers. It returns *ExceptionError when the PDU is a
// Modbus exception response to fc, and ErrBadFrame when the function code
// does not belong to the request or the byte count does not match the
// expected number of registers.
func ParseReadResponse(pdu []byte, fc byte, expected uint16) ([]uint16, error) {
	if len(pdu) < 2 {
		return nil, fmt.Errorf("%w: response pdu too short (%d bytes)", ErrBadFrame, len(pdu))
	}
	// A normal response carries fc and an exception fc|0x80; anything else
	// is a foreign or desynchronised frame whose bytes must not be decoded
	// as registers, however plausible its byte count looks.
	if pdu[0]&^0x80 != fc {
		return nil, fmt.Errorf("%w: function 0x%02X, want 0x%02X", ErrBadFrame, pdu[0], fc)
	}
	if pdu[0]&0x80 != 0 {
		return nil, &ExceptionError{Function: pdu[0] &^ 0x80, Code: pdu[1]}
	}
	byteCount := int(pdu[1])
	if byteCount != int(expected)*2 {
		return nil, fmt.Errorf("%w: byte count %d, expected %d", ErrBadFrame, byteCount, int(expected)*2)
	}
	if len(pdu) < 2+byteCount {
		return nil, fmt.Errorf("%w: pdu has %d data bytes, header announces %d", ErrBadFrame, len(pdu)-2, byteCount)
	}
	regs := make([]uint16, expected)
	for i := range regs {
		regs[i] = binary.BigEndian.Uint16(pdu[2+2*i:])
	}
	return regs, nil
}

// BuildRTU wraps a PDU into a Modbus RTU frame: unit id + PDU + CRC16 (LE).
func BuildRTU(unitID uint8, pdu []byte) []byte {
	frame := make([]byte, 0, len(pdu)+3)
	frame = append(frame, unitID)
	frame = append(frame, pdu...)
	return AppendCRC(frame)
}

// ParseRTU validates the CRC of a Modbus RTU frame and splits it into unit
// id and PDU. The returned PDU aliases frame.
func ParseRTU(frame []byte) (unitID uint8, pdu []byte, err error) {
	if len(frame) < 4 {
		return 0, nil, fmt.Errorf("%w: rtu frame too short (%d bytes)", ErrBadFrame, len(frame))
	}
	if !CheckCRC(frame) {
		return 0, nil, ErrCRC
	}
	return frame[0], frame[1 : len(frame)-2], nil
}

// RTUResponseLength returns the length of the Modbus RTU frame that starts
// at the beginning of buf, derived from the PDU header (exception responses
// are 5 bytes; read responses are 3 + byte count + 2). It returns 0 when
// buf is too short to tell. Loggers sometimes pad frames, so callers use it
// to cut the real frame before checking the CRC.
func RTUResponseLength(buf []byte) int {
	if len(buf) < 3 {
		return 0
	}
	if buf[1]&0x80 != 0 {
		return 5
	}
	return 3 + int(buf[2]) + 2
}
