// Package discovery finds inverters on the local network and implements
// domain.Scanner.
//
// A Scan runs in four phases:
//
//  1. Targets. Config.Subnets (CIDRs) or, when empty, the private IPv4
//     networks of the host's own interfaces (clamped to /24). Network and
//     broadcast addresses are skipped and the total is capped at MaxHosts.
//  2. Solarman UDP discovery, concurrently with the TCP sweep: the request
//     "WIFIKIT-214028-READ" is broadcast to UDP 48899 and every data logger
//     answers "ip,mac,serial". This is best effort and never fatal.
//  3. TCP connect sweep of every host x Config.Ports with a bounded number
//     of dials in flight. Loggers that answered UDP additionally get their
//     Solarman port probed even when it is outside the configured ports or
//     subnets.
//  4. Identification of every open port through the real protocol driver:
//     Modbus TCP for any port except the Solarman one, Solarman V5 (which
//     needs the logger serial from step 2) for port 8899. The driver reads
//     the serial, model and rated power registers.
//
// The result is a list of domain.DiscoveredDevice, identified devices
// first, then ordered by host and port. Candidates that could not be
// identified are still returned with a human-readable Error so the
// onboarding wizard can offer a retry or ask for the missing logger serial.
//
// Probe identifies a single host:port typed by the user. For Solarman
// without a serial it first asks the logger directly over unicast UDP.
//
// The scanner keeps no state between calls: every goroutine it starts exits
// when the call returns or its context is cancelled, so the Telegram layer
// can run Scan in a goroutine and cancel it freely.
package discovery

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/netip"
	"slices"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sync/errgroup"

	"github.com/Octanium91/home-bot-go/internal/domain"
	"github.com/Octanium91/home-bot-go/internal/inverter/driver"
	"github.com/Octanium91/home-bot-go/internal/inverter/protocol"
)

// Defaults applied by New when the corresponding Config field is zero.
const (
	// DefaultTimeout bounds one TCP connect attempt of the sweep.
	DefaultTimeout = 500 * time.Millisecond
	// DefaultConcurrency is the number of dials in flight.
	DefaultConcurrency = 64
	// ModbusPort is the conventional Modbus TCP port.
	ModbusPort = 502
	// SolarmanPort is the TCP port of Solarman V5 data loggers. An open
	// port with this number is identified as domain.ProtocolSolarmanV5;
	// every other open port as domain.ProtocolModbusTCP.
	SolarmanPort = 8899
	// minIdentifyTimeout is the floor of the per-request timeout used while
	// identifying a device; WiFi loggers need well over the connect timeout
	// to answer their first Modbus request.
	minIdentifyTimeout = 3 * time.Second
)

// DefaultPorts are the TCP ports probed when Config.Ports is empty.
var DefaultPorts = []int{ModbusPort, SolarmanPort}

// Human-readable reasons placed in DiscoveredDevice.Error. They are
// exported so the Telegram layer can recognise the cases it can act on.
const (
	// ReasonLoggerSerialRequired: the port speaks Solarman V5 but no logger
	// serial is known, so nothing could be read; the user must type it.
	ReasonLoggerSerialRequired = "logger serial required"
	// ReasonPortClosed: a logger answered the UDP discovery but did not
	// accept a TCP connection on its Solarman port (still booting, busy
	// with the vendor cloud, or a firewall); the user may retry later.
	ReasonPortClosed = "logger answered UDP discovery but its TCP port is closed"
)

// ErrNoTargets is returned by Scan when neither Config.Subnets nor the
// host's interfaces yield a private IPv4 network to scan (typically a
// container in bridge mode without networks set in /settings → 🛠 System → 🛠 For technicians).
var ErrNoTargets = errors.New("discovery: no subnets to scan")

// Config configures a Scanner. Zero values take the package defaults.
type Config struct {
	// Subnets are CIDRs to sweep; empty means the local interfaces' networks.
	Subnets []string
	// Ports are the TCP ports probed on every host (DefaultPorts if empty).
	Ports []int
	// Timeout bounds one TCP connect attempt (DefaultTimeout if zero).
	Timeout time.Duration
	// Concurrency bounds dials / identifications in flight (DefaultConcurrency if zero).
	Concurrency int
	// Logger receives progress and warnings (slog.Default if nil).
	Logger *slog.Logger
}

// Scanner implements domain.Scanner. It is immutable after New and safe for
// concurrent use.
type Scanner struct {
	subnets     []string
	ports       []int
	timeout     time.Duration
	concurrency int
	log         *slog.Logger

	// identifyTimeout is the per-request timeout of the protocol driver
	// during identification (larger than the connect timeout).
	identifyTimeout time.Duration
	// solarmanPort is the port identified as Solarman V5 (SolarmanPort;
	// tests override it because fake loggers listen on random ports).
	solarmanPort int
	udp          udpOptions
}

// Compile-time check that Scanner satisfies domain.Scanner.
var _ domain.Scanner = (*Scanner)(nil)

// New creates a Scanner, applying defaults for zero Config fields. Invalid
// ports are dropped with a warning; duplicates are removed.
func New(cfg Config) *Scanner {
	log := cfg.Logger
	if log == nil {
		log = slog.Default()
	}
	log = log.With("component", "discovery")

	ports := make([]int, 0, len(cfg.Ports))
	for _, p := range cfg.Ports {
		if p < 1 || p > 65535 {
			log.Warn("ignoring invalid scan port", "port", p)
			continue
		}
		if !slices.Contains(ports, p) {
			ports = append(ports, p)
		}
	}
	if len(ports) == 0 {
		ports = slices.Clone(DefaultPorts)
	}
	timeout := cfg.Timeout
	if timeout <= 0 {
		timeout = DefaultTimeout
	}
	concurrency := cfg.Concurrency
	if concurrency <= 0 {
		concurrency = DefaultConcurrency
	}
	subnets := make([]string, 0, len(cfg.Subnets))
	for _, s := range cfg.Subnets {
		if s = strings.TrimSpace(s); s != "" {
			subnets = append(subnets, s)
		}
	}
	return &Scanner{
		subnets:         subnets,
		ports:           ports,
		timeout:         timeout,
		concurrency:     concurrency,
		log:             log,
		identifyTimeout: max(4*timeout, minIdentifyTimeout),
		solarmanPort:    SolarmanPort,
		udp: udpOptions{
			port:   SolarmanDiscoveryPort,
			wait:   SolarmanDiscoveryWait,
			listen: ":0",
			global: true,
		},
	}
}

// Ports returns the TCP ports the scanner probes.
func (s *Scanner) Ports() []int { return slices.Clone(s.ports) }

// Subnets returns the configured CIDRs (empty when interfaces are used).
func (s *Scanner) Subnets() []string { return slices.Clone(s.subnets) }

// Scan implements domain.Scanner. It blocks until the sweep and the
// identification of every open port finished, or returns ctx.Err() as soon
// as ctx is cancelled. A scan of one /24 with the default settings takes a
// few seconds.
func (s *Scanner) Scan(ctx context.Context) ([]domain.DiscoveredDevice, error) {
	started := time.Now()
	prefixes, err := s.targets()
	if err != nil {
		return nil, err
	}
	if len(prefixes) == 0 {
		return nil, ErrNoTargets
	}
	hosts := expandHosts(prefixes, MaxHosts, s.log)
	subnetNames := make([]string, len(prefixes))
	for i, p := range prefixes {
		subnetNames[i] = p.String()
	}
	s.log.Info("network scan started", "subnets", subnetNames, "hosts", len(hosts), "ports", s.ports,
		"timeout", s.timeout, "concurrency", s.concurrency)

	// Phase 2 + 3: UDP discovery and the TCP sweep run side by side; the
	// UDP wait (~2 s) is then hidden behind the sweep.
	var (
		loggers map[netip.Addr]loggerInfo
		open    []endpoint
	)
	g, gctx := errgroup.WithContext(ctx)
	g.Go(func() error {
		loggers = s.discoverSolarman(gctx, broadcastsOf(prefixes), s.udp.global)
		return nil
	})
	g.Go(func() error {
		var err error
		open, err = s.sweep(gctx, endpointsOf(hosts, s.ports))
		return err
	})
	if err := g.Wait(); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	// Loggers found by UDP get their Solarman port probed even when that
	// port is not configured or the logger sits outside the target subnets
	// (it may have answered the limited broadcast from another VLAN).
	hostSet := make(map[netip.Addr]struct{}, len(hosts))
	for _, h := range hosts {
		hostSet[h] = struct{}{}
	}
	var extra []endpoint
	for ip := range loggers {
		_, swept := hostSet[ip]
		if swept && slices.Contains(s.ports, s.solarmanPort) {
			continue
		}
		extra = append(extra, endpoint{host: ip, port: s.solarmanPort})
	}
	if len(extra) > 0 {
		more, err := s.sweep(ctx, extra)
		if err != nil {
			return nil, err
		}
		open = append(open, more...)
	}
	s.log.Info("network sweep finished", "open_ports", len(open), "loggers", len(loggers), "elapsed", time.Since(started))

	// Phase 4: identify every open port through the protocol driver.
	devices := make([]domain.DiscoveredDevice, len(open))
	ig, ictx := errgroup.WithContext(ctx)
	ig.SetLimit(s.concurrency)
	for i, ep := range open {
		ig.Go(func() error {
			devices[i] = s.identify(ictx, s.candidate(ep, loggers))
			return nil
		})
	}
	_ = ig.Wait()
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	// Loggers without any open port are still worth showing: the user can
	// retry once the stick finished booting.
	hasOpen := make(map[netip.Addr]struct{}, len(open))
	for _, ep := range open {
		hasOpen[ep.host] = struct{}{}
	}
	for ip, li := range loggers {
		if _, ok := hasOpen[ip]; ok {
			continue
		}
		devices = append(devices, domain.DiscoveredDevice{
			Host:         ip.String(),
			Port:         s.solarmanPort,
			Protocol:     domain.ProtocolSolarmanV5,
			LoggerSerial: li.Serial,
			MAC:          li.MAC,
			Error:        ReasonPortClosed,
		})
	}
	sortDevices(devices)

	identified := 0
	for _, d := range devices {
		if d.Info != nil {
			identified++
		}
	}
	s.log.Info("network scan finished", "candidates", len(devices), "identified", identified, "elapsed", time.Since(started))
	return devices, nil
}

// Probe implements domain.Scanner: it identifies one host:port entered by
// hand. An empty protocol is inferred from the port (SolarmanPort means
// Solarman V5, anything else Modbus TCP) and port 0 means the protocol's
// default port. Identification failures are reported in the returned
// device's Error field; the error return is reserved for invalid arguments
// (domain.ErrValidation, domain.ErrUnsupportedProtocol) and ctx errors.
//
// For Solarman V5 without a logger serial, Probe first asks the logger for
// it over unicast UDP discovery; if that fails the device comes back with
// Error ReasonLoggerSerialRequired (when the port is open) so the wizard can
// ask the user.
func (s *Scanner) Probe(ctx context.Context, host string, port int, proto domain.Protocol, loggerSerial uint32) (*domain.DiscoveredDevice, error) {
	host = strings.TrimSpace(host)
	if host == "" {
		return nil, fmt.Errorf("%w: host is empty", domain.ErrValidation)
	}
	if proto == "" {
		proto = s.protocolForPort(port)
	}
	if !proto.Valid() {
		return nil, fmt.Errorf("%w: %q", domain.ErrUnsupportedProtocol, proto)
	}
	if port == 0 {
		port = proto.DefaultPort()
	}
	if port < 1 || port > 65535 {
		return nil, fmt.Errorf("%w: port %d out of range", domain.ErrValidation, port)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	dev := domain.DiscoveredDevice{Host: host, Port: port, Protocol: proto, LoggerSerial: loggerSerial}
	if proto == domain.ProtocolSolarmanV5 && loggerSerial == 0 {
		if ip := s.resolveIPv4(ctx, host); ip.IsValid() {
			for _, li := range s.discoverSolarman(ctx, []netip.Addr{ip}, false) {
				// A unicast request yields at most one answer; take it even
				// if the logger reports a different IP than we dialled.
				dev.LoggerSerial, dev.MAC = li.Serial, li.MAC
				break
			}
		}
		if dev.LoggerSerial == 0 {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			// Tell the user about a closed port now rather than after
			// asking for the serial.
			addr := net.JoinHostPort(host, strconv.Itoa(port))
			if conn, err := s.dial(ctx, addr); err != nil {
				dev.Error = describe(err)
			} else {
				_ = conn.Close()
				dev.Error = ReasonLoggerSerialRequired
			}
			return &dev, nil
		}
		s.log.Info("logger serial learned by unicast discovery", "host", host, "logger_serial", dev.LoggerSerial)
	}
	dev = s.identify(ctx, dev)
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return &dev, nil
}

// targets resolves the configured subnets or falls back to the interfaces.
func (s *Scanner) targets() ([]netip.Prefix, error) {
	if len(s.subnets) > 0 {
		nets, err := ParseSubnets(s.subnets)
		if err != nil {
			return nil, err
		}
		return prefixesOf(nets), nil
	}
	addrs, err := interfaceAddrs()
	if err != nil {
		return nil, err
	}
	return prefixesOf(localSubnetsFrom(addrs, s.log)), nil
}

// protocolForPort maps an open port to the protocol used to identify it.
func (s *Scanner) protocolForPort(port int) domain.Protocol {
	if port == s.solarmanPort {
		return domain.ProtocolSolarmanV5
	}
	return domain.ProtocolModbusTCP
}

// candidate builds the unidentified device for an open port, attaching the
// logger serial and MAC when the host answered UDP discovery (useful for
// Modbus TCP candidates too: it tells the user which stick it is).
func (s *Scanner) candidate(ep endpoint, loggers map[netip.Addr]loggerInfo) domain.DiscoveredDevice {
	d := domain.DiscoveredDevice{Host: ep.host.String(), Port: ep.port, Protocol: s.protocolForPort(ep.port)}
	if li, ok := loggers[ep.host]; ok {
		d.LoggerSerial = li.Serial
		d.MAC = li.MAC
	}
	return d
}

// identify reads serial, model and rated power from the device through the
// protocol driver. Failures are described in d.Error; d.Info is set on
// success with the connection parameters filled in.
func (s *Scanner) identify(ctx context.Context, d domain.DiscoveredDevice) domain.DiscoveredDevice {
	if d.Protocol == domain.ProtocolSolarmanV5 && d.LoggerSerial == 0 {
		d.Error = ReasonLoggerSerialRequired
		return d
	}
	inv := &domain.Inverter{
		Host:         d.Host,
		Port:         d.Port,
		Protocol:     d.Protocol,
		LoggerSerial: d.LoggerSerial,
		UnitID:       driver.DefaultUnitID,
	}
	drv, err := driver.OpenWithTimeout(ctx, inv, s.identifyTimeout)
	if err != nil {
		d.Error = describe(err)
		return d
	}
	defer drv.Close()

	// Info performs at most two requests (profile detection plus the
	// identification block); each is bounded by identifyTimeout inside the
	// transport, the context bound is only a safety net.
	ictx, cancel := context.WithTimeout(ctx, 3*s.identifyTimeout)
	defer cancel()
	info, err := drv.Info(ictx)
	if err != nil {
		d.Error = describe(err)
		s.log.Debug("candidate not identified", "addr", d.Address(), "protocol", d.Protocol, "err", err)
		return d
	}
	info.Protocol = d.Protocol
	info.Host = d.Host
	info.Port = d.Port
	info.LoggerSerial = d.LoggerSerial
	d.Info = info
	s.log.Info("inverter identified", "addr", d.Address(), "protocol", d.Protocol,
		"serial", info.Serial, "model", info.Model, "rated_power_w", info.RatedPowerW)
	return d
}

// resolveIPv4 turns a host typed by the user into an IPv4 address for the
// unicast UDP discovery; it returns the zero Addr when that is impossible.
func (s *Scanner) resolveIPv4(ctx context.Context, host string) netip.Addr {
	if ip, err := netip.ParseAddr(host); err == nil {
		if ip.Is4In6() {
			ip = ip.Unmap()
		}
		if ip.Is4() {
			return ip
		}
		return netip.Addr{}
	}
	rctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	ips, err := net.DefaultResolver.LookupNetIP(rctx, "ip4", host)
	if err != nil || len(ips) == 0 {
		return netip.Addr{}
	}
	return ips[0].Unmap()
}

// describe turns an identification error into a short reason for the user.
func describe(err error) string {
	if err == nil {
		return ""
	}
	var exc *protocol.ExceptionError
	switch {
	case errors.Is(err, context.Canceled):
		return "cancelled"
	case errors.As(err, &exc):
		return fmt.Sprintf("modbus exception 0x%02X (function 0x%02X)", exc.Code, exc.Function)
	case isTimeout(err):
		return "no response (timeout)"
	}
	var opErr *net.OpError
	if errors.As(err, &opErr) && opErr.Err != nil {
		return "connection failed: " + opErr.Err.Error()
	}
	return err.Error()
}

// isTimeout reports whether err is a deadline / timeout of any flavour.
func isTimeout(err error) bool {
	if errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	var ne net.Error
	return errors.As(err, &ne) && ne.Timeout()
}

// sortDevices orders identified devices first, then by host (numeric IP
// order) and port, so the wizard shows the most useful candidates on top.
func sortDevices(devs []domain.DiscoveredDevice) {
	slices.SortStableFunc(devs, func(a, b domain.DiscoveredDevice) int {
		if (a.Info != nil) != (b.Info != nil) {
			if a.Info != nil {
				return -1
			}
			return 1
		}
		if c := compareHosts(a.Host, b.Host); c != 0 {
			return c
		}
		return a.Port - b.Port
	})
}

// compareHosts orders IP addresses numerically and everything else
// lexicographically.
func compareHosts(a, b string) int {
	ia, errA := netip.ParseAddr(a)
	ib, errB := netip.ParseAddr(b)
	if errA == nil && errB == nil {
		return ia.Compare(ib)
	}
	return strings.Compare(a, b)
}
