package deye

import (
	"strings"
	"testing"

	"github.com/Octanium91/home-bot-go/internal/inverter/protocol"
)

func TestShippedProfilesValidate(t *testing.T) {
	for _, p := range Profiles {
		t.Run(p.Name, func(t *testing.T) {
			if err := p.Validate(); err != nil {
				t.Fatalf("Validate: %v", err)
			}
			if p.FC != protocol.FCReadHolding {
				t.Fatalf("FC = 0x%02X, want holding", p.FC)
			}
			for i, b := range p.Blocks {
				if b.Count > MaxBlockRegisters {
					t.Fatalf("block %d has %d registers (> %d)", i, b.Count, MaxBlockRegisters)
				}
			}
			if p.Registers() == 0 {
				t.Fatal("profile reads nothing")
			}
			// Every mapped telemetry field must exist.
			for _, name := range []string{p.Map.Status, p.Map.BatterySOC, p.Map.BatteryPower, p.Map.GridVoltage, p.Map.GridPower, p.Map.LoadPower, p.Map.InverterPower, p.Map.DCTemp, p.Map.ACTemp} {
				if _, ok := p.Field(name); !ok {
					t.Fatalf("mapped field %q missing", name)
				}
			}
			if got := len(p.FieldNames()); got != len(p.Fields) {
				t.Fatalf("FieldNames returned %d names for %d fields", got, len(p.Fields))
			}
			// Rated power is read with the documented 0.1 W scale everywhere.
			f, ok := p.Field(p.Map.RatedPower)
			if !ok || f.Count != 2 || f.Scale != 0.1 {
				t.Fatalf("rated power field = %+v, want a 32-bit 0.1 W field", f)
			}
			if p.RatedPowerMinW == 0 || p.RatedPowerMaxW == 0 {
				t.Fatal("shipped profiles must set family rated power bounds")
			}
		})
	}
	if f, _ := ProfileSinglePhase.Field(FieldRatedPower); f.Addr != 16 {
		t.Errorf("single-phase rated power at reg %d, want 16 (sunsynk / deye_hybrid.yaml 0x0010-0x0011)", f.Addr)
	}
	for _, p := range []*Profile{ProfileThreePhase, ProfileThreePhaseHV} {
		if f, _ := p.Field(FieldRatedPower); f.Addr != 20 {
			t.Errorf("%s rated power at reg %d, want 20", p.Name, f.Addr)
		}
	}
	// Device type codes are claimed by exactly one profile each.
	seen := map[uint16]string{}
	for _, p := range Profiles {
		for _, c := range p.DeviceTypeCodes {
			if prev, dup := seen[c]; dup {
				t.Errorf("device type 0x%04X claimed by %s and %s", c, prev, p.Name)
			}
			seen[c] = p.Name
		}
	}
}

// TestProfileValidateNoPanic reproduces the Validate crash on a
// configuration-built profile naming a serial range without any blocks: it
// must report an error, not index Blocks[0].
func TestProfileValidateNoPanic(t *testing.T) {
	defer func() {
		if r := recover(); r != nil {
			t.Fatalf("Validate panicked: %v", r)
		}
	}()
	p := Profile{Name: "x", Map: Mapping{SerialAddr: 3, SerialCount: 5}}
	err := p.Validate()
	if err == nil {
		t.Fatal("expected a validation error")
	}
	for _, want := range []string{"profile has no blocks", "serial registers 3..7 not inside block 0"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q lacks %q", err, want)
		}
	}
}

func TestProfileValidateErrors(t *testing.T) {
	tests := []struct {
		name string
		p    Profile
	}{
		{"no blocks", Profile{Name: "x"}},
		{"block too large", Profile{Name: "x", Blocks: []Block{{0, 101}}}},
		{"field outside blocks", Profile{Name: "x", Blocks: []Block{{0, 10}}, Fields: []Field{{Name: "a", Addr: 20, Count: 1}}}},
		{"bad count", Profile{Name: "x", Blocks: []Block{{0, 10}}, Fields: []Field{{Name: "a", Addr: 1, Count: 3}}}},
		{"duplicate name", Profile{Name: "x", Blocks: []Block{{0, 10}}, Fields: []Field{{Name: "a", Addr: 1, Count: 1}, {Name: "a", Addr: 2, Count: 1}}}},
		{"unknown mapping", Profile{Name: "x", Blocks: []Block{{0, 10}}, Fields: []Field{{Name: "a", Addr: 1, Count: 1}}, Map: Mapping{Status: "nope"}}},
		{"serial outside block 0", Profile{Name: "x", Blocks: []Block{{0, 4}}, Map: Mapping{SerialAddr: 3, SerialCount: 5}}},
		{"serial without blocks", Profile{Name: "x", Map: Mapping{SerialAddr: 3, SerialCount: 5}}},
		{"identification outside block 0", Profile{Name: "x", Blocks: []Block{{0, 4}, {20, 4}}, Fields: []Field{{Name: "rp", Addr: 20, Count: 1}}, Map: Mapping{RatedPower: "rp"}}},
		{"rated power bounds inverted", Profile{Name: "x", Blocks: []Block{{0, 10}}, RatedPowerMinW: 5000, RatedPowerMaxW: 1000}},
		{"rated power bound negative", Profile{Name: "x", Blocks: []Block{{0, 10}}, RatedPowerMinW: -1}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if err := tc.p.Validate(); err == nil {
				t.Fatal("expected a validation error")
			}
		})
	}
}

func TestFieldValue(t *testing.T) {
	tests := []struct {
		name    string
		f       Field
		lo, hi  uint16
		want    float64
		wantRaw int64
	}{
		{"u16 plain", Field{Count: 1}, 1234, 0, 1234, 1234},
		{"u16 scale", Field{Count: 1, Scale: 0.1}, 2304, 0, 230.4, 2304},
		{"i16 negative", Field{Count: 1, Signed: true}, 0xFA24, 0, -1500, -1500},
		{"temperature offset", Field{Count: 1, Offset: -1000, Scale: 0.1}, 1415, 0, 41.5, 1415},
		{"u32 low word first", Field{Count: 2, Scale: 0.1}, 0xD4C0, 0x0001, 12000, 120000},
		{"i32 negative", Field{Count: 2, Signed: true}, 0xFFFF, 0xFFFF, -1, -1},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, raw := tc.f.Value(tc.lo, tc.hi)
			if raw != tc.wantRaw {
				t.Fatalf("raw = %d, want %d", raw, tc.wantRaw)
			}
			if d := got - tc.want; d > 1e-9 || d < -1e-9 {
				t.Fatalf("value = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestProfileByDeviceType(t *testing.T) {
	tests := []struct {
		code uint16
		want *Profile
	}{
		{DeviceTypeSinglePhaseHyb, ProfileSinglePhase},
		{DeviceTypeThreePhaseLVHyb, ProfileThreePhase},
		{DeviceTypeThreePhaseHVHyb, ProfileThreePhaseHV},
		{DeviceTypeThreePhaseHV15, ProfileThreePhaseHV},
		{DeviceTypeString, nil},
		{0xFFFF, nil},
	}
	for _, tc := range tests {
		if got := ProfileByDeviceType(tc.code); got != tc.want {
			t.Errorf("ProfileByDeviceType(0x%04X) = %v, want %v", tc.code, name(got), name(tc.want))
		}
	}
	if DeviceTypeName(DeviceTypeSinglePhaseHyb) == "" || DeviceTypeName(0x1234) != "Unknown" {
		t.Fatal("DeviceTypeName")
	}
}

func TestProfileByHint(t *testing.T) {
	tests := []struct {
		hint string
		want *Profile
	}{
		{"", nil},
		{"Deye", nil},
		{"Deye SUN-12K-SG04LP3-EU", ProfileThreePhase},
		{"sg04lp3", ProfileThreePhase},
		{"SUN-20K-SG01HP3-EU-AM2", ProfileThreePhaseHV},
		{"SUN-50K-SG01HP3-EU-BM4", ProfileThreePhaseHV},
		{"hp3", ProfileThreePhaseHV},
		// LV and HV three-phase units decode differently, so a bare "three
		// phase" does not pin a profile down: register 0 decides.
		{"three phase", nil},
		{"3-phase hybrid", nil},
		{"Deye SUN-6K-SG03LP1-EU", ProfileSinglePhase},
		{"AI-W5.1-6P1-EU-B", ProfileSinglePhase},
		{"single phase", ProfileSinglePhase},
		{"deye_three_phase", ProfileThreePhase},
		{"deye_three_phase_hv", ProfileThreePhaseHV},
		{"Deye_Three_Phase_HV", ProfileThreePhaseHV},
		{"deye_single_phase", ProfileSinglePhase},
	}
	for _, tc := range tests {
		if got := ProfileByHint(tc.hint); got != tc.want {
			t.Errorf("ProfileByHint(%q) = %v, want %v", tc.hint, name(got), name(tc.want))
		}
	}
}

// TestProfileByHintRoundTrip: the model string the driver stores in
// DeviceInfo.Model (Profile.Model plus the device type name) must hint back
// to the same profile, otherwise a re-opened inverter would be decoded with
// another family's scales.
func TestProfileByHintRoundTrip(t *testing.T) {
	for _, p := range Profiles {
		if got := ProfileByHint(p.Name); got != p {
			t.Errorf("ProfileByHint(%q) = %v", p.Name, name(got))
		}
		if got := ProfileByHint(p.Model); got != p {
			t.Errorf("ProfileByHint(%q) = %v", p.Model, name(got))
		}
		for _, code := range p.DeviceTypeCodes {
			model := p.Model + " [" + DeviceTypeName(code) + "]"
			if got := ProfileByHint(model); got != p {
				t.Errorf("ProfileByHint(%q) = %v, want %s", model, name(got), p.Name)
			}
		}
	}
}

func TestStatusName(t *testing.T) {
	if StatusName(StatusNormal) != "normal" || StatusName(StatusFault) != "fault" || StatusName(99) != "unknown" {
		t.Fatal("StatusName")
	}
}

func name(p *Profile) string {
	if p == nil {
		return "<nil>"
	}
	return p.Name
}

// TestProfileValidateSplitField: a two-register field may keep its high
// word elsewhere, as long as both registers are read.
func TestProfileValidateSplitField(t *testing.T) {
	profile := func(f Field) *Profile {
		return &Profile{Name: "x", Blocks: []Block{{Start: 0, Count: 10}}, Fields: []Field{f}}
	}
	if err := profile(Field{Name: "ok", Addr: 2, HiAddr: 4, Count: 2}).Validate(); err != nil {
		t.Errorf("a covered split field = %v", err)
	}
	if err := profile(Field{Name: "out", Addr: 2, HiAddr: 40, Count: 2}).Validate(); err == nil || !strings.Contains(err.Error(), "registers 2 and 40") {
		t.Errorf("a high word outside the blocks = %v", err)
	}
	if err := profile(Field{Name: "one", Addr: 2, HiAddr: 4, Count: 1}).Validate(); err == nil || !strings.Contains(err.Error(), "needs count 2") {
		t.Errorf("a high word of one register = %v", err)
	}
}
