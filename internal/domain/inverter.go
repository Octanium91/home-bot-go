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

	Enabled    bool
	CreatedAt  time.Time
	UpdatedAt  time.Time
	LastSeenAt *time.Time
}

// Address returns "host:port".
func (i *Inverter) Address() string {
	return i.Host + ":" + itoa(i.Port)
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
	GridPowerW  int     `json:"grid_power_w"`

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

	// Raw keeps decoded register values by name for debugging / status output.
	Raw map[string]float64 `json:"raw,omitempty"`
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
