package tuya

// discover.go finds devices by their beacons: every few seconds a device
// broadcasts its id, address, product and protocol version to UDP 6666
// (3.1, in the clear) or 6667 (encrypted with a key everyone knows; 3.5
// in a 6699 frame). 3.5 devices also answer an app's request on UDP 7000.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/netip"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Octanium91/home-bot-go/internal/devices"
)

// The UDP ports of discovery.
const (
	beaconPort      = 6666 // 3.1 beacons, in the clear
	beaconPortCrypt = 6667 // 3.3 and later, encrypted
	appPort         = 7000 // where an app asks 3.5 devices to tell themselves
)

// requestEvery is how often the request to 3.5 devices is repeated, as
// tinytuya does.
const requestEvery = 6 * time.Second

// beacon is what a device broadcasts.
type beacon struct {
	IP         string `json:"ip"`
	GwID       string `json:"gwId"`
	ProductKey string `json:"productKey"`
	Version    string `json:"version"`
	From       string `json:"from"`
}

// decodeBeacon reads a beacon datagram (tinytuya's decrypt_udp).
func decodeBeacon(data []byte) (beacon, error) {
	var p []byte
	switch {
	case len(data) >= 4 && bytes.Equal(data[:4], []byte{0, 0, 0x55, 0xAA}):
		f, err := unpack(data, nil, retAlways)
		if err != nil {
			return beacon{}, err
		}
		p = f.payload
		if !(len(p) > 0 && p[0] == '{' && p[len(p)-1] == '}') {
			if p, err = decryptECB(udpKey, p); err != nil {
				return beacon{}, err
			}
		}
	case len(data) >= 4 && bytes.Equal(data[:4], []byte{0, 0, 0x66, 0x99}):
		f, err := unpack(data, udpKey, retGuess)
		if err != nil {
			return beacon{}, err
		}
		p = bytes.TrimRight(f.payload, "\x00")
	default:
		var err error
		if p, err = decryptECB(udpKey, data); err != nil {
			return beacon{}, err
		}
	}
	var b beacon
	if err := json.Unmarshal(p, &b); err != nil {
		return beacon{}, err
	}
	return b, nil
}

// found turns a beacon from src into a Found.
func (b beacon) found(src string) (devices.Found, bool) {
	if b.From == "app" || strings.TrimSpace(b.GwID) == "" {
		return devices.Found{}, false
	}
	addr := strings.TrimSpace(b.IP)
	if _, err := netip.ParseAddr(addr); err != nil {
		addr = src
	}
	f := devices.Found{
		Brand: devices.BrandTuya, ID: b.GwID, Addr: addr,
		Model: b.ProductKey, Version: b.Version, Need: devices.NeedKey,
	}
	if f.Version == "" {
		f.Version = "3.1"
	}
	if !supported(f.Version) {
		f.Need, f.Why = devices.NeedUnsupported, devices.WhyTuyaProtocol
	}
	return f, true
}

// discoveryRequest is the 6699 frame that asks 3.5 devices to tell
// themselves, from local address ip.
func discoveryRequest(ip string, iv []byte) ([]byte, error) {
	// As Python's json.dumps writes it, with spaces.
	p := []byte(`{"from": "app", "ip": ` + string(marshal(ip)) + `}`)
	return pack6699(0, cmdReqDevInfo, nil, p, udpKey, iv)
}

// Discover listens for beacons until ctx ends and asks 3.5 devices to tell
// themselves. A port another program holds without sharing it is skipped:
// the scan returns what the other port heard, never an error.
func (d *Driver) Discover(ctx context.Context, env *devices.ScanEnv) ([]devices.Found, error) {
	var (
		mu    sync.Mutex
		seen  = map[string]int{}
		found []devices.Found
		wg    sync.WaitGroup
	)
	add := func(f devices.Found) {
		mu.Lock()
		defer mu.Unlock()
		if i, ok := seen[f.ID]; ok {
			found[i] = f
			return
		}
		seen[f.ID] = len(found)
		found = append(found, f)
	}
	for _, port := range []int{beaconPort, beaconPortCrypt} {
		conn, err := listenShared(ctx, port)
		if err != nil {
			continue
		}
		stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer stop()
			defer conn.Close()
			buf := make([]byte, 4096)
			for {
				n, src, err := conn.ReadFrom(buf)
				if err != nil {
					if ctx.Err() != nil || errors.Is(err, net.ErrClosed) {
						return
					}
					continue
				}
				b, err := decodeBeacon(buf[:n])
				if err != nil {
					continue
				}
				host := ""
				if ua, ok := src.(*net.UDPAddr); ok {
					host = ua.IP.String()
				}
				if f, ok := b.found(host); ok {
					add(f)
				}
			}
		}()
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		d.request(ctx, env)
	}()
	wg.Wait()
	return found, nil
}

// request broadcasts the request of 3.5 devices on every network of the
// scan until ctx ends.
func (d *Driver) request(ctx context.Context, env *devices.ScanEnv) {
	conn, err := net.ListenUDP("udp4", nil)
	if err != nil {
		return
	}
	defer conn.Close()
	targets := requestTargets(env)
	if len(targets) == 0 {
		return
	}
	t := time.NewTicker(requestEvery)
	defer t.Stop()
	for {
		for _, tg := range targets {
			msg, err := discoveryRequest(tg.local, d.nonce(gcmNonce))
			if err == nil {
				_, _ = conn.WriteToUDP(msg, &net.UDPAddr{IP: tg.bcast, Port: appPort})
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

type requestTarget struct {
	local string
	bcast net.IP
}

// requestTargets pairs each broadcast address of the scan with the host's
// own address on that network; none without the scan's networks.
func requestTargets(env *devices.ScanEnv) []requestTarget {
	if env == nil {
		return nil
	}
	var out []requestTarget
	for _, b := range env.Broadcasts {
		if !b.Is4() {
			continue
		}
		ip := net.IP(b.AsSlice())
		var in *net.IPNet
		for _, n := range env.Nets {
			if n != nil && n.Contains(ip) {
				in = n
				break
			}
		}
		out = append(out, requestTarget{local: localIP(in), bcast: ip})
	}
	return out
}

// localIP returns the host's IPv4 address within n (any when n is nil).
func localIP(n *net.IPNet) string {
	if n != nil {
		if ip := n.IP.To4(); ip != nil && !ip.Equal(n.IP.Mask(n.Mask).To4()) {
			return ip.String()
		}
	}
	addrs, _ := net.InterfaceAddrs()
	for _, a := range addrs {
		in, ok := a.(*net.IPNet)
		if !ok || in.IP.To4() == nil || in.IP.IsLoopback() {
			continue
		}
		if n == nil || n.Contains(in.IP) {
			return in.IP.String()
		}
	}
	return ""
}

// listenShared listens on UDP port with the address (and on Linux the
// port) shared, so another program listening for beacons does not keep
// the scan from hearing them.
func listenShared(ctx context.Context, port int) (net.PacketConn, error) {
	lc := net.ListenConfig{Control: reuseControl}
	return lc.ListenPacket(ctx, "udp4", net.JoinHostPort("", strconv.Itoa(port)))
}
