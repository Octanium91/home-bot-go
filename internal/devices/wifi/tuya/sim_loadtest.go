//go:build loadtest

package tuya

// sim_loadtest.go is the simulated Tuya device of the load test
// (docs/LOADTEST.md, 5.4): the device side of the protocol, promoted from
// the test fake, on a simnet listener with its faults and latency.

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"net"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Octanium91/home-bot-go/internal/devices"
	"github.com/Octanium91/home-bot-go/internal/loadtest/simnet"
)

// SimOptions describe a simulated Tuya device.
type SimOptions struct {
	Name    string // plan id, e.g. "tuya-017"
	ID      string // the Tuya gwId (devId)
	Host    string // loopback IP, e.g. "127.10.0.17"
	Port    int    // 0 = 6668; negative = any free port
	Version string // "3.1", "3.3", "3.4" or "3.5" ("" = "3.3")
	Key     string // 16-char local key
	// Kind is "plug" (switch and power metering), "switch" (1 to 3
	// gangs) or "dimmer" (switch and brightness); "" = "plug".
	Kind string
	// Gangs is the number of gangs of a switch, 1 to 3 (0 = from the
	// name).
	Gangs int
	// Changing: a data point changes on every read (voltage, power and
	// current of a plug; a running countdown of a switch or dimmer), so
	// the bot writes the state every time.
	Changing bool
	// Behaviour is its fault and latency; nil = simnet.DefaultLatency
	// seeded from the name.
	Behaviour *simnet.Behaviour
}

// Sim is a simulated Tuya device. It takes one connection at a time: a
// second one while the first is open is closed at once, as real devices
// do.
type Sim struct {
	o     SimOptions
	beh   *simnet.Behaviour
	stats *simnet.Stats
	ln    *simnet.Listener
	gangs int

	mu    sync.Mutex
	key   []byte
	dps   map[string]any
	busy  bool
	ticks int
}

var _ simnet.Device = (*Sim)(nil)

// simSeed is a seed derived from a name.
func simSeed(name string) uint64 {
	h := fnv.New64a()
	h.Write([]byte(name))
	return h.Sum64()
}

// NewSim starts a simulated device listening on Host:Port.
func NewSim(o SimOptions) (*Sim, error) {
	if o.Version == "" {
		o.Version = "3.3"
	}
	switch o.Version {
	case "3.1", "3.3", "3.4", "3.5":
	default:
		return nil, fmt.Errorf("tuya sim: protocol %q", o.Version)
	}
	if len(o.Key) != 16 {
		return nil, errors.New("tuya sim: a local key of 16 characters is required")
	}
	if strings.TrimSpace(o.ID) == "" {
		return nil, errors.New("tuya sim: no id")
	}
	if o.Kind == "" {
		o.Kind = "plug"
	}
	s := &Sim{o: o, key: []byte(o.Key), stats: &simnet.Stats{}}
	switch o.Kind {
	case "plug":
		s.dps = map[string]any{"1": true, "9": float64(0), "18": float64(250), "19": float64(575), "20": float64(2301)}
	case "switch":
		s.gangs = o.Gangs
		if s.gangs <= 0 {
			s.gangs = 1 + int(simSeed(o.Name)%3)
		}
		if s.gangs > 3 {
			s.gangs = 3
		}
		s.dps = map[string]any{}
		for i := 1; i <= s.gangs; i++ {
			s.dps[strconv.Itoa(i)] = i%2 == 1
			s.dps[strconv.Itoa(6+i)] = float64(0)
		}
	case "dimmer":
		s.dps = map[string]any{"1": true, "2": float64(500), "3": float64(10), "6": float64(0)}
	default:
		return nil, fmt.Errorf("tuya sim: kind %q", o.Kind)
	}
	s.beh = o.Behaviour
	if s.beh == nil {
		s.beh = simnet.NewBehaviour(simnet.DefaultLatency(simSeed(o.Name)))
	}
	port := o.Port
	switch {
	case port == 0:
		port, _ = strconv.Atoi(tcpPort)
	case port < 0:
		port = 0
	}
	ln, err := simnet.ListenTCP(net.JoinHostPort(o.Host, strconv.Itoa(port)), s.beh, s.serve)
	if err != nil {
		return nil, err
	}
	s.ln = ln
	return s, nil
}

// Name returns the plan id.
func (s *Sim) Name() string { return s.o.Name }

// Brand returns devices.BrandTuya.
func (s *Sim) Brand() string { return devices.BrandTuya }

// Addr returns "host:port" where it listens.
func (s *Sim) Addr() string { return s.ln.Addr() }

// MakerID returns the gwId.
func (s *Sim) MakerID() string { return s.o.ID }

// Version returns the protocol version.
func (s *Sim) Version() string { return s.o.Version }

// Kind returns the kind of device.
func (s *Sim) Kind() string { return s.o.Kind }

// Secret returns the local key the device accepts now.
func (s *Sim) Secret() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return string(s.key)
}

// SetSecret changes the local key; connections made after it with the old
// key are dropped at their first frame.
func (s *Sim) SetSecret(key string) {
	s.mu.Lock()
	s.key = []byte(key)
	s.mu.Unlock()
}

// Behaviour returns its fault and latency.
func (s *Sim) Behaviour() *simnet.Behaviour { return s.beh }

// Stats returns its counters.
func (s *Sim) Stats() *simnet.Stats { return s.stats }

// Close stops it.
func (s *Sim) Close() error { return s.ln.Close() }

// DPS returns a copy of the data points.
func (s *Sim) DPS() map[string]any {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make(map[string]any, len(s.dps))
	for k, v := range s.dps {
		out[k] = v
	}
	return out
}

// The Tuya categories and product keys of the kinds.
var (
	simCategory = map[string]string{"plug": "cz", "switch": "kg", "dimmer": "tgq"}
	simProduct  = map[string]string{"plug": "simplugmeter0001", "switch": "simwallswitch001", "dimmer": "simdimmer0000001"}
)

// ProductKey returns the product key its beacon carries.
func (s *Sim) ProductKey() string { return simProduct[s.o.Kind] }

// Beacon returns the beacon it broadcasts (SimBeacon of its id, host,
// version and product key).
func (s *Sim) Beacon() ([]byte, error) {
	return SimBeacon(s.o.ID, s.o.Host, s.o.Version, s.ProductKey())
}

// simDP is one data point of the devices.json mapping of a kind.
type simDP struct {
	Code   string         `json:"code"`
	Type   string         `json:"type"`
	Values map[string]any `json:"values"`
}

func simInt(min, max, scale float64, unit string) map[string]any {
	v := map[string]any{"min": min, "max": max, "scale": scale, "step": 1}
	if unit != "" {
		v["unit"] = unit
	}
	return v
}

// mapping returns the devices.json mapping of the device.
func (s *Sim) mapping() map[string]simDP {
	m := map[string]simDP{}
	switch s.o.Kind {
	case "plug":
		m["1"] = simDP{"switch_1", "Boolean", map[string]any{}}
		m["9"] = simDP{"countdown_1", "Integer", simInt(0, 86400, 0, "s")}
		m["18"] = simDP{"cur_current", "Integer", simInt(0, 30000, 0, "mA")}
		m["19"] = simDP{"cur_power", "Integer", simInt(0, 50000, 1, "W")}
		m["20"] = simDP{"cur_voltage", "Integer", simInt(0, 5000, 1, "V")}
	case "switch":
		for i := 1; i <= s.gangs; i++ {
			n := strconv.Itoa(i)
			m[n] = simDP{"switch_" + n, "Boolean", map[string]any{}}
			m[strconv.Itoa(6+i)] = simDP{"countdown_" + n, "Integer", simInt(0, 86400, 0, "s")}
		}
	case "dimmer":
		m["1"] = simDP{"switch_led_1", "Boolean", map[string]any{}}
		m["2"] = simDP{"bright_value_1", "Integer", simInt(10, 1000, 0, "")}
		m["3"] = simDP{"brightness_min_1", "Integer", simInt(10, 1000, 0, "")}
		m["6"] = simDP{"countdown_1", "Integer", simInt(0, 86400, 0, "s")}
	}
	return m
}

// Config returns what a device seeded straight into the database holds:
// its id, address, version, category and the mapping of devices.json, so
// the first Read succeeds and an Act needs no query first.
func (s *Sim) Config() devices.Config {
	raw, _ := json.Marshal(s.mapping())
	return devices.Config{
		Brand:   devices.BrandTuya,
		ID:      s.o.ID,
		Addr:    s.Addr(),
		Model:   s.ProductKey(),
		Name:    s.o.Name,
		Version: s.o.Version,
		Extra:   map[string]string{extraCategory: simCategory[s.o.Kind], extraProduct: s.ProductKey()},
		Mapping: raw,
	}
}

// SimBeacon returns the UDP beacon a device of version broadcasts: a 55AA
// frame encrypted with the beacon key for 3.2 to 3.4, a 6699 frame for 3.5
// (both to port 6667), and a frame in the clear for 3.1 (to port 6666).
func SimBeacon(id, host, version, productKey string) ([]byte, error) {
	p := marshal(map[string]any{
		"ip": host, "gwId": id, "active": 2, "ability": 0, "mode": 0,
		"encrypt": version != "3.1", "productKey": productKey, "version": version,
	})
	var zero uint32
	switch version {
	case "3.1":
		return pack55AA(0, 0x12, &zero, p, nil), nil
	case "3.2", "3.3", "3.4":
		enc, err := encryptECB(udpKey, p, true)
		if err != nil {
			return nil, err
		}
		return pack55AA(0, 0x13, &zero, enc, nil), nil
	case "3.5":
		return pack6699(0, 0x23, &zero, p, udpKey, randomBytes(gcmNonce))
	}
	return nil, fmt.Errorf("tuya sim: protocol %q", version)
}

// simConn is one connection to the simulated device.
type simConn struct {
	s       *Sim
	c       net.Conn
	version string
	key     []byte // the local key, then the session key once negotiated
	lk      []byte // the local key
	seq     uint32
	remote  []byte // the device's nonce
	local   []byte // the client's nonce
}

// serve handles one connection the listener accepted.
func (s *Sim) serve(c net.Conn) {
	defer c.Close()
	s.mu.Lock()
	if s.busy {
		s.mu.Unlock()
		s.stats.Other()
		return
	}
	s.busy = true
	key := bytes.Clone(s.key)
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		s.busy = false
		s.mu.Unlock()
	}()
	sc := &simConn{s: s, c: c, version: s.o.Version, key: key, lk: key, remote: randomBytes(16)}
	r := bufio.NewReader(c)
	for {
		_ = c.SetDeadline(time.Now().Add(15 * time.Second))
		b, err := readFrame(r)
		if err != nil {
			return
		}
		if !sc.handle(b) {
			return
		}
	}
}

// open reads a client's frame; false when it does not check with the key.
func (sc *simConn) open(b []byte) (frame, []byte, bool) {
	var k []byte
	if sc.version == "3.4" || sc.version == "3.5" {
		k = sc.key
	}
	fr, err := unpack(b, k, retNone)
	if err != nil {
		return frame{}, nil, false
	}
	p := fr.payload
	switch sc.version {
	case "3.1":
		if fr.cmd == cmdControl {
			if p, err = open31(sc.key, p); err != nil {
				return frame{}, nil, false
			}
		}
	case "3.3":
		p = trimHeader(p, "3.3", false)
		if p, err = decryptECB(sc.key, p); err != nil {
			return frame{}, nil, false
		}
	case "3.4":
		if p, err = decryptECB(sc.key, p); err != nil {
			return frame{}, nil, false
		}
		p = trimHeader(p, "3.4", false)
	case "3.5":
		p = trimHeader(p, "3.5", false)
	}
	return fr, p, true
}

// reply sends a device's frame; header puts the version header first.
func (sc *simConn) reply(cmd uint32, payload []byte, header bool) bool {
	sc.seq++
	var zero uint32
	var b []byte
	switch sc.version {
	case "3.1":
		b = pack55AA(sc.seq, cmd, &zero, payload, nil)
	case "3.3":
		var p []byte
		if len(payload) > 0 {
			p, _ = encryptECB(sc.key, payload, true)
			if header {
				p = append(versionHeader("3.3"), p...)
			}
		}
		b = pack55AA(sc.seq, cmd, &zero, p, nil)
	case "3.4":
		p := payload
		if len(p) > 0 {
			if header {
				p = append(versionHeader("3.4"), p...)
			}
			p, _ = encryptECB(sc.key, p, true)
		}
		b = pack55AA(sc.seq, cmd, &zero, p, sc.key)
	case "3.5":
		p := payload
		if header && len(p) > 0 {
			p = append(versionHeader("3.5"), p...)
		}
		var err error
		if b, err = pack6699(sc.seq, cmd, &zero, p, sc.key, randomBytes(gcmNonce)); err != nil {
			return false
		}
	}
	_, err := sc.c.Write(b)
	return err == nil
}

// dpsJSON is the message that reports the data points (those of want, all
// when nil).
func (sc *simConn) dpsJSON(want map[string]any) []byte {
	sc.s.mu.Lock()
	dps := map[string]any{}
	for k, v := range sc.s.dps {
		if _, ok := want[k]; want == nil || ok {
			dps[k] = v
		}
	}
	sc.s.mu.Unlock()
	if sc.version == "3.4" || sc.version == "3.5" {
		return marshal(map[string]any{"protocol": 4, "t": time.Now().Unix(), "data": map[string]any{"dps": dps}})
	}
	return marshal(map[string]any{"devId": sc.s.o.ID, "dps": dps})
}

// read counts a read and, for a changing device, moves the data point
// that changes on every read.
func (s *Sim) read() {
	s.stats.Read()
	if !s.o.Changing {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.ticks++
	n := float64(s.ticks % 40)
	switch s.o.Kind {
	case "plug":
		s.dps["20"] = 2280 + n
		if on, _ := s.dps["1"].(bool); on {
			s.dps["19"] = 560 + n*3
			s.dps["18"] = 245 + n
		} else {
			s.dps["19"], s.dps["18"] = float64(0), float64(0)
		}
	case "switch":
		s.dps["7"] = 3600 - n
	case "dimmer":
		s.dps["6"] = 3600 - n
	}
}

// set takes the data points of a control and returns the action they are.
func (s *Sim) set(dps map[string]any) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	keys := make([]string, 0, len(dps))
	for k, v := range dps {
		if v == nil {
			continue
		}
		s.dps[k] = v
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool {
		a, _ := strconv.Atoi(keys[i])
		b, _ := strconv.Atoi(keys[j])
		return a < b
	})
	var names []string
	for _, k := range keys {
		var name string
		switch v := dps[k].(type) {
		case bool:
			name = "turn_off"
			if v {
				name = "turn_on"
			}
			if s.o.Kind == "switch" && s.gangs > 1 {
				name += "_" + k
			}
		default:
			name = "set_dp_" + k
			if s.o.Kind == "dimmer" && k == "2" {
				name = "set_brightness"
			}
		}
		names = append(names, name)
	}
	if s.o.Kind == "plug" {
		if on, _ := s.dps["1"].(bool); !on {
			s.dps["18"], s.dps["19"] = float64(0), float64(0)
		} else if s.dps["19"] == float64(0) {
			s.dps["18"], s.dps["19"] = float64(250), float64(575)
		}
	}
	return strings.Join(names, ",")
}

// handle answers one frame; false drops the connection.
func (sc *simConn) handle(b []byte) bool {
	fr, p, ok := sc.open(b)
	if !ok {
		return false
	}
	var zero uint32
	switch fr.cmd {
	case cmdSessStart:
		sc.s.stats.Other()
		sc.local = p
		inner := append(bytes.Clone(sc.remote), hmacSHA256(sc.lk, p)...)
		sc.seq++
		if sc.version == "3.4" {
			inner, _ = encryptECB(sc.lk, inner, true)
			_, err := sc.c.Write(pack55AA(sc.seq, cmdSessResp, &zero, inner, sc.lk))
			return err == nil
		}
		out, err := pack6699(sc.seq, cmdSessResp, &zero, inner, sc.lk, randomBytes(gcmNonce))
		if err != nil {
			return false
		}
		_, err = sc.c.Write(out)
		return err == nil
	case cmdSessFinish:
		sc.s.stats.Other()
		if !bytes.Equal(p, hmacSHA256(sc.lk, sc.remote)) {
			return false
		}
		k, err := sessionKey(sc.version, sc.lk, sc.local, sc.remote)
		if err != nil {
			return false
		}
		sc.key = k
		return true
	case cmdDPQuery, cmdDPQueryNew:
		sc.s.read()
		if !sc.reply(fr.cmd, nil, false) { // an acknowledgement first, as some do
			return false
		}
		return sc.reply(fr.cmd, sc.dpsJSON(nil), false)
	case cmdControl, cmdControlNew:
		var m map[string]any
		if err := json.Unmarshal(p, &m); err != nil {
			return false
		}
		dps, _ := dpsOf(m)
		query := fr.cmd == cmdControlNew && m["data"] == nil
		for _, v := range dps {
			if v != nil {
				query = false
			}
		}
		if query {
			// A device22 query names the data points.
			sc.s.read()
			return sc.reply(cmdStatus, sc.dpsJSON(dps), true)
		}
		sc.s.stats.Acted(sc.s.set(dps))
		if !sc.reply(cmdControl, nil, false) {
			return false
		}
		return sc.reply(cmdStatus, sc.dpsJSON(dps), true)
	case cmdHeartBeat:
		sc.s.stats.Other()
		return sc.reply(cmdHeartBeat, nil, false)
	}
	sc.s.stats.Other()
	return false
}
