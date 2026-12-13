package assistant

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/Octanium91/home-bot-go/internal/domain"
	"github.com/Octanium91/home-bot-go/internal/llm"
)

// maxVoltageRows bounds the rows of grid_voltage by time: a finer step
// that would give more is coarsened (with a note), so the whole range stays
// covered.
const maxVoltageRows = 60

// voltageSteps are the steps grid_voltage by time picks from, in minutes.
var voltageSteps = []int{1, 5, 15, 30, 60, 180, 360, 1440}

// toolGridVoltageDef declares grid_voltage.
func toolGridVoltageDef() llm.Tool {
	return llm.Tool{Name: "grid_voltage",
		Description: "The grid voltage from the minute history (every 10 s sample counted in its minute's lowest and highest), per inverter: " +
			"average, lowest, highest, and the minutes below 207 V / above 253 V (the norm). group_by time: the voltage over time " +
			"within the range (the step is picked to fit, from 1 minute), with the outages marked; day: one row per day, to compare days " +
			"or the same hours of several days; hour_of_day: the usual voltage by hour of the day over the range. " +
			"time_from and time_to keep only those hours of every day; for one moment give time_from equal to time_to.",
		Parameters: object(map[string]any{
			"date_from": dateParam, "date_to": dateParam2,
			"time_from": map[string]any{"type": "string", "description": "HH:MM local, optional"},
			"time_to":   map[string]any{"type": "string", "description": "HH:MM local, exclusive, optional"},
			"group_by": map[string]any{"type": "string", "enum": []string{"time", "day", "hour_of_day"},
				"description": "time (default), day or hour_of_day"},
			"step_minutes": map[string]any{"type": "integer",
				"description": "for group_by time: 1, 5, 15, 30 or 60; left out: picked by the span"},
		}, "date_from", "date_to")}
}

// clockArg reads an "HH:MM" argument as minutes of the day; -1 when absent.
func clockArg(args map[string]any, key string) (int, error) {
	s := strArg(args, key)
	if s == "" {
		return -1, nil
	}
	t, err := time.Parse("15:04", s)
	if err != nil {
		if t, err = time.Parse("15:04:05", s); err != nil {
			return 0, argErr("%s must be HH:MM, got %q", key, s)
		}
	}
	return t.Hour()*60 + t.Minute(), nil
}

func clockText(m int) string {
	m = ((m % 1440) + 1440) % 1440
	return fmt.Sprintf("%02d:%02d", m/60, m%60)
}

// span is one stretch of time grid_voltage by time covers.
type span struct{ from, to time.Time }

// voltageSpans are the stretches of [from, until) within the clock window
// [cf, ct) of every local day (through midnight when ct <= cf), or the
// whole range without a window.
func (e *env) voltageSpans(from, until time.Time, cf, ct int) []span {
	if cf < 0 {
		return []span{{from, until}}
	}
	var out []span
	for d := from.AddDate(0, 0, -1); d.Before(until); d = d.AddDate(0, 0, 1) {
		s := d.Add(time.Duration(cf) * time.Minute)
		end := d.Add(time.Duration(ct) * time.Minute)
		if ct <= cf {
			end = d.AddDate(0, 0, 1).Add(time.Duration(ct) * time.Minute)
		}
		s, end = maxTime(s, from), minTime(end, until)
		if s.Before(end) {
			out = append(out, span{s, end})
		}
	}
	return out
}

func maxTime(a, b time.Time) time.Time {
	if a.After(b) {
		return a
	}
	return b
}

func minTime(a, b time.Time) time.Time {
	if a.Before(b) {
		return a
	}
	return b
}

// buckets counts the buckets of step the spans take, from origin.
func buckets(spans []span, origin time.Time, step time.Duration) int {
	n := 0
	for _, s := range spans {
		first := s.from.Sub(origin) / step
		last := (s.to.Sub(origin) - 1) / step
		n += int(last-first) + 1
	}
	return n
}

func toolGridVoltage(ctx context.Context, e *env, args map[string]any) (*table, error) {
	from, until, err := e.dateRange(args)
	if err != nil {
		return nil, err
	}
	cf, err := clockArg(args, "time_from")
	if err != nil {
		return nil, err
	}
	ct, err := clockArg(args, "time_to")
	if err != nil {
		return nil, err
	}
	if (cf < 0) != (ct < 0) {
		return nil, argErr("give both time_from and time_to (equal ones for one moment)")
	}
	hasWindow := cf >= 0
	moment := hasWindow && cf == ct
	if moment {
		cf, ct = cf-5, ct+5
	}
	if hasWindow {
		cf, ct = (cf+1440)%1440, (ct+1440)%1440
	} else {
		cf, ct = -1, -1
	}
	by := strArg(args, "group_by")
	switch by {
	case "":
		by = "time"
	case "time", "day":
	case "hour_of_day":
		by = "hour"
	default:
		return nil, argErr("group_by must be time, day or hour_of_day")
	}
	stepAsked, err := intArg(args, "step_minutes", 0)
	if err != nil {
		return nil, err
	}
	if moment {
		stepAsked = 1
	}
	if err := e.load(ctx); err != nil {
		return nil, err
	}
	t := &table{}
	if len(e.inverters) == 0 {
		t.note("The home has no inverters.")
		return t, nil
	}
	end := minTime(until, e.now)
	if !end.After(from) {
		t.note("The range is in the future.")
		return t, nil
	}
	cfg := domain.DefaultMonitorConfig()
	q := domain.VoltageQuery{From: from, To: end, Zone: e.loc.String(), By: by, Low: cfg.VoltageLow, High: cfg.VoltageHigh}
	window := ""
	if hasWindow {
		q.ClockFrom, q.ClockTo = clockText(cf), clockText(ct)
		window = ", " + q.ClockFrom + "-" + q.ClockTo + " of every day"
	}
	spans := e.voltageSpans(from, end, cf, ct)
	if by == "time" {
		step := 0
		for _, s := range voltageSteps {
			if s >= stepAsked && buckets(spans, from, time.Duration(s)*time.Minute) <= maxVoltageRows {
				step = s
				break
			}
		}
		if step == 0 {
			step = voltageSteps[len(voltageSteps)-1]
		}
		if stepAsked > 0 && step > stepAsked {
			t.note("Step %d min: %d min would be more than %d rows; narrow the dates or the hours for a finer step, or group by day.",
				step, stepAsked, maxVoltageRows)
		}
		q.Step = time.Duration(step) * time.Minute
	}
	rangeText := from.Format(time.DateOnly) + " to " + until.AddDate(0, 0, -1).Format(time.DateOnly) + window
	t.note("Norm %.0f-%.0f V. A minute counts below or above when its lowest or highest sample was.", cfg.VoltageLow, cfg.VoltageHigh)
	multi := len(e.inverters) > 1
	oneDay := e.midnight(from).Equal(e.midnight(end.Add(-time.Nanosecond)))
	for _, inv := range e.inverters {
		list, err := e.a.repos.InverterStates.VoltageBuckets(ctx, inv.ID, q)
		if err != nil {
			return nil, err
		}
		prefix := ""
		if multi {
			prefix = name(inv) + ": "
		}
		e.voltageSummary(t, prefix, rangeText, list)
		row := func(cells ...string) {
			if multi {
				cells = append([]string{name(inv)}, cells...)
			}
			t.add(cells...)
		}
		switch by {
		case "time":
			t.headers = []string{"time", "v_avg", "v_min", "v_max", "min_below", "min_above", "grid_minutes"}
			e.voltageTimeRows(row, list, spans, from, q.Step, oneDay)
			if end.Sub(from) <= 48*time.Hour {
				if err := e.voltageOutages(ctx, t, prefix, inv, from, end); err != nil {
					return nil, err
				}
			}
		case "day":
			t.headers = []string{"day", "weekday", "v_avg", "v_min", "v_max", "lowest_at", "min_below", "min_above", "grid_minutes"}
			for _, b := range list {
				date := time.Date(b.Start.Year(), b.Start.Month(), b.Start.Day(), 0, 0, 0, 0, e.loc)
				row(e.periodLabel(date, "day"), date.Format("Mon"), optF1(b.Avg), optF1(b.Min), optF1(b.Max),
					e.clockOf(b.MinAt), strconv.Itoa(b.Below), strconv.Itoa(b.Above), strconv.Itoa(b.GridRows))
			}
		case "hour":
			t.headers = []string{"hour", "days", "v_avg", "v_min", "v_max", "min_below", "min_above", "grid_minutes"}
			var lowest, most *domain.VoltageBucket
			for _, b := range list {
				row(fmt.Sprintf("%02d:00-%02d:00", b.Hour, (b.Hour+1)%24), strconv.Itoa(b.Days), optF1(b.Avg), optF1(b.Min),
					optF1(b.Max), strconv.Itoa(b.Below), strconv.Itoa(b.Above), strconv.Itoa(b.GridRows))
				if b.Avg != nil && (lowest == nil || *b.Avg < *lowest.Avg) {
					lowest = b
				}
				if b.Below > 0 && (most == nil || b.Below > most.Below) {
					most = b
				}
			}
			if lowest != nil {
				t.note("%sLowest on average: %02d:00-%02d:00 (%s V).", prefix, lowest.Hour, (lowest.Hour+1)%24, f1(*lowest.Avg))
			}
			if most != nil {
				t.note("%sMost minutes below the norm: %02d:00-%02d:00 (%d).", prefix, most.Hour, (most.Hour+1)%24, most.Below)
			}
		}
	}
	if multi {
		t.headers = append([]string{"inverter"}, t.headers...)
	}
	if by == "day" {
		t.keepLast(maxDayRows)
	}
	if months := e.historyMonths(); months > 0 && from.Before(e.now.AddDate(0, -months, 0)) {
		t.note("The minute history is kept %d months; older days have none.", months)
	}
	return t, nil
}

// historyMonths is how long the home keeps its history (0: not known).
func (e *env) historyMonths() int {
	if e.settings == nil {
		return 0
	}
	return e.settings.HistoryMonths
}

// clockOf formats a moment as the local HH:MM ("—" for nil).
func (e *env) clockOf(t *time.Time) string {
	if t == nil {
		return "—"
	}
	return t.In(e.loc).Format("15:04")
}

// voltageSummary notes the figures of the whole range.
func (e *env) voltageSummary(t *table, prefix, rangeText string, list []*domain.VoltageBucket) {
	var lo, hi *domain.VoltageBucket
	var sum float64
	grid, rows, ext, below, above := 0, 0, 0, 0, 0
	for _, b := range list {
		rows += b.Rows
		grid += b.GridRows
		ext += b.WithExtremes
		below += b.Below
		above += b.Above
		if b.Avg != nil {
			sum += *b.Avg * float64(b.GridRows)
		}
		if b.Min != nil && (lo == nil || *b.Min < *lo.Min) {
			lo = b
		}
		if b.Max != nil && (hi == nil || *b.Max > *hi.Max) {
			hi = b
		}
	}
	if rows == 0 {
		t.note("%s%s: no minute history.", prefix, rangeText)
		return
	}
	if grid == 0 || lo == nil || hi == nil {
		t.note("%s%s: %d minutes of history, none with the grid.", prefix, rangeText, rows)
		return
	}
	t.note("%s%s: %d minutes with the grid, %d without. Lowest %s V (%s), average %s V, highest %s V (%s); "+
		"%d minutes below the norm, %d above.",
		prefix, rangeText, grid, rows-grid, f1(*lo.Min), e.momentOf(lo.MinAt), f1(sum/float64(grid)),
		f1(*hi.Max), e.momentOf(hi.MaxAt), below, above)
	if ext < rows {
		t.note("%s%d of these minutes are from before the bot kept every sample's extremes: they hold one sample, so short dips there may be missed.",
			prefix, rows-ext)
	}
}

func (e *env) momentOf(t *time.Time) string {
	if t == nil {
		return "—"
	}
	return e.localTime(*t)
}

// voltageTimeRows walks the buckets the spans take, merging the runs of
// buckets without the grid or without data into one row.
func (e *env) voltageTimeRows(row func(...string), list []*domain.VoltageBucket, spans []span, origin time.Time,
	step time.Duration, oneDay bool) {
	byStart := make(map[int64]*domain.VoltageBucket, len(list))
	for _, b := range list {
		byStart[b.Start.Unix()] = b
	}
	label := func(t time.Time) string {
		if oneDay {
			return t.In(e.loc).Format("15:04")
		}
		return e.localTime(t)
	}
	for _, s := range spans {
		gap, gapFrom := "", time.Time{}
		flush := func(to time.Time) {
			if gap != "" {
				row(label(gapFrom)+"-"+to.In(e.loc).Format("15:04"), gap, "", "", "", "", "")
				gap = ""
			}
		}
		start := origin.Add(s.from.Sub(origin) / step * step)
		for b := start; b.Before(s.to); b = b.Add(step) {
			k := byStart[b.Unix()]
			kind := ""
			switch {
			case k == nil || k.Rows == 0:
				kind = "no data"
			case k.GridRows == 0:
				kind = "no grid"
			}
			if kind != gap {
				flush(b)
			}
			if kind != "" {
				if gap == "" {
					gap, gapFrom = kind, maxTime(b, s.from)
				}
				continue
			}
			row(label(maxTime(b, s.from)), optF1(k.Avg), optF1(k.Min), optF1(k.Max), strconv.Itoa(k.Below),
				strconv.Itoa(k.Above), strconv.Itoa(k.GridRows))
		}
		flush(s.to)
	}
}

// voltageOutages notes the outages of a short range with the voltage before
// and after each.
func (e *env) voltageOutages(ctx context.Context, t *table, prefix string, inv *domain.Inverter, from, to time.Time) error {
	list, err := e.a.repos.InverterStates.GridOutages(ctx, inv.ID, from, to, e.now)
	if err != nil {
		return err
	}
	for _, o := range list {
		var b strings.Builder
		fmt.Fprintf(&b, "%sGrid lost %s", prefix, e.localTime(o.Began))
		if o.VoltageBefore != nil {
			fmt.Fprintf(&b, " (the minute before: %s V)", f1(*o.VoltageBefore))
		}
		switch {
		case o.Ongoing:
			b.WriteString(", still without grid")
		case o.Restored:
			fmt.Fprintf(&b, ", back %s", e.localTime(o.Ended))
			if o.VoltageAfter != nil {
				fmt.Fprintf(&b, " (the first minute: %s V)", f1(*o.VoltageAfter))
			}
		}
		b.WriteString(".")
		t.note("%s", b.String())
	}
	return nil
}
