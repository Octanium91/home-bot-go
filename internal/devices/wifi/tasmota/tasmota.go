// Package tasmota is the driver of devices with the Tasmota firmware,
// over its HTTP command API: GET /cm?cmnd=<command> answers the command's
// JSON (https://tasmota.github.io/docs/Commands/#with-web-requests).
//
// With a web password set (WebPassword), /cm takes user=admin&password=
// <password> and answers anything else with HTTP 401 and
// {"WARNING":"Need user=<username>&password=<password>"} (HandleHttpCommand
// in tasmota/tasmota_xdrv_driver/xdrv_01_9_webserver.ino; the user is the
// firmware's WEB_USERNAME, "admin"). The secret is that password.
package tasmota

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Octanium91/home-bot-go/internal/devices"
	"github.com/Octanium91/home-bot-go/internal/devices/wifi"
)

// Driver talks to Tasmota devices.
type Driver struct {
	client *http.Client
	// probeTimeout bounds one question of a scan.
	probeTimeout time.Duration
	// webPort is where the hosts of ScanEnv.WebHosts are asked.
	webPort int
	// parallel bounds the hosts probed at once.
	parallel int
}

// New returns the driver.
func New() *Driver {
	return &Driver{client: &http.Client{}, probeTimeout: 1500 * time.Millisecond, webPort: 80, parallel: 32}
}

// Brand returns devices.BrandTasmota.
func (d *Driver) Brand() string { return devices.BrandTasmota }

const (
	callTimeout = 8 * time.Second
	maxBody     = 1 << 20
	// webUser is Tasmota's WEB_USERNAME.
	webUser = "admin"
)

func bound(ctx context.Context) (context.Context, context.CancelFunc) {
	if _, ok := ctx.Deadline(); ok {
		return context.WithCancel(ctx)
	}
	return context.WithTimeout(ctx, callTimeout)
}

// errNeedPassword is a device asking for its web password.
var errNeedPassword = errors.New("tasmota: the device needs its web password")

// cmnd runs a command and returns its JSON answer.
func (d *Driver) cmnd(ctx context.Context, addr, secret, command string) (map[string]any, error) {
	q := url.Values{"cmnd": {command}}
	if secret != "" {
		q.Set("user", webUser)
		q.Set("password", secret)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+addr+"/cm?"+q.Encode(), nil)
	if err != nil {
		return nil, devices.ErrNotThis
	}
	resp, err := d.client.Do(req)
	if err != nil {
		if errors.Is(err, context.Canceled) {
			return nil, err
		}
		return nil, fmt.Errorf("%w: %v", devices.ErrUnreachable, err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxBody))
	if err != nil {
		return nil, fmt.Errorf("%w: %v", devices.ErrUnreachable, err)
	}
	var out map[string]any
	if json.Unmarshal(body, &out) != nil {
		return nil, devices.ErrNotThis
	}
	// Older firmware answers the warning with 200.
	if w, ok := out["WARNING"].(string); ok && strings.Contains(w, "password") {
		return nil, errNeedPassword
	}
	if resp.StatusCode != http.StatusOK {
		return nil, devices.ErrNotThis
	}
	return out, nil
}

// status0 is what "Status 0" tells (https://tasmota.github.io/docs/JSON-Status-Responses/).
type status0 struct {
	Status struct {
		DeviceName   string   `json:"DeviceName"`
		FriendlyName []string `json:"FriendlyName"`
		Topic        string   `json:"Topic"`
	} `json:"Status"`
	FWR struct {
		Version string `json:"Version"`
	} `json:"StatusFWR"`
	NET struct {
		Mac       string `json:"Mac"`
		IPAddress string `json:"IPAddress"`
	} `json:"StatusNET"`
	STS map[string]any `json:"StatusSTS"`
	SNS map[string]any `json:"StatusSNS"`
}

func decode(m map[string]any, out any) error {
	b, err := json.Marshal(m)
	if err != nil {
		return err
	}
	return json.Unmarshal(b, out)
}

// identify asks addr's Status 0.
func (d *Driver) identify(ctx context.Context, addr, secret string) (devices.Found, *status0, error) {
	ans, err := d.cmnd(ctx, addr, secret, "Status 0")
	if errors.Is(err, errNeedPassword) {
		if secret != "" {
			return devices.Found{}, nil, devices.ErrAuth
		}
		// Nothing but the address is told without the password.
		host := addr
		if h, _, err := net.SplitHostPort(addr); err == nil {
			host = h
		}
		return devices.Found{Brand: devices.BrandTasmota, ID: host, Addr: addr, Need: devices.NeedPassword}, nil, nil
	}
	if err != nil {
		return devices.Found{}, nil, err
	}
	var st status0
	if _, ok := ans["Status"]; !ok || decode(ans, &st) != nil {
		return devices.Found{}, nil, devices.ErrNotThis
	}
	f := devices.Found{Brand: devices.BrandTasmota, Addr: addr, Model: st.Status.DeviceName, Version: st.FWR.Version}
	if len(st.Status.FriendlyName) > 0 {
		f.Name = st.Status.FriendlyName[0]
	}
	f.ID = st.NET.Mac
	if f.ID == "" {
		f.ID = st.Status.Topic
	}
	if f.ID == "" {
		return devices.Found{}, nil, devices.ErrNotThis
	}
	return f, &st, nil
}

// Probe tells whether a Tasmota answers at addr.
func (d *Driver) Probe(ctx context.Context, addr string) (devices.Found, error) {
	ctx, cancel := bound(ctx)
	defer cancel()
	f, _, err := d.identify(ctx, strings.TrimSpace(addr), "")
	return f, err
}

// Discover asks the hosts with port 80 open for their Status 0; hosts that
// are not Tasmota are skipped quietly.
func (d *Driver) Discover(ctx context.Context, env *devices.ScanEnv) ([]devices.Found, error) {
	if env == nil || env.WebHosts == nil {
		return nil, nil
	}
	var (
		mu    sync.Mutex
		found []devices.Found
		ids   = map[string]bool{}
		wg    sync.WaitGroup
		sem   = make(chan struct{}, max(d.parallel, 1))
	)
	for _, h := range env.WebHosts(ctx) {
		if ctx.Err() != nil {
			break
		}
		addr := d.webAddr(h)
		wg.Add(1)
		sem <- struct{}{}
		go func() {
			defer wg.Done()
			defer func() { <-sem }()
			c, cancel := context.WithTimeout(ctx, d.probeTimeout)
			defer cancel()
			f, _, err := d.identify(c, addr, "")
			if err != nil {
				return
			}
			mu.Lock()
			defer mu.Unlock()
			if !ids[f.ID] {
				ids[f.ID] = true
				found = append(found, f)
			}
		}()
	}
	wg.Wait()
	sort.Slice(found, func(i, j int) bool { return found[i].Addr < found[j].Addr })
	return found, ctx.Err()
}

func (d *Driver) webAddr(h netip.Addr) string {
	if d.webPort == 80 {
		return h.String()
	}
	return net.JoinHostPort(h.String(), strconv.Itoa(d.webPort))
}

// powerKey matches the relays of StatusSTS: POWER, or POWER1 to POWERn.
var powerKey = regexp.MustCompile(`^POWER(\d*)$`)

// channels returns the relay numbers of StatusSTS (0 for a lone POWER).
func channels(sts map[string]any) []int {
	var out []int
	for k, v := range sts {
		if _, ok := v.(string); !ok {
			continue
		}
		m := powerKey.FindStringSubmatch(k)
		if m == nil {
			continue
		}
		n := 0
		if m[1] != "" {
			n, _ = strconv.Atoi(m[1])
		}
		out = append(out, n)
	}
	sort.Ints(out)
	return out
}

// suffix names channel n of count: "" for one, "_n" for several.
func suffix(n, count int) (string, int) {
	if count <= 1 {
		return "", 0
	}
	return "_" + strconv.Itoa(n), n
}

// The color temperature: Tasmota's CT is in mireds, 153 to 500.
const (
	ctMin   = 153
	ctMax   = 500
	kelvMin = 2000 // 1e6 / 500
	kelvMax = 6500 // about 1e6 / 153, on the 100 K step
)

// read builds the manifest and the state of a Status 0.
func read(cfg *devices.Config, st *status0) (*devices.Manifest, map[string]any) {
	name := ""
	if len(st.Status.FriendlyName) > 0 {
		name = st.Status.FriendlyName[0]
	}
	kind := "relay"
	chs := channels(st.STS)
	_, dimmer := st.STS["Dimmer"].(float64)
	ct, hasCT := st.STS["CT"].(float64)
	if dimmer {
		kind = "bulb"
	}
	model := st.Status.DeviceName
	if model == "" {
		model = cfg.Model
	}
	m := wifi.Manifest(devices.BrandTasmota, kind, name, model, st.FWR.Version)
	v := map[string]any{}
	for _, n := range chs {
		sfx, title := suffix(max(n, 1), len(chs))
		m.States = append(m.States, wifi.State("on"+sfx, "on", devices.TypeBool, "", title))
		v["on"+sfx] = st.STS[powerName(n)] == "ON"
	}
	for _, n := range chs {
		sfx, title := suffix(max(n, 1), len(chs))
		m.Actions = append(m.Actions,
			wifi.Action("turn_on"+sfx, "turn_on", title, false),
			wifi.Action("turn_off"+sfx, "turn_off", title, false))
	}
	if dimmer {
		m.States = append(m.States, wifi.State("brightness", "brightness", devices.TypeNumber, "%", 0))
		v["brightness"] = st.STS["Dimmer"]
		m.Actions = append(m.Actions, wifi.Action("set_brightness", "set_brightness", 0, false,
			wifi.Number("brightness", "brightness", 0, 100, 1, "%")))
	}
	if hasCT && ct > 0 {
		m.States = append(m.States, wifi.State("color_temp", "color_temp", devices.TypeNumber, "K", 0))
		v["color_temp"] = math.Round(1e6 / ct)
		m.Actions = append(m.Actions, wifi.Action("set_color_temp", "set_color_temp", 0, false,
			wifi.Number("color_temp", "color_temp", kelvMin, kelvMax, 100, "K")))
	}
	sensors(m, v, st.SNS)
	if w, ok := st.STS["Wifi"].(map[string]any); ok {
		if s, ok := w["Signal"].(float64); ok {
			m.States = append(m.States, wifi.State("signal", "signal", devices.TypeNumber, "dBm", 0))
			v["signal"] = s
		}
	}
	wifi.Limit(m)
	return m, v
}

func powerName(n int) string {
	if n == 0 {
		return "POWER"
	}
	return "POWER" + strconv.Itoa(n)
}

// energyFields are the readings of ENERGY the driver shows.
var energyFields = []struct{ field, key, unit string }{
	{"Power", "power", "W"},
	{"Voltage", "voltage", "V"},
	{"Current", "current", "A"},
	{"Today", "energy_today", "kWh"},
	{"Total", "energy", "kWh"},
}

// sensors adds the energy and the sensor readings of StatusSNS. A sensor
// is an object with Temperature or Humidity (AM2301, SI7021, DS18B20,
// BME280, ...); other fields are skipped.
func sensors(m *devices.Manifest, v map[string]any, sns map[string]any) {
	if e, ok := sns["ENERGY"].(map[string]any); ok {
		for _, f := range energyFields {
			switch x := e[f.field].(type) {
			case float64:
				m.States = append(m.States, wifi.State(f.key, f.key, devices.TypeNumber, f.unit, 0))
				v[f.key] = x
			case []any:
				// Several channels of one meter.
				for i, y := range x {
					if n, ok := y.(float64); ok {
						id := f.key + "_" + strconv.Itoa(i+1)
						m.States = append(m.States, wifi.State(id, f.key, devices.TypeNumber, f.unit, i+1))
						v[id] = n
					}
				}
			}
		}
	}
	unit := "°C"
	if u, _ := sns["TempUnit"].(string); u == "F" {
		unit = "°F"
	}
	var names []string
	for k, x := range sns {
		if obj, ok := x.(map[string]any); ok && k != "ENERGY" {
			if _, t := obj["Temperature"].(float64); t {
				names = append(names, k)
			} else if _, h := obj["Humidity"].(float64); h {
				names = append(names, k)
			}
		}
	}
	sort.Strings(names)
	for _, r := range []struct{ field, key, unit string }{{"Temperature", "temperature", unit}, {"Humidity", "humidity", "%"}} {
		var has []string
		for _, n := range names {
			if _, ok := sns[n].(map[string]any)[r.field].(float64); ok {
				has = append(has, n)
			}
		}
		for i, n := range has {
			id, title := r.key, 0
			if len(has) > 1 {
				id, title = r.key+"_"+strconv.Itoa(i+1), i+1
			}
			s := wifi.State(id, r.key, devices.TypeNumber, r.unit, title)
			if len(has) > 1 {
				// Name the sensor: "Temperature 1" says less than "DS18B20-1".
				s.Title = clip(s.Title + " (" + n + ")")
				for lang, t := range s.I18n {
					t.Title = clip(t.Title + " (" + n + ")")
					t.Name = t.Title
					s.I18n[lang] = t
				}
			}
			m.States = append(m.States, s)
			v[id] = sns[n].(map[string]any)[r.field]
		}
	}
}

func clipText(s string) string {
	r := []rune(s)
	if len(r) > devices.MaxText {
		return string(r[:devices.MaxText])
	}
	return s
}

func clip(s string) string {
	r := []rune(s)
	if len(r) > 64 {
		return string(r[:64])
	}
	return s
}

// Read returns what the device is and its state now.
func (d *Driver) Read(ctx context.Context, cfg *devices.Config, secret string) (*devices.Manifest, map[string]any, error) {
	ctx, cancel := bound(ctx)
	defer cancel()
	ans, err := d.cmnd(ctx, cfg.Addr, secret, "Status 0")
	if errors.Is(err, errNeedPassword) {
		return nil, nil, devices.ErrAuth
	}
	if err != nil {
		return nil, nil, err
	}
	var st status0
	if decode(ans, &st) != nil {
		return nil, nil, devices.ErrNotThis
	}
	if st.FWR.Version != "" {
		cfg.Version = st.FWR.Version
	}
	m, v := read(cfg, &st)
	return m, v, nil
}

// Act sends one action: Power<n> ON|OFF, Dimmer <n>, CT <mireds>.
func (d *Driver) Act(ctx context.Context, cfg *devices.Config, secret, action string, params map[string]any) (devices.Result, error) {
	ctx, cancel := bound(ctx)
	defer cancel()
	var command, key, want string
	switch {
	case action == "set_brightness":
		b, ok := params["brightness"].(float64)
		if !ok {
			return devices.Result{}, errors.New("tasmota: no brightness")
		}
		command, key = "Dimmer "+strconv.Itoa(int(math.Round(b))), "Dimmer"
	case action == "set_color_temp":
		k, ok := params["color_temp"].(float64)
		if !ok || k <= 0 {
			return devices.Result{}, errors.New("tasmota: no color temperature")
		}
		mired := min(max(int(math.Round(1e6/k)), ctMin), ctMax)
		command, key = "CT "+strconv.Itoa(mired), "CT"
	case strings.HasPrefix(action, "turn_on"), strings.HasPrefix(action, "turn_off"):
		want = "ON"
		rest := strings.TrimPrefix(action, "turn_on")
		if strings.HasPrefix(action, "turn_off") {
			want, rest = "OFF", strings.TrimPrefix(action, "turn_off")
		}
		ch := ""
		if rest != "" {
			n, err := strconv.Atoi(strings.TrimPrefix(rest, "_"))
			if !strings.HasPrefix(rest, "_") || err != nil || n < 1 {
				return devices.Result{}, fmt.Errorf("tasmota: no action %q", action)
			}
			ch = strconv.Itoa(n)
		}
		command, key = "Power"+ch+" "+want, "POWER"+ch
	default:
		return devices.Result{}, fmt.Errorf("tasmota: no action %q", action)
	}
	ans, err := d.cmnd(ctx, cfg.Addr, secret, command)
	if errors.Is(err, errNeedPassword) {
		return devices.Result{}, devices.ErrAuth
	}
	if err != nil {
		return devices.Result{}, err
	}
	got, ok := ans[key]
	if !ok && strings.HasPrefix(key, "POWER") {
		// A device of one relay answers "Power1" with POWER.
		got, ok = ans["POWER"]
		if key == "POWER" && !ok {
			got, ok = ans["POWER1"]
		}
	}
	if !ok || (want != "" && got != want) {
		b, _ := json.Marshal(ans)
		return devices.Result{V: devices.Version, OK: false, Text: clipText(string(b))}, nil
	}
	return devices.Result{V: devices.Version, OK: true}, nil
}
