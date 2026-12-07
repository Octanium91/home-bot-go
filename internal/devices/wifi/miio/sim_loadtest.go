//go:build loadtest

package miio

// sim_loadtest.go is the simulated Xiaomi device of the load test
// (docs/LOADTEST.md, 5.4): the device side of miIO, promoted from the test
// fake, on a simnet UDP listener with its faults and latency, and a
// stand-in for miot-spec.org serving the specs of its models.

import (
	_ "embed"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Octanium91/home-bot-go/internal/devices"
	"github.com/Octanium91/home-bot-go/internal/loadtest/simnet"
)

//go:embed testdata/chuangmi.plug.m3.json
var simPlugSpec []byte

//go:embed testdata/yeelink.light.color1.json
var simLightSpec []byte

// simPurifierSpec is a minimal MIoT spec of an air purifier in the form
// miot-spec.org serves it.
const simPurifierSpec = `{"type":"urn:miot-spec-v2:device:air-purifier:0000A007:zhimi-ma4:1","description":"Air Purifier","services":[` +
	`{"iid":1,"type":"urn:miot-spec-v2:service:device-information:00007801:zhimi-ma4:1","description":"Device Information","properties":[` +
	`{"iid":1,"type":"urn:miot-spec-v2:property:manufacturer:00000001:zhimi-ma4:1","description":"Device Manufacturer","format":"string","access":["read"]},` +
	`{"iid":2,"type":"urn:miot-spec-v2:property:model:00000002:zhimi-ma4:1","description":"Device Model","format":"string","access":["read"]}]},` +
	`{"iid":2,"type":"urn:miot-spec-v2:service:air-purifier:00007811:zhimi-ma4:1","description":"Air Purifier","properties":[` +
	`{"iid":1,"type":"urn:miot-spec-v2:property:on:00000006:zhimi-ma4:1","description":"Switch Status","format":"bool","access":["read","write","notify"]},` +
	`{"iid":2,"type":"urn:miot-spec-v2:property:fault:00000009:zhimi-ma4:1","description":"Device Fault","format":"uint8","access":["read","notify"],"value-list":[{"value":0,"description":"No Faults"},{"value":1,"description":"Motor Fault"}]},` +
	`{"iid":4,"type":"urn:miot-spec-v2:property:mode:00000008:zhimi-ma4:1","description":"Mode","format":"uint8","access":["read","write","notify"],"value-list":[{"value":0,"description":"Auto"},{"value":1,"description":"Sleep"},{"value":2,"description":"Favorite"},{"value":3,"description":"Manual"}]},` +
	`{"iid":5,"type":"urn:miot-spec-v2:property:fan-level:00000016:zhimi-ma4:1","description":"Fan Level","format":"uint8","access":["read","write","notify"],"value-list":[{"value":1,"description":"Level1"},{"value":2,"description":"Level2"},{"value":3,"description":"Level3"}]}],` +
	`"actions":[{"iid":1,"type":"urn:miot-spec-v2:action:toggle:00002811:zhimi-ma4:1","description":"Toggle","in":[],"out":[]}]},` +
	`{"iid":3,"type":"urn:miot-spec-v2:service:environment:0000780A:zhimi-ma4:1","description":"Environment","properties":[` +
	`{"iid":6,"type":"urn:miot-spec-v2:property:pm2.5-density:00000034:zhimi-ma4:1","description":"PM2.5 Density","format":"float","access":["read","notify"],"unit":"μg/m3","value-range":[0,600,1]},` +
	`{"iid":7,"type":"urn:miot-spec-v2:property:relative-humidity:0000000C:zhimi-ma4:1","description":"Relative Humidity","format":"uint8","access":["read","notify"],"unit":"percentage","value-range":[0,100,1]},` +
	`{"iid":8,"type":"urn:miot-spec-v2:property:temperature:00000020:zhimi-ma4:1","description":"Temperature","format":"float","access":["read","notify"],"unit":"celsius","value-range":[-40,125,0.1]}]},` +
	`{"iid":4,"type":"urn:miot-spec-v2:service:filter:0000780B:zhimi-ma4:1","description":"Filter","properties":[` +
	`{"iid":3,"type":"urn:miot-spec-v2:property:filter-life-level:0000001E:zhimi-ma4:1","description":"Filter Life Level","format":"uint8","access":["read","notify"],"unit":"percentage","value-range":[0,100,1]},` +
	`{"iid":5,"type":"urn:miot-spec-v2:property:filter-used-time:00000048:zhimi-ma4:1","description":"Filter Used Time","format":"uint16","access":["read","notify"],"unit":"hours","value-range":[0,10000,1]}]},` +
	`{"iid":6,"type":"urn:miot-spec-v2:service:physical-control-locked:00007807:zhimi-ma4:1","description":"Physical Control Locked","properties":[` +
	`{"iid":1,"type":"urn:miot-spec-v2:property:physical-controls-locked:0000001D:zhimi-ma4:1","description":"Physical Control Locked","format":"bool","access":["read","write","notify"]}]}]}`

// SimModels are the models a simulated device can be.
var SimModels = []string{"chuangmi.plug.m3", "yeelink.light.color1", "zhimi.airpurifier.ma4"}

// simModel is what the simulator knows of a model.
type simModel struct {
	raw []byte // the spec as miot-spec.org serves it
	fw  string
	// props are the starting values ("siid/piid"); the readable
	// properties of the spec not here start at a default.
	props map[string]any
	// changing is the property that changes on every read of a changing
	// device, its base and step.
	changing   string
	base, step float64
}

var simModels = map[string]*simModel{
	"chuangmi.plug.m3": {
		raw: simPlugSpec, fw: "1.0.7_0012",
		props:    map[string]any{"2/1": true, "2/2": float64(38), "3/1": true},
		changing: "2/2", base: 35, step: 1,
	},
	"yeelink.light.color1": {
		raw: simLightSpec, fw: "2.0.6_0041",
		props:    map[string]any{"2/1": true, "2/2": float64(80), "2/3": float64(16711680), "2/4": float64(4000), "2/5": float64(2)},
		changing: "2/4", base: 2700, step: 50,
	},
	"zhimi.airpurifier.ma4": {
		raw: []byte(simPurifierSpec), fw: "2.1.3",
		props: map[string]any{"2/1": true, "2/2": float64(0), "2/4": float64(0), "2/5": float64(1), "3/6": float64(12),
			"3/7": float64(45), "3/8": 22.5, "4/3": float64(87), "4/5": float64(1200), "6/1": false},
		changing: "3/6", base: 8, step: 1,
	},
}

// simTypeOf returns the device type (URN) of a raw spec.
func simTypeOf(raw []byte) string {
	var r struct {
		Type string `json:"type"`
	}
	_ = json.Unmarshal(raw, &r)
	return r.Type
}

// simSpecOf returns the compact spec of a model, as the driver caches it.
func simSpecOf(model string) (*spec, error) {
	m := simModels[model]
	if m == nil {
		return nil, fmt.Errorf("miio sim: model %q", model)
	}
	var raw rawInstance
	if err := json.Unmarshal(m.raw, &raw); err != nil {
		return nil, err
	}
	return compact(model, &raw), nil
}

// SimOptions describe a simulated Xiaomi device.
type SimOptions struct {
	Name string
	Host string // loopback IP
	Port int    // 0 = 54321; negative = any free port
	DID  uint32
	// Token is 32 hex digits.
	Token string
	// Model is one of SimModels.
	Model string
	// Changing: a property changes on every read (the plug's temperature,
	// the lamp's colour temperature, the purifier's PM2.5).
	Changing bool
	// Behaviour is its fault and latency; nil = simnet.DefaultLatency
	// seeded from the name.
	Behaviour *simnet.Behaviour
}

// Sim is a simulated Xiaomi device.
type Sim struct {
	o     SimOptions
	m     *simModel
	sp    *spec
	beh   *simnet.Behaviour
	stats *simnet.Stats
	ln    *simnet.UDPListener
	start time.Time

	mu    sync.Mutex
	token string
	keys  *cipherKeys
	props map[string]any
	ticks int
}

var _ simnet.Device = (*Sim)(nil)

// NewSim starts a simulated device on UDP Host:Port.
func NewSim(o SimOptions) (*Sim, error) {
	keys, err := parseToken(o.Token)
	if err != nil {
		return nil, err
	}
	if o.DID == 0 || o.DID == 0xffffffff {
		return nil, errors.New("miio sim: a device id is required")
	}
	sp, err := simSpecOf(o.Model)
	if err != nil {
		return nil, err
	}
	s := &Sim{o: o, m: simModels[o.Model], sp: sp, stats: &simnet.Stats{}, start: time.Now(),
		token: strings.ToLower(strings.TrimSpace(o.Token)), keys: keys, props: map[string]any{}}
	for _, sv := range sp.Services {
		for _, p := range sv.Props {
			if !p.readable() {
				continue
			}
			k := fmt.Sprintf("%d/%d", sv.IID, p.IID)
			if v, ok := s.m.props[k]; ok {
				s.props[k] = v
				continue
			}
			switch {
			case p.Format == "bool":
				s.props[k] = false
			case p.Format == "string":
				s.props[k] = ""
			case len(p.List) > 0:
				s.props[k] = p.List[0].V
			case len(p.Range) == 3:
				s.props[k] = p.Range[0]
			default:
				s.props[k] = float64(0)
			}
		}
	}
	s.beh = o.Behaviour
	if s.beh == nil {
		h := fnv.New64a()
		h.Write([]byte(o.Name))
		s.beh = simnet.NewBehaviour(simnet.DefaultLatency(h.Sum64()))
	}
	port := o.Port
	switch {
	case port == 0:
		port = Port
	case port < 0:
		port = 0
	}
	ln, err := simnet.ListenUDP(net.JoinHostPort(o.Host, strconv.Itoa(port)), s.beh, s.handle)
	if err != nil {
		return nil, err
	}
	s.ln = ln
	return s, nil
}

// Name returns the plan id.
func (s *Sim) Name() string { return s.o.Name }

// Brand returns devices.BrandXiaomi.
func (s *Sim) Brand() string { return devices.BrandXiaomi }

// Addr returns "host:port" where it answers.
func (s *Sim) Addr() string { return s.ln.Addr() }

// MakerID returns the device id as the driver writes it (decimal).
func (s *Sim) MakerID() string { return strconv.FormatUint(uint64(s.o.DID), 10) }

// Model returns the model.
func (s *Sim) Model() string { return s.o.Model }

// Secret returns the token the device accepts now.
func (s *Sim) Secret() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.token
}

// SetSecret changes the token: packets signed with another one go
// unanswered, as a real device leaves them.
func (s *Sim) SetSecret(token string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.token = token
	s.keys, _ = parseToken(token)
}

// Behaviour returns its fault and latency.
func (s *Sim) Behaviour() *simnet.Behaviour { return s.beh }

// Stats returns its counters.
func (s *Sim) Stats() *simnet.Stats { return s.stats }

// Close stops it.
func (s *Sim) Close() error { return s.ln.Close() }

// Prop returns the value of property "siid/piid".
func (s *Sim) Prop(key string) any {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.props[key]
}

// Config returns what a device seeded straight into the database holds,
// with the spec cached in Mapping as the driver caches it, so a Read
// fetches nothing.
func (s *Sim) Config() devices.Config {
	body, _ := json.Marshal(s.sp)
	return devices.Config{
		Brand:   devices.BrandXiaomi,
		ID:      s.MakerID(),
		Addr:    s.Addr(),
		Model:   s.o.Model,
		Name:    s.o.Name,
		Version: s.m.fw,
		Mapping: body,
	}
}

// stamp is the device's time: seconds since it started, from 1000.
func (s *Sim) stamp() uint32 { return 1000 + uint32(time.Since(s.start)/time.Second) }

// SimHelloReply is what device did answers to the discovery Hello at
// stamp: a header alone, its checksum all 0xff (a device set up with a
// token does not tell it).
func SimHelloReply(did, stamp uint32) []byte {
	r := make([]byte, headerSize)
	binary.BigEndian.PutUint16(r, magic)
	binary.BigEndian.PutUint16(r[2:], headerSize)
	binary.BigEndian.PutUint32(r[8:], did)
	binary.BigEndian.PutUint32(r[12:], stamp)
	for i := 16; i < headerSize; i++ {
		r[i] = 0xff
	}
	return r
}

// handle answers one packet.
func (s *Sim) handle(pkt []byte, _ *net.UDPAddr, reply func([]byte)) {
	if isHello(pkt) {
		s.stats.Other()
		reply(SimHelloReply(s.o.DID, s.stamp()))
		return
	}
	s.mu.Lock()
	keys := s.keys
	s.mu.Unlock()
	if keys == nil {
		return
	}
	h, plain, err := keys.unpack(pkt)
	if err != nil || h.DID != s.o.DID {
		return
	}
	var req struct {
		ID     int             `json:"id"`
		Method string          `json:"method"`
		Params json.RawMessage `json:"params"`
	}
	if json.Unmarshal(plain, &req) != nil {
		return
	}
	result, rerr := s.call(req.Method, req.Params)
	msg := map[string]any{"id": req.ID}
	if rerr != nil {
		msg["error"] = rerr
	} else {
		msg["result"] = result
	}
	body, _ := json.Marshal(msg)
	reply(keys.pack(s.o.DID, s.stamp(), append(body, 0)))
}

type simProp struct {
	DID   string `json:"did"`
	SIID  int    `json:"siid"`
	PIID  int    `json:"piid"`
	Value any    `json:"value"`
}

// call carries out a method and counts it.
func (s *Sim) call(method string, params json.RawMessage) (any, *rpcError) {
	switch method {
	case "miIO.info":
		s.stats.Other()
		return map[string]any{
			"model": s.o.Model, "fw_ver": s.m.fw, "hw_ver": "esp32",
			"token": strings.Repeat("0", 32), "life": int(time.Since(s.start) / time.Second),
		}, nil
	case "get_properties":
		var ps []simProp
		if json.Unmarshal(params, &ps) != nil {
			return nil, &rpcError{Code: -32602, Message: "invalid params"}
		}
		s.stats.Read()
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.o.Changing && s.m.changing != "" {
			s.ticks++
			s.props[s.m.changing] = s.m.base + float64(s.ticks%20)*s.m.step
		}
		out := make([]map[string]any, 0, len(ps))
		for _, p := range ps {
			k := fmt.Sprintf("%d/%d", p.SIID, p.PIID)
			v, ok := s.props[k]
			if !ok {
				out = append(out, map[string]any{"did": p.DID, "siid": p.SIID, "piid": p.PIID, "code": -4003})
				continue
			}
			out = append(out, map[string]any{"did": p.DID, "siid": p.SIID, "piid": p.PIID, "code": 0, "value": v})
		}
		return out, nil
	case "set_properties":
		var ps []simProp
		if json.Unmarshal(params, &ps) != nil {
			return nil, &rpcError{Code: -32602, Message: "invalid params"}
		}
		s.mu.Lock()
		out := make([]map[string]any, 0, len(ps))
		var names []string
		for _, p := range ps {
			k := fmt.Sprintf("%d/%d", p.SIID, p.PIID)
			s.props[k] = p.Value
			sid := fmt.Sprintf("s%d_p%d", p.SIID, p.PIID)
			switch v := p.Value.(type) {
			case bool:
				if v {
					names = append(names, "on_"+sid)
				} else {
					names = append(names, "off_"+sid)
				}
			default:
				names = append(names, "set_"+sid)
			}
			out = append(out, map[string]any{"did": p.DID, "siid": p.SIID, "piid": p.PIID, "code": 0})
		}
		s.mu.Unlock()
		s.stats.Acted(strings.Join(names, ","))
		return out, nil
	case "action":
		var a struct {
			SIID int `json:"siid"`
			AIID int `json:"aiid"`
		}
		if json.Unmarshal(params, &a) != nil {
			return nil, &rpcError{Code: -32602, Message: "invalid params"}
		}
		s.mu.Lock()
		// A toggle switches the "on" of its service.
		for _, sv := range s.sp.Services {
			if sv.IID != a.SIID {
				continue
			}
			for _, act := range sv.Actions {
				if act.IID != a.AIID || act.Name != "toggle" {
					continue
				}
				for _, p := range sv.Props {
					if p.Name == "on" && p.Format == "bool" {
						k := fmt.Sprintf("%d/%d", sv.IID, p.IID)
						on, _ := s.props[k].(bool)
						s.props[k] = !on
					}
				}
			}
		}
		s.mu.Unlock()
		s.stats.Acted(fmt.Sprintf("a%d_%d", a.SIID, a.AIID))
		return map[string]any{"code": 0, "out": []any{}}, nil
	}
	s.stats.Other()
	return nil, &rpcError{Code: -32601, Message: "method not found"}
}

// SimSpecHandler serves what the driver fetches of miot-spec.org (the
// index of released instances and an instance by type) for SimModels,
// under any prefix: point the driver's spec address at the server, or at
// the server plus a path.
func SimSpecHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path := r.URL.Path
		switch {
		case strings.HasSuffix(path, "/instances"):
			type inst struct {
				Model   string `json:"model"`
				Version int    `json:"version"`
				Type    string `json:"type"`
				Status  string `json:"status"`
				TS      int64  `json:"ts"`
			}
			var idx struct {
				Instances []inst `json:"instances"`
			}
			for _, m := range SimModels {
				idx.Instances = append(idx.Instances, inst{m, 1, simTypeOf(simModels[m].raw), "released", 1600000000})
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(idx)
		case strings.HasSuffix(path, "/instance"):
			urn := r.URL.Query().Get("type")
			for _, m := range SimModels {
				if raw := simModels[m].raw; simTypeOf(raw) == urn {
					w.Header().Set("Content-Type", "application/json")
					_, _ = w.Write(raw)
					return
				}
			}
			http.NotFound(w, r)
		default:
			http.NotFound(w, r)
		}
	})
}
