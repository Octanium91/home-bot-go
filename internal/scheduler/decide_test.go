package scheduler

import (
	"reflect"
	"testing"
	"time"

	"github.com/Octanium91/home-bot-go/internal/domain"
)

// kyiv loads Europe/Kyiv; tests are skipped if the zone database is missing.
func kyiv(t *testing.T) *time.Location {
	t.Helper()
	loc, err := time.LoadLocation("Europe/Kyiv")
	if err != nil {
		t.Skipf("Europe/Kyiv not available: %v", err)
	}
	return loc
}

// day is a helper for local midnight dates.
func day(loc *time.Location, y int, m time.Month, d int) time.Time {
	return time.Date(y, m, d, 0, 0, 0, 0, loc)
}

func TestRentStages(t *testing.T) {
	loc := kyiv(t)
	sept := domain.Period{Year: 2026, Month: time.September}
	oct := domain.Period{Year: 2026, Month: time.October}
	mar := domain.Period{Year: 2026, Month: time.March}

	tests := []struct {
		name     string
		rentDay  int
		remind   int
		today    time.Time
		period   domain.Period
		wantList []domain.ReminderStage
	}{
		{
			name:    "before crossing month boundary: due Sep 1, remind 3 -> Aug 29",
			rentDay: 1, remind: 3,
			today: day(loc, 2026, time.August, 29), period: sept,
			wantList: []domain.ReminderStage{domain.StageBefore},
		},
		{
			name:    "before crossing Feb boundary in a non-leap year: due Mar 1 -> Feb 26",
			rentDay: 1, remind: 3,
			today: day(loc, 2026, time.February, 26), period: mar,
			wantList: []domain.ReminderStage{domain.StageBefore},
		},
		{
			name:    "one day before the boundary is not the reminder day",
			rentDay: 1, remind: 3,
			today: day(loc, 2026, time.August, 28), period: sept,
			wantList: nil,
		},
		{
			name:    "due on the 1st",
			rentDay: 1, remind: 3,
			today: day(loc, 2026, time.September, 1), period: sept,
			wantList: []domain.ReminderStage{domain.StageDue},
		},
		{
			name:    "day 31 clamps to the 30th in September: due",
			rentDay: 31, remind: 3,
			today: day(loc, 2026, time.September, 30), period: sept,
			wantList: []domain.ReminderStage{domain.StageDue},
		},
		{
			name:    "day 31 clamps to the 30th in September: before is the 27th",
			rentDay: 31, remind: 3,
			today: day(loc, 2026, time.September, 27), period: sept,
			wantList: []domain.ReminderStage{domain.StageBefore},
		},
		{
			name:    "day 31 in October stays the 31st",
			rentDay: 31, remind: 3,
			today: day(loc, 2026, time.October, 31), period: oct,
			wantList: []domain.ReminderStage{domain.StageDue},
		},
		{
			name:    "overdue by one day",
			rentDay: 1, remind: 3,
			today: day(loc, 2026, time.September, 2), period: sept,
			wantList: []domain.ReminderStage{domain.OverdueStage(day(loc, 2026, time.September, 2))},
		},
		{
			name:    "overdue by many days is still keyed by today",
			rentDay: 1, remind: 3,
			today: day(loc, 2026, time.September, 20), period: sept,
			wantList: []domain.ReminderStage{domain.ReminderStage("overdue:2026-09-20")},
		},
		{
			name:    "remind days 0 disables the before stage",
			rentDay: 10, remind: 0,
			today: day(loc, 2026, time.September, 10), period: sept,
			wantList: []domain.ReminderStage{domain.StageDue},
		},
		{
			name:    "well before the reminder window: nothing",
			rentDay: 15, remind: 3,
			today: day(loc, 2026, time.September, 1), period: sept,
			wantList: nil,
		},
		{
			name:    "next period far in the future: nothing",
			rentDay: 15, remind: 3,
			today: day(loc, 2026, time.September, 1), period: oct,
			wantList: nil,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			settings := &domain.HomeSettings{RentDay: tc.rentDay, RentRemindDays: tc.remind}
			got := rentStages(settings, loc, tc.today, tc.period)
			if !reflect.DeepEqual(got, tc.wantList) {
				t.Errorf("rentStages() = %v, want %v", got, tc.wantList)
			}
		})
	}
}

func TestMeterStages(t *testing.T) {
	loc := kyiv(t)
	sept := domain.Period{Year: 2026, Month: time.September}
	feb := domain.Period{Year: 2028, Month: time.February} // leap year

	tests := []struct {
		name     string
		meterDay int
		remind   int
		today    time.Time
		period   domain.Period
		wantList []domain.ReminderStage
	}{
		{
			name:     "last day of month: before is 3 days earlier",
			meterDay: 31, remind: 3,
			today: day(loc, 2026, time.September, 27), period: sept,
			wantList: []domain.ReminderStage{domain.StageBefore},
		},
		{
			name:     "last day of month: due on the 30th",
			meterDay: 31, remind: 3,
			today: day(loc, 2026, time.September, 30), period: sept,
			wantList: []domain.ReminderStage{domain.StageDue},
		},
		{
			name:     "meters never go overdue",
			meterDay: 31, remind: 3,
			today: day(loc, 2026, time.October, 1), period: sept,
			wantList: nil,
		},
		{
			name:     "leap February clamps 31 to the 29th",
			meterDay: 31, remind: 3,
			today: day(loc, 2028, time.February, 29), period: feb,
			wantList: []domain.ReminderStage{domain.StageDue},
		},
		{
			name:     "leap February: before is the 26th",
			meterDay: 31, remind: 3,
			today: day(loc, 2028, time.February, 26), period: feb,
			wantList: []domain.ReminderStage{domain.StageBefore},
		},
		{
			name:     "remind days 0: only the due stage exists",
			meterDay: 25, remind: 0,
			today: day(loc, 2026, time.September, 22), period: sept,
			wantList: nil,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			settings := &domain.HomeSettings{MeterDay: tc.meterDay, MeterRemindDays: tc.remind}
			got := meterStages(settings, loc, tc.today, tc.period)
			if !reflect.DeepEqual(got, tc.wantList) {
				t.Errorf("meterStages() = %v, want %v", got, tc.wantList)
			}
		})
	}
}

func TestDaysBetween(t *testing.T) {
	loc := kyiv(t)
	tests := []struct {
		name string
		a, b time.Time
		want int
	}{
		{"same day", day(loc, 2026, time.September, 1), day(loc, 2026, time.September, 1), 0},
		{"next day", day(loc, 2026, time.September, 1), day(loc, 2026, time.September, 2), 1},
		{"previous day", day(loc, 2026, time.September, 2), day(loc, 2026, time.September, 1), -1},
		{"across month", day(loc, 2026, time.August, 31), day(loc, 2026, time.September, 3), 3},
		// Europe/Kyiv leaves DST on the last Sunday of October (2026-10-25):
		// that day has 25 hours, which must still count as exactly one day.
		{"across DST end", day(loc, 2026, time.October, 24), day(loc, 2026, time.October, 26), 2},
		// DST starts on 2026-03-29 (a 23-hour day).
		{"across DST start", day(loc, 2026, time.March, 28), day(loc, 2026, time.March, 30), 2},
		{"across year", day(loc, 2026, time.December, 30), day(loc, 2027, time.January, 2), 3},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := daysBetween(tc.a, tc.b); got != tc.want {
				t.Errorf("daysBetween() = %d, want %d", got, tc.want)
			}
		})
	}
}

func TestDateOf(t *testing.T) {
	loc := kyiv(t)
	in := time.Date(2026, time.September, 15, 23, 59, 59, 999, loc)
	got := dateOf(in)
	want := day(loc, 2026, time.September, 15)
	if !got.Equal(want) || got.Location() != loc {
		t.Errorf("dateOf(%v) = %v, want %v", in, got, want)
	}
}

func TestIsOverdueStage(t *testing.T) {
	if !isOverdueStage(domain.OverdueStage(time.Date(2026, 9, 5, 0, 0, 0, 0, time.UTC))) {
		t.Error("OverdueStage(...) not recognised")
	}
	for _, s := range []domain.ReminderStage{domain.StageBefore, domain.StageDue, domain.StageOverdue, ""} {
		if isOverdueStage(s) {
			t.Errorf("%q wrongly recognised as overdue stage", s)
		}
	}
}

func TestRentTracked(t *testing.T) {
	loc := kyiv(t)
	settings := &domain.HomeSettings{RentDay: 5}
	aug := domain.Period{Year: 2026, Month: time.August}
	sept := domain.Period{Year: 2026, Month: time.September}
	oct := domain.Period{Year: 2026, Month: time.October}

	tests := []struct {
		name   string
		since  time.Time
		period domain.Period
		want   bool
	}{
		{"previous month due before registration", day(loc, 2026, time.September, 2), aug, false},
		{"current month due after registration", day(loc, 2026, time.September, 2), sept, true},
		{"next month", day(loc, 2026, time.September, 2), oct, true},
		{"registered after this month's due day", day(loc, 2026, time.September, 20), sept, false},
		{"next month after a late registration", day(loc, 2026, time.September, 20), oct, true},
		{"due on the registration day itself", day(loc, 2026, time.September, 5), sept, true},
		{"due the day before registration", day(loc, 2026, time.September, 6), sept, false},
		{"zero since tracks everything", time.Time{}, aug, true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := rentTracked(settings, loc, tc.since, tc.period); got != tc.want {
				t.Errorf("rentTracked(since=%v, %s) = %v, want %v", tc.since, tc.period, got, tc.want)
			}
		})
	}
}

func TestTrackingSince(t *testing.T) {
	loc := kyiv(t)
	// 2026-08-31 22:30 UTC is already Sep 1 01:30 in Kyiv: the anchor is
	// the user's local date, so a rent due on Sep 1 is tracked.
	u := &domain.User{CreatedAt: time.Date(2026, time.August, 31, 22, 30, 0, 0, time.UTC)}
	got := trackingSince(u, loc)
	if want := day(loc, 2026, time.September, 1); !got.Equal(want) || got.Location() != loc {
		t.Errorf("trackingSince = %v, want %v", got, want)
	}
	if !rentTracked(&domain.HomeSettings{RentDay: 1}, loc, got, domain.Period{Year: 2026, Month: time.September}) {
		t.Error("rent due on the registration day must be tracked")
	}
	if rentTracked(&domain.HomeSettings{RentDay: 31}, loc, got, domain.Period{Year: 2026, Month: time.August}) {
		t.Error("rent due before the registration day must not be tracked")
	}

	// A user without CreatedAt is tracked from the beginning of time.
	if got := trackingSince(&domain.User{}, loc); !got.IsZero() {
		t.Errorf("trackingSince(zero CreatedAt) = %v, want the zero time", got)
	}
}
