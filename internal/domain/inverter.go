package domain

import (
	"context"
	"time"
)

// Protocol is the transport used to talk to an inverter.
type Protocol string

const (
	// ProtocolModbusTCP is plain Modbus TCP (usually port 502).
	ProtocolModbusTCP Protocol = "modbus_tcp"
	// ProtocolSolarmanV5 is Modbus RTU wrapped in the Solarman V5 logger
	// framing (usually port 8899, needs the logger serial number).
	ProtocolSolarmanV5 Protocol = "solarman_v5"
)

// Valid reports whether p is a supported protocol.
func (p Protocol) Valid() bool {
	return p == ProtocolModbusTCP || p == ProtocolSolarmanV5
}

// DefaultPort returns the conventional TCP port for the protocol.
func (p Protocol) DefaultPort() int {
	switch p {
	case ProtocolSolarmanV5:
		return 8899
	default:
		return 502
	}
}

// RatedPowerSource records where the nominal power value came from.
const (
	RatedPowerFromRegister = "register"
	RatedPowerFromUser     = "user"
)

// InverterMode is what an inverter is for, which decides the battery and
// sun alerts worth telling (Inverter.SolarStation).
type InverterMode string

const (
	// ModeAuto: a backup supply until the inverter produced solar power, a
	// solar station from then on.
	ModeAuto InverterMode = "auto"
	// ModeBackup: the battery is a reserve for outages; its discharge,
	// charging and full charge are news.
	ModeBackup InverterMode = "backup"
	// ModeSolar: a solar station; the battery charging and getting full
	// and the sun rising and setting happen every day and are journaled
	// only, while outages are told as ever.
	ModeSolar InverterMode = "solar"
)

// InverterModes lists the modes in the order of the settings menu.
var InverterModes = []InverterMode{ModeAuto, ModeBackup, ModeSolar}

// Valid reports whether m is a known mode.
func (m InverterMode) Valid() bool {
	return m == ModeAuto || m == ModeBackup || m == ModeSolar
}

// Inverter is a configured inverter. Everything that can change between
// installations (model, address, protocol, rated power) is data, not code.
type Inverter struct {
	ID     int64
	UserID int64
	// Name is a user-facing label ("Garage inverter").
	Name string
	// Model is the detected or user-entered model string ("Deye SUN-6K-SG04LP1").
	Model  string
	Serial string

	Host     string
	Port     int
	Protocol Protocol
	// LoggerSerial is the Solarman data-logger serial (0 for Modbus TCP).
	LoggerSerial uint32
	// UnitID is the Modbus slave id (usually 1).
	UnitID uint8

	// RatedPowerW is the nominal (not peak) AC power in watts; 0 = unknown.
	RatedPowerW int
	// RatedPowerSource is RatedPowerFromRegister or RatedPowerFromUser.
	RatedPowerSource string

	// BatteryLowPct is the SOC percentage below which "battery low" fires.
	BatteryLowPct int
	// OverheatTempC is the temperature above which the inverter counts as overheating.
	OverheatTempC float64
	// Mode is what the inverter is for (ModeAuto when unset).
	Mode InverterMode
	// GridTrace records the grid around its events (GridTrace): the
	// inverter is read lightly every couple of seconds as well. Off by
	// default.
	GridTrace bool

	Enabled    bool
	CreatedAt  time.Time
	UpdatedAt  time.Time
	LastSeenAt *time.Time
}

// Address returns "host:port".
func (i *Inverter) Address() string {
	return i.Host + ":" + itoa(i.Port)
}

// ModeOrAuto returns the mode of the inverter, ModeAuto when it is unset.
func (i *Inverter) ModeOrAuto() InverterMode {
	if i.Mode.Valid() {
		return i.Mode
	}
	return ModeAuto
}

// SolarStation reports whether the inverter works as a solar station: set
// so, or in ModeAuto once it produced solar power (st.Solar; st may be nil).
func (i *Inverter) SolarStation(st *InverterState) bool {
	switch i.ModeOrAuto() {
	case ModeSolar:
		return true
	case ModeBackup:
		return false
	}
	return st != nil && st.Solar
}

// Telemetry is one normalised sample read from an inverter.
//
// Sign conventions (drivers MUST normalise to these):
//   - BatteryPowerW > 0 means charging, < 0 discharging.
//   - GridPowerW    > 0 means importing from grid, < 0 exporting.
type Telemetry struct {
	TakenAt time.Time `json:"taken_at"`

	BatterySOC     int     `json:"battery_soc"`
	BatteryPowerW  int     `json:"battery_power_w"`
	BatteryVoltage float64 `json:"battery_voltage"`
	BatteryTempC   float64 `json:"battery_temp_c"`

	GridPresent bool    `json:"grid_present"`
	GridVoltage float64 `json:"grid_voltage"`
	// GridVoltageMin and GridVoltageMax are set on a history row only: the
	// extremes of the grid's voltage over every sample since the row before
	// (InverterState.MinuteVoltageMin/Max); 0 when unknown.
	GridVoltageMin  float64 `json:"-"`
	GridVoltageMax  float64 `json:"-"`
	GridFrequencyHz float64 `json:"grid_frequency_hz,omitempty"`
	GridPowerW      int     `json:"grid_power_w"`

	LoadPowerW     int `json:"load_power_w"`
	PVPowerW       int `json:"pv_power_w"`
	GenPowerW      int `json:"gen_power_w"`
	InverterPowerW int `json:"inverter_power_w"`

	// TempC is the hottest inverter temperature (DC/AC heatsink).
	TempC float64 `json:"temp_c"`

	// RatedPowerW is the nominal power reported by the device (0 = not reported).
	RatedPowerW int `json:"rated_power_w"`

	StatusCode int    `json:"status_code"`
	Status     string `json:"status"`
	FaultCode  int    `json:"fault_code"`

	// Energy holds the lifetime energy counters the device reports, kWh.
	Energy map[EnergyCounter]float64 `json:"energy,omitempty"`

	// Raw keeps decoded register values by name for debugging / status output.
	Raw map[string]float64 `json:"raw,omitempty"`
}

// RawGridConnected is the Raw value of the inverter's grid-connected
// register: 1 while it holds the grid, 0 while it runs off it.
const RawGridConnected = "grid_connected"

// Relay reports whether the inverter holds the grid, and whether it tells.
func (t *Telemetry) Relay() (on, known bool) {
	if t == nil {
		return false, false
	}
	v, ok := t.Raw[RawGridConnected]
	return ok && v != 0, ok
}

// FastReader is a Driver that can also read a few values quickly (the
// grid's voltage, whether the inverter holds the grid, the powers and the
// battery) in one short request, for the records of the grid around its
// events; the other fields of the sample are left zero.
type FastReader interface {
	ReadFast(ctx context.Context) (*Telemetry, error)
}

// TraceSample is one moment of a GridTrace (short JSON names: a record
// keeps a few hundred).
type TraceSample struct {
	At time.Time `json:"t"`
	// V is the grid's voltage (L1), 0 without it; Hz its frequency (from
	// the regular reads only).
	V  float64 `json:"v"`
	Hz float64 `json:"hz,omitempty"`
	// Relay is 1 while the inverter holds the grid, 0 off it, -1 unknown.
	Relay int `json:"r"`
	// GridW, LoadW and BattW are the powers (+ import, + discharge), SOC
	// the battery's charge.
	GridW int `json:"g"`
	LoadW int `json:"l"`
	BattW int `json:"b"`
	SOC   int `json:"s"`
	// Status and Fault are the inverter's running status and fault code,
	// from the regular reads only (Full).
	Status int  `json:"st,omitempty"`
	Fault  int  `json:"f,omitempty"`
	Full   bool `json:"full,omitempty"`
}

// GridTrace is the record of the grid around one of its events: the samples
// from a couple of minutes before to a few minutes after (Done when the
// after part is in; a record cut by a restart stays not done).
type GridTrace struct {
	ID         int64
	InverterID int64
	// EventID is the journal entry of the event (nil once pruned).
	EventID *int64
	Kind    EventType
	At      time.Time
	Samples []TraceSample
	Done    bool
}

// EnergyCounter names a lifetime energy counter of an inverter; the value is
// the history column that keeps it.
type EnergyCounter string

const (
	CounterGridImport       EnergyCounter = "grid_import_kwh"
	CounterGridExport       EnergyCounter = "grid_export_kwh"
	CounterLoad             EnergyCounter = "load_kwh"
	CounterPV               EnergyCounter = "pv_kwh"
	CounterBatteryCharge    EnergyCounter = "battery_charge_kwh"
	CounterBatteryDischarge EnergyCounter = "battery_discharge_kwh"
)

// EnergyCounters lists the counters in the order of the history columns.
var EnergyCounters = []EnergyCounter{
	CounterGridImport, CounterGridExport, CounterLoad, CounterPV, CounterBatteryCharge, CounterBatteryDischarge,
}

// InverterDay is the summary of one day of the home (its local date) for an
// inverter, kept for good while the minute history and the journal are
// pruned (InverterStateRepository.RollUpDay).
type InverterDay struct {
	InverterID int64
	// Day is the date (midnight UTC).
	Day time.Time
	// Samples is the number of history rows (minutes) behind the summary.
	Samples int
	// Energy is the energy of the day and Totals the lifetime counters at
	// its end, kWh; a counter the history did not have is missing.
	Energy map[EnergyCounter]float64
	Totals map[EnergyCounter]float64
	// Outages is the number of outages that began this day, OffGridMinutes
	// the time without the grid within the day and LongestOutageMinutes the
	// longest of the outages that began this day.
	Outages              int
	OffGridMinutes       int
	LongestOutageMinutes int
	// The grid's voltage and frequency while it was there and the battery's
	// voltage and temperature; nil when the history had none.
	GridVoltageMin, GridVoltageAvg, GridVoltageMax *float64
	// VoltageEpisodes is how many times the voltage left the norm that day
	// (the grid_voltage events of the journal).
	VoltageEpisodes                      int
	GridFrequencyMin, GridFrequencyMax   *float64
	BatteryVoltageMin, BatteryVoltageMax *float64
	BatteryTempMin, BatteryTempMax       *float64
	UpdatedAt                            time.Time
}

// GridOutage is one time without the grid, read from the journal the way
// the day summaries count it (InverterStateRepository.RollUpDay): it runs
// from a grid_lost to the next grid event, and the minute history of that
// span tells what the battery and the house did meanwhile. It lives as long
// as the journal and the history (HomeSettings.HistoryMonths).
type GridOutage struct {
	InverterID int64
	Began      time.Time
	// Ended is the next grid event, or now while the outage goes on.
	Ended time.Time
	// Ongoing tells that no grid event followed yet.
	Ongoing bool
	// Restored tells that a grid_restored ended it; false for one going on
	// and for one followed by another grid_lost (a missed return).
	Restored bool
	// SOCStart and SOCEnd are the battery's charge, %, when the grid went
	// and when it came back (from the events); nil when not known.
	SOCStart, SOCEnd *int
	// Samples is the number of history rows (minutes) within the outage;
	// SOCMin, LoadAvgW and LoadMaxW come from them and are nil without any.
	Samples            int
	SOCMin             *int
	LoadAvgW, LoadMaxW *int
	// VoltageBefore is the grid's voltage of the last minute with the grid
	// within 5 minutes before Began, VoltageAfter that of the first one
	// within 5 minutes after Ended (a return seen); nil when not known.
	VoltageBefore, VoltageAfter *float64
}

// VoltageQuery asks the minute history for the grid's voltage
// (InverterStateRepository.VoltageBuckets) in [From, To), grouped By "time"
// (buckets of Step from From), "day" (the local dates of Zone) or "hour"
// (the hours of the day across the range). ClockFrom and ClockTo ("HH:MM",
// local; "" for the whole day) keep only those times of every day, through
// midnight when ClockTo is earlier. Low and High bound the norm counted in
// VoltageBucket.Below and Above.
type VoltageQuery struct {
	From, To           time.Time
	Zone               string
	ClockFrom, ClockTo string
	By                 string
	Step               time.Duration
	Low, High          float64
}

// VoltageBucket is one group of minutes of the history.
type VoltageBucket struct {
	// Start is the start of the bucket ("time"), or the local date at
	// midnight UTC ("day"); Hour is the hour of the day ("hour").
	Start time.Time
	Hour  int
	// Days is the number of dates in the bucket, Rows its minutes, GridRows
	// those with the grid, WithExtremes those that keep the extremes of all
	// their samples (migration 00025; older ones have their last sample
	// only).
	Days, Rows, GridRows, WithExtremes int
	// Min, Avg and Max of the voltage with the grid, and when the lowest
	// and the highest were; nil without the grid.
	Min, Avg, Max *float64
	MinAt, MaxAt  *time.Time
	// Below and Above are the minutes below Low and above High.
	Below, Above int
}

// Minutes returns how long the outage lasted (lasts, when going on).
func (o *GridOutage) Minutes() int {
	return int(o.Ended.Sub(o.Began) / time.Minute)
}

// DeviceInfo is static information about an inverter.
type DeviceInfo struct {
	Serial      string
	Model       string
	RatedPowerW int
	Protocol    Protocol
	Host        string
	Port        int
	// LoggerSerial is set for Solarman devices.
	LoggerSerial uint32
}

// DiscoveredDevice is a candidate found by the network scanner.
type DiscoveredDevice struct {
	Host     string
	Port     int
	Protocol Protocol
	// LoggerSerial is filled when the Solarman UDP discovery answered.
	LoggerSerial uint32
	MAC          string
	// Info is non-nil when the scanner managed to read identification registers.
	Info *DeviceInfo
	// Error describes why identification failed (empty on success).
	Error string
}

// Address returns "host:port".
func (d DiscoveredDevice) Address() string {
	return d.Host + ":" + itoa(d.Port)
}

// Driver reads telemetry from a single inverter. Implementations are not
// required to be safe for concurrent use; the monitor serialises calls.
type Driver interface {
	// Read fetches one telemetry sample.
	Read(ctx context.Context) (*Telemetry, error)
	// Info reads static device information (serial, model, rated power).
	Info(ctx context.Context) (*DeviceInfo, error)
	// Close releases the underlying connection.
	Close() error
}

// DriverFactory opens a Driver for the configured inverter.
type DriverFactory func(ctx context.Context, inv *Inverter) (Driver, error)

// Scanner discovers inverters on the local network.
type Scanner interface {
	// Scan probes the configured subnets and returns every candidate found.
	// It blocks until the scan is complete or ctx is cancelled; callers that
	// must not block (Telegram handlers) run it in a goroutine.
	Scan(ctx context.Context) ([]DiscoveredDevice, error)
	// Probe identifies a single host:port (used for manual entry).
	Probe(ctx context.Context, host string, port int, protocol Protocol, loggerSerial uint32) (*DiscoveredDevice, error)
}

func itoa(i int) string {
	if i == 0 {
		return "0"
	}
	neg := i < 0
	if neg {
		i = -i
	}
	var b [20]byte
	n := len(b)
	for i > 0 {
		n--
		b[n] = byte('0' + i%10)
		i /= 10
	}
	if neg {
		n--
		b[n] = '-'
	}
	return string(b[n:])
}
