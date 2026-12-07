//go:build loadtest

package scan

import "net"

// LoadtestOptions points a search at the load test's stand-ins
// (docs/LOADTEST.md, 5.6): mDNS queries go to mdns instead of the multicast
// group, and the sweep of web hosts uses webPort. Zero values keep the
// defaults.
func LoadtestOptions(o Options, mdns *net.UDPAddr, webPort int) Options {
	o.mdnsGroup = mdns
	o.webPort = webPort
	return o
}
