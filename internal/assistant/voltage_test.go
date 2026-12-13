package assistant

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/Octanium91/home-bot-go/internal/domain"
)

func TestGridVoltage(t *testing.T) {
	f := newFixture()
	tp := func(day, h, m int) *time.Time { v := at(day, h, m); return &v }
	f.states.outages[1].VoltageBefore = fp(196.4)
	f.states.outages[1].VoltageAfter = fp(241)
	f.states.buckets = map[string][]*domain.VoltageBucket{
		"time": {
			{Start: at(12, 16, 0), Days: 1, Rows: 5, GridRows: 5, WithExtremes: 5, Min: fp(205), Avg: fp(220), Max: fp(230),
				MinAt: tp(12, 16, 2), MaxAt: tp(12, 16, 4), Below: 2},
			{Start: at(12, 16, 5), Days: 1, Rows: 5},
			{Start: at(12, 16, 10), Days: 1, Rows: 5},
			{Start: at(12, 16, 20), Days: 1, Rows: 5, GridRows: 5, WithExtremes: 2, Min: fp(212), Avg: fp(216), Max: fp(219),
				MinAt: tp(12, 16, 21), MaxAt: tp(12, 16, 23)},
		},
		"day": {
			{Start: dayUTC(11), Days: 1, Rows: 1440, GridRows: 1000, WithExtremes: 1440, Min: fp(190), Avg: fp(221), Max: fp(244),
				MinAt: tp(11, 19, 3), MaxAt: tp(11, 3, 0), Below: 80},
		},
		"hour": {
			{Hour: 18, Days: 3, Rows: 180, GridRows: 180, WithExtremes: 180, Min: fp(195), Avg: fp(209), Max: fp(230), Below: 40},
			{Hour: 19, Days: 3, Rows: 180, GridRows: 180, WithExtremes: 180, Min: fp(188), Avg: fp(211), Max: fp(228), Below: 55},
		},
	}
	e, err := f.a.newEnv(context.Background(), Request{Home: f.home, Actor: f.home})
	if err != nil {
		t.Fatal(err)
	}
	run := func(args map[string]any) string {
		t.Helper()
		tbl, err := toolGridVoltage(context.Background(), e, args)
		if err != nil {
			t.Fatalf("%v: %v", args, err)
		}
		return tbl.String()
	}
	lastQ := func() domain.VoltageQuery { return f.states.voltageQ[len(f.states.voltageQ)-1] }

	// Three hours of one day: a 5-minute step, the gaps merged, the outages
	// of the day with the voltage around them.
	out := run(map[string]any{"date_from": "2026-11-12", "date_to": "2026-11-12", "time_from": "16:00", "time_to": "19:00"})
	if q := lastQ(); q.By != "time" || q.Step != 5*time.Minute || q.ClockFrom != "16:00" || q.ClockTo != "19:00" ||
		q.Zone != "Europe/Kyiv" || q.Low != 207 || q.High != 253 || !q.From.Equal(at(12, 0, 0)) || !q.To.Equal(at(13, 0, 0)) {
		t.Errorf("query = %+v", q)
	}
	for _, want := range []string{
		"| 16:00 | 220 | 205 | 230 | 2 | 0 | 5 |",
		"| 16:05-16:15 | no grid |",
		"| 16:15-16:20 | no data |",
		"| 16:20 | 216 | 212 | 219 | 0 | 0 | 5 |",
		"| 16:25-19:00 | no data |",
		"10 minutes with the grid, 10 without. Lowest 205 V (2026-11-12 16:02 Thu), average 218 V, highest 230 V (2026-11-12 16:04 Thu); 2 minutes below the norm, 0 above.",
		"3 of these minutes are from before",
		"Grid lost 2026-11-12 12:37 Thu (the minute before: 196.4 V), back 2026-11-12 15:02 Thu (the first minute: 241 V).",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("lacks %q:\n%s", want, out)
		}
	}

	// One moment: ±5 minutes by the minute.
	run(map[string]any{"date_from": "2026-11-12", "date_to": "2026-11-12", "time_from": "00:02", "time_to": "00:02"})
	if q := lastQ(); q.Step != time.Minute || q.ClockFrom != "23:57" || q.ClockTo != "00:07" {
		t.Errorf("moment query = %+v", q)
	}

	// A step too fine for the range is coarsened, with a note.
	out = run(map[string]any{"date_from": "2026-11-10", "date_to": "2026-11-12", "step_minutes": 1})
	if q := lastQ(); q.Step != 180*time.Minute || !strings.Contains(out, "Step 180 min: 1 min would be more than 60 rows") {
		t.Errorf("coarsened step = %v:\n%s", q.Step, out)
	}

	// Days and hours of the day.
	out = run(map[string]any{"date_from": "2026-11-11", "date_to": "2026-11-12", "group_by": "day"})
	if !strings.Contains(out, "| 2026-11-11 (the day before yesterday) | Wed | 221 | 190 | 244 | 19:03 | 80 | 0 | 1000 |") {
		t.Errorf("by day:\n%s", out)
	}
	out = run(map[string]any{"date_from": "2026-11-06", "date_to": "2026-11-12", "group_by": "hour_of_day", "time_from": "18:00", "time_to": "20:00"})
	for _, want := range []string{
		"| 18:00-19:00 | 3 | 209 | 195 | 230 | 40 | 0 | 180 |",
		"Lowest on average: 18:00-19:00 (209 V).",
		"Most minutes below the norm: 19:00-20:00 (55).",
		", 18:00-20:00 of every day",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("by hour lacks %q:\n%s", want, out)
		}
	}
	if q := lastQ(); q.By != "hour" {
		t.Errorf("hour query = %+v", q)
	}

	for _, bad := range []map[string]any{
		{"date_from": "2026-11-12", "date_to": "2026-11-12", "time_from": "25:00", "time_to": "26:00"},
		{"date_from": "2026-11-12", "date_to": "2026-11-12", "time_from": "16:00"},
		{"date_from": "2026-11-12", "date_to": "2026-11-12", "group_by": "week"},
	} {
		if _, err := toolGridVoltage(context.Background(), e, bad); err == nil {
			t.Errorf("%v accepted", bad)
		}
	}
}

func TestVoltageSpans(t *testing.T) {
	e := &env{loc: kyiv}
	// Through midnight over two days: the evening of the day before the
	// range is cut at its start, the last evening at its end.
	got := e.voltageSpans(at(11, 0, 0), at(13, 0, 0), 22*60, 2*60)
	want := []span{{at(11, 0, 0), at(11, 2, 0)}, {at(11, 22, 0), at(12, 2, 0)}, {at(12, 22, 0), at(13, 0, 0)}}
	if len(got) != len(want) {
		t.Fatalf("spans = %v", got)
	}
	for i := range want {
		if !got[i].from.Equal(want[i].from) || !got[i].to.Equal(want[i].to) {
			t.Errorf("span %d = %v, want %v", i, got[i], want[i])
		}
	}
}
