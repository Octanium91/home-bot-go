package protocol

import (
	"context"
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"time"
)

// mbapLen is the size of the Modbus TCP (MBAP) header:
//
//	transaction id (2) | protocol id (2) = 0 | length (2) | unit id (1)
//
// "length" counts the unit id byte plus the PDU.
const mbapLen = 7

// ModbusTCP is a Modbus TCP client (MBAP header + PDU, RFC-less de facto
// standard, port 502). Safe for concurrent use; calls are serialised.
type ModbusTCP struct {
	link
	txID uint16
}

// NewModbusTCP creates a client for addr ("host:port"). The connection is
// dialled on the first ReadRegisters call. timeout bounds the dial and every
// request/response exchange; non-positive means DefaultTimeout.
func NewModbusTCP(addr string, timeout time.Duration) *ModbusTCP {
	return &ModbusTCP{link: newLink(addr, timeout, "modbus_tcp")}
}

// ReadRegisters implements Transport.
func (m *ModbusTCP) ReadRegisters(ctx context.Context, unitID uint8, fc byte, addr, count uint16) ([]uint16, error) {
	if count == 0 || count > MaxReadRegisters {
		return nil, fmt.Errorf("%w: register count %d out of range 1..%d", ErrBadFrame, count, MaxReadRegisters)
	}
	pdu := BuildReadRequest(fc, addr, count)

	var respPDU []byte
	err := m.exchange(ctx, func(conn net.Conn) error {
		// The transaction id is only touched under the link mutex.
		m.txID++
		tx := m.txID

		req := make([]byte, mbapLen, mbapLen+len(pdu))
		binary.BigEndian.PutUint16(req[0:], tx)
		binary.BigEndian.PutUint16(req[2:], 0) // protocol id: Modbus
		binary.BigEndian.PutUint16(req[4:], uint16(1+len(pdu)))
		req[6] = unitID
		req = append(req, pdu...)
		if err := writeAll(conn, req); err != nil {
			return err
		}

		var hdr [mbapLen]byte
		if _, err := io.ReadFull(conn, hdr[:]); err != nil {
			return fmt.Errorf("read mbap header: %w", err)
		}
		if got := binary.BigEndian.Uint16(hdr[0:]); got != tx {
			return fmt.Errorf("%w: got %d, want %d", ErrTransactionMismatch, got, tx)
		}
		if proto := binary.BigEndian.Uint16(hdr[2:]); proto != 0 {
			return fmt.Errorf("%w: protocol id %d", ErrBadFrame, proto)
		}
		length := int(binary.BigEndian.Uint16(hdr[4:]))
		// Length covers unit id + PDU; a PDU is at least 2 bytes (exception)
		// and at most 253 bytes.
		if length < 3 || length > 254 {
			return fmt.Errorf("%w: mbap length %d", ErrBadFrame, length)
		}
		if hdr[6] != unitID {
			return fmt.Errorf("%w: unit id %d, want %d", ErrBadFrame, hdr[6], unitID)
		}
		respPDU = make([]byte, length-1)
		if _, err := io.ReadFull(conn, respPDU); err != nil {
			return fmt.Errorf("read pdu: %w", err)
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("modbus tcp %s: %w", m.addr, err)
	}
	regs, err := ParseReadResponse(respPDU, fc, count)
	if err != nil {
		return nil, fmt.Errorf("modbus tcp %s: %w", m.addr, err)
	}
	return regs, nil
}
