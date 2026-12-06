package domain

import (
	"context"
	"time"
)

// Device is a device of the home talking to the bot over MQTT (an ESP
// board, a Raspberry Pi; internal/devices, docs/DEVICES.md). Manifest and
// State are its last messages as it sent them (JSON), nil until it sent
// them.
type Device struct {
	ID     int64
	HomeID int64
	// DeviceID is the id in the topics ("gate-1").
	DeviceID string
	// Key signs the messages: the plain base64 key (the repository seals it).
	Key        string
	Manifest   []byte
	ManifestAt time.Time
	State      []byte
	StateAt    time.Time
	Online     bool
	StatusAt   time.Time
	// Helpers are the actions helpers may use (the owner may use all).
	Helpers   []string
	CreatedBy int64
	CreatedAt time.Time
}

// DeviceRepository keeps the devices.
type DeviceRepository interface {
	// Create inserts d and sets its ID and CreatedAt; a device id taken
	// already is ErrValidation.
	Create(ctx context.Context, d *Device) error
	// ListAll returns every device of every home.
	ListAll(ctx context.Context) ([]*Device, error)
	// SetKey stores another key.
	SetKey(ctx context.Context, id int64, key string) error
	SetManifest(ctx context.Context, id int64, manifest []byte, at time.Time) error
	SetState(ctx context.Context, id int64, state []byte, at time.Time) error
	SetOnline(ctx context.Context, id int64, online bool, at time.Time) error
	SetHelpers(ctx context.Context, id int64, actions []string) error
	// Delete removes the device of the home (ErrNotFound when none).
	Delete(ctx context.Context, homeID, id int64) error
}

// DeviceSchedule runs an action of a device at a time of the home: every
// chosen weekday at Minute, or once on OnDate at Minute (Days 0). It runs
// with the rights of CreatedBy, checked at every run.
type DeviceSchedule struct {
	ID     int64
	HomeID int64
	// DeviceID is the id of the device's row (Device.ID).
	DeviceID int64
	Action   string
	Params   map[string]any
	// Days is a bit per weekday (1 << time.Weekday); 0 is once.
	Days int
	// Minute is the time of day of the home, 0..1439.
	Minute int
	// OnDate is the local day of a schedule run once (midnight UTC of it).
	OnDate  time.Time
	Enabled bool
	// PausedWhy tells why a schedule is not enabled (ScheduleBy*).
	PausedWhy string
	// Report is who hears of a run (ReportAll, ReportFailures).
	Report    string
	CreatedBy int64
	CreatedAt time.Time
	// UpdatedAt is when it was saved last: occurrences before it are not
	// its own.
	UpdatedAt time.Time
}

// EveryDay is Days of a schedule run every day.
const EveryDay = 1<<7 - 1

// Why a schedule is paused.
const (
	PausedByUser     = "user"
	PausedDone       = "done"
	PausedNoAction   = "action_gone"
	PausedParams     = "params"
	PausedNotAllowed = "not_allowed"
)

// Who hears of a run: the creator of every one, or only of the failures.
const (
	ReportAll      = "all"
	ReportFailures = "failures"
)

// MaxSchedules bounds the schedules of a home.
const MaxSchedules = 30

// Once reports whether the schedule runs once.
func (s *DeviceSchedule) Once() bool { return s.Days == 0 }

// at is the moment of minute on the local day of day in loc.
func atMinute(day time.Time, minute int, loc *time.Location) time.Time {
	return time.Date(day.Year(), day.Month(), day.Day(), minute/60, minute%60, 0, 0, loc)
}

// Due returns the latest occurrence at or before now (false: none, a once
// schedule still ahead).
func (s *DeviceSchedule) Due(now time.Time, loc *time.Location) (time.Time, bool) {
	local := now.In(loc)
	if s.Once() {
		t := atMinute(s.OnDate, s.Minute, loc)
		return t, !t.After(now)
	}
	for back := 0; back <= 7; back++ {
		day := local.AddDate(0, 0, -back)
		if s.Days&(1<<int(day.Weekday())) == 0 {
			continue
		}
		if t := atMinute(day, s.Minute, loc); !t.After(now) {
			return t, true
		}
	}
	return time.Time{}, false
}

// Next returns the next occurrence after now (false: none, a once schedule
// that has passed, or no days).
func (s *DeviceSchedule) Next(now time.Time, loc *time.Location) (time.Time, bool) {
	local := now.In(loc)
	if s.Once() {
		t := atMinute(s.OnDate, s.Minute, loc)
		return t, t.After(now)
	}
	for ahead := 0; ahead <= 7; ahead++ {
		day := local.AddDate(0, 0, ahead)
		if s.Days&(1<<int(day.Weekday())) == 0 {
			continue
		}
		if t := atMinute(day, s.Minute, loc); t.After(now) {
			return t, true
		}
	}
	return time.Time{}, false
}

// The statuses of a run of a schedule.
const (
	RunStarted  = "started"
	RunOK       = "ok"
	RunFailed   = "failed"
	RunNoAnswer = "no_answer"
	RunMissed   = "missed"
	RunUnknown  = "unknown"
)

// ScheduleRun is one occurrence of a schedule: claimed before the command
// goes out, so that it never goes out twice.
type ScheduleRun struct {
	ScheduleID int64
	HomeID     int64
	DueAt      time.Time
	Status     string
	Text       string
	At         time.Time
}

// DeviceScheduleRepository keeps the schedules and their runs.
type DeviceScheduleRepository interface {
	Create(ctx context.Context, s *DeviceSchedule) error
	// Get returns a schedule of the home (ErrNotFound).
	Get(ctx context.Context, homeID, id int64) (*DeviceSchedule, error)
	// List returns the schedules of a home by device, then time.
	List(ctx context.Context, homeID int64) ([]*DeviceSchedule, error)
	// ListEnabled returns the enabled schedules of every home.
	ListEnabled(ctx context.Context) ([]*DeviceSchedule, error)
	// Update stores everything but the ids and CreatedAt.
	Update(ctx context.Context, s *DeviceSchedule) error
	Delete(ctx context.Context, homeID, id int64) error
	// Stop disables a schedule with why, unless it was saved after
	// updatedAt (somebody changed it meanwhile); false then.
	Stop(ctx context.Context, id int64, why string, updatedAt time.Time) (bool, error)
	// SetReport sets only the report of a schedule.
	SetReport(ctx context.Context, homeID, id int64, report string) error
	// Claim records the occurrence due with status unless it is recorded
	// already; false when it was.
	Claim(ctx context.Context, scheduleID int64, due time.Time, status string, at time.Time) (bool, error)
	// Prune deletes the runs due before.
	Prune(ctx context.Context, before time.Time) error
	// Finish sets the outcome of a claimed occurrence.
	Finish(ctx context.Context, scheduleID int64, due time.Time, status, text string) error
	// Started returns the occurrences claimed before and never finished
	// (the bot stopped while one ran, or its outcome was not stored).
	Started(ctx context.Context, before time.Time) ([]*ScheduleRun, error)
	// LastRuns returns the last run of each schedule of the home.
	LastRuns(ctx context.Context, homeID int64) (map[int64]*ScheduleRun, error)
}
