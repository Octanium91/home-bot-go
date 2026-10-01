package discovery

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"strconv"
	"strings"
	"time"
)

// Solarman data-logger discovery constants. Every Solarman / IGEN-Tech
// WiFi stick answers the plain-text request on UDP port 48899 with
// "ip,mac,serial" (for example "192.168.1.50,E8FDF8A1B2C3,2345678901").
const (
	// SolarmanDiscoveryPort is the UDP port the loggers listen on.
	SolarmanDiscoveryPort = 48899
	// SolarmanDiscoveryRequest is the magic request string.
	SolarmanDiscoveryRequest = "WIFIKIT-214028-READ"
	// SolarmanDiscoveryWait is how long Scan collects UDP replies.
	SolarmanDiscoveryWait = 2 * time.Second
)

// udpOptions tunes the Solarman UDP discovery; tests point it at a local
// responder and shorten the wait.
type udpOptions struct {
	// port is the destination UDP port (SolarmanDiscoveryPort).
	port int
	// wait is how long replies are collected after sending.
	wait time.Duration
	// listen is the local address of the socket (":0" = all interfaces,
	// needed to receive replies to a broadcast).
	listen string
	// global also sends to the limited broadcast 255.255.255.255.
	global bool
}

// loggerInfo is what a Solarman data logger reports to UDP discovery.
type loggerInfo struct {
	IP     netip.Addr
	MAC    string
	Serial uint32
}

// parseSolarmanReply parses an "ip,mac,serial" discovery reply. Extra
// trailing fields (some firmwares append more) are ignored.
func parseSolarmanReply(s string) (loggerInfo, bool) {
	fields := strings.Split(strings.TrimSpace(s), ",")
	if len(fields) < 3 {
		return loggerInfo{}, false
	}
	ip, err := netip.ParseAddr(strings.TrimSpace(fields[0]))
	if err != nil || !ip.Is4() {
		return loggerInfo{}, false
	}
	serial, err := strconv.ParseUint(strings.TrimSpace(fields[2]), 10, 32)
	if err != nil || serial == 0 {
		return loggerInfo{}, false
	}
	return loggerInfo{IP: ip, MAC: formatMAC(fields[1]), Serial: uint32(serial)}, true
}

// formatMAC normalises a MAC address to upper-case "AA:BB:CC:DD:EE:FF".
// Loggers send it as 12 bare hex digits; anything that is not 12 hex
// digits after stripping separators is returned trimmed and upper-cased.
func formatMAC(s string) string {
	s = strings.ToUpper(strings.TrimSpace(s))
	hex := strings.NewReplacer(":", "", "-", "", ".", "", " ", "").Replace(s)
	if len(hex) != 12 {
		return s
	}
	for _, c := range hex {
		if !(c >= '0' && c <= '9' || c >= 'A' && c <= 'F') {
			return s
		}
	}
	var b strings.Builder
	b.Grow(17)
	for i := 0; i < 12; i += 2 {
		if i > 0 {
			b.WriteByte(':')
		}
		b.WriteString(hex[i : i+2])
	}
	return b.String()
}

// discoverSolarman broadcasts the discovery request to dests (and to
// 255.255.255.255 when global is set) and collects replies for the
// configured wait or until ctx is done. It is best effort: any failure is
// logged and results in fewer (or no) entries, never in an error. Replies
// are keyed by the IP the logger reports about itself.
func (s *Scanner) discoverSolarman(ctx context.Context, dests []netip.Addr, global bool) map[netip.Addr]loggerInfo {
	found := make(map[netip.Addr]loggerInfo)
	if s.udp.wait <= 0 || (len(dests) == 0 && !global) || ctx.Err() != nil {
		return found
	}
	// A UDP socket bound to the wildcard address receives the unicast
	// replies to a broadcast; Go sets SO_BROADCAST on every UDP socket, so
	// WriteTo a broadcast address works on Windows and Linux alike.
	var lc net.ListenConfig
	pc, err := lc.ListenPacket(ctx, "udp4", s.udp.listen)
	if err != nil {
		s.log.Warn("solarman udp discovery unavailable", "err", err)
		return found
	}
	defer pc.Close()

	// Cancellation unblocks ReadFrom by expiring the deadline.
	stop := context.AfterFunc(ctx, func() { _ = pc.SetReadDeadline(time.Now()) })
	defer stop()
	deadline := time.Now().Add(s.udp.wait)
	if d, ok := ctx.Deadline(); ok && d.Before(deadline) {
		deadline = d
	}
	_ = pc.SetDeadline(deadline)

	targets := dests
	if global {
		targets = append([]netip.Addr{netip.AddrFrom4([4]byte{255, 255, 255, 255})}, dests...)
	}
	sent := 0
	for _, a := range targets {
		dst := &net.UDPAddr{IP: a.AsSlice(), Port: s.udp.port}
		if _, err := pc.WriteTo([]byte(SolarmanDiscoveryRequest), dst); err != nil {
			// Typical: "network is unreachable" for the limited broadcast in
			// a container without a default route. Not fatal.
			s.log.Debug("solarman discovery request not sent", "to", dst.String(), "err", err)
			continue
		}
		sent++
	}
	if sent == 0 {
		s.log.Warn("solarman udp discovery: no request could be sent")
		return found
	}
	s.log.Debug("solarman discovery requests sent", "count", sent, "wait", s.udp.wait)

	buf := make([]byte, 1024)
	failures := 0
	for {
		n, from, err := pc.ReadFrom(buf)
		if err != nil {
			var ne net.Error
			if errors.Is(err, net.ErrClosed) || ctx.Err() != nil || (errors.As(err, &ne) && ne.Timeout()) {
				break
			}
			// Windows reports an ICMP "port unreachable" for an earlier send
			// as a read error (WSAECONNRESET); keep collecting, but do not
			// spin forever on a persistent failure.
			failures++
			if failures > 16 {
				s.log.Debug("solarman discovery: giving up after repeated read errors", "err", err)
				break
			}
			continue
		}
		reply := string(buf[:n])
		info, ok := parseSolarmanReply(reply)
		if !ok {
			s.log.Debug("solarman discovery: ignoring reply", "from", from.String(), "data", strings.TrimSpace(reply))
			continue
		}
		if _, dup := found[info.IP]; dup {
			continue
		}
		found[info.IP] = info
		s.log.Info("solarman logger answered discovery", "ip", info.IP.String(), "mac", info.MAC, "logger_serial", info.Serial)
	}
	return found
}
