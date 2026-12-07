//go:build loadtest

package simwifi

import (
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"strconv"
	"strings"

	"github.com/Octanium91/home-bot-go/internal/devices"
	"github.com/Octanium91/home-bot-go/internal/loadtest/simnet"
)

// Sonoff is a Sonoff relay in DIY mode: POST /zeroconf/info and
// /zeroconf/switch on port 8081, as the driver in
// internal/devices/wifi/sonoff speaks them. It has no secret.
//
// A read is /zeroconf/info with the device id filled in (the driver's
// Read); the driver's Probe sends it without the id and counts as Other.
type Sonoff struct {
	*base
	id   string // the device id, 10 hex digits
	host string
	port int

	// The state, under mu.
	on  bool
	seq int
}

const sonoffModel, sonoffFW = "diy_plug", "3.6.0"

// NewSonoff starts a Sonoff DIY relay (Variant "").
func NewSonoff(s Spec) (*Sonoff, error) {
	if s.Variant != "" {
		return nil, fmt.Errorf("simwifi: sonoff variant %q", s.Variant)
	}
	so := &Sonoff{base: newBase(s, devices.BrandSonoff)}
	so.secret = ""
	so.id = "1000" + strings.ToLower(macOf(s.ID)[6:])
	srv, err := simnet.ServeHTTP(s.listenAddr(portSonoff), so.beh, gate(so.beh, http.HandlerFunc(so.serve)))
	if err != nil {
		return nil, err
	}
	so.closer, so.addr = srv, srv.Addr()
	so.host, _, _ = net.SplitHostPort(so.addr)
	so.port, _ = strconv.Atoi(so.addr[strings.LastIndex(so.addr, ":")+1:])
	return so, nil
}

// MakerID is the Found.ID the driver derives: the device id of
// /zeroconf/info and of the TXT record ("1000" and 6 hex digits).
func (so *Sonoff) MakerID() string { return so.id }

// SetSecret does nothing: a device in DIY mode has no secret.
func (so *Sonoff) SetSecret(string) {}

// Config is what a device seeded into the database stores.
func (so *Sonoff) Config() devices.Config {
	return devices.Config{Brand: devices.BrandSonoff, ID: so.id, Addr: so.addr, Model: sonoffModel, Version: sonoffFW}
}

// data is the state as /zeroconf/info and the TXT records tell it. Call
// with mu held.
func (so *Sonoff) data(j int) map[string]any {
	sw := "off"
	if so.on {
		sw = "on"
	}
	return map[string]any{"switch": sw, "startup": "off", "pulse": "off", "pulseWidth": 500, "ssid": "loadtest",
		"otaUnlock": false, "fwVersion": sonoffFW, "deviceid": so.id, "bssid": "00:11:22:33:44:55", "signalStrength": -50 - j}
}

// Service is what the device announces over mDNS: "_ewelink._tcp" with
// its TXT records (the driver's Discover reads only these).
func (so *Sonoff) Service() devices.Service {
	so.mu.Lock()
	d := so.data(0)
	delete(d, "deviceid")
	seq := so.seq
	so.mu.Unlock()
	b, _ := json.Marshal(d)
	ip, _ := netip.ParseAddr(so.host)
	txt := map[string]string{"txtvers": "1", "id": so.id, "type": sonoffModel, "apivers": "1", "seq": strconv.Itoa(seq)}
	for i := 0; i < 4 && len(b) > 0; i++ {
		n := min(len(b), 249)
		txt["data"+strconv.Itoa(i+1)] = string(b[:n])
		b = b[n:]
	}
	return devices.Service{Type: "_ewelink._tcp", Instance: "eWeLink_" + so.id, Host: "eWeLink_" + so.id + ".local",
		Addr: ip, Port: so.port, TXT: txt}
}

func (so *Sonoff) serve(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost || !strings.HasPrefix(r.URL.Path, "/zeroconf/") {
		so.stats.Other()
		http.NotFound(w, r)
		return
	}
	var req struct {
		DeviceID string          `json:"deviceid"`
		Data     json.RawMessage `json:"data"`
	}
	answer := func(errCode int, data any) {
		so.mu.Lock()
		so.seq++
		ans := map[string]any{"seq": so.seq, "error": errCode}
		so.mu.Unlock()
		if data != nil {
			ans["data"] = data
		}
		b, _ := json.Marshal(ans)
		writeJSON(w, http.StatusOK, b)
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		so.stats.Other()
		answer(400, nil)
		return
	}
	switch r.URL.Path {
	case "/zeroconf/info":
		if req.DeviceID == "" {
			so.stats.Other()
		} else {
			so.stats.Read()
		}
		so.mu.Lock()
		j := 0
		if req.DeviceID != "" {
			j = so.tick()
		}
		d := so.data(j)
		so.mu.Unlock()
		answer(0, d)
	case "/zeroconf/switch":
		var d struct {
			Switch string `json:"switch"`
		}
		if json.Unmarshal(req.Data, &d) != nil || d.Switch != "on" && d.Switch != "off" {
			so.stats.Other()
			answer(400, nil)
			return
		}
		so.mu.Lock()
		so.on = d.Switch == "on"
		so.mu.Unlock()
		so.stats.Acted("turn_" + d.Switch)
		answer(0, nil)
	default:
		so.stats.Other()
		answer(404, nil)
	}
}
