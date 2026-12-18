package domain

import (
	"reflect"
	"testing"
	"time"
)

func day(m time.Month, d int) time.Time { return time.Date(2026, m, d, 0, 0, 0, 0, time.UTC) }

func TestHomeItemDays(t *testing.T) {
	// From Saturday 19.12 to Wednesday 30.12, on weekdays.
	i := &HomeItem{Date: day(12, 19), Time: -1, Repeat: RepeatWeekdays, Until: day(12, 30)}
	for d, want := range map[int]bool{18: false, 19: false, 21: true, 26: false, 30: true, 31: false} {
		if got := i.OccursOn(day(12, d)); got != want {
			t.Errorf("OccursOn(%d.12) = %v", d, got)
		}
	}
	if next, ok := i.NextOn(day(12, 19)); !ok || !next.Equal(day(12, 21)) {
		t.Errorf("NextOn(19.12) = %v %v", next, ok)
	}
	if _, ok := i.NextOn(day(12, 31)); ok {
		t.Error("a day after the last")
	}
	if !i.InRange(day(12, 20), day(12, 21)) || i.InRange(day(12, 26), day(12, 27)) || !i.InRange(time.Time{}, time.Time{}) {
		t.Error("InRange")
	}
	if !i.LastDay(day(12, 30)) || i.LastDay(day(12, 29)) {
		t.Error("LastDay")
	}

	// A plan once is in its day only; one without a day never.
	once := &HomeItem{Date: day(12, 20), Time: 600}
	if !once.OccursOn(day(12, 20)) || once.OccursOn(day(12, 21)) || once.Repeats() || once.LastDay(day(12, 20)) {
		t.Error("once")
	}
	if _, ok := once.NextOn(day(12, 21)); ok {
		t.Error("a past plan has a next day")
	}
	if (&HomeItem{Repeat: EveryDay, Time: -1}).OccursOn(day(12, 20)) {
		t.Error("a note occurs")
	}

	// A pause from 23 to 24; done up to 22.
	i.SkipFrom, i.SkipUntil, i.LastDone = day(12, 23), day(12, 24), day(12, 22)
	for d, want := range map[int]bool{22: false, 23: true, 24: true, 25: false} {
		if got := i.Skipped(day(12, d)); got != want {
			t.Errorf("Skipped(%d.12) = %v", d, got)
		}
	}
	if !i.DoneOn(day(12, 22)) || i.DoneOn(day(12, 23)) {
		t.Error("DoneOn")
	}
	i.SkipFrom = time.Time{} // up to 24 from any day
	if !i.Skipped(day(12, 1)) {
		t.Error("a pause without its first day")
	}

	i.Notes = " feed \n\nclean up\n"
	if got := i.Steps(); !reflect.DeepEqual(got, []string{"feed", "clean up"}) {
		t.Errorf("Steps = %q", got)
	}
}
