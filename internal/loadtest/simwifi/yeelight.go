//go:build loadtest

package simwifi

import (
	"bufio"
	"encoding/json"
	"fmt"
	"net"
	"strconv"
	"strings"
	"time"

	"github.com/Octanium91/home-bot-go/internal/devices"
	"github.com/Octanium91/home-bot-go/internal/loadtest/simnet"
)

// Yeelight is a Yeelight light with LAN control on: JSON lines over TCP on
// port 55443, as the driver in internal/devices/wifi/yeelight speaks them.
// It has no secret.
//
// A read is get_prop. The driver's Probe asks the same get_prop, so a
// probe counts as a read too.
type Yeelight struct {
	*base
	id      string // "0x" and 16 hex digits
	model   string
	support string
	ln      *simnet.Listener

	// The state, under mu.
	on     bool
	bright int
	ct     int // K
	rgb    int
	lname  string
}

const yeelightFW = "18"

// The methods each model takes (the "support" of the search answer).
const (
	supportWhite = "get_prop set_default set_power toggle set_bright start_cf stop_cf set_scene cron_add cron_get cron_del set_adjust set_name"
	supportColor = "get_prop set_default set_power toggle set_bright start_cf stop_cf set_scene cron_add cron_get cron_del set_adjust set_name set_ct_abx set_rgb set_hsv"
)

// NewYeelight starts a Yeelight. Variant "white" (model "mono":
// brightness only) or "color" (model "color": brightness, colour
// temperature and colour).
func NewYeelight(s Spec) (*Yeelight, error) {
	y := &Yeelight{base: newBase(s, devices.BrandYeelight)}
	y.secret = ""
	switch s.Variant {
	case "white", "":
		y.model, y.support = "mono", supportWhite
	case "color":
		y.model, y.support = "color", supportColor
	default:
		return nil, fmt.Errorf("simwifi: yeelight variant %q", s.Variant)
	}
	y.id = "0x0000" + strings.ToLower(macOf(s.ID))
	y.bright, y.ct, y.rgb, y.lname = 80, 4000, 0xff8800, s.Name
	ln, err := simnet.ListenTCP(s.listenAddr(portYeelight), y.beh, y.serve)
	if err != nil {
		return nil, err
	}
	y.ln, y.closer, y.addr = ln, ln, ln.Addr()
	return y, nil
}

// MakerID is the Found.ID the driver's Discover derives: the id of the
// search answer, "0x" and 16 hex digits. (A Probe by address finds the
// address as its id.)
func (y *Yeelight) MakerID() string { return y.id }

// SetSecret does nothing: a Yeelight has no secret.
func (y *Yeelight) SetSecret(string) {}

// Config is what a device seeded into the database stores.
func (y *Yeelight) Config() devices.Config {
	return devices.Config{Brand: devices.BrandYeelight, ID: y.id, Addr: y.addr, Model: y.model, Name: y.name,
		Version: yeelightFW, Extra: map[string]string{"support": y.support}}
}

func (y *Yeelight) color() bool { return y.model == "color" }

// props returns the properties now; j is the jitter of a read. Call with
// mu held.
func (y *Yeelight) props(j int) map[string]string {
	p := map[string]string{"power": "off", "bright": "", "ct": "", "rgb": "", "color_mode": "", "name": y.lname}
	if y.on {
		p["power"] = "on"
	}
	b := y.bright
	if !y.color() && j%2 == 1 {
		// What changes of a white light: its brightness by one.
		if b > 1 {
			b--
		} else {
			b++
		}
	}
	p["bright"] = strconv.Itoa(b)
	if y.color() {
		p["ct"] = strconv.Itoa(y.ct - j)
		p["rgb"] = strconv.Itoa(y.rgb)
		p["color_mode"] = "2"
	}
	return p
}

// YeelightSearchReply is the answer of y to the search of section 3.1 of
// the spec, as the driver's Discover parses it.
func YeelightSearchReply(y *Yeelight) []byte {
	y.mu.Lock()
	p := y.props(0)
	y.mu.Unlock()
	var b strings.Builder
	b.WriteString("HTTP/1.1 200 OK\r\nCache-Control: max-age=3600\r\nDate: \r\nExt: \r\n")
	b.WriteString("Location: yeelight://" + y.addr + "\r\nServer: POSIX UPnP/1.0 YGLC/1\r\n")
	b.WriteString("id: " + y.id + "\r\nmodel: " + y.model + "\r\nfw_ver: " + yeelightFW + "\r\nsupport: " + y.support + "\r\n")
	for _, k := range []string{"power", "bright", "color_mode", "ct", "rgb"} {
		b.WriteString(k + ": " + p[k] + "\r\n")
	}
	b.WriteString("hue: 0\r\nsat: 0\r\nname: " + p["name"] + "\r\n")
	return []byte(b.String())
}

// lineTimeout drops a connection that sends nothing for this long.
const lineTimeout = 30 * time.Second

func (y *Yeelight) serve(c net.Conn) {
	defer c.Close()
	r := bufio.NewReader(c)
	for {
		c.SetReadDeadline(time.Now().Add(lineTimeout))
		line, err := r.ReadString('\n')
		if err != nil {
			return
		}
		var cmd struct {
			ID     *int   `json:"id"`
			Method string `json:"method"`
			Params []any  `json:"params"`
		}
		if json.Unmarshal([]byte(line), &cmd) != nil || cmd.ID == nil {
			y.stats.Other()
			fmt.Fprintf(c, "{\"id\":0, \"error\":{\"code\":-1, \"message\":\"invalid command\"}}\r\n")
			continue
		}
		if !y.supports(cmd.Method) {
			y.stats.Other()
			fmt.Fprintf(c, "{\"id\":%d, \"error\":{\"code\":-1, \"message\":\"method not supported\"}}\r\n", *cmd.ID)
			continue
		}
		if cmd.Method == "get_prop" {
			y.stats.Read()
			y.mu.Lock()
			p := y.props(y.tick())
			y.mu.Unlock()
			res := make([]string, len(cmd.Params))
			for i, k := range cmd.Params {
				if s, ok := k.(string); ok {
					res[i] = p[s]
				}
			}
			b, _ := json.Marshal(res)
			fmt.Fprintf(c, "{\"id\":%d, \"result\":%s}\r\n", *cmd.ID, b)
			continue
		}
		action, changed, err := y.act(cmd.Method, cmd.Params)
		if err != nil {
			y.stats.Other()
			fmt.Fprintf(c, "{\"id\":%d, \"error\":{\"code\":-1, \"message\":%q}}\r\n", *cmd.ID, err.Error())
			continue
		}
		y.stats.Acted(action)
		fmt.Fprintf(c, "{\"id\":%d, \"result\":[\"ok\"]}\r\n", *cmd.ID)
		if len(changed) > 0 {
			b, _ := json.Marshal(map[string]any{"method": "props", "params": changed})
			c.Write(append(b, '\r', '\n'))
		}
	}
}

func (y *Yeelight) supports(method string) bool {
	for _, m := range strings.Fields(y.support) {
		if m == method {
			return true
		}
	}
	return false
}

// intParam reads params[0] as a whole number.
func intParam(params []any) (int, bool) {
	if len(params) == 0 {
		return 0, false
	}
	f, ok := params[0].(float64)
	return int(f), ok && f == float64(int(f))
}

// act carries out a command and returns the action's name and what
// changed.
func (y *Yeelight) act(method string, params []any) (string, map[string]any, error) {
	y.mu.Lock()
	defer y.mu.Unlock()
	bad := fmt.Errorf("invalid params")
	switch method {
	case "set_power":
		if len(params) == 0 || params[0] != "on" && params[0] != "off" {
			return "", nil, bad
		}
		y.on = params[0] == "on"
		return "turn_" + params[0].(string), map[string]any{"power": params[0]}, nil
	case "toggle":
		y.on = !y.on
		return "toggle", map[string]any{"power": map[bool]string{true: "on", false: "off"}[y.on]}, nil
	case "set_bright":
		n, ok := intParam(params)
		if !ok || n < 1 || n > 100 {
			return "", nil, bad
		}
		y.bright = n
		return "set_brightness", map[string]any{"bright": n}, nil
	case "set_ct_abx":
		n, ok := intParam(params)
		if !ok || n < 1700 || n > 6500 {
			return "", nil, bad
		}
		y.ct = n
		return "set_color_temp", map[string]any{"ct": n, "color_mode": 2}, nil
	case "set_rgb":
		n, ok := intParam(params)
		if !ok || n < 0 || n > 0xffffff {
			return "", nil, bad
		}
		y.rgb = n
		return "set_color", map[string]any{"rgb": n, "color_mode": 1}, nil
	case "set_name":
		if len(params) == 0 {
			return "", nil, bad
		}
		s, ok := params[0].(string)
		if !ok {
			return "", nil, bad
		}
		y.lname = s
		return "set_name", map[string]any{"name": s}, nil
	}
	// Supported but not simulated: taken and ignored.
	return method, nil, nil
}
