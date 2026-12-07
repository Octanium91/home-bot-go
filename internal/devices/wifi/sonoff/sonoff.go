// Package sonoff is the driver of Sonoff devices in DIY mode, over the
// eWeLink LAN API of the "SONOFF DIY MODE" protocol
// (https://help.sonoff.tech/docs/DIY-MODE-API-PROTOCOL; v1.4 and v2.0 in
// https://github.com/itead/Sonoff_Devices_DIY_Tools):
//
//   - a device announces "_ewelink._tcp" over mDNS, with TXT records
//     txtvers, id (the device id), type (diy_plug, diylight, diy_meter,
//     ...), apivers, seq and data1..data4: its state as JSON, cut in
//     pieces of 249 bytes;
//   - it serves HTTP on the port of its SRV record (8081): POST
//     /zeroconf/info, /zeroconf/switch {"deviceid":..,"data":{"switch":
//     "on"}} and, on multi-channel devices (MINIR3, SPM),
//     /zeroconf/switches {"data":{"switches":[{"switch":"on","outlet":0}]}};
//     the answer is {"seq":..,"error":0,"data":{..}}. Firmware 3.7.6 and
//     later want the deviceid filled in.
//
// The stock firmware's LAN mode announces the same service with
// encrypt=true and its data encrypted with a key only the eWeLink cloud
// knows; the bot finds such a device but cannot control it.
package sonoff

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/Octanium91/home-bot-go/internal/devices"
	"github.com/Octanium91/home-bot-go/internal/devices/wifi"
)

// Driver talks to Sonoff devices in DIY mode.
type Driver struct {
	client *http.Client
	// port is the API port of an address without one.
	port string
}

// New returns the driver.
func New() *Driver { return &Driver{client: &http.Client{}, port: "8081"} }

// Brand returns devices.BrandSonoff.
func (d *Driver) Brand() string { return devices.BrandSonoff }

const (
	callTimeout = 8 * time.Second
	maxBody     = 64 << 10
	serviceType = "_ewelink._tcp"
)

func bound(ctx context.Context) (context.Context, context.CancelFunc) {
	if _, ok := ctx.Deadline(); ok {
		return context.WithCancel(ctx)
	}
	return context.WithTimeout(ctx, callTimeout)
}

// info is the data of /zeroconf/info and of the TXT records.
type info struct {
	Switch   string `json:"switch"`
	Switches []struct {
		Switch string `json:"switch"`
		Outlet int    `json:"outlet"`
	} `json:"switches"`
	SignalStrength *float64 `json:"signalStrength"`
	RSSI           *float64 `json:"rssi"`
	FWVersion      string   `json:"fwVersion"`
	DeviceID       string   `json:"deviceid"`
}

// Discover reads the "_ewelink._tcp" services mDNS found.
func (d *Driver) Discover(ctx context.Context, env *devices.ScanEnv) ([]devices.Found, error) {
	if env == nil || env.Services == nil {
		return nil, nil
	}
	var found []devices.Found
	seen := map[string]bool{}
	for _, s := range env.Services(ctx) {
		if s.Type != serviceType || !s.Addr.IsValid() {
			continue
		}
		id := s.TXT["id"]
		if id == "" {
			id = strings.TrimPrefix(s.Instance, "eWeLink_")
		}
		if id == "" || seen[id] {
			continue
		}
		seen[id] = true
		port := s.Port
		if port == 0 {
			port, _ = strconv.Atoi(d.port)
		}
		f := devices.Found{
			Brand: devices.BrandSonoff, ID: id, Addr: net.JoinHostPort(s.Addr.String(), strconv.Itoa(port)),
			Model: s.TXT["type"],
		}
		if strings.EqualFold(s.TXT["encrypt"], "true") {
			f.Need, f.Why = devices.NeedUnsupported, devices.WhySonoffStock
		} else {
			var in info
			if json.Unmarshal([]byte(s.TXT["data1"]+s.TXT["data2"]+s.TXT["data3"]+s.TXT["data4"]), &in) == nil {
				f.Version = in.FWVersion
			}
		}
		found = append(found, f)
	}
	return found, nil
}

// apiError is a device answering an error code.
type apiError struct{ code int }

func (e *apiError) Error() string { return fmt.Sprintf("sonoff: error %d", e.code) }

// post calls path with data and decodes the answer's data into out.
func (d *Driver) post(ctx context.Context, addr, deviceID, path string, data any, out any) error {
	addr = strings.TrimSpace(addr)
	if _, _, err := net.SplitHostPort(addr); err != nil {
		addr = net.JoinHostPort(addr, d.port)
	}
	body, err := json.Marshal(map[string]any{"deviceid": deviceID, "data": data})
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://"+addr+path, bytes.NewReader(body))
	if err != nil {
		return devices.ErrNotThis
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := d.client.Do(req)
	if err != nil {
		if errors.Is(err, context.Canceled) {
			return err
		}
		return fmt.Errorf("%w: %v", devices.ErrUnreachable, err)
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, maxBody))
	if err != nil {
		return fmt.Errorf("%w: %v", devices.ErrUnreachable, err)
	}
	var ans struct {
		Seq   *float64        `json:"seq"`
		Error *int            `json:"error"`
		Data  json.RawMessage `json:"data"`
	}
	if json.Unmarshal(b, &ans) != nil || ans.Error == nil {
		return devices.ErrNotThis
	}
	if *ans.Error != 0 {
		return &apiError{*ans.Error}
	}
	if out != nil && len(ans.Data) > 0 && string(ans.Data) != "null" {
		return json.Unmarshal(ans.Data, out)
	}
	return nil
}

// Probe asks addr's /zeroconf/info.
func (d *Driver) Probe(ctx context.Context, addr string) (devices.Found, error) {
	ctx, cancel := bound(ctx)
	defer cancel()
	addr = strings.TrimSpace(addr)
	if _, _, err := net.SplitHostPort(addr); err != nil {
		addr = net.JoinHostPort(addr, d.port)
	}
	var in info
	err := d.post(ctx, addr, "", "/zeroconf/info", struct{}{}, &in)
	var ae *apiError
	if errors.As(err, &ae) && ae.code == 401 {
		// Encrypted: the stock firmware's LAN mode.
		return devices.Found{Brand: devices.BrandSonoff, ID: addr, Addr: addr, Need: devices.NeedUnsupported, Why: devices.WhySonoffStock}, nil
	}
	if err != nil {
		if ae != nil {
			return devices.Found{}, devices.ErrNotThis
		}
		return devices.Found{}, err
	}
	id := in.DeviceID
	if id == "" {
		id = addr
	}
	return devices.Found{Brand: devices.BrandSonoff, ID: id, Addr: addr, Version: in.FWVersion}, nil
}

// read asks the device's info.
func (d *Driver) read(ctx context.Context, cfg *devices.Config) (*info, error) {
	var in info
	err := d.post(ctx, cfg.Addr, cfg.ID, "/zeroconf/info", struct{}{}, &in)
	var ae *apiError
	if errors.As(err, &ae) && ae.code == 401 {
		return nil, devices.ErrUnsupported
	}
	if err != nil {
		return nil, err
	}
	return &in, nil
}

// Read returns what the device is and its state now: one switch ("on"),
// or the outlets of a multi-channel device ("on_1" for outlet 0, ...).
func (d *Driver) Read(ctx context.Context, cfg *devices.Config, _ string) (*devices.Manifest, map[string]any, error) {
	ctx, cancel := bound(ctx)
	defer cancel()
	in, err := d.read(ctx, cfg)
	if err != nil {
		return nil, nil, err
	}
	if in.FWVersion != "" {
		cfg.Version = in.FWVersion
	}
	kind := "switch"
	if strings.Contains(cfg.Model, "plug") {
		kind = "plug"
	}
	m := wifi.Manifest(devices.BrandSonoff, kind, cfg.Name, cfg.Model, cfg.Version)
	v := map[string]any{}
	switch {
	case len(in.Switches) > 0:
		sw := in.Switches
		sort.Slice(sw, func(i, j int) bool { return sw[i].Outlet < sw[j].Outlet })
		for _, s := range sw {
			n := s.Outlet + 1
			id := "_" + strconv.Itoa(n)
			m.States = append(m.States, wifi.State("on"+id, "on", devices.TypeBool, "", n))
			v["on"+id] = s.Switch == "on"
		}
		for _, s := range sw {
			n := s.Outlet + 1
			id := "_" + strconv.Itoa(n)
			m.Actions = append(m.Actions, wifi.Action("turn_on"+id, "turn_on", n, false), wifi.Action("turn_off"+id, "turn_off", n, false))
		}
	case in.Switch != "":
		m.States = append(m.States, wifi.State("on", "on", devices.TypeBool, "", 0))
		v["on"] = in.Switch == "on"
		m.Actions = append(m.Actions, wifi.Action("turn_on", "turn_on", 0, false), wifi.Action("turn_off", "turn_off", 0, false))
	}
	sig := in.SignalStrength
	if sig == nil {
		sig = in.RSSI
	}
	if sig != nil {
		m.States = append(m.States, wifi.State("signal", "signal", devices.TypeNumber, "dBm", 0))
		v["signal"] = *sig
	}
	wifi.Limit(m)
	return m, v, nil
}

// Act switches the device or one of its outlets.
func (d *Driver) Act(ctx context.Context, cfg *devices.Config, _, action string, _ map[string]any) (devices.Result, error) {
	ctx, cancel := bound(ctx)
	defer cancel()
	state, rest := "on", ""
	switch {
	case strings.HasPrefix(action, "turn_on"):
		rest = strings.TrimPrefix(action, "turn_on")
	case strings.HasPrefix(action, "turn_off"):
		state, rest = "off", strings.TrimPrefix(action, "turn_off")
	default:
		return devices.Result{}, fmt.Errorf("sonoff: no action %q", action)
	}
	path, data := "/zeroconf/switch", any(map[string]any{"switch": state})
	if rest != "" {
		n, err := strconv.Atoi(strings.TrimPrefix(rest, "_"))
		if !strings.HasPrefix(rest, "_") || err != nil || n < 1 {
			return devices.Result{}, fmt.Errorf("sonoff: no action %q", action)
		}
		path = "/zeroconf/switches"
		data = map[string]any{"switches": []map[string]any{{"switch": state, "outlet": n - 1}}}
	}
	err := d.post(ctx, cfg.Addr, cfg.ID, path, data, nil)
	var ae *apiError
	if errors.As(err, &ae) {
		if ae.code == 401 {
			return devices.Result{}, devices.ErrUnsupported
		}
		return devices.Result{V: devices.Version, OK: false, Text: "error " + strconv.Itoa(ae.code)}, nil
	}
	if err != nil {
		return devices.Result{}, err
	}
	return devices.Result{V: devices.Version, OK: true}, nil
}
