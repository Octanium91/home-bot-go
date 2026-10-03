package deye

import (
	"errors"
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/Octanium91/home-bot-go/internal/domain"
)

// Default plausibility bounds for the rated power read from registers, in
// watts, used when a Profile sets no RatedPowerMinW / RatedPowerMaxW of its
// own. Values outside are reported as 0 ("unknown", the wizard then asks the
// user) rather than trusted: a register in unexpected units would otherwise
// silently drive the full-load rule off by a factor of ten.
const (
	MinRatedPowerW = 500
	MaxRatedPowerW = 200000
)

// GridPresentVoltage is the grid voltage above which the grid counts as
// present even when the grid-connected status register says otherwise.
const GridPresentVoltage = 100.0

// ErrNoData is returned by Decode when the register map holds none of the
// telemetry registers of the profile.
var ErrNoData = errors.New("deye: no telemetry registers in map")

// fieldValue looks up a field in regs. ok is false when any of its
// registers is missing.
func fieldValue(f Field, regs map[uint16]uint16) (value float64, raw int64, ok bool) {
	lo, ok := regs[f.Addr]
	if !ok {
		return 0, 0, false
	}
	var hi uint16
	if f.Count == 2 {
		if hi, ok = regs[f.hiAddr()]; !ok {
			return 0, 0, false
		}
	}
	value, raw = f.Value(lo, hi)
	return value, raw, true
}

// DecodeSerial extracts the ASCII serial number stored two characters per
// register (high byte first) starting at addr. Missing registers end the
// string; NUL padding and blanks are trimmed.
func DecodeSerial(regs map[uint16]uint16, addr uint16, count int) string {
	var b strings.Builder
	for i := 0; i < count; i++ {
		v, ok := regs[addr+uint16(i)]
		if !ok {
			break
		}
		for _, c := range []byte{byte(v >> 8), byte(v)} {
			if c == 0 {
				continue
			}
			if c < 0x20 || c > 0x7E {
				// Not printable ASCII: the register is not a serial number.
				return ""
			}
			b.WriteByte(c)
		}
	}
	return strings.TrimSpace(b.String())
}

// RatedPowerW converts the raw rated-power register value into watts with
// the documented field scale (0 means 1) and rejects results outside
// minW..maxW (0 bounds mean MinRatedPowerW / MaxRatedPowerW). 0 means "not
// available": the wizard then asks the user. There is deliberately no
// alternative-scale guessing: the two candidate units differ by 10x while
// any sensible plausibility window is wider than that, so a guess could never
// be told apart from a correct reading.
func RatedPowerW(raw int64, scale float64, minW, maxW int) int {
	if raw <= 0 {
		return 0
	}
	if scale == 0 {
		scale = 1
	}
	if minW <= 0 {
		minW = MinRatedPowerW
	}
	if maxW <= 0 {
		maxW = MaxRatedPowerW
	}
	v := float64(raw) * scale
	if v < float64(minW) || v > float64(maxW) {
		return 0
	}
	return int(math.Round(v))
}

// ratedPower decodes the rated-power field of p from regs through
// RatedPowerW with the family bounds. ok is false when the profile has no
// rated-power field or its registers are missing from regs; watts is 0 when
// the value is implausible for the family.
func (p *Profile) ratedPower(regs map[uint16]uint16) (watts int, raw int64, ok bool) {
	f, ok := p.Field(p.Map.RatedPower)
	if !ok {
		return 0, 0, false
	}
	if _, raw, ok = fieldValue(f, regs); !ok {
		return 0, 0, false
	}
	minW, maxW := p.RatedPowerBounds()
	return RatedPowerW(raw, f.Scale, minW, maxW), raw, true
}

// FaultCode folds the fault bit-field words into a single code: the lowest
// set bit across the words, numbered F1..F64 as in the Deye manuals (word 1
// bit 0 = F1, word 2 bit 0 = F17, ...). 0 means no fault.
func FaultCode(words []uint16) int {
	for i, w := range words {
		for bit := 0; bit < 16; bit++ {
			if w&(1<<bit) != 0 {
				return i*16 + bit + 1
			}
		}
	}
	return 0
}

// Decode converts a register snapshot into a normalised telemetry sample.
// It is pure: it never touches the network and never fails on missing
// optional registers (those simply stay zero and absent from Raw). It
// returns ErrNoData when no telemetry field of the profile is present.
//
// Normalisation performed:
//   - BatteryPowerW: positive = charging (flipped when
//     Profile.BatteryPositiveIsDischarge).
//   - GridPowerW: positive = import (flipped when Profile.GridPositiveIsExport).
//   - GridPresent: grid-connected status != 0 OR grid voltage > GridPresentVoltage.
//   - TempC: max(DC temperature, AC temperature).
//   - PVPowerW: sum of every Mapping.PVPower field.
//   - Energy: the lifetime counters of Mapping.Energy the device reports.
//   - RatedPowerW: plausibility-checked against Profile.RatedPowerBounds,
//     see RatedPowerW.
//   - Raw: every decoded field by name.
func Decode(p *Profile, regs map[uint16]uint16, now time.Time) (*domain.Telemetry, error) {
	if p == nil {
		return nil, errors.New("deye: nil profile")
	}
	if len(regs) == 0 {
		return nil, ErrNoData
	}
	t := &domain.Telemetry{
		TakenAt: now,
		Raw:     make(map[string]float64, len(p.Fields)),
	}
	values := make(map[string]float64, len(p.Fields))
	raws := make(map[string]int64, len(p.Fields))
	for _, f := range p.Fields {
		v, raw, ok := fieldValue(f, regs)
		if !ok {
			continue
		}
		values[f.Name] = v
		raws[f.Name] = raw
		t.Raw[f.Name] = v
	}
	get := func(name string) (float64, bool) {
		if name == "" {
			return 0, false
		}
		v, ok := values[name]
		return v, ok
	}
	m := p.Map

	// Identification.
	if watts, _, ok := p.ratedPower(regs); ok {
		t.RatedPowerW = watts
	}

	// Status.
	if v, ok := get(m.Status); ok {
		t.StatusCode = int(v)
		t.Status = StatusName(t.StatusCode)
	}
	// Fault words keep their position so that a missing word 1 does not
	// shift F17.. down to F1..; missing words read as "no fault".
	words := make([]uint16, len(m.FaultWords))
	for i, name := range m.FaultWords {
		if raw, ok := raws[name]; ok {
			words[i] = uint16(raw)
		}
	}
	t.FaultCode = FaultCode(words)

	// Temperatures.
	dc, okDC := get(m.DCTemp)
	ac, okAC := get(m.ACTemp)
	switch {
	case okDC && okAC:
		t.TempC = math.Max(dc, ac)
	case okDC:
		t.TempC = dc
	case okAC:
		t.TempC = ac
	}

	// Battery.
	telemetryPresent := false
	if v, ok := get(m.BatterySOC); ok {
		t.BatterySOC = clampInt(int(math.Round(v)), 0, 100)
		telemetryPresent = true
	}
	if v, ok := get(m.BatteryPower); ok {
		if p.BatteryPositiveIsDischarge {
			v = -v
		}
		t.BatteryPowerW = int(math.Round(v))
		telemetryPresent = true
	}
	if v, ok := get(m.BatteryVoltage); ok {
		t.BatteryVoltage = v
	}
	if v, ok := get(m.BatteryTemp); ok {
		t.BatteryTempC = v
	}

	// Grid.
	if v, ok := get(m.GridVoltage); ok {
		t.GridVoltage = v
		telemetryPresent = true
	}
	if v, ok := get(m.GridPower); ok {
		if p.GridPositiveIsExport {
			v = -v
		}
		t.GridPowerW = int(math.Round(v))
		telemetryPresent = true
	}
	if v, ok := get(m.GridFrequency); ok {
		t.GridFrequencyHz = v
	}
	connected, okConn := get(m.GridConnected)
	t.GridPresent = (okConn && connected != 0) || t.GridVoltage > GridPresentVoltage

	// Powers.
	if v, ok := get(m.LoadPower); ok {
		t.LoadPowerW = int(math.Round(v))
		telemetryPresent = true
	}
	pv := 0.0
	for _, name := range m.PVPower {
		if v, ok := get(name); ok {
			pv += v
			telemetryPresent = true
		}
	}
	t.PVPowerW = int(math.Round(pv))
	if v, ok := get(m.GenPower); ok {
		t.GenPowerW = int(math.Round(v))
	}
	if v, ok := get(m.InverterPower); ok {
		t.InverterPowerW = int(math.Round(v))
		telemetryPresent = true
	}

	for c, name := range m.Energy {
		if v, ok := get(name); ok {
			if t.Energy == nil {
				t.Energy = make(map[domain.EnergyCounter]float64, len(m.Energy))
			}
			t.Energy[c] = v
		}
	}

	if !telemetryPresent {
		return nil, fmt.Errorf("%w (profile %s)", ErrNoData, p.Name)
	}
	return t, nil
}

func clampInt(v, lo, hi int) int {
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}
