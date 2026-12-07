package telegram

import (
	"context"
	"strings"
	"testing"

	"github.com/Octanium91/home-bot-go/internal/devices"
)

// fakeWiFi is a home network with a few Wi-Fi devices.
type fakeWiFi struct {
	found   []devices.Found
	scans   int
	probed  []string
	imports []devices.Import
}

func (f *fakeWiFi) Scan(context.Context) ([]devices.Found, error) {
	f.scans++
	return f.found, nil
}

func (f *fakeWiFi) Probe(_ context.Context, brand, addr string) (devices.Found, error) {
	f.probed = append(f.probed, brand+"@"+addr)
	if addr != "192.168.1.9" {
		return devices.Found{}, devices.ErrNotThis
	}
	return devices.Found{Brand: brand, ID: "probed-1", Addr: addr, Model: "Plus 1PM"}, nil
}

func (f *fakeWiFi) TuyaFile(data []byte) ([]devices.Import, error) {
	if !strings.HasPrefix(strings.TrimSpace(string(data)), "[") {
		return nil, devices.ErrNotThis
	}
	return f.imports, nil
}

func withWiFi(t *testing.T, tb *testBot) (*fakeHub, *fakeWiFi) {
	t.Helper()
	h := withDevices(t, tb)
	w := &fakeWiFi{found: []devices.Found{
		{Brand: devices.BrandTuya, ID: "bf0011", Addr: "192.168.1.20", Model: "plug-pk", Version: "3.4", Need: devices.NeedKey},
		{Brand: devices.BrandXiaomi, ID: "12345", Addr: "192.168.1.21", Model: "chuangmi.plug.m3", Need: devices.NeedToken},
		{Brand: devices.BrandShelly, ID: "shellyplus1-a1", Addr: "192.168.1.22", Model: "SNSW-001X16EU"},
		{Brand: devices.BrandSonoff, ID: "1000ab", Addr: "192.168.1.23:8081", Need: devices.NeedUnsupported, Why: devices.WhySonoffStock},
		{Brand: devices.BrandMatter, ID: "ABCD-1", Addr: "192.168.1.24:5540", Name: "Lamp", Need: devices.NeedUnsupported, Why: devices.WhyMatter},
	}}
	tb.deps.WiFi = w
	return h, w
}

// TestWiFiScan: the search tells which device is which and what each
// needs; one that needs nothing is added with a tap, a Tuya one with its
// key, a Xiaomi one with its token (a refused one may be typed again).
func TestWiFiScan(t *testing.T) {
	tb := newTestBot(t)
	onboardWithoutInverter(t, tb)
	h, w := withWiFi(t, tb)

	tb.text(t, "/devices")
	list := tb.expectLast(t, "📡 Devices")
	tb.press(t, list.messageID, cbDevices+"add")
	menu := tb.expectLast(t, "Find on the network")
	if !menu.hasButton(cbWiFi+"scan") || !menu.hasButton(cbWiFi+"tuya") || !menu.hasButton(cbWiFi+"mqtt") {
		t.Fatalf("menu buttons %+v", menu)
	}
	tb.press(t, list.messageID, cbWiFi+"scan")
	found := tb.expectLast(t, "Found on the network: 5")
	if w.scans != 1 || len(h.seen) != 5 {
		t.Errorf("scans %d, seen %d", w.scans, len(h.seen))
	}
	for _, label := range []string{"🔑 Tuya · plug-pk · 192.168.1.20", "🔑 Xiaomi · chuangmi.plug.m3", "➕ Shelly", "ℹ️ Sonoff", "ℹ️ Matter · Lamp · 192.168.1.24"} {
		if !strings.Contains(buttonTexts(found), label) {
			t.Errorf("no button %q in %s", label, buttonTexts(found))
		}
	}

	// Shelly: nothing needed.
	tb.press(t, list.messageID, cbWiFi+"f:2")
	tb.expectLast(t, "It needs nothing")
	tb.press(t, list.messageID, cbWiFi+"a:2")
	tb.expectLast(t, "is added")
	if len(h.wifiAdded) != 1 || h.wifiAdded[0].Brand != devices.BrandShelly || h.wifiAdded[0].Addr != "192.168.1.22" {
		t.Fatalf("added %+v", h.wifiAdded)
	}
	tb.press(t, list.messageID, cbWiFi+"list")
	if again := tb.expectLast(t, "Found on the network"); !strings.Contains(buttonTexts(again), "✅ Shelly") {
		t.Errorf("not marked added: %s", buttonTexts(again))
	}

	// Matter and a stock Sonoff are explained, not added.
	tb.press(t, list.messageID, cbWiFi+"f:4")
	if m := tb.expectLast(t, "cannot control them yet"); m.hasButton(cbWiFi+"a:4") || m.hasButton(cbWiFi+"k:4") {
		t.Error("Matter offered to be added")
	}
	tb.press(t, list.messageID, cbWiFi+"f:3")
	tb.expectLast(t, "DIY mode")
	tb.press(t, list.messageID, cbWiFi+"a:3")
	if len(h.wifiAdded) != 1 {
		t.Error("a device that cannot be controlled was added")
	}

	// Tuya: how to get the key, then the key.
	tb.press(t, list.messageID, cbWiFi+"f:0")
	tb.expectLast(t, "python -m tinytuya wizard")
	tb.press(t, list.messageID, cbWiFi+"k:0")
	tb.expectLast(t, "local key of the device: 16 characters")
	tb.text(t, "short")
	tb.expectLast(t, "A local key is 16 characters")
	tb.text(t, "0123456789abcdef")
	tb.expectLast(t, "is added")
	if len(h.wifiAdded) != 2 || h.wifiAdded[1].Brand != devices.BrandTuya || h.wifiAdded[1].Version != "3.4" || h.secrets[102] != "0123456789abcdef" {
		t.Fatalf("added %+v, secrets %v", h.wifiAdded, h.secrets)
	}

	// Xiaomi: a refused token may be typed again.
	tb.press(t, list.messageID, cbWiFi+"k:1")
	tb.expectLast(t, "32 hex digits")
	h.addErr = devices.ErrAuth
	tb.text(t, "00112233445566778899AABBCCDDEEFF")
	tb.expectLast(t, "does not answer with this token")
	if tb.state(t) != string(stWiFiSecret) {
		t.Fatalf("state %q after a refused token", tb.state(t))
	}
	h.addErr = nil
	tb.text(t, "00112233445566778899AABBCCDDEEFF")
	tb.expectLast(t, "is added")
	if h.secrets[103] != "00112233445566778899aabbccddeeff" {
		t.Errorf("token %q", h.secrets[103])
	}
}

// TestWiFiTuyaFileAndAddress: devices.json adds the Tuya devices found on
// the network and renews the key of one added already; an address the
// owner types is checked with the brand's driver; a Wi-Fi device's key is
// changed from its manage screen.
func TestWiFiTuyaFileAndAddress(t *testing.T) {
	tb := newTestBot(t)
	onboardWithoutInverter(t, tb)
	h, w := withWiFi(t, tb)
	w.imports = []devices.Import{
		{Found: devices.Found{Brand: devices.BrandTuya, ID: "bf0011", Name: "Kettle plug"}, Secret: "aaaaaaaaaaaaaaaa"},
		{Found: devices.Found{Brand: devices.BrandTuya, ID: "bf0099", Name: "Garage"}, Secret: "bbbbbbbbbbbbbbbb"},
	}

	tb.text(t, "/devices")
	list := tb.expectLast(t, "📡 Devices")
	tb.press(t, list.messageID, cbWiFi+"tuya")
	tb.expectLast(t, "Send devices.json")
	tb.text(t, "not json")
	tb.expectLast(t, "This is not a devices.json")
	tb.text(t, `[{"id":"bf0011"}]`)
	done := tb.expectLast(t, "devices.json is taken")
	if !strings.Contains(done.text, "Added: Kettle plug") || !strings.Contains(done.text, "Not found on the network") || !strings.Contains(done.text, "Garage") {
		t.Errorf("summary %q", done.text)
	}
	if len(h.wifiAdded) != 1 || h.wifiAdded[0].Addr != "192.168.1.20" || h.wifiAdded[0].Version != "3.4" {
		t.Fatalf("added %+v", h.wifiAdded)
	}
	// Sent again after the plug was paired anew: its key is renewed.
	w.imports[0].Secret = "cccccccccccccccc"
	tb.press(t, list.messageID, cbWiFi+"tuya")
	tb.text(t, `[{"id":"bf0011"}]`)
	tb.expectLast(t, "New key: Kettle plug")
	if h.secrets[101] != "cccccccccccccccc" || len(h.wifiAdded) != 1 {
		t.Errorf("secrets %v, added %d", h.secrets, len(h.wifiAdded))
	}

	// By address.
	tb.press(t, list.messageID, cbWiFi+"addr")
	tb.expectLast(t, "Which brand")
	tb.press(t, list.messageID, cbWiFi+"pb:"+devices.BrandShelly)
	tb.expectLast(t, "IP address of the Shelly device")
	tb.text(t, "not an address!")
	tb.expectLast(t, "That is not an IP address")
	tb.text(t, "192.168.1.8")
	tb.expectLast(t, "No Shelly device answered at 192.168.1.8")
	tb.text(t, "192.168.1.9")
	card := tb.expectLast(t, "Plus 1PM")
	if !card.hasButton(cbWiFi + "a:0") {
		t.Fatalf("probed device card %+v", card)
	}

	// The key of a Wi-Fi device of the home.
	tb.press(t, list.messageID, cbDevices+"m:101")
	manage := tb.expectLast(t, "tuya-bf0011")
	if !manage.hasButton(cbWiFi + "sec:101") {
		t.Fatalf("no key button: %+v", manage)
	}
	tb.press(t, list.messageID, cbWiFi+"sec:101")
	tb.expectLast(t, "local key of the device")
	tb.text(t, "dddddddddddddddd")
	tb.expectLast(t, "has its new key")
	if h.secrets[101] != "dddddddddddddddd" {
		t.Errorf("secret %q", h.secrets[101])
	}
}

func buttonTexts(m sentMessage) string { return strings.Join(m.inlineButtons(), " | ") }
