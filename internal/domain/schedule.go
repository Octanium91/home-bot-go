package domain

import (
	"context"
	"fmt"
	"math"
	"slices"
	"time"
)

// DeviceSchedule runs an action of a device at times of the home: its Kind
// and Spec say when, its Conditions whether (all of them, at the time). It
// runs with the rights of CreatedBy, checked at every run.
type DeviceSchedule struct {
	ID     int64
	HomeID int64
	// DeviceID is the id of the device's row (Device.ID).
	DeviceID int64
	Action   string
	Params   map[string]any
	Kind     string
	Spec     ScheduleSpec
	// Conditions must all hold when an occurrence is due, else it is
	// skipped.
	Conditions []ScheduleCondition
	Enabled    bool
	// PausedWhy tells why a schedule is not enabled (Paused*).
	PausedWhy string
	// Report is who hears of a run (ReportAll, ReportFailures).
	Report    string
	CreatedBy int64
	CreatedAt time.Time
	// UpdatedAt is when it was saved last: occurrences before it are not
	// its own.
	UpdatedAt time.Time
}

// The kinds of a schedule.
const (
	// KindWeekly runs at Times on the weekdays of Days.
	KindWeekly = "weekly"
	// KindOnce runs once on Date at Times[0].
	KindOnce = "once"
	// KindInterval runs every Every minutes from From to To (the times of
	// day, both included) on the weekdays of Days.
	KindInterval = "interval"
	// KindMonthly runs at Times on the MonthDays of every month.
	KindMonthly = "monthly"
	// KindSun runs at the sunrise or the sunset (Sun) plus Offset minutes
	// on the weekdays of Days, at the place of the home.
	KindSun = "sun"
)

// ScheduleSpec is when a schedule runs; which fields count depends on its
// kind. Times are minutes of the home's day (0..1439).
type ScheduleSpec struct {
	Days      int    `json:"days,omitempty"`
	Times     []int  `json:"times,omitempty"`
	Date      string `json:"date,omitempty"` // YYYY-MM-DD
	Every     int    `json:"every,omitempty"`
	From      int    `json:"from,omitempty"`
	To        int    `json:"to,omitempty"`
	MonthDays []int  `json:"month_days,omitempty"` // 1..31; LastDay
	Sun       string `json:"sun,omitempty"`        // Sunrise, Sunset
	Offset    int    `json:"offset,omitempty"`
}

// EveryDay is Days of a schedule run every day.
const EveryDay = 1<<7 - 1

// LastDay in MonthDays is the last day of a month.
const LastDay = -1

// Sunrise and Sunset are the moments of KindSun.
const (
	Sunrise = "sunrise"
	Sunset  = "sunset"
)

// The bounds of a schedule.
const (
	MaxSchedules     = 30
	MaxTimes         = 12
	MinEvery         = 15
	MaxEvery         = 12 * 60
	MaxSunOffset     = 180
	MaxConditions    = 3
	maxDailyInterval = 96
)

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

// ScheduleCondition is a condition of a schedule, checked when an
// occurrence is due.
type ScheduleCondition struct {
	// Kind is CondGrid (Value "on" / "off"), CondBatteryMin /
	// CondBatteryMax (Number, %), or CondState (State of the device is
	// Value).
	Kind   string `json:"kind"`
	Value  string `json:"value,omitempty"`
	Number int    `json:"number,omitempty"`
	State  string `json:"state,omitempty"`
}

// The kinds of a condition.
const (
	CondGrid       = "grid"
	CondBatteryMin = "battery_min"
	CondBatteryMax = "battery_max"
	CondState      = "state"
)

// SunFunc returns the sunrise and the sunset of a local day (given as its
// midnight UTC) at the place of the home; false where the sun does not
// rise or set that day, or the place is not known.
type SunFunc func(day time.Time) (rise, set time.Time, ok bool)

// Once reports whether the schedule runs once.
func (s *DeviceSchedule) Once() bool { return s.Kind == KindOnce }

// Validate checks the kind, the spec and the conditions, and puts the
// times in order.
func (s *DeviceSchedule) Validate() error {
	sp := &s.Spec
	bad := func(what string) error { return fmt.Errorf("%w: %s of a schedule", ErrValidation, what) }
	okTimes := func() bool {
		if len(sp.Times) == 0 || len(sp.Times) > MaxTimes {
			return false
		}
		slices.Sort(sp.Times)
		sp.Times = slices.Compact(sp.Times)
		return sp.Times[0] >= 0 && sp.Times[len(sp.Times)-1] < 24*60
	}
	okDays := sp.Days > 0 && sp.Days <= EveryDay
	switch s.Kind {
	case KindWeekly:
		if !okDays || !okTimes() {
			return bad("the days or the times")
		}
		*sp = ScheduleSpec{Days: sp.Days, Times: sp.Times}
	case KindOnce:
		if _, err := time.Parse(time.DateOnly, sp.Date); err != nil || !okTimes() || len(sp.Times) != 1 {
			return bad("the day or the time")
		}
		*sp = ScheduleSpec{Date: sp.Date, Times: sp.Times}
	case KindInterval:
		if !okDays || sp.Every < MinEvery || sp.Every > MaxEvery || sp.From < 0 || sp.To >= 24*60 || sp.To < sp.From ||
			(sp.To-sp.From)/sp.Every+1 > maxDailyInterval {
			return bad("the interval")
		}
		*sp = ScheduleSpec{Days: sp.Days, Every: sp.Every, From: sp.From, To: sp.To}
	case KindMonthly:
		if len(sp.MonthDays) == 0 || len(sp.MonthDays) > 31 || !okTimes() {
			return bad("the days of the month or the times")
		}
		slices.Sort(sp.MonthDays)
		sp.MonthDays = slices.Compact(sp.MonthDays)
		for _, d := range sp.MonthDays {
			if d != LastDay && (d < 1 || d > 31) {
				return bad("the days of the month")
			}
		}
		*sp = ScheduleSpec{MonthDays: sp.MonthDays, Times: sp.Times}
	case KindSun:
		if !okDays || sp.Sun != Sunrise && sp.Sun != Sunset || sp.Offset < -MaxSunOffset || sp.Offset > MaxSunOffset {
			return bad("the sun")
		}
		*sp = ScheduleSpec{Days: sp.Days, Sun: sp.Sun, Offset: sp.Offset}
	default:
		return bad("the kind")
	}
	if len(s.Conditions) > MaxConditions {
		return bad("the conditions")
	}
	for _, c := range s.Conditions {
		switch c.Kind {
		case CondGrid:
			if c.Value != "on" && c.Value != "off" {
				return bad("a condition")
			}
		case CondBatteryMin, CondBatteryMax:
			if c.Number < 0 || c.Number > 100 {
				return bad("a condition")
			}
		case CondState:
			if c.State == "" {
				return bad("a condition")
			}
		default:
			return bad("a condition")
		}
	}
	return nil
}

// atMinute is the moment of minute on the local day of day in loc.
func atMinute(day time.Time, minute int, loc *time.Location) time.Time {
	return time.Date(day.Year(), day.Month(), day.Day(), minute/60, minute%60, 0, 0, loc)
}

// minutesOn lists the times of the schedule on a local day (its midnight
// UTC), in order.
func (s *DeviceSchedule) minutesOn(day time.Time, sun SunFunc, loc *time.Location) []int {
	sp := &s.Spec
	onDay := sp.Days&(1<<int(day.Weekday())) != 0
	switch s.Kind {
	case KindWeekly:
		if onDay {
			return sp.Times
		}
	case KindOnce:
		if day.Format(time.DateOnly) == sp.Date {
			return sp.Times
		}
	case KindInterval:
		if !onDay || sp.Every <= 0 {
			return nil
		}
		var out []int
		for m := sp.From; m <= sp.To; m += sp.Every {
			out = append(out, m)
		}
		return out
	case KindMonthly:
		last := time.Date(day.Year(), day.Month()+1, 0, 0, 0, 0, 0, time.UTC).Day()
		for _, d := range sp.MonthDays {
			if d == day.Day() || d == LastDay && day.Day() == last {
				return sp.Times
			}
		}
	case KindSun:
		if !onDay || sun == nil {
			return nil
		}
		rise, set, ok := sun(day)
		if !ok {
			return nil
		}
		t := rise
		if sp.Sun == Sunset {
			t = set
		}
		l := t.In(loc).Add(time.Duration(sp.Offset) * time.Minute)
		if l.Year() != day.Year() || l.YearDay() != day.YearDay() {
			return nil // the offset leaves the day
		}
		return []int{l.Hour()*60 + l.Minute()}
	}
	return nil
}

// searchDays is how far Due and Next look: a monthly schedule on the 31st
// waits two months at most, one on the 29th of February longer (it is not
// found until its year comes near).
const searchDays = 62

// Due returns the latest occurrence at or before now (false: none within
// searchDays).
func (s *DeviceSchedule) Due(now time.Time, loc *time.Location, sun SunFunc) (time.Time, bool) {
	local := now.In(loc)
	for back := 0; back <= searchDays; back++ {
		d := local.AddDate(0, 0, -back)
		day := time.Date(d.Year(), d.Month(), d.Day(), 0, 0, 0, 0, time.UTC)
		times := s.minutesOn(day, sun, loc)
		for i := len(times) - 1; i >= 0; i-- {
			if t := atMinute(day, times[i], loc); !t.After(now) {
				return t, true
			}
		}
	}
	return time.Time{}, false
}

// Next returns the next occurrence after now (false: none within
// searchDays, a once schedule that has passed).
func (s *DeviceSchedule) Next(now time.Time, loc *time.Location, sun SunFunc) (time.Time, bool) {
	local := now.In(loc)
	for ahead := 0; ahead <= searchDays; ahead++ {
		d := local.AddDate(0, 0, ahead)
		day := time.Date(d.Year(), d.Month(), d.Day(), 0, 0, 0, 0, time.UTC)
		for _, m := range s.minutesOn(day, sun, loc) {
			if t := atMinute(day, m, loc); t.After(now) {
				return t, true
			}
		}
		if s.Once() && day.Format(time.DateOnly) >= s.Spec.Date {
			break
		}
	}
	return time.Time{}, false
}

// SunTimes returns the sunrise and the sunset of a day (y, m, d) at a
// place (degrees, east and north positive) in UTC, to about a minute (the
// NOAA approximation, the upper limb with refraction); false in a polar
// day or night.
func SunTimes(y int, m time.Month, d int, lat, lon float64) (rise, set time.Time, ok bool) {
	rad := math.Pi / 180
	noon := time.Date(y, m, d, 12, 0, 0, 0, time.UTC)
	n := float64(noon.YearDay())
	gamma := 2 * math.Pi / 365 * (n - 1)
	eqTime := 229.18 * (0.000075 + 0.001868*math.Cos(gamma) - 0.032077*math.Sin(gamma) -
		0.014615*math.Cos(2*gamma) - 0.040849*math.Sin(2*gamma))
	decl := 0.006918 - 0.399912*math.Cos(gamma) + 0.070257*math.Sin(gamma) - 0.006758*math.Cos(2*gamma) +
		0.000907*math.Sin(2*gamma) - 0.002697*math.Cos(3*gamma) + 0.00148*math.Sin(3*gamma)
	cosH := math.Cos(90.833*rad)/(math.Cos(lat*rad)*math.Cos(decl)) - math.Tan(lat*rad)*math.Tan(decl)
	if cosH < -1 || cosH > 1 {
		return time.Time{}, time.Time{}, false
	}
	ha := math.Acos(cosH) / rad
	midnight := time.Date(y, m, d, 0, 0, 0, 0, time.UTC)
	at := func(minutes float64) time.Time {
		return midnight.Add(time.Duration(math.Round(minutes*60)) * time.Second)
	}
	return at(720 - 4*(lon+ha) - eqTime), at(720 - 4*(lon-ha) - eqTime), true
}

// The statuses of a run of a schedule.
const (
	RunStarted  = "started"
	RunOK       = "ok"
	RunFailed   = "failed"
	RunNoAnswer = "no_answer"
	RunMissed   = "missed"
	RunUnknown  = "unknown"
	// RunSkipped: a condition did not hold; Text is the condition and its
	// value then (JSON, SkippedText).
	RunSkipped = "skipped"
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

// SkippedText is the Text of a skipped run: the condition that did not
// hold and its value then ("" unknown).
type SkippedText struct {
	Cond ScheduleCondition `json:"cond"`
	Now  string            `json:"now"`
}

// DeviceScheduleRepository keeps the schedules and their runs.
type DeviceScheduleRepository interface {
	Create(ctx context.Context, s *DeviceSchedule) error
	// Get returns a schedule of the home (ErrNotFound).
	Get(ctx context.Context, homeID, id int64) (*DeviceSchedule, error)
	// List returns the schedules of a home by device, then id.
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
