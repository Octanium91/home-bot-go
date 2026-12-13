package deye

import (
	"context"
	"errors"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/Octanium91/home-bot-go/internal/domain"
	"github.com/Octanium91/home-bot-go/internal/inverter/protocol"
	"github.com/Octanium91/home-bot-go/internal/inverter/protocol/modbustest"
)

func TestDriverReadInfoAutoDetect(t *testing.T) {
	tests := []struct {
		profile   *Profile
		wantPower int
		wantModel string
	}{
		{ProfileSinglePhase, 6000, "Single-Phase Hybrid"},
		{ProfileThreePhase, 12000, "LV 3-Phase Hybrid"},
		{ProfileThreePhaseHV, 12000, "HV 3-Phase Hybrid"},
	}
	for _, tc := range tests {
		t.Run(tc.profile.Name, func(t *testing.T) {
			srv := modbustest.Start(t, SampleRegisters(tc.profile))
			tr := protocol.NewModbusTCP(srv.Addr(), 2*time.Second)
			d := NewDriver(tr, 0, "") // unit 0 -> 1, no hint: detect from register 0
			defer d.Close()

			if d.Profile() != nil {
				t.Fatal("profile must not be detected before first use")
			}
			ctx := context.Background()
			info, err := d.Info(ctx)
			if err != nil {
				t.Fatalf("Info: %v", err)
			}
			if d.Profile() != tc.profile {
				t.Fatalf("detected %s, want %s", name(d.Profile()), tc.profile.Name)
			}
			if info.Serial != "2306012345" {
				t.Errorf("Serial = %q", info.Serial)
			}
			if info.RatedPowerW != tc.wantPower {
				t.Errorf("RatedPowerW = %d, want %d", info.RatedPowerW, tc.wantPower)
			}
			if !strings.Contains(info.Model, tc.wantModel) || !strings.HasPrefix(info.Model, tc.profile.Model) {
				t.Errorf("Model = %q", info.Model)
			}
			// Info reads the identification block only: detection (1) + block 0 (1).
			if got := srv.Requests(); got != 2 {
				t.Errorf("Info issued %d requests, want 2", got)
			}

			tel, err := d.Read(ctx)
			if err != nil {
				t.Fatalf("Read: %v", err)
			}
			if tel.BatterySOC != 78 || tel.BatteryPowerW != 1500 || tel.PVPowerW != 3200 || !tel.GridPresent {
				t.Errorf("telemetry = %+v", tel)
			}
			if tel.RatedPowerW != tc.wantPower {
				t.Errorf("telemetry RatedPowerW = %d", tel.RatedPowerW)
			}
			// Read issues one request per block, no re-detection.
			if got := srv.Requests(); got != int64(2+len(tc.profile.Blocks)) {
				t.Errorf("Read issued %d requests total, want %d", got, 2+len(tc.profile.Blocks))
			}

			// The light read: one request, the grid and the battery there.
			before := srv.Requests()
			fast, err := d.ReadFast(ctx)
			if err != nil {
				t.Fatalf("ReadFast: %v", err)
			}
			if got := srv.Requests() - before; got != 1 {
				t.Errorf("ReadFast issued %d requests, want 1", got)
			}
			if fast.BatterySOC != 78 || fast.GridVoltage != tel.GridVoltage || fast.LoadPowerW != tel.LoadPowerW ||
				!fast.GridPresent || fast.BatteryPowerW != tel.BatteryPowerW {
				t.Errorf("fast = %+v, full = %+v", fast, tel)
			}
			if _, known := fast.Relay(); known != (tc.profile.Phases == 1) {
				t.Errorf("relay known = %v on %d phases", known, tc.profile.Phases)
			}

			// Live register change is reflected.
			f, _ := tc.profile.Field(FieldBatterySOC)
			srv.Set(f.Addr, 31)
			tel, err = d.Read(ctx)
			if err != nil {
				t.Fatalf("Read #2: %v", err)
			}
			if tel.BatterySOC != 31 {
				t.Errorf("BatterySOC = %d, want 31", tel.BatterySOC)
			}
		})
	}
}

// TestDriverInfoImplausibleRatedPower: a register in unexpected units (a
// 6 kW unit reporting plain watts, or a 60 kW reading on a single-phase
// profile) yields RatedPowerW 0 so that service/onboarding ask the user,
// instead of a value off by a factor of ten.
func TestDriverInfoImplausibleRatedPower(t *testing.T) {
	for _, raw := range []uint32{6000, 600000} {
		regs := SampleRegisters(ProfileSinglePhase)
		f, _ := ProfileSinglePhase.Field(FieldRatedPower)
		regs[f.Addr], regs[f.Addr+1] = uint16(raw), uint16(raw>>16)
		srv := modbustest.Start(t, regs)
		d := NewDriver(protocol.NewModbusTCP(srv.Addr(), 2*time.Second), 1, "")
		info, err := d.Info(context.Background())
		_ = d.Close()
		if err != nil {
			t.Fatalf("Info: %v", err)
		}
		if info.RatedPowerW != 0 {
			t.Errorf("raw %d: RatedPowerW = %d, want 0 (ask the user)", raw, info.RatedPowerW)
		}
	}
}

func TestDriverSolarmanTransport(t *testing.T) {
	srv := modbustest.StartSolarman(t, 2799123456, SampleRegisters(ProfileSinglePhase))
	srv.SetHeartbeats(1)
	tr := protocol.NewSolarmanV5(srv.Addr(), 2799123456, 2*time.Second)
	d := NewDriver(tr, 1, "")
	defer d.Close()
	tel, err := d.Read(context.Background())
	if err != nil {
		t.Fatalf("Read: %v", err)
	}
	if tel.LoadPowerW != 1600 {
		t.Fatalf("LoadPowerW = %d", tel.LoadPowerW)
	}
}

func TestDriverHintForcesProfile(t *testing.T) {
	// Registers say single-phase (device type 3) but the hint forces the
	// three-phase map, so register 0 is never read for detection.
	regs := SampleRegisters(ProfileThreePhase)
	regs[0] = DeviceTypeSinglePhaseHyb
	srv := modbustest.Start(t, regs)
	tr := protocol.NewModbusTCP(srv.Addr(), 2*time.Second)
	d := NewDriver(tr, 1, "Deye SUN-12K-SG04LP3-EU")
	defer d.Close()
	tel, err := d.Read(context.Background())
	if err != nil {
		t.Fatalf("Read: %v", err)
	}
	if d.Profile() != ProfileThreePhase {
		t.Fatalf("profile = %s", name(d.Profile()))
	}
	if tel.BatterySOC != 78 {
		t.Fatalf("BatterySOC = %d", tel.BatterySOC)
	}
	if got := srv.Requests(); got != int64(len(ProfileThreePhase.Blocks)) {
		t.Fatalf("hint should skip detection; %d requests", got)
	}
}

func TestDriverUnknownDeviceTypeUsesDefault(t *testing.T) {
	regs := SampleRegisters(ProfileSinglePhase)
	regs[0] = 0x0042
	srv := modbustest.Start(t, regs)
	tr := protocol.NewModbusTCP(srv.Addr(), 2*time.Second)
	d := NewDriver(tr, 1, "Deye")
	defer d.Close()
	if _, err := d.Read(context.Background()); err != nil {
		t.Fatalf("Read: %v", err)
	}
	if d.Profile() != DefaultProfile {
		t.Fatalf("profile = %s, want default", name(d.Profile()))
	}
	info, err := d.Info(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(info.Model, "Unknown") {
		t.Fatalf("Model = %q", info.Model)
	}
}

func TestDriverUseProfile(t *testing.T) {
	srv := modbustest.Start(t, SampleRegisters(ProfileThreePhase))
	tr := protocol.NewModbusTCP(srv.Addr(), 2*time.Second)
	d := NewDriver(tr, 1, "")
	d.UseProfile(ProfileThreePhase)
	defer d.Close()
	info, err := d.Info(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if info.RatedPowerW != 12000 || srv.Requests() != 1 {
		t.Fatalf("info=%+v requests=%d", info, srv.Requests())
	}
}

func TestDriverUnreachable(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()

	d := NewDriver(protocol.NewModbusTCP(addr, 300*time.Millisecond), 1, "")
	defer d.Close()
	_, err = d.Read(context.Background())
	if !errors.Is(err, domain.ErrDeviceUnreachable) {
		t.Fatalf("Read err = %v, want ErrDeviceUnreachable", err)
	}
	_, err = d.Info(context.Background())
	if !errors.Is(err, domain.ErrDeviceUnreachable) {
		t.Fatalf("Info err = %v, want ErrDeviceUnreachable", err)
	}
	if d.Profile() != nil {
		t.Fatal("failed detection must not cache a profile")
	}
}

func TestDriverTimeoutIsUnreachable(t *testing.T) {
	srv := modbustest.Start(t, SampleRegisters(ProfileSinglePhase))
	srv.SetStall(true)
	d := NewDriver(protocol.NewModbusTCP(srv.Addr(), 5*time.Second), 1, "")
	defer d.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	_, err := d.Read(ctx)
	if !errors.Is(err, domain.ErrDeviceUnreachable) || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err = %v", err)
	}
}

func TestDriverExceptionIsNotUnreachable(t *testing.T) {
	// A strict server with only register 0 mapped answers the block reads
	// with "illegal data address": the device is reachable but rejects it.
	srv := modbustest.Start(t, map[uint16]uint16{0: DeviceTypeSinglePhaseHyb})
	srv.SetStrict(true)
	d := NewDriver(protocol.NewModbusTCP(srv.Addr(), 2*time.Second), 1, "")
	defer d.Close()
	_, err := d.Read(context.Background())
	var exc *protocol.ExceptionError
	if !errors.As(err, &exc) {
		t.Fatalf("err = %v, want ExceptionError", err)
	}
	if errors.Is(err, domain.ErrDeviceUnreachable) {
		t.Fatalf("exception must not be reported as unreachable: %v", err)
	}
}
