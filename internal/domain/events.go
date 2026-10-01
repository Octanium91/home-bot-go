package domain

import "time"

// EventType is a monitored inverter condition that can trigger a notification.
type EventType string

const (
	// EventOverheat: temperature stayed above Inverter.OverheatTempC for longer
	// than the prolonged-condition duration (2 min by default).
	EventOverheat EventType = "overheat"
	// EventGridLost: mains supply disappeared.
	EventGridLost EventType = "grid_lost"
	// EventGridRestored: mains supply came back.
	EventGridRestored EventType = "grid_restored"
	// EventOnBattery: the load is now served from the battery.
	EventOnBattery EventType = "on_battery"
	// EventBatteryLow: SOC dropped below Inverter.BatteryLowPct.
	EventBatteryLow EventType = "battery_low"
	// EventChargingStarted: battery started charging.
	EventChargingStarted EventType = "charging_started"
	// EventBatteryFull: SOC reached 100%.
	EventBatteryFull EventType = "battery_full"
	// EventGeneratorStarted: generator input became active.
	EventGeneratorStarted EventType = "generator_started"
	// EventFullLoad: the inverter's own output stayed at >= FullLoadRatio (90%)
	// of the nominal power for longer than the prolonged-condition duration.
	// Power the grid passes through to the load (bypass) does not count.
	EventFullLoad EventType = "full_load"
	// EventPVStarted: solar panels started producing (morning).
	EventPVStarted EventType = "pv_started"
	// EventPVStopped: solar panels stopped producing (evening).
	EventPVStopped EventType = "pv_stopped"
	// EventOffline: the inverter stopped answering.
	EventOffline EventType = "offline"
	// EventOnline: the inverter is reachable again.
	EventOnline EventType = "online"
)

// AllEvents lists every event type in the order shown in settings menus.
// The first eleven are the triggers required by the specification; offline /
// online are additional connectivity alerts.
var AllEvents = []EventType{
	EventOverheat,
	EventGridLost,
	EventGridRestored,
	EventOnBattery,
	EventBatteryLow,
	EventChargingStarted,
	EventBatteryFull,
	EventGeneratorStarted,
	EventFullLoad,
	EventPVStarted,
	EventPVStopped,
	EventOffline,
	EventOnline,
}

// Valid reports whether e is a known event type.
func (e EventType) Valid() bool {
	for _, x := range AllEvents {
		if x == e {
			return true
		}
	}
	return false
}

// DefaultAlertSettings returns the toggle map used for a new inverter: every
// alert enabled.
func DefaultAlertSettings() map[EventType]bool {
	m := make(map[EventType]bool, len(AllEvents))
	for _, e := range AllEvents {
		m[e] = true
	}
	return m
}

// InverterEvent is a detected event persisted for history.
type InverterEvent struct {
	ID         int64
	InverterID int64
	Type       EventType
	OccurredAt time.Time
	// Details carries the values that triggered the event (soc, temp, ...).
	Details  map[string]any
	Notified bool
}

// InverterState is the persisted state of the telemetry FSM for one inverter.
// It is serialised to JSON in the inverter_state table so that the
// "condition lasted > N minutes" timers survive restarts.
type InverterState struct {
	InverterID int64 `json:"inverter_id"`

	// Initialized is false until the first successful sample; edge events
	// are suppressed on the very first sample to avoid a burst of alerts.
	Initialized bool `json:"initialized"`

	Online            bool       `json:"online"`
	LastSeenAt        *time.Time `json:"last_seen_at,omitempty"`
	LastError         string     `json:"last_error,omitempty"`
	ConsecutiveErrors int        `json:"consecutive_errors"`

	// Last is the most recent telemetry sample.
	Last *Telemetry `json:"last,omitempty"`

	// Derived booleans (level states) used for edge detection.
	GridPresent      bool `json:"grid_present"`
	OnBattery        bool `json:"on_battery"`
	BatteryLow       bool `json:"battery_low"`
	Charging         bool `json:"charging"`
	BatteryFull      bool `json:"battery_full"`
	GeneratorRunning bool `json:"generator_running"`
	PVProducing      bool `json:"pv_producing"`

	// Prolonged-condition timers.
	OverheatSince   *time.Time `json:"overheat_since,omitempty"`
	OverheatAlerted bool       `json:"overheat_alerted"`
	FullLoadSince   *time.Time `json:"full_load_since,omitempty"`
	FullLoadAlerted bool       `json:"full_load_alerted"`
	// PVStoppedSince debounces the "panels stopped" event (clouds).
	PVStoppedSince *time.Time `json:"pv_stopped_since,omitempty"`

	// LastHistoryAt is when the last down-sampled telemetry row was written.
	LastHistoryAt *time.Time `json:"last_history_at,omitempty"`

	UpdatedAt time.Time `json:"updated_at"`
}

// MonitorConfig tunes the telemetry FSM. Zero values are replaced by defaults
// (see DefaultMonitorConfig).
type MonitorConfig struct {
	// PollInterval is how often each inverter is read.
	PollInterval time.Duration
	// ProlongedDuration is how long overheat / full-load must persist.
	ProlongedDuration time.Duration
	// PVStartWatts is the PV power above which panels count as producing.
	PVStartWatts int
	// PVStopDebounce is how long PV must stay below PVStartWatts before
	// "stopped" fires.
	PVStopDebounce time.Duration
	// BatteryLowHysteresisPct is added to the threshold before "battery low"
	// can re-arm.
	BatteryLowHysteresisPct int
	// OverheatHysteresisC is subtracted from the threshold before overheat re-arms.
	OverheatHysteresisC float64
	// FullLoadRatio is the fraction of nominal power from which the inverter
	// output counts as full load.
	FullLoadRatio float64
	// FullLoadHysteresisRatio is subtracted from FullLoadRatio before the
	// full-load alert re-arms.
	FullLoadHysteresisRatio float64
	// OfflineAfterErrors is how many consecutive read failures mark offline.
	OfflineAfterErrors int
	// HistoryInterval is the down-sampling interval for inverter_telemetry rows.
	HistoryInterval time.Duration
}

// DefaultMonitorConfig returns sensible defaults.
func DefaultMonitorConfig() MonitorConfig {
	return MonitorConfig{
		PollInterval:            10 * time.Second,
		ProlongedDuration:       2 * time.Minute,
		PVStartWatts:            50,
		PVStopDebounce:          10 * time.Minute,
		BatteryLowHysteresisPct: 5,
		OverheatHysteresisC:     5,
		FullLoadRatio:           0.9,
		FullLoadHysteresisRatio: 0.1,
		OfflineAfterErrors:      3,
		HistoryInterval:         time.Minute,
	}
}

// WithDefaults fills zero fields from DefaultMonitorConfig.
func (c MonitorConfig) WithDefaults() MonitorConfig {
	d := DefaultMonitorConfig()
	if c.PollInterval <= 0 {
		c.PollInterval = d.PollInterval
	}
	if c.ProlongedDuration <= 0 {
		c.ProlongedDuration = d.ProlongedDuration
	}
	if c.PVStartWatts <= 0 {
		c.PVStartWatts = d.PVStartWatts
	}
	if c.PVStopDebounce <= 0 {
		c.PVStopDebounce = d.PVStopDebounce
	}
	if c.BatteryLowHysteresisPct <= 0 {
		c.BatteryLowHysteresisPct = d.BatteryLowHysteresisPct
	}
	if c.OverheatHysteresisC <= 0 {
		c.OverheatHysteresisC = d.OverheatHysteresisC
	}
	if c.FullLoadRatio <= 0 {
		c.FullLoadRatio = d.FullLoadRatio
	}
	if c.FullLoadHysteresisRatio <= 0 {
		c.FullLoadHysteresisRatio = d.FullLoadHysteresisRatio
	}
	if c.OfflineAfterErrors <= 0 {
		c.OfflineAfterErrors = d.OfflineAfterErrors
	}
	if c.HistoryInterval <= 0 {
		c.HistoryInterval = d.HistoryInterval
	}
	return c
}
