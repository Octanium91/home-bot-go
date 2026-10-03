package deye

import (
	"errors"
	"math"
	"testing"
	"time"

	"github.com/Octanium91/home-bot-go/internal/domain"
)

func near(a, b float64) bool { return math.Abs(a-b) < 1e-6 }

// setRaw writes a raw register value for a named field of p (two registers
// low word first when the field is 32-bit).
func setRaw(t *testing.T, p *Profile, regs map[uint16]uint16, name string, raw int64) {
	t.Helper()
	f, ok := p.Field(name)
	if !ok {
		t.Fatalf("profile %s has no field %q", p.Name, name)
	}
	if f.Count == 2 {
		regs[f.Addr] = uint16(uint32(raw))
		regs[f.hiAddr()] = uint16(uint32(raw) >> 16)
		return
	}
	regs[f.Addr] = uint16(int16(raw))
}

// setValue writes a physical value for a named field of p, encoding it with
// the field's Scale and Offset the way the device would (so 2100 W lands as
// raw 210 on a profile with 10 W units).
func setValue(t *testing.T, p *Profile, regs map[uint16]uint16, name string, value float64) {
	t.Helper()
	f, ok := p.Field(name)
	if !ok {
		t.Fatalf("profile %s has no field %q", p.Name, name)
	}
	scale := f.Scale
	if scale == 0 {
		scale = 1
	}
	setRaw(t, p, regs, name, int64(math.Round(value/scale-f.Offset)))
}

// TestDecodeSampleAllProfiles checks that the one physical scenario of
// SampleRegisters decodes to the same telemetry on every shipped profile,
// whatever register units the family uses (plain watts on LV, 10 W steps and
// a 0.1 V battery on the HV three-phase family).
func TestDecodeSampleAllProfiles(t *testing.T) {
	now := time.Date(2026, 9, 30, 12, 0, 0, 0, time.UTC)
	for _, p := range Profiles {
		t.Run(p.Name, func(t *testing.T) {
			regs := SampleRegisters(p)
			tel, err := Decode(p, regs, now)
			if err != nil {
				t.Fatalf("Decode: %v", err)
			}
			if !tel.TakenAt.Equal(now) {
				t.Fatalf("TakenAt = %v", tel.TakenAt)
			}
			// Sign normalisation: Deye raw -1500 W (charging) -> domain +1500.
			if tel.BatteryPowerW != SampleBatteryChargeW {
				t.Errorf("BatteryPowerW = %d, want %d (charging positive)", tel.BatteryPowerW, SampleBatteryChargeW)
			}
			// Raw -120 = exporting -> domain negative.
			if tel.GridPowerW != -SampleGridExportW {
				t.Errorf("GridPowerW = %d, want %d (export negative)", tel.GridPowerW, -SampleGridExportW)
			}
			if tel.BatterySOC != SampleBatterySOC {
				t.Errorf("BatterySOC = %d", tel.BatterySOC)
			}
			wantBatteryV := SampleBatteryLVVoltage
			if p == ProfileThreePhaseHV {
				wantBatteryV = SampleBatteryHVVoltage
			}
			if !near(tel.BatteryVoltage, wantBatteryV) {
				t.Errorf("BatteryVoltage = %v, want %v", tel.BatteryVoltage, wantBatteryV)
			}
			if !near(tel.BatteryTempC, SampleBatteryTempC) {
				t.Errorf("BatteryTempC = %v", tel.BatteryTempC)
			}
			if !tel.GridPresent || !near(tel.GridVoltage, SampleGridVoltage) {
				t.Errorf("grid: present=%v voltage=%v", tel.GridPresent, tel.GridVoltage)
			}
			if tel.LoadPowerW != SampleLoadW || tel.PVPowerW != SamplePV1W+SamplePV2W || tel.GenPowerW != 0 || tel.InverterPowerW != SampleInverterW {
				t.Errorf("powers: load=%d pv=%d gen=%d inv=%d", tel.LoadPowerW, tel.PVPowerW, tel.GenPowerW, tel.InverterPowerW)
			}
			if !near(tel.TempC, SampleDCTempC) {
				t.Errorf("TempC = %v, want %v (max of DC / AC)", tel.TempC, SampleDCTempC)
			}
			wantRated := SampleRatedSinglePhaseW
			if p.Phases == 3 {
				wantRated = SampleRatedThreePhaseW
			}
			if tel.RatedPowerW != wantRated {
				t.Errorf("RatedPowerW = %d, want %d", tel.RatedPowerW, wantRated)
			}
			if tel.StatusCode != StatusNormal || tel.Status != "normal" {
				t.Errorf("status = %d %q", tel.StatusCode, tel.Status)
			}
			if tel.FaultCode != 0 {
				t.Errorf("FaultCode = %d", tel.FaultCode)
			}
			// Raw holds every decoded field.
			for _, f := range p.Fields {
				if _, ok := tel.Raw[f.Name]; !ok {
					t.Errorf("Raw missing %q", f.Name)
				}
			}
			if !near(tel.Raw["daily_pv_kwh"], SampleDailyPVKWh) || !near(tel.Raw["total_pv_kwh"], SampleTotalPVKWh) {
				t.Errorf("energies: daily=%v total=%v", tel.Raw["daily_pv_kwh"], tel.Raw["total_pv_kwh"])
			}
			if !near(tel.Raw[FieldBatteryPower], -SampleBatteryChargeW) {
				t.Errorf("Raw battery power should stay in device convention, got %v", tel.Raw[FieldBatteryPower])
			}
		})
	}
}

// TestDecodeThreePhaseHVPVStrings covers the SG01HP3 family: PV3/PV4 power
// (regs 674/675) counts towards PVPowerW and every string is in 10 W units,
// so that pv_started / pv_stopped see production on strings 3 and 4 too.
func TestDecodeThreePhaseHVPVStrings(t *testing.T) {
	p := ProfileThreePhaseHV
	if got := p.Map.PVPower; len(got) != 4 {
		t.Fatalf("HV profile maps %d PV strings, want 4: %v", len(got), got)
	}
	regs := SampleRegisters(p)
	// Raw register values in 10 W units, as the HV firmware reports them.
	regs[672], regs[673], regs[674], regs[675] = 0, 0, 250, 180 // morning: only PV3/PV4 produce
	tel, err := Decode(p, regs, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if tel.PVPowerW != 2500+1800 {
		t.Fatalf("PVPowerW = %d, want 4300 (PV3 2500 W + PV4 1800 W)", tel.PVPowerW)
	}
	if !near(tel.Raw[FieldPV3Power], 2500) || !near(tel.Raw[FieldPV4Power], 1800) {
		t.Fatalf("Raw pv3=%v pv4=%v", tel.Raw[FieldPV3Power], tel.Raw[FieldPV4Power])
	}
	// All four strings, plus the HV battery scales: 10 W steps, 0.1 V.
	regs[672], regs[673] = 190, 130
	setRaw(t, p, regs, FieldBatteryPower, -150)   // charging 1500 W in 10 W units
	setRaw(t, p, regs, FieldBatteryVoltage, 4096) // 409.6 V in 0.1 V units
	tel, err = Decode(p, regs, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if tel.PVPowerW != 1900+1300+2500+1800 {
		t.Fatalf("PVPowerW = %d, want 7500", tel.PVPowerW)
	}
	if tel.BatteryPowerW != 1500 || !near(tel.BatteryVoltage, 409.6) {
		t.Fatalf("battery: power=%d voltage=%v, want 1500 / 409.6", tel.BatteryPowerW, tel.BatteryVoltage)
	}
	// PV3/PV4 voltage and current (regs 680..683) are decoded as well.
	regs[680], regs[681] = 4120, 61
	tel, err = Decode(p, regs, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if !near(tel.Raw["pv3_voltage_v"], 412) || !near(tel.Raw["pv3_current_a"], 6.1) {
		t.Fatalf("pv3 voltage=%v current=%v", tel.Raw["pv3_voltage_v"], tel.Raw["pv3_current_a"])
	}
}

// TestDecodeThreePhaseLVTwoStrings pins the LV SG04LP3 behaviour: plain
// watts and two MPPTs; whatever regs 674/675 hold is not PV power there.
func TestDecodeThreePhaseLVTwoStrings(t *testing.T) {
	p := ProfileThreePhase
	regs := SampleRegisters(p)
	regs[674], regs[675] = 250, 180
	tel, err := Decode(p, regs, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if tel.PVPowerW != SamplePV1W+SamplePV2W {
		t.Fatalf("PVPowerW = %d, want %d (regs 674/675 are not PV strings on the LV family)", tel.PVPowerW, SamplePV1W+SamplePV2W)
	}
	if _, ok := tel.Raw[FieldPV3Power]; ok {
		t.Fatal("LV profile must not decode pv3_power_w")
	}
}

func TestDecodeSignConventions(t *testing.T) {
	for _, p := range Profiles {
		t.Run(p.Name, func(t *testing.T) {
			regs := SampleRegisters(p)
			setValue(t, p, regs, FieldBatteryPower, 2100) // discharging 2100 W, whatever the register units
			setValue(t, p, regs, FieldGridPower, 950)     // importing
			tel, err := Decode(p, regs, time.Now())
			if err != nil {
				t.Fatal(err)
			}
			if tel.BatteryPowerW != -2100 {
				t.Errorf("BatteryPowerW = %d, want -2100", tel.BatteryPowerW)
			}
			if tel.GridPowerW != 950 {
				t.Errorf("GridPowerW = %d, want 950", tel.GridPowerW)
			}

			// A profile whose grid sign is inverted flips the result.
			flipped := *p
			flipped.GridPositiveIsExport = true
			flipped.BatteryPositiveIsDischarge = false
			tel, err = Decode(&flipped, regs, time.Now())
			if err != nil {
				t.Fatal(err)
			}
			if tel.BatteryPowerW != 2100 || tel.GridPowerW != -950 {
				t.Errorf("flipped: battery=%d grid=%d", tel.BatteryPowerW, tel.GridPowerW)
			}
		})
	}
}

func TestDecodeGridPresent(t *testing.T) {
	p := ProfileSinglePhase
	tests := []struct {
		name      string
		connected int64
		voltage   int64 // 0.1 V units
		want      bool
	}{
		{"on-grid flag", 1, 0, true},
		{"voltage only", 0, 2250, true},
		{"both", 1, 2300, true},
		{"off-grid low voltage", 0, 0, false},
		{"off-grid residual voltage", 0, 800, false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			regs := SampleRegisters(p)
			setRaw(t, p, regs, FieldGridConnected, tc.connected)
			setRaw(t, p, regs, FieldGridVoltage, tc.voltage)
			tel, err := Decode(p, regs, time.Now())
			if err != nil {
				t.Fatal(err)
			}
			if tel.GridPresent != tc.want {
				t.Fatalf("GridPresent = %v, want %v", tel.GridPresent, tc.want)
			}
		})
	}

	// Missing status register: voltage decides.
	regs := SampleRegisters(p)
	f, _ := p.Field(FieldGridConnected)
	delete(regs, f.Addr)
	setRaw(t, p, regs, FieldGridVoltage, 2310)
	tel, err := Decode(p, regs, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if !tel.GridPresent {
		t.Fatal("GridPresent should follow voltage when the status register is missing")
	}
}

func TestDecodeTemperatureMax(t *testing.T) {
	p := ProfileThreePhase
	regs := SampleRegisters(p)
	setRaw(t, p, regs, FieldDCTemp, 1350) // 35.0
	setRaw(t, p, regs, FieldACTemp, 1620) // 62.0
	tel, err := Decode(p, regs, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if !near(tel.TempC, 62) {
		t.Fatalf("TempC = %v, want 62", tel.TempC)
	}
	// Only one sensor present.
	f, _ := p.Field(FieldACTemp)
	delete(regs, f.Addr)
	tel, err = Decode(p, regs, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if !near(tel.TempC, 35) {
		t.Fatalf("TempC = %v, want 35", tel.TempC)
	}
}

// TestDecodeRatedPowerPlausibility: the rated power is decoded with the
// documented 0.1 W scale on every family and a value outside the family
// window is reported as 0 so that the wizard asks the user. In particular a
// register holding plain watts (6000 for a 6 kW unit) must not be accepted
// as 600 W, and there is no second-guessing of the scale that could turn
// 60000 (6 kW in 0.1 W) into 60 kW.
func TestDecodeRatedPowerPlausibility(t *testing.T) {
	tests := []struct {
		name string
		p    *Profile
		raw  int64
		want int
	}{
		{"single 6 kW in 0.1 W", ProfileSinglePhase, 60000, 6000},
		{"single 3.6 kW", ProfileSinglePhase, 36000, 3600},
		{"single 16 kW", ProfileSinglePhase, 160000, 16000},
		{"single plain watts rejected", ProfileSinglePhase, 6000, 0}, // 600 W: below the family minimum
		{"single tiny value", ProfileSinglePhase, 40, 0},
		{"single zero", ProfileSinglePhase, 0, 0},
		{"single above family maximum", ProfileSinglePhase, 250000, 0}, // 25 kW single-phase does not exist
		{"three 12 kW in 0.1 W", ProfileThreePhase, 120000, 12000},
		{"three plain watts rejected", ProfileThreePhase, 12000, 0}, // 1200 W: below the family minimum
		{"three garbage", ProfileThreePhase, 5000000, 0},
		{"hv 50 kW", ProfileThreePhaseHV, 500000, 50000},
		{"hv plain watts rejected", ProfileThreePhaseHV, 20000, 0},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			regs := SampleRegisters(tc.p)
			setRaw(t, tc.p, regs, FieldRatedPower, tc.raw)
			tel, err := Decode(tc.p, regs, time.Now())
			if err != nil {
				t.Fatal(err)
			}
			if tel.RatedPowerW != tc.want {
				t.Fatalf("RatedPowerW = %d, want %d", tel.RatedPowerW, tc.want)
			}
		})
	}
}

func TestRatedPowerW(t *testing.T) {
	if got := RatedPowerW(60000, 0.1, 0, 0); got != 6000 {
		t.Fatalf("got %d", got)
	}
	if got := RatedPowerW(400, 1, 0, 0); got != 0 {
		t.Fatalf("400 W is below the default minimum, got %d", got)
	}
	if got := RatedPowerW(-5, 1, 0, 0); got != 0 {
		t.Fatalf("negative raw, got %d", got)
	}
	if got := RatedPowerW(5000, 0, 0, 0); got != 5000 {
		t.Fatalf("zero scale means 1, got %d", got)
	}
	// Family bounds narrow the default window; no alternative scale is tried.
	if got := RatedPowerW(6000, 0.1, 1000, 20000); got != 0 {
		t.Fatalf("600 W must be rejected by a 1..20 kW window, got %d", got)
	}
	if got := RatedPowerW(60000, 1, 1000, 20000); got != 0 {
		t.Fatalf("60 kW must be rejected by a 1..20 kW window, got %d", got)
	}
	if got := RatedPowerW(60000, 0.1, 1000, 20000); got != 6000 {
		t.Fatalf("got %d, want 6000", got)
	}
	if got := RatedPowerW(20000, 1, 1000, 20000); got != 20000 {
		t.Fatalf("bounds are inclusive, got %d", got)
	}
}

func TestRatedPowerBounds(t *testing.T) {
	minW, maxW := (&Profile{}).RatedPowerBounds()
	if minW != MinRatedPowerW || maxW != MaxRatedPowerW {
		t.Fatalf("defaults = %d..%d", minW, maxW)
	}
	for _, p := range Profiles {
		minW, maxW := p.RatedPowerBounds()
		if minW <= MinRatedPowerW || maxW >= MaxRatedPowerW || minW >= maxW {
			t.Errorf("%s: bounds %d..%d W should be a proper sub-range of the defaults", p.Name, minW, maxW)
		}
	}
}

func TestDecodeFaultCode(t *testing.T) {
	if FaultCode(nil) != 0 || FaultCode([]uint16{0, 0}) != 0 {
		t.Fatal("no fault")
	}
	if got := FaultCode([]uint16{0x0004}); got != 3 {
		t.Fatalf("F3 expected, got %d", got)
	}
	if got := FaultCode([]uint16{0, 0x8000}); got != 32 {
		t.Fatalf("F32 expected, got %d", got)
	}
	if got := FaultCode([]uint16{0, 0, 0, 0x0001}); got != 49 {
		t.Fatalf("F49 expected, got %d", got)
	}

	p := ProfileSinglePhase
	regs := SampleRegisters(p)
	setRaw(t, p, regs, FieldFaultWord2, 0x0010) // F21
	setRaw(t, p, regs, FieldStatus, StatusFault)
	tel, err := Decode(p, regs, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if tel.FaultCode != 21 || tel.Status != "fault" {
		t.Fatalf("fault=%d status=%q", tel.FaultCode, tel.Status)
	}
}

func TestDecodeSerial(t *testing.T) {
	regs := map[uint16]uint16{3: 0x3233, 4: 0x3036, 5: 0x3031, 6: 0x3233, 7: 0x3435}
	if got := DecodeSerial(regs, 3, 5); got != "2306012345" {
		t.Fatalf("serial = %q", got)
	}
	// NUL padded, shorter serial.
	regs = map[uint16]uint16{3: 0x4142, 4: 0x4300, 5: 0, 6: 0, 7: 0}
	if got := DecodeSerial(regs, 3, 5); got != "ABC" {
		t.Fatalf("serial = %q", got)
	}
	// Missing registers stop the string.
	regs = map[uint16]uint16{3: 0x4142}
	if got := DecodeSerial(regs, 3, 5); got != "AB" {
		t.Fatalf("serial = %q", got)
	}
	// Binary garbage is not a serial.
	regs = map[uint16]uint16{3: 0x0102, 4: 0xFFFF}
	if got := DecodeSerial(regs, 3, 5); got != "" {
		t.Fatalf("serial = %q, want empty", got)
	}
}

func TestDecodeErrors(t *testing.T) {
	if _, err := Decode(nil, map[uint16]uint16{0: 1}, time.Now()); err == nil {
		t.Fatal("nil profile must fail")
	}
	if _, err := Decode(ProfileSinglePhase, nil, time.Now()); !errors.Is(err, ErrNoData) {
		t.Fatalf("empty map err = %v", err)
	}
	// Only identification registers (rated power regs 16-17): no telemetry.
	regs := map[uint16]uint16{0: 3, 16: 60000, 17: 0}
	if _, err := Decode(ProfileSinglePhase, regs, time.Now()); !errors.Is(err, ErrNoData) {
		t.Fatalf("identification only err = %v", err)
	}
	// A partial map (one block) still decodes.
	p := ProfileSinglePhase
	regs = map[uint16]uint16{}
	setRaw(t, p, regs, FieldBatterySOC, 150) // clamped
	setRaw(t, p, regs, FieldBatteryPower, 10)
	tel, err := Decode(p, regs, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if tel.BatterySOC != 100 || tel.BatteryPowerW != -10 {
		t.Fatalf("partial decode: soc=%d power=%d", tel.BatterySOC, tel.BatteryPowerW)
	}
	if len(tel.Raw) != 2 {
		t.Fatalf("Raw = %v", tel.Raw)
	}
}

// TestDecodeEnergyCounters: every profile reports the grid frequency and the
// six lifetime energy counters of the sample scenario.
func TestDecodeEnergyCounters(t *testing.T) {
	want := map[domain.EnergyCounter]float64{
		domain.CounterGridImport: 987.6, domain.CounterGridExport: 234.5, domain.CounterLoad: 3011.1,
		domain.CounterPV: SampleTotalPVKWh, domain.CounterBatteryCharge: 1234.5, domain.CounterBatteryDischarge: 1200.0,
	}
	for _, p := range Profiles {
		tel, err := Decode(p, SampleRegisters(p), time.Now())
		if err != nil {
			t.Fatalf("%s: %v", p.Name, err)
		}
		if !near(tel.GridFrequencyHz, 50.01) {
			t.Errorf("%s: frequency = %v", p.Name, tel.GridFrequencyHz)
		}
		if len(tel.Energy) != len(want) {
			t.Errorf("%s: energy = %v", p.Name, tel.Energy)
		}
		for c, v := range want {
			if !near(tel.Energy[c], v) {
				t.Errorf("%s: %s = %v, want %v", p.Name, c, tel.Energy[c], v)
			}
		}
	}
}

// TestDecodeSinglePhaseRegisters: the total grid import is assembled from
// registers 78 (low) and 80 (high) around the frequency in 79, and the active
// energy is signed (the registers an AI-W5.1 without panels reported on
// 2 October 2026).
func TestDecodeSinglePhaseRegisters(t *testing.T) {
	p := ProfileSinglePhase
	regs := SampleRegisters(p)
	regs[78], regs[80] = 7181, 1
	regs[60] = 0xFFF8
	regs[63], regs[64] = 0xE924, 0xFFFF
	tel, err := Decode(p, regs, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if !near(tel.Energy[domain.CounterGridImport], 7271.7) || !near(tel.GridFrequencyHz, 50.01) {
		t.Errorf("import = %v, frequency = %v", tel.Energy[domain.CounterGridImport], tel.GridFrequencyHz)
	}
	if !near(tel.Raw["daily_active_energy_kwh"], -0.8) || !near(tel.Raw["total_active_energy_kwh"], -585.2) {
		t.Errorf("active energy = %v / %v", tel.Raw["daily_active_energy_kwh"], tel.Raw["total_active_energy_kwh"])
	}
}
