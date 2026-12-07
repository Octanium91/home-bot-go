package tuya

import (
	"bufio"
	"bytes"
	"encoding/hex"
	"errors"
	"net"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/Octanium91/home-bot-go/internal/devices"
)

func unhex(t *testing.T, name string) []byte {
	t.Helper()
	s, ok := vectors[name]
	if !ok {
		t.Fatalf("no vector %q", name)
	}
	b, err := hex.DecodeString(s)
	if err != nil {
		t.Fatalf("vector %q: %v", name, err)
	}
	return b
}

// fixedNonces gives the nonces tinytuya drew for the vectors: the local
// nonce, and GCM nonces of 0xa1, 0xa2, ... in turn.
func fixedNonces() func(int) []byte {
	next := byte(0xa1)
	return func(n int) []byte {
		if n == 16 {
			return []byte(vecLocal)
		}
		b := bytes.Repeat([]byte{next}, n)
		next++
		return b
	}
}

func vecSession(conn net.Conn, version string) *session {
	s := &session{
		version: version, id: vecID, realKey: []byte(vecKey), key: []byte(vecKey), seq: 1,
		now: func() time.Time { return time.Unix(vecTime, 0) }, nonce: fixedNonces(),
	}
	if conn != nil {
		s.conn, s.r = conn, bufio.NewReader(conn)
	}
	return s
}

func TestEncode3x(t *testing.T) {
	for _, v := range []string{"3.1", "3.3"} {
		t.Run(v, func(t *testing.T) {
			s := vecSession(nil, v)
			cmd, p := s.queryFrame(nil)
			got, err := s.encode(cmd, p)
			if err != nil || !bytes.Equal(got, unhex(t, v+"_query")) {
				t.Errorf("query = %x, %v", got, err)
			}
			cmd, p = s.controlFrame(map[string]any{"1": true, "2": 50})
			if got, err = s.encode(cmd, p); err != nil || !bytes.Equal(got, unhex(t, v+"_control")) {
				t.Errorf("control = %x, %v", got, err)
			}
			s.dev22 = true
			cmd, p = s.queryFrame([]string{"1", "2"})
			if got, err = s.encode(cmd, p); err != nil || !bytes.Equal(got, unhex(t, v+"_device22_query")) {
				t.Errorf("device22 query = %x, %v", got, err)
			}
		})
	}
}

// TestNegotiate runs the session key negotiation of 3.4 and 3.5 against
// tinytuya's frames, then the query and the control with the session key.
func TestNegotiate(t *testing.T) {
	for _, v := range []string{"3.4", "3.5"} {
		t.Run(v, func(t *testing.T) {
			client, dev := net.Pipe()
			defer client.Close()
			defer dev.Close()
			sent := make(chan []byte, 8)
			go func() {
				r := bufio.NewReader(dev)
				for i := 0; ; i++ {
					b, err := readFrame(r)
					if err != nil {
						close(sent)
						return
					}
					sent <- b
					if i == 0 {
						_, _ = dev.Write(unhex(t, v+"_neg_resp"))
					}
				}
			}()
			s := vecSession(client, v)
			if err := s.negotiate(); err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(s.key, unhex(t, v+"_session_key")) {
				t.Errorf("session key = %x", s.key)
			}
			cmd, p := s.queryFrame(nil)
			if err := s.send(cmd, p); err != nil {
				t.Fatal(err)
			}
			cmd, p = s.controlFrame(map[string]any{"1": true, "2": 50})
			if err := s.send(cmd, p); err != nil {
				t.Fatal(err)
			}
			for _, name := range []string{"_neg_start", "_neg_finish", "_query", "_control"} {
				if got := <-sent; !bytes.Equal(got, unhex(t, v+name)) {
					t.Errorf("%s = %x", name, got)
				}
			}
		})
	}
}

func TestSessionKey(t *testing.T) {
	for _, v := range []string{"3.4", "3.5"} {
		got, err := sessionKey(v, []byte(vecKey), []byte(vecLocal), []byte("fedcba9876543210"))
		if err != nil || !bytes.Equal(got, unhex(t, v+"_session_key")) {
			t.Errorf("%s: %x, %v", v, got, err)
		}
	}
}

// TestDecode reads the device's frames tinytuya made.
func TestDecode(t *testing.T) {
	want := map[string]any{"1": true, "2": float64(50)}
	for _, name := range []string{"3.3_resp", "3.3_status", "3.4_resp", "3.4_status", "3.5_resp", "3.5_status"} {
		t.Run(name, func(t *testing.T) {
			v := name[:3]
			s := vecSession(nil, v)
			if v != "3.3" {
				s.key = unhex(t, v+"_session_key")
			}
			s.r = bufio.NewReader(bytes.NewReader(append([]byte("junk"), unhex(t, name)...)))
			f, err := s.receive()
			if err != nil {
				t.Fatal(err)
			}
			m, err := s.decode(f.payload)
			if err != nil {
				t.Fatal(err)
			}
			dps, ok := dpsOf(m)
			if !ok || !reflect.DeepEqual(dps, want) {
				t.Errorf("dps = %v", m)
			}
		})
	}
}

// TestDecodeWrongKey: a frame read with another key is ErrAuth.
func TestDecodeWrongKey(t *testing.T) {
	for _, name := range []string{"3.3_resp", "3.4_resp", "3.5_resp"} {
		t.Run(name, func(t *testing.T) {
			s := vecSession(nil, name[:3])
			s.key = []byte("0000000000000000")
			s.r = bufio.NewReader(bytes.NewReader(unhex(t, name)))
			f, err := s.receive()
			if err == nil {
				_, err = s.decode(f.payload)
			}
			if !errors.Is(err, devices.ErrAuth) {
				t.Errorf("err = %v", err)
			}
		})
	}
}

func TestBeacons(t *testing.T) {
	for _, c := range []struct{ name, version string }{
		{"beacon31", "3.1"}, {"beacon33", "3.3"}, {"beacon35", "3.5"},
	} {
		t.Run(c.name, func(t *testing.T) {
			b, err := decodeBeacon(unhex(t, c.name))
			if err != nil {
				t.Fatal(err)
			}
			f, ok := b.found("192.168.1.99")
			want := devices.Found{Brand: devices.BrandTuya, ID: vecID, Addr: "192.168.1.50",
				Model: "keyabcdefghijklm", Version: c.version, Need: devices.NeedKey}
			if !ok || !reflect.DeepEqual(f, want) {
				t.Errorf("found = %+v", f)
			}
		})
	}
	// A bare encrypted beacon without a frame.
	enc, _ := encryptECB(udpKey, []byte(strings.Replace(vecBeacon, `"3.3"`, `"3.6"`, 1)), true)
	b, err := decodeBeacon(enc)
	if err != nil {
		t.Fatal(err)
	}
	f, _ := b.found("")
	if f.Need != devices.NeedUnsupported || f.Why != devices.WhyTuyaProtocol {
		t.Errorf("3.6: %+v", f)
	}
	// An app's request is not a device.
	req, _ := decodeBeacon(unhex(t, "discovery_req"))
	if _, ok := req.found("192.168.1.10"); ok || req.From != "app" {
		t.Errorf("app request taken for a device: %+v", req)
	}
}

func TestUDPKeyAndRequest(t *testing.T) {
	if !bytes.Equal(udpKey, unhex(t, "udpkey")) {
		t.Errorf("udp key = %x", udpKey)
	}
	got, err := discoveryRequest("192.168.1.10", bytes.Repeat([]byte{0xe1}, 12))
	if err != nil || !bytes.Equal(got, unhex(t, "discovery_req")) {
		t.Errorf("request = %x, %v", got, err)
	}
}

func TestReadFrameResync(t *testing.T) {
	f := unhex(t, "3.3_resp")
	in := append([]byte{0, 0, 0x55, 0, 0, 0, 0x66}, f...)
	got, err := readFrame(bufio.NewReader(bytes.NewReader(in)))
	if err != nil || !bytes.Equal(got, f) {
		t.Errorf("frame = %x, %v", got, err)
	}
	bad := bytes.Clone(f)
	bad[20] ^= 1
	if _, err := unpack(bad, nil, retAlways); !errors.Is(err, errChecksum) {
		t.Errorf("a flipped bit: %v", err)
	}
}
