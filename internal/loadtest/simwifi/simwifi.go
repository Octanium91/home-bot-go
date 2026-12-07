//go:build loadtest

// Package simwifi simulates the Wi-Fi devices of the load test that speak
// plain protocols (docs/LOADTEST.md, 5.4): Shelly (Gen1 and Gen2+), Tasmota,
// Sonoff in DIY mode and Yeelight. Each answers exactly what the bot's
// driver in internal/devices/wifi/<brand> asks, on a loopback address, with
// the faults and latency of a simnet.Behaviour, and counts its reads and
// actions in simnet.Stats.
package simwifi

import (
	"crypto/sha256"
	"encoding/hex"
	"hash/fnv"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"

	"github.com/Octanium91/home-bot-go/internal/loadtest/simnet"
)

// Spec is one simulated device of the plan.
type Spec struct {
	// Name is the plan id, e.g. "shelly-012".
	Name string
	// Host is the loopback IP it listens on, e.g. "127.12.0.12" ("" is
	// 127.0.0.1).
	Host string
	// Port: 0 is the brand's port (Shelly and Tasmota 80, Sonoff 8081,
	// Yeelight 55443); -1 is an ephemeral port (tests).
	Port int
	// Variant: Shelly "gen1" | "gen2" (also "gen1-2ch" | "gen2-2ch", two
	// relays); Tasmota "relay" | "energy" | "bulb"; Sonoff "" (a DIY
	// relay); Yeelight "white" | "color".
	Variant string
	// Secret: the Shelly password or the Tasmota web password ("" none);
	// "" for Sonoff and Yeelight.
	Secret string
	// Changing: something (temperature, power, signal, ...) changes on
	// every read, so the bot stores the state every time.
	Changing bool
	// ID is the basis of the maker's id, unique per device: a MAC
	// ("AA:BB:CC:00:00:12", 12 hex digits with any separators), a Shelly
	// Gen2 id ("shellyplus1pm-aabbcc000012") or any string (hashed).
	ID string
	// Behaviour is its fault and latency; nil is
	// simnet.NewBehaviour(simnet.DefaultLatency(seed of Name)).
	Behaviour *simnet.Behaviour
}

// The brands' ports.
const (
	portHTTP     = 80
	portSonoff   = 8081
	portYeelight = 55443
)

// listenAddr is the address to listen on for s.
func (s Spec) listenAddr(def int) string {
	host := s.Host
	if host == "" {
		host = "127.0.0.1"
	}
	port := s.Port
	switch {
	case port == 0:
		port = def
	case port < 0:
		port = 0
	}
	return net.JoinHostPort(host, strconv.Itoa(port))
}

// behaviour returns s's behaviour or the default one.
func (s Spec) behaviour() *simnet.Behaviour {
	if s.Behaviour != nil {
		return s.Behaviour
	}
	return simnet.NewBehaviour(simnet.DefaultLatency(seedOf(s.Name)))
}

// seedOf derives a seed from a name.
func seedOf(name string) uint64 {
	h := fnv.New64a()
	h.Write([]byte(name))
	return h.Sum64()
}

// macOf returns 12 upper-case hex digits for id: the digits of id when it
// is a MAC, else a hash of it.
func macOf(id string) string {
	if s := strings.NewReplacer(":", "", "-", "", ".", "").Replace(id); len(s) == 12 && isHex(s) {
		return strings.ToUpper(s)
	}
	h := sha256.Sum256([]byte(id))
	return strings.ToUpper(hex.EncodeToString(h[:6]))
}

func isHex(s string) bool {
	_, err := hex.DecodeString(s)
	return err == nil
}

// colonMAC writes 12 hex digits as AA:BB:CC:DD:EE:FF.
func colonMAC(mac string) string {
	parts := make([]string, 0, 6)
	for i := 0; i+2 <= len(mac); i += 2 {
		parts = append(parts, mac[i:i+2])
	}
	return strings.Join(parts, ":")
}

// base is what every simulated device shares.
type base struct {
	name, brand string
	addr        string
	beh         *simnet.Behaviour
	stats       simnet.Stats
	changing    bool
	closer      interface{ Close() error }

	mu     sync.Mutex
	secret string
	// reads counts the reads served: what changes on every read is made
	// of it.
	reads int
}

func newBase(s Spec, brand string) *base {
	return &base{name: s.Name, brand: brand, beh: s.behaviour(), changing: s.Changing, secret: s.Secret}
}

// Name is the plan id.
func (b *base) Name() string { return b.name }

// Brand is the devices.Brand* of the device.
func (b *base) Brand() string { return b.brand }

// Addr is "host:port" where it answers.
func (b *base) Addr() string { return b.addr }

// Secret is the password the device accepts now ("" none).
func (b *base) Secret() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.secret
}

// SetSecret changes the password the device accepts.
func (b *base) SetSecret(s string) {
	b.mu.Lock()
	b.secret = s
	b.mu.Unlock()
}

// Behaviour is its fault and latency.
func (b *base) Behaviour() *simnet.Behaviour { return b.beh }

// Stats are its counters.
func (b *base) Stats() *simnet.Stats { return &b.stats }

// Close stops it.
func (b *base) Close() error {
	if b.closer == nil {
		return nil
	}
	return b.closer.Close()
}

// tick counts a read and returns the jitter of this read: 0 to 9, never
// the same twice in a row, or always 0 when the device does not change.
// Call with mu held.
func (b *base) tick() int {
	b.reads++
	if !b.changing {
		return 0
	}
	return b.reads % 10
}

// gate applies the behaviour to a request on a connection that was
// accepted before the fault (the HTTP clients keep connections alive, and
// the listener only applies faults when it accepts): stalled holds it,
// garbage and offline drop it.
func gate(beh *simnet.Behaviour, h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		changed := beh.Changed()
		switch beh.Fault() {
		case simnet.FaultStalled:
			select {
			case <-r.Context().Done():
			case <-changed:
			}
			panic(http.ErrAbortHandler)
		case simnet.FaultGarbage:
			if hj, ok := w.(http.Hijacker); ok {
				if c, _, err := hj.Hijack(); err == nil {
					c.Write(simnet.Garbage(64))
					c.Close()
					return
				}
			}
			panic(http.ErrAbortHandler)
		case simnet.FaultOffline:
			panic(http.ErrAbortHandler)
		}
		h.ServeHTTP(w, r)
	})
}

// writeJSON writes a JSON body.
func writeJSON(w http.ResponseWriter, status int, body []byte) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	w.Write(body)
}

// Interface checks.
var (
	_ simnet.Device = (*Shelly)(nil)
	_ simnet.Device = (*Tasmota)(nil)
	_ simnet.Device = (*Sonoff)(nil)
	_ simnet.Device = (*Yeelight)(nil)
)
