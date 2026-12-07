package devices

// driver.go is the seam for Wi-Fi devices that speak their maker's own
// protocol on the home network (Tuya, Xiaomi, Shelly, ...), next to the
// devices of docs/DEVICES.md that speak the bot's MQTT protocol. A Driver
// knows one brand: it finds the brand's devices on the network, reads one
// (what it is, as a Manifest, and its state now) and sends it an action.
// The hub keeps them like the MQTT devices, so their states, actions,
// schedules, helpers and journal work the same; it polls them instead of
// waiting for their messages.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"net"
	"net/netip"
	"strings"
)

// KindMQTT is the kind of a device of the bot's own protocol; a Wi-Fi
// device's kind is its brand.
const KindMQTT = "mqtt"

// The brands of Wi-Fi devices.
const (
	BrandTuya     = "tuya"
	BrandXiaomi   = "xiaomi"
	BrandShelly   = "shelly"
	BrandTasmota  = "tasmota"
	BrandYeelight = "yeelight"
	BrandSonoff   = "sonoff"
	BrandMatter   = "matter"
)

// Brands lists the brands in the order the bot shows them.
var Brands = []string{BrandTuya, BrandXiaomi, BrandShelly, BrandTasmota, BrandYeelight, BrandSonoff, BrandMatter}

// Need is what the owner must give before a found device can be added.
type Need string

const (
	// NeedNone: nothing, it can be added as it is.
	NeedNone Need = ""
	// NeedKey: the Tuya local key (16 characters).
	NeedKey Need = "key"
	// NeedToken: the Xiaomi token (32 hex digits).
	NeedToken Need = "token"
	// NeedPassword: the device's own password (Shelly, Tasmota with one set).
	NeedPassword Need = "password"
	// NeedUnsupported: found and named, but the bot cannot control it; Why
	// says why.
	NeedUnsupported Need = "unsupported"
)

// Reasons a found device cannot be controlled (Found.Why); the chat
// explains each one ("devices.why_<reason>").
const (
	WhyMatter       = "matter"        // Matter: found, not controlled yet
	WhySonoffStock  = "sonoff_stock"  // Sonoff with the stock firmware: its LAN key is the eWeLink cloud's
	WhyYeelightLAN  = "yeelight_lan"  // a Yeelight with "LAN control" off
	WhyTuyaProtocol = "tuya_protocol" // a Tuya protocol version the bot does not speak
)

// Found is a device a scan found, or a probe of an address recognised.
type Found struct {
	Brand string `json:"brand"`
	// ID is the maker's id of the device: Tuya's gwId, Xiaomi's did, the
	// MAC or the name of the others. With Brand it tells the device
	// whatever its address is now.
	ID string `json:"id"`
	// Addr is where it answers: "host" or "host:port".
	Addr string `json:"addr"`
	// Model, Name and Version are as the device told them, any may be "".
	Model   string `json:"model,omitempty"`
	Name    string `json:"name,omitempty"`
	Version string `json:"version,omitempty"`
	Need    Need   `json:"need,omitempty"`
	Why     string `json:"why,omitempty"`
	// Extra carries what the driver learnt and wants back in Config.Extra
	// (a Tuya protocol version, a Shelly generation).
	Extra map[string]string `json:"extra,omitempty"`
}

// Config is what the bot keeps of a Wi-Fi device besides its secret
// (devices.config). A driver may change Addr, Version and Extra as it
// learns (the hub stores them when they change).
type Config struct {
	Brand   string            `json:"brand"`
	ID      string            `json:"id"`
	Addr    string            `json:"addr"`
	Model   string            `json:"model,omitempty"`
	Name    string            `json:"name,omitempty"`
	Version string            `json:"version,omitempty"`
	Extra   map[string]string `json:"extra,omitempty"`
	// Mapping is the driver's own description of the device, when it has
	// one: the Tuya data points from tinytuya's devices.json, the cached
	// MIoT spec of a Xiaomi model.
	Mapping json.RawMessage `json:"mapping,omitempty"`
}

// ConfigOf turns a Found into the Config of a new device.
func ConfigOf(f Found) Config {
	c := Config{Brand: f.Brand, ID: f.ID, Addr: f.Addr, Model: f.Model, Name: f.Name, Version: f.Version}
	if len(f.Extra) > 0 {
		c.Extra = make(map[string]string, len(f.Extra))
		for k, v := range f.Extra {
			c.Extra[k] = v
		}
	}
	return c
}

// The errors of a driver.
var (
	// ErrAuth: the device refused the secret (a wrong key, token or
	// password, or a Tuya key that changed when it was paired again).
	ErrAuth = errors.New("devices: the device refused the key")
	// ErrNotThis: the address is not a device of this brand (Probe).
	ErrNotThis = errors.New("devices: not a device of this brand")
	// ErrUnsupported: the bot can find this device but not control it.
	ErrUnsupported = errors.New("devices: the bot cannot control this device")
	// ErrUnreachable: the device did not answer at its address.
	ErrUnreachable = errors.New("devices: the device did not answer")
	// ErrSilent: the device answered at its address but not the call. A
	// device given a wrong key (a Xiaomi token) stays silent, but so does
	// one whose answer was lost on the way: the hub takes it for a wrong
	// key only when it happens offlineAfter times in a row, or when a key
	// was just typed (adding the device, changing its key).
	ErrSilent = errors.New("devices: the device did not answer the call: a wrong key, or the answer was lost")
	// ErrNoSpec: the description of the model, which the driver needs to
	// know what the device can do, is not available (the MIoT spec of a
	// Xiaomi model when miot-spec.org cannot be reached).
	ErrNoSpec = errors.New("devices: the description of the model is not available")
)

// Import is a device read from a file the owner sent (tinytuya's
// devices.json): what it is and its secret.
type Import struct {
	Found   Found
	Secret  string
	Mapping json.RawMessage
}

// Service is a service a device announces over mDNS.
type Service struct {
	// Type is the service type with its protocol: "_shelly._tcp".
	Type     string
	Instance string
	Host     string
	Addr     netip.Addr
	Port     int
	TXT      map[string]string
}

// ScanEnv is what a scan shares with the drivers. Services and WebHosts
// block until the shared mDNS browse and the sweep of port 80 are done
// (a few seconds into the scan); a driver that needs neither does not
// wait for them.
type ScanEnv struct {
	// Nets are the networks scanned, Broadcasts their broadcast addresses.
	Nets       []*net.IPNet
	Broadcasts []netip.Addr
	// Services returns what mDNS found, of every type in MDNSTypes.
	Services func(ctx context.Context) []Service
	// WebHosts returns the hosts with TCP port 80 open.
	WebHosts func(ctx context.Context) []netip.Addr
}

// MDNSTypes are the mDNS service types the scan browses.
var MDNSTypes = []string{"_shelly._tcp", "_http._tcp", "_ewelink._tcp", "_miio._udp", "_matter._tcp", "_matterc._udp", "_hap._tcp"}

// Driver talks to the devices of one brand. Every call is on its own:
// the driver connects, does it and disconnects, so a device is free for
// its maker's app between the polls. Calls are bounded by ctx.
type Driver interface {
	Brand() string
	// Discover finds the brand's devices: it may broadcast and listen
	// until ctx ends, and use env's shared results.
	Discover(ctx context.Context, env *ScanEnv) ([]Found, error)
	// Probe tells whether a device of the brand answers at addr (an
	// address the owner typed); ErrNotThis when not.
	Probe(ctx context.Context, addr string) (Found, error)
	// Read connects with the secret and returns what the device is and its
	// state now, keyed by the manifest's state ids.
	Read(ctx context.Context, cfg *Config, secret string) (*Manifest, map[string]any, error)
	// Act sends one action of the manifest with checked params; it is
	// never repeated.
	Act(ctx context.Context, cfg *Config, secret, action string, params map[string]any) (Result, error)
}

// WiFiDeviceID makes the device id of a Wi-Fi device from its brand and
// the maker's id: [a-z0-9-], at most 32 characters, so it is a ValidID.
func WiFiDeviceID(brand, id string) string {
	var b strings.Builder
	dash := false
	for _, r := range strings.ToLower(id) {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9':
			b.WriteRune(r)
			dash = false
		case !dash && b.Len() > 0:
			b.WriteByte('-')
			dash = true
		}
	}
	s := brand + "-" + strings.Trim(b.String(), "-")
	if len(s) <= 32 {
		return s
	}
	// Too long: the start, then a hash of all of it, so ids that differ
	// only at the end (the last digit of a MAC) stay apart.
	h := fnv.New32a()
	h.Write([]byte(s))
	return strings.TrimRight(s[:23], "-") + "-" + fmt.Sprintf("%08x", h.Sum32())
}
