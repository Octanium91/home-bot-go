package tuya

import (
	"encoding/json"
	"fmt"
	"reflect"
	"strconv"
	"strings"
	"testing"

	"github.com/Octanium91/home-bot-go/internal/devices"
	"github.com/Octanium91/home-bot-go/internal/devices/wifi"
)

func ids[T any](defs []T, id func(T) string) []string {
	out := []string{}
	for _, d := range defs {
		out = append(out, id(d))
	}
	return out
}

func TestManifest(t *testing.T) {
	many := map[string]any{}
	for i := 1; i <= 40; i++ {
		many[strconv.Itoa(100+i)] = float64(i)
	}
	cases := []struct {
		name     string
		category string
		mapping  string
		dps      map[string]any
		mname    string
		states   []string
		actions  []string
		values   map[string]any
		confirm  bool
	}{
		{
			name: "plug with a mapping", category: "cz",
			mapping: `{"1":{"code":"switch_1","type":"Boolean","values":{}},
				"9":{"code":"countdown_1","type":"Integer","values":{"unit":"s","min":0,"max":86400,"scale":0,"step":1}},
				"17":{"code":"add_ele","type":"Integer","values":{"min":0,"max":50000,"scale":3,"step":100}},
				"18":{"code":"cur_current","type":"Integer","values":{"unit":"mA","min":0,"max":30000,"scale":0,"step":1}},
				"19":{"code":"cur_power","type":"Integer","values":{"unit":"W","min":0,"max":80000,"scale":1,"step":1}},
				"20":{"code":"cur_voltage","type":"Integer","values":{"unit":"V","min":0,"max":5000,"scale":1,"step":1}},
				"38":{"code":"relay_status","type":"Enum","values":{"range":["power_off","power_on","last"]}},
				"40":{"code":"light_mode","type":"Enum","values":"{\"range\":[\"relay\",\"pos\",\"none\"]}"},
				"41":{"code":"child_lock","type":"Boolean","values":{}},
				"42":{"code":"cycle_time","type":"String","values":{"maxlen":255}},
				"44":{"code":"overcharge_switch","type":"Boolean","values":{}}}`,
			dps:     map[string]any{"1": true, "9": float64(0), "17": float64(12), "18": float64(250), "19": float64(575), "20": float64(2301), "38": "last", "41": false, "42": "", "44": true},
			mname:   "Smart plug Tuya",
			states:  []string{"on", "power", "voltage", "current", "energy", "countdown", "child_lock", "relay_status", "light_mode", "overcharge_switch"},
			actions: []string{"turn_on", "turn_off"},
			values:  map[string]any{"on": true, "countdown": float64(0), "energy": 0.012, "current": 0.25, "power": 57.5, "voltage": 230.1, "relay_status": "last", "child_lock": false, "overcharge_switch": true},
		},
		{
			name: "switch of three with USB", category: "kg",
			mapping: `{"1":{"code":"switch_1","type":"Boolean"},"2":{"code":"switch_2","type":"Boolean"},
				"3":{"code":"switch_3","type":"Boolean"},"7":{"code":"switch_usb1","type":"Boolean"},
				"9":{"code":"countdown_1","type":"Integer","values":{}},"10":{"code":"countdown_2","type":"Integer","values":{}}}`,
			dps:     map[string]any{"1": true, "2": false, "3": true, "7": false, "9": float64(30)},
			mname:   "Switch Tuya",
			states:  []string{"on_1", "on_2", "on_3", "on_7", "countdown_1", "countdown_2"},
			actions: []string{"turn_on_1", "turn_off_1", "turn_on_2", "turn_off_2", "turn_on_3", "turn_off_3", "turn_on_7", "turn_off_7"},
			values:  map[string]any{"on_1": true, "on_2": false, "on_3": true, "on_7": false, "countdown_1": float64(30)},
		},
		{
			name: "cover", category: "cl",
			mapping: `{"1":{"code":"control","type":"Enum","values":{"range":["open","stop","close","continue"]}},
				"2":{"code":"percent_control","type":"Integer","values":{"unit":"%","min":0,"max":100,"scale":0,"step":1}},
				"3":{"code":"percent_state","type":"Integer","values":{"unit":"%","min":0,"max":100,"scale":0,"step":1}}}`,
			dps:     map[string]any{"1": "stop", "2": float64(40), "3": float64(38)},
			mname:   "Cover Tuya",
			states:  []string{"position", "percent_state"},
			actions: []string{"set_position", "open", "close", "stop"},
			values:  map[string]any{"position": float64(40), "percent_state": float64(38)},
			confirm: true,
		},
		{
			name: "thermostat", category: "wk",
			mapping: `{"1":{"code":"switch","type":"Boolean","values":{}},
				"2":{"code":"temp_set","type":"Integer","values":{"unit":"°C","min":50,"max":350,"scale":1,"step":5}},
				"3":{"code":"temp_current","type":"Integer","values":{"unit":"°C","min":-200,"max":1000,"scale":1,"step":1}},
				"4":{"code":"work_mode","type":"Enum","values":{"range":["auto","manual","holiday"]}}}`,
			dps:     map[string]any{"1": true, "2": float64(215), "3": float64(198), "4": "manual"},
			mname:   "Thermostat Tuya",
			states:  []string{"on", "mode", "temperature", "target_temp"},
			actions: []string{"turn_on", "turn_off", "set_mode", "set_target"},
			values:  map[string]any{"on": true, "target_temp": 21.5, "temperature": 19.8, "mode": "manual"},
			confirm: true,
		},
		{
			name: "sensor without a category",
			mapping: `{"1":{"code":"va_temperature","type":"Integer","values":{"unit":"°C","scale":1}},
				"2":{"code":"va_humidity","type":"Integer","values":{"unit":"%","scale":0}},
				"3":{"code":"battery_state","type":"Enum","values":{"range":["low","middle","high"]}},
				"code_only":{"code":"x","type":"Boolean"}}`,
			dps:     map[string]any{"1": float64(231), "2": float64(45), "3": "high"},
			mname:   "Sensor Tuya",
			states:  []string{"temperature", "humidity", "battery_state"},
			actions: []string{},
			values:  map[string]any{"temperature": 23.1, "humidity": float64(45), "battery_state": "high"},
			confirm: true,
		},
		{
			name:    "bulb B without a mapping",
			dps:     map[string]any{"20": true, "21": "white", "22": float64(500), "23": float64(250), "24": "000003e803e8", "26": float64(0)},
			mname:   "Light Tuya",
			states:  []string{"on", "mode", "brightness", "color_temp", "value_24", "value_26"},
			actions: []string{"turn_on", "turn_off", "set_brightness", "set_color_temp"},
			values:  map[string]any{"on": true, "mode": "white", "brightness": float64(50), "color_temp": float64(25), "value_24": "000003e803e8", "value_26": float64(0)},
		},
		{
			name:    "bulb A without a mapping",
			dps:     map[string]any{"1": false, "2": "colour", "3": float64(255), "4": float64(0)},
			mname:   "Light Tuya",
			states:  []string{"on", "mode", "brightness", "color_temp"},
			actions: []string{"turn_on", "turn_off", "set_brightness", "set_color_temp"},
			values:  map[string]any{"on": false, "mode": "colour", "brightness": float64(100), "color_temp": float64(0)},
		},
		{
			name:    "dimmer without a mapping",
			dps:     map[string]any{"1": true, "2": float64(100), "3": float64(10), "4": "LED"},
			mname:   "Dimmer Tuya",
			states:  []string{"on", "brightness", "value_3", "value_4"},
			actions: []string{"turn_on", "turn_off", "set_brightness"},
			values:  map[string]any{"on": true, "brightness": float64(10), "value_3": float64(10), "value_4": "LED"},
		},
		{
			name:    "switch of two without a mapping",
			dps:     map[string]any{"1": true, "2": false, "7": float64(0)},
			mname:   "Switch Tuya",
			states:  []string{"on_1", "on_2", "value_7"},
			actions: []string{"turn_on_1", "turn_off_1", "turn_on_2", "turn_off_2"},
			values:  map[string]any{"on_1": true, "on_2": false, "value_7": float64(0)},
		},
		{
			name: "generic", category: "xyz",
			dps:     map[string]any{"101": true, "102": float64(3), "103": "x", "104": map[string]any{"a": 1}},
			mname:   "Device Tuya",
			states:  []string{"on", "value_102", "value_103"},
			actions: []string{"turn_on", "turn_off"},
			values:  map[string]any{"on": true, "value_102": float64(3), "value_103": "x"},
			confirm: true,
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			cfg := &devices.Config{Mapping: json.RawMessage(c.mapping)}
			if c.mapping == "" {
				cfg.Mapping = nil
			}
			if c.category != "" {
				cfg.Extra = map[string]string{"category": c.category}
			}
			p, err := planFor(cfg, c.dps)
			if err != nil {
				t.Fatal(err)
			}
			m := p.manifest(cfg)
			if err := wifi.Check(m); err != nil {
				t.Fatal(err)
			}
			if m.Name != c.mname {
				t.Errorf("name = %q", m.Name)
			}
			if got := ids(m.States, func(s devices.StateDef) string { return s.ID }); !reflect.DeepEqual(got, c.states) {
				t.Errorf("states = %q", got)
			}
			if got := ids(m.Actions, func(a devices.ActionDef) string { return a.ID }); !reflect.DeepEqual(got, c.actions) {
				t.Errorf("actions = %q", got)
			}
			for _, a := range m.Actions {
				if a.Confirm != c.confirm {
					t.Errorf("action %s: confirm %v", a.ID, a.Confirm)
				}
			}
			if got := p.values(c.dps); !reflect.DeepEqual(got, c.values) {
				t.Errorf("values = %v", got)
			}
		})
	}
	t.Run("too many", func(t *testing.T) {
		p := fromDPS(many, "")
		m := p.manifest(&devices.Config{Name: "Many"})
		if err := wifi.Check(m); err != nil || len(m.States) != 32 || m.Name != "Many" {
			t.Errorf("%d states, %v", len(m.States), err)
		}
		var b strings.Builder
		b.WriteString("{")
		for i := 1; i <= 40; i++ {
			if i > 1 {
				b.WriteString(",")
			}
			fmt.Fprintf(&b, `"%d":{"code":"flag_%d","type":"Boolean"}`, i, i)
		}
		b.WriteString("}")
		p = fromMapping(parseMapping(json.RawMessage(b.String())), "")
		if m := p.manifest(&devices.Config{}); wifi.Check(m) != nil || len(m.States) != 32 {
			t.Errorf("mapping: %d states", len(m.States))
		}
	})
}

// TestActions checks the data points the actions set.
func TestActions(t *testing.T) {
	mapping := json.RawMessage(`{"2":{"code":"temp_set","type":"Integer","values":{"unit":"°C","min":50,"max":350,"scale":1,"step":5}},
		"4":{"code":"work_mode","type":"Enum","values":{"range":["auto","manual"]}},
		"5":{"code":"control","type":"Enum","values":{"range":["fopen","fclose"]}},
		"22":{"code":"bright_value","type":"Integer","values":{"min":25,"max":255}},
		"23":{"code":"temp_value_v2","type":"Integer","values":{"min":0,"max":1000}}}`)
	p, err := planFor(&devices.Config{Mapping: mapping}, nil)
	if err != nil {
		t.Fatal(err)
	}
	m := p.manifest(&devices.Config{})
	if err := wifi.Check(m); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		action string
		params map[string]any
		want   map[string]any
	}{
		{"set_target", map[string]any{"target_temp": 22.5}, map[string]any{"2": 225}},
		{"set_target", map[string]any{"target_temp": float64(99)}, map[string]any{"2": 350}},
		{"set_mode", map[string]any{"mode": "auto"}, map[string]any{"4": "auto"}},
		{"open", nil, map[string]any{"5": "fopen"}},
		{"close", nil, map[string]any{"5": "fclose"}},
		{"set_brightness", map[string]any{"brightness": float64(1)}, map[string]any{"22": 25}},
		{"set_brightness", map[string]any{"brightness": float64(100)}, map[string]any{"22": 255}},
		{"set_color_temp", map[string]any{"color_temp": float64(30)}, map[string]any{"23": 300}},
	} {
		a, ok := p.action(c.action)
		if !ok {
			t.Errorf("no action %s", c.action)
			continue
		}
		if got := a.set(c.params); !reflect.DeepEqual(got, c.want) {
			t.Errorf("%s %v = %v", c.action, c.params, got)
		}
	}
	if _, ok := p.action("stop"); ok {
		t.Error("stop without a stop value")
	}
	a, _ := m.Action("set_target")
	if p := a.Params[0]; *p.Min != 5 || *p.Max != 35 || *p.Step != 0.5 || p.Unit != "°C" {
		t.Errorf("set_target param = %v %v %v %q", *p.Min, *p.Max, *p.Step, p.Unit)
	}
}

func TestCodeID(t *testing.T) {
	for in, want := range map[string]string{
		"relay_status":          "relay_status",
		"Relay Status!":         "relay_status",
		"__x__":                 "x",
		"温度":                    "dp_7",
		strings.Repeat("a", 40): strings.Repeat("a", 32),
	} {
		if got := codeID(in, "7"); got != want {
			t.Errorf("codeID(%q) = %q, want %q", in, got, want)
		}
	}
}
