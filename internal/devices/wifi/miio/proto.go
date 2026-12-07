package miio

// proto.go is the miIO binary protocol on UDP port 54321: a 32-byte header
// (magic 0x2131, the length of the packet, an unknown word, the device id,
// a stamp and an MD5 checksum) and a JSON-RPC payload encrypted with
// AES-128-CBC under keys made from the device's token.

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/md5"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"net"
	"slices"
	"strings"
	"time"
)

// Port is the UDP port of the miIO protocol.
const Port = 54321

const (
	headerSize = 32
	magic      = 0x2131
	maxPacket  = 64 << 10
)

// hello is the packet every miIO device answers with its id and stamp.
var hello = func() []byte {
	p := bytes.Repeat([]byte{0xff}, headerSize)
	binary.BigEndian.PutUint16(p[0:], magic)
	binary.BigEndian.PutUint16(p[2:], headerSize)
	return p
}()

// header is the header of a packet.
type header struct {
	Length  uint16
	Unknown uint32
	DID     uint32
	Stamp   uint32
	// Sum is the checksum, or in a Hello reply the token (zeros or 0xff
	// once the device is set up).
	Sum [16]byte
}

func parseHeader(p []byte) (header, bool) {
	var h header
	if len(p) < headerSize || binary.BigEndian.Uint16(p) != magic {
		return h, false
	}
	h.Length = binary.BigEndian.Uint16(p[2:])
	if int(h.Length) != len(p) {
		return h, false
	}
	h.Unknown = binary.BigEndian.Uint32(p[4:])
	h.DID = binary.BigEndian.Uint32(p[8:])
	h.Stamp = binary.BigEndian.Uint32(p[12:])
	copy(h.Sum[:], p[16:32])
	return h, true
}

// isHello reports whether p is a Hello or the answer to one: a header
// alone.
func isHello(p []byte) bool {
	h, ok := parseHeader(p)
	return ok && h.Length == headerSize
}

// cipherKeys are what a token encrypts with.
type cipherKeys struct {
	token   [16]byte
	key, iv [16]byte
}

// parseToken reads the 32 hex digits of a token.
func parseToken(s string) (*cipherKeys, error) {
	b, err := hex.DecodeString(strings.TrimSpace(s))
	if err != nil || len(b) != 16 {
		return nil, errBadToken
	}
	k := &cipherKeys{}
	copy(k.token[:], b)
	k.key = md5.Sum(k.token[:])
	k.iv = md5.Sum(append(k.key[:], k.token[:]...))
	return k, nil
}

var errBadToken = errors.New("miio: a token is 32 hex digits")

func (k *cipherKeys) encrypt(plain []byte) []byte {
	pad := aes.BlockSize - len(plain)%aes.BlockSize
	buf := make([]byte, len(plain)+pad)
	copy(buf, plain)
	for i := len(plain); i < len(buf); i++ {
		buf[i] = byte(pad)
	}
	block, _ := aes.NewCipher(k.key[:])
	cipher.NewCBCEncrypter(block, k.iv[:]).CryptBlocks(buf, buf)
	return buf
}

func (k *cipherKeys) decrypt(data []byte) ([]byte, error) {
	if len(data) == 0 || len(data)%aes.BlockSize != 0 {
		return nil, errors.New("miio: a payload of whole blocks expected")
	}
	block, _ := aes.NewCipher(k.key[:])
	out := make([]byte, len(data))
	cipher.NewCBCDecrypter(block, k.iv[:]).CryptBlocks(out, data)
	pad := int(out[len(out)-1])
	if pad == 0 || pad > aes.BlockSize {
		return nil, errors.New("miio: bad padding")
	}
	for _, b := range out[len(out)-pad:] {
		if int(b) != pad {
			return nil, errors.New("miio: bad padding")
		}
	}
	return out[:len(out)-pad], nil
}

// checksum is MD5 of the first 16 bytes of the header, the token and the
// encrypted payload.
func (k *cipherKeys) checksum(p []byte) [16]byte {
	h := md5.New()
	h.Write(p[:16])
	h.Write(k.token[:])
	h.Write(p[headerSize:])
	var s [16]byte
	copy(s[:], h.Sum(nil))
	return s
}

// pack builds a packet of payload for device did at stamp.
func (k *cipherKeys) pack(did, stamp uint32, payload []byte) []byte {
	enc := k.encrypt(payload)
	p := make([]byte, headerSize+len(enc))
	binary.BigEndian.PutUint16(p[0:], magic)
	binary.BigEndian.PutUint16(p[2:], uint16(len(p)))
	binary.BigEndian.PutUint32(p[8:], did)
	binary.BigEndian.PutUint32(p[12:], stamp)
	copy(p[headerSize:], enc)
	sum := k.checksum(p)
	copy(p[16:32], sum[:])
	return p
}

// errChecksum is a packet signed with another token.
var errChecksum = errors.New("miio: the checksum does not match the token")

// unpack checks a packet and returns its header and decrypted payload,
// without the zero bytes some devices end it with.
func (k *cipherKeys) unpack(p []byte) (header, []byte, error) {
	h, ok := parseHeader(p)
	if !ok {
		return h, nil, errors.New("miio: not a miIO packet")
	}
	if h.Length == headerSize {
		return h, nil, nil
	}
	if k.checksum(p) != h.Sum {
		return h, nil, errChecksum
	}
	plain, err := k.decrypt(p[headerSize:])
	if err != nil {
		return h, nil, err
	}
	return h, bytes.TrimRight(plain, "\x00"), nil
}

// request is a JSON-RPC call.
type request struct {
	ID     int    `json:"id"`
	Method string `json:"method"`
	Params any    `json:"params"`
}

// response is the answer to a call.
type response struct {
	ID     int             `json:"id"`
	Result json.RawMessage `json:"result"`
	Error  *rpcError       `json:"error"`
}

// rpcError is an error a device answers with.
type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

func (e *rpcError) Error() string {
	return fmt.Sprintf("miio: the device answered %d %s", e.Code, e.Message)
}

// tryWait is how long one try of a Hello or a call waits for an answer.
var tryWait = 1500 * time.Millisecond

// errNoAnswer: the device did not answer a call.
var errNoAnswer = errors.New("miio: no answer")

// session is one conversation with a device: its id and stamp from a
// Hello, then calls.
type session struct {
	conn  *net.UDPConn
	keys  *cipherKeys
	did   uint32
	stamp uint32
	at    time.Time
	// wait is how long one try waits for an answer.
	wait time.Duration
}

// dial opens a session with the device at addr and says Hello to it.
// keys may be nil for a Hello alone.
func dial(ctx context.Context, addr string, keys *cipherKeys) (*session, error) {
	ua, err := resolve(ctx, addr)
	if err != nil {
		return nil, err
	}
	conn, err := net.DialUDP("udp4", nil, ua)
	if err != nil {
		return nil, err
	}
	s := &session{conn: conn, keys: keys, wait: tryWait}
	if err := s.hello(ctx); err != nil {
		conn.Close()
		return nil, err
	}
	return s, nil
}

// resolve turns "host" or "host:port" into a UDP address, port 54321 by
// default.
func resolve(ctx context.Context, addr string) (*net.UDPAddr, error) {
	host, port := addr, fmt.Sprint(Port)
	if h, p, err := net.SplitHostPort(addr); err == nil {
		host, port = h, p
	}
	var r net.Resolver
	ips, err := r.LookupNetIP(ctx, "ip4", host)
	if err != nil || len(ips) == 0 {
		return nil, fmt.Errorf("miio: address %q: %v", addr, err)
	}
	pn, err := net.LookupPort("udp", port)
	if err != nil {
		return nil, fmt.Errorf("miio: address %q: %v", addr, err)
	}
	return &net.UDPAddr{IP: ips[0].AsSlice(), Port: pn}, nil
}

func (s *session) Close() error { return s.conn.Close() }

// hello sends Hello up to three times and takes the device's id and stamp.
func (s *session) hello(ctx context.Context) error {
	buf := make([]byte, maxPacket)
	for try := 0; try < 3; try++ {
		if _, err := s.conn.Write(hello); err != nil {
			return err
		}
		deadline := time.Now().Add(s.wait)
		for {
			n, err := s.read(ctx, buf, deadline)
			if err != nil {
				if ctx.Err() != nil {
					return errNoAnswer
				}
				break
			}
			if isHello(buf[:n]) {
				h, _ := parseHeader(buf[:n])
				s.did, s.stamp, s.at = h.DID, h.Stamp, time.Now()
				return nil
			}
		}
	}
	return errNoAnswer
}

// read reads one packet before deadline or the end of ctx.
func (s *session) read(ctx context.Context, buf []byte, deadline time.Time) (int, error) {
	if d, ok := ctx.Deadline(); ok && d.Before(deadline) {
		deadline = d
	}
	s.conn.SetReadDeadline(deadline)
	return s.conn.Read(buf)
}

// call sends method with params and decodes the result into out. A read
// or a set is tried twice, an answer to either try taken; an action (a
// toggle, say) is sent once and waited for longer, since a device that got
// it twice would undo it. A device that answers nothing gives errNoAnswer,
// an answer signed with another token errChecksum.
func (s *session) call(ctx context.Context, method string, params, out any) error {
	if params == nil {
		params = []any{}
	}
	tries, wait := 2, s.wait
	switch method {
	case "action":
		tries, wait = 1, 3*s.wait
	case "set_properties":
		wait = 2 * s.wait
	}
	id := 1 + rand.IntN(9998)
	var sent []int
	buf := make([]byte, maxPacket)
	for try := 0; try < tries; try++ {
		sent = append(sent, id)
		body, err := json.Marshal(request{ID: id, Method: method, Params: params})
		if err != nil {
			return err
		}
		stamp := s.stamp + uint32(time.Since(s.at)/time.Second) + 1
		// The JSON ends with a zero byte, as python-miio and the Mi Home app
		// send it.
		if _, err := s.conn.Write(s.keys.pack(s.did, stamp, append(body, 0))); err != nil {
			return err
		}
		deadline := time.Now().Add(wait)
		for {
			n, err := s.read(ctx, buf, deadline)
			if err != nil {
				if ctx.Err() != nil {
					return errNoAnswer
				}
				break
			}
			if isHello(buf[:n]) {
				continue
			}
			_, plain, err := s.keys.unpack(buf[:n])
			if errors.Is(err, errChecksum) {
				return err
			}
			if err != nil {
				continue
			}
			var r response
			if json.Unmarshal(plain, &r) != nil || !slices.Contains(sent, r.ID) {
				continue
			}
			if r.Error != nil {
				return r.Error
			}
			if out == nil {
				return nil
			}
			return json.Unmarshal(r.Result, out)
		}
		id += 100
	}
	return errNoAnswer
}
