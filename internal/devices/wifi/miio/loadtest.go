//go:build loadtest

package miio

import "net/netip"

// SetLoadtest points the driver at a stand-in for miot-spec.org and makes
// the discovery Hello go to limited instead of the real limited broadcast
// (an invalid address sends it to the scan's broadcast addresses only).
// An empty specBase keeps miot-spec.org.
func (d *Driver) SetLoadtest(specBase string, limited netip.Addr) {
	if specBase != "" {
		d.specBase = specBase
	}
	d.limited = limited
}
