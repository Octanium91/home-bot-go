//go:build loadtest

package siminv

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/Octanium91/home-bot-go/internal/domain"
	"github.com/Octanium91/home-bot-go/internal/inverter/deye"
	"github.com/Octanium91/home-bot-go/internal/inverter/discovery"
	"github.com/Octanium91/home-bot-go/internal/inverter/driver"
	"github.com/Octanium91/home-bot-go/internal/loadtest/simnet"
)

// readTimeout is the per-request timeout of the drivers of the test; the bot
// uses driver.DefaultTimeout (5 s), shortened here to keep the stall quick.
const readTimeout = 1500 * time.Millisecond

func open(t *testing.T, inv *Inverter) domain.Driver {
	t.Helper()
	rec := inv.Record()
	d, err := driver.OpenWithTimeout(context.Background(), &rec, readTimeout)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	t.Cleanup(func() { d.Close() })
	return d
}

// read opens a fresh driver (as the poller does after a failure) and reads.
func read(t *testing.T, inv *Inverter) (*domain.Telemetry, error) {
	t.Helper()
	d := open(t, inv)
	ctx, cancel := context.WithTimeout(context.Background(), 4*readTimeout)
	defer cancel()
	return d.Read(ctx)
}

func TestDeyeInverters(t *testing.T) {
	transports := []domain.Protocol{domain.ProtocolModbusTCP, domain.ProtocolSolarmanV5}
	n := 0
	for _, p := range deye.Profiles {
		for _, tr := range transports {
			for _, g := range []Group{GroupSolar, GroupBackup} {
				n++
				spec := Spec{
					Name:         fmt.Sprintf("inv-%s-%02d", g, n),
					Group:        g,
					Profile:      p.Name,
					Transport:    tr,
					Serial:       fmt.Sprintf("SIM%07d", n),
					LoggerSerial: uint32(2_700_000_000 + n),
					Addr:         "127.0.0.1:0",
					DayLength:    time.Hour,
					DayPhase:     0.5, // noon
					Seed:         uint64(n),
				}
				t.Run(spec.Name+"-"+p.Name+"-"+string(tr), func(t *testing.T) {
					t.Parallel()
					testDeye(t, spec)
				})
			}
		}
	}
}

func testDeye(t *testing.T, spec Spec) {
	inv, err := New(spec)
	if err != nil {
		t.Fatal(err)
	}
	defer inv.Close()
	rec := inv.Record()
	if rec.Serial != spec.Serial || rec.RatedPowerW == 0 || rec.Host != "127.0.0.1" || rec.Port == 0 {
		t.Fatalf("record = %+v", rec)
	}
	if (spec.Transport == domain.ProtocolSolarmanV5) != (rec.LoggerSerial != 0) {
		t.Fatalf("record logger serial = %d", rec.LoggerSerial)
	}
	if deye.ProfileByHint(rec.Model) == nil || deye.ProfileByHint(rec.Model).Name != spec.Profile {
		t.Fatalf("model %q does not pin the profile %s", rec.Model, spec.Profile)
	}

	// The wizard's probe (manual entry) identifies it as the record says.
	dev, err := discovery.New(discovery.Config{}).Probe(context.Background(), rec.Host, rec.Port, rec.Protocol, rec.LoggerSerial)
	if err != nil || dev.Info == nil {
		t.Fatalf("probe: %+v, %v", dev, err)
	}
	if dev.Info.Serial != rec.Serial || dev.Info.Model != rec.Model || dev.Info.RatedPowerW != rec.RatedPowerW {
		t.Fatalf("probe info %+v, record %+v", dev.Info, rec)
	}

	// A normal sample.
	d := open(t, inv)
	ctx := context.Background()
	if info, err := d.Info(ctx); err != nil || info.Serial != spec.Serial || info.RatedPowerW != inv.RatedPowerW() {
		t.Fatalf("info %+v, %v", info, err)
	}
	tel, err := d.Read(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if tel.BatterySOC < 0 || tel.BatterySOC > 100 || math.Abs(float64(tel.BatterySOC-inv.SOC())) > 1 {
		t.Fatalf("soc %d, model %d", tel.BatterySOC, inv.SOC())
	}
	if !tel.GridPresent || tel.GridVoltage < 220 || tel.GridFrequencyHz < 49.9 {
		t.Fatalf("grid: %+v", tel)
	}
	if tel.LoadPowerW <= 0 || tel.Status != "normal" || tel.FaultCode != 0 || tel.TempC < 25 || tel.TempC > 60 {
		t.Fatalf("sample: %+v", tel)
	}
	if spec.Group == GroupSolar && (tel.PVPowerW <= 0 || tel.PVPowerW > inv.RatedPowerW()) {
		t.Fatalf("solar at noon: pv %d", tel.PVPowerW)
	}
	if spec.Group == GroupBackup && tel.PVPowerW != 0 {
		t.Fatalf("backup: pv %d", tel.PVPowerW)
	}
	if len(tel.Energy) != 6 || tel.Energy[domain.CounterLoad] <= 0 {
		t.Fatalf("energy: %v", tel.Energy)
	}
	// Power balance: what comes in is what goes out (within rounding).
	in := tel.PVPowerW + tel.GridPowerW - tel.BatteryPowerW
	if math.Abs(float64(in-tel.LoadPowerW)) > 30 {
		t.Fatalf("balance: pv %d + grid %d - battery %d != load %d", tel.PVPowerW, tel.GridPowerW, tel.BatteryPowerW, tel.LoadPowerW)
	}
	if len(inv.Reads()) == 0 {
		t.Fatal("no reads counted")
	}

	// Grid loss shows on the next read, and its return.
	inv.SetGrid(false)
	if inv.GridChangedAt().IsZero() {
		t.Fatal("grid change time not recorded")
	}
	tel, err = d.Read(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if tel.GridPresent || tel.GridPowerW != 0 {
		t.Fatalf("grid lost but: present %v, power %d", tel.GridPresent, tel.GridPowerW)
	}
	if spec.Group == GroupBackup && tel.BatteryPowerW >= 0 {
		t.Fatalf("backup on battery: battery power %d", tel.BatteryPowerW)
	}
	inv.SetGrid(true)
	if tel, err = d.Read(ctx); err != nil || !tel.GridPresent {
		t.Fatalf("grid back: %+v, %v", tel, err)
	}
	d.Close()

	// Stalled: the read times out.
	if err := inv.SetFault(simnet.FaultStalled); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	_, err = read(t, inv)
	if err == nil || !errors.Is(err, domain.ErrDeviceUnreachable) || time.Since(start) < readTimeout {
		t.Fatalf("stalled read: %v after %v", err, time.Since(start))
	}
	t.Logf("stalled: %v", err)
	if err := inv.SetFault(simnet.FaultNone); err != nil {
		t.Fatal(err)
	}
	if _, err := read(t, inv); err != nil {
		t.Fatalf("after stall: %v", err)
	}

	// Offline: connection refused, then back on the same address.
	addr := inv.Addr()
	if err := inv.SetFault(simnet.FaultOffline); err != nil {
		t.Fatal(err)
	}
	_, err = read(t, inv)
	if err == nil || !strings.Contains(strings.ToLower(err.Error()), "refused") {
		t.Fatalf("offline read: %v", err)
	}
	t.Logf("offline: %v", err)
	if err := inv.SetFault(simnet.FaultNone); err != nil {
		t.Fatal(err)
	}
	if inv.Addr() != addr {
		t.Fatalf("address changed: %s -> %s", addr, inv.Addr())
	}
	if _, err := read(t, inv); err != nil {
		t.Fatalf("after offline: %v", err)
	}
}

// TestModel checks the model without the network: a backup battery falls
// about 1% a minute on battery and recharges on the grid; a solar day
// produces at noon, not at night, and the counters grow.
func TestModel(t *testing.T) {
	b, err := New(Spec{Name: "b", Group: GroupBackup, Profile: deye.ProfileSinglePhase.Name, Transport: domain.ProtocolModbusTCP, Serial: "B1", Seed: 7})
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	b.mu.Lock()
	b.m.grid = false
	for k := 0; k < 600; k++ {
		b.step(1)
	}
	soc := b.m.soc
	b.m.grid = true
	for k := 0; k < 300; k++ {
		b.step(1)
	}
	back := b.m.soc
	b.mu.Unlock()
	if soc < 87 || soc > 93 {
		t.Fatalf("backup after 10 min on battery: soc %.1f, want about 90", soc)
	}
	if back <= soc {
		t.Fatalf("backup does not recharge: %.1f -> %.1f", soc, back)
	}

	s, err := New(Spec{Name: "s", Group: GroupSolar, Profile: deye.ProfileThreePhaseHV.Name, Transport: domain.ProtocolModbusTCP, Serial: "S1", DayLength: 40 * time.Minute, Seed: 9})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.m.pv != 0 {
		t.Fatalf("pv at midnight %.0f", s.m.pv)
	}
	pv0 := s.m.totPV
	minSOC, maxSOC := 100.0, 0.0
	for k := 0; k < 20*60; k++ { // to noon
		s.step(1)
		minSOC, maxSOC = math.Min(minSOC, s.m.soc), math.Max(maxSOC, s.m.soc)
	}
	if s.m.pv < 0.8*float64(s.rated) || s.m.totPV <= pv0 || s.m.exp <= 0 && s.m.bat <= 0 {
		t.Fatalf("noon: pv %.0f export %.0f battery %.0f", s.m.pv, s.m.exp, s.m.bat)
	}
	if maxSOC-minSOC < 10 {
		t.Fatalf("battery hardly moves over half a day: %.0f..%.0f", minSOC, maxSOC)
	}
}

// TestForeign shows what the bot makes of the foreign devices: the probe of
// the wizard and the driver of the poller. Neither is a sane Deye.
func TestForeign(t *testing.T) {
	for _, prof := range []string{ProfileForeignSunSpec, ProfileForeignRandom} {
		t.Run(prof, func(t *testing.T) {
			t.Parallel()
			inv, err := New(Spec{Name: "inv-foreign-" + prof, Group: GroupForeign, Profile: prof, Transport: domain.ProtocolModbusTCP, Serial: "FS5000-42", Addr: "127.0.0.1:0", Seed: 42})
			if err != nil {
				t.Fatal(err)
			}
			defer inv.Close()
			rec := inv.Record()
			if rec.Serial != "" || rec.RatedPowerW != 0 || rec.Mode != domain.ModeAuto {
				t.Fatalf("record %+v", rec)
			}

			dev, err := discovery.New(discovery.Config{}).Probe(context.Background(), rec.Host, rec.Port, rec.Protocol, 0)
			if err != nil {
				t.Fatal(err)
			}
			t.Logf("probe: info %+v, error %q", dev.Info, dev.Error)
			sane := dev.Info != nil && dev.Info.Serial != "" && dev.Info.RatedPowerW > 0 &&
				!strings.Contains(dev.Info.Model, "[Unknown]")
			if sane {
				t.Fatalf("taken as a sane Deye: %+v", dev.Info)
			}
			if dev.Info != nil && dev.Info.Model != rec.Model {
				t.Fatalf("probe model %q, record %q", dev.Info.Model, rec.Model)
			}

			tel, err := read(t, inv)
			if err != nil {
				t.Logf("read: %v (unreachable: %v)", err, errors.Is(err, domain.ErrDeviceUnreachable))
			} else {
				t.Logf("read: soc %d, pv %d W, load %d W, grid %v %.1f V %d W, battery %d W, temp %.1f C, status %q fault %d",
					tel.BatterySOC, tel.PVPowerW, tel.LoadPowerW, tel.GridPresent, tel.GridVoltage, tel.GridPowerW,
					tel.BatteryPowerW, tel.TempC, tel.Status, tel.FaultCode)
			}
			switch prof {
			case ProfileForeignSunSpec:
				if dev.Info != nil || err == nil || errors.Is(err, domain.ErrDeviceUnreachable) {
					t.Fatalf("sunspec: want an identification failure and a Modbus exception, got info %+v, read err %v", dev.Info, err)
				}
			case ProfileForeignRandom:
				if dev.Info == nil || err != nil {
					t.Fatalf("random: want the default profile's nonsense, got info %+v, read err %v", dev.Info, err)
				}
			}
		})
	}
}
