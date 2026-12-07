package miio

// spec.go is the MIoT spec of a model: fetched from miot-spec.org, kept
// in Config.Mapping in a compact form, and turned into a manifest by the
// rules of Xiaomi's own Home Assistant integration (ha_xiaomi_home).

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"

	"github.com/Octanium91/home-bot-go/internal/devices"
	"github.com/Octanium91/home-bot-go/internal/devices/wifi"
)

// spec is what the driver keeps of a model's MIoT spec (Config.Mapping).
// Type is "" for a model miot-spec.org has no spec of (a legacy miIO-only
// device).
type spec struct {
	Model    string    `json:"model"`
	Type     string    `json:"type,omitempty"`
	Services []service `json:"s,omitempty"`
}

type service struct {
	IID     int      `json:"i"`
	Name    string   `json:"n"`
	Desc    string   `json:"d,omitempty"`
	Props   []prop   `json:"p,omitempty"`
	Actions []action `json:"a,omitempty"`
}

type prop struct {
	IID    int    `json:"i"`
	Name   string `json:"n"`
	Desc   string `json:"d,omitempty"`
	Format string `json:"f"`
	// Access holds "r", "w" and "n" for read, write and notify.
	Access string    `json:"x"`
	Unit   string    `json:"u,omitempty"`
	Range  []float64 `json:"r,omitempty"`
	List   []choice  `json:"l,omitempty"`
}

type choice struct {
	V float64 `json:"v"`
	D string  `json:"d,omitempty"`
}

// action is a MIoT action without inputs (the only ones kept).
type action struct {
	IID  int    `json:"i"`
	Name string `json:"n"`
	Desc string `json:"d,omitempty"`
}

func (p *prop) readable() bool { return strings.Contains(p.Access, "r") }
func (p *prop) writable() bool { return strings.Contains(p.Access, "w") }

// urnName is the name part of a MIoT URN:
// "urn:miot-spec-v2:property:on:00000006:chuangmi-m3:1" gives "on".
func urnName(urn string) string {
	parts := strings.Split(urn, ":")
	if len(parts) < 4 {
		return ""
	}
	return parts[3]
}

// The formats of a property.
func isInt(f string) bool {
	switch f {
	case "int8", "int16", "int32", "int64", "uint8", "uint16", "uint32", "uint64":
		return true
	}
	return false
}

func isNumber(f string) bool { return isInt(f) || f == "float" }

// The miot-spec.org documents.
type rawIndex struct {
	Instances []struct {
		Model   string `json:"model"`
		Version int    `json:"version"`
		Type    string `json:"type"`
		Status  string `json:"status"`
	} `json:"instances"`
}

type rawInstance struct {
	Type     string `json:"type"`
	Services []struct {
		IID        int    `json:"iid"`
		Type       string `json:"type"`
		Desc       string `json:"description"`
		Properties []struct {
			IID       int       `json:"iid"`
			Type      string    `json:"type"`
			Desc      string    `json:"description"`
			Format    string    `json:"format"`
			Access    []string  `json:"access"`
			Unit      string    `json:"unit"`
			Range     []float64 `json:"value-range"`
			ValueList []struct {
				Value json.Number `json:"value"`
				Desc  string      `json:"description"`
			} `json:"value-list"`
		} `json:"properties"`
		Actions []struct {
			IID  int               `json:"iid"`
			Type string            `json:"type"`
			Desc string            `json:"description"`
			In   []json.RawMessage `json:"in"`
		} `json:"actions"`
	} `json:"services"`
}

// get fetches a JSON document of miot-spec.org into out.
func (d *Driver) get(ctx context.Context, path string, out any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, d.specBase+path, nil)
	if err != nil {
		return err
	}
	resp, err := d.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		io.Copy(io.Discard, io.LimitReader(resp.Body, 4<<10))
		return fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	return json.NewDecoder(io.LimitReader(resp.Body, 64<<20)).Decode(out)
}

// fetchSpec fetches the released spec of model with the highest version;
// a model with none gives a spec without Type.
func (d *Driver) fetchSpec(ctx context.Context, model string) (*spec, error) {
	var idx rawIndex
	if err := d.get(ctx, "/instances?status=released", &idx); err != nil {
		return nil, fmt.Errorf("miio: fetch the MIoT spec of %s: %v: %w", model, err, devices.ErrNoSpec)
	}
	urn, best := "", -1
	for _, in := range idx.Instances {
		if in.Model == model && (in.Status == "" || in.Status == "released") && in.Version > best {
			urn, best = in.Type, in.Version
		}
	}
	if urn == "" {
		return &spec{Model: model}, nil
	}
	var raw rawInstance
	if err := d.get(ctx, "/instance?type="+url.QueryEscape(urn), &raw); err != nil {
		return nil, fmt.Errorf("miio: fetch the MIoT spec of %s: %v: %w", model, err, devices.ErrNoSpec)
	}
	return compact(model, &raw), nil
}

// compact keeps what the driver uses of a spec: every service but the
// device information, readable or writable properties, actions without
// inputs.
func compact(model string, raw *rawInstance) *spec {
	sp := &spec{Model: model, Type: raw.Type}
	for _, rs := range raw.Services {
		name := urnName(rs.Type)
		if rs.IID == 1 || name == "device-information" {
			continue
		}
		s := service{IID: rs.IID, Name: name, Desc: rs.Desc}
		for _, rp := range rs.Properties {
			p := prop{IID: rp.IID, Name: urnName(rp.Type), Desc: rp.Desc, Format: rp.Format, Unit: rp.Unit}
			for _, a := range rp.Access {
				switch a {
				case "read":
					p.Access += "r"
				case "write":
					p.Access += "w"
				case "notify":
					p.Access += "n"
				}
			}
			if !p.readable() && !p.writable() {
				continue
			}
			if len(rp.Range) >= 3 {
				p.Range = rp.Range[:3]
			}
			for _, v := range rp.ValueList {
				f, err := v.Value.Float64()
				if err != nil {
					continue
				}
				p.List = append(p.List, choice{V: f, D: v.Desc})
			}
			s.Props = append(s.Props, p)
		}
		for _, ra := range rs.Actions {
			if len(ra.In) > 0 {
				continue
			}
			s.Actions = append(s.Actions, action{IID: ra.IID, Name: urnName(ra.Type), Desc: ra.Desc})
		}
		if len(s.Props) > 0 || len(s.Actions) > 0 {
			sp.Services = append(sp.Services, s)
		}
	}
	return sp
}

// specOf returns the spec of model: the one cached in cfg.Mapping when it
// is of model, else a fetched one, which it caches.
func (d *Driver) specOf(ctx context.Context, cfg *devices.Config, model string) (*spec, error) {
	if len(cfg.Mapping) > 0 {
		var sp spec
		if json.Unmarshal(cfg.Mapping, &sp) == nil && sp.Model != "" && sp.Model == model {
			return &sp, nil
		}
	}
	sp, err := d.fetchSpec(ctx, model)
	if err != nil {
		return nil, err
	}
	body, err := json.Marshal(sp)
	if err != nil {
		return nil, err
	}
	cfg.Mapping = body
	return sp, nil
}

// propKeys are the vocabulary keys of MIoT property names.
var propKeys = map[string]string{
	"on":                       "on",
	"brightness":               "brightness",
	"color-temperature":        "color_temp",
	"color":                    "color",
	"mode":                     "mode",
	"temperature":              "temperature",
	"relative-humidity":        "humidity",
	"target-temperature":       "target_temp",
	"fan-level":                "fan_speed",
	"illumination":             "illuminance",
	"electric-power":           "power",
	"voltage":                  "voltage",
	"electric-current":         "current",
	"battery-level":            "battery",
	"power-consumption":        "energy",
	"physical-controls-locked": "child_lock",
	"motion-state":             "motion",
	"contact-state":            "contact",
	"countdown-time":           "countdown",
	"fault":                    "fault",
	"status":                   "state",
	"current-position":         "position",
	"target-position":          "position",
	"filter-life-level":        "filter_life",
	"pm2.5-density":            "pm25",
	"co2-density":              "co2",
	"tvoc-density":             "tvoc",
	"alarm":                    "alarm",
}

// setKeys are the vocabulary keys of the actions that set a property.
var setKeys = map[string]string{
	"brightness":  "set_brightness",
	"color_temp":  "set_color_temp",
	"mode":        "set_mode",
	"target_temp": "set_target",
	"fan_speed":   "set_fan_speed",
	"position":    "set_position",
}

// units are how MIoT units are written.
var units = map[string]string{
	"celsius":    "°C",
	"fahrenheit": "°F",
	"kelvin":     "K",
	"percentage": "%",
	"watt":       "W",
	"lux":        "lx",
	"seconds":    "s",
	"minutes":    "min",
	"hours":      "h",
	"days":       "d",
	"pascal":     "Pa",
	"arcdegrees": "°",
	"litre":      "L",
	"metre":      "m",
	"meter":      "m",
	"gram":       "g",
	"kilogram":   "kg",
	"none":       "",
	"rgb":        "",
}

func unitOf(u string) string {
	if s, ok := units[u]; ok {
		return s
	}
	return devices.Clean(u, 16)
}

// deviceKinds are the vocabulary names of MIoT device types.
var deviceKinds = map[string]string{
	"light":           "bulb",
	"outlet":          "plug",
	"switch":          "switch",
	"air-purifier":    "purifier",
	"vacuum":          "vacuum",
	"heater":          "heater",
	"fan":             "fan",
	"thermostat":      "thermo",
	"curtain":         "cover",
	"window-opener":   "cover",
	"airer":           "cover",
	"humidifier":      "humidifier",
	"dehumidifier":    "dehumidifier",
	"air-conditioner": "air_conditioner",
	"camera":          "camera",
	"speaker":         "speaker",
	"gateway":         "gateway",
	"kettle":          "kettle",
}

func kindOf(deviceType string) string {
	name := urnName(deviceType)
	if k, ok := deviceKinds[name]; ok {
		return k
	}
	if strings.HasSuffix(name, "sensor") || strings.HasSuffix(name, "-detector") {
		return "sensor"
	}
	return "device"
}

// enumOf returns the values of a value-list property as they are shown:
// its descriptions, cleaned, made unique, or the numbers themselves; ok is
// false when there are none or too many for an enum.
func enumOf(p *prop) (values []string, ok bool) {
	if len(p.List) == 0 || len(p.List) > 24 || p.Format == "bool" {
		return nil, false
	}
	seen := map[string]bool{}
	for _, c := range p.List {
		v := devices.Clean(c.D, 32)
		num := strconv.FormatFloat(c.V, 'f', -1, 64)
		if v == "" || seen[v] {
			v = devices.Clean(strings.TrimSpace(c.D+" "+num), 32)
		}
		if v == "" || seen[v] {
			v = num
		}
		if seen[v] {
			return nil, false
		}
		seen[v] = true
		values = append(values, v)
	}
	return values, true
}

// The kinds of a manifest action.
const (
	actOn = iota
	actOff
	actSet
	actRun
)

// target is what a state or an action of the manifest is in the spec.
type target struct {
	kind int
	siid int
	iid  int
	p    *prop
}

// model is a manifest built from a spec with what its ids are.
type model struct {
	m       *devices.Manifest
	states  map[string]target
	actions map[string]target
}

// ordered returns the services with the main one first: the one named as
// the device type (a light's light service, an outlet's switch), else
// the first with an "on" property, else the first.
func ordered(sp *spec) []*service {
	main := -1
	kind := urnName(sp.Type)
	for i := range sp.Services {
		n := sp.Services[i].Name
		if n == kind || (kind == "outlet" && n == "switch") {
			main = i
			break
		}
	}
	if main < 0 {
	scan:
		for i := range sp.Services {
			for _, p := range sp.Services[i].Props {
				if p.Name == "on" {
					main = i
					break scan
				}
			}
		}
	}
	out := make([]*service, 0, len(sp.Services))
	if main >= 0 {
		out = append(out, &sp.Services[main])
	}
	for i := range sp.Services {
		if i != main {
			out = append(out, &sp.Services[i])
		}
	}
	return out
}

// titler gives the titles of properties: a vocabulary key belongs to the
// first service that has it and to the other services of the same type
// (numbered as channels when there are several); in a service of another
// type the property is titled by the service and its description, so a
// plug's indicator light does not read as the plug.
type titler struct {
	owner   map[string]string // key → service name
	channel map[string]int    // key + "/" + siid → channel (0: one)
}

func newTitler(svcs []*service) *titler {
	t := &titler{owner: map[string]string{}, channel: map[string]int{}}
	count := map[string]int{}
	for _, s := range svcs {
		seen := map[string]bool{}
		for _, p := range s.Props {
			key := propKeys[p.Name]
			if key == "" || seen[key] {
				continue
			}
			seen[key] = true
			if _, ok := t.owner[key]; !ok {
				t.owner[key] = s.Name
			}
			if t.owner[key] == s.Name {
				count[key]++
				t.channel[key+"/"+strconv.Itoa(s.IID)] = count[key]
			}
		}
	}
	for k, n := range t.channel {
		key, _, _ := strings.Cut(k, "/")
		if count[key] == 1 && n == 1 {
			t.channel[k] = 0
		}
	}
	return t
}

// title returns the vocabulary key and channel of p, or ("", 0) with an
// English title.
func (t *titler) title(s *service, p *prop) (key string, n int, english string) {
	key = propKeys[p.Name]
	desc := devices.Clean(p.Desc, 64)
	if desc == "" {
		desc = p.Name
	}
	if key != "" {
		if n, ok := t.channel[key+"/"+strconv.Itoa(s.IID)]; ok {
			return key, n, ""
		}
		if sd := devices.Clean(s.Desc, 30); sd != "" {
			return "", 0, sd + ": " + desc
		}
	}
	return "", 0, desc
}

// build turns a spec into a manifest: the readable properties are states,
// a writable "on" turns on and off, the other writable properties are set,
// the actions without inputs are buttons.
func build(sp *spec, cfg *devices.Config, fw string) *model {
	md := &model{states: map[string]target{}, actions: map[string]target{}}
	m := wifi.Manifest(devices.BrandXiaomi, kindOf(sp.Type), cfg.Name, sp.Model, fw)
	svcs := ordered(sp)
	tt := newTitler(svcs)
	for _, s := range svcs {
		for i := range s.Props {
			p := &s.Props[i]
			if !isNumber(p.Format) && p.Format != "bool" && p.Format != "string" {
				continue
			}
			key, n, english := tt.title(s, p)
			label := key
			if label == "" {
				label = english
			}
			sid := fmt.Sprintf("s%d_p%d", s.IID, p.IID)
			if p.readable() {
				var st devices.StateDef
				values, isEnum := enumOf(p)
				switch {
				case p.Format == "bool":
					st = wifi.State(sid, label, devices.TypeBool, "", n)
				case isEnum:
					st = wifi.Enum(sid, label, values, n)
				case len(p.List) > 0 || p.Format == "string":
					st = wifi.State(sid, label, devices.TypeText, "", n)
				default:
					st = wifi.State(sid, label, devices.TypeNumber, unitOf(p.Unit), n)
				}
				m.States = append(m.States, st)
				md.states[sid] = target{siid: s.IID, iid: p.IID, p: p}
			}
			if !p.writable() {
				continue
			}
			if p.Name == "on" && p.Format == "bool" {
				on, off := "on_"+sid, "off_"+sid
				if key != "" {
					m.Actions = append(m.Actions, wifi.Action(on, "turn_on", n, false), wifi.Action(off, "turn_off", n, false))
				} else {
					sd := devices.Clean(s.Desc, 50)
					m.Actions = append(m.Actions, wifi.Action(on, "Turn on "+sd, 0, false), wifi.Action(off, "Turn off "+sd, 0, false))
				}
				md.actions[on] = target{kind: actOn, siid: s.IID, iid: p.IID, p: p}
				md.actions[off] = target{kind: actOff, siid: s.IID, iid: p.IID, p: p}
				continue
			}
			param, ok := paramOf(p, label)
			if !ok {
				continue
			}
			aid := "set_" + sid
			akey, an := setKeys[key], n
			if akey == "" {
				t, _ := wifi.Title(label, n)
				akey, an = "Set "+t, 0
			}
			m.Actions = append(m.Actions, wifi.Action(aid, akey, an, false, param))
			md.actions[aid] = target{kind: actSet, siid: s.IID, iid: p.IID, p: p}
		}
		for _, a := range s.Actions {
			aid := fmt.Sprintf("a%d_%d", s.IID, a.IID)
			label := devices.Clean(a.Desc, 64)
			if label == "" {
				label = a.Name
			}
			if a.Name == "toggle" && s == svcs[0] {
				label = "toggle"
			} else if s != svcs[0] {
				if sd := devices.Clean(s.Desc, 30); sd != "" {
					label = sd + ": " + label
				}
			}
			m.Actions = append(m.Actions, wifi.Action(aid, label, 0, false))
			md.actions[aid] = target{kind: actRun, siid: s.IID, iid: a.IID}
		}
	}
	wifi.Limit(m)
	md.m = m
	keep := map[string]bool{}
	for _, s := range m.States {
		keep[s.ID] = true
	}
	for id := range md.states {
		if !keep[id] {
			delete(md.states, id)
		}
	}
	keep = map[string]bool{}
	for _, a := range m.Actions {
		keep[a.ID] = true
	}
	for id := range md.actions {
		if !keep[id] {
			delete(md.actions, id)
		}
	}
	return md
}

// paramOf returns the param that sets p, titled by label.
func paramOf(p *prop, label string) (devices.Param, bool) {
	if p.Format == "bool" {
		t, i18n := wifi.Title(label, 0)
		for k, v := range i18n {
			i18n[k] = devices.Texts{Title: v.Title}
		}
		return devices.Param{ID: "value", Title: t, Type: devices.TypeBool, I18n: i18n}, true
	}
	if values, ok := enumOf(p); ok {
		return wifi.Choice("value", label, values), true
	}
	if len(p.List) > 0 {
		return devices.Param{}, false
	}
	if p.Format == "string" {
		t, _ := wifi.Title(label, 0)
		return devices.Param{ID: "value", Title: t, Type: devices.TypeText, MaxLen: devices.MaxText}, true
	}
	if len(p.Range) == 3 {
		lo, hi, step := p.Range[0], p.Range[1], p.Range[2]
		if step <= 0 && isInt(p.Format) {
			step = 1
		}
		if lo < hi && step > 0 && !math.IsInf(lo, 0) && !math.IsInf(hi, 0) {
			return wifi.Number("value", label, lo, hi, step, unitOf(p.Unit)), true
		}
	}
	return devices.Param{}, false
}

// stateValue turns what a device answered for p into a state value; ok is
// false for one the manifest cannot show.
func stateValue(p *prop, v any) (any, bool) {
	switch p.Format {
	case "bool":
		switch x := v.(type) {
		case bool:
			return x, true
		case float64:
			return x != 0, true
		}
		return nil, false
	case "string":
		s, ok := v.(string)
		return devices.Clean(s, devices.MaxText), ok
	}
	f, ok := v.(float64)
	if !ok {
		return nil, false
	}
	if len(p.List) == 0 {
		return f, true
	}
	values, isEnum := enumOf(p)
	for i, c := range p.List {
		if c.V == f {
			if isEnum {
				return values[i], true
			}
			if d := devices.Clean(c.D, devices.MaxText); d != "" {
				return d, true
			}
		}
	}
	if isEnum {
		return nil, false
	}
	return strconv.FormatFloat(f, 'f', -1, 64), true
}

// wireValue turns a checked param into the value p is set with.
func wireValue(p *prop, v any) (any, error) {
	switch p.Format {
	case "bool":
		if b, ok := v.(bool); ok {
			return b, nil
		}
	case "string":
		if s, ok := v.(string); ok {
			return s, nil
		}
	default:
		if s, ok := v.(string); ok {
			values, _ := enumOf(p)
			for i, x := range values {
				if x == s {
					return wireNumber(p, p.List[i].V), nil
				}
			}
		}
		if f, ok := v.(float64); ok {
			return wireNumber(p, f), nil
		}
	}
	return nil, fmt.Errorf("miio: a value %v for %s", v, p.Name)
}

func wireNumber(p *prop, f float64) any {
	if isInt(p.Format) {
		return int64(math.Round(f))
	}
	return f
}

// sortedIDs returns the keys of a map of targets in order.
func sortedIDs(m map[string]target) []string {
	ids := make([]string, 0, len(m))
	for id := range m {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	return ids
}
