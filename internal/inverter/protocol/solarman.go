package protocol

import (
	"context"
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"time"
)

// Solarman V5 framing
// ===================
//
// Solarman / IGEN Tech Wi-Fi data loggers (the stick plugged into the
// inverter COM port) accept Modbus RTU frames tunnelled inside their own
// "V5" envelope on TCP port 8899. Every multi-byte field is little-endian.
//
//	offset size  request (client -> logger)         response (logger -> client)
//	------ ----  --------------------------------   --------------------------------
//	0      1     start 0xA5                          start 0xA5
//	1      2     payload length                      payload length
//	3      2     control code 0x4510 (bytes 10 45)   control code 0x1510 (bytes 10 15)
//	5      2     sequence: byte 5 = client counter,  byte 5 = echo of client counter,
//	             byte 6 = 0                          byte 6 = logger counter
//	7      4     logger serial                       logger serial
//	11     n     payload (below)                     payload (below)
//	11+n   1     checksum = sum(frame[1 : 11+n]) & 0xFF (start byte, checksum and
//	             end byte excluded)
//	12+n   1     end 0x15
//
//	request payload (n = 15 + len(rtu))      response payload (n = 14 + len(rtu))
//	------------------------------------     ------------------------------------
//	0   1   frame type 0x02                   0   1   frame type 0x02
//	1   2   sensor type 0x0000                1   1   status
//	3   4   total working time 0              2   4   total working time
//	7   4   power on time 0                   6   4   power on time
//	11  4   offset time 0                     10  4   offset time
//	15  m   Modbus RTU frame                  14  m   Modbus RTU frame
//	        (unit id + PDU + CRC16 LE)                (unit id + PDU + CRC16 LE)
//
// Loggers also emit unsolicited frames on the same connection: heartbeats
// (control 0x4710) and data uploads (control 0x4210). They are skipped while
// waiting for the 0x1510 answer.

// Solarman V5 control codes.
const (
	// SolarmanControlRequest is the client -> logger Modbus request code.
	SolarmanControlRequest uint16 = 0x4510
	// SolarmanControlResponse is the logger -> client Modbus response code.
	SolarmanControlResponse uint16 = 0x1510
	// SolarmanControlHeartbeat is an unsolicited keep-alive from the logger.
	SolarmanControlHeartbeat uint16 = 0x4710
	// SolarmanControlData is an unsolicited telemetry upload from the logger.
	SolarmanControlData uint16 = 0x4210
)

// Solarman V5 framing constants.
const (
	// SolarmanStart is the first byte of every V5 frame.
	SolarmanStart byte = 0xA5
	// SolarmanEnd is the last byte of every V5 frame.
	SolarmanEnd byte = 0x15
	// SolarmanFrameType is the frame type byte that opens every Modbus payload.
	SolarmanFrameType byte = 0x02
	// solarmanHeaderLen is start + length + control + sequence + serial.
	solarmanHeaderLen = 11
	// solarmanTrailerLen is checksum + end.
	solarmanTrailerLen = 2
	// solarmanReqPrefixLen is the payload prefix before the RTU frame in requests.
	solarmanReqPrefixLen = 15
	// solarmanRespPrefixLen is the payload prefix before the RTU frame in responses.
	solarmanRespPrefixLen = 14
	// solarmanMaxPayload bounds the payload length accepted from the wire.
	solarmanMaxPayload = 4096
	// solarmanMaxSkipped bounds how many unsolicited frames one call skips.
	solarmanMaxSkipped = 64
)

// SolarmanFrame is a decoded V5 envelope.
type SolarmanFrame struct {
	// Control is the control code (SolarmanControl*).
	Control uint16
	// Seq is the raw 16-bit sequence field; its low byte is the client counter.
	Seq uint16
	// Serial is the logger serial number.
	Serial uint32
	// Payload is the envelope content (frame type, times, RTU frame, ...).
	Payload []byte
}

// SolarmanChecksum computes the V5 checksum of a complete frame: the sum of
// every byte between the start byte and the checksum byte, modulo 256.
func SolarmanChecksum(frame []byte) byte {
	var sum byte
	for _, b := range frame[1 : len(frame)-solarmanTrailerLen] {
		sum += b
	}
	return sum
}

// BuildSolarmanFrame encodes a V5 envelope.
func BuildSolarmanFrame(control, seq uint16, serial uint32, payload []byte) []byte {
	frame := make([]byte, solarmanHeaderLen+len(payload)+solarmanTrailerLen)
	frame[0] = SolarmanStart
	binary.LittleEndian.PutUint16(frame[1:], uint16(len(payload)))
	binary.LittleEndian.PutUint16(frame[3:], control)
	binary.LittleEndian.PutUint16(frame[5:], seq)
	binary.LittleEndian.PutUint32(frame[7:], serial)
	copy(frame[solarmanHeaderLen:], payload)
	frame[len(frame)-2] = SolarmanChecksum(frame)
	frame[len(frame)-1] = SolarmanEnd
	return frame
}

// ParseSolarmanFrame validates start/end bytes, the declared length and the
// checksum of a complete V5 frame and decodes its header. Payload aliases
// frame.
func ParseSolarmanFrame(frame []byte) (*SolarmanFrame, error) {
	if len(frame) < solarmanHeaderLen+solarmanTrailerLen {
		return nil, fmt.Errorf("%w: v5 frame too short (%d bytes)", ErrBadFrame, len(frame))
	}
	if frame[0] != SolarmanStart {
		return nil, fmt.Errorf("%w: v5 start byte 0x%02X", ErrBadFrame, frame[0])
	}
	if frame[len(frame)-1] != SolarmanEnd {
		return nil, fmt.Errorf("%w: v5 end byte 0x%02X", ErrBadFrame, frame[len(frame)-1])
	}
	n := int(binary.LittleEndian.Uint16(frame[1:]))
	if n != len(frame)-solarmanHeaderLen-solarmanTrailerLen {
		return nil, fmt.Errorf("%w: v5 payload length %d does not match frame size %d", ErrBadFrame, n, len(frame))
	}
	if got, want := frame[len(frame)-2], SolarmanChecksum(frame); got != want {
		return nil, fmt.Errorf("%w: v5 checksum 0x%02X, want 0x%02X", ErrBadFrame, got, want)
	}
	return &SolarmanFrame{
		Control: binary.LittleEndian.Uint16(frame[3:]),
		Seq:     binary.LittleEndian.Uint16(frame[5:]),
		Serial:  binary.LittleEndian.Uint32(frame[7:]),
		Payload: frame[solarmanHeaderLen : len(frame)-solarmanTrailerLen],
	}, nil
}

// ReadSolarmanFrame reads exactly one V5 frame from r using the length field
// of the header. The frame is not validated beyond the start byte and a
// sanity bound on the length; pass it to ParseSolarmanFrame.
func ReadSolarmanFrame(r io.Reader) ([]byte, error) {
	var hdr [solarmanHeaderLen]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		return nil, fmt.Errorf("read v5 header: %w", err)
	}
	if hdr[0] != SolarmanStart {
		return nil, fmt.Errorf("%w: v5 start byte 0x%02X", ErrBadFrame, hdr[0])
	}
	n := int(binary.LittleEndian.Uint16(hdr[1:]))
	if n > solarmanMaxPayload {
		return nil, fmt.Errorf("%w: v5 payload length %d too large", ErrBadFrame, n)
	}
	frame := make([]byte, solarmanHeaderLen+n+solarmanTrailerLen)
	copy(frame, hdr[:])
	if _, err := io.ReadFull(r, frame[solarmanHeaderLen:]); err != nil {
		return nil, fmt.Errorf("read v5 body: %w", err)
	}
	return frame, nil
}

// BuildSolarmanRequestPayload wraps a Modbus RTU frame into the request
// payload (frame type, sensor type and the three zeroed time fields).
func BuildSolarmanRequestPayload(rtu []byte) []byte {
	payload := make([]byte, solarmanReqPrefixLen, solarmanReqPrefixLen+len(rtu))
	payload[0] = SolarmanFrameType
	// sensor type (2), total working time (4), power on time (4), offset
	// time (4) are all zero in requests.
	return append(payload, rtu...)
}

// BuildSolarmanResponsePayload wraps a Modbus RTU frame into the response
// payload layout (frame type, status, three time fields). It is used by
// test servers; real loggers produce it.
func BuildSolarmanResponsePayload(status byte, rtu []byte) []byte {
	payload := make([]byte, solarmanRespPrefixLen, solarmanRespPrefixLen+len(rtu))
	payload[0] = SolarmanFrameType
	payload[1] = status
	return append(payload, rtu...)
}

// SolarmanRequestRTU extracts the Modbus RTU frame from a request payload.
func SolarmanRequestRTU(payload []byte) ([]byte, error) {
	if len(payload) < solarmanReqPrefixLen+4 {
		return nil, fmt.Errorf("%w: v5 request payload too short (%d bytes)", ErrBadFrame, len(payload))
	}
	if payload[0] != SolarmanFrameType {
		return nil, fmt.Errorf("%w: v5 frame type 0x%02X", ErrBadFrame, payload[0])
	}
	return payload[solarmanReqPrefixLen:], nil
}

// SolarmanResponseRTU extracts the Modbus RTU frame from a response
// payload, cutting any trailing padding using the PDU header.
func SolarmanResponseRTU(payload []byte) ([]byte, error) {
	if len(payload) < solarmanRespPrefixLen+4 {
		return nil, fmt.Errorf("%w: v5 response payload too short (%d bytes)", ErrBadFrame, len(payload))
	}
	if payload[0] != SolarmanFrameType {
		return nil, fmt.Errorf("%w: v5 frame type 0x%02X", ErrBadFrame, payload[0])
	}
	rtu := payload[solarmanRespPrefixLen:]
	if n := RTUResponseLength(rtu); n > 0 && n < len(rtu) {
		rtu = rtu[:n]
	}
	return rtu, nil
}

// SolarmanV5 is a Modbus RTU-over-Solarman-V5 client. Safe for concurrent
// use; calls are serialised.
type SolarmanV5 struct {
	link
	serial uint32
	seq    uint16
}

// NewSolarmanV5 creates a client for the logger at addr ("host:port",
// usually port 8899) with the given logger serial number. The connection is
// dialled lazily; timeout bounds the dial and every exchange (non-positive
// means DefaultTimeout).
func NewSolarmanV5(addr string, loggerSerial uint32, timeout time.Duration) *SolarmanV5 {
	return &SolarmanV5{link: newLink(addr, timeout, "solarman_v5"), serial: loggerSerial}
}

// LoggerSerial returns the configured logger serial.
func (s *SolarmanV5) LoggerSerial() uint32 { return s.serial }

// ReadRegisters implements Transport.
func (s *SolarmanV5) ReadRegisters(ctx context.Context, unitID uint8, fc byte, addr, count uint16) ([]uint16, error) {
	if count == 0 || count > MaxReadRegisters {
		return nil, fmt.Errorf("%w: register count %d out of range 1..%d", ErrBadFrame, count, MaxReadRegisters)
	}
	rtu := BuildRTU(unitID, BuildReadRequest(fc, addr, count))

	var respPDU []byte
	err := s.exchange(ctx, func(conn net.Conn) error {
		// The sequence counter lives in the low byte; loggers echo exactly
		// that byte and put their own counter in the high byte.
		s.seq++
		seq := s.seq & 0xFF
		req := BuildSolarmanFrame(SolarmanControlRequest, seq, s.serial, BuildSolarmanRequestPayload(rtu))
		if err := writeAll(conn, req); err != nil {
			return err
		}

		for skipped := 0; ; skipped++ {
			if skipped > solarmanMaxSkipped {
				return fmt.Errorf("%w: no response after skipping %d unsolicited frames", ErrBadFrame, skipped)
			}
			raw, err := ReadSolarmanFrame(conn)
			if err != nil {
				return err
			}
			f, err := ParseSolarmanFrame(raw)
			if err != nil {
				return err
			}
			if f.Control != SolarmanControlResponse {
				// Heartbeat / data upload / anything else: not for us.
				s.log.Debug("skipping unsolicited v5 frame", "control", fmt.Sprintf("0x%04X", f.Control), "len", len(f.Payload))
				continue
			}
			if byte(f.Seq) != byte(seq) {
				// Late answer to an earlier (timed out) request.
				s.log.Debug("skipping stale v5 response", "seq", f.Seq&0xFF, "want", seq)
				continue
			}
			if f.Serial != s.serial {
				return fmt.Errorf("%w: logger serial %d, want %d", ErrBadFrame, f.Serial, s.serial)
			}
			rtuResp, err := SolarmanResponseRTU(f.Payload)
			if err != nil {
				return err
			}
			unit, pdu, err := ParseRTU(rtuResp)
			if err != nil {
				return err
			}
			if unit != unitID {
				return fmt.Errorf("%w: unit id %d, want %d", ErrBadFrame, unit, unitID)
			}
			respPDU = pdu
			return nil
		}
	})
	if err != nil {
		return nil, fmt.Errorf("solarman v5 %s: %w", s.addr, err)
	}
	regs, err := ParseReadResponse(respPDU, fc, count)
	if err != nil {
		return nil, fmt.Errorf("solarman v5 %s: %w", s.addr, err)
	}
	return regs, nil
}
