package domain

import (
	"testing"
	"time"
)

func TestScheduleDueNext(t *testing.T) {
	kyiv, err := time.LoadLocation("Europe/Kyiv")
	if err != nil {
		t.Skip("no tzdata:", err)
	}
	at := func(s string) time.Time {
		tm, err := time.ParseInLocation("2006-01-02 15:04", s, kyiv)
		if err != nil {
			t.Fatal(err)
		}
		return tm
	}
	weekdays := 0
	for d := time.Monday; d <= time.Friday; d++ {
		weekdays |= 1 << d
	}
	cases := []struct {
		name      string
		s         DeviceSchedule
		now       string
		due, next string // "" for none
	}{
		{"every day, after", DeviceSchedule{Days: EveryDay, Minute: 12 * 60}, "2026-12-07 12:00", "2026-12-07 12:00", "2026-12-08 12:00"},
		{"every day, before", DeviceSchedule{Days: EveryDay, Minute: 12 * 60}, "2026-12-07 11:59", "2026-12-06 12:00", "2026-12-07 12:00"},
		// 2026-12-12 is a Saturday: the weekdays wait for Monday.
		{"weekdays on a Saturday", DeviceSchedule{Days: weekdays, Minute: 7*60 + 30}, "2026-12-12 09:00", "2026-12-11 07:30", "2026-12-14 07:30"},
		{"once ahead", DeviceSchedule{OnDate: time.Date(2026, 12, 9, 0, 0, 0, 0, time.UTC), Minute: 60}, "2026-12-07 12:00", "", "2026-12-09 01:00"},
		{"once passed", DeviceSchedule{OnDate: time.Date(2026, 12, 7, 0, 0, 0, 0, time.UTC), Minute: 60}, "2026-12-07 12:00", "2026-12-07 01:00", ""},
		// Summer time begins at 03:00 on 2027-03-28 in Kyiv: 03:30 does not
		// exist that day and goes an hour on, once.
		{"a missing hour", DeviceSchedule{Days: EveryDay, Minute: 3*60 + 30}, "2027-03-28 02:00", "2027-03-27 03:30", "2027-03-28 04:30"},
	}
	for _, c := range cases {
		now := at(c.now)
		due, ok := c.s.Due(now, kyiv)
		if want := c.due; ok != (want != "") || ok && !due.Equal(at(want)) {
			t.Errorf("%s: Due = %v %v, want %q", c.name, due, ok, want)
		}
		next, ok := c.s.Next(now, kyiv)
		if want := c.next; ok != (want != "") || ok && !next.Equal(at(want)) {
			t.Errorf("%s: Next = %v %v, want %q", c.name, next, ok, want)
		}
	}
}
