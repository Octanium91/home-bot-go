package tuya

// session.go is one connection to a device: connect, negotiate the session
// key (3.4, 3.5), query the data points or set some, and disconnect.

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/Octanium91/home-bot-go/internal/devices"
)

// tcpPort is where a device listens.
const tcpPort = "6668"

// defaultTimeout bounds a call whose ctx has no deadline.
const defaultTimeout = 8 * time.Second

// errDevice22 is a device that answered DP_QUERY with "data unvalid": it
// wants CONTROL_NEW with the data points it should report.
var errDevice22 = errors.New("tuya: the device wants the data points named (device22)")

// errConnect is an address that takes no connection.
var errConnect = errors.New("no connection")

// session is one connection to a device.
type session struct {
	conn    net.Conn
	r       *bufio.Reader
	version string // "3.1" ... "3.5"
	id      string
	realKey []byte
	key     []byte // the session key from 3.4, the local key before
	seq     uint32
	dev22   bool
	now     func() time.Time
	nonce   func(n int) []byte
}

// codecVersion is the frame format of protocol version v: 3.2 is 3.3
// that always wants the data points named.
func codecVersion(v string) string {
	if v == "3.2" {
		return "3.3"
	}
	return v
}

// supported reports whether the driver speaks protocol version v.
func supported(v string) bool {
	switch v {
	case "3.1", "3.2", "3.3", "3.4", "3.5":
		return true
	}
	return false
}

// hostPort adds the device port to an address without one.
func hostPort(addr string) string {
	addr = strings.TrimSpace(addr)
	if _, _, err := net.SplitHostPort(addr); err == nil {
		return addr
	}
	return net.JoinHostPort(strings.Trim(addr, "[]"), tcpPort)
}

// dial connects and, for 3.4 and 3.5, negotiates the session key. The
// connection is closed when ctx ends; close it with s.close.
func (d *Driver) dial(ctx context.Context, addr, id, version, secret string, dev22 bool) (*session, error) {
	key := []byte(secret)
	if version != "3.1" && len(key) != 16 {
		return nil, fmt.Errorf("tuya: a local key of 16 characters is required: %w", devices.ErrAuth)
	}
	var dl net.Dialer
	conn, err := dl.DialContext(ctx, "tcp", hostPort(addr))
	if err != nil {
		return nil, fmt.Errorf("tuya: %s: %v: %w: %w", addr, err, errConnect, devices.ErrUnreachable)
	}
	deadline, ok := ctx.Deadline()
	if !ok {
		deadline = time.Now().Add(defaultTimeout)
	}
	_ = conn.SetDeadline(deadline)
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	s := &session{
		conn: &stopConn{Conn: conn, stop: stop}, r: bufio.NewReader(conn), version: version, id: id,
		realKey: key, key: key, seq: 1, dev22: dev22 || version == "3.2",
		now: d.now, nonce: d.nonce,
	}
	if version == "3.4" || version == "3.5" {
		if err := s.negotiate(); err != nil {
			s.close()
			return nil, err
		}
	}
	return s, nil
}

// stopConn releases the AfterFunc of the context when it is closed.
type stopConn struct {
	net.Conn
	stop func() bool
}

func (c *stopConn) Close() error {
	c.stop()
	return c.Conn.Close()
}

func (s *session) close() { _ = s.conn.Close() }

// encode builds a frame of cmd as a client sends it.
func (s *session) encode(cmd uint32, payload []byte) ([]byte, error) {
	seq := s.seq
	s.seq++
	v := codecVersion(s.version)
	switch v {
	case "3.1":
		if cmd == cmdControl {
			p, err := sign31(s.key, payload)
			if err != nil {
				return nil, err
			}
			payload = p
		}
		return pack55AA(seq, cmd, nil, payload, nil), nil
	case "3.3":
		enc, err := encryptECB(s.key, payload, true)
		if err != nil {
			return nil, err
		}
		if !noHeaderCmds[cmd] {
			enc = append(versionHeader(s.version), enc...)
		}
		return pack55AA(seq, cmd, nil, enc, nil), nil
	case "3.4":
		if !noHeaderCmds[cmd] {
			payload = append(versionHeader(v), payload...)
		}
		enc, err := encryptECB(s.key, payload, true)
		if err != nil {
			return nil, err
		}
		return pack55AA(seq, cmd, nil, enc, s.key), nil
	case "3.5":
		if !noHeaderCmds[cmd] {
			payload = append(versionHeader(v), payload...)
		}
		return pack6699(seq, cmd, nil, payload, s.key, s.nonce(gcmNonce))
	}
	return nil, fmt.Errorf("tuya: protocol %s: %w", s.version, devices.ErrUnsupported)
}

// send encodes and writes a frame.
func (s *session) send(cmd uint32, payload []byte) error {
	b, err := s.encode(cmd, payload)
	if err != nil {
		return err
	}
	if _, err := s.conn.Write(b); err != nil {
		return netError(err)
	}
	return nil
}

// receive reads the next frame from the device, checked and decrypted
// down to the frame's payload.
func (s *session) receive() (frame, error) {
	b, err := readFrame(s.r)
	if err != nil {
		return frame{}, netError(err)
	}
	var key []byte
	switch codecVersion(s.version) {
	case "3.4", "3.5":
		key = s.key
	}
	f, err := unpack(b, key, retAlways)
	switch {
	case errors.Is(err, errChecksum) && key != nil, errors.Is(err, errDecrypt):
		return frame{}, fmt.Errorf("tuya: %v: %w", err, devices.ErrAuth)
	case err != nil:
		return frame{}, err
	}
	return f, nil
}

// netError classifies an error of the connection: a device that closes it
// after a request did not take the key (or the protocol version); one that
// does not answer in time is unreachable.
func netError(err error) error {
	var ne net.Error
	switch {
	case errors.Is(err, io.EOF), errors.Is(err, io.ErrUnexpectedEOF),
		errors.Is(err, syscall.ECONNRESET), errors.Is(err, syscall.ECONNABORTED):
		return fmt.Errorf("tuya: the device closed the connection: %w", devices.ErrAuth)
	case errors.Is(err, os.ErrDeadlineExceeded), errors.As(err, &ne) && ne.Timeout(), errors.Is(err, net.ErrClosed):
		return fmt.Errorf("tuya: no answer: %w", devices.ErrUnreachable)
	}
	return fmt.Errorf("tuya: %v: %w", err, devices.ErrUnreachable)
}

// negotiate agrees on the session key of 3.4 and 3.5.
func (s *session) negotiate() error {
	local := s.nonce(16)
	if err := s.send(cmdSessStart, local); err != nil {
		return err
	}
	var f frame
	for i := 0; ; i++ {
		var err error
		if f, err = s.receive(); err != nil {
			return err
		}
		if f.cmd == cmdSessResp {
			break
		}
		if i >= 2 {
			return fmt.Errorf("tuya: no session key from the device (command %d): %w", f.cmd, devices.ErrAuth)
		}
	}
	p := f.payload
	if s.version == "3.4" {
		var err error
		if p, err = decryptECB(s.realKey, p); err != nil {
			return fmt.Errorf("tuya: the session key: %v: %w", err, devices.ErrAuth)
		}
	}
	if len(p) < 48 {
		return fmt.Errorf("tuya: a short session key answer: %w", devices.ErrAuth)
	}
	remote := bytes.Clone(p[:16])
	if !bytes.Equal(hmacSHA256(s.realKey, local), p[16:48]) {
		return fmt.Errorf("tuya: the session key answer is not signed with the key: %w", devices.ErrAuth)
	}
	if err := s.send(cmdSessFinish, hmacSHA256(s.realKey, remote)); err != nil {
		return err
	}
	k, err := sessionKey(s.version, s.realKey, local, remote)
	if err != nil {
		return err
	}
	s.key = k
	return nil
}

// decode turns the payload of a device's frame into its JSON object; nil
// for an empty payload (an acknowledgement).
func (s *session) decode(p []byte) (map[string]any, error) {
	if len(p) == 0 {
		return nil, nil
	}
	v := codecVersion(s.version)
	var err error
	switch v {
	case "3.1":
		if bytes.HasPrefix(p, []byte("3.1")) {
			if p, err = open31(s.key, p); err != nil {
				return nil, fmt.Errorf("tuya: %v: %w", err, devices.ErrAuth)
			}
		}
	case "3.4":
		if p, err = decryptECB(s.key, p); err != nil {
			return nil, fmt.Errorf("tuya: %v: %w", err, devices.ErrAuth)
		}
		p = trimHeader(p, s.version, false)
	case "3.5":
		p = trimHeader(p, s.version, false)
	case "3.3":
		p = trimHeader(p, s.version, s.dev22)
		if p, err = decryptECB(s.key, p); err != nil {
			return nil, fmt.Errorf("tuya: %v: %w", err, devices.ErrAuth)
		}
	}
	if (v == "3.3" || v == "3.4") && bytes.Contains(p, []byte("data unvalid")) {
		return nil, errDevice22
	}
	var m map[string]any
	if err := json.Unmarshal(p, &m); err != nil {
		return nil, fmt.Errorf("tuya: not JSON from the device: %w", devices.ErrAuth)
	}
	return m, nil
}

// trimHeader removes the version header from a payload. A device22 may
// send one with another version; tinytuya cuts it when the length is not
// a whole number of blocks.
func trimHeader(p []byte, version string, dev22 bool) []byte {
	h := versionHeader(version)
	switch {
	case bytes.HasPrefix(p, []byte(version)) && len(p) >= len(h):
		return p[len(h):]
	case dev22 && len(p)%16 != 0 && len(p) >= len(h):
		return p[len(h):]
	}
	return p
}

// dpsOf returns the data points of a device's message: "dps", or
// "data"."dps" (3.4 and later).
func dpsOf(m map[string]any) (map[string]any, bool) {
	if d, ok := m["dps"].(map[string]any); ok {
		return d, true
	}
	if data, ok := m["data"].(map[string]any); ok {
		if d, ok := data["dps"].(map[string]any); ok {
			return d, true
		}
	}
	return nil, false
}

// marshal encodes JSON without escaping HTML and without a newline.
func marshal(v any) []byte {
	var b bytes.Buffer
	e := json.NewEncoder(&b)
	e.SetEscapeHTML(false)
	_ = e.Encode(v)
	return bytes.TrimRight(b.Bytes(), "\n")
}

// The payloads, with the fields in tinytuya's order.
type (
	queryPayload struct {
		GwID  string `json:"gwId"`
		DevID string `json:"devId"`
		UID   string `json:"uid"`
		T     string `json:"t"`
	}
	controlPayload struct {
		DevID string         `json:"devId"`
		UID   string         `json:"uid"`
		T     string         `json:"t"`
		DPS   map[string]any `json:"dps"`
	}
	controlNewPayload struct {
		Protocol int            `json:"protocol"`
		T        int64          `json:"t"`
		Data     map[string]any `json:"data"`
	}
)

// queryFrame returns the command and payload that ask for the data points;
// a device22 is asked with CONTROL_NEW naming them (want).
func (s *session) queryFrame(want []string) (uint32, []byte) {
	t := strconv.FormatInt(s.now().Unix(), 10)
	if s.dev22 {
		dps := make(map[string]any, len(want))
		for _, dp := range want {
			dps[dp] = nil
		}
		return cmdControlNew, marshal(controlPayload{DevID: s.id, UID: s.id, T: t, DPS: dps})
	}
	switch codecVersion(s.version) {
	case "3.4", "3.5":
		return cmdDPQueryNew, []byte("{}")
	}
	return cmdDPQuery, marshal(queryPayload{GwID: s.id, DevID: s.id, UID: s.id, T: t})
}

// controlFrame returns the command and payload that set data points.
func (s *session) controlFrame(dps map[string]any) (uint32, []byte) {
	switch codecVersion(s.version) {
	case "3.4", "3.5":
		return cmdControlNew, marshal(controlNewPayload{Protocol: 5, T: s.now().Unix(), Data: map[string]any{"dps": dps}})
	}
	t := strconv.FormatInt(s.now().Unix(), 10)
	return cmdControl, marshal(controlPayload{DevID: s.id, UID: s.id, T: t, DPS: dps})
}

// query asks for the data points; want names them for a device22.
func (s *session) query(want []string) (map[string]any, error) {
	cmd, p := s.queryFrame(want)
	if err := s.send(cmd, p); err != nil {
		return nil, err
	}
	// A device may acknowledge first, or report on its own in between.
	for i := 0; i < 6; i++ {
		f, err := s.receive()
		if err != nil {
			return nil, err
		}
		m, err := s.decode(f.payload)
		if err != nil {
			return nil, err
		}
		if m == nil {
			continue
		}
		if dps, ok := dpsOf(m); ok {
			return dps, nil
		}
	}
	return nil, fmt.Errorf("tuya: no data points from the device: %w", devices.ErrUnreachable)
}

// control sets data points and waits for the device to acknowledge.
func (s *session) control(dps map[string]any) error {
	cmd, p := s.controlFrame(dps)
	if err := s.send(cmd, p); err != nil {
		return err
	}
	for i := 0; i < 4; i++ {
		f, err := s.receive()
		if err != nil {
			return err
		}
		if f.cmd == cmdHeartBeat {
			continue
		}
		if f.ret != 0 {
			if _, err := s.decode(f.payload); err != nil && errors.Is(err, devices.ErrAuth) {
				return err
			}
			return fmt.Errorf("tuya: the device refused the command (code %d)", f.ret)
		}
		if len(f.payload) > 0 {
			if _, err := s.decode(f.payload); err != nil && !errors.Is(err, errDevice22) {
				return err
			}
		}
		return nil
	}
	return fmt.Errorf("tuya: no acknowledgement from the device: %w", devices.ErrUnreachable)
}

// randomBytes is the default nonce source.
func randomBytes(n int) []byte {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return b
}
