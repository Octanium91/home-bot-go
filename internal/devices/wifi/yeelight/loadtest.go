//go:build loadtest

package yeelight

// SetLoadtestSearch makes Discover send its search to addr (a loopback
// responder) instead of the multicast group. The search message keeps its
// HOST header of the multicast group: nothing reads it but the lights.
func (d *Driver) SetLoadtestSearch(addr string) {
	d.search = addr
}
