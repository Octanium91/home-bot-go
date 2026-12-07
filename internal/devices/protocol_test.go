package devices

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestValidID(t *testing.T) {
	for id, want := range map[string]bool{
		"gate-1": true, "abc": true, "pi4": true, strings.Repeat("a", 32): true,
		"ab": false, strings.Repeat("a", 33): false, "-gate": false, "gate-": false,
		"Gate": false, "gate_1": false, "gate/1": false, "": false, "+": false, "#": false,
	} {
		if got := ValidID(id); got != want {
			t.Errorf("ValidID(%q) = %v, want %v", id, got, want)
		}
	}
}

func TestParseTopic(t *testing.T) {
	id, kind, ok := ParseTopic(Topic("gate-1", KindState))
	if !ok || id != "gate-1" || kind != KindState {
		t.Fatalf("ParseTopic(Topic) = %q %q %v", id, kind, ok)
	}
	for _, topic := range []string{
		"homebot/home/state", "homebot/dev/gate-1", "homebot/dev/gate-1/state/x", "homebot/dev/X/state",
		"other/dev/gate-1/state", "homebot/dev//state",
	} {
		if _, _, ok := ParseTopic(topic); ok {
			t.Errorf("ParseTopic(%q) took it", topic)
		}
	}
}

func TestKeys(t *testing.T) {
	k, err := NewKey()
	if err != nil || len(k) != KeySize {
		t.Fatalf("NewKey = %d bytes, %v", len(k), err)
	}
	back, err := DecodeKey(" " + EncodeKey(k) + "\n")
	if err != nil || !bytes.Equal(back, k) {
		t.Fatalf("DecodeKey(EncodeKey) = %x, %v", back, err)
	}
	if _, err := DecodeKey("c2hvcnQ="); err == nil {
		t.Error("a short key was taken")
	}
	if _, err := DecodeKey("not base64!"); err == nil {
		t.Error("not base64 was taken")
	}
}

func TestSignOpen(t *testing.T) {
	key := bytes.Repeat([]byte{7}, KeySize)
	topic := Topic("gate-1", KindState)
	body := []byte(`{"v":1,"door":"closed"}`)
	payload := Sign(key, topic, body)
	got, ok := Open(key, topic, payload)
	if !ok || !bytes.Equal(got, body) {
		t.Fatalf("Open(Sign) = %q, %v", got, ok)
	}
	// The signature the Python example of DEVICES.md makes: hex of
	// HMAC-SHA256(key, topic + "\n" + body), then "." and the body.
	if sig, _, _ := strings.Cut(string(payload), "."); len(sig) != 64 || strings.ToLower(sig) != sig {
		t.Errorf("signature %q: 64 lowercase hex characters expected", sig)
	}
	other := bytes.Repeat([]byte{8}, KeySize)
	for name, try := range map[string]func() bool{
		"another key":   func() bool { _, ok := Open(other, topic, payload); return ok },
		"another topic": func() bool { _, ok := Open(key, Topic("gate-2", KindState), payload); return ok },
		"another kind":  func() bool { _, ok := Open(key, Topic("gate-1", KindNotify), payload); return ok },
		"a changed body": func() bool {
			_, ok := Open(key, topic, bytes.Replace(payload, []byte("closed"), []byte("open"), 1))
			return ok
		},
		"no signature": func() bool { _, ok := Open(key, topic, body); return ok },
		"empty":        func() bool { _, ok := Open(key, topic, nil); return ok },
	} {
		if try() {
			t.Errorf("%s: opened", name)
		}
	}
	// Upper-case hex is the same signature.
	sig, rest, _ := strings.Cut(string(payload), ".")
	if _, ok := Open(key, topic, []byte(strings.ToUpper(sig)+"."+rest)); !ok {
		t.Error("an upper-case signature was refused")
	}
}

const gateManifest = `{
  "v": 1, "name": "Gate", "model": "ESP32", "fw": "1.2.0",
  "i18n": {"uk": {"name": "Ворота"}},
  "states": [
    {"id": "door", "title": "Door", "type": "enum", "values": ["open", "closed"],
     "i18n": {"uk": {"title": "Стулка", "values": {"open": "відчинено"}}}},
    {"id": "temp", "title": "Temperature", "type": "number", "unit": "°C"}
  ],
  "actions": [
    {"id": "pulse", "title": "Open / close", "confirm": true},
    {"id": "light", "title": "Light", "params": [{"id": "on", "type": "bool"}]},
    {"id": "mode", "title": "Mode", "params": [{"id": "mode", "type": "enum", "values": ["auto", "on", "off"]}]},
    {"id": "hold", "title": "Keep open", "params": [{"id": "minutes", "title": "Minutes", "type": "number", "min": 1, "max": 120, "step": 1}]},
    {"id": "say", "title": "Say", "params": [{"id": "text", "type": "text", "max_len": 10}]},
    {"id": "free", "title": "Free text", "params": [{"id": "text", "type": "text"}]}
  ],
  "notifications": [
    {"id": "left_open", "title": "Left open", "level": "important"},
    {"id": "opened", "title": "Opened", "level": "info"}
  ]
}`

func TestParseManifest(t *testing.T) {
	m, err := ParseManifest([]byte(gateManifest))
	if err != nil {
		t.Fatalf("ParseManifest: %v", err)
	}
	if m.NameIn("uk") != "Ворота" || m.NameIn("ru") != "Gate" {
		t.Errorf("names: %q / %q", m.NameIn("uk"), m.NameIn("ru"))
	}
	if d := &m.States[0]; d.TitleIn("uk") != "Стулка" || d.ValueIn("uk", "open") != "відчинено" || d.ValueIn("uk", "closed") != "closed" {
		t.Errorf("state texts: %q %q %q", d.TitleIn("uk"), d.ValueIn("uk", "open"), d.ValueIn("uk", "closed"))
	}
	say, _ := m.Action("say")
	if say.Params[0].MaxLen != 10 {
		t.Errorf("max_len = %d", say.Params[0].MaxLen)
	}
	free, _ := m.Action("free")
	if free.Params[0].MaxLen != MaxText {
		t.Errorf("the default max_len = %d, want %d", free.Params[0].MaxLen, MaxText)
	}
	if hold, _ := m.Action("hold"); hold.Params[0].TitleIn("en") != "Minutes" {
		t.Errorf("param title %q", hold.Params[0].TitleIn("en"))
	}
	if light, _ := m.Action("light"); light.Params[0].TitleIn("en") != "on" {
		t.Errorf("a param without a title is shown as %q, want its id", light.Params[0].TitleIn("en"))
	}
	if _, ok := m.Notification("left_open"); !ok {
		t.Error("no left_open")
	}
	if _, ok := m.Action("nope"); ok {
		t.Error("an unknown action found")
	}
}

func TestParseManifestRefuses(t *testing.T) {
	cases := map[string]string{
		"not json":                       `{`,
		"another version":                `{"v": 2, "name": "X"}`,
		"no name":                        `{"v": 1}`,
		"a bad state id":                 `{"v": 1, "name": "X", "states": [{"id": "Door", "title": "D", "type": "bool"}]}`,
		"a state twice":                  `{"v": 1, "name": "X", "states": [{"id": "d", "title": "D", "type": "bool"}, {"id": "d", "title": "D", "type": "bool"}]}`,
		"a state type":                   `{"v": 1, "name": "X", "states": [{"id": "d", "title": "D", "type": "colour"}]}`,
		"an enum, no list":               `{"v": 1, "name": "X", "states": [{"id": "d", "title": "D", "type": "enum"}]}`,
		"no action title":                `{"v": 1, "name": "X", "actions": [{"id": "a"}]}`,
		"a number, no max":               `{"v": 1, "name": "X", "actions": [{"id": "a", "title": "A", "params": [{"id": "n", "type": "number", "min": 0, "step": 1}]}]}`,
		"a zero step":                    `{"v": 1, "name": "X", "actions": [{"id": "a", "title": "A", "params": [{"id": "n", "type": "number", "min": 0, "max": 1, "step": 0}]}]}`,
		"a long max_len":                 `{"v": 1, "name": "X", "actions": [{"id": "a", "title": "A", "params": [{"id": "t", "type": "text", "max_len": 201}]}]}`,
		"five params":                    `{"v": 1, "name": "X", "actions": [{"id": "a", "title": "A", "params": [{"id": "a", "type": "bool"}, {"id": "b", "type": "bool"}, {"id": "c", "type": "bool"}, {"id": "d", "type": "bool"}, {"id": "e", "type": "bool"}]}]}`,
		"a level":                        `{"v": 1, "name": "X", "notifications": [{"id": "n", "title": "N", "level": "urgent"}]}`,
		"too big":                        `{"v": 1, "name": "` + strings.Repeat("x", MaxManifestBytes) + `"}`,
		"a reserved id":                  `{"v": 1, "name": "X", "actions": [{"id": "_ping", "title": "Ping"}]}`,
		"a long translation":             `{"v": 1, "name": "X", "i18n": {"uk": {"name": "` + strings.Repeat("я", 65) + `"}}}`,
		"a long param title translation": `{"v": 1, "name": "X", "actions": [{"id": "a", "title": "A", "params": [{"id": "b", "type": "bool", "i18n": {"ru": {"title": "` + strings.Repeat("я", 65) + `"}}}]}]}`,
		"a long value translation":       `{"v": 1, "name": "X", "states": [{"id": "d", "title": "D", "type": "enum", "values": ["a"], "i18n": {"uk": {"values": {"a": "` + strings.Repeat("я", 33) + `"}}}}]}`,
	}
	for name, body := range cases {
		if _, err := ParseManifest([]byte(body)); !errors.Is(err, ErrManifest) {
			t.Errorf("%s: err = %v, want ErrManifest", name, err)
		}
	}
}

func TestCheckParams(t *testing.T) {
	m, err := ParseManifest([]byte(gateManifest))
	if err != nil {
		t.Fatal(err)
	}
	act := func(id string) *ActionDef { a, _ := m.Action(id); return a }
	good := []struct {
		action string
		in     map[string]any
		want   any
	}{
		{"pulse", map[string]any{}, nil},
		{"light", map[string]any{"on": true}, true},
		{"mode", map[string]any{"mode": "off"}, "off"},
		{"hold", map[string]any{"minutes": float64(15)}, float64(15)},
		{"hold", map[string]any{"minutes": 120}, float64(120)},
		{"say", map[string]any{"text": " hello\nthere world "}, "hello the…"},
	}
	for _, c := range good {
		out, err := act(c.action).CheckParams(c.in)
		if err != nil {
			t.Errorf("%s %v: %v", c.action, c.in, err)
			continue
		}
		for _, v := range out {
			if v != c.want {
				t.Errorf("%s %v: %v, want %v", c.action, c.in, v, c.want)
			}
		}
	}
	bad := []struct {
		action string
		in     map[string]any
	}{
		{"pulse", map[string]any{"extra": 1}},
		{"light", map[string]any{}},
		{"light", map[string]any{"on": "yes"}},
		{"mode", map[string]any{"mode": "turbo"}},
		{"hold", map[string]any{"minutes": float64(0)}},
		{"hold", map[string]any{"minutes": float64(121)}},
		{"hold", map[string]any{"minutes": 1.5}},
		{"say", map[string]any{"text": "   "}},
	}
	for _, c := range bad {
		if _, err := act(c.action).CheckParams(c.in); !errors.Is(err, ErrParam) {
			t.Errorf("%s %v: err = %v, want ErrParam", c.action, c.in, err)
		}
	}
}

func TestClean(t *testing.T) {
	if got := Clean("a\x00b\x1b[31m  c\n\td", 50); got != "ab[31m c d" {
		t.Errorf("Clean = %q", got)
	}
	if got := Clean("abcdef", 4); got != "abc…" {
		t.Errorf("Clean(4) = %q", got)
	}
	if got := Clean("абвгд", 3); got != "аб…" {
		t.Errorf("Clean of runes = %q", got)
	}
}

func TestBroker(t *testing.T) {
	b, err := ParseBroker("mqtt://homebot:p%40ss@192.168.1.10")
	if err != nil {
		t.Fatal(err)
	}
	if b.Server != "tcp://192.168.1.10:1883" || b.User != "homebot" || b.Password != "p@ss" || b.Name() != "homebot@192.168.1.10:1883" {
		t.Errorf("broker = %+v, name %q", b, b.Name())
	}
	b, err = ParseBroker("mqtts://mqtt.local:9999/")
	if err != nil || b.Server != "ssl://mqtt.local:9999" || b.Name() != "mqtt.local:9999" {
		t.Errorf("mqtts = %+v, %v", b, err)
	}
	for _, s := range []string{"", "mqtt://", "http://host", "host:1883", "mqtt://host/path", "mqtt://host?x=1"} {
		if _, err := ParseBroker(s); err == nil {
			t.Errorf("ParseBroker(%q) took it", s)
		}
	}
}

// TestSignVector is the example of docs/DEVICES.md §10, for firmware to
// check its signature against.
func TestSignVector(t *testing.T) {
	key, err := DecodeKey("AAECAwQFBgcICQoLDA0ODxAREhMUFRYXGBkaGxwdHh8=")
	if err != nil {
		t.Fatal(err)
	}
	body := `{"v":1,"door":"closed"}`
	got := string(Sign(key, "homebot/dev/gate-1/state", []byte(body)))
	if want := "634467c65d59b03ec6e78860728189b3f872ca8bd5f1e2a751cddbc28c24966f." + body; got != want {
		t.Errorf("Sign = %s, want %s", got, want)
	}
}

// TestExampleManifests: the manifests of the examples in examples/ are
// ones the bot takes.
func TestExampleManifests(t *testing.T) {
	files, err := filepath.Glob("../../examples/*/*.ino")
	if err != nil || len(files) == 0 {
		t.Fatalf("no examples: %v", err)
	}
	for _, f := range files {
		src, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		_, rest, ok := strings.Cut(string(src), `MANIFEST[] = R"json(`)
		body, _, ok2 := strings.Cut(rest, `)json"`)
		if !ok || !ok2 {
			t.Errorf("%s: no MANIFEST", f)
			continue
		}
		m, err := ParseManifest([]byte(body))
		if err != nil {
			t.Errorf("%s: %v", f, err)
			continue
		}
		if len(body) > 3000 {
			t.Errorf("%s: the manifest is %d bytes, more than the sketch's buffer takes with room", f, len(body))
		}
		if len(m.Actions) == 0 {
			t.Errorf("%s: no actions", f)
		}
	}
}
