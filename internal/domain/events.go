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
	// EventGridVoltage: the grid's voltage left the norm
	// (MonitorConfig.VoltageLow..VoltageHigh) on two samples in a row, or
	// once far out of it; the details tell "low" or "high". Off by default
	// (EventType.OnByDefault).
	EventGridVoltage EventType = "grid_voltage"
	// EventGridVoltageNormal: the voltage stayed back in the norm for
	// MonitorConfig.VoltageCalm after it; the details tell how long it was
	// out and how far it went.
	EventGridVoltageNormal EventType = "grid_voltage_normal"
	// EventGridRelayOff: the inverter let go of the grid (its grid-connected
	// register went off) while the grid's voltage was still there: it found
	// the grid out of its own limits, and the house runs on the battery
	// although the bot still counts the grid as present. Off by default.
	EventGridRelayOff EventType = "grid_relay_off"
	// EventGridRelayOn: the inverter took the grid again; the details tell
	// how long after the grid came back or after it let go. Off by default.
	EventGridRelayOn EventType = "grid_relay_on"
	// EventGridTrace: a record of the grid around a grid event (GridTrace)
	// is complete; the details carry its summary (TraceSummary). Journaled
	// only, no toggle.
	EventGridTrace EventType = "grid_trace"
	// EventGridTracePaused: the frequent light reads of the records found
	// the logger too slow or failing and stopped until the bot restarts or
	// the records are turned on again; the records go on from the regular
	// reads. Journaled only, no toggle.
	EventGridTracePaused EventType = "grid_trace_paused"
	// EventOnBattery: the load is now served from the battery.
	EventOnBattery EventType = "on_battery"
	// EventBatteryLow: SOC dropped below Inverter.BatteryLowPct.
	EventBatteryLow EventType = "battery_low"
	// EventBatteryDrain: during an outage the battery delivered more than
	// MonitorConfig.DrainMinWatts on average over MonitorConfig.DrainWindow;
	// the alert projects when it runs empty. Sent once per discharge and once
	// more when the SOC falls below MonitorConfig.DrainLowSOC.
	EventBatteryDrain EventType = "battery_drain"
	// EventChargingStarted: the battery started charging below 100% after
	// it gave power (InverterState.Cycle); the inverter topping up a full
	// battery is not one.
	EventChargingStarted EventType = "charging_started"
	// EventBatteryFull: SOC reached 100% at the end of such a charge.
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
	// EventSolarFound: the inverter produced solar power for long enough to
	// count as one with panels (InverterState.Solar). Not an alert of its
	// own (no toggle): in ModeAuto it tells that the inverter counts as a
	// solar station from now on, otherwise it is journaled only.
	EventSolarFound EventType = "solar_found"
	// EventDeviceChanged: another inverter answers behind the same logger
	// (another serial): its data were taken over. Not an alert of its own
	// (no toggle): news to the owner.
	EventDeviceChanged EventType = "device_changed"
)

// SolarRoutine lists the events that a solar station journals only
// (Inverter.SolarStation): its battery charges and empties and its sun rises
// and sets every day. The battery low is routine only while the grid is
// there.
var SolarRoutine = []EventType{EventChargingStarted, EventBatteryFull, EventPVStarted, EventPVStopped, EventBatteryLow}

// AllEvents lists every event type in the order shown in settings menus: the
// triggers of the specification with the battery drain forecast next to the
// other battery alerts, then the offline / online connectivity alerts.
var AllEvents = []EventType{
	EventOverheat,
	EventGridLost,
	EventGridRestored,
	EventGridVoltage,
	EventGridVoltageNormal,
	EventGridRelayOff,
	EventGridRelayOn,
	EventOnBattery,
	EventBatteryLow,
	EventBatteryDrain,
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

// offByDefault are the alerts a home turns on itself: the voltage of the
// grid, which matters to some homes only and on a weak line would come
// every evening.
var offByDefault = map[EventType]bool{EventGridVoltage: true, EventGridVoltageNormal: true,
	EventGridRelayOff: true, EventGridRelayOn: true}

// OnByDefault reports whether the alert is on until the home switches it
// (a toggle without a stored row).
func (e EventType) OnByDefault() bool { return !offByDefault[e] }

// DefaultAlertSettings returns the toggle map used for a new inverter:
// every alert enabled except those off by default (EventType.OnByDefault).
func DefaultAlertSettings() map[EventType]bool {
	m := make(map[EventType]bool, len(AllEvents))
	for _, e := range AllEvents {
		m[e] = e.OnByDefault()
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
	// FailingSince is when the failed reads began (nil while it answers);
	// OfflineAlerted is set once the "offline" alert went out for them, so
	// that "online" follows only a told outage.
	FailingSince   *time.Time `json:"failing_since,omitempty"`
	OfflineAlerted bool       `json:"offline_alerted,omitempty"`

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
	// Solar is set once the inverter produced solar power (PV above
	// MonitorConfig.PVStartWatts) for MonitorConfig.SolarConfirm on end: it
	// has panels, which makes it a solar station in ModeAuto
	// (Inverter.SolarStation). SolarFrom is when the production that may
	// confirm it began.
	Solar     bool       `json:"solar,omitempty"`
	SolarFrom *time.Time `json:"solar_from,omitempty"`

	// Battery drain forecast. OffGridSince is when the grid was lost (nil
	// while it is present) and DrainWindow the battery use of the last
	// MonitorConfig.DrainWindow, one entry per minute. DrainAlerted is set
	// once the forecast went out for the current discharge, DrainLowAlerted
	// once its repeat below MonitorConfig.DrainLowSOC did; both are cleared
	// when the grid is back and the SOC reached MonitorConfig.DrainRearmSOC.
	// DrainOverSince is when the average of the window went above
	// MonitorConfig.DrainMinWatts (nil while it is not): the forecast waits
	// MonitorConfig.DrainSettle from then, so the load it tells is the
	// house's pace and not the average a hair above the limit.
	OffGridSince    *time.Time    `json:"off_grid_since,omitempty"`
	DrainOverSince  *time.Time    `json:"drain_over_since,omitempty"`
	DrainWindow     []DrainSample `json:"drain_window,omitempty"`
	DrainAlerted    bool          `json:"drain_alerted"`
	DrainLowAlerted bool          `json:"drain_low_alerted"`

	// Counters are the last accepted readings of the lifetime energy
	// counters (Telemetry.Energy): a reading that disagrees with them is a
	// glitch kept out of the history.
	Counters map[EnergyCounter]CounterBase `json:"counters,omitempty"`

	// Cycle is where the battery is in a cycle of giving power, charging and
	// getting full: the charging and the full battery are told within one
	// only, never for the inverter topping up a battery it keeps full.
	// ChargingSince is when the charge of the cycle began (nil outside
	// CycleCharging): the full battery tells how long it took.
	Cycle         BatteryCycle `json:"cycle,omitempty"`
	ChargingSince *time.Time   `json:"charging_since,omitempty"`

	// The voltage of the grid (MonitorConfig.Voltage*). GridBackAt is when
	// the grid came back (its first minute is not judged: the voltage
	// settles). VoltageOutCount counts the samples out of the norm in a row
	// before an episode opens; VoltageOut is an episode going on, since
	// VoltageSince, with the extremes VoltageMin / VoltageMax, and
	// VoltageCalmSince when the voltage came back within the norm (minus
	// the hysteresis). VoltageBefore is the last voltage within the norm,
	// for the alert. VoltageToldAt is when the last episode that was
	// not quiet opened: another within MonitorConfig.VoltageAlertEvery is
	// journaled only (VoltageQuiet), and so is its end.
	GridBackAt       *time.Time `json:"grid_back_at,omitempty"`
	VoltageOutCount  int        `json:"voltage_out_count,omitempty"`
	VoltageOut       bool       `json:"voltage_out,omitempty"`
	VoltageSince     *time.Time `json:"voltage_since,omitempty"`
	VoltageMin       float64    `json:"voltage_min,omitempty"`
	VoltageMax       float64    `json:"voltage_max,omitempty"`
	VoltageCalmSince *time.Time `json:"voltage_calm_since,omitempty"`
	VoltageBefore    float64    `json:"voltage_before,omitempty"`
	VoltageToldAt    *time.Time `json:"voltage_told_at,omitempty"`
	VoltageQuiet     bool       `json:"voltage_quiet,omitempty"`
	// MinuteVoltageMin and MinuteVoltageMax are the extremes of the grid's
	// voltage since the last history row (all the samples of the minute, not
	// only the one written); the row takes them and they start anew.
	MinuteVoltageMin float64 `json:"minute_voltage_min,omitempty"`
	MinuteVoltageMax float64 `json:"minute_voltage_max,omitempty"`
	// RelayKnown tells that the inverter reports whether it holds the grid
	// (Telemetry.Relay); RelayOn is the last report and RelayOffAt when it
	// let go of the grid with the voltage there (EventGridRelayOff).
	RelayKnown bool       `json:"relay_known,omitempty"`
	RelayOn    bool       `json:"relay_on,omitempty"`
	RelayOffAt *time.Time `json:"relay_off_at,omitempty"`
	// TracePaused tells that the frequent reads of the records stopped
	// (EventGridTracePaused); a restart of the poller starts them again.
	TracePaused bool `json:"trace_paused,omitempty"`

	// LastHistoryAt is when the last down-sampled telemetry row was written.
	LastHistoryAt *time.Time `json:"last_history_at,omitempty"`

	UpdatedAt time.Time `json:"updated_at"`
}

// DrainSample is one minute of battery use while the grid is absent.
type DrainSample struct {
	// At is the time of the first reading of the minute, SOC the state of
	// charge it reported.
	At  time.Time `json:"at"`
	SOC int       `json:"soc"`
	// Wh is the energy drawn from the battery and Secs the time the readings
	// of the minute cover.
	Wh   float64 `json:"wh"`
	Secs float64 `json:"secs"`
}

// CounterBase is the last accepted reading of an energy counter
// (InverterState.Counters).
type CounterBase struct {
	KWh float64   `json:"kwh"`
	At  time.Time `json:"at"`
	// Off is when the readings started to disagree with KWh; nil while they
	// agree.
	Off *time.Time `json:"off,omitempty"`
}

// BatteryCycle is the step of a battery cycle (InverterState.Cycle).
type BatteryCycle string

const (
	// CycleIdle: the battery is full, or has not given power since it was.
	CycleIdle BatteryCycle = ""
	// CycleDischarged: the battery gave power since it was last full.
	CycleDischarged BatteryCycle = "discharged"
	// CycleCharging: it charges after that, and the start was told.
	CycleCharging BatteryCycle = "charging"
)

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
	// SolarConfirm is how long PV must stay above PVStartWatts before the
	// inverter counts as one with panels (InverterState.Solar): a lone
	// reading is not enough.
	SolarConfirm time.Duration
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
	// DrainWindow is how long an outage must last, and the span the battery
	// discharge is averaged over, before the drain forecast is considered.
	DrainWindow time.Duration
	// DrainMinWatts is the average battery discharge above which the drain
	// forecast is sent.
	DrainMinWatts int
	// DrainRearmSOC is the SOC the battery must reach with the grid back
	// before another drain forecast can be sent.
	DrainRearmSOC int
	// DrainLowSOC is the SOC below which the drain forecast is repeated once.
	DrainLowSOC int
	// DrainSettle is how long the average must stay above DrainMinWatts
	// after it crossed it before the forecast goes out, and the span of
	// the power it tells (the house's pace then, not the window's mean).
	DrainSettle time.Duration
	// OfflineAfterErrors is how many consecutive read failures mark offline.
	OfflineAfterErrors int
	// OfflineAlertAfter is how long an inverter must not answer before the
	// "offline" alert goes out (it is marked offline earlier, for the
	// status): a logger on a flaky Wi-Fi drops out for seconds.
	OfflineAlertAfter time.Duration
	// HistoryInterval is the down-sampling interval for inverter_telemetry rows.
	HistoryInterval time.Duration
	// VoltageLow and VoltageHigh bound the norm of the grid's voltage, V
	// (230 V ± 10 %, EN 50160); VoltageFar is how far beyond them one
	// sample opens an episode at once (otherwise two in a row do).
	// VoltageHysteresis is how far within the norm it must come back,
	// VoltageCalm for how long, before the episode ends. VoltageSettle is
	// how long after the grid came back the voltage is not judged.
	// VoltageAlertEvery is the least time between two episodes told.
	VoltageLow        float64
	VoltageHigh       float64
	VoltageFar        float64
	VoltageHysteresis float64
	VoltageCalm       time.Duration
	VoltageSettle     time.Duration
	VoltageAlertEvery time.Duration
	// The records of the grid around its events (Inverter.GridTrace):
	// TraceEvery is the least time between two light reads, TraceBefore
	// and TraceAfter the time a record keeps before and after its event,
	// TracePause the first wait after a light read failed (doubling).
	TraceEvery, TraceBefore, TraceAfter, TracePause time.Duration
}

// DefaultMonitorConfig returns sensible defaults.
func DefaultMonitorConfig() MonitorConfig {
	return MonitorConfig{
		PollInterval:            10 * time.Second,
		ProlongedDuration:       2 * time.Minute,
		PVStartWatts:            50,
		PVStopDebounce:          10 * time.Minute,
		SolarConfirm:            10 * time.Minute,
		BatteryLowHysteresisPct: 5,
		OverheatHysteresisC:     5,
		FullLoadRatio:           0.9,
		FullLoadHysteresisRatio: 0.1,
		DrainWindow:             30 * time.Minute,
		DrainMinWatts:           1000,
		DrainRearmSOC:           90,
		DrainLowSOC:             50,
		DrainSettle:             5 * time.Minute,
		OfflineAfterErrors:      3,
		OfflineAlertAfter:       5 * time.Minute,
		HistoryInterval:         time.Minute,
		VoltageLow:              207,
		VoltageHigh:             253,
		VoltageFar:              12,
		VoltageHysteresis:       3,
		VoltageCalm:             2 * time.Minute,
		VoltageSettle:           30 * time.Second,
		TraceEvery:              2 * time.Second,
		TraceBefore:             2 * time.Minute,
		TraceAfter:              3 * time.Minute,
		TracePause:              30 * time.Second,
		VoltageAlertEvery:       30 * time.Minute,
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
	if c.SolarConfirm <= 0 {
		c.SolarConfirm = d.SolarConfirm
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
	if c.DrainWindow <= 0 {
		c.DrainWindow = d.DrainWindow
	}
	if c.DrainMinWatts <= 0 {
		c.DrainMinWatts = d.DrainMinWatts
	}
	if c.DrainRearmSOC <= 0 {
		c.DrainRearmSOC = d.DrainRearmSOC
	}
	if c.DrainSettle <= 0 {
		c.DrainSettle = d.DrainSettle
	}
	if c.DrainLowSOC <= 0 {
		c.DrainLowSOC = d.DrainLowSOC
	}
	if c.OfflineAfterErrors <= 0 {
		c.OfflineAfterErrors = d.OfflineAfterErrors
	}
	if c.OfflineAlertAfter <= 0 {
		c.OfflineAlertAfter = d.OfflineAlertAfter
	}
	if c.HistoryInterval <= 0 {
		c.HistoryInterval = d.HistoryInterval
	}
	if c.VoltageLow <= 0 {
		c.VoltageLow = d.VoltageLow
	}
	if c.VoltageHigh <= 0 {
		c.VoltageHigh = d.VoltageHigh
	}
	if c.VoltageFar <= 0 {
		c.VoltageFar = d.VoltageFar
	}
	if c.VoltageHysteresis <= 0 {
		c.VoltageHysteresis = d.VoltageHysteresis
	}
	if c.VoltageCalm <= 0 {
		c.VoltageCalm = d.VoltageCalm
	}
	if c.VoltageSettle <= 0 {
		c.VoltageSettle = d.VoltageSettle
	}
	if c.VoltageAlertEvery <= 0 {
		c.VoltageAlertEvery = d.VoltageAlertEvery
	}
	if c.TraceEvery <= 0 {
		c.TraceEvery = d.TraceEvery
	}
	if c.TraceBefore <= 0 {
		c.TraceBefore = d.TraceBefore
	}
	if c.TraceAfter <= 0 {
		c.TraceAfter = d.TraceAfter
	}
	if c.TracePause <= 0 {
		c.TracePause = d.TracePause
	}
	return c
}
