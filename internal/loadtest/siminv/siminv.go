//go:build loadtest

// Package siminv simulates the inverters of the load test
// (docs/LOADTEST.md, 5.2): Deye-protocol inverters over Modbus TCP or
// Solarman V5, built on modbustest, whose registers follow a small model
// advanced once a second, and "foreign" Modbus devices whose register map is
// not Deye's (the negative case).
//
// Registers are encoded through the field definitions of the bot's own Deye
// profiles (addresses, scales, offsets, signs), so what the bot decodes is
// what the model holds.
package siminv

import (
	"errors"
	"fmt"
	"math"
	"math/rand/v2"
	"net"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Octanium91/home-bot-go/internal/domain"
	"github.com/Octanium91/home-bot-go/internal/inverter/deye"
	"github.com/Octanium91/home-bot-go/internal/inverter/protocol/modbustest"
	"github.com/Octanium91/home-bot-go/internal/loadtest/simnet"
	"github.com/Octanium91/home-bot-go/internal/service"
)

// Group is what an inverter is for in the plan.
type Group string

const (
	// GroupSolar: panels follow a compressed day; the battery charges from
	// the surplus and carries the night; the rest is exported.
	GroupSolar Group = "solar"
	// GroupBackup: no panels; the battery is kept full on the grid and
	// carries the load during an outage.
	GroupBackup Group = "backup"
	// GroupForeign: a Modbus device of another maker (Spec.Profile is
	// ProfileForeignSunSpec or ProfileForeignRandom).
	GroupForeign Group = "foreign"
)

// Profiles of the foreign group (Spec.Profile when Group is GroupForeign).
const (
	// ProfileForeignSunSpec maps only a SunSpec-like block at 40000 and
	// answers every other register with Modbus exception 2, as a strict
	// device of another maker does: the Deye driver cannot read its device
	// type.
	ProfileForeignSunSpec = "foreign_sunspec"
	// ProfileForeignRandom answers every register with a random but stable
	// value; the device-type register holds a code the Deye driver does not
	// know, so it falls back to its default profile and decodes nonsense.
	ProfileForeignRandom = "foreign_random"
)

// ForeignDeviceType is the register-0 value of ProfileForeignRandom: not a
// Deye device type.
const ForeignDeviceType uint16 = 0x0101

// Spec describes one simulated inverter.
type Spec struct {
	// Name is the plan id ("inv-solar-03"); also the stored name.
	Name  string
	Group Group
	// Profile is a deye profile name (deye.ProfileSinglePhase.Name,
	// deye.ProfileThreePhase.Name, deye.ProfileThreePhaseHV.Name), or a
	// ProfileForeign* for the foreign group.
	Profile string
	// Transport is domain.ProtocolModbusTCP or domain.ProtocolSolarmanV5
	// (the foreign group is Modbus TCP only).
	Transport domain.Protocol
	// Serial is the inverter serial, at most 10 printable ASCII characters
	// (unique: the bot recognises an inverter by it). Not readable on a
	// foreign device.
	Serial string
	// LoggerSerial is the Solarman logger serial (Solarman only, non-zero).
	LoggerSerial uint32
	// Addr is "127.0.0.1:0" or a fixed loopback address.
	Addr string
	// DayLength is the compressed day of the solar group (0: the day stands
	// still at DayPhase).
	DayLength time.Duration
	// DayPhase is where the day starts: 0 midnight, 0.25 sunrise, 0.5 noon,
	// 0.75 sunset.
	DayPhase float64
	// RatedPowerW is the nominal power written to the rated-power register
	// (0: 6 kW single-phase, 12 kW three-phase LV, 15 kW three-phase HV).
	RatedPowerW int
	// Seed makes the load, the starting counters and the foreign map
	// reproducible.
	Seed uint64
}

// pollGap separates the polls in Reads: requests closer than this to the
// previous one belong to the same poll (a poll is 3 or 4 requests within
// milliseconds; polls are 10 s apart).
const pollGap = time.Second

// Inverter is one running simulated inverter.
type Inverter struct {
	spec    Spec
	prof    *deye.Profile // nil for the foreign group
	rated   int
	devType uint16

	mu     sync.Mutex
	srv    *modbustest.Server // nil while offline
	addr   string
	fault  simnet.Fault
	regs   map[uint16]uint16
	rng    *rand.Rand
	closed bool
	gridAt time.Time
	m      model

	readsMu  sync.Mutex
	reads    []time.Time
	lastReq  time.Time
	requests int64

	stop chan struct{}
	done chan struct{}
}

// model is the physical state (powers in W, energies in Wh).
type model struct {
	grid     bool
	phase    float64 // day fraction, 0 midnight
	soc      float64 // %
	capWh    float64
	baseLoad float64
	load     float64
	pv       float64
	bat      float64 // > 0 charging
	imp, exp float64
	gridV    float64
	freq     float64

	// Lifetime and daily counters, Wh.
	totPV, totLoad, totImp, totExp, totChg, totDis float64
	dayPV, dayLoad, dayImp, dayExp, dayChg, dayDis float64
}

// New starts the simulated inverter described by s.
func New(s Spec) (*Inverter, error) {
	i := &Inverter{
		spec: s,
		rng:  rand.New(rand.NewPCG(s.Seed, s.Seed^0x5deece66d)),
		stop: make(chan struct{}),
		done: make(chan struct{}),
	}
	if s.Addr == "" {
		s.Addr = "127.0.0.1:0"
		i.spec.Addr = s.Addr
	}
	switch s.Transport {
	case domain.ProtocolModbusTCP:
	case domain.ProtocolSolarmanV5:
		if s.LoggerSerial == 0 {
			return nil, errors.New("siminv: a Solarman inverter needs a logger serial")
		}
	default:
		return nil, fmt.Errorf("siminv: unknown transport %q", s.Transport)
	}
	switch s.Group {
	case GroupSolar, GroupBackup:
		for _, p := range deye.Profiles {
			if p.Name == s.Profile {
				i.prof = p
			}
		}
		if i.prof == nil {
			return nil, fmt.Errorf("siminv: unknown deye profile %q", s.Profile)
		}
		if len(s.Serial) == 0 || len(s.Serial) > 2*i.prof.Map.SerialCount {
			return nil, fmt.Errorf("siminv: serial %q must be 1..%d characters", s.Serial, 2*i.prof.Map.SerialCount)
		}
		for _, c := range []byte(s.Serial) {
			if c <= 0x20 || c > 0x7E {
				return nil, fmt.Errorf("siminv: serial %q must be printable ASCII", s.Serial)
			}
		}
		i.devType = i.prof.DeviceTypeCodes[0]
		i.rated = s.RatedPowerW
		if i.rated <= 0 {
			switch i.prof {
			case deye.ProfileThreePhaseHV:
				i.rated = 15000
			case deye.ProfileThreePhase:
				i.rated = 12000
			default:
				i.rated = 6000
			}
		}
		i.initModel()
		i.regs = deye.SampleRegisters(i.prof)
		i.encode()
	case GroupForeign:
		if s.Transport != domain.ProtocolModbusTCP {
			return nil, errors.New("siminv: a foreign device speaks Modbus TCP only")
		}
		switch s.Profile {
		case ProfileForeignSunSpec:
			i.regs = sunSpecRegisters(s)
		case ProfileForeignRandom:
			i.regs = randomRegisters(i.rng)
			i.devType = ForeignDeviceType
		default:
			return nil, fmt.Errorf("siminv: unknown foreign profile %q", s.Profile)
		}
		i.m.grid = true
	default:
		return nil, fmt.Errorf("siminv: unknown group %q", s.Group)
	}
	if err := i.listen(s.Addr); err != nil {
		return nil, err
	}
	if i.prof != nil {
		go i.run()
	} else {
		close(i.done)
	}
	return i, nil
}

// listen starts the Modbus server on addr with the current registers. Must
// not race with another listen (called from New and SetFault under mu).
func (i *Inverter) listen(addr string) error {
	srv, err := modbustest.Listen(addr, i.regs, i.spec.Transport == domain.ProtocolSolarmanV5, i.spec.LoggerSerial)
	if err != nil {
		return fmt.Errorf("siminv %s: %w", i.spec.Name, err)
	}
	if i.spec.Profile == ProfileForeignSunSpec {
		srv.SetStrict(true)
	}
	srv.OnRequest(i.request)
	i.srv = srv
	i.addr = srv.Addr()
	return nil
}

// request is the OnRequest hook: it starts a new poll after a quiet gap.
func (i *Inverter) request(byte, uint16, uint16) {
	now := time.Now()
	i.readsMu.Lock()
	if i.lastReq.IsZero() || now.Sub(i.lastReq) >= pollGap {
		i.reads = append(i.reads, now)
	}
	i.lastReq = now
	i.requests++
	i.readsMu.Unlock()
}

// Name returns the plan id.
func (i *Inverter) Name() string { return i.spec.Name }

// Spec returns the spec it was started with (Addr as given).
func (i *Inverter) Spec() Spec { return i.spec }

// Addr returns "host:port" where it answers (also while offline).
func (i *Inverter) Addr() string {
	i.mu.Lock()
	defer i.mu.Unlock()
	return i.addr
}

// Host returns the IP it listens on.
func (i *Inverter) Host() string {
	h, _, _ := net.SplitHostPort(i.Addr())
	return h
}

// Port returns the TCP port it listens on.
func (i *Inverter) Port() int {
	_, p, _ := net.SplitHostPort(i.Addr())
	n, _ := strconv.Atoi(p)
	return n
}

// RatedPowerW returns the nominal power in the rated-power register (0 for
// a foreign device).
func (i *Inverter) RatedPowerW() int { return i.rated }

// Model returns the model string the bot's Deye driver reports for it
// (DeviceInfo.Model): the profile's family and the device-type name. Empty
// for a foreign device whose device type cannot be read.
func (i *Inverter) Model() string {
	switch {
	case i.prof != nil:
		return fmt.Sprintf("%s [%s]", i.prof.Model, deye.DeviceTypeName(i.devType))
	case i.spec.Profile == ProfileForeignRandom:
		// The driver falls back to its default profile.
		return fmt.Sprintf("%s [%s]", deye.DefaultProfile.Model, deye.DeviceTypeName(i.devType))
	}
	return ""
}

// Record returns what the wizard would store for it (service.AddDiscovered
// after a successful probe): the identification the driver reads (model,
// serial, rated power from the register), the connection, the service
// defaults (unit id, thresholds), enabled. Mode is ModeSolar or ModeBackup
// by group (ModeAuto for a foreign device); the caller may override it.
// ID, UserID and the times are left for the caller.
func (i *Inverter) Record() domain.Inverter {
	inv := domain.Inverter{
		Name:          i.spec.Name,
		Model:         i.Model(),
		Host:          i.Host(),
		Port:          i.Port(),
		Protocol:      i.spec.Transport,
		UnitID:        service.DefaultUnitID,
		BatteryLowPct: service.DefaultBatteryLowPct,
		OverheatTempC: service.DefaultOverheatTempC,
		Mode:          domain.ModeAuto,
		Enabled:       true,
	}
	if i.spec.Transport == domain.ProtocolSolarmanV5 {
		inv.LoggerSerial = i.spec.LoggerSerial
	}
	if i.prof != nil {
		inv.Serial = i.spec.Serial
		inv.RatedPowerW = i.rated
		inv.RatedPowerSource = domain.RatedPowerFromRegister
	}
	switch i.spec.Group {
	case GroupSolar:
		inv.Mode = domain.ModeSolar
	case GroupBackup:
		inv.Mode = domain.ModeBackup
	}
	return inv
}

// SetGrid switches the grid on or off; the registers change at once.
func (i *Inverter) SetGrid(present bool) {
	i.mu.Lock()
	defer i.mu.Unlock()
	if i.m.grid == present {
		return
	}
	i.m.grid = present
	i.gridAt = time.Now()
	if i.prof == nil {
		return
	}
	i.step(0)
	i.publish()
}

// Grid reports whether the grid is present.
func (i *Inverter) Grid() bool {
	i.mu.Lock()
	defer i.mu.Unlock()
	return i.m.grid
}

// GridChangedAt returns when SetGrid last changed the grid (zero: never).
func (i *Inverter) GridChangedAt() time.Time {
	i.mu.Lock()
	defer i.mu.Unlock()
	return i.gridAt
}

// SetFault switches the fault: FaultStalled accepts and reads requests
// without answering; FaultOffline closes the listener and every connection
// (connection refused) and reopens it on the same address when cleared;
// FaultNone works normally. FaultSlow and FaultGarbage are not simulated
// for inverters and act as FaultNone.
func (i *Inverter) SetFault(f simnet.Fault) error {
	i.mu.Lock()
	defer i.mu.Unlock()
	if i.closed {
		return net.ErrClosed
	}
	if f == i.fault {
		return nil
	}
	if f == simnet.FaultOffline {
		i.fault = f
		if i.srv != nil {
			i.srv.Close()
			i.srv = nil
		}
		return nil
	}
	if i.srv == nil {
		// The port was ours a moment ago; retry briefly in case Windows
		// keeps it a little longer.
		var err error
		for try := 0; try < 40; try++ {
			if err = i.listen(i.addr); err == nil {
				break
			}
			time.Sleep(50 * time.Millisecond)
		}
		if err != nil {
			return err
		}
	}
	i.fault = f
	i.srv.SetStall(f == simnet.FaultStalled)
	return nil
}

// Fault returns the current fault.
func (i *Inverter) Fault() simnet.Fault {
	i.mu.Lock()
	defer i.mu.Unlock()
	return i.fault
}

// Reads returns the start times of the polls: the first request after at
// least pollGap (1 s) of quiet. A poll of the bot is the identification
// read (only on a fresh connection) and the profile's blocks, all within
// milliseconds, so this is one time per poll. Requests to a stalled
// inverter count (the bot tried); refused connections cannot.
func (i *Inverter) Reads() []time.Time {
	i.readsMu.Lock()
	defer i.readsMu.Unlock()
	return append([]time.Time(nil), i.reads...)
}

// Requests returns the number of Modbus requests received in its life
// (every request, across the listeners of offline periods).
func (i *Inverter) Requests() int64 {
	i.readsMu.Lock()
	defer i.readsMu.Unlock()
	return i.requests
}

// SOC returns the battery state of charge in % (0 for a foreign device).
func (i *Inverter) SOC() int {
	i.mu.Lock()
	defer i.mu.Unlock()
	return int(math.Round(i.m.soc))
}

// PVPowerW returns the PV power of the model now.
func (i *Inverter) PVPowerW() int {
	i.mu.Lock()
	defer i.mu.Unlock()
	return int(math.Round(i.m.pv))
}

// Close stops the model and the server.
func (i *Inverter) Close() error {
	i.mu.Lock()
	if i.closed {
		i.mu.Unlock()
		return nil
	}
	i.closed = true
	srv := i.srv
	i.srv = nil
	i.mu.Unlock()
	if i.prof != nil {
		close(i.stop)
	}
	<-i.done
	if srv != nil {
		srv.Close()
	}
	return nil
}

// run advances the model once a second.
func (i *Inverter) run() {
	defer close(i.done)
	t := time.NewTicker(time.Second)
	defer t.Stop()
	last := time.Now()
	for {
		select {
		case <-i.stop:
			return
		case now := <-t.C:
			i.mu.Lock()
			i.step(now.Sub(last).Seconds())
			i.publish()
			i.mu.Unlock()
			last = now
		}
	}
}

// publish encodes the model and hands the registers to the server. Must be
// called with mu held.
func (i *Inverter) publish() {
	i.encode()
	if i.srv != nil {
		i.srv.SetAll(i.regs)
	}
}

// initModel sets the starting state from the seed.
func (i *Inverter) initModel() {
	r := i.rng
	m := &i.m
	m.grid = true
	m.phase = math.Mod(i.spec.DayPhase, 1)
	if m.phase < 0 {
		m.phase++
	}
	rated := float64(i.rated)
	m.baseLoad = rated * (0.08 + 0.12*r.Float64())
	m.load = m.baseLoad
	switch i.spec.Group {
	case GroupBackup:
		// The battery carries the base load for 100 minutes: about 1% a
		// minute.
		m.capWh = m.baseLoad * 100 / 60
		m.soc = 100
	default:
		dayH := i.spec.DayLength.Hours()
		if dayH <= 0 {
			dayH = 1
		}
		m.capWh = math.Max(1000, rated*dayH*0.3)
		m.soc = 30 + 40*r.Float64()
	}
	kwh := func(lo, hi float64) float64 { return 1000 * (lo + (hi-lo)*r.Float64()) }
	m.totPV = kwh(1000, 5000)
	m.totLoad = kwh(1000, 5000)
	m.totImp = kwh(200, 2000)
	m.totExp = kwh(100, 1500)
	m.totChg = kwh(500, 2000)
	m.totDis = m.totChg * 0.95
	if i.spec.Group == GroupBackup {
		m.totPV, m.totExp = 0, 0
	}
	i.step(0)
}

// step advances the model by dt seconds (0: recompute the powers only).
// Must be called with mu held.
func (i *Inverter) step(dt float64) {
	m := &i.m
	r := i.rng
	rated := float64(i.rated)
	solar := i.spec.Group == GroupSolar

	if solar && i.spec.DayLength > 0 && dt > 0 {
		m.phase += dt / i.spec.DayLength.Seconds()
		if m.phase >= 1 {
			m.phase = math.Mod(m.phase, 1)
			m.dayPV, m.dayLoad, m.dayImp, m.dayExp, m.dayChg, m.dayDis = 0, 0, 0, 0, 0, 0
		}
	}
	if dt > 0 {
		m.load += r.NormFloat64() * m.baseLoad * 0.03
		m.load = math.Min(math.Max(m.load, 0.85*m.baseLoad), 1.15*m.baseLoad)
	}

	m.pv = 0
	if solar {
		if sun := -math.Cos(2 * math.Pi * m.phase); sun > 0 {
			m.pv = 0.85 * rated * sun * (0.97 + 0.03*r.Float64())
		}
	}
	maxBat := 0.5 * rated
	m.bat, m.imp, m.exp = 0, 0, 0
	if solar {
		surplus := m.pv - m.load
		if surplus >= 0 {
			if m.soc < 100 {
				m.bat = math.Min(surplus, maxBat)
			}
			rest := surplus - m.bat
			if m.grid {
				m.exp = rest
			} else {
				m.pv -= rest // curtailed: nowhere to put it
			}
		} else {
			need := -surplus
			if m.soc > 15 || (!m.grid && m.soc > 0) {
				m.bat = -math.Min(need, maxBat)
			}
			if m.grid {
				m.imp = need + m.bat
			}
		}
	} else {
		if m.grid {
			if m.soc < 100 {
				// Recharge at about 2% a minute.
				m.bat = math.Min(m.capWh*1.2, maxBat)
			}
			m.imp = m.load + m.bat
		} else if m.soc > 0 {
			m.bat = -m.load
		}
	}
	if m.grid {
		m.gridV = 230 + r.Float64()*2 - 1
		m.freq = 50 + (r.Float64()*2-1)*0.03
	} else {
		m.gridV, m.freq = 0, 0
	}

	if dt <= 0 {
		return
	}
	h := dt / 3600
	m.soc += m.bat * h / m.capWh * 100
	m.soc = math.Min(math.Max(m.soc, 0), 100)
	add := func(tot, day *float64, w float64) {
		if w > 0 {
			*tot += w * h
			*day += w * h
		}
	}
	add(&m.totPV, &m.dayPV, m.pv)
	add(&m.totLoad, &m.dayLoad, m.load)
	add(&m.totImp, &m.dayImp, m.imp)
	add(&m.totExp, &m.dayExp, m.exp)
	add(&m.totChg, &m.dayChg, m.bat)
	add(&m.totDis, &m.dayDis, -m.bat)
}

// encode writes the model into i.regs through the profile's fields. Must be
// called with mu held.
func (i *Inverter) encode() {
	p, m, regs := i.prof, &i.m, i.regs
	set := func(name string, value float64) {
		f, ok := p.Field(name)
		if !ok {
			return
		}
		scale := f.Scale
		if scale == 0 {
			scale = 1
		}
		raw := int64(math.Round(value/scale - f.Offset))
		if f.Count == 2 {
			hi := f.HiAddr
			if hi == 0 {
				hi = f.Addr + 1
			}
			regs[f.Addr] = uint16(uint32(raw))
			regs[hi] = uint16(uint32(raw) >> 16)
			return
		}
		if f.Signed {
			raw = min(max(raw, math.MinInt16), math.MaxInt16)
		} else {
			raw = min(max(raw, 0), math.MaxUint16)
		}
		regs[f.Addr] = uint16(raw)
	}
	// Identification: device type, serial (two characters per register,
	// NUL padded), rated power.
	set(deye.FieldDeviceType, float64(i.devType))
	for k := 0; k < p.Map.SerialCount; k++ {
		var v uint16
		if 2*k < len(i.spec.Serial) {
			v = uint16(i.spec.Serial[2*k]) << 8
		}
		if 2*k+1 < len(i.spec.Serial) {
			v |= uint16(i.spec.Serial[2*k+1])
		}
		regs[p.Map.SerialAddr+uint16(k)] = v
	}
	set(deye.FieldRatedPower, float64(i.rated))
	set(deye.FieldStatus, deye.StatusNormal)

	inv := m.load + m.exp - m.imp // the inverter's AC output
	phases := float64(p.Phases)
	// Deye signs: battery + discharge, grid + import.
	batV := 48 + 6*m.soc/100
	if p == deye.ProfileThreePhaseHV {
		batV = 380 + 40*m.soc/100
	}
	set(deye.FieldBatterySOC, m.soc)
	set(deye.FieldBatteryPower, -m.bat)
	set(deye.FieldBatteryVoltage, batV)
	set(deye.FieldBatteryCurrent, -m.bat/batV)
	set(deye.FieldBatteryTemp, 25+5*math.Abs(m.bat)/float64(i.rated))
	dc := 30 + 20*math.Abs(inv)/float64(i.rated)
	set(deye.FieldDCTemp, dc)
	set(deye.FieldACTemp, dc-2)

	grid := m.imp - m.exp
	connected := 0.0
	if m.grid {
		connected = 1
	}
	set(deye.FieldGridConnected, connected)
	set(deye.FieldGridVoltage, m.gridV)
	set(deye.FieldGridFrequency, m.freq)
	set(deye.FieldGridPower, grid)
	set(deye.FieldLoadPower, m.load)
	set(deye.FieldInverterPower, inv)
	set(deye.FieldGenPower, 0)
	set("load_voltage_v", 230)
	for k := 1; k <= p.Phases; k++ {
		l := strconv.Itoa(k)
		if k > 1 {
			set("grid_voltage_l"+l+"_v", m.gridV)
		}
		set("grid_ct_l"+l+"_power_w", grid/phases)
		set("inverter_l"+l+"_power_w", inv/phases)
		set("load_l"+l+"_power_w", m.load/phases)
		set("gen_l"+l+"_power_w", 0)
	}
	if p.Phases == 1 {
		set("grid_voltage_l2_v", 0)
	}

	// PV strings share the power; voltage and current follow.
	strs := p.Map.PVPower
	share := []float64{0.55, 0.45}
	if len(strs) == 4 {
		share = []float64{0.3, 0.3, 0.2, 0.2}
	}
	for k, name := range strs {
		w := m.pv * share[k]
		set(name, w)
		n := strconv.Itoa(k + 1)
		v := 0.0
		if w > 0 {
			v = 340 + 40*w/(float64(i.rated)*share[k])
		}
		set("pv"+n+"_voltage_v", v)
		if v > 0 {
			set("pv"+n+"_current_a", w/v)
		} else {
			set("pv"+n+"_current_a", 0)
		}
	}

	kwh := func(wh float64) float64 { return wh / 1000 }
	set(deye.FieldTotalPV, kwh(m.totPV))
	set(deye.FieldTotalLoad, kwh(m.totLoad))
	set(deye.FieldTotalGridImport, kwh(m.totImp))
	set(deye.FieldTotalGridExport, kwh(m.totExp))
	set(deye.FieldTotalBatteryCharge, kwh(m.totChg))
	set(deye.FieldTotalBatteryDischarge, kwh(m.totDis))
	set("daily_pv_kwh", kwh(m.dayPV))
	set("daily_load_kwh", kwh(m.dayLoad))
	set("daily_grid_import_kwh", kwh(m.dayImp))
	set("daily_grid_export_kwh", kwh(m.dayExp))
	set("daily_battery_charge_kwh", kwh(m.dayChg))
	set("daily_battery_discharge_kwh", kwh(m.dayDis))
	if p == deye.ProfileSinglePhase {
		set("daily_active_energy_kwh", kwh(m.dayPV+m.dayDis-m.dayChg))
		set("total_active_energy_kwh", kwh(m.totPV+m.totDis-m.totChg))
	}
}

// sunSpecRegisters is a SunSpec-like map at 40000: the "SunS" marker, the
// common model (id 1, 66 registers) with maker, model and serial, and an
// end marker. Nothing else is mapped (the server is strict).
func sunSpecRegisters(s Spec) map[uint16]uint16 {
	regs := map[uint16]uint16{}
	putStr := func(addr uint16, n int, str string) {
		for k := 0; k < n; k++ {
			var v uint16
			if 2*k < len(str) {
				v = uint16(str[2*k]) << 8
			}
			if 2*k+1 < len(str) {
				v |= uint16(str[2*k+1])
			}
			regs[addr+uint16(k)] = v
		}
	}
	regs[40000], regs[40001] = 0x5375, 0x6E53 // "SunS"
	regs[40002], regs[40003] = 1, 66          // common model
	putStr(40004, 16, "Foreign Solar")
	putStr(40020, 16, "FS-5000")
	putStr(40036, 8, "")
	putStr(40044, 8, "1.0.0")
	putStr(40052, 16, strings.TrimSpace(s.Serial))
	regs[40068] = 1      // device address
	regs[40069] = 0      // pad
	regs[40070] = 0xFFFF // end model
	regs[40071] = 0
	return regs
}

// randomRegisters answers 0..999 with stable random values, the device type
// ForeignDeviceType, a serial area that is not ASCII and a rated power far
// outside every Deye family.
func randomRegisters(r *rand.Rand) map[uint16]uint16 {
	regs := make(map[uint16]uint16, 1000)
	for a := uint16(0); a < 1000; a++ {
		regs[a] = uint16(r.UintN(1 << 16))
	}
	regs[0] = ForeignDeviceType
	for a := uint16(3); a < 8; a++ {
		regs[a] = 0x01F2 // control characters: no serial
	}
	regs[16], regs[17] = 0x4E20, 0x00FF // 1.67 GW at 0.1 W
	regs[20], regs[21] = 0x4E20, 0x00FF
	return regs
}
