package service

import (
	"context"
	"errors"
	"fmt"
	"net"
	"strconv"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/Octanium91/home-bot-go/internal/domain"
)

func discovered(host string, port int, proto domain.Protocol, info *domain.DeviceInfo) domain.DiscoveredDevice {
	return domain.DiscoveredDevice{Host: host, Port: port, Protocol: proto, Info: info}
}

func TestInvertersAddDiscovered(t *testing.T) {
	ctx := context.Background()
	repos := newRepos()
	svc := NewInverters(repos, &fakeScanner{}, nil)
	user := seedUser(t, repos, "Europe/Kyiv")

	t.Run("rated power from registers", func(t *testing.T) {
		d := discovered("192.168.1.50", 502, domain.ProtocolModbusTCP, &domain.DeviceInfo{
			Serial: " 2305123456 ", Model: "Deye SUN-6K-SG04LP1", RatedPowerW: 6000})
		inv, err := svc.AddDiscovered(ctx, user.ID, d, "")
		if err != nil {
			t.Fatalf("AddDiscovered: %v", err)
		}
		if inv.ID == 0 || inv.UserID != user.ID {
			t.Fatalf("ids wrong: %+v", inv)
		}
		if inv.RatedPowerW != 6000 || inv.RatedPowerSource != domain.RatedPowerFromRegister {
			t.Fatalf("rated power = %d/%q, want 6000/%q", inv.RatedPowerW, inv.RatedPowerSource, domain.RatedPowerFromRegister)
		}
		if inv.Model != "Deye SUN-6K-SG04LP1" || inv.Serial != "2305123456" {
			t.Fatalf("model/serial not copied: %+v", inv)
		}
		if inv.Name != "Deye SUN-6K-SG04LP1" {
			t.Fatalf("empty name must default to the model, got %q", inv.Name)
		}
		if inv.BatteryLowPct != 30 || inv.OverheatTempC != 65 || !inv.Enabled || inv.UnitID != 1 {
			t.Fatalf("defaults wrong: %+v", inv)
		}
		if inv.Host != "192.168.1.50" || inv.Port != 502 || inv.Protocol != domain.ProtocolModbusTCP {
			t.Fatalf("endpoint wrong: %+v", inv)
		}
		alerts, err := svc.Alerts(ctx, user.ID, inv.ID)
		if err != nil {
			t.Fatalf("Alerts: %v", err)
		}
		for _, e := range domain.AllEvents {
			if alerts[e] != e.OnByDefault() {
				t.Errorf("alert %s = %v, want its default %v", e, alerts[e], e.OnByDefault())
			}
		}
	})

	t.Run("without identification", func(t *testing.T) {
		d := discovered("192.168.1.51", 0, domain.ProtocolModbusTCP, nil)
		d.Error = "timeout reading registers"
		inv, err := svc.AddDiscovered(ctx, user.ID, d, "  Garage  ")
		if err != nil {
			t.Fatalf("AddDiscovered: %v", err)
		}
		if inv.RatedPowerW != 0 || inv.RatedPowerSource != "" {
			t.Fatalf("unknown rated power must stay 0 without a source: %+v", inv)
		}
		if inv.Name != "Garage" || inv.Port != 502 {
			t.Fatalf("name/port defaults wrong: %+v", inv)
		}
	})

	t.Run("default name", func(t *testing.T) {
		inv, err := svc.AddDiscovered(ctx, user.ID, discovered("192.168.1.52", 502, domain.ProtocolModbusTCP, nil), "")
		if err != nil {
			t.Fatalf("AddDiscovered: %v", err)
		}
		if inv.Name != DefaultInverterName {
			t.Fatalf("Name = %q", inv.Name)
		}
	})

	t.Run("solarman needs a logger serial", func(t *testing.T) {
		d := discovered("192.168.1.60", 8899, domain.ProtocolSolarmanV5, nil)
		if _, err := svc.AddDiscovered(ctx, user.ID, d, ""); ValidationReason(err) != ReasonLoggerSerial {
			t.Fatalf("got %v, want reason %q", err, ReasonLoggerSerial)
		}
		d.Info = &domain.DeviceInfo{LoggerSerial: 1234567890}
		inv, err := svc.AddDiscovered(ctx, user.ID, d, "")
		if err != nil {
			t.Fatalf("serial from Info must be accepted: %v", err)
		}
		if inv.LoggerSerial != 1234567890 {
			t.Fatalf("LoggerSerial = %d", inv.LoggerSerial)
		}
	})

	t.Run("duplicate endpoint", func(t *testing.T) {
		d := discovered("192.168.1.50", 502, domain.ProtocolModbusTCP, nil)
		if _, err := svc.AddDiscovered(ctx, user.ID, d, "again"); ValidationReason(err) != ReasonAlreadyExists {
			t.Fatalf("got %v, want reason %q", err, ReasonAlreadyExists)
		}
	})

	t.Run("validation", func(t *testing.T) {
		cases := []struct {
			name   string
			d      domain.DiscoveredDevice
			label  string
			reason string
		}{
			{"empty host", discovered("", 502, domain.ProtocolModbusTCP, nil), "", ReasonHost},
			{"host with port", discovered("10.0.0.1:502", 502, domain.ProtocolModbusTCP, nil), "", ReasonHost},
			{"host with spaces", discovered("my inverter", 502, domain.ProtocolModbusTCP, nil), "", ReasonHost},
			{"bad port", discovered("10.0.0.1", 70000, domain.ProtocolModbusTCP, nil), "", ReasonPort},
			{"bad protocol", discovered("10.0.0.1", 502, "zigbee", nil), "", ReasonProtocol},
			{"long name", discovered("10.0.0.1", 502, domain.ProtocolModbusTCP, nil), strings.Repeat("n", MaxNameLen+1), ReasonName},
			{"long cyrillic name", discovered("10.0.0.1", 502, domain.ProtocolModbusTCP, nil), strings.Repeat("я", MaxNameLen+1), ReasonName},
		}
		for _, tc := range cases {
			if _, err := svc.AddDiscovered(ctx, user.ID, tc.d, tc.label); ValidationReason(err) != tc.reason {
				t.Errorf("%s: got %v, want reason %q", tc.name, err, tc.reason)
			}
		}
		if _, err := svc.AddDiscovered(ctx, 0, discovered("10.0.0.1", 502, domain.ProtocolModbusTCP, nil), ""); ValidationReason(err) != ReasonUser {
			t.Errorf("no user: %v", err)
		}
	})

	t.Run("name limit counts characters, not bytes", func(t *testing.T) {
		// 64 Cyrillic letters are 128 bytes but exactly MaxNameLen characters.
		name := strings.Repeat("я", MaxNameLen)
		inv, err := svc.AddDiscovered(ctx, user.ID, discovered("192.168.1.53", 502, domain.ProtocolModbusTCP, nil), name)
		if err != nil {
			t.Fatalf("AddDiscovered with %d-character name: %v", MaxNameLen, err)
		}
		if inv.Name != name {
			t.Fatalf("Name = %q", inv.Name)
		}
	})

	t.Run("long detected model does not block the add", func(t *testing.T) {
		// The model as the Deye driver reports it for an AI-W5.1 (80
		// characters): the default name is shortened, the model kept whole.
		model := "Deye SUN-xK-SG0xLP1 / AI-W5.1 single-phase hybrid [Single-Phase Hybrid Inverter]"
		d := discovered("192.168.1.54", 8899, domain.ProtocolSolarmanV5, &domain.DeviceInfo{
			Model: model, RatedPowerW: 6000, LoggerSerial: 1234567891})
		inv, err := svc.AddDiscovered(ctx, user.ID, d, "")
		if err != nil {
			t.Fatalf("AddDiscovered: %v", err)
		}
		if inv.Name != "Deye SUN-xK-SG0xLP1 / AI-W5.1 single-phase hybrid" {
			t.Fatalf("Name = %q", inv.Name)
		}
		if inv.Model != model {
			t.Fatalf("Model = %q, want the full detected model", inv.Model)
		}
	})
}

func TestDefaultInverterName(t *testing.T) {
	cases := []struct {
		name  string
		model string
		want  string
	}{
		{"empty model", "  ", DefaultInverterName},
		{"short model kept", " Deye SUN-6K-SG04LP1 ", "Deye SUN-6K-SG04LP1"},
		{"short qualifier kept", "Deye SUN-6K-SG04LP1 [Single-Phase Hybrid Inverter]", "Deye SUN-6K-SG04LP1 [Single-Phase Hybrid Inverter]"},
		{"long qualifier dropped", "Deye SUN-xK-SG01HP3 three-phase HV hybrid [HV 3-Phase Hybrid Inverter 6-15kW]", "Deye SUN-xK-SG01HP3 three-phase HV hybrid"},
		{"space right after the limit", strings.Repeat("abcd ", 20), strings.TrimSpace(strings.Repeat("abcd ", 13))},
		{"cut inside a word", strings.Repeat("abcdefg ", 10), strings.TrimSpace(strings.Repeat("abcdefg ", 8))},
		{"one long word", strings.Repeat("я", MaxNameLen+10), strings.Repeat("я", MaxNameLen)},
	}
	for _, tc := range cases {
		got := defaultInverterName(&domain.DeviceInfo{Model: tc.model})
		if got != tc.want {
			t.Errorf("%s: got %q, want %q", tc.name, got, tc.want)
		}
		if n := utf8.RuneCountInString(got); n > MaxNameLen {
			t.Errorf("%s: %d characters, limit %d", tc.name, n, MaxNameLen)
		}
	}
	if got := defaultInverterName(nil); got != DefaultInverterName {
		t.Errorf("no info: got %q", got)
	}
}

func TestInvertersAddManualProbesFirst(t *testing.T) {
	ctx := context.Background()
	repos := newRepos()
	sc := &fakeScanner{}
	dialer := &fakeDialer{}
	svc := NewInverters(repos, sc, nil)
	svc.dial = dialer.dial
	user := seedUser(t, repos, "Europe/Kyiv")

	sc.probeFn = func(host string, port int, proto domain.Protocol, serial uint32) (*domain.DiscoveredDevice, error) {
		return &domain.DiscoveredDevice{Info: &domain.DeviceInfo{Model: "Deye AI-W5.1-6P1", RatedPowerW: 5000}}, nil
	}
	inv, err := svc.AddManual(ctx, user.ID, " inverter.local ", 0, domain.ProtocolModbusTCP, 0, "Roof")
	if err != nil {
		t.Fatalf("AddManual: %v", err)
	}
	if len(sc.probeArgs) != 1 || sc.probeArgs[0] != "inverter.local:502/modbus_tcp/0" {
		t.Fatalf("Probe args = %v", sc.probeArgs)
	}
	// The scanner left host/port empty in its answer; the service must keep
	// the user's values.
	if inv.Host != "inverter.local" || inv.Port != 502 || inv.Protocol != domain.ProtocolModbusTCP {
		t.Fatalf("endpoint not preserved: %+v", inv)
	}
	if inv.RatedPowerW != 5000 || inv.RatedPowerSource != domain.RatedPowerFromRegister || inv.Name != "Roof" {
		t.Fatalf("probe info not applied: %+v", inv)
	}
	if len(dialer.addrs) != 0 {
		t.Fatalf("an identified device needs no reachability check, dialed %v", dialer.addrs)
	}

	// Solarman: default port 8899 and serial passed through.
	sc.probeFn = func(host string, port int, proto domain.Protocol, serial uint32) (*domain.DiscoveredDevice, error) {
		return &domain.DiscoveredDevice{Host: host, Port: port, Protocol: proto, LoggerSerial: serial}, nil
	}
	inv, err = svc.AddManual(ctx, user.ID, "192.168.1.77", 0, domain.ProtocolSolarmanV5, 2712345678, "")
	if err != nil {
		t.Fatalf("AddManual solarman: %v", err)
	}
	if inv.Port != 8899 || inv.LoggerSerial != 2712345678 {
		t.Fatalf("solarman defaults wrong: %+v", inv)
	}
	if _, err := svc.AddManual(ctx, user.ID, "192.168.1.78", 0, domain.ProtocolSolarmanV5, 0, ""); ValidationReason(err) != ReasonLoggerSerial {
		t.Fatalf("solarman without serial = %v", err)
	}

	// Unreachable device, reported the way the real scanner does it (Error
	// set, nil error): the TCP check fails and nothing is stored.
	sc.probeFn = nil
	dialer.err = errors.New("connect: connection refused")
	before, _ := svc.List(ctx, user.ID)
	_, err = svc.AddManual(ctx, user.ID, "192.168.1.99", 502, domain.ProtocolModbusTCP, 0, "")
	if !IsUnreachable(err) || !errors.Is(err, domain.ErrDeviceUnreachable) {
		t.Fatalf("unreachable = %v", err)
	}
	if !strings.Contains(err.Error(), unreachableReason) {
		t.Fatalf("error must carry the scanner's reason, got %v", err)
	}
	if len(dialer.addrs) != 1 || dialer.addrs[0] != "192.168.1.99:502" {
		t.Fatalf("dialed %v, want the probed endpoint", dialer.addrs)
	}
	after, _ := svc.List(ctx, user.ID)
	if len(after) != len(before) {
		t.Fatalf("unreachable device was stored")
	}

	// Open port that answered with a Modbus exception: reachable but not
	// identified, so the device is stored without model / rated power and
	// the wizard asks for the power.
	sc.probeFn = func(host string, port int, proto domain.Protocol, serial uint32) (*domain.DiscoveredDevice, error) {
		return &domain.DiscoveredDevice{Host: host, Port: port, Protocol: proto, Error: "modbus exception 0x02 (function 0x03)"}, nil
	}
	dialer.err = nil
	inv, err = svc.AddManual(ctx, user.ID, "192.168.1.80", 502, domain.ProtocolModbusTCP, 0, "")
	if err != nil {
		t.Fatalf("reachable but unidentified device must be added: %v", err)
	}
	if inv.Name != DefaultInverterName || inv.RatedPowerW != 0 || inv.Model != "" {
		t.Fatalf("unidentified device fields wrong: %+v", inv)
	}
	if dialer.addrs[len(dialer.addrs)-1] != "192.168.1.80:502" {
		t.Fatalf("dialed %v", dialer.addrs)
	}

	// A scanner that reports the failure as an error is honoured without a
	// reachability check.
	sc.probeFn = func(string, int, domain.Protocol, uint32) (*domain.DiscoveredDevice, error) {
		return nil, fmt.Errorf("probe: %w", domain.ErrDeviceUnreachable)
	}
	dials := len(dialer.addrs)
	if _, err := svc.AddManual(ctx, user.ID, "192.168.1.81", 502, domain.ProtocolModbusTCP, 0, ""); !IsUnreachable(err) {
		t.Fatalf("scanner error = %v", err)
	}
	if len(dialer.addrs) != dials {
		t.Fatalf("scanner error must not trigger a dial: %v", dialer.addrs)
	}

	// A cancelled context during the check is reported as such, not as an
	// unreachable device.
	sc.probeFn = nil
	cctx, cancel := context.WithCancel(ctx)
	dialer.err = errors.New("dial tcp: operation was canceled")
	cancel()
	if _, err := svc.AddManual(cctx, user.ID, "192.168.1.82", 502, domain.ProtocolModbusTCP, 0, ""); !errors.Is(err, context.Canceled) || IsUnreachable(err) {
		t.Fatalf("cancelled probe = %v, want context.Canceled", err)
	}
	dialer.err = nil

	// Validation happens before the probe.
	n := len(sc.probeArgs)
	if _, err := svc.AddManual(ctx, user.ID, "bad host", 502, domain.ProtocolModbusTCP, 0, ""); ValidationReason(err) != ReasonHost {
		t.Fatalf("bad host = %v", err)
	}
	if len(sc.probeArgs) != n {
		t.Fatalf("invalid host must not be probed")
	}

	// No scanner configured.
	none := NewInverters(repos, nil, nil)
	if _, err := none.Probe(ctx, "10.0.0.1", 502, domain.ProtocolModbusTCP, 0); !errors.Is(err, domain.ErrFeatureDisabled) {
		t.Fatalf("nil scanner Probe = %v", err)
	}
	if _, err := none.Scan(ctx); !errors.Is(err, domain.ErrFeatureDisabled) {
		t.Fatalf("nil scanner Scan = %v", err)
	}
}

// TestDialTCP exercises the production reachability check against a local
// listener: an open port passes, a closed one is refused immediately.
func TestDialTCP(t *testing.T) {
	ctx := context.Background()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	addr := ln.Addr().String()
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			conn.Close()
		}
	}()
	if err := dialTCP(ctx, addr); err != nil {
		t.Fatalf("dialTCP(open %s) = %v", addr, err)
	}
	ln.Close()
	if err := dialTCP(ctx, addr); err == nil {
		t.Fatalf("dialTCP(closed %s) must fail", addr)
	}

	// Through the service: the closed port is reported as unreachable.
	host, portStr, _ := net.SplitHostPort(addr)
	port, _ := strconv.Atoi(portStr)
	repos := newRepos()
	user := seedUser(t, repos, "Europe/Kyiv")
	svc := NewInverters(repos, &fakeScanner{}, nil)
	if _, err := svc.AddManual(ctx, user.ID, host, port, domain.ProtocolModbusTCP, 0, ""); !IsUnreachable(err) {
		t.Fatalf("AddManual(closed port) = %v, want unreachable", err)
	}
	if list, _ := svc.List(ctx, user.ID); len(list) != 0 {
		t.Fatalf("unreachable device was stored: %+v", list)
	}
}

func TestInvertersScan(t *testing.T) {
	sc := &fakeScanner{scanFn: func() ([]domain.DiscoveredDevice, error) {
		return []domain.DiscoveredDevice{{Host: "10.0.0.5", Port: 502, Protocol: domain.ProtocolModbusTCP}}, nil
	}}
	svc := NewInverters(newRepos(), sc, nil)
	devs, err := svc.Scan(context.Background())
	if err != nil || len(devs) != 1 || devs[0].Host != "10.0.0.5" {
		t.Fatalf("Scan = %v, %v", devs, err)
	}
	sc.scanFn = func() ([]domain.DiscoveredDevice, error) { return nil, errors.New("no interfaces") }
	if _, err := svc.Scan(context.Background()); err == nil || !strings.Contains(err.Error(), "no interfaces") {
		t.Fatalf("Scan error not wrapped: %v", err)
	}
}

func TestInvertersOwnership(t *testing.T) {
	ctx := context.Background()
	repos := newRepos()
	svc := NewInverters(repos, &fakeScanner{}, nil)
	owner := seedUser(t, repos, "Europe/Kyiv")
	other := &domain.User{TelegramID: 2, ChatID: 2}
	_ = repos.Users.Create(ctx, other)

	inv, err := svc.AddDiscovered(ctx, owner.ID, discovered("10.0.0.1", 502, domain.ProtocolModbusTCP, nil), "")
	if err != nil {
		t.Fatalf("AddDiscovered: %v", err)
	}
	if _, err := svc.Get(ctx, other.ID, inv.ID); !errors.Is(err, domain.ErrNotFound) {
		t.Errorf("Get by other user = %v, want ErrNotFound", err)
	}
	if _, err := svc.Get(ctx, owner.ID, 404); !errors.Is(err, domain.ErrNotFound) {
		t.Errorf("Get unknown id = %v", err)
	}
	if err := svc.Rename(ctx, other.ID, inv.ID, "mine now"); !errors.Is(err, domain.ErrNotFound) {
		t.Errorf("Rename by other user = %v", err)
	}
	if _, err := svc.Alerts(ctx, other.ID, inv.ID); !errors.Is(err, domain.ErrNotFound) {
		t.Errorf("Alerts by other user = %v", err)
	}
	if _, err := svc.ToggleAlert(ctx, other.ID, inv.ID, domain.EventGridLost); !errors.Is(err, domain.ErrNotFound) {
		t.Errorf("ToggleAlert by other user = %v", err)
	}
	if err := svc.Delete(ctx, other.ID, inv.ID); !errors.Is(err, domain.ErrNotFound) {
		t.Errorf("Delete by other user = %v", err)
	}
	list, _ := svc.List(ctx, other.ID)
	if len(list) != 0 {
		t.Errorf("other user sees inverters: %+v", list)
	}
	if err := svc.Delete(ctx, owner.ID, inv.ID); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if _, err := svc.Get(ctx, owner.ID, inv.ID); !errors.Is(err, domain.ErrNotFound) {
		t.Errorf("inverter still present after delete: %v", err)
	}
}

func TestInvertersToggleAlert(t *testing.T) {
	ctx := context.Background()
	repos := newRepos()
	svc := NewInverters(repos, &fakeScanner{}, nil)
	user := seedUser(t, repos, "Europe/Kyiv")
	inv, err := svc.AddDiscovered(ctx, user.ID, discovered("10.0.0.1", 502, domain.ProtocolModbusTCP, nil), "")
	if err != nil {
		t.Fatalf("AddDiscovered: %v", err)
	}

	on, err := svc.ToggleAlert(ctx, user.ID, inv.ID, domain.EventBatteryLow)
	if err != nil || on {
		t.Fatalf("first toggle = %v, %v; want false (was enabled)", on, err)
	}
	alerts, _ := svc.Alerts(ctx, user.ID, inv.ID)
	if alerts[domain.EventBatteryLow] || !alerts[domain.EventGridLost] {
		t.Fatalf("toggle not persisted or touched other events: %v", alerts)
	}
	on, err = svc.ToggleAlert(ctx, user.ID, inv.ID, domain.EventBatteryLow)
	if err != nil || !on {
		t.Fatalf("second toggle = %v, %v; want true", on, err)
	}
	if _, err := svc.ToggleAlert(ctx, user.ID, inv.ID, "meteor_strike"); ValidationReason(err) != ReasonEvent {
		t.Fatalf("unknown event = %v", err)
	}

	// Missing rows (e.g. an event added after the inverter) default to enabled.
	repos.Inverters.(*fakeInverters).alerts[inv.ID] = map[domain.EventType]bool{domain.EventOverheat: false}
	alerts, _ = svc.Alerts(ctx, user.ID, inv.ID)
	if alerts[domain.EventOverheat] || !alerts[domain.EventPVStarted] || len(alerts) != len(domain.AllEvents) {
		t.Fatalf("Alerts must fill missing events with true: %v", alerts)
	}

	// SetAlerts stores several toggles and rejects unknown events.
	if err := svc.SetAlerts(ctx, user.ID, inv.ID, map[domain.EventType]bool{domain.EventOnline: false, "nope": true}); ValidationReason(err) != ReasonEvent {
		t.Fatalf("SetAlerts unknown event = %v", err)
	}
	if err := svc.SetAlerts(ctx, user.ID, inv.ID, map[domain.EventType]bool{domain.EventOnline: false, domain.EventOffline: false}); err != nil {
		t.Fatalf("SetAlerts: %v", err)
	}
	alerts, _ = svc.Alerts(ctx, user.ID, inv.ID)
	if alerts[domain.EventOnline] || alerts[domain.EventOffline] || alerts[domain.EventOverheat] {
		t.Fatalf("SetAlerts not applied: %v", alerts)
	}
}

func TestInvertersSetters(t *testing.T) {
	ctx := context.Background()
	repos := newRepos()
	svc := NewInverters(repos, &fakeScanner{}, nil)
	user := seedUser(t, repos, "Europe/Kyiv")
	inv, err := svc.AddDiscovered(ctx, user.ID, discovered("10.0.0.1", 502, domain.ProtocolModbusTCP,
		&domain.DeviceInfo{RatedPowerW: 6000}), "")
	if err != nil {
		t.Fatalf("AddDiscovered: %v", err)
	}

	if err := svc.SetRatedPower(ctx, user.ID, inv.ID, 8000); err != nil {
		t.Fatalf("SetRatedPower: %v", err)
	}
	got, _ := svc.Get(ctx, user.ID, inv.ID)
	if got.RatedPowerW != 8000 || got.RatedPowerSource != domain.RatedPowerFromUser {
		t.Fatalf("SetRatedPower must mark the source as user: %+v", got)
	}
	for _, w := range []int{0, -1, MaxRatedPowerW + 1} {
		if err := svc.SetRatedPower(ctx, user.ID, inv.ID, w); ValidationReason(err) != ReasonRatedPower {
			t.Errorf("SetRatedPower(%d) = %v", w, err)
		}
	}

	if err := svc.SetBatteryThreshold(ctx, user.ID, inv.ID, 25); err != nil {
		t.Fatalf("SetBatteryThreshold: %v", err)
	}
	for _, pct := range []int{0, 100, -5} {
		if err := svc.SetBatteryThreshold(ctx, user.ID, inv.ID, pct); ValidationReason(err) != ReasonBatteryThreshold {
			t.Errorf("SetBatteryThreshold(%d) = %v", pct, err)
		}
	}

	if err := svc.SetOverheatTemp(ctx, user.ID, inv.ID, 70.5); err != nil {
		t.Fatalf("SetOverheatTemp: %v", err)
	}
	for _, c := range []float64{10, 200, -1} {
		if err := svc.SetOverheatTemp(ctx, user.ID, inv.ID, c); ValidationReason(err) != ReasonOverheatTemp {
			t.Errorf("SetOverheatTemp(%v) = %v", c, err)
		}
	}

	if err := svc.SetMode(ctx, user.ID, inv.ID, domain.ModeSolar); err != nil {
		t.Fatalf("SetMode: %v", err)
	}
	if err := svc.SetMode(ctx, user.ID, inv.ID, "sometimes"); ValidationReason(err) != ReasonInverterMode {
		t.Errorf("SetMode(sometimes) = %v", err)
	}

	if err := svc.Rename(ctx, user.ID, inv.ID, "  Basement  "); err != nil {
		t.Fatalf("Rename: %v", err)
	}
	if err := svc.Rename(ctx, user.ID, inv.ID, "   "); ValidationReason(err) != ReasonName {
		t.Errorf("Rename empty = %v", err)
	}
	// The limit is MaxNameLen characters: a Cyrillic label of that length
	// (twice as many bytes) is accepted, one more letter is not.
	cyrillic := strings.Repeat("ї", MaxNameLen)
	if err := svc.Rename(ctx, user.ID, inv.ID, cyrillic); err != nil {
		t.Errorf("Rename %d cyrillic letters = %v", MaxNameLen, err)
	}
	if err := svc.Rename(ctx, user.ID, inv.ID, cyrillic+"ї"); ValidationReason(err) != ReasonName {
		t.Errorf("Rename %d cyrillic letters = %v, want reason %q", MaxNameLen+1, err, ReasonName)
	}
	if err := svc.Rename(ctx, user.ID, inv.ID, "  Basement  "); err != nil {
		t.Fatalf("Rename back: %v", err)
	}
	if err := svc.SetEnabled(ctx, user.ID, inv.ID, false); err != nil {
		t.Fatalf("SetEnabled: %v", err)
	}
	if err := svc.SetGridTrace(ctx, user.ID, inv.ID, true); err != nil {
		t.Fatalf("SetGridTrace: %v", err)
	}
	if tr, _ := svc.Get(ctx, user.ID, inv.ID); !tr.GridTrace {
		t.Fatal("the records not on")
	}

	got, _ = svc.Get(ctx, user.ID, inv.ID)
	if got.BatteryLowPct != 25 || got.OverheatTempC != 70.5 || got.Name != "Basement" || got.Enabled || got.Mode != domain.ModeSolar {
		t.Fatalf("setters not persisted: %+v", got)
	}
	enabled, _ := repos.Inverters.ListEnabled(ctx)
	if len(enabled) != 0 {
		t.Fatalf("disabled inverter still listed as enabled")
	}
}

func TestInvertersReadInfoAndRefreshRatedPower(t *testing.T) {
	ctx := context.Background()
	repos := newRepos()
	user := seedUser(t, repos, "Europe/Kyiv")

	drv := &fakeDriver{info: &domain.DeviceInfo{Model: "Deye SUN-8K", Serial: "S8", RatedPowerW: 8000},
		telemetry: &domain.Telemetry{BatterySOC: 77}}
	svc := NewInverters(repos, &fakeScanner{}, factoryFor(drv))
	inv, err := svc.AddDiscovered(ctx, user.ID, discovered("10.0.0.1", 502, domain.ProtocolModbusTCP, nil), "")
	if err != nil {
		t.Fatalf("AddDiscovered: %v", err)
	}
	if err := svc.SetRatedPower(ctx, user.ID, inv.ID, 5000); err != nil {
		t.Fatalf("SetRatedPower: %v", err)
	}

	info, err := svc.ReadInfo(ctx, inv)
	if err != nil || info.RatedPowerW != 8000 {
		t.Fatalf("ReadInfo = %+v, %v", info, err)
	}
	if !drv.closed {
		t.Fatalf("driver must be closed after ReadInfo")
	}

	drv.closed = false
	watts, err := svc.RefreshRatedPower(ctx, user.ID, inv.ID)
	if err != nil || watts != 8000 {
		t.Fatalf("RefreshRatedPower = %d, %v", watts, err)
	}
	if !drv.closed {
		t.Fatalf("driver must be closed after RefreshRatedPower")
	}
	got, _ := svc.Get(ctx, user.ID, inv.ID)
	if got.RatedPowerW != 8000 || got.RatedPowerSource != domain.RatedPowerFromRegister || got.Model != "Deye SUN-8K" || got.Serial != "S8" {
		t.Fatalf("refresh not stored: %+v", got)
	}

	// Device does not report rated power: the user's value stays.
	_ = svc.SetRatedPower(ctx, user.ID, inv.ID, 5000)
	drv.info = &domain.DeviceInfo{Model: "Deye SUN-8K"}
	watts, err = svc.RefreshRatedPower(ctx, user.ID, inv.ID)
	if err != nil || watts != 0 {
		t.Fatalf("RefreshRatedPower without value = %d, %v", watts, err)
	}
	got, _ = svc.Get(ctx, user.ID, inv.ID)
	if got.RatedPowerW != 5000 || got.RatedPowerSource != domain.RatedPowerFromUser {
		t.Fatalf("user value must be kept: %+v", got)
	}

	// Driver errors are wrapped and still close the driver.
	drv.closed = false
	drv.infoErr = domain.ErrDeviceUnreachable
	if _, err := svc.RefreshRatedPower(ctx, user.ID, inv.ID); !IsUnreachable(err) {
		t.Fatalf("unreachable = %v", err)
	}
	if !drv.closed {
		t.Fatalf("driver must be closed after an error")
	}

	// ApplyDeviceInfo stores information read by somebody else (the monitor's
	// poller) without opening a connection of its own.
	drv.closed = false
	watts, err = svc.ApplyDeviceInfo(ctx, user.ID, inv.ID, &domain.DeviceInfo{Model: " Deye SUN-10K ", Serial: "S10", RatedPowerW: 10000})
	if err != nil || watts != 10000 {
		t.Fatalf("ApplyDeviceInfo = %d, %v", watts, err)
	}
	if drv.closed {
		t.Fatalf("ApplyDeviceInfo must not touch the driver")
	}
	got, _ = svc.Get(ctx, user.ID, inv.ID)
	if got.RatedPowerW != 10000 || got.RatedPowerSource != domain.RatedPowerFromRegister || got.Model != "Deye SUN-10K" || got.Serial != "S10" {
		t.Fatalf("ApplyDeviceInfo not stored: %+v", got)
	}
	watts, err = svc.ApplyDeviceInfo(ctx, user.ID, inv.ID, &domain.DeviceInfo{Model: "other", RatedPowerW: MaxRatedPowerW + 1})
	if err != nil || watts != 0 {
		t.Fatalf("ApplyDeviceInfo with an insane value = %d, %v", watts, err)
	}
	if got, _ = svc.Get(ctx, user.ID, inv.ID); got.RatedPowerW != 10000 || got.Model != "Deye SUN-10K" {
		t.Fatalf("insane value must leave the inverter untouched: %+v", got)
	}
	if _, err := svc.ApplyDeviceInfo(ctx, user.ID, inv.ID, nil); ValidationReason(err) != ReasonUser {
		t.Fatalf("ApplyDeviceInfo(nil) = %v", err)
	}
	if _, err := svc.ApplyDeviceInfo(ctx, user.ID+1, inv.ID, &domain.DeviceInfo{RatedPowerW: 5000}); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("ApplyDeviceInfo by another user = %v", err)
	}

	tel, err := svc.ReadTelemetry(ctx, inv)
	if err != nil || tel.BatterySOC != 77 {
		t.Fatalf("ReadTelemetry = %+v, %v", tel, err)
	}

	// No driver factory configured.
	none := NewInverters(repos, nil, nil)
	if _, err := none.ReadInfo(ctx, inv); !errors.Is(err, domain.ErrFeatureDisabled) {
		t.Fatalf("nil factory = %v", err)
	}
	if _, err := svc.ReadInfo(ctx, nil); ValidationReason(err) != ReasonUser {
		t.Fatalf("nil inverter = %v", err)
	}
}

// TestInvertersMoved: a device that is an inverter of the user (the same
// logger or inverter serial) found at another address moves that inverter
// instead of adding a second one.
func TestInvertersMoved(t *testing.T) {
	ctx := context.Background()
	repos := newRepos()
	svc := NewInverters(repos, &fakeScanner{}, nil)
	user := seedUser(t, repos, "Europe/Kyiv")
	logger, err := svc.AddDiscovered(ctx, user.ID, domain.DiscoveredDevice{Host: "192.168.1.57", Port: 8899,
		Protocol: domain.ProtocolSolarmanV5, LoggerSerial: 2712345678}, "Deye")
	if err != nil {
		t.Fatal(err)
	}
	moved, err := svc.AddDiscovered(ctx, user.ID, domain.DiscoveredDevice{Host: "192.168.1.61", Port: 8899,
		Protocol: domain.ProtocolSolarmanV5, LoggerSerial: 2712345678}, "")
	if !errors.Is(err, ErrInverterMoved) || moved.ID != logger.ID || moved.Host != "192.168.1.61" || moved.Name != "Deye" {
		t.Fatalf("moved = %+v, %v", moved, err)
	}
	modbus, err := svc.AddDiscovered(ctx, user.ID, discovered("10.0.0.5", 502, domain.ProtocolModbusTCP,
		&domain.DeviceInfo{Serial: "2306123456"}), "")
	if err != nil {
		t.Fatal(err)
	}
	if again, err := svc.AddDiscovered(ctx, user.ID, discovered("10.0.0.9", 502, domain.ProtocolModbusTCP,
		&domain.DeviceInfo{Serial: "2306123456"}), ""); !errors.Is(err, ErrInverterMoved) || again.ID != modbus.ID {
		t.Errorf("moved by its serial = %+v, %v", again, err)
	}
	if list, _ := svc.List(ctx, user.ID); len(list) != 2 {
		t.Errorf("inverters = %+v", list)
	}
}
