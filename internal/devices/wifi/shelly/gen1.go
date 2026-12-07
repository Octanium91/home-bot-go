package shelly

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/Octanium91/home-bot-go/internal/devices"
	"github.com/Octanium91/home-bot-go/internal/devices/wifi"
)

// Gen1 (https://shelly-api-docs.shelly.cloud/gen1/): GET /status tells
// the state, GET /relay/N?turn=on|off, /roller/N?go=open|close|stop|to_pos
// &roller_pos=P and /light/N?turn=on|off&brightness=B act; a device with
// "auth" on takes HTTP basic auth.

// status1 is the part of a Gen1 /status the driver maps.
type status1 struct {
	WiFi *struct {
		RSSI *float64 `json:"rssi"`
	} `json:"wifi_sta"`
	Relays []struct {
		IsOn *bool `json:"ison"`
	} `json:"relays"`
	// Meters: power in W, total in watt-minutes.
	Meters []struct {
		Power *float64 `json:"power"`
		Total *float64 `json:"total"`
	} `json:"meters"`
	// EMeters (Shelly EM, 3EM): total in Wh.
	EMeters []struct {
		Power   *float64 `json:"power"`
		Voltage *float64 `json:"voltage"`
		Current *float64 `json:"current"`
		Total   *float64 `json:"total"`
	} `json:"emeters"`
	Rollers []struct {
		State       *string  `json:"state"`
		CurrentPos  *float64 `json:"current_pos"`
		Positioning *bool    `json:"positioning"`
	} `json:"rollers"`
	Lights []struct {
		IsOn       *bool    `json:"ison"`
		Brightness *float64 `json:"brightness"`
	} `json:"lights"`
	Inputs []struct {
		Input *float64 `json:"input"`
	} `json:"inputs"`
	Tmp *struct {
		TC      *float64 `json:"tC"`
		IsValid *bool    `json:"is_valid"`
	} `json:"tmp"`
	// Hum is the humidity of the Shelly H&T.
	Hum *struct {
		Value *float64 `json:"value"`
	} `json:"hum"`
	Bat *struct {
		Value *float64 `json:"value"`
	} `json:"bat"`
}

// rollerStates are the values of a Gen1 roller's state.
var rollerStates = []string{"open", "close", "stop"}

// gen1Auth splits a Gen1 secret into its user and password.
func gen1Auth(secret string) (user, password string) {
	if u, p, ok := strings.Cut(secret, ":"); ok && u != "" {
		return u, p
	}
	return "admin", secret
}

// get1 asks a Gen1 path and decodes the answer into out (when not nil).
func (d *Driver) get1(ctx context.Context, addr, secret, path string, q url.Values, out any) error {
	u := "http://" + addr + path
	if len(q) > 0 {
		u += "?" + q.Encode()
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return err
	}
	if secret != "" {
		req.SetBasicAuth(gen1Auth(secret))
	}
	resp, err := d.client.Do(req)
	if err != nil {
		return unreachable(err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxBody))
	if err != nil {
		return unreachable(err)
	}
	switch {
	case resp.StatusCode == http.StatusUnauthorized:
		return devices.ErrAuth
	case resp.StatusCode != http.StatusOK:
		return &gen1Error{status: resp.StatusCode, text: strings.TrimSpace(string(body))}
	}
	if out == nil {
		return nil
	}
	if err := json.Unmarshal(body, out); err != nil {
		return fmt.Errorf("shelly: %s: %w", path, err)
	}
	return nil
}

// gen1Error is a Gen1 device refusing a request.
type gen1Error struct {
	status int
	text   string
}

func (e *gen1Error) Error() string { return fmt.Sprintf("shelly: HTTP %d: %s", e.status, e.text) }

func (d *Driver) build1(ctx context.Context, cfg *devices.Config, secret string) (*built, error) {
	var st status1
	if err := d.get1(ctx, cfg.Addr, secret, "/status", nil, &st); err != nil {
		return nil, err
	}
	act := func(path string, q url.Values) runFunc {
		return func(ctx context.Context, _ map[string]any) (devices.Result, error) {
			return d.act1(ctx, cfg.Addr, secret, path, q)
		}
	}
	var c collector
	kinds := map[string]bool{}
	meter := func(i int) {
		if i < len(st.Meters) {
			m := st.Meters[i]
			var e *energy
			if m.Total != nil {
				wh := *m.Total / 60 // watt-minutes
				e = &energy{Total: &wh}
			}
			meters(&c, i+1, m.Power, nil, nil, e)
		}
	}
	if len(st.Rollers) > 0 {
		// A device in roller mode drives its relays as a roller.
		for i, r := range st.Rollers {
			kinds["cover"] = true
			ch, path := i+1, "/roller/"+strconv.Itoa(i)
			if r.State != nil {
				c.enum("state", ch, rollerStates, *r.State)
			}
			if r.CurrentPos != nil && (r.Positioning == nil || *r.Positioning) {
				c.state("position", ch, devices.TypeNumber, "%", *r.CurrentPos)
			}
			for _, g := range []struct{ key, mode string }{{"open", "open"}, {"close", "close"}, {"stop", "stop"}} {
				c.action(g.key, ch, true, act(path, url.Values{"go": {g.mode}}))
			}
			if r.Positioning != nil && *r.Positioning {
				c.action("set_position", ch, true, func(ctx context.Context, p map[string]any) (devices.Result, error) {
					v, err := num(p, "position")
					if err != nil {
						return devices.Result{}, err
					}
					q := url.Values{"go": {"to_pos"}, "roller_pos": {strconv.Itoa(int(math.Round(v)))}}
					return d.act1(ctx, cfg.Addr, secret, path, q)
				}, wifi.Number("position", "position", 0, 100, 1, "%"))
			}
			meter(i)
		}
	} else {
		for i, r := range st.Relays {
			kinds["switch"] = true
			ch, path := i+1, "/relay/"+strconv.Itoa(i)
			if r.IsOn != nil {
				c.state("on", ch, devices.TypeBool, "", *r.IsOn)
			}
			c.action("turn_on", ch, false, act(path, url.Values{"turn": {"on"}}))
			c.action("turn_off", ch, false, act(path, url.Values{"turn": {"off"}}))
			meter(i)
		}
	}
	for i, l := range st.Lights {
		kinds["light"] = true
		ch, path := i+1, "/light/"+strconv.Itoa(i)
		if l.IsOn != nil {
			c.state("on", ch, devices.TypeBool, "", *l.IsOn)
		}
		if l.Brightness != nil {
			c.state("brightness", ch, devices.TypeNumber, "%", *l.Brightness)
		}
		c.action("turn_on", ch, false, act(path, url.Values{"turn": {"on"}}))
		c.action("turn_off", ch, false, act(path, url.Values{"turn": {"off"}}))
		if l.Brightness != nil {
			c.action("set_brightness", ch, false, func(ctx context.Context, p map[string]any) (devices.Result, error) {
				v, err := num(p, "brightness")
				if err != nil {
					return devices.Result{}, err
				}
				q := url.Values{"turn": {"on"}, "brightness": {strconv.Itoa(int(math.Round(v)))}}
				return d.act1(ctx, cfg.Addr, secret, path, q)
			}, wifi.Number("brightness", "brightness", 1, 100, 1, "%"))
		}
		if len(st.Relays) == 0 && len(st.Rollers) == 0 {
			meter(i)
		}
	}
	for i, e := range st.EMeters {
		kinds["meter"] = true
		var en *energy
		if e.Total != nil {
			en = &energy{Total: e.Total}
		}
		meters(&c, i+1, e.Power, e.Voltage, e.Current, en)
	}
	for i, in := range st.Inputs {
		if in.Input != nil {
			c.state("input", i+1, devices.TypeBool, "", *in.Input != 0)
		}
	}
	if st.Tmp != nil && st.Tmp.TC != nil && (st.Tmp.IsValid == nil || *st.Tmp.IsValid) {
		c.state("temperature", 0, devices.TypeNumber, "°C", *st.Tmp.TC)
	}
	if st.Hum != nil && st.Hum.Value != nil {
		kinds["sensor"] = true
		c.state("humidity", 0, devices.TypeNumber, "%", *st.Hum.Value)
	}
	if st.Bat != nil && st.Bat.Value != nil {
		c.state("battery", 0, devices.TypeNumber, "%", *st.Bat.Value)
	}
	if st.WiFi != nil && st.WiFi.RSSI != nil {
		c.state("signal", 0, devices.TypeNumber, "dBm", *st.WiFi.RSSI)
	}
	m := wifi.Manifest(devices.BrandShelly, kindOf(kinds, cfg.Model), "", cfg.Model, cfg.Version)
	return c.build(m), nil
}

// act1 runs a Gen1 action: a device's refusal is a failed result.
func (d *Driver) act1(ctx context.Context, addr, secret, path string, q url.Values) (devices.Result, error) {
	err := d.get1(ctx, addr, secret, path, q, nil)
	if ge, ok := err.(*gen1Error); ok {
		return devices.Result{V: devices.Version, OK: false, Text: clipText(ge.text)}, nil
	}
	if err != nil {
		return devices.Result{}, err
	}
	return devices.Result{V: devices.Version, OK: true}, nil
}
