package tuya

// codec.go is the wire format of the local Tuya protocol as tinytuya
// (github.com/jasonacox/tinytuya, MIT) speaks it: the 55AA frame of
// versions 3.1 to 3.4 (CRC32, or HMAC-SHA256 from 3.4), the 6699 frame of
// 3.5 (AES-GCM with the header as additional data), AES-ECB with PKCS#7
// padding, and the session key of 3.4 and 3.5.

import (
	"bufio"
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/md5"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
)

// The commands of the protocol (tinytuya's command_types).
const (
	cmdSessStart  = 3  // SESS_KEY_NEG_START
	cmdSessResp   = 4  // SESS_KEY_NEG_RESP
	cmdSessFinish = 5  // SESS_KEY_NEG_FINISH
	cmdControl    = 7  // CONTROL
	cmdStatus     = 8  // STATUS, what a device reports on its own
	cmdHeartBeat  = 9  // HEART_BEAT
	cmdDPQuery    = 10 // DP_QUERY
	cmdControlNew = 13 // CONTROL_NEW
	cmdDPQueryNew = 16 // DP_QUERY_NEW
	cmdUpdateDPS  = 18 // UPDATEDPS
	cmdReqDevInfo = 0x25
	cmdExtStream  = 0x40 // LAN_EXT_STREAM
)

// The prefixes and suffixes of the frames.
const (
	prefix55AA = 0x000055AA
	suffix55AA = 0x0000AA55
	prefix6699 = 0x00006699
	suffix6699 = 0x00009966
)

const (
	header55AA = 16 // prefix, seqno, cmd, length
	header6699 = 18 // prefix, 2 unknown bytes, seqno, cmd, length
	gcmNonce   = 12
	gcmTag     = 16
	// maxPayload rejects a corrupt or desynced stream, as tinytuya does.
	maxPayload = 1440
)

// noHeaderCmds are the commands sent without the version header (tinytuya's
// NO_PROTOCOL_HEADER_CMDS).
var noHeaderCmds = map[uint32]bool{
	cmdDPQuery: true, cmdDPQueryNew: true, cmdUpdateDPS: true, cmdHeartBeat: true,
	cmdSessStart: true, cmdSessResp: true, cmdSessFinish: true, cmdExtStream: true,
}

// versionHeader is what some commands carry before their payload: the
// version ("3.3") and 12 zero bytes.
func versionHeader(v string) []byte {
	return append([]byte(v), make([]byte, 12)...)
}

// udpKey is the key of the encrypted beacons: md5("yGAdlopoPVldABfn").
var udpKey = func() []byte {
	s := md5.Sum([]byte("yGAdlopoPVldABfn"))
	return s[:]
}()

// Errors of the codec.
var (
	errFrame    = errors.New("tuya: a malformed frame")
	errChecksum = errors.New("tuya: a frame with a wrong checksum")
	errDecrypt  = errors.New("tuya: a payload that does not decrypt")
)

// frame is one decoded frame.
type frame struct {
	prefix  uint32
	seq     uint32
	cmd     uint32
	ret     uint32 // the return code, when the frame has one
	payload []byte // decrypted for 6699; as sent for 55AA
}

// pack55AA builds a 55AA frame. ret, when not nil, is the return code a
// device puts before its payload; hmacKey selects HMAC-SHA256 (3.4) over
// CRC32.
func pack55AA(seq, cmd uint32, ret *uint32, payload, hmacKey []byte) []byte {
	endLen := 8
	if hmacKey != nil {
		endLen = 36
	}
	body := len(payload) + endLen
	if ret != nil {
		body += 4
	}
	b := make([]byte, 0, header55AA+body)
	b = binary.BigEndian.AppendUint32(b, prefix55AA)
	b = binary.BigEndian.AppendUint32(b, seq)
	b = binary.BigEndian.AppendUint32(b, cmd)
	b = binary.BigEndian.AppendUint32(b, uint32(body))
	if ret != nil {
		b = binary.BigEndian.AppendUint32(b, *ret)
	}
	b = append(b, payload...)
	if hmacKey != nil {
		m := hmac.New(sha256.New, hmacKey)
		m.Write(b)
		b = m.Sum(b)
	} else {
		b = binary.BigEndian.AppendUint32(b, crc32.ChecksumIEEE(b))
	}
	return binary.BigEndian.AppendUint32(b, suffix55AA)
}

// pack6699 builds a 6699 frame of 3.5: payload (after ret, when not nil)
// is sealed with AES-GCM under key with the nonce iv, the header after the
// prefix being the additional data.
func pack6699(seq, cmd uint32, ret *uint32, payload, key, iv []byte) ([]byte, error) {
	raw := payload
	if ret != nil {
		raw = binary.BigEndian.AppendUint32(make([]byte, 0, 4+len(payload)), *ret)
		raw = append(raw, payload...)
	}
	if len(iv) != gcmNonce {
		return nil, errors.New("tuya: a GCM nonce of 12 bytes is required")
	}
	b := make([]byte, 0, header6699+gcmNonce+len(raw)+gcmTag+4)
	b = binary.BigEndian.AppendUint32(b, prefix6699)
	b = binary.BigEndian.AppendUint16(b, 0)
	b = binary.BigEndian.AppendUint32(b, seq)
	b = binary.BigEndian.AppendUint32(b, cmd)
	b = binary.BigEndian.AppendUint32(b, uint32(gcmNonce+len(raw)+gcmTag))
	g, err := newGCM(key)
	if err != nil {
		return nil, err
	}
	aad := bytes.Clone(b[4:])
	b = append(b, iv...)
	b = g.Seal(b, iv, raw, aad)
	return binary.BigEndian.AppendUint32(b, suffix6699), nil
}

// frameLen returns the length of the whole frame that starts with head
// (at least header6699 bytes).
func frameLen(head []byte) (int, error) {
	switch binary.BigEndian.Uint32(head) {
	case prefix55AA:
		n := binary.BigEndian.Uint32(head[12:16])
		if n > maxPayload || n < 8 {
			return 0, errFrame
		}
		return header55AA + int(n), nil
	case prefix6699:
		n := binary.BigEndian.Uint32(head[14:18])
		if n > maxPayload || n < gcmNonce+gcmTag {
			return 0, errFrame
		}
		return header6699 + int(n) + 4, nil
	}
	return 0, errFrame
}

// readFrame reads the next frame of a stream, skipping what comes before
// a prefix.
func readFrame(r *bufio.Reader) ([]byte, error) {
	var head [header6699]byte
	n := 0
	for n < 4 {
		c, err := r.ReadByte()
		if err != nil {
			return nil, err
		}
		head[n] = c
		n++
		// Keep only a prefix that can still become 00 00 55 AA or 00 00 66 99.
		for n > 0 && !prefixCandidate(head[:n]) {
			copy(head[:], head[1:n])
			n--
		}
	}
	if _, err := io.ReadFull(r, head[4:]); err != nil {
		return nil, err
	}
	total, err := frameLen(head[:])
	if err != nil {
		return nil, err
	}
	if total < header6699 {
		return nil, errFrame
	}
	b := make([]byte, total)
	copy(b, head[:])
	if _, err := io.ReadFull(r, b[header6699:]); err != nil {
		return nil, err
	}
	return b, nil
}

func prefixCandidate(b []byte) bool {
	for _, p := range [][]byte{{0, 0, 0x55, 0xAA}, {0, 0, 0x66, 0x99}} {
		if bytes.HasPrefix(p, b) {
			return true
		}
	}
	return false
}

// retMode is how unpack treats the return code of a frame.
type retMode int

const (
	// retNone: the frame has no return code (what a client sends).
	retNone retMode = iota
	// retAlways: the frame has one (what a device sends).
	retAlways
	// retGuess: a 6699 beacon, which may have one before its JSON.
	retGuess
)

// unpack decodes a whole frame. key is the HMAC key of a 3.4 55AA frame
// (nil for CRC32) and the AES-GCM key of a 6699 frame.
func unpack(b, key []byte, mode retMode) (frame, error) {
	if len(b) < header55AA {
		return frame{}, errFrame
	}
	f := frame{prefix: binary.BigEndian.Uint32(b)}
	switch f.prefix {
	case prefix55AA:
		f.seq = binary.BigEndian.Uint32(b[4:])
		f.cmd = binary.BigEndian.Uint32(b[8:])
		n := int(binary.BigEndian.Uint32(b[12:]))
		endLen := 8
		if key != nil {
			endLen = 36
		}
		retLen := 0
		if mode != retNone {
			retLen = 4
		}
		if n < retLen+endLen || len(b) < header55AA+n {
			return frame{}, errFrame
		}
		b = b[:header55AA+n]
		body := b[:len(b)-endLen]
		sum := b[len(b)-endLen : len(b)-4]
		if binary.BigEndian.Uint32(b[len(b)-4:]) != suffix55AA {
			return frame{}, errFrame
		}
		if key != nil {
			m := hmac.New(sha256.New, key)
			m.Write(body)
			if !hmac.Equal(m.Sum(nil), sum) {
				return frame{}, errChecksum
			}
		} else if crc32.ChecksumIEEE(body) != binary.BigEndian.Uint32(sum) {
			return frame{}, errChecksum
		}
		p := body[header55AA:]
		if retLen > 0 {
			f.ret = binary.BigEndian.Uint32(p)
			p = p[4:]
		}
		f.payload = bytes.Clone(p)
		return f, nil
	case prefix6699:
		if len(b) < header6699 {
			return frame{}, errFrame
		}
		f.seq = binary.BigEndian.Uint32(b[6:])
		f.cmd = binary.BigEndian.Uint32(b[10:])
		n := int(binary.BigEndian.Uint32(b[14:]))
		if n < gcmNonce+gcmTag || len(b) < header6699+n+4 {
			return frame{}, errFrame
		}
		if binary.BigEndian.Uint32(b[header6699+n:]) != suffix6699 {
			return frame{}, errFrame
		}
		g, err := newGCM(key)
		if err != nil {
			return frame{}, err
		}
		iv := b[header6699 : header6699+gcmNonce]
		p, err := g.Open(nil, iv, b[header6699+gcmNonce:header6699+n], b[4:header6699])
		if err != nil {
			return frame{}, errDecrypt
		}
		strip := mode == retAlways ||
			mode == retGuess && len(p) > 4 && p[0] != '{' && p[4] == '{'
		if strip {
			if len(p) < 4 {
				return frame{}, errFrame
			}
			f.ret = binary.BigEndian.Uint32(p)
			p = p[4:]
		}
		f.payload = p
		return f, nil
	}
	return frame{}, errFrame
}

func newGCM(key []byte) (cipher.AEAD, error) {
	c, err := aes.NewCipher(key)
	if err != nil {
		return nil, fmt.Errorf("tuya: %w", err)
	}
	return cipher.NewGCM(c)
}

// encryptECB encrypts with AES-ECB, padding with PKCS#7 when pad.
func encryptECB(key, data []byte, pad bool) ([]byte, error) {
	c, err := aes.NewCipher(key)
	if err != nil {
		return nil, fmt.Errorf("tuya: %w", err)
	}
	if pad {
		n := aes.BlockSize - len(data)%aes.BlockSize
		data = append(bytes.Clone(data), bytes.Repeat([]byte{byte(n)}, n)...)
	}
	if len(data)%aes.BlockSize != 0 {
		return nil, errors.New("tuya: not a whole number of blocks")
	}
	out := make([]byte, len(data))
	for i := 0; i < len(data); i += aes.BlockSize {
		c.Encrypt(out[i:], data[i:i+aes.BlockSize])
	}
	return out, nil
}

// decryptECB decrypts AES-ECB and removes the PKCS#7 padding, which must
// be whole: a wrong key shows up here.
func decryptECB(key, data []byte) ([]byte, error) {
	c, err := aes.NewCipher(key)
	if err != nil {
		return nil, fmt.Errorf("tuya: %w", err)
	}
	if len(data) == 0 || len(data)%aes.BlockSize != 0 {
		return nil, errDecrypt
	}
	out := make([]byte, len(data))
	for i := 0; i < len(data); i += aes.BlockSize {
		c.Decrypt(out[i:], data[i:i+aes.BlockSize])
	}
	n := int(out[len(out)-1])
	if n < 1 || n > aes.BlockSize {
		return nil, errDecrypt
	}
	for _, x := range out[len(out)-n:] {
		if int(x) != n {
			return nil, errDecrypt
		}
	}
	return out[:len(out)-n], nil
}

// sign31 is the payload of a 3.1 CONTROL: "3.1", 16 hex digits of an MD5
// and the base64 of the encrypted JSON.
func sign31(key, data []byte) ([]byte, error) {
	enc, err := encryptECB(key, data, true)
	if err != nil {
		return nil, err
	}
	b64 := base64.StdEncoding.EncodeToString(enc)
	sum := md5.Sum([]byte("data=" + b64 + "||lpv=3.1||" + string(key)))
	h := hex.EncodeToString(sum[:])
	return []byte("3.1" + h[8:24] + b64), nil
}

// open31 reads a payload sign31 made.
func open31(key, p []byte) ([]byte, error) {
	if len(p) < 3+16 {
		return nil, errDecrypt
	}
	enc, err := base64.StdEncoding.DecodeString(string(p[19:]))
	if err != nil {
		return nil, errDecrypt
	}
	return decryptECB(key, enc)
}

// sessionKey derives the session key of 3.4 and 3.5 from the nonces of
// both sides.
func sessionKey(version string, key, local, remote []byte) ([]byte, error) {
	x := make([]byte, 16)
	for i := range x {
		x[i] = local[i] ^ remote[i]
	}
	if version == "3.4" {
		return encryptECB(key, x, false)
	}
	g, err := newGCM(key)
	if err != nil {
		return nil, err
	}
	return g.Seal(nil, local[:gcmNonce], x, nil)[:16], nil
}

func hmacSHA256(key, data []byte) []byte {
	m := hmac.New(sha256.New, key)
	m.Write(data)
	return m.Sum(nil)
}
