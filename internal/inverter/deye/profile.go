// Package deye decodes Deye hybrid-inverter Modbus registers into
// domain.Telemetry and implements domain.Driver on top of a
// protocol.Transport.
//
// Register maps are data: a Profile lists the contiguous register Blocks to
// read, the Fields to decode from them and a Mapping that says which field
// feeds which telemetry attribute. Adding support for another model means
// adding a Profile value, not code. Three profiles ship with the package:
// ProfileSinglePhase (low-voltage single-phase hybrids: SUN-3.6/5/6/8/10/12K-
// SG0xLP1, AI-W5.1 all-in-one), ProfileThreePhase (low-voltage three-phase
// SUN-xK-SG04LP3) and ProfileThreePhaseHV (high-voltage three-phase
// SUN-xK-SG01HP3, which reports PV and battery power in 10 W units and has up
// to four PV strings).
//
// Sign conventions: Deye reports battery power positive when discharging and
// grid power positive when importing. Decode normalises everything to the
// domain conventions (BatteryPowerW > 0 charging, GridPowerW > 0 import).
package deye

import (
	"errors"
	"fmt"
	"sort"

	"github.com/Octanium91/home-bot-go/internal/domain"
)

// MaxBlockRegisters is the largest block one profile may read in a single
// request. Solarman loggers reject reads above ~100 registers even though
// Modbus allows 125.
const MaxBlockRegisters = 100

// Field describes one decoded register value.
//
// The decoded value is (raw + Offset) * Scale, where raw is the register
// content interpreted as signed or unsigned. Count 2 means a 32-bit value
// stored low word first (Addr) and high word second (Addr+1, or HiAddr),
// which is the Deye / Solarman convention.
type Field struct {
	// Name is the key used in Telemetry.Raw and in Mapping.
	Name string
	// Addr is the register address of the (low) word.
	Addr uint16
	// Count is 1 or 2 registers.
	Count int
	// HiAddr is the address of the high word of a two-register value that
	// does not follow the low one (0: Addr+1). The Deye single-phase total
	// grid import keeps its words in registers 78 and 80, around the grid
	// frequency in 79.
	HiAddr uint16
	// Signed selects two's-complement interpretation (int16 / int32).
	Signed bool
	// Scale multiplies the raw value; 0 is treated as 1.
	Scale float64
	// Offset is added to the raw value before scaling ((raw-1000)/10 is
	// Offset -1000, Scale 0.1).
	Offset float64
	// Doc is the source description of the register (documentation only).
	Doc string
}

// Value converts a raw register pair into the scaled field value. For
// Count 1 only lo is used.
func (f Field) Value(lo, hi uint16) (value float64, raw int64) {
	if f.Count == 2 {
		u := uint32(lo) | uint32(hi)<<16
		if f.Signed {
			raw = int64(int32(u))
		} else {
			raw = int64(u)
		}
	} else if f.Signed {
		raw = int64(int16(lo))
	} else {
		raw = int64(lo)
	}
	scale := f.Scale
	if scale == 0 {
		scale = 1
	}
	return (float64(raw) + f.Offset) * scale, raw
}

// hiAddr returns the address of the high word of a two-register field.
func (f Field) hiAddr() uint16 {
	if f.HiAddr != 0 {
		return f.HiAddr
	}
	return f.Addr + 1
}

// Block is a contiguous register range read with one request.
type Block struct {
	Start uint16
	Count uint16
}

// Contains reports whether the block covers registers addr..addr+n-1.
func (b Block) Contains(addr uint16, n int) bool {
	return addr >= b.Start && int(addr)+n <= int(b.Start)+int(b.Count)
}

// Mapping names the fields that feed each domain.Telemetry attribute. An
// empty name means "not available on this profile".
type Mapping struct {
	// DeviceType is the register-0 device type code.
	DeviceType string
	// SerialAddr / SerialCount locate the ASCII serial number (two
	// characters per register).
	SerialAddr  uint16
	SerialCount int
	// RatedPower is the nominal AC power in watts after scaling. Values
	// outside Profile.RatedPowerBounds decode as 0 (see RatedPowerW).
	RatedPower string

	// Status is the running-status code (see StatusName).
	Status string
	// DCTemp and ACTemp are the inverter heatsink temperatures (C).
	DCTemp string
	ACTemp string

	BatterySOC     string
	BatteryPower   string
	BatteryVoltage string
	BatteryCurrent string
	BatteryTemp    string

	GridVoltage string
	GridPower   string
	// GridConnected is a 0/1 status register (1 = on-grid).
	GridConnected string

	LoadPower string
	// PVPower lists per-string power fields; they are summed.
	PVPower  []string
	GenPower string
	// InverterPower is the total inverter output power.
	InverterPower string
	// GridFrequency is the grid frequency (Hz).
	GridFrequency string
	// Energy names the field of each lifetime energy counter (kWh).
	Energy map[domain.EnergyCounter]string
	// FaultWords lists the fault bit-field registers in order (word 1 holds
	// F1..F16, word 2 F17..F32, ...).
	FaultWords []string
}

// Profile is the register map of one inverter family.
type Profile struct {
	// Name is a short identifier ("deye_single_phase").
	Name string
	// Model is the human readable family name used in DeviceInfo.Model.
	Model string
	// Phases is 1 or 3.
	Phases int
	// DeviceTypeCodes are the register-0 values that select this profile.
	DeviceTypeCodes []uint16
	// FC is the Modbus function code used for every read.
	FC byte
	// Blocks are the address ranges read on every poll, each at most
	// MaxBlockRegisters long. Blocks[0] must contain the identification
	// registers (device type, serial, rated power) so Info can read it alone.
	Blocks []Block
	// Fast is the one block a light read takes (Driver.ReadFast): the
	// grid's voltage, whether the inverter holds the grid when the family
	// tells it there, the powers and the battery; nil when the family has
	// none.
	Fast []Block
	// Fields are the decoded values.
	Fields []Field
	// Map assigns fields to telemetry attributes.
	Map Mapping

	// RatedPowerMinW and RatedPowerMaxW bound the plausible nominal power of
	// the family in watts. A rated power decoded outside the range is
	// reported as 0 ("unknown") so that the onboarding wizard asks the user
	// instead of trusting a register in unexpected units. 0 means the
	// package defaults MinRatedPowerW / MaxRatedPowerW.
	RatedPowerMinW int
	RatedPowerMaxW int

	// BatteryPositiveIsDischarge is true when the raw battery power is
	// positive while discharging (Deye convention); Decode flips the sign.
	BatteryPositiveIsDischarge bool
	// GridPositiveIsExport is true when the raw grid power is positive while
	// exporting; Decode flips the sign so that positive means import.
	GridPositiveIsExport bool
}

// Field returns the field with the given name.
func (p *Profile) Field(name string) (Field, bool) {
	for _, f := range p.Fields {
		if f.Name == name {
			return f, true
		}
	}
	return Field{}, false
}

// Registers returns the total number of registers read per poll.
func (p *Profile) Registers() int {
	n := 0
	for _, b := range p.Blocks {
		n += int(b.Count)
	}
	return n
}

// RatedPowerBounds returns the plausible nominal power range of the family in
// watts, substituting MinRatedPowerW / MaxRatedPowerW for unset bounds.
func (p *Profile) RatedPowerBounds() (minW, maxW int) {
	minW, maxW = p.RatedPowerMinW, p.RatedPowerMaxW
	if minW <= 0 {
		minW = MinRatedPowerW
	}
	if maxW <= 0 {
		maxW = MaxRatedPowerW
	}
	return minW, maxW
}

// Matches reports whether the device type code selects this profile.
func (p *Profile) Matches(deviceType uint16) bool {
	for _, c := range p.DeviceTypeCodes {
		if c == deviceType {
			return true
		}
	}
	return false
}

// Validate checks the profile for internal consistency: block sizes, field
// placement inside blocks, unique names and mapping references. It is run by
// the package tests for every shipped profile and by NewDriver-independent
// callers that build profiles from configuration.
func (p *Profile) Validate() error {
	var errs []error
	if p.Name == "" {
		errs = append(errs, errors.New("profile name is empty"))
	}
	if len(p.Blocks) == 0 {
		errs = append(errs, errors.New("profile has no blocks"))
	}
	for i, b := range p.Blocks {
		if b.Count == 0 || b.Count > MaxBlockRegisters {
			errs = append(errs, fmt.Errorf("block %d: count %d out of range 1..%d", i, b.Count, MaxBlockRegisters))
		}
		if int(b.Start)+int(b.Count) > 0x10000 {
			errs = append(errs, fmt.Errorf("block %d: exceeds the address space", i))
		}
	}
	names := make(map[string]struct{}, len(p.Fields))
	for _, f := range p.Fields {
		if f.Name == "" {
			errs = append(errs, fmt.Errorf("field at %d has no name", f.Addr))
			continue
		}
		if _, dup := names[f.Name]; dup {
			errs = append(errs, fmt.Errorf("field %q defined twice", f.Name))
		}
		names[f.Name] = struct{}{}
		if f.Count != 1 && f.Count != 2 {
			errs = append(errs, fmt.Errorf("field %q: count %d must be 1 or 2", f.Name, f.Count))
		}
		switch {
		case f.HiAddr != 0 && f.Count != 2:
			errs = append(errs, fmt.Errorf("field %q: a high-word address needs count 2", f.Name))
		case f.HiAddr != 0:
			if !p.covered(f.Addr, 1) || !p.covered(f.HiAddr, 1) {
				errs = append(errs, fmt.Errorf("field %q: registers %d and %d not covered by the blocks", f.Name, f.Addr, f.HiAddr))
			}
		case !p.covered(f.Addr, f.Count):
			errs = append(errs, fmt.Errorf("field %q: registers %d..%d not covered by any block", f.Name, f.Addr, int(f.Addr)+f.Count-1))
		}
	}
	check := func(what, name string) {
		if name == "" {
			return
		}
		if _, ok := names[name]; !ok {
			errs = append(errs, fmt.Errorf("mapping %s refers to unknown field %q", what, name))
		}
	}
	m := p.Map
	check("DeviceType", m.DeviceType)
	check("RatedPower", m.RatedPower)
	check("Status", m.Status)
	check("DCTemp", m.DCTemp)
	check("ACTemp", m.ACTemp)
	check("BatterySOC", m.BatterySOC)
	check("BatteryPower", m.BatteryPower)
	check("BatteryVoltage", m.BatteryVoltage)
	check("BatteryCurrent", m.BatteryCurrent)
	check("BatteryTemp", m.BatteryTemp)
	check("GridVoltage", m.GridVoltage)
	check("GridPower", m.GridPower)
	check("GridConnected", m.GridConnected)
	check("LoadPower", m.LoadPower)
	check("GenPower", m.GenPower)
	check("InverterPower", m.InverterPower)
	check("GridFrequency", m.GridFrequency)
	for c, n := range m.Energy {
		check("Energy "+string(c), n)
	}
	for _, n := range m.PVPower {
		check("PVPower", n)
	}
	for _, n := range m.FaultWords {
		check("FaultWords", n)
	}
	// Identification registers must live in block 0, which Info reads alone.
	// With no blocks at all the error above already says so; the checks below
	// must not index Blocks[0] then.
	if m.SerialCount > 0 && (len(p.Blocks) == 0 || !p.Blocks[0].Contains(m.SerialAddr, m.SerialCount)) {
		errs = append(errs, fmt.Errorf("serial registers %d..%d not inside block 0", m.SerialAddr, int(m.SerialAddr)+m.SerialCount-1))
	}
	for _, name := range []string{m.DeviceType, m.RatedPower} {
		if f, ok := p.Field(name); ok && len(p.Blocks) > 0 && !p.Blocks[0].Contains(f.Addr, f.Count) {
			errs = append(errs, fmt.Errorf("identification field %q must be inside block 0", name))
		}
	}
	if p.RatedPowerMinW < 0 || p.RatedPowerMaxW < 0 {
		errs = append(errs, fmt.Errorf("rated power bounds %d..%d W must not be negative", p.RatedPowerMinW, p.RatedPowerMaxW))
	} else if minW, maxW := p.RatedPowerBounds(); minW > maxW {
		errs = append(errs, fmt.Errorf("rated power bounds %d..%d W are inverted", minW, maxW))
	}
	return errors.Join(errs...)
}

// covered reports whether registers addr..addr+n-1 lie inside one block.
func (p *Profile) covered(addr uint16, n int) bool {
	for _, b := range p.Blocks {
		if b.Contains(addr, n) {
			return true
		}
	}
	return false
}

// FieldNames returns the sorted field names (for status output / debugging).
func (p *Profile) FieldNames() []string {
	out := make([]string, 0, len(p.Fields))
	for _, f := range p.Fields {
		out = append(out, f.Name)
	}
	sort.Strings(out)
	return out
}
