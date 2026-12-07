package tuya

// manifest.go turns data points into what the bot shows of a device: with
// the mapping of devices.json the codes say what each data point is; without
// one the layout of the data points is matched against the templates of
// tinytuya's README (plug, bulb, dimmer), else every data point is shown as
// it is.

import (
	"encoding/json"
	"fmt"
	"math"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"github.com/Octanium91/home-bot-go/internal/devices"
	"github.com/Octanium91/home-bot-go/internal/devices/wifi"
)

// stateRule is a state and how its value comes from the data points.
type stateRule struct {
	def devices.StateDef
	get func(dps map[string]any) (any, bool)
}

// actionRule is an action and the data points it sets.
type actionRule struct {
	def devices.ActionDef
	set func(params map[string]any) map[string]any
}

// plan is what the driver makes of a device.
type plan struct {
	kind    string
	confirm bool
	states  []stateRule
	actions []actionRule
	ids     map[string]bool
}

func newPlan() *plan { return &plan{ids: map[string]bool{}} }

// addState adds a state; when its id is taken it becomes "dp_<dp>", and is
// dropped when that is taken too.
func (p *plan) addState(r stateRule, dp string) {
	if p.ids["s:"+r.def.ID] {
		r.def.ID = "dp_" + dp
		if p.ids["s:"+r.def.ID] {
			return
		}
	}
	p.ids["s:"+r.def.ID] = true
	p.states = append(p.states, r)
}

func (p *plan) addAction(r actionRule) {
	if p.ids["a:"+r.def.ID] {
		return
	}
	p.ids["a:"+r.def.ID] = true
	p.actions = append(p.actions, r)
}

// limit keeps what a manifest takes (32 states and actions).
func (p *plan) limit() {
	if len(p.states) > 32 {
		p.states = p.states[:32]
	}
	if len(p.actions) > 32 {
		p.actions = p.actions[:32]
	}
}

// manifest builds the manifest of the plan for cfg.
func (p *plan) manifest(cfg *devices.Config) *devices.Manifest {
	m := wifi.Manifest(devices.BrandTuya, p.kind, cfg.Name, cfg.Model, "")
	for i := range p.states {
		m.States = append(m.States, p.states[i].def)
	}
	for i := range p.actions {
		a := p.actions[i].def
		a.Confirm = p.confirm
		m.Actions = append(m.Actions, a)
	}
	return m
}

// values reads the states from the data points.
func (p *plan) values(dps map[string]any) map[string]any {
	out := make(map[string]any, len(p.states))
	for _, s := range p.states {
		if v, ok := s.get(dps); ok {
			out[s.def.ID] = v
		}
	}
	return out
}

// action returns the action id.
func (p *plan) action(id string) (*actionRule, bool) {
	for i := range p.actions {
		if p.actions[i].def.ID == id {
			return &p.actions[i], true
		}
	}
	return nil, false
}

// The kinds of devices by Tuya category.
var categoryKinds = map[string]string{
	"cz": "plug", "pc": "plug", "znjdq": "plug",
	"kg": "switch", "tdq": "switch",
	"dj": "bulb", "dd": "bulb", "fwd": "bulb", "dc": "bulb", "xdd": "bulb", "gyd": "bulb", "tyndj": "bulb",
	"tgq": "dimmer", "tgkg": "dimmer",
	"cl": "cover", "clkg": "cover",
	"wsdcg": "sensor", "mcs": "sensor", "pir": "sensor", "ywbj": "sensor", "sj": "sensor", "ldcg": "sensor",
	"co2bj": "sensor", "rqbj": "sensor", "jwbj": "sensor", "cobj": "sensor", "hjjcy": "sensor", "pm25": "sensor",
	"qn": "heater", "rs": "heater",
	"wk": "thermo", "wkf": "thermo",
	"fs": "fan", "fsd": "fan",
	"kj":   "purifier",
	"sd":   "vacuum",
	"zndb": "meter", "dlq": "meter",
}

// quiet reports whether actions of kind go without a confirmation:
// plugs, switches and lights.
func quiet(kind string) bool {
	switch kind {
	case "plug", "switch", "bulb", "dimmer":
		return true
	}
	return false
}

// setKind decides the kind: the category's when it has a known one, else
// the guess; actions are confirmed but for plugs, switches and lights.
func (p *plan) setKind(category, guess string) {
	p.kind = guess
	if category != "" {
		p.kind = "device"
		if k, ok := categoryKinds[category]; ok {
			p.kind = k
		}
	}
	p.confirm = !quiet(p.kind)
}

// Getters of values.

func getBool(dp string) func(map[string]any) (any, bool) {
	return func(dps map[string]any) (any, bool) {
		b, ok := dps[dp].(bool)
		return b, ok
	}
}

// getNumber divides the value of dp by div, rounded to the digits div has.
func getNumber(dp string, div float64) func(map[string]any) (any, bool) {
	return func(dps map[string]any) (any, bool) {
		f, ok := dps[dp].(float64)
		if !ok {
			return nil, false
		}
		return round(f/div, div), true
	}
}

// getPercent maps the value of dp from min..max to 0..100.
func getPercent(dp string, min, max float64) func(map[string]any) (any, bool) {
	return func(dps map[string]any) (any, bool) {
		f, ok := dps[dp].(float64)
		if !ok || max <= min {
			return nil, false
		}
		return clamp(math.Round((f-min)*100/(max-min)), 0, 100), true
	}
}

func getText(dp string) func(map[string]any) (any, bool) {
	return func(dps map[string]any) (any, bool) {
		s, ok := dps[dp].(string)
		if !ok {
			return nil, false
		}
		return devices.Clean(s, devices.MaxText), true
	}
}

func getEnum(dp string, values []string) func(map[string]any) (any, bool) {
	return func(dps map[string]any) (any, bool) {
		s, ok := dps[dp].(string)
		if !ok {
			return nil, false
		}
		for _, v := range values {
			if v == s {
				return s, true
			}
		}
		return nil, false
	}
}

func round(f, div float64) float64 {
	digits := math.Max(0, math.Ceil(math.Log10(div)))
	p := math.Pow(10, digits)
	return math.Round(f*p) / p
}

func clamp(f, min, max float64) float64 { return math.Max(min, math.Min(max, f)) }

func suffix(id string, n int) string {
	if n == 0 {
		return id
	}
	return id + "_" + strconv.Itoa(n)
}

// Rules shared by the mapping and the templates.

func (p *plan) addSwitch(dp string, n int) {
	p.addState(stateRule{wifi.State(suffix("on", n), "on", devices.TypeBool, "", n), getBool(dp)}, dp)
	p.addAction(actionRule{wifi.Action(suffix("turn_on", n), "turn_on", n, false),
		func(map[string]any) map[string]any { return map[string]any{dp: true} }})
	p.addAction(actionRule{wifi.Action(suffix("turn_off", n), "turn_off", n, false),
		func(map[string]any) map[string]any { return map[string]any{dp: false} }})
}

// addBrightness shows dp (min..max) as a percentage: the device's maximum
// is 100 %, as the app shows it.
func (p *plan) addBrightness(dp string, n int, min, max float64) {
	p.addState(stateRule{wifi.State(suffix("brightness", n), "brightness", devices.TypeNumber, "%", n), getPercent(dp, 0, max)}, dp)
	p.addAction(actionRule{wifi.Action(suffix("set_brightness", n), "set_brightness", n, false,
		wifi.Number("brightness", "brightness", 1, 100, 1, "%")),
		func(params map[string]any) map[string]any {
			v, _ := params["brightness"].(float64)
			return map[string]any{dp: int(clamp(math.Round(v*max/100), min, max))}
		}})
}

func (p *plan) addColorTemp(dp string, n int, min, max float64) {
	p.addState(stateRule{wifi.State(suffix("color_temp", n), "color_temp", devices.TypeNumber, "%", n), getPercent(dp, min, max)}, dp)
	p.addAction(actionRule{wifi.Action(suffix("set_color_temp", n), "set_color_temp", n, false,
		wifi.Number("color_temp", "color_temp", 0, 100, 1, "%")),
		func(params map[string]any) map[string]any {
			v, _ := params["color_temp"].(float64)
			return map[string]any{dp: int(clamp(math.Round(min+v*(max-min)/100), min, max))}
		}})
}

// The mapping of devices.json.

// dpInfo is one data point of a mapping.
type dpInfo struct {
	dp     string
	num    int
	code   string
	typ    string // lower case: boolean, integer, enum, string, json, raw, bitmap
	unit   string
	min    *float64
	max    *float64
	scale  int
	step   float64
	values []string // the range of an enum
}

// parseMapping reads tinytuya's "mapping": {"<dp>": {"code", "type",
// "values"}}; values is an object, or a string holding one.
func parseMapping(raw json.RawMessage) []dpInfo {
	var m map[string]struct {
		Code   string          `json:"code"`
		Type   string          `json:"type"`
		Values json.RawMessage `json:"values"`
	}
	if len(raw) == 0 || json.Unmarshal(raw, &m) != nil {
		return nil
	}
	var out []dpInfo
	for dp, e := range m {
		num, err := strconv.Atoi(dp)
		if err != nil || num < 0 || e.Code == "" {
			continue
		}
		d := dpInfo{dp: dp, num: num, code: e.Code, typ: strings.ToLower(e.Type), step: 1}
		vals := e.Values
		var s string
		if json.Unmarshal(vals, &s) == nil {
			vals = json.RawMessage(s)
		}
		var v struct {
			Unit  string   `json:"unit"`
			Min   *float64 `json:"min"`
			Max   *float64 `json:"max"`
			Scale float64  `json:"scale"`
			Step  float64  `json:"step"`
			Range []any    `json:"range"`
		}
		if json.Unmarshal(vals, &v) == nil {
			d.unit, d.min, d.max = strings.TrimSpace(v.Unit), v.Min, v.Max
			if v.Scale > 0 && v.Scale < 10 {
				d.scale = int(v.Scale)
			}
			if v.Step > 0 {
				d.step = v.Step
			}
			for _, r := range v.Range {
				if s, ok := r.(string); ok {
					d.values = append(d.values, s)
				}
			}
		}
		out = append(out, d)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].num < out[j].num })
	return out
}

// validValues reports whether values can be an enum of a manifest.
func validValues(values []string) bool {
	if len(values) == 0 || len(values) > 24 {
		return false
	}
	seen := map[string]bool{}
	for _, v := range values {
		if v == "" || len([]rune(v)) > 32 || seen[v] {
			return false
		}
		seen[v] = true
	}
	return true
}

func (d dpInfo) div() float64 { return math.Pow(10, float64(d.scale)) }

func (d dpInfo) bounds(min, max float64) (float64, float64) {
	if d.min != nil && d.max != nil && *d.max > *d.min {
		return *d.min, *d.max
	}
	return min, max
}

// The codes the driver knows, by what they are.
var codeKinds = []struct {
	re   *regexp.Regexp
	kind string
	typ  string // the type it must have, "" for any
}{
	{regexp.MustCompile(`^switch(?:_(\d+))?$`), "switch", "boolean"},
	{regexp.MustCompile(`^switch_led(?:_(\d+))?$`), "switch", "boolean"},
	{regexp.MustCompile(`^switch_usb(\d+)$`), "switch", "boolean"},
	{regexp.MustCompile(`^bright_value(?:_v2)?(?:_(\d+))?$`), "brightness", "integer"},
	{regexp.MustCompile(`^temp_value(?:_v2)?(?:_(\d+))?$`), "color_temp", "integer"},
	{regexp.MustCompile(`^work_mode$`), "mode", "enum"},
	{regexp.MustCompile(`^cur_power$`), "power", "integer"},
	{regexp.MustCompile(`^cur_voltage$`), "voltage", "integer"},
	{regexp.MustCompile(`^cur_current$`), "current", "integer"},
	{regexp.MustCompile(`^add_ele$`), "energy", "integer"},
	{regexp.MustCompile(`^countdown(?:_(\d+))?$`), "countdown", "integer"},
	{regexp.MustCompile(`^(?:va_temperature|temp_current)$`), "temperature", "integer"},
	{regexp.MustCompile(`^(?:va_humidity|humidity_value)$`), "humidity", "integer"},
	{regexp.MustCompile(`^child_lock$`), "child_lock", "boolean"},
	{regexp.MustCompile(`^(?:percent_control|position)$`), "position", "integer"},
	{regexp.MustCompile(`^control$`), "control", "enum"},
	{regexp.MustCompile(`^temp_set$`), "target", "integer"},
}

// codeKind tells what a code is and its channel ("switch_2": 2).
func codeKind(d dpInfo) (string, int) {
	for _, k := range codeKinds {
		m := k.re.FindStringSubmatch(d.code)
		if m == nil || (k.typ != "" && d.typ != "" && d.typ != k.typ) {
			continue
		}
		n := 0
		if len(m) > 1 && m[1] != "" {
			n, _ = strconv.Atoi(m[1])
		}
		return k.kind, n
	}
	return "", 0
}

// fromMapping makes the plan of a device with a mapping.
func fromMapping(dps []dpInfo, category string) *plan {
	p := newPlan()
	kinds := make([]string, len(dps))
	chans := make([]int, len(dps))
	groups := map[string][]int{}
	for i, d := range dps {
		kinds[i], chans[i] = codeKind(d)
		if kinds[i] != "" {
			groups[kinds[i]] = append(groups[kinds[i]], i)
		}
	}
	// The channel of each data point: none when it is the only one of its
	// kind, its own number when it is unique, else the data point's.
	for _, idx := range groups {
		if len(idx) == 1 {
			chans[idx[0]] = 0
			continue
		}
		count := map[int]int{}
		for _, i := range idx {
			count[chans[i]]++
		}
		for _, i := range idx {
			if chans[i] == 0 || count[chans[i]] > 1 {
				chans[i] = dps[i].num
			}
		}
	}
	// Known codes first, in the order of codeKinds, then the rest.
	order := map[string]int{}
	for i, k := range codeKinds {
		if _, ok := order[k.kind]; !ok {
			order[k.kind] = i
		}
	}
	idx := make([]int, len(dps))
	for i := range idx {
		idx[i] = i
	}
	sort.SliceStable(idx, func(a, b int) bool {
		ka, kb := len(codeKinds), len(codeKinds)
		if kinds[idx[a]] != "" {
			ka = order[kinds[idx[a]]]
		}
		if kinds[idx[b]] != "" {
			kb = order[kinds[idx[b]]]
		}
		return ka < kb
	})
	for _, i := range idx {
		p.addMapped(dps[i], kinds[i], chans[i])
	}
	guess := "device"
	switch {
	case len(groups["control"]) > 0:
		guess = "cover"
	case len(groups["target"]) > 0:
		guess = "thermo"
	case len(groups["brightness"]) > 0:
		guess = "bulb"
	case len(groups["power"]) > 0:
		guess = "plug"
	case len(groups["switch"]) > 1:
		guess = "switch"
	case len(groups["switch"]) == 1:
		guess = "plug"
	case len(groups["temperature"])+len(groups["humidity"]) > 0:
		guess = "sensor"
	}
	p.setKind(category, guess)
	p.limit()
	return p
}

func (p *plan) addMapped(d dpInfo, kind string, n int) {
	dp := d.dp
	switch kind {
	case "switch":
		p.addSwitch(dp, n)
	case "brightness":
		min, max := d.bounds(25, 255)
		if strings.Contains(d.code, "_v2") {
			min, max = d.bounds(10, 1000)
		}
		p.addBrightness(dp, n, min, max)
	case "color_temp":
		min, max := d.bounds(0, 255)
		if strings.Contains(d.code, "_v2") {
			min, max = d.bounds(0, 1000)
		}
		p.addColorTemp(dp, n, min, max)
	case "mode":
		if !validValues(d.values) {
			p.addState(stateRule{wifi.State("mode", "mode", devices.TypeText, "", 0), getText(dp)}, dp)
			return
		}
		values := d.values
		p.addState(stateRule{wifi.Enum("mode", "mode", values, 0), getEnum(dp, values)}, dp)
		p.addAction(actionRule{wifi.Action("set_mode", "set_mode", 0, false, wifi.Choice("mode", "mode", values)),
			func(params map[string]any) map[string]any { return map[string]any{dp: params["mode"]} }})
	case "power", "voltage", "energy", "temperature", "humidity":
		unit := d.unit
		if unit == "" {
			unit = map[string]string{"power": "W", "voltage": "V", "energy": "kWh", "temperature": "°C", "humidity": "%"}[kind]
		}
		p.addState(stateRule{wifi.State(suffix(kind, n), kind, devices.TypeNumber, unit, n), getNumber(dp, d.div())}, dp)
	case "current":
		div, unit := d.div(), d.unit
		if unit == "" || unit == "mA" {
			div, unit = div*1000, "A"
		}
		p.addState(stateRule{wifi.State(suffix("current", n), "current", devices.TypeNumber, unit, n), getNumber(dp, div)}, dp)
	case "countdown":
		p.addState(stateRule{wifi.State(suffix("countdown", n), "countdown", devices.TypeNumber, "s", n), getNumber(dp, d.div())}, dp)
	case "child_lock":
		p.addState(stateRule{wifi.State("child_lock", "child_lock", devices.TypeBool, "", 0), getBool(dp)}, dp)
	case "position":
		min, max := d.bounds(0, 100)
		p.addState(stateRule{wifi.State(suffix("position", n), "position", devices.TypeNumber, "%", n), getPercent(dp, min, max)}, dp)
		p.addAction(actionRule{wifi.Action(suffix("set_position", n), "set_position", n, false,
			wifi.Number("position", "position", 0, 100, 1, "%")),
			func(params map[string]any) map[string]any {
				v, _ := params["position"].(float64)
				return map[string]any{dp: int(clamp(math.Round(min+v*(max-min)/100), min, max))}
			}})
	case "control":
		values := d.values
		if len(values) == 0 {
			values = []string{"open", "stop", "close"}
		}
		has := map[string]bool{}
		for _, v := range values {
			has[v] = true
		}
		for _, a := range []struct {
			id    string
			words []string
		}{
			{"open", []string{"open", "fopen", "on", "up"}},
			{"close", []string{"close", "fclose", "off", "down"}},
			{"stop", []string{"stop"}},
		} {
			for _, w := range a.words {
				if has[w] {
					w := w
					p.addAction(actionRule{wifi.Action(suffix(a.id, n), a.id, n, false),
						func(map[string]any) map[string]any { return map[string]any{dp: w} }})
					break
				}
			}
		}
	case "target":
		div := d.div()
		unit := d.unit
		if unit == "" {
			unit = "°C"
		}
		min, max := d.bounds(5*div, 35*div)
		step := d.step / div
		p.addState(stateRule{wifi.State("target_temp", "target_temp", devices.TypeNumber, unit, 0), getNumber(dp, div)}, dp)
		p.addAction(actionRule{wifi.Action("set_target", "set_target", 0, false,
			wifi.Number("target_temp", "target_temp", round(min/div, div), round(max/div, div), round(step, div), unit)),
			func(params map[string]any) map[string]any {
				v, _ := params["target_temp"].(float64)
				return map[string]any{dp: int(clamp(math.Round(v*div), min, max))}
			}})
	default:
		p.addUnknown(d)
	}
}

// addUnknown shows a data point the driver does not know by its code:
// booleans, numbers and enums; strings, JSON and raw data are left out.
func (p *plan) addUnknown(d dpInfo) {
	id := codeID(d.code, d.dp)
	title := humanize(d.code)
	var def devices.StateDef
	var get func(map[string]any) (any, bool)
	switch d.typ {
	case "boolean", "bool":
		def, get = wifi.State(id, title, devices.TypeBool, "", 0), getBool(d.dp)
	case "integer", "value":
		def, get = wifi.State(id, title, devices.TypeNumber, d.unit, 0), getNumber(d.dp, d.div())
	case "enum":
		if !validValues(d.values) {
			return
		}
		def, get = wifi.Enum(id, title, d.values, 0), getEnum(d.dp, d.values)
	default:
		return
	}
	p.addState(stateRule{def, get}, d.dp)
}

var badID = regexp.MustCompile(`[^a-z0-9_]+`)

// codeID makes a state id of a code ("Relay Status" → "relay_status");
// "dp_<dp>" when nothing is left.
func codeID(code, dp string) string {
	id := strings.Trim(badID.ReplaceAllString(strings.ToLower(code), "_"), "_")
	if len(id) > 32 {
		id = strings.TrimRight(id[:32], "_")
	}
	if id == "" {
		return "dp_" + dp
	}
	return id
}

// humanize makes a title of a code: "relay_status" → "Relay status".
func humanize(code string) string {
	s := strings.Join(strings.Fields(strings.ReplaceAll(code, "_", " ")), " ")
	if s == "" {
		return code
	}
	r := []rune(s)
	r[0] = []rune(strings.ToUpper(string(r[0])))[0]
	if len(r) > 64 {
		r = r[:64]
	}
	return string(r)
}

// Templates without a mapping.

func dpNums(dps map[string]any) []int {
	var out []int
	for k := range dps {
		if n, err := strconv.Atoi(k); err == nil {
			out = append(out, n)
		}
	}
	sort.Ints(out)
	return out
}

func isBool(dps map[string]any, dp string) bool { _, ok := dps[dp].(bool); return ok }
func isNum(dps map[string]any, dp string) bool  { _, ok := dps[dp].(float64); return ok }
func isText(dps map[string]any, dp string) bool { _, ok := dps[dp].(string); return ok }

// fromDPS makes the plan of a device without a mapping from the data
// points it reported.
func fromDPS(dps map[string]any, category string) *plan {
	p := newPlan()
	used := map[string]bool{}
	use := func(dp ...string) {
		for _, d := range dp {
			used[d] = true
		}
	}
	var guess string
	var channels []string
	for i := 1; i <= 7; i++ {
		if dp := strconv.Itoa(i); isBool(dps, dp) {
			channels = append(channels, dp)
		}
	}
	metering := isNum(dps, "18") && isNum(dps, "19") && isNum(dps, "20")
	switch {
	case isBool(dps, "20") && isNum(dps, "22"):
		// Bulb B: 20 switch, 21 mode, 22 brightness 10-1000, 23 colour
		// temperature 0-1000.
		guess = "bulb"
		p.addSwitch("20", 0)
		if isText(dps, "21") {
			p.addState(stateRule{wifi.State("mode", "mode", devices.TypeText, "", 0), getText("21")}, "21")
			use("21")
		}
		p.addBrightness("22", 0, 10, 1000)
		use("20", "22")
		if isNum(dps, "23") {
			p.addColorTemp("23", 0, 0, 1000)
			use("23")
		}
	case isBool(dps, "1") && isText(dps, "2") && isNum(dps, "3"):
		// Bulb A: 1 switch, 2 mode, 3 brightness 25-255, 4 colour
		// temperature 0-255.
		guess = "bulb"
		p.addSwitch("1", 0)
		p.addState(stateRule{wifi.State("mode", "mode", devices.TypeText, "", 0), getText("2")}, "2")
		p.addBrightness("3", 0, 25, 255)
		use("1", "2", "3")
		if isNum(dps, "4") {
			p.addColorTemp("4", 0, 0, 255)
			use("4")
		}
	case len(channels) == 1 && channels[0] == "1" && isNum(dps, "2") && isNum(dps, "3") && !metering:
		// Dimmer: 1 switch, 2 brightness 10-1000, 3 its minimum.
		guess = "dimmer"
		p.addSwitch("1", 0)
		p.addBrightness("2", 0, 10, 1000)
		use("1", "2")
	case len(channels) > 0:
		// Plug or switch: 1-7 switches, 18 current mA, 19 power W×10,
		// 20 voltage V×10.
		guess = "plug"
		if len(channels) > 1 && !metering {
			guess = "switch"
		}
		for _, dp := range channels {
			n := 0
			if len(channels) > 1 {
				n, _ = strconv.Atoi(dp)
			}
			p.addSwitch(dp, n)
			use(dp)
		}
		if metering {
			p.addState(stateRule{wifi.State("power", "power", devices.TypeNumber, "W", 0), getNumber("19", 10)}, "19")
			p.addState(stateRule{wifi.State("voltage", "voltage", devices.TypeNumber, "V", 0), getNumber("20", 10)}, "20")
			p.addState(stateRule{wifi.State("current", "current", devices.TypeNumber, "A", 0), getNumber("18", 1000)}, "18")
			use("18", "19", "20")
		}
	default:
		// Generic: every boolean is a switch.
		guess = "device"
		var bools []string
		for _, n := range dpNums(dps) {
			if dp := strconv.Itoa(n); isBool(dps, dp) {
				bools = append(bools, dp)
			}
		}
		for _, dp := range bools {
			n := 0
			if len(bools) > 1 {
				n, _ = strconv.Atoi(dp)
			}
			p.addSwitch(dp, n)
			use(dp)
		}
	}
	// What is left is shown as it is.
	for _, n := range dpNums(dps) {
		dp := strconv.Itoa(n)
		if used[dp] {
			continue
		}
		id := "value_" + dp
		switch dps[dp].(type) {
		case bool:
			p.addState(stateRule{wifi.State(id, "value", devices.TypeBool, "", n), getBool(dp)}, dp)
		case float64:
			p.addState(stateRule{wifi.State(id, "value", devices.TypeNumber, "", n), getNumber(dp, 1)}, dp)
		case string:
			p.addState(stateRule{wifi.State(id, "value", devices.TypeText, "", n), getText(dp)}, dp)
		}
	}
	p.setKind(category, guess)
	p.limit()
	return p
}

// planFor makes the plan of cfg: from its mapping when it has one, else
// from the data points reported.
func planFor(cfg *devices.Config, dps map[string]any) (*plan, error) {
	category := ""
	if cfg.Extra != nil {
		category = cfg.Extra["category"]
	}
	if m := parseMapping(cfg.Mapping); len(m) > 0 {
		return fromMapping(m, category), nil
	}
	if dps == nil {
		return nil, fmt.Errorf("tuya: no data points to show")
	}
	return fromDPS(dps, category), nil
}
