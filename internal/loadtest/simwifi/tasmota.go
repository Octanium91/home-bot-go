//go:build loadtest

package simwifi

import (
	"encoding/json"
	"fmt"
	"math"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/Octanium91/home-bot-go/internal/devices"
	"github.com/Octanium91/home-bot-go/internal/loadtest/simnet"
)

// Tasmota is a device with the Tasmota firmware: GET /cm?cmnd=<command>
// (with user=admin&password=<web password> when one is set), as the driver
// in internal/devices/wifi/tasmota speaks it.
//
// A read is "Status 0". The driver's Probe and Discover ask "Status 0" too
// (without the password), so they count as reads as well; a refused
// password counts as Other.
type Tasmota struct {
	*base
	variant    string
	mac        string // AA:BB:CC:DD:EE:FF
	deviceName string
	host       string
	baseW      float64

	// The state, under mu.
	on     bool
	dimmer int
	ct     int     // mireds
	total  float64 // kWh
	today  float64 // kWh
}

// NewTasmota starts a Tasmota. Variant "relay" (Sonoff Basic), "energy" (a
// relay with an energy meter, Sonoff Pow R2) or "bulb" (dimmer and colour
// temperature, Athom LB01).
func NewTasmota(s Spec) (*Tasmota, error) {
	t := &Tasmota{base: newBase(s, devices.BrandTasmota), variant: s.Variant}
	switch s.Variant {
	case "relay", "":
		t.variant, t.deviceName = "relay", "Sonoff Basic"
	case "energy":
		t.deviceName = "Sonoff Pow R2"
	case "bulb":
		t.deviceName = "Athom LB01"
	default:
		return nil, fmt.Errorf("simwifi: tasmota variant %q", s.Variant)
	}
	t.mac = colonMAC(macOf(s.ID))
	seed := seedOf(s.Name)
	t.baseW = float64(20 + seed%80)
	t.dimmer, t.ct = 60, 250
	t.total = float64(seed%10000) / 100
	srv, err := simnet.ServeHTTP(s.listenAddr(portHTTP), t.beh, gate(t.beh, http.HandlerFunc(t.serve)))
	if err != nil {
		return nil, err
	}
	t.closer, t.addr = srv, srv.Addr()
	t.host, _, _ = net.SplitHostPort(t.addr)
	return t, nil
}

// MakerID is the Found.ID the driver derives: the MAC of StatusNET,
// "AA:BB:CC:DD:EE:FF". (A Probe without the password of a protected device
// finds only the host as its id.)
func (t *Tasmota) MakerID() string { return t.mac }

// Config is what a device seeded into the database stores.
func (t *Tasmota) Config() devices.Config {
	return devices.Config{Brand: devices.BrandTasmota, ID: t.mac, Addr: t.addr, Model: t.deviceName, Name: t.name,
		Version: tasmotaVersion}
}

const tasmotaVersion = "14.3.0(release-tasmota)"

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

func onOff(b bool) string {
	if b {
		return "ON"
	}
	return "OFF"
}

func (t *Tasmota) serve(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/cm" {
		t.stats.Other()
		http.NotFound(w, r)
		return
	}
	q := r.URL.Query()
	if pw := t.Secret(); pw != "" && (q.Get("user") != "admin" || q.Get("password") != pw) {
		t.stats.Other()
		writeJSON(w, http.StatusUnauthorized, []byte(`{"WARNING":"Need user=<username>&password=<password>"}`))
		return
	}
	cmd, arg, _ := strings.Cut(strings.TrimSpace(q.Get("cmnd")), " ")
	cmd, arg = strings.ToLower(cmd), strings.ToUpper(strings.TrimSpace(arg))
	var ans map[string]any
	switch {
	case cmd == "status" && arg == "0":
		t.stats.Read()
		ans = t.status0()
	case cmd == "power" || cmd == "power1":
		t.mu.Lock()
		action := ""
		switch arg {
		case "ON", "1":
			t.on, action = true, "turn_on"
		case "OFF", "0":
			t.on, action = false, "turn_off"
		case "TOGGLE", "2":
			t.on, action = !t.on, "toggle"
		}
		ans = map[string]any{"POWER": onOff(t.on)}
		t.mu.Unlock()
		if action != "" {
			t.stats.Acted(action)
		} else {
			t.stats.Other()
		}
	case cmd == "dimmer" && t.variant == "bulb":
		ans = t.setLight(arg, "Dimmer", 0, 100, "set_brightness", func(n int) { t.dimmer = n })
	case cmd == "ct" && t.variant == "bulb":
		ans = t.setLight(arg, "CT", 153, 500, "set_color_temp", func(n int) { t.ct = n })
	default:
		t.stats.Other()
		ans = map[string]any{"Command": "Unknown"}
	}
	b, _ := json.Marshal(ans)
	writeJSON(w, http.StatusOK, b)
}

// setLight sets the dimmer or the colour temperature (an empty arg asks).
func (t *Tasmota) setLight(arg, key string, lo, hi int, action string, set func(int)) map[string]any {
	t.mu.Lock()
	defer t.mu.Unlock()
	if arg == "" {
		t.stats.Other()
	} else {
		n, err := strconv.Atoi(arg)
		if err != nil {
			t.stats.Other()
			return map[string]any{"Command": "Error"}
		}
		set(min(max(n, lo), hi))
		if key == "Dimmer" {
			t.on = t.dimmer > 0
		}
		t.stats.Acted(action)
	}
	v := t.dimmer
	if key == "CT" {
		v = t.ct
	}
	return map[string]any{"POWER": onOff(t.on), key: v}
}

func (t *Tasmota) status0() map[string]any {
	t.mu.Lock()
	defer t.mu.Unlock()
	j := t.tick()
	now := time.Now().UTC().Format("2006-01-02T15:04:05")
	sts := map[string]any{
		"Time": now, "Uptime": "0T00:10:00", "UptimeSec": 600 + t.reads, "POWER": onOff(t.on),
		"Wifi": map[string]any{"AP": 1, "SSId": "loadtest", "Channel": 6, "Mode": "11n", "RSSI": 80, "Signal": -55 - j, "LinkCount": 1},
	}
	sns := map[string]any{"Time": now}
	if t.variant == "bulb" {
		sts["Dimmer"], sts["CT"], sts["Color"], sts["White"] = t.dimmer, t.ct, "0000009966", t.dimmer
	}
	if t.variant == "energy" {
		p := 0.0
		if t.on {
			p = round1(t.baseW + float64(j)/10)
			if t.changing {
				t.total += 0.001
				t.today += 0.001
			}
		}
		r3 := func(v float64) float64 { return math.Round(v*1000) / 1000 }
		sns["ENERGY"] = map[string]any{
			"TotalStartTime": "2026-01-01T00:00:00", "Total": r3(t.total), "Yesterday": 1.2, "Today": r3(t.today),
			"Power": p, "ApparentPower": p, "ReactivePower": 0, "Factor": 1, "Voltage": 230, "Current": r3(p / 230),
		}
	}
	short := strings.ReplaceAll(t.mac[9:], ":", "")
	return map[string]any{
		"Status": map[string]any{"Module": 1, "DeviceName": t.deviceName, "FriendlyName": []string{t.name},
			"Topic": "tasmota_" + short, "ButtonTopic": "0", "Power": strconv.Itoa(boolInt(t.on)), "PowerOnState": 3},
		"StatusFWR": map[string]any{"Version": tasmotaVersion, "BuildDateTime": "2024-10-09T10:00:00", "Core": "2_7_6",
			"Hardware": "ESP8266EX"},
		"StatusNET": map[string]any{"Hostname": "tasmota-" + short, "IPAddress": t.host, "Gateway": "127.0.0.1",
			"Subnetmask": "255.0.0.0", "Mac": t.mac, "Webserver": 2, "HTTP_API": 1},
		"StatusSNS": sns,
		"StatusSTS": sts,
	}
}
