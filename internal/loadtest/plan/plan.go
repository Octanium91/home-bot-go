//go:build loadtest

// Package plan is the fleet of the load test (docs/LOADTEST.md, 1 and 5):
// who exists, at which address, with which key and behaviour. It is the
// one source of truth the simulators, the seeding and the checks read; a
// scale of 1 is the full fleet, smaller scales the smoke run.
package plan

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"math"

	"github.com/Octanium91/home-bot-go/internal/devices"
	"github.com/Octanium91/home-bot-go/internal/domain"
	"github.com/Octanium91/home-bot-go/internal/inverter/deye"
	"github.com/Octanium91/home-bot-go/internal/loadtest/siminv"
)

// The people (Telegram ids; the chat of each is its id).
const (
	Owner  int64 = 7000001
	Helper int64 = 7000002
	Viewer int64 = 7000003
)

// Address plan: each simulated device has its own loopback address on its
// brand's port, 127.<brand>.<hi>.<lo>.
const (
	octetTuya     = 10
	octetXiaomi   = 11
	octetShelly   = 12
	octetTasmota  = 13
	octetYeelight = 14
	octetSonoff   = 15
	octetInverter = 20
	// ScanNet is the network the search looks at (5.6); the responder and
	// the sample devices of every brand live in it.
	ScanNet       = "127.77.0.0/24"
	ResponderHost = "127.77.0.1"
)

// Inverter is one simulated inverter.
type Inverter struct {
	Spec siminv.Spec
	Mode domain.InverterMode
	// Chat: added through the wizard instead of seeded (not used: see
	// docs/LOADTEST.md 12; the wizard's search sends the Solarman UDP
	// broadcast to the real network).
	Chat bool
}

// WiFi is one simulated Wi-Fi device.
type WiFi struct {
	Name    string
	Brand   string
	Host    string
	Variant string // the brand's variant (Tuya: kind; Xiaomi: model; ...)
	Version string // Tuya protocol version
	Secret  string
	MakerID string // Tuya gwId, Xiaomi did, Shelly/other id basis
	DID     uint32
	// Changing: something changes on every read (half of them).
	Changing bool
	// Chat: added through the chat (by address, or the Tuya devices.json
	// import) instead of seeded.
	Chat bool
	// Sample: lives in ScanNet for the network search only (not added).
	Sample bool
}

// MQTT is one own device.
type MQTT struct {
	ID    string
	Class string // simmqtt.Class
	Bad   string // simmqtt.Bad
}

// Fleet is everything of one run.
type Fleet struct {
	Scale     float64
	Inverters []Inverter
	WiFi      []WiFi
	MQTT      []MQTT
	// Matter is the number of Matter devices the search should find.
	Matter int
}

// n scales a count, keeping at least min.
func n(full int, scale float64, least int) int {
	return max(least, int(math.Round(float64(full)*scale)))
}

func hostOf(octet, i int) string {
	return fmt.Sprintf("127.%d.%d.%d", octet, i/250, i%250+1)
}

func hexOf(s string, n int) string {
	h := sha256.Sum256([]byte(s))
	return hex.EncodeToString(h[:])[:n]
}

// TuyaKey is the local key of a Tuya device (16 printable characters).
func TuyaKey(name string) string { return hexOf("key/"+name, 16) }

// XiaomiToken is the token of a Xiaomi device (32 hex digits).
func XiaomiToken(name string) string { return hexOf("token/"+name, 32) }

// Build makes the fleet at scale (1 = section 1 of the design).
func Build(scale float64) *Fleet {
	f := &Fleet{Scale: scale}

	// Inverters (5.2): backup first, so the first inverter of the home (the
	// lowest id) is a backup one.
	profilesBackup := []string{deye.ProfileSinglePhase.Name, deye.ProfileSinglePhase.Name, deye.ProfileSinglePhase.Name,
		deye.ProfileSinglePhase.Name, deye.ProfileSinglePhase.Name, deye.ProfileSinglePhase.Name,
		deye.ProfileThreePhase.Name, deye.ProfileThreePhase.Name, deye.ProfileThreePhase.Name, deye.ProfileThreePhase.Name}
	profilesSolar := []string{deye.ProfileSinglePhase.Name, deye.ProfileThreePhase.Name, deye.ProfileThreePhaseHV.Name,
		deye.ProfileSinglePhase.Name, deye.ProfileThreePhase.Name, deye.ProfileSinglePhase.Name, deye.ProfileThreePhase.Name,
		deye.ProfileSinglePhase.Name, deye.ProfileThreePhase.Name, deye.ProfileThreePhaseHV.Name}
	nb, ns := n(10, scale, 2), n(10, scale, 2)
	idx := 0
	addInv := func(name string, g siminv.Group, profile string, i int, mode domain.InverterMode) {
		tr := domain.ProtocolModbusTCP
		if i%2 == 1 {
			tr = domain.ProtocolSolarmanV5
		}
		if g == siminv.GroupForeign {
			tr = domain.ProtocolModbusTCP
		}
		port := 502
		if tr == domain.ProtocolSolarmanV5 {
			port = 8899
		}
		sp := siminv.Spec{Name: name, Group: g, Profile: profile, Transport: tr,
			Serial: fmt.Sprintf("LT%08d", 1000+idx), Addr: fmt.Sprintf("%s:%d", hostOf(octetInverter, idx), port),
			DayLength: 40 * 60e9, DayPhase: 0.35 + 0.03*float64(i), Seed: uint64(idx + 1)}
		if tr == domain.ProtocolSolarmanV5 {
			sp.LoggerSerial = uint32(2700000000 + idx)
		}
		f.Inverters = append(f.Inverters, Inverter{Spec: sp, Mode: mode})
		idx++
	}
	for i := 0; i < nb; i++ {
		addInv(fmt.Sprintf("inv-backup-%02d", i+1), siminv.GroupBackup, profilesBackup[i%len(profilesBackup)], i, domain.ModeBackup)
	}
	for i := 0; i < ns; i++ {
		mode := domain.ModeSolar
		if i%3 == 2 {
			mode = domain.ModeAuto // the third mode of 12.1
		}
		addInv(fmt.Sprintf("inv-solar-%02d", i+1), siminv.GroupSolar, profilesSolar[i%len(profilesSolar)], i, mode)
	}
	addInv("inv-foreign-01", siminv.GroupForeign, siminv.ProfileForeignSunSpec, 0, domain.ModeAuto)
	if scale >= 0.5 {
		addInv("inv-foreign-02", siminv.GroupForeign, siminv.ProfileForeignRandom, 0, domain.ModeAuto)
	}

	// Wi-Fi devices (5.4). Per brand: count, the chat sample (5 per brand
	// in the full run, 1 in the smoke run).
	chat := n(5, scale, 1)
	type brand struct {
		name  string
		octet int
		full  int
	}
	for _, b := range []brand{{devices.BrandTuya, octetTuya, 140}, {devices.BrandXiaomi, octetXiaomi, 60},
		{devices.BrandShelly, octetShelly, 90}, {devices.BrandTasmota, octetTasmota, 60},
		{devices.BrandYeelight, octetYeelight, 40}, {devices.BrandSonoff, octetSonoff, 40}} {
		count := n(b.full, scale, 3)
		for i := 0; i < count; i++ {
			name := fmt.Sprintf("%s-%03d", b.name, i+1)
			w := WiFi{Name: name, Brand: b.name, Host: hostOf(b.octet, i), Changing: i%2 == 0, Chat: i >= count-chat}
			switch b.name {
			case devices.BrandTuya:
				w.Version = []string{"3.3", "3.4", "3.5"}[i%3]
				w.Variant = []string{"plug", "switch", "dimmer"}[(i/3)%3]
				w.Secret = TuyaKey(name)
				w.MakerID = "bf" + hexOf("tuya/"+name, 20)
			case devices.BrandXiaomi:
				w.Variant = []string{"chuangmi.plug.m3", "yeelink.light.color1", "zhimi.airpurifier.ma4"}[i%3]
				w.Secret = XiaomiToken(name)
				w.DID = uint32(300000000 + i)
			case devices.BrandShelly:
				// A third generation 1, the rest 2+; one in nine with a
				// password.
				w.Variant = "gen2"
				if i%3 == 0 {
					w.Variant = "gen1"
				}
				if i%9 == 4 {
					w.Secret = "pw-" + hexOf("shelly/"+name, 8)
				}
				// The last hex digit is fixed: devices.WiFiDeviceID cuts
				// "shelly-shellyplus1pm-<mac>" (33 characters) to 32, so
				// MACs that differ only in it would get one device id (a
				// finding of the load test, left for a separate fix).
				w.MakerID = fmt.Sprintf("AABB12%05X0", i+1)
			case devices.BrandTasmota:
				w.Variant = "relay"
				if i%3 == 1 {
					w.Variant = "energy"
				}
				if i%12 == 5 {
					w.Secret = "pw-" + hexOf("tasmota/"+name, 8)
				}
				w.MakerID = fmt.Sprintf("AABB13%06X", i+1)
			case devices.BrandYeelight:
				w.Variant = "white"
				if i%2 == 1 {
					w.Variant = "color"
				}
				w.MakerID = fmt.Sprintf("AABB14%06X", i+1)
			case devices.BrandSonoff:
				w.MakerID = fmt.Sprintf("AABB15%06X", i+1)
			}
			f.WiFi = append(f.WiFi, w)
		}
	}
	// The samples of the network search, one per brand, in ScanNet.
	samples := []WiFi{
		{Name: "scan-shelly", Brand: devices.BrandShelly, Variant: "gen2", MakerID: "AABB77000010"},
		{Name: "scan-shelly1", Brand: devices.BrandShelly, Variant: "gen1", MakerID: "AABB77000011"},
		{Name: "scan-tasmota", Brand: devices.BrandTasmota, Variant: "relay", MakerID: "AABB77000012"},
		{Name: "scan-sonoff", Brand: devices.BrandSonoff, MakerID: "AABB77000013"},
		{Name: "scan-yeelight", Brand: devices.BrandYeelight, Variant: "color", MakerID: "AABB77000014"},
		{Name: "scan-tuya", Brand: devices.BrandTuya, Version: "3.3", Variant: "plug", MakerID: "bf" + hexOf("tuya/scan", 20)},
		{Name: "scan-xiaomi", Brand: devices.BrandXiaomi, Variant: "chuangmi.plug.m3", DID: 399999999},
	}
	for i, s := range samples {
		s.Host = fmt.Sprintf("127.77.0.%d", 10+i)
		s.Sample = true
		switch s.Brand {
		case devices.BrandTuya:
			s.Secret = TuyaKey(s.Name)
		case devices.BrandXiaomi:
			s.Secret = XiaomiToken(s.Name)
		}
		f.WiFi = append(f.WiFi, s)
	}
	f.Matter = n(20, scale, 3)

	// Own devices over MQTT (5.3).
	for i := 0; i < n(10, scale, 2); i++ {
		f.MQTT = append(f.MQTT, MQTT{ID: fmt.Sprintf("relay-%02d", i+1), Class: "relay"})
	}
	for i := 0; i < n(10, scale, 2); i++ {
		f.MQTT = append(f.MQTT, MQTT{ID: fmt.Sprintf("sensor-%02d", i+1), Class: "sensor"})
	}
	for i := 0; i < n(5, scale, 2); i++ {
		f.MQTT = append(f.MQTT, MQTT{ID: fmt.Sprintf("boiler-%02d", i+1), Class: "boiler"})
	}
	for _, b := range [][2]string{{"bad-flood", "flood"}, {"bad-wrongkey", "wrongkey"}, {"bad-oversize", "oversize"},
		{"bad-foreign", "foreign_result"}, {"bad-storm", "notify_storm"}} {
		f.MQTT = append(f.MQTT, MQTT{ID: b[0], Class: "bad", Bad: b[1]})
	}
	return f
}

// Bot returns the Wi-Fi devices the bot gets (not the samples).
func (f *Fleet) Bot() []WiFi {
	var out []WiFi
	for _, w := range f.WiFi {
		if !w.Sample {
			out = append(out, w)
		}
	}
	return out
}

// Of returns the inverters of a group.
func (f *Fleet) Of(g siminv.Group) []Inverter {
	var out []Inverter
	for _, i := range f.Inverters {
		if i.Spec.Group == g {
			out = append(out, i)
		}
	}
	return out
}
