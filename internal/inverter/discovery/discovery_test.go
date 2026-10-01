package discovery

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"strings"
	"testing"
	"time"

	"github.com/Octanium91/home-bot-go/internal/domain"
	"github.com/Octanium91/home-bot-go/internal/inverter/deye"
	"github.com/Octanium91/home-bot-go/internal/inverter/protocol"
	"github.com/Octanium91/home-bot-go/internal/inverter/protocol/modbustest"
)

// sampleSerial is the serial number deye.SampleRegisters encodes.
const sampleSerial = "2306012345"

func TestNewDefaults(t *testing.T) {
	s := New(Config{})
	if fmt.Sprint(s.ports) != fmt.Sprint(DefaultPorts) {
		t.Errorf("ports = %v, want %v", s.ports, DefaultPorts)
	}
	if s.timeout != DefaultTimeout || s.concurrency != DefaultConcurrency {
		t.Errorf("timeout %s / concurrency %d, want defaults", s.timeout, s.concurrency)
	}
	if s.log == nil {
		t.Error("logger is nil")
	}
	if s.identifyTimeout != minIdentifyTimeout {
		t.Errorf("identifyTimeout = %s, want %s", s.identifyTimeout, minIdentifyTimeout)
	}
	if s.solarmanPort != SolarmanPort {
		t.Errorf("solarmanPort = %d", s.solarmanPort)
	}
	if s.udp.port != SolarmanDiscoveryPort || s.udp.wait != SolarmanDiscoveryWait || s.udp.listen != ":0" || !s.udp.global {
		t.Errorf("udp options = %+v", s.udp)
	}

	s = New(Config{
		Subnets:     []string{" 10.0.0.0/24 ", ""},
		Ports:       []int{502, 0, 70000, 502, 8899},
		Timeout:     time.Second,
		Concurrency: 8,
	})
	if fmt.Sprint(s.Ports()) != "[502 8899]" {
		t.Errorf("ports = %v, want [502 8899]", s.Ports())
	}
	if fmt.Sprint(s.Subnets()) != "[10.0.0.0/24]" {
		t.Errorf("subnets = %v", s.Subnets())
	}
	if s.identifyTimeout != 4*time.Second {
		t.Errorf("identifyTimeout = %s, want 4s", s.identifyTimeout)
	}
	// Accessors return copies.
	s.Ports()[0] = 1
	if s.ports[0] != 502 {
		t.Error("Ports() must return a copy")
	}
}

func TestScanIdentifiesModbusTCP(t *testing.T) {
	srv := modbustest.Start(t, deye.SampleRegisters(deye.ProfileSinglePhase))
	s := newTestScanner(t, Config{
		Subnets: []string{"127.0.0.1/32"},
		Ports:   []int{srv.Port()},
		Timeout: 300 * time.Millisecond,
	})

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	devs, err := s.Scan(ctx)
	if err != nil {
		t.Fatalf("Scan: %v", err)
	}
	if len(devs) != 1 {
		t.Fatalf("devices = %+v, want exactly one", devs)
	}
	d := devs[0]
	if d.Host != "127.0.0.1" || d.Port != srv.Port() || d.Protocol != domain.ProtocolModbusTCP {
		t.Fatalf("device = %+v", d)
	}
	if d.Error != "" || d.Info == nil {
		t.Fatalf("device not identified: %+v", d)
	}
	if d.Info.Serial != sampleSerial || d.Info.RatedPowerW != 6000 {
		t.Fatalf("info = %+v", d.Info)
	}
	if d.Info.Host != d.Host || d.Info.Port != d.Port || d.Info.Protocol != d.Protocol || d.Info.LoggerSerial != 0 {
		t.Fatalf("info connection parameters not filled: %+v", d.Info)
	}
	if d.LoggerSerial != 0 || d.MAC != "" {
		t.Fatalf("unexpected logger data on a Modbus device: %+v", d)
	}
	if d.Address() != srv.Addr() {
		t.Fatalf("Address() = %s, want %s", d.Address(), srv.Addr())
	}
}

func TestScanSolarmanViaUDP(t *testing.T) {
	const serial = 4011223344
	srv := modbustest.StartSolarman(t, serial, deye.SampleRegisters(deye.ProfileThreePhase))
	r := startUDPResponder(t, fmt.Sprintf("127.0.0.1,e8fdf8a1b2c3,%d", serial))

	// The logger port is probed whether or not it is among the configured
	// ports, and the device must appear exactly once either way.
	for _, tc := range []struct {
		name  string
		ports []int
	}{
		{"solarman port not configured", []int{closedTCPPort(t)}},
		{"solarman port configured", []int{srv.Port()}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newTestScanner(t, Config{Subnets: []string{"127.0.0.1/32"}, Ports: tc.ports, Timeout: 300 * time.Millisecond})
			s.udp.port = r.Port()
			s.udp.wait = 200 * time.Millisecond
			s.solarmanPort = srv.Port()

			devs, err := s.Scan(context.Background())
			if err != nil {
				t.Fatalf("Scan: %v", err)
			}
			if len(devs) != 1 {
				t.Fatalf("devices = %+v, want exactly one", devs)
			}
			d := devs[0]
			if d.Protocol != domain.ProtocolSolarmanV5 || d.Port != srv.Port() || d.Host != "127.0.0.1" {
				t.Fatalf("device = %+v", d)
			}
			if d.LoggerSerial != serial || d.MAC != "E8:FD:F8:A1:B2:C3" {
				t.Fatalf("logger data = serial %d mac %q", d.LoggerSerial, d.MAC)
			}
			if d.Error != "" || d.Info == nil {
				t.Fatalf("not identified: %+v", d)
			}
			if d.Info.Serial != sampleSerial || d.Info.RatedPowerW != 12000 || d.Info.LoggerSerial != serial || d.Info.Protocol != domain.ProtocolSolarmanV5 {
				t.Fatalf("info = %+v", d.Info)
			}
		})
	}
}

func TestScanSolarmanWithoutSerial(t *testing.T) {
	srv := modbustest.StartSolarman(t, 4011223344, deye.SampleRegisters(deye.ProfileSinglePhase))
	s := newTestScanner(t, Config{Subnets: []string{"127.0.0.1/32"}, Ports: []int{srv.Port()}, Timeout: 300 * time.Millisecond})
	s.solarmanPort = srv.Port()

	devs, err := s.Scan(context.Background())
	if err != nil {
		t.Fatalf("Scan: %v", err)
	}
	if len(devs) != 1 {
		t.Fatalf("devices = %+v, want exactly one", devs)
	}
	d := devs[0]
	if d.Protocol != domain.ProtocolSolarmanV5 || d.Error != ReasonLoggerSerialRequired || d.Info != nil || d.LoggerSerial != 0 {
		t.Fatalf("device = %+v", d)
	}
	if srv.Requests() != 0 {
		t.Fatalf("no Modbus request may be sent without a logger serial, got %d", srv.Requests())
	}
}

func TestScanLoggerPortClosed(t *testing.T) {
	r := startUDPResponder(t, "127.0.0.1,AABBCCDDEEFF,1234567890")
	s := newTestScanner(t, Config{Subnets: []string{"127.0.0.1/32"}, Ports: []int{closedTCPPort(t)}, Timeout: 300 * time.Millisecond})
	s.udp.port = r.Port()
	s.udp.wait = 200 * time.Millisecond
	s.solarmanPort = closedTCPPort(t)

	devs, err := s.Scan(context.Background())
	if err != nil {
		t.Fatalf("Scan: %v", err)
	}
	if len(devs) != 1 {
		t.Fatalf("devices = %+v, want the UDP-only candidate", devs)
	}
	d := devs[0]
	if d.Host != "127.0.0.1" || d.Port != s.solarmanPort || d.Protocol != domain.ProtocolSolarmanV5 {
		t.Fatalf("device = %+v", d)
	}
	if d.LoggerSerial != 1234567890 || d.MAC != "AA:BB:CC:DD:EE:FF" || d.Info != nil || d.Error != ReasonPortClosed {
		t.Fatalf("device = %+v", d)
	}
}

func TestScanSilentDeviceAndOrdering(t *testing.T) {
	// Two Modbus TCP ports: one answers, one accepts the connection but
	// never replies. Both are reported, the identified one first.
	ok := modbustest.Start(t, deye.SampleRegisters(deye.ProfileSinglePhase))
	silent := modbustest.Start(t, nil)
	silent.SetStall(true)

	// Feed the ports in the order that would put the silent one first if
	// the result were sorted by port alone.
	ports := []int{ok.Port(), silent.Port()}
	if silent.Port() > ok.Port() {
		ports = []int{silent.Port(), ok.Port()}
	}
	s := newTestScanner(t, Config{Subnets: []string{"127.0.0.1/32"}, Ports: ports, Timeout: 300 * time.Millisecond})
	s.identifyTimeout = 300 * time.Millisecond

	start := time.Now()
	devs, err := s.Scan(context.Background())
	if err != nil {
		t.Fatalf("Scan: %v", err)
	}
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Fatalf("scan took %s", elapsed)
	}
	if len(devs) != 2 {
		t.Fatalf("devices = %+v, want two", devs)
	}
	if devs[0].Port != ok.Port() || devs[0].Info == nil || devs[0].Info.Serial != sampleSerial {
		t.Fatalf("first device should be the identified one: %+v", devs[0])
	}
	if devs[1].Port != silent.Port() || devs[1].Info != nil || devs[1].Error != "no response (timeout)" {
		t.Fatalf("second device should be the silent one with a timeout reason: %+v", devs[1])
	}
	if silent.Requests() == 0 {
		t.Fatal("the silent server should have received an identification request")
	}
}

func TestScanCancel(t *testing.T) {
	// TEST-NET-1: nothing answers, so every dial would run into the (long)
	// timeout; cancellation must cut the whole scan short.
	s := newTestScanner(t, Config{
		Subnets:     []string{"192.0.2.0/24"},
		Ports:       []int{502, 8899},
		Timeout:     2 * time.Second,
		Concurrency: 4,
	})
	s.udp.wait = 5 * time.Second

	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(50 * time.Millisecond)
		cancel()
	}()
	start := time.Now()
	devs, err := s.Scan(ctx)
	if elapsed := time.Since(start); elapsed > 1500*time.Millisecond {
		t.Fatalf("cancelled scan took %s", elapsed)
	}
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
	if devs != nil {
		t.Fatalf("devices = %v, want nil", devs)
	}

	// An already-cancelled context returns at once.
	start = time.Now()
	if _, err := s.Scan(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
	if elapsed := time.Since(start); elapsed > 500*time.Millisecond {
		t.Fatalf("pre-cancelled scan took %s", elapsed)
	}
}

func TestScanBadSubnet(t *testing.T) {
	s := newTestScanner(t, Config{Subnets: []string{"not-a-cidr"}})
	if _, err := s.Scan(context.Background()); !errors.Is(err, domain.ErrValidation) {
		t.Fatalf("err = %v, want domain.ErrValidation", err)
	}
}

func TestSweep(t *testing.T) {
	open1 := modbustest.Start(t, nil)
	open2 := modbustest.Start(t, nil)
	s := newTestScanner(t, Config{Timeout: 300 * time.Millisecond, Concurrency: 2})
	lo := netip.MustParseAddr("127.0.0.1")
	eps := []endpoint{
		{lo, closedTCPPort(t)},
		{lo, open1.Port()},
		{lo, closedTCPPort(t)},
		{lo, open2.Port()},
		{lo, closedTCPPort(t)},
	}
	got, err := s.sweep(context.Background(), eps)
	if err != nil {
		t.Fatalf("sweep: %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("open = %v, want 2 endpoints", got)
	}
	found := map[int]bool{}
	for _, ep := range got {
		found[ep.port] = true
	}
	if !found[open1.Port()] || !found[open2.Port()] {
		t.Fatalf("open = %v, want ports %d and %d", got, open1.Port(), open2.Port())
	}
}

func TestProbeSolarmanWithoutSerial(t *testing.T) {
	srv := modbustest.StartSolarman(t, 4011223344, deye.SampleRegisters(deye.ProfileSinglePhase))
	s := newTestScanner(t, Config{Timeout: 300 * time.Millisecond})

	dev, err := s.Probe(context.Background(), "127.0.0.1", srv.Port(), domain.ProtocolSolarmanV5, 0)
	if err != nil {
		t.Fatalf("Probe: %v", err)
	}
	if dev.Error != ReasonLoggerSerialRequired {
		t.Fatalf("Error = %q, want %q", dev.Error, ReasonLoggerSerialRequired)
	}
	if dev.Host != "127.0.0.1" || dev.Port != srv.Port() || dev.Protocol != domain.ProtocolSolarmanV5 || dev.Info != nil || dev.LoggerSerial != 0 {
		t.Fatalf("device = %+v", dev)
	}
	if srv.Requests() != 0 {
		t.Fatalf("no Modbus request may be sent without a logger serial, got %d", srv.Requests())
	}
}

func TestProbeSolarmanWithSerial(t *testing.T) {
	const serial = 4011223344
	srv := modbustest.StartSolarman(t, serial, deye.SampleRegisters(deye.ProfileThreePhase))
	srv.SetHeartbeats(2)
	s := newTestScanner(t, Config{Timeout: 300 * time.Millisecond})

	dev, err := s.Probe(context.Background(), "127.0.0.1", srv.Port(), domain.ProtocolSolarmanV5, serial)
	if err != nil {
		t.Fatalf("Probe: %v", err)
	}
	if dev.Error != "" || dev.Info == nil {
		t.Fatalf("not identified: %+v", dev)
	}
	if dev.Info.Serial != sampleSerial || dev.Info.RatedPowerW != 12000 || dev.Info.LoggerSerial != serial ||
		dev.Info.Protocol != domain.ProtocolSolarmanV5 || dev.Info.Host != "127.0.0.1" || dev.Info.Port != srv.Port() {
		t.Fatalf("info = %+v", dev.Info)
	}
	if !strings.Contains(dev.Info.Model, "SG04LP3") {
		t.Fatalf("model = %q, want the three-phase profile", dev.Info.Model)
	}
}

func TestProbeSolarmanLearnsSerialByUnicast(t *testing.T) {
	const serial = 4011223344
	srv := modbustest.StartSolarman(t, serial, deye.SampleRegisters(deye.ProfileSinglePhase))
	r := startUDPResponder(t, fmt.Sprintf("127.0.0.1,E8FDF8A1B2C3,%d", serial))
	s := newTestScanner(t, Config{Timeout: 300 * time.Millisecond})
	s.udp.port = r.Port()
	s.udp.wait = 200 * time.Millisecond

	dev, err := s.Probe(context.Background(), "127.0.0.1", srv.Port(), domain.ProtocolSolarmanV5, 0)
	if err != nil {
		t.Fatalf("Probe: %v", err)
	}
	if dev.LoggerSerial != serial || dev.MAC != "E8:FD:F8:A1:B2:C3" {
		t.Fatalf("logger data not learned: %+v", dev)
	}
	if dev.Error != "" || dev.Info == nil || dev.Info.Serial != sampleSerial || dev.Info.LoggerSerial != serial {
		t.Fatalf("not identified: %+v / %+v", dev, dev.Info)
	}
}

func TestProbeSolarmanClosedPort(t *testing.T) {
	s := newTestScanner(t, Config{Timeout: 300 * time.Millisecond})
	dev, err := s.Probe(context.Background(), "127.0.0.1", closedTCPPort(t), domain.ProtocolSolarmanV5, 0)
	if err != nil {
		t.Fatalf("Probe: %v", err)
	}
	if dev.Error == "" || dev.Error == ReasonLoggerSerialRequired || dev.Info != nil {
		t.Fatalf("device = %+v, want a connection error", dev)
	}
}

func TestProbeModbus(t *testing.T) {
	srv := modbustest.Start(t, deye.SampleRegisters(deye.ProfileSinglePhase))
	s := newTestScanner(t, Config{Timeout: 300 * time.Millisecond})

	for _, proto := range []domain.Protocol{"", domain.ProtocolModbusTCP} {
		t.Run(fmt.Sprintf("protocol %q", proto), func(t *testing.T) {
			dev, err := s.Probe(context.Background(), " 127.0.0.1 ", srv.Port(), proto, 0)
			if err != nil {
				t.Fatalf("Probe: %v", err)
			}
			if dev.Protocol != domain.ProtocolModbusTCP || dev.Host != "127.0.0.1" || dev.Port != srv.Port() {
				t.Fatalf("device = %+v", dev)
			}
			if dev.Error != "" || dev.Info == nil || dev.Info.Serial != sampleSerial || dev.Info.RatedPowerW != 6000 {
				t.Fatalf("not identified: %+v / %+v", dev, dev.Info)
			}
		})
	}
}

func TestProbeInfersSolarmanFromPort(t *testing.T) {
	srv := modbustest.StartSolarman(t, 4011223344, deye.SampleRegisters(deye.ProfileSinglePhase))
	s := newTestScanner(t, Config{Timeout: 300 * time.Millisecond})
	s.solarmanPort = srv.Port()

	dev, err := s.Probe(context.Background(), "127.0.0.1", srv.Port(), "", 0)
	if err != nil {
		t.Fatalf("Probe: %v", err)
	}
	if dev.Protocol != domain.ProtocolSolarmanV5 || dev.Error != ReasonLoggerSerialRequired {
		t.Fatalf("device = %+v", dev)
	}
}

func TestProbeDefaultPort(t *testing.T) {
	s := newTestScanner(t, Config{Timeout: 200 * time.Millisecond})
	s.identifyTimeout = 200 * time.Millisecond
	for _, tc := range []struct {
		proto domain.Protocol
		port  int
	}{
		{domain.ProtocolModbusTCP, 502},
		{domain.ProtocolSolarmanV5, 8899},
	} {
		dev, err := s.Probe(context.Background(), "127.0.0.1", 0, tc.proto, 0)
		if err != nil {
			t.Fatalf("Probe(%s): %v", tc.proto, err)
		}
		if dev.Port != tc.port || dev.Protocol != tc.proto {
			t.Fatalf("device = %+v, want port %d", dev, tc.port)
		}
	}
}

func TestProbeValidation(t *testing.T) {
	s := newTestScanner(t, Config{})
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	tests := []struct {
		name  string
		ctx   context.Context
		host  string
		port  int
		proto domain.Protocol
		want  error
	}{
		{"empty host", context.Background(), "  ", 502, domain.ProtocolModbusTCP, domain.ErrValidation},
		{"unsupported protocol", context.Background(), "127.0.0.1", 502, "mqtt", domain.ErrUnsupportedProtocol},
		{"port too large", context.Background(), "127.0.0.1", 70000, domain.ProtocolModbusTCP, domain.ErrValidation},
		{"negative port", context.Background(), "127.0.0.1", -1, domain.ProtocolModbusTCP, domain.ErrValidation},
		{"cancelled", cancelled, "127.0.0.1", 502, domain.ProtocolModbusTCP, context.Canceled},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			dev, err := s.Probe(tc.ctx, tc.host, tc.port, tc.proto, 0)
			if !errors.Is(err, tc.want) {
				t.Fatalf("err = %v, want %v", err, tc.want)
			}
			if dev != nil {
				t.Fatalf("device = %+v, want nil", dev)
			}
		})
	}
}

// fakeTimeout is a net.Error whose Timeout() is true.
type fakeTimeout struct{}

func (fakeTimeout) Error() string   { return "i/o timeout" }
func (fakeTimeout) Timeout() bool   { return true }
func (fakeTimeout) Temporary() bool { return false }

func TestDescribe(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want string
	}{
		{"nil", nil, ""},
		{"cancelled", fmt.Errorf("%w: x: %w", domain.ErrDeviceUnreachable, context.Canceled), "cancelled"},
		{"deadline", fmt.Errorf("%w: x: %w", domain.ErrDeviceUnreachable, context.DeadlineExceeded), "no response (timeout)"},
		{"net timeout", fmt.Errorf("%w: %w", domain.ErrDeviceUnreachable, &net.OpError{Op: "read", Err: fakeTimeout{}}), "no response (timeout)"},
		{"modbus exception", fmt.Errorf("deye: %w", &protocol.ExceptionError{Function: 0x03, Code: 0x02}), "modbus exception 0x02 (function 0x03)"},
		{"dial error", &net.OpError{Op: "dial", Err: errors.New("connection refused")}, "connection failed: connection refused"},
		{"other", errors.New("boom"), "boom"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := describe(tc.err); got != tc.want {
				t.Fatalf("describe() = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestSortDevices(t *testing.T) {
	info := &domain.DeviceInfo{Serial: "x"}
	devs := []domain.DiscoveredDevice{
		{Host: "10.0.0.9", Port: 8899, Error: "e"},
		{Host: "10.0.0.10", Port: 502, Info: info},
		{Host: "inverter.local", Port: 502, Error: "e"},
		{Host: "10.0.0.2", Port: 8899, Error: "e"},
		{Host: "10.0.0.2", Port: 502, Info: info},
		{Host: "10.0.0.2", Port: 502, Error: "e"},
	}
	sortDevices(devs)
	want := []string{"10.0.0.2:502", "10.0.0.10:502", "10.0.0.2:502", "10.0.0.2:8899", "10.0.0.9:8899", "inverter.local:502"}
	for i, d := range devs {
		if d.Address() != want[i] {
			t.Errorf("[%d] = %s, want %s (all: %v)", i, d.Address(), want[i], devs)
		}
	}
	if devs[0].Info == nil || devs[1].Info == nil || devs[2].Info != nil {
		t.Errorf("identified devices must come first: %+v", devs)
	}
}
