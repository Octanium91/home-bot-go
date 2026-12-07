// Package scan finds the Wi-Fi devices on the home network with every
// driver at once. It gives the drivers what they share (the networks, their
// broadcast addresses, one mDNS browse and one sweep of TCP port 80), lets
// each listen for its brand for a while and returns what they found,
// de-duplicated and in the order the bot shows them.
package scan

import (
	"context"
	"fmt"
	"log/slog"
	"maps"
	"net"
	"net/netip"
	"runtime/debug"
	"slices"
	"sync"
	"time"

	"github.com/Octanium91/home-bot-go/internal/devices"
	"github.com/Octanium91/home-bot-go/internal/inverter/discovery"
)

// The defaults of Options.
const (
	DefaultDuration    = 8 * time.Second
	defaultMDNSWindow  = 3 * time.Second
	defaultWebPort     = 80
	defaultDialTimeout = 400 * time.Millisecond
	defaultConcurrency = 64
)

// Options tune a scan; zero values mean the defaults.
type Options struct {
	// Nets are the networks to scan. Nil means the private IPv4 networks of
	// the interfaces that are up, leaving out those of containers, VMs and
	// VPNs (docker0, br-*, veth*, ...), each at most a /24, the network of
	// the default route first; discovery.LocalSubnets() when there are none.
	Nets []*net.IPNet
	// Duration is how long the drivers listen; DefaultDuration when 0.
	Duration time.Duration
	// Log gets the drivers' errors and panics; slog.Default() when nil.
	Log *slog.Logger

	// The knobs of the tests.
	mdnsGroup   *net.UDPAddr  // where mDNS queries go; 224.0.0.251:5353
	mdnsWindow  time.Duration // how long the browse lasts
	webPort     int           // the port of the sweep; 80
	dialTimeout time.Duration // of one connect of the sweep
	concurrency int           // connects of the sweep in flight
}

// withDefaults fills the zero values of o.
func (o Options) withDefaults() Options {
	if o.Duration <= 0 {
		o.Duration = DefaultDuration
	}
	if o.Log == nil {
		o.Log = slog.Default()
	}
	if o.mdnsGroup == nil {
		o.mdnsGroup = &net.UDPAddr{IP: net.IPv4(224, 0, 0, 251), Port: 5353}
	}
	if o.mdnsWindow <= 0 {
		o.mdnsWindow = defaultMDNSWindow
	}
	if o.webPort <= 0 {
		o.webPort = defaultWebPort
	}
	if o.dialTimeout <= 0 {
		o.dialTimeout = defaultDialTimeout
	}
	if o.concurrency <= 0 {
		o.concurrency = defaultConcurrency
	}
	return o
}

// Scan finds Wi-Fi devices with every driver at once and returns them
// de-duplicated and sorted. The drivers' Discover run together with a
// context that ends after opt.Duration; a driver that fails or panics is
// logged and the others' results are kept (a panic in a goroutine the
// driver starts itself cannot be caught). When ctx ends first Scan returns
// what was found so far with ctx's error.
func Scan(ctx context.Context, drivers []devices.Driver, opt Options) ([]devices.Found, error) {
	opt = opt.withDefaults()
	nets := opt.Nets
	if nets == nil {
		nets = localNets()
	}
	if nets == nil {
		var err error
		if nets, err = discovery.LocalSubnets(); err != nil {
			return nil, fmt.Errorf("scan: %w", err)
		}
	}

	dctx, cancel := context.WithTimeout(ctx, opt.Duration)
	defer cancel()
	env, wait := newEnv(dctx, nets, opt)

	var (
		mu    sync.Mutex
		found []devices.Found
		wg    sync.WaitGroup
	)
	for _, d := range drivers {
		wg.Go(func() {
			fs := discover(dctx, d, env, opt.Log)
			mu.Lock()
			found = append(found, fs...)
			mu.Unlock()
		})
	}
	wg.Wait()
	cancel()
	wait()
	return merge(found), ctx.Err()
}

// discover runs one driver's Discover, turning a panic into a log line. The
// devices found are kept even when it also returns an error.
func discover(ctx context.Context, d devices.Driver, env *devices.ScanEnv, log *slog.Logger) (found []devices.Found) {
	brand := "?"
	defer func() {
		if r := recover(); r != nil {
			log.Error("devices scan: driver panicked", "brand", brand, "panic", r, "stack", string(debug.Stack()))
			found = nil
		}
	}()
	brand = d.Brand()
	found, err := d.Discover(ctx, env)
	if err != nil {
		if ctx.Err() != nil {
			log.Debug("devices scan: driver stopped", "brand", brand, "err", err)
		} else {
			log.Warn("devices scan: driver failed", "brand", brand, "err", err)
		}
	}
	for i := range found {
		if found[i].Brand == "" {
			found[i].Brand = brand
		}
	}
	return found
}

// newEnv builds what the drivers share and starts the mDNS browse and the
// sweep of port 80 at once; both end with ctx. wait returns when they have.
func newEnv(ctx context.Context, nets []*net.IPNet, opt Options) (env *devices.ScanEnv, wait func()) {
	prefixes := prefixesOf(nets)

	var services []devices.Service
	svcDone := make(chan struct{})
	go func() {
		defer close(svcDone)
		services = browse(ctx, opt.mdnsGroup, devices.MDNSTypes, opt.mdnsWindow, opt.Log)
	}()

	var web []netip.Addr
	webDone := make(chan struct{})
	go func() {
		defer close(webDone)
		hosts := expandHosts(prefixes, discovery.MaxHosts, opt.Log)
		web = sweepWeb(ctx, hosts, opt.webPort, opt.dialTimeout, opt.concurrency)
	}()

	env = &devices.ScanEnv{
		Nets:       nets,
		Broadcasts: broadcastsOf(prefixes),
		Services: func(c context.Context) []devices.Service {
			select {
			case <-svcDone:
				return cloneServices(services)
			case <-c.Done():
				return nil
			}
		},
		WebHosts: func(c context.Context) []netip.Addr {
			select {
			case <-webDone:
				return slices.Clone(web)
			case <-c.Done():
				return nil
			}
		},
	}
	return env, func() {
		<-svcDone
		<-webDone
	}
}

// cloneServices copies services so a driver may change its copy.
func cloneServices(in []devices.Service) []devices.Service {
	out := slices.Clone(in)
	for i := range out {
		out[i].TXT = maps.Clone(out[i].TXT)
	}
	return out
}
