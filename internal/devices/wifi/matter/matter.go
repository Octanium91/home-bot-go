// Package matter finds Matter devices on the home network and names them;
// it does not control them (commissioning a device into the bot's own
// fabric is not done yet). Found devices carry devices.WhyMatter.
//
// A Matter device announces over DNS-SD (Matter Core Specification,
// section 4.3): "_matterc._udp" while it is commissionable, with the TXT
// keys D (discriminator), VP ("<vendor id>+<product id>", decimal), CM
// (commissioning mode), DT (device type, decimal) and DN (device name);
// "_matter._tcp" once it is commissioned, named
// "<compressed fabric id>-<node id>" and without those keys. The keys are
// as connectedhomeip's src/lib/dnssd/TxtFields.h reads them.
package matter

import (
	"context"
	"fmt"
	"net"
	"strconv"
	"strings"

	"github.com/Octanium91/home-bot-go/internal/devices"
)

// Driver finds Matter devices.
type Driver struct{}

// New returns the driver.
func New() *Driver { return &Driver{} }

// Brand returns devices.BrandMatter.
func (d *Driver) Brand() string { return devices.BrandMatter }

const (
	operational    = "_matter._tcp"
	commissionable = "_matterc._udp"
)

// vendors names well-known vendor ids, as the CSA Distributed Compliance
// Ledger lists them (https://on.dcl.csa-iot.org/dcl/vendorinfo/vendors,
// looked up 2026-12-07; Apple and Google also in connectedhomeip's
// src/lib/core/CHIPVendorIdentifiers.hpp).
var vendors = map[uint16]string{
	0x100B: "Signify",
	0x1021: "Legrand",
	0x109B: "Leviton",
	0x110A: "SmartThings",
	0x115A: "Nanoleaf",
	0x115F: "Aqara",
	0x117C: "IKEA",
	0x1188: "TP-Link",
	0x125D: "Tuya",
	0x126E: "Xiaomi",
	0x130A: "Eve",
	0x1312: "Yeelight",
	0x131B: "Espressif",
	0x1321: "SONOFF",
	0x1345: "Meross",
	0x1349: "Apple",
	0x1387: "Govee",
	0x1397: "SwitchBot",
	0x1490: "Shelly",
	0x6006: "Google",
}

// Discover lists the Matter services mDNS found.
func (d *Driver) Discover(ctx context.Context, env *devices.ScanEnv) ([]devices.Found, error) {
	if env == nil || env.Services == nil {
		return nil, nil
	}
	var found []devices.Found
	seen := map[string]bool{}
	for _, s := range env.Services(ctx) {
		if s.Type != operational && s.Type != commissionable || s.Instance == "" || !s.Addr.IsValid() {
			continue
		}
		key := s.Type + "/" + s.Instance
		if seen[key] {
			continue
		}
		seen[key] = true
		f := devices.Found{
			Brand: devices.BrandMatter, ID: s.Instance,
			Addr:  net.JoinHostPort(s.Addr.String(), strconv.Itoa(s.Port)),
			Model: model(s.TXT["VP"]), Name: s.TXT["DN"],
			Need: devices.NeedUnsupported, Why: devices.WhyMatter,
			Extra: map[string]string{"commissionable": strconv.FormatBool(s.Type == commissionable)},
		}
		if dt := s.TXT["DT"]; dt != "" {
			f.Extra["device_type"] = dt
		}
		found = append(found, f)
	}
	return found, nil
}

// model names a device by its VP: "Aqara (VID 0x115F) PID 0x2004", or
// "VID 0xFFF1 PID 0x8000" for a vendor not in the table; "" without one.
func model(vp string) string {
	if vp == "" {
		return ""
	}
	v, p, hasPID := strings.Cut(vp, "+")
	vid, err := strconv.ParseUint(v, 10, 16)
	if err != nil {
		return ""
	}
	s := fmt.Sprintf("VID 0x%04X", vid)
	if name, ok := vendors[uint16(vid)]; ok {
		s = name + " (" + s + ")"
	}
	if hasPID {
		if pid, err := strconv.ParseUint(p, 10, 16); err == nil {
			s += fmt.Sprintf(" PID 0x%04X", pid)
		}
	}
	return s
}

// Probe does not recognise Matter devices by their address.
func (d *Driver) Probe(context.Context, string) (devices.Found, error) {
	return devices.Found{}, devices.ErrNotThis
}

// Read: the bot cannot control Matter devices yet.
func (d *Driver) Read(context.Context, *devices.Config, string) (*devices.Manifest, map[string]any, error) {
	return nil, nil, devices.ErrUnsupported
}

// Act: the bot cannot control Matter devices yet.
func (d *Driver) Act(context.Context, *devices.Config, string, string, map[string]any) (devices.Result, error) {
	return devices.Result{}, devices.ErrUnsupported
}
