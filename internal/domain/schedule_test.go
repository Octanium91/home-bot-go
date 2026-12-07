package domain

import (
	"errors"
	"math"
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
	weekly := func(days int, times ...int) DeviceSchedule {
		return DeviceSchedule{Kind: KindWeekly, Spec: ScheduleSpec{Days: days, Times: times}}
	}
	// The sun rises at 05:00 and sets at 14:00 UTC every day: 07:00 and
	// 16:00 in Kyiv in winter.
	sun := func(day time.Time) (time.Time, time.Time, bool) {
		return day.Add(5 * time.Hour), day.Add(14 * time.Hour), true
	}
	cases := []struct {
		name      string
		s         DeviceSchedule
		now       string
		due, next string // "" for none
	}{
		{"every day, after", weekly(EveryDay, 12*60), "2026-12-07 12:00", "2026-12-07 12:00", "2026-12-08 12:00"},
		{"every day, before", weekly(EveryDay, 12*60), "2026-12-07 11:59", "2026-12-06 12:00", "2026-12-07 12:00"},
		{"several times", weekly(EveryDay, 7*60, 19*60), "2026-12-07 12:00", "2026-12-07 07:00", "2026-12-07 19:00"},
		// 2026-12-12 is a Saturday: the weekdays wait for Monday.
		{"weekdays on a Saturday", weekly(weekdays, 7*60+30), "2026-12-12 09:00", "2026-12-11 07:30", "2026-12-14 07:30"},
		{"once ahead", DeviceSchedule{Kind: KindOnce, Spec: ScheduleSpec{Date: "2026-12-09", Times: []int{60}}},
			"2026-12-07 12:00", "", "2026-12-09 01:00"},
		{"once passed", DeviceSchedule{Kind: KindOnce, Spec: ScheduleSpec{Date: "2026-12-07", Times: []int{60}}},
			"2026-12-07 12:00", "2026-12-07 01:00", ""},
		// Summer time begins at 03:00 on 2027-03-28 in Kyiv: 03:30 does not
		// exist that day and goes an hour on, once.
		{"a missing hour", weekly(EveryDay, 3*60+30), "2027-03-28 02:00", "2027-03-27 03:30", "2027-03-28 04:30"},
		{"interval inside", DeviceSchedule{Kind: KindInterval, Spec: ScheduleSpec{Days: EveryDay, Every: 60, From: 8 * 60, To: 20 * 60}},
			"2026-12-07 12:30", "2026-12-07 12:00", "2026-12-07 13:00"},
		{"interval after the window", DeviceSchedule{Kind: KindInterval, Spec: ScheduleSpec{Days: EveryDay, Every: 60, From: 8 * 60, To: 20 * 60}},
			"2026-12-07 20:30", "2026-12-07 20:00", "2026-12-08 08:00"},
		{"interval not reaching the end", DeviceSchedule{Kind: KindInterval, Spec: ScheduleSpec{Days: EveryDay, Every: 45, From: 8 * 60, To: 9 * 60}},
			"2026-12-07 08:50", "2026-12-07 08:45", "2026-12-08 08:00"},
		{"monthly", DeviceSchedule{Kind: KindMonthly, Spec: ScheduleSpec{MonthDays: []int{1, 15}, Times: []int{9 * 60}}},
			"2026-12-07 12:00", "2026-12-01 09:00", "2026-12-15 09:00"},
		// February 2027 has no 31st, and its last day is the 28th.
		{"monthly on the 31st", DeviceSchedule{Kind: KindMonthly, Spec: ScheduleSpec{MonthDays: []int{31}, Times: []int{9 * 60}}},
			"2027-02-10 12:00", "2027-01-31 09:00", "2027-03-31 09:00"},
		{"monthly on the last day", DeviceSchedule{Kind: KindMonthly, Spec: ScheduleSpec{MonthDays: []int{LastDay}, Times: []int{20 * 60}}},
			"2027-02-10 12:00", "2027-01-31 20:00", "2027-02-28 20:00"},
		{"sunrise less half an hour", DeviceSchedule{Kind: KindSun, Spec: ScheduleSpec{Days: EveryDay, Sun: Sunrise, Offset: -30}},
			"2026-12-07 12:00", "2026-12-07 06:30", "2026-12-08 06:30"},
		{"sunset", DeviceSchedule{Kind: KindSun, Spec: ScheduleSpec{Days: EveryDay, Sun: Sunset}},
			"2026-12-07 12:00", "2026-12-06 16:00", "2026-12-07 16:00"},
	}
	for _, c := range cases {
		now := at(c.now)
		due, ok := c.s.Due(now, kyiv, sun)
		if want := c.due; ok != (want != "") || ok && !due.Equal(at(want)) {
			t.Errorf("%s: Due = %v %v, want %q", c.name, due, ok, want)
		}
		next, ok := c.s.Next(now, kyiv, sun)
		if want := c.next; ok != (want != "") || ok && !next.Equal(at(want)) {
			t.Errorf("%s: Next = %v %v, want %q", c.name, next, ok, want)
		}
	}
	// Without the place the sun never comes.
	s := DeviceSchedule{Kind: KindSun, Spec: ScheduleSpec{Days: EveryDay, Sun: Sunrise}}
	if _, ok := s.Next(at("2026-12-07 12:00"), kyiv, nil); ok {
		t.Error("a sun schedule without the place is due")
	}
	// An offset that leaves the day does not run that day.
	s.Spec.Offset = -180
	late := func(day time.Time) (time.Time, time.Time, bool) { return day.Add(-21 * time.Hour), day, true }
	if _, ok := s.Next(at("2026-12-07 12:00"), kyiv, late); ok {
		t.Error("an offset into another day ran")
	}
}

func TestScheduleValidate(t *testing.T) {
	ok := []DeviceSchedule{
		{Kind: KindWeekly, Spec: ScheduleSpec{Days: 1, Times: []int{600, 60, 600}, Every: 30}},
		{Kind: KindOnce, Spec: ScheduleSpec{Date: "2026-12-24", Times: []int{0}}},
		{Kind: KindInterval, Spec: ScheduleSpec{Days: EveryDay, Every: MinEvery, From: 0, To: 24*60 - 1}},
		{Kind: KindMonthly, Spec: ScheduleSpec{MonthDays: []int{LastDay, 15, 1, 15}, Times: []int{60}}},
		{Kind: KindSun, Spec: ScheduleSpec{Days: EveryDay, Sun: Sunset, Offset: -MaxSunOffset, Times: []int{5}},
			Conditions: []ScheduleCondition{{Kind: CondGrid, Value: "off"}, {Kind: CondBatteryMin, Number: 50}, {Kind: CondState, State: "open", Value: "true"}}},
	}
	for i := range ok {
		if err := ok[i].Validate(); err != nil {
			t.Errorf("%d: %v", i, err)
		}
	}
	if sp := ok[0].Spec; len(sp.Times) != 2 || sp.Times[0] != 60 || sp.Every != 0 {
		t.Errorf("weekly not put in order: %+v", sp)
	}
	if sp := ok[3].Spec; len(sp.MonthDays) != 3 || sp.MonthDays[0] != LastDay {
		t.Errorf("monthly days: %+v", sp)
	}
	if sp := ok[4].Spec; sp.Times != nil {
		t.Errorf("sun keeps the times: %+v", sp)
	}
	bad := map[string]DeviceSchedule{
		"no kind":            {Spec: ScheduleSpec{Days: 1, Times: []int{1}}},
		"no days":            {Kind: KindWeekly, Spec: ScheduleSpec{Times: []int{1}}},
		"no times":           {Kind: KindWeekly, Spec: ScheduleSpec{Days: 1}},
		"too late":           {Kind: KindWeekly, Spec: ScheduleSpec{Days: 1, Times: []int{24 * 60}}},
		"too many times":     {Kind: KindWeekly, Spec: ScheduleSpec{Days: 1, Times: []int{0, 1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12}}},
		"once, two times":    {Kind: KindOnce, Spec: ScheduleSpec{Date: "2026-12-24", Times: []int{1, 2}}},
		"once, bad date":     {Kind: KindOnce, Spec: ScheduleSpec{Date: "24.12", Times: []int{1}}},
		"interval too often": {Kind: KindInterval, Spec: ScheduleSpec{Days: 1, Every: MinEvery - 1, To: 60}},
		"interval backwards": {Kind: KindInterval, Spec: ScheduleSpec{Days: 1, Every: 60, From: 600, To: 60}},
		"month day 32":       {Kind: KindMonthly, Spec: ScheduleSpec{MonthDays: []int{32}, Times: []int{1}}},
		"month day 0":        {Kind: KindMonthly, Spec: ScheduleSpec{MonthDays: []int{0}, Times: []int{1}}},
		"sun at noon":        {Kind: KindSun, Spec: ScheduleSpec{Days: 1, Sun: "noon"}},
		"sun too far":        {Kind: KindSun, Spec: ScheduleSpec{Days: 1, Sun: Sunrise, Offset: MaxSunOffset + 1}},
		"grid maybe": {Kind: KindWeekly, Spec: ScheduleSpec{Days: 1, Times: []int{1}},
			Conditions: []ScheduleCondition{{Kind: CondGrid, Value: "maybe"}}},
		"battery 101": {Kind: KindWeekly, Spec: ScheduleSpec{Days: 1, Times: []int{1}},
			Conditions: []ScheduleCondition{{Kind: CondBatteryMax, Number: 101}}},
		"no state": {Kind: KindWeekly, Spec: ScheduleSpec{Days: 1, Times: []int{1}},
			Conditions: []ScheduleCondition{{Kind: CondState, Value: "true"}}},
		"too many conditions": {Kind: KindWeekly, Spec: ScheduleSpec{Days: 1, Times: []int{1}},
			Conditions: []ScheduleCondition{{Kind: CondGrid, Value: "on"}, {Kind: CondGrid, Value: "on"}, {Kind: CondGrid, Value: "on"}, {Kind: CondGrid, Value: "on"}}},
	}
	for name, s := range bad {
		if err := s.Validate(); !errors.Is(err, ErrValidation) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestSunTimes(t *testing.T) {
	near := func(name string, got time.Time, want string) {
		t.Helper()
		w, _ := time.Parse("2006-01-02 15:04", want)
		if d := got.Sub(w); math.Abs(d.Minutes()) > 3 {
			t.Errorf("%s: %v, want about %s UTC", name, got, want)
		}
	}
	// Kyiv.
	rise, set, ok := SunTimes(2026, time.June, 21, 50.45, 30.52)
	if !ok {
		t.Fatal("no sun in Kyiv in June")
	}
	near("June sunrise", rise, "2026-06-21 01:47")
	near("June sunset", set, "2026-06-21 18:12")
	rise, set, _ = SunTimes(2026, time.December, 21, 50.45, 30.52)
	near("December sunrise", rise, "2026-12-21 05:56")
	near("December sunset", set, "2026-12-21 13:56")
	// Tromsø: a polar night and a polar day.
	if _, _, ok := SunTimes(2026, time.December, 21, 69.65, 18.96); ok {
		t.Error("the sun rises in Tromsø in December")
	}
	if _, _, ok := SunTimes(2026, time.June, 21, 69.65, 18.96); ok {
		t.Error("the sun sets in Tromsø in June")
	}
}
