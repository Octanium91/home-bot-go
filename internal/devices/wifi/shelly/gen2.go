package shelly

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"math/big"
	"net/http"
	"sort"
	"strconv"
	"strings"

	"github.com/Octanium91/home-bot-go/internal/devices"
	"github.com/Octanium91/home-bot-go/internal/devices/wifi"
)

// rpc is one exchange of calls with a Gen2+ device over HTTP. It keeps
// the digest challenge between its calls, so a Read authenticates once.
//
// Auth (https://shelly-api-docs.shelly.cloud/gen2/General/Authentication/):
// a protected device answers 401 with
// `WWW-Authenticate: Digest qop="auth", realm="<device id>", nonce="...",
// algorithm=SHA-256`; the request is sent again with the digest of user
// "admin": ha1 = SHA256(admin:realm:password), ha2 = SHA256(POST:/rpc),
// response = SHA256(ha1:nonce:nc:cnonce:auth:ha2). It goes in a standard
// Authorization header (the docs' `curl --anyauth -u admin:pass` does the
// same). A 401 to the digest is a wrong password, unless the challenge
// says stale=true (the nonce expired); 429 is the device throttling
// failed attempts.
type rpc struct {
	d        *Driver
	addr     string
	password string
	chal     map[string]string
	nc       int
	next     int
}

// rpcError is an error a device answered to a call.
type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

func (e *rpcError) Error() string { return fmt.Sprintf("shelly: %s (%d)", e.Message, e.Code) }

// call runs method with params and decodes its result into out.
func (r *rpc) call(ctx context.Context, method string, params any, out any) error {
	r.next++
	frame := map[string]any{"id": r.next, "method": method}
	if params != nil {
		frame["params"] = params
	}
	body, err := json.Marshal(frame)
	if err != nil {
		return err
	}
	for attempt := 0; ; attempt++ {
		status, hdr, resp, err := r.post(ctx, body)
		if err != nil {
			return err
		}
		switch status {
		case http.StatusUnauthorized:
			chal := parseChallenge(hdr.Get("WWW-Authenticate"))
			if chal == nil || r.password == "" {
				return devices.ErrAuth
			}
			stale := strings.EqualFold(chal["stale"], "true")
			if r.chal != nil && !stale || attempt >= 2 {
				return devices.ErrAuth
			}
			r.chal, r.nc = chal, 0
			continue
		case http.StatusTooManyRequests:
			return errors.New("shelly: the device refuses logins for a while after wrong passwords")
		}
		var ans struct {
			Result json.RawMessage `json:"result"`
			Error  *rpcError       `json:"error"`
		}
		if err := json.Unmarshal(resp, &ans); err != nil {
			return fmt.Errorf("shelly: %s: HTTP %d", method, status)
		}
		if ans.Error != nil {
			return ans.Error
		}
		if out == nil {
			return nil
		}
		return json.Unmarshal(ans.Result, out)
	}
}

func (r *rpc) post(ctx context.Context, body []byte) (int, http.Header, []byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://"+r.addr+"/rpc", bytes.NewReader(body))
	if err != nil {
		return 0, nil, nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	if r.chal != nil {
		req.Header.Set("Authorization", r.authorization())
	}
	resp, err := r.d.client.Do(req)
	if err != nil {
		return 0, nil, nil, unreachable(err)
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, maxBody))
	if err != nil {
		return 0, nil, nil, unreachable(err)
	}
	return resp.StatusCode, resp.Header, b, nil
}

func sha(s string) string {
	h := sha256.Sum256([]byte(s))
	return hex.EncodeToString(h[:])
}

// authorization is the Authorization header for the next request.
func (r *rpc) authorization() string {
	r.nc++
	n, _ := rand.Int(rand.Reader, big.NewInt(math.MaxInt32))
	cnonce := strconv.FormatInt(n.Int64(), 10)
	nc := fmt.Sprintf("%08x", r.nc)
	realm, nonce := r.chal["realm"], r.chal["nonce"]
	ha1 := sha("admin:" + realm + ":" + r.password)
	ha2 := sha("POST:/rpc")
	resp := sha(ha1 + ":" + nonce + ":" + nc + ":" + cnonce + ":auth:" + ha2)
	return fmt.Sprintf(`Digest username="admin", realm="%s", nonce="%s", uri="/rpc", algorithm=SHA-256, response="%s", qop=auth, nc=%s, cnonce="%s"`,
		realm, nonce, resp, nc, cnonce)
}

// parseChallenge reads a Digest WWW-Authenticate header.
func parseChallenge(h string) map[string]string {
	rest, ok := cutPrefixFold(strings.TrimSpace(h), "digest ")
	if !ok {
		return nil
	}
	out := map[string]string{}
	for rest != "" {
		rest = strings.TrimLeft(rest, " ,")
		k, v, ok := strings.Cut(rest, "=")
		if !ok {
			break
		}
		k = strings.ToLower(strings.TrimSpace(k))
		v = strings.TrimLeft(v, " ")
		if strings.HasPrefix(v, `"`) {
			end := strings.Index(v[1:], `"`)
			if end < 0 {
				out[k] = v[1:]
				break
			}
			out[k], rest = v[1:1+end], v[2+end:]
		} else {
			val, after, _ := strings.Cut(v, ",")
			out[k], rest = strings.TrimSpace(val), after
		}
	}
	if out["nonce"] == "" || out["realm"] == "" {
		return nil
	}
	return out
}

func cutPrefixFold(s, prefix string) (string, bool) {
	if len(s) >= len(prefix) && strings.EqualFold(s[:len(prefix)], prefix) {
		return s[len(prefix):], true
	}
	return s, false
}

// devInfo is the part of Shelly.GetDeviceInfo the driver uses.
type devInfo struct {
	ID    string  `json:"id"`
	Name  *string `json:"name"`
	Model string  `json:"model"`
	App   string  `json:"app"`
	Ver   string  `json:"ver"`
}

// Component statuses of Shelly.GetStatus, as the component docs define
// them (gen2/ComponentsAndServices/<Component>).
type (
	energy struct {
		Total *float64 `json:"total"` // Wh
	}
	temp struct {
		TC *float64 `json:"tC"`
	}
	// meterStatus holds the fields of every component the driver maps:
	// Switch, Light, Cover, PM1, EM1, EM, Temperature, Humidity and
	// DevicePower (Input is read on its own: its state may be null).
	meterStatus struct {
		Output      *bool    `json:"output"`
		Brightness  *float64 `json:"brightness"`
		APower      *float64 `json:"apower"`
		Voltage     *float64 `json:"voltage"`
		Current     *float64 `json:"current"`
		AEnergy     *energy  `json:"aenergy"`
		Temperature *temp    `json:"temperature"`
		// Cover.
		State      *string  `json:"state"`
		CurrentPos *float64 `json:"current_pos"`
		PosControl *bool    `json:"pos_control"`
		// EM1.
		ActPower *float64 `json:"act_power"`
		// EM.
		TotalActPower *float64 `json:"total_act_power"`
		AVoltage      *float64 `json:"a_voltage"`
		TotalCurrent  *float64 `json:"total_current"`
		// Temperature, Humidity.
		TC *float64 `json:"tC"`
		RH *float64 `json:"rh"`
		// DevicePower.
		Battery *struct {
			Percent *float64 `json:"percent"`
		} `json:"battery"`
	}
)

// coverStates are the values of Cover's state.
var coverStates = []string{"open", "closed", "opening", "closing", "stopped", "calibrating"}

// component is "type:id" of Shelly.GetStatus.
type component struct {
	typ string
	id  int
	raw json.RawMessage
}

// order is the order the components are shown in.
var order = map[string]int{"switch": 0, "light": 1, "cover": 2, "pm1": 3, "em1": 4, "em": 5, "input": 6, "temperature": 7, "humidity": 8, "devicepower": 9}

func (d *Driver) build2(ctx context.Context, cfg *devices.Config, secret string) (*built, error) {
	r := &rpc{d: d, addr: cfg.Addr, password: secret}
	var info devInfo
	if err := r.call(ctx, "Shelly.GetDeviceInfo", nil, &info); err != nil {
		return nil, err
	}
	var status map[string]json.RawMessage
	if err := r.call(ctx, "Shelly.GetStatus", nil, &status); err != nil {
		return nil, err
	}
	var comps []component
	for k, v := range status {
		typ, n, ok := strings.Cut(k, ":")
		if !ok {
			continue
		}
		if _, known := order[typ]; !known {
			continue
		}
		id, err := strconv.Atoi(n)
		if err != nil {
			continue
		}
		comps = append(comps, component{typ, id, v})
	}
	sort.Slice(comps, func(i, j int) bool {
		if comps[i].typ != comps[j].typ {
			return order[comps[i].typ] < order[comps[j].typ]
		}
		return comps[i].id < comps[j].id
	})

	var c collector
	kinds := map[string]bool{}
	setOn := func(method string, id int, on bool) runFunc {
		return func(ctx context.Context, _ map[string]any) (devices.Result, error) {
			return r.act(ctx, method, map[string]any{"id": id, "on": on})
		}
	}
	for _, cp := range comps {
		// Add-on sensors are numbered from 100.
		ch := cp.id + 1
		if cp.id >= 100 {
			ch = cp.id - 99
		}
		if cp.typ == "input" {
			// The state of an input is a bool, or null for an analog or a
			// counting one.
			var in struct {
				State any `json:"state"`
			}
			if json.Unmarshal(cp.raw, &in) == nil {
				if b, ok := in.State.(bool); ok {
					c.state("input", ch, devices.TypeBool, "", b)
				}
			}
			continue
		}
		var s meterStatus
		if json.Unmarshal(cp.raw, &s) != nil {
			continue
		}
		id := cp.id
		switch cp.typ {
		case "switch", "light":
			kinds[cp.typ] = true
			method := "Switch.Set"
			if cp.typ == "light" {
				method = "Light.Set"
			}
			if s.Output != nil {
				c.state("on", ch, devices.TypeBool, "", *s.Output)
			}
			if cp.typ == "light" && s.Brightness != nil {
				c.state("brightness", ch, devices.TypeNumber, "%", *s.Brightness)
			}
			c.action("turn_on", ch, false, setOn(method, id, true))
			c.action("turn_off", ch, false, setOn(method, id, false))
			if cp.typ == "light" && s.Brightness != nil {
				c.action("set_brightness", ch, false, func(ctx context.Context, p map[string]any) (devices.Result, error) {
					v, err := num(p, "brightness")
					if err != nil {
						return devices.Result{}, err
					}
					return r.act(ctx, "Light.Set", map[string]any{"id": id, "on": true, "brightness": int(math.Round(v))})
				}, wifi.Number("brightness", "brightness", 1, 100, 1, "%"))
			}
			meters(&c, ch, s.APower, s.Voltage, s.Current, s.AEnergy)
		case "cover":
			kinds["cover"] = true
			if s.State != nil {
				c.enum("state", ch, coverStates, *s.State)
			}
			if s.CurrentPos != nil {
				c.state("position", ch, devices.TypeNumber, "%", *s.CurrentPos)
			}
			for _, a := range []struct{ key, method string }{{"open", "Cover.Open"}, {"close", "Cover.Close"}, {"stop", "Cover.Stop"}} {
				method := a.method
				c.action(a.key, ch, true, func(ctx context.Context, _ map[string]any) (devices.Result, error) {
					return r.act(ctx, method, map[string]any{"id": id})
				})
			}
			if s.PosControl != nil && *s.PosControl {
				c.action("set_position", ch, true, func(ctx context.Context, p map[string]any) (devices.Result, error) {
					v, err := num(p, "position")
					if err != nil {
						return devices.Result{}, err
					}
					return r.act(ctx, "Cover.GoToPosition", map[string]any{"id": id, "pos": int(math.Round(v))})
				}, wifi.Number("position", "position", 0, 100, 1, "%"))
			}
			meters(&c, ch, s.APower, s.Voltage, s.Current, s.AEnergy)
		case "pm1":
			kinds["meter"] = true
			meters(&c, ch, s.APower, s.Voltage, s.Current, s.AEnergy)
		case "em1":
			kinds["meter"] = true
			meters(&c, ch, s.ActPower, s.Voltage, s.Current, nil)
		case "em":
			kinds["meter"] = true
			// The total of the phases; the voltage of phase A.
			meters(&c, ch, s.TotalActPower, s.AVoltage, s.TotalCurrent, nil)
		case "temperature":
			kinds["sensor"] = true
			if s.TC != nil {
				c.state("temperature", ch, devices.TypeNumber, "°C", *s.TC)
			}
		case "humidity":
			kinds["sensor"] = true
			if s.RH != nil {
				c.state("humidity", ch, devices.TypeNumber, "%", *s.RH)
			}
		case "devicepower":
			if s.Battery != nil && s.Battery.Percent != nil {
				c.state("battery", ch, devices.TypeNumber, "%", *s.Battery.Percent)
			}
		}
		if s.Temperature != nil && s.Temperature.TC != nil {
			c.state("temperature", ch, devices.TypeNumber, "°C", *s.Temperature.TC)
		}
	}
	if raw, ok := status["wifi"]; ok {
		var w struct {
			RSSI *float64 `json:"rssi"`
		}
		if json.Unmarshal(raw, &w) == nil && w.RSSI != nil {
			c.state("signal", 0, devices.TypeNumber, "dBm", *w.RSSI)
		}
	}

	name := ""
	if info.Name != nil {
		name = *info.Name
	}
	model := info.Model
	if model == "" {
		model = cfg.Model
	}
	if info.Ver != "" {
		cfg.Version = info.Ver
	}
	m := wifi.Manifest(devices.BrandShelly, kindOf(kinds, model), name, model, info.Ver)
	return c.build(m), nil
}

// meters adds the readings of a metering channel.
func meters(c *collector, ch int, power, voltage, current *float64, e *energy) {
	if power != nil {
		c.state("power", ch, devices.TypeNumber, "W", *power)
	}
	if voltage != nil {
		c.state("voltage", ch, devices.TypeNumber, "V", *voltage)
	}
	if current != nil {
		c.state("current", ch, devices.TypeNumber, "A", *current)
	}
	if e != nil && e.Total != nil {
		c.state("energy", ch, devices.TypeNumber, "kWh", round3(*e.Total/1000))
	}
}

func round3(v float64) float64 { return math.Round(v*1000) / 1000 }

// kindOf names a device without a name of its own by what it has.
func kindOf(kinds map[string]bool, model string) string {
	switch {
	case kinds["cover"]:
		return "cover"
	case kinds["light"]:
		return "dimmer"
	case kinds["switch"]:
		if strings.Contains(strings.ToLower(model), "plug") {
			return "plug"
		}
		return "relay"
	case kinds["meter"]:
		return "meter"
	case kinds["sensor"]:
		return "sensor"
	}
	return "device"
}

// act runs an action call: a device's refusal is a failed result, not an
// error.
func (r *rpc) act(ctx context.Context, method string, params map[string]any) (devices.Result, error) {
	err := r.call(ctx, method, params, nil)
	var re *rpcError
	if errors.As(err, &re) {
		return devices.Result{V: devices.Version, OK: false, Text: clipText(re.Message)}, nil
	}
	if err != nil {
		return devices.Result{}, err
	}
	return devices.Result{V: devices.Version, OK: true}, nil
}

func clipText(s string) string {
	r := []rune(s)
	if len(r) > devices.MaxText {
		return string(r[:devices.MaxText])
	}
	return s
}
