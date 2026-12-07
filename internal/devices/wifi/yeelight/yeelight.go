// Package yeelight is the driver of Yeelight lights over their LAN
// protocol, as the "Yeelight WiFi Light Inter-Operation Specification"
// defines it (https://www.yeelight.com/download/Yeelight_Inter-Operation_Spec.pdf):
//
//   - discovery (section 3.1): an SSDP-like "M-SEARCH * HTTP/1.1" with
//     MAN: "ssdp:discover" and ST: wifi_bulb sent to 239.255.255.250:1982;
//     each light answers to the sender's address and port with
//     "HTTP/1.1 200 OK" and headers Location: yeelight://<ip>:<port>, id,
//     model, fw_ver, support (the methods it takes), power, bright, ct,
//     rgb, color_mode, name;
//   - control (section 4): a TCP connection to that port (55443) carrying
//     JSON lines ending in \r\n: {"id":1,"method":..,"params":[..]}
//     answered by {"id":1,"result":["ok"]} or {"id":1,"error":{"code":..,
//     "message":..}}, with {"method":"props",..} notifications in between.
//
// Only lights with "LAN Control" turned on in the Yeelight app answer
// either. They need no secret.
package yeelight

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/Octanium91/home-bot-go/internal/devices"
	"github.com/Octanium91/home-bot-go/internal/devices/wifi"
)

// Driver talks to Yeelight lights.
type Driver struct {
	// search is where M-SEARCH is sent.
	search string
	// resend is how often it is sent again while the scan lasts; repeats
	// bounds how many times.
	resend  time.Duration
	repeats int
	// port is the control port of an address without one.
	port string
}

// New returns the driver.
func New() *Driver {
	return &Driver{search: "239.255.255.250:1982", resend: time.Second, repeats: 3, port: "55443"}
}

// Brand returns devices.BrandYeelight.
func (d *Driver) Brand() string { return devices.BrandYeelight }

const callTimeout = 8 * time.Second

func bound(ctx context.Context) (context.Context, context.CancelFunc) {
	if _, ok := ctx.Deadline(); ok {
		return context.WithCancel(ctx)
	}
	return context.WithTimeout(ctx, callTimeout)
}

// searchMsg is the search request of section 3.1.
const searchMsg = "M-SEARCH * HTTP/1.1\r\nHOST: 239.255.255.250:1982\r\nMAN: \"ssdp:discover\"\r\nST: wifi_bulb\r\n\r\n"

// Discover sends the search request a few times and collects the answers
// until ctx ends.
func (d *Driver) Discover(ctx context.Context, _ *devices.ScanEnv) ([]devices.Found, error) {
	to, err := net.ResolveUDPAddr("udp4", d.search)
	if err != nil {
		return nil, err
	}
	conn, err := net.ListenUDP("udp4", &net.UDPAddr{})
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	stop := context.AfterFunc(ctx, func() { conn.SetReadDeadline(time.Now()) })
	defer stop()
	go func() {
		t := time.NewTicker(d.resend)
		defer t.Stop()
		for i := 0; i < d.repeats; i++ {
			if _, err := conn.WriteToUDP([]byte(searchMsg), to); err != nil {
				return
			}
			select {
			case <-ctx.Done():
				return
			case <-t.C:
			}
		}
	}()
	var found []devices.Found
	seen := map[string]bool{}
	buf := make([]byte, 4096)
	for {
		n, _, err := conn.ReadFromUDP(buf)
		if err != nil {
			if ctx.Err() != nil {
				return found, nil
			}
			var ne net.Error
			if errors.As(err, &ne) && ne.Timeout() {
				return found, nil
			}
			// A refused send (ICMP) surfaces here on some systems.
			continue
		}
		f, ok := parseReply(buf[:n])
		if !ok || seen[f.ID] {
			continue
		}
		seen[f.ID] = true
		found = append(found, f)
	}
}

// parseReply reads a search response or an advertisement.
func parseReply(b []byte) (devices.Found, bool) {
	lines := strings.Split(strings.ReplaceAll(string(b), "\r\n", "\n"), "\n")
	if len(lines) == 0 {
		return devices.Found{}, false
	}
	first := strings.TrimSpace(lines[0])
	if first != "HTTP/1.1 200 OK" && !strings.HasPrefix(first, "NOTIFY") {
		return devices.Found{}, false
	}
	h := map[string]string{}
	for _, l := range lines[1:] {
		k, v, ok := strings.Cut(l, ":")
		if ok {
			h[strings.ToLower(strings.TrimSpace(k))] = strings.TrimSpace(v)
		}
	}
	addr, ok := strings.CutPrefix(h["location"], "yeelight://")
	if !ok || h["id"] == "" {
		return devices.Found{}, false
	}
	if _, _, err := net.SplitHostPort(addr); err != nil {
		return devices.Found{}, false
	}
	f := devices.Found{
		Brand: devices.BrandYeelight, ID: h["id"], Addr: addr,
		Model: h["model"], Name: h["name"], Version: h["fw_ver"], Need: devices.NeedNone,
	}
	if s := h["support"]; s != "" {
		f.Extra = map[string]string{"support": s}
	}
	return f, true
}

// props are the properties Read asks for (table 4-2).
var props = []string{"power", "bright", "ct", "rgb", "color_mode", "name"}

// conn is one TCP connection to a light.
type conn struct {
	c    net.Conn
	r    *bufio.Reader
	next int
}

func (d *Driver) dial(ctx context.Context, addr string) (*conn, error) {
	addr = strings.TrimSpace(addr)
	if _, _, err := net.SplitHostPort(addr); err != nil {
		addr = net.JoinHostPort(addr, d.port)
	}
	var dl net.Dialer
	c, err := dl.DialContext(ctx, "tcp", addr)
	if err != nil {
		if refused(err) {
			return nil, errRefused
		}
		if errors.Is(err, context.Canceled) {
			return nil, err
		}
		return nil, fmt.Errorf("%w: %v", devices.ErrUnreachable, err)
	}
	if dl, ok := ctx.Deadline(); ok {
		c.SetDeadline(dl)
	}
	return &conn{c: c, r: bufio.NewReader(c)}, nil
}

// refused tells a connection the host refused (WSAECONNREFUSED is 10061
// on Windows, where the bot's tests run too).
func refused(err error) bool {
	var errno syscall.Errno
	return errors.Is(err, syscall.ECONNREFUSED) || errors.As(err, &errno) && errno == 10061
}

// errRefused is a host that refused the control port: a Yeelight with
// LAN control off, or not a Yeelight.
var errRefused = errors.New("yeelight: the control port is closed")

// cmdError is an error a light answered.
type cmdError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

func (e *cmdError) Error() string { return fmt.Sprintf("yeelight: %s (%d)", e.Message, e.Code) }

// call sends a command and returns its result, skipping notifications.
func (c *conn) call(method string, params ...any) ([]any, error) {
	c.next++
	if params == nil {
		params = []any{}
	}
	b, err := json.Marshal(map[string]any{"id": c.next, "method": method, "params": params})
	if err != nil {
		return nil, err
	}
	if _, err := c.c.Write(append(b, '\r', '\n')); err != nil {
		return nil, fmt.Errorf("%w: %v", devices.ErrUnreachable, err)
	}
	for {
		line, err := c.r.ReadBytes('\n')
		if err != nil {
			return nil, fmt.Errorf("%w: %v", devices.ErrUnreachable, err)
		}
		var ans struct {
			ID     *int      `json:"id"`
			Result []any     `json:"result"`
			Error  *cmdError `json:"error"`
		}
		if json.Unmarshal(line, &ans) != nil || ans.ID == nil || *ans.ID != c.next {
			continue
		}
		if ans.Error != nil {
			return nil, ans.Error
		}
		return ans.Result, nil
	}
}

// Probe asks addr's control port for its properties.
func (d *Driver) Probe(ctx context.Context, addr string) (devices.Found, error) {
	ctx, cancel := bound(ctx)
	defer cancel()
	c, err := d.dial(ctx, addr)
	if errors.Is(err, errRefused) {
		return devices.Found{}, devices.ErrNotThis
	}
	if err != nil {
		return devices.Found{}, err
	}
	defer c.c.Close()
	res, err := c.call("get_prop", anys(props)...)
	if err != nil || len(res) != len(props) {
		if errors.Is(err, devices.ErrUnreachable) && ctx.Err() != nil {
			return devices.Found{}, err
		}
		return devices.Found{}, devices.ErrNotThis
	}
	a := c.c.RemoteAddr().String()
	name, _ := res[5].(string)
	return devices.Found{Brand: devices.BrandYeelight, ID: a, Addr: a, Name: name, Need: devices.NeedNone}, nil
}

func anys(s []string) []any {
	out := make([]any, len(s))
	for i, x := range s {
		out[i] = x
	}
	return out
}

// supports tells the methods of cfg's light: its support list when the
// search told it, else the ones every light with a property takes.
type supports map[string]bool

func supportOf(cfg *devices.Config) supports {
	s := cfg.Extra["support"]
	if s == "" {
		return nil
	}
	out := supports{}
	for _, m := range strings.Fields(s) {
		out[m] = true
	}
	return out
}

// has tells whether a method is supported; unknown support takes what
// the light's properties tell.
func (s supports) has(method string, prop bool) bool {
	if s == nil {
		return prop
	}
	return s[method]
}

// Color temperatures of set_ct_abx: 1700 to 6500 K.
const (
	ctMin = 1700
	ctMax = 6500
)

func manifest(cfg *devices.Config, sup supports, hasBright, hasCT, hasRGB bool, name string) *devices.Manifest {
	m := wifi.Manifest(devices.BrandYeelight, "bulb", name, cfg.Model, cfg.Version)
	m.States = append(m.States, wifi.State("on", "on", devices.TypeBool, "", 0))
	if sup.has("set_power", true) {
		m.Actions = append(m.Actions, wifi.Action("turn_on", "turn_on", 0, false), wifi.Action("turn_off", "turn_off", 0, false))
	}
	if hasBright {
		m.States = append(m.States, wifi.State("brightness", "brightness", devices.TypeNumber, "%", 0))
		if sup.has("set_bright", true) {
			m.Actions = append(m.Actions, wifi.Action("set_brightness", "set_brightness", 0, false,
				wifi.Number("brightness", "brightness", 1, 100, 1, "%")))
		}
	}
	if hasCT {
		m.States = append(m.States, wifi.State("color_temp", "color_temp", devices.TypeNumber, "K", 0))
		if sup.has("set_ct_abx", true) {
			m.Actions = append(m.Actions, wifi.Action("set_color_temp", "set_color_temp", 0, false,
				wifi.Number("color_temp", "color_temp", ctMin, ctMax, 100, "K")))
		}
	}
	if hasRGB {
		m.States = append(m.States, wifi.State("color", "color", devices.TypeText, "", 0))
	}
	return m
}

// Read asks the light for its properties.
func (d *Driver) Read(ctx context.Context, cfg *devices.Config, _ string) (*devices.Manifest, map[string]any, error) {
	ctx, cancel := bound(ctx)
	defer cancel()
	c, err := d.dial(ctx, cfg.Addr)
	if errors.Is(err, errRefused) {
		return nil, nil, fmt.Errorf("%w: %v", devices.ErrUnreachable, err)
	}
	if err != nil {
		return nil, nil, err
	}
	defer c.c.Close()
	res, err := c.call("get_prop", anys(props)...)
	if err != nil {
		return nil, nil, err
	}
	if len(res) != len(props) {
		return nil, nil, fmt.Errorf("yeelight: get_prop answered %d values", len(res))
	}
	p := map[string]string{}
	for i, k := range props {
		s, _ := res[i].(string)
		p[k] = s
	}
	// A property the light does not have is "" (get_prop in section 4.1).
	v := map[string]any{"on": p["power"] == "on"}
	bright, errB := strconv.Atoi(p["bright"])
	ct, errC := strconv.Atoi(p["ct"])
	rgb, errR := strconv.Atoi(p["rgb"])
	sup := supportOf(cfg)
	hasCT := sup.has("set_ct_abx", errC == nil && ct > 0) && errC == nil
	hasRGB := sup.has("set_rgb", errR == nil) && errR == nil
	if errB == nil {
		v["brightness"] = float64(bright)
	}
	if hasCT {
		v["color_temp"] = float64(ct)
	}
	if hasRGB {
		v["color"] = fmt.Sprintf("#%06x", rgb&0xffffff)
	}
	name := p["name"]
	if name == "" {
		name = cfg.Name
	}
	m := manifest(cfg, sup, errB == nil, hasCT, hasRGB, name)
	return m, v, nil
}

// Act sends one command and checks its "ok".
func (d *Driver) Act(ctx context.Context, cfg *devices.Config, _, action string, params map[string]any) (devices.Result, error) {
	ctx, cancel := bound(ctx)
	defer cancel()
	sup := supportOf(cfg)
	var method string
	var args []any
	switch action {
	case "turn_on", "turn_off":
		method, args = "set_power", []any{strings.TrimPrefix(action, "turn_"), "smooth", 500}
	case "set_brightness":
		b, ok := params["brightness"].(float64)
		if !ok {
			return devices.Result{}, errors.New("yeelight: no brightness")
		}
		method, args = "set_bright", []any{min(max(int(math.Round(b)), 1), 100), "smooth", 500}
	case "set_color_temp":
		k, ok := params["color_temp"].(float64)
		if !ok {
			return devices.Result{}, errors.New("yeelight: no color temperature")
		}
		method, args = "set_ct_abx", []any{min(max(int(math.Round(k)), ctMin), ctMax), "smooth", 500}
	default:
		return devices.Result{}, fmt.Errorf("yeelight: no action %q", action)
	}
	if !sup.has(method, true) {
		return devices.Result{}, fmt.Errorf("yeelight: the light does not take %s", method)
	}
	c, err := d.dial(ctx, cfg.Addr)
	if errors.Is(err, errRefused) {
		return devices.Result{}, fmt.Errorf("%w: %v", devices.ErrUnreachable, err)
	}
	if err != nil {
		return devices.Result{}, err
	}
	defer c.c.Close()
	res, err := c.call(method, args...)
	var ce *cmdError
	if errors.As(err, &ce) {
		return devices.Result{V: devices.Version, OK: false, Text: ce.Message}, nil
	}
	if err != nil {
		return devices.Result{}, err
	}
	if len(res) == 1 && res[0] == "ok" {
		return devices.Result{V: devices.Version, OK: true}, nil
	}
	b, _ := json.Marshal(res)
	return devices.Result{V: devices.Version, OK: false, Text: string(b)}, nil
}
