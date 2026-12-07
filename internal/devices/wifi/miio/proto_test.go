package miio

import (
	"bytes"
	"encoding/hex"
	"testing"
)

// The vectors were made with python-miio 0.5.12 (Message.build and
// Utils.encrypt) for the token, device id, stamp and payloads below;
// Message.build ends the JSON with a zero byte.
const (
	vecToken   = "00112233445566778899aabbccddeeff"
	vecDID     = 0x0123abcd
	vecStamp   = 1700000123
	vecKey     = "6e8311168ee16d6aa1aa48c64145003c"
	vecIV      = "6f434fa9acd75da73e5fb999f641cda2"
	vecPayload = `{"id": 42, "method": "get_properties", "params": [{"did": "19114957", "siid": 2, "piid": 1}]}`
	vecRequest = "21310080000000000123abcd6553f17b14c69748417fd2446a855b725cd5ea8e679569e4e919cfa5b1eb0d3aef4aff9f2b1f6843dd55e5d923d7862fa906dafad219853df4181d4d7730597b936fd7eacbd74b9dcd2dd8639e65ce9a84af9ff93b7c6c6dfee717b14d77398d9aac7b092ceff4dffa90ce64f835bdf51daa535c"
	vecReply   = "21310080000000000123abcd6553f17b600f84f84a2d9ee6502885f152202bcb2c66a65a0b948d4571cc5228497fe73718c6213bf6587e8d26c2bf007014743ae290f3430f5e00ae87645c310ed67254cd96cc9a3c64baf54c410515dbb854f2f1410dd526d89d9438fdbf3c301fd85369f8f721b53df39a2f59adef5879277b"
	vecReplyJS = `{"id": 42, "result": [{"did": "19114957", "siid": 2, "piid": 1, "code": 0, "value": true}]}`
	vecInfo    = `{"id": 1, "method": "miIO.info", "params": []}`
	vecInfoEnc = "2a36b2b7afa85bd6a9f1ed82b485a3d6c2c13a12855c97fc9a0bd7be55469c61f1896962a486a10f317d19f8bfce061f"
)

func mustHex(t *testing.T, s string) []byte {
	t.Helper()
	b, err := hex.DecodeString(s)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestKeys(t *testing.T) {
	k, err := parseToken(vecToken)
	if err != nil {
		t.Fatal(err)
	}
	if hex.EncodeToString(k.key[:]) != vecKey || hex.EncodeToString(k.iv[:]) != vecIV {
		t.Fatalf("key %x iv %x", k.key, k.iv)
	}
	for _, bad := range []string{"", "0011", vecToken + "00", "zz112233445566778899aabbccddeeff"} {
		if _, err := parseToken(bad); err == nil {
			t.Errorf("token %q taken", bad)
		}
	}
}

func TestPackMatchesPythonMiio(t *testing.T) {
	k, _ := parseToken(vecToken)
	tests := []struct {
		name, payload, packet string
	}{
		{"request", vecPayload, vecRequest},
		{"reply", vecReplyJS, vecReply},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := k.pack(vecDID, vecStamp, []byte(tt.payload+"\x00"))
			if hex.EncodeToString(got) != tt.packet {
				t.Fatalf("packet\n got %x\nwant %s", got, tt.packet)
			}
			h, plain, err := k.unpack(mustHex(t, tt.packet))
			if err != nil {
				t.Fatal(err)
			}
			if h.DID != vecDID || h.Stamp != vecStamp || string(plain) != tt.payload {
				t.Fatalf("header %+v payload %s", h, plain)
			}
		})
	}
	if got := hex.EncodeToString(k.encrypt([]byte(vecInfo))); got != vecInfoEnc {
		t.Fatalf("encrypt %s", got)
	}
}

func TestUnpackRefuses(t *testing.T) {
	k, _ := parseToken(vecToken)
	other, _ := parseToken("ffeeddccbbaa99887766554433221100")
	p := mustHex(t, vecRequest)
	if _, _, err := other.unpack(p); err != errChecksum {
		t.Fatalf("another token: %v", err)
	}
	broken := bytes.Clone(p)
	broken[40] ^= 1
	if _, _, err := k.unpack(broken); err != errChecksum {
		t.Fatalf("a changed byte: %v", err)
	}
	if _, _, err := k.unpack(p[:len(p)-1]); err == nil {
		t.Fatal("a short packet taken")
	}
	// Zero bytes after the JSON are dropped.
	h, plain, err := k.unpack(k.pack(1, 2, []byte(`{"id":1}`+"\x00")))
	if err != nil || string(plain) != `{"id":1}` || h.DID != 1 {
		t.Fatalf("%v %q", err, plain)
	}
}

func TestHello(t *testing.T) {
	if hex.EncodeToString(hello) != "21310020"+hex.EncodeToString(bytes.Repeat([]byte{0xff}, 28)) {
		t.Fatalf("hello %x", hello)
	}
	if !isHello(hello) {
		t.Fatal("hello is not a hello")
	}
}
