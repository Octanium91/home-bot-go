//go:build loadtest

package simmqtt

import (
	"encoding/json"
	"fmt"
	"math"
	"math/rand/v2"
	"time"

	"github.com/Octanium91/home-bot-go/internal/devices"
)

// model is what a device is: its manifest, its state and what its actions
// do. The Device guards it with its mutex.
type model struct {
	class Class
	bad   Bad
	name  string

	// relay and bad: relay on, the door; pulsed: the relay goes off again.
	relay bool
	door  string
	// sensor
	temp, hum, press, co2 float64
	// boiler: wanted is what a person chose, gridOK the grid of the last
	// home state (true until one tells otherwise).
	wanted, gridOK bool
	// seq numbers the states of a bad citizen.
	seq int64
}

// after is what an answered command still does: a notification, and a
// pulse undone after revert.
type after struct {
	notify, text string
	revert       time.Duration
}

func newModel(s Spec) (*model, error) {
	m := &model{class: s.Class, bad: s.Bad, door: "closed", gridOK: true, wanted: true}
	switch s.Class {
	case ClassRelay:
		m.name = "Gate " + s.ID
	case ClassSensor:
		m.name = "Air sensor " + s.ID
		r := rand.New(rand.NewPCG(s.Seed, 1))
		m.temp = 19 + float64(r.IntN(60))/10
		m.hum = 40 + float64(r.IntN(200))/10
		m.press = 1005 + float64(r.IntN(200))/10
		m.co2 = float64(450 + r.IntN(300))
	case ClassBoiler:
		m.name = "Boiler " + s.ID
	case ClassBad:
		switch s.Bad {
		case BadFlood, BadWrongKey, BadOversize, BadForeignResult, BadNotifyStorm:
		default:
			return nil, fmt.Errorf("%w: bad citizen %q", ErrSpec, s.Bad)
		}
		m.name = "Relay " + s.ID
	default:
		return nil, fmt.Errorf("%w: class %q", ErrSpec, s.Class)
	}
	return m, nil
}

func f(v float64) *float64 { return &v }

// manifest is the device's manifest; every one passes
// devices.ParseManifest.
func (m *model) manifest() devices.Manifest {
	man := devices.Manifest{V: devices.Version, Name: m.name, Model: "simmqtt " + string(m.class), FW: "1.0.0"}
	switch m.class {
	case ClassRelay:
		man.States = []devices.StateDef{
			{ID: "relay", Title: "Relay", Type: devices.TypeBool},
			{ID: "door", Title: "Door", Type: devices.TypeEnum, Values: []string{"open", "closed"}},
		}
		man.Actions = []devices.ActionDef{
			{ID: "toggle", Title: "Toggle the relay", Confirm: true},
			{ID: "door", Title: "Door", Params: []devices.Param{
				{ID: "to", Title: "Door", Type: devices.TypeEnum, Values: []string{"open", "closed"}},
			}},
			{ID: "pulse", Title: "Pulse the relay", Params: []devices.Param{
				{ID: "seconds", Title: "Seconds", Type: devices.TypeNumber, Min: f(1), Max: f(10), Step: f(1), Unit: "s"},
			}},
		}
		man.Notifications = []devices.NotificationDef{
			{ID: "opened", Title: "The door opened", Level: devices.LevelInfo},
		}
	case ClassSensor:
		man.States = []devices.StateDef{
			{ID: "temperature", Title: "Temperature", Type: devices.TypeNumber, Unit: "°C"},
			{ID: "humidity", Title: "Humidity", Type: devices.TypeNumber, Unit: "%"},
			{ID: "pressure", Title: "Pressure", Type: devices.TypeNumber, Unit: "hPa"},
			{ID: "co2", Title: "CO2", Type: devices.TypeNumber, Unit: "ppm"},
		}
	case ClassBoiler:
		man.States = []devices.StateDef{
			{ID: "heating", Title: "Heating", Type: devices.TypeBool},
			{ID: "mode", Title: "Mode", Type: devices.TypeEnum, Values: []string{"on", "off", "no_grid"}},
		}
		man.Actions = []devices.ActionDef{
			{ID: "power", Title: "Heating on / off", Confirm: true, Params: []devices.Param{
				{ID: "on", Title: "On", Type: devices.TypeBool},
			}},
		}
		man.Notifications = []devices.NotificationDef{
			{ID: "grid_off", Title: "Heating off: no grid", Level: devices.LevelInfo},
		}
	case ClassBad:
		man.States = []devices.StateDef{
			{ID: "relay", Title: "Relay", Type: devices.TypeBool},
			{ID: "seq", Title: "Sequence", Type: devices.TypeNumber},
		}
		man.Actions = []devices.ActionDef{
			{ID: "toggle", Title: "Toggle the relay"},
		}
		man.Notifications = []devices.NotificationDef{
			{ID: "alarm", Title: "Alarm", Level: devices.LevelInfo},
		}
	}
	return man
}

func (m *model) every() time.Duration {
	switch m.class {
	case ClassSensor:
		return SensorEvery
	case ClassRelay:
		return RelayEvery
	case ClassBoiler:
		return BoilerEvery
	}
	return QuietEvery
}

// tick moves the sensor values a little before a periodic publish.
func (m *model) tick(r *rand.Rand) {
	if m.class != ClassSensor {
		return
	}
	step := func(v, by, lo, hi float64) float64 {
		v += (r.Float64()*2 - 1) * by
		return math.Round(math.Min(hi, math.Max(lo, v))*10) / 10
	}
	m.temp = step(m.temp, 0.3, -10, 40)
	m.hum = step(m.hum, 1, 10, 95)
	m.press = step(m.press, 0.5, 970, 1050)
	m.co2 = math.Round(step(m.co2, 25, 400, 2000))
}

func (m *model) heating() bool { return m.class == ClassBoiler && m.wanted && m.gridOK }

// grid takes the grid of a home state; it reports whether a boiler's
// heating switched.
func (m *model) grid(ok bool) bool {
	if m.class != ClassBoiler || m.gridOK == ok {
		return false
	}
	before := m.heating()
	m.gridOK = ok
	return before != m.heating()
}

// state is the body of the state now.
func (m *model) state() []byte {
	st := map[string]any{"v": devices.Version}
	switch m.class {
	case ClassRelay:
		st["relay"], st["door"] = m.relay, m.door
	case ClassSensor:
		st["temperature"], st["humidity"], st["pressure"], st["co2"] = m.temp, m.hum, m.press, m.co2
	case ClassBoiler:
		mode := "off"
		switch {
		case m.wanted && !m.gridOK:
			mode = "no_grid"
		case m.wanted:
			mode = "on"
		}
		st["heating"], st["mode"] = m.heating(), mode
	case ClassBad:
		st["relay"], st["seq"] = m.relay, m.seq
	}
	b, _ := json.Marshal(st)
	return b
}

// nextSeq is the state of a flood: the next sequence number.
func (m *model) nextSeq() []byte {
	m.seq++
	return m.state()
}

// act does an action; changed: the state changed.
func (m *model) act(action string, params map[string]any) (devices.Result, bool, after) {
	if action == devices.ActionPing {
		return devices.Result{OK: true, Text: "simmqtt " + string(m.class)}, false, after{}
	}
	fail := func(text string) (devices.Result, bool, after) {
		return devices.Result{OK: false, Text: text}, false, after{}
	}
	switch {
	case action == "toggle" && (m.class == ClassRelay || m.class == ClassBad):
		m.relay = !m.relay
		return devices.Result{OK: true, Text: onOff("Relay", m.relay)}, true, after{}
	case action == "door" && m.class == ClassRelay:
		to, _ := params["to"].(string)
		if to != "open" && to != "closed" {
			return fail("Unknown door position")
		}
		if to == m.door {
			return devices.Result{OK: true, Text: "Door already " + to}, false, after{}
		}
		m.door = to
		a := after{}
		if to == "open" {
			a.notify, a.text = "opened", "Opened by a command"
		}
		return devices.Result{OK: true, Text: "Door " + to}, true, a
	case action == "pulse" && m.class == ClassRelay:
		sec, ok := params["seconds"].(float64)
		if !ok || sec < 1 || sec > 10 {
			return fail("Seconds 1 to 10")
		}
		changed := !m.relay
		m.relay = true
		return devices.Result{OK: true, Text: fmt.Sprintf("Pulse of %g s", sec)}, changed,
			after{revert: time.Duration(sec * float64(time.Second))}
	case action == "power" && m.class == ClassBoiler:
		on, ok := params["on"].(bool)
		if !ok {
			return fail("On: yes or no")
		}
		before := m.state()
		m.wanted = on
		text := onOff("Heating", m.heating())
		if on && !m.gridOK {
			text = "Heating waits for the grid"
		}
		return devices.Result{OK: true, Text: text}, string(before) != string(m.state()), after{}
	}
	return fail("Unknown action " + action)
}

// revert ends a pulse.
func (m *model) revert() bool {
	if !m.relay {
		return false
	}
	m.relay = false
	return true
}

func onOff(what string, on bool) string {
	if on {
		return what + " on"
	}
	return what + " off"
}
