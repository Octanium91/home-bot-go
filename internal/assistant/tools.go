package assistant

import (
	"context"
	"errors"
	"fmt"
	"math"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/Octanium91/home-bot-go/internal/domain"
	"github.com/Octanium91/home-bot-go/internal/llm"
)

// The limits of the tools: how far a range reaches and how many rows a
// list shows by default and at most.
const (
	maxRangeDays    = 800
	maxDayRows      = 45
	defaultListRows = 15
	maxListRows     = 40
	// maxResultChars bounds a tool's answer (about 2,500 tokens), so a
	// conversation fits the 8k context of a local model.
	maxResultChars = 9000
	// paidLaterMonths is how much later than its month a payment is looked
	// for by the day it was paid.
	paidLaterMonths = 3
)

// tool is one tool of the assistant.
type tool struct {
	def llm.Tool
	// money marks a tool with the money of the home: offered only to the
	// roles that see it (domain.Role.SeesFinance); list a tool of the
	// home's lists, offered when the assistant has them (SetLists).
	money bool
	list  bool
	// about marks about_bot, offered when the assistant has the changelog.
	about bool
	// link marks read_link, offered when the question has links the
	// assistant may open; mutates a tool that changes the lists, withheld
	// once a page was read (its text is not trusted).
	link    bool
	mutates bool
	run     func(ctx context.Context, e *env, args map[string]any) (*table, error)
}

// errArg is a wrong argument: its message goes back to the model, which can
// call again.
type errArg struct{ msg string }

func (e *errArg) Error() string { return e.msg }

func argErr(format string, args ...any) error { return &errArg{fmt.Sprintf(format, args...)} }

var (
	dateParam  = map[string]any{"type": "string", "description": "first date, YYYY-MM-DD, local"}
	dateParam2 = map[string]any{"type": "string", "description": "last date, YYYY-MM-DD, local, inclusive"}
)

func object(props map[string]any, required ...string) map[string]any {
	o := map[string]any{"type": "object", "properties": props}
	if len(required) > 0 {
		o["required"] = required
	}
	return o
}

// tools lists every tool in the order they are offered.
func tools() []*tool {
	return []*tool{
		{def: llm.Tool{Name: "home_now",
			Description: "The home right now, per inverter: grid present or not and since when, battery charge, " +
				"battery and house power, solar power, temperatures, how old the data is.",
			Parameters: object(map[string]any{})},
			run: toolHomeNow},
		{def: llm.Tool{Name: "energy_days",
			Description: "Day summaries of the power: hours with and without the grid, outages, the longest outage, " +
				"kWh the house used, kWh taken from the grid (includes charging the battery), kWh the battery gave and took, " +
				"solar kWh (homes with panels), grid voltage lowest / average / highest and how many times it left the norm 207-253 V. One row per day, ISO week (Mon-Sun), month or one total row; " +
				"the summary line has the totals of the whole range.",
			Parameters: object(map[string]any{
				"date_from": dateParam, "date_to": dateParam2,
				"group_by": map[string]any{"type": "string", "enum": []string{"day", "week", "month", "total"},
					"description": "rows per day (default), week, month, or one total"},
			}, "date_from", "date_to")},
			run: toolEnergyDays},
		{def: llm.Tool{Name: "outages",
			Description: "Grid outages one by one: start, end, minutes, battery charge at start and end, the lowest charge, " +
				"the average house load, the grid voltage of the minute before it and of the first minute after the return. The summary has the count, total and average duration, the longest one and the lowest charge.",
			Parameters: object(map[string]any{
				"date_from": dateParam, "date_to": dateParam2,
				"min_minutes": map[string]any{"type": "integer", "description": "only outages at least this long"},
				"order":       map[string]any{"type": "string", "enum": []string{"recent", "longest"}, "description": "recent first (default) or longest first"},
				"limit":       map[string]any{"type": "integer", "description": "rows to show, default 15, at most 40"},
			}, "date_from", "date_to")},
			run: toolOutages},
		{def: toolGridVoltageDef(), run: toolGridVoltage},
		{def: llm.Tool{Name: "battery",
			Description: "The battery: its usable energy learnt from past discharges, the charge now, and how many hours " +
				"it carries the house at the load now, at the average load of the last 7 days, at the average load " +
				"during recent outages, and at load_w when given.",
			Parameters: object(map[string]any{
				"load_w": map[string]any{"type": "integer", "description": "a house load in watts to estimate for (optional)"},
			})},
			run: toolBattery},
		{def: llm.Tool{Name: "journal",
			Description: "The event journal of the home: inverter events (grid_lost, grid_restored, battery_low, battery_full, " +
				"overheat, full_load, offline, online, pv_started, grid_voltage: the grid voltage left the norm 207-253 V, grid_voltage_normal, " +
				"grid_relay_off: the inverter let go of a grid still there, grid_relay_on: took it again, back_s/off_s seconds after, " +
				"grid_trace: a record of the grid 2 min before to 3 min after a grid event, seconds from it: last_before_v, relay_off_v, " +
				"first_after_v, settled_s, relay_on_s, ...), connectivity (telegram_offline/online: the internet, bot_down), " +
				"reminders, finance (payments, meter readings), devices, settings, people. Most recent rows first.",
			Parameters: object(map[string]any{
				"date_from": dateParam, "date_to": dateParam2,
				"category": map[string]any{"type": "string",
					"enum": []string{"inverter", "connectivity", "reminder", "finance", "device", "settings", "people"}},
				"type":  map[string]any{"type": "string", "description": "one entry type, e.g. telegram_offline"},
				"limit": map[string]any{"type": "integer", "description": "rows to show, default 15, at most 40"},
			}, "date_from", "date_to")},
			run: toolJournal},
		{money: true, def: llm.Tool{Name: "payments",
			Description: "Rent and utility payments for the months of the range or paid in them: the month each is for (for_month) " +
				"and the day it was paid (paid_on). Utility bills are usually paid the month after the month they are for. " +
				"The summary has the totals per currency and kind.",
			Parameters: object(map[string]any{
				"month_from": map[string]any{"type": "string", "description": "first month the payments are for, YYYY-MM"},
				"month_to":   map[string]any{"type": "string", "description": "last month, YYYY-MM, inclusive"},
			}, "month_from", "month_to")},
			run: toolPayments},
		{money: true, def: llm.Tool{Name: "meter_readings",
			Description: "Monthly meter readings (electricity kWh, gas m3, water m3) with the consumption since the previous " +
				"month and whether they were submitted. The month is the month the reading is for.",
			Parameters: object(map[string]any{
				"meter":  map[string]any{"type": "string", "description": "one meter (electricity, electricity_day, electricity_night, gas, water_cold, water_hot, heating); all when left out"},
				"months": map[string]any{"type": "integer", "description": "how many months back, default 12"},
			})},
			run: toolMeters},
	}
}

// env is what the tools of one question share: the home, who asks, the
// time and what was read once.
type env struct {
	a     *Assistant
	home  *domain.User
	actor *domain.User
	// lang is the language of the answer (questionLanguage).
	lang     domain.Language
	loc      *time.Location
	now      time.Time
	settings *domain.HomeSettings

	inverters []*domain.Inverter
	states    map[int64]*domain.InverterState
	loaded    bool

	// changes are the changes of the lists this question made.
	changes []Change

	// req is the question; res its result so far (the tokens and requests
	// a tool spends on the model are added to it).
	req Request
	res *Result
	// history, quoted and links are the context of the question, bounded
	// (takeContext); pages the pages read, pageRead that the text of one
	// is in the conversation.
	history  []Turn
	quoted   *Quoted
	links    []Link
	pages    []PageRead
	pageRead bool
}

// load reads the inverters of the home and their states once.
func (e *env) load(ctx context.Context) error {
	if e.loaded {
		return nil
	}
	invs, err := e.a.repos.Inverters.ListByUser(ctx, e.home.ID)
	if err != nil {
		return err
	}
	e.inverters, e.states = invs, make(map[int64]*domain.InverterState, len(invs))
	for _, inv := range invs {
		st, err := e.a.repos.InverterStates.Get(ctx, inv.ID)
		if err != nil && !errors.Is(err, domain.ErrNotFound) {
			return err
		}
		if st != nil {
			e.states[inv.ID] = st
		}
	}
	e.loaded = true
	return nil
}

// name is how an inverter is called in the answers.
func name(inv *domain.Inverter) string {
	switch {
	case strings.TrimSpace(inv.Name) != "":
		return inv.Name
	case inv.Model != "":
		return inv.Model
	}
	return inv.Address()
}

// midnight is the start of the local day of t.
func (e *env) midnight(t time.Time) time.Time {
	t = t.In(e.loc)
	return time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, e.loc)
}

// dateRange reads date_from and date_to: the local midnights of the first
// day and of the day after the last one.
func (e *env) dateRange(args map[string]any) (from, until time.Time, err error) {
	from, err = e.date(args, "date_from")
	if err != nil {
		return
	}
	to, err := e.date(args, "date_to")
	if err != nil {
		return
	}
	if to.Before(from) {
		from, to = to, from
	}
	if to.Sub(from) > maxRangeDays*24*time.Hour {
		return from, until, argErr("the range is longer than %d days", maxRangeDays)
	}
	return from, to.AddDate(0, 0, 1), nil
}

// date reads a YYYY-MM-DD argument as a local midnight.
func (e *env) date(args map[string]any, key string) (time.Time, error) {
	s := strings.TrimSpace(fmt.Sprint(args[key]))
	if args[key] == nil || s == "" {
		return time.Time{}, argErr("%s is required (YYYY-MM-DD)", key)
	}
	d, err := time.ParseInLocation(time.DateOnly, s, e.loc)
	if err != nil {
		return time.Time{}, argErr("%s must be YYYY-MM-DD, got %q", key, s)
	}
	return d, nil
}

// intArg reads an integer argument (JSON numbers arrive as float64, some
// models send strings), def when absent.
func intArg(args map[string]any, key string, def int) (int, error) {
	switch v := args[key].(type) {
	case nil:
		return def, nil
	case float64:
		return int(v), nil
	case int:
		return v, nil
	case string:
		if strings.TrimSpace(v) == "" {
			return def, nil
		}
		n, err := strconv.Atoi(strings.TrimSpace(v))
		if err != nil {
			return 0, argErr("%s must be a whole number, got %q", key, v)
		}
		return n, nil
	}
	return 0, argErr("%s must be a whole number", key)
}

// strArg reads a string argument ("" when absent).
func strArg(args map[string]any, key string) string {
	if args[key] == nil {
		return ""
	}
	return strings.TrimSpace(fmt.Sprint(args[key]))
}

// limitArg reads limit within 1..maxListRows.
func limitArg(args map[string]any) (int, error) {
	n, err := intArg(args, "limit", defaultListRows)
	if err != nil {
		return 0, err
	}
	return min(max(n, 1), maxListRows), nil
}

// localTime formats a moment for the answers ("2026-11-12 18:41 Thu").
func (e *env) localTime(t time.Time) string {
	t = t.In(e.loc)
	return t.Format("2006-01-02 15:04 Mon")
}

// --- home_now -------------------------------------------------------------

func toolHomeNow(ctx context.Context, e *env, _ map[string]any) (*table, error) {
	if err := e.load(ctx); err != nil {
		return nil, err
	}
	t := &table{headers: []string{"inverter", "field", "value"}}
	if len(e.inverters) == 0 {
		t.note("The home has no inverters.")
		return t, nil
	}
	t.note("Now: %s.", e.localTime(e.now))
	for _, inv := range e.inverters {
		n := name(inv)
		st := e.states[inv.ID]
		if !inv.Enabled {
			t.add(n, "monitoring", "paused")
		}
		if st == nil || st.Last == nil {
			t.add(n, "data", "none yet")
			continue
		}
		last := st.Last
		t.add(n, "data_taken_at", e.localTime(last.TakenAt))
		if st.ConsecutiveErrors > 0 && st.FailingSince != nil {
			t.add(n, "answering", "no (since "+e.localTime(*st.FailingSince)+")")
		}
		if st.GridPresent {
			t.add(n, "grid", "present")
		} else {
			t.add(n, "grid", "absent")
			if st.OffGridSince != nil {
				t.add(n, "grid_absent_since", e.localTime(*st.OffGridSince))
				t.add(n, "minutes_without_grid", strconv.Itoa(int(e.now.Sub(*st.OffGridSince)/time.Minute)))
			}
		}
		t.add(n, "battery_charge_pct", strconv.Itoa(last.BatterySOC))
		switch {
		case last.BatteryPowerW < -50:
			t.add(n, "battery", fmt.Sprintf("giving %d W", -last.BatteryPowerW))
		case last.BatteryPowerW > 50:
			t.add(n, "battery", fmt.Sprintf("charging %d W", last.BatteryPowerW))
		default:
			t.add(n, "battery", "idle")
		}
		t.add(n, "house_load_w", strconv.Itoa(last.LoadPowerW))
		if inv.SolarStation(st) || last.PVPowerW > 0 {
			t.add(n, "solar_w", strconv.Itoa(last.PVPowerW))
		}
		if last.GridPresent {
			t.add(n, "grid_voltage_v", f1(last.GridVoltage))
		}
		t.add(n, "inverter_temp_c", f1(last.TempC))
		if last.BatteryTempC > -40 {
			t.add(n, "battery_temp_c", f1(last.BatteryTempC))
		}
		if inv.RatedPowerW > 0 {
			t.add(n, "rated_power_w", strconv.Itoa(inv.RatedPowerW))
		}
	}
	return t, nil
}

// --- energy_days ------------------------------------------------------------

// dayGroup adds up the day summaries of one row.
type dayGroup struct {
	key, weekday     string
	days             int
	withMin, offMin  int
	outages, longest int
	energy           map[domain.EnergyCounter]float64
	vMin, vMax       *float64
	// vSum and vDays add up the day averages of the voltage; episodes are
	// the times it left the norm.
	vSum            float64
	vDays, episodes int
}

// avg is the mean of the day averages of the voltage of g.
func (g *dayGroup) vAvg() *float64 {
	if g.vDays == 0 {
		return nil
	}
	v := g.vSum / float64(g.vDays)
	return &v
}

func toolEnergyDays(ctx context.Context, e *env, args map[string]any) (*table, error) {
	from, until, err := e.dateRange(args)
	if err != nil {
		return nil, err
	}
	by := strArg(args, "group_by")
	if by == "" {
		by = "day"
	}
	if !slices.Contains([]string{"day", "week", "month", "total"}, by) {
		return nil, argErr("group_by must be day, week, month or total")
	}
	if err := e.load(ctx); err != nil {
		return nil, err
	}
	t := &table{}
	multi := len(e.inverters) > 1
	for _, inv := range e.inverters {
		days, err := e.a.repos.InverterStates.Days(ctx, inv.ID, from, until.AddDate(0, 0, -1))
		if err != nil {
			return nil, err
		}
		solar := inv.SolarStation(e.states[inv.ID])
		var groups []*dayGroup
		total := &dayGroup{key: "total", energy: map[domain.EnergyCounter]float64{}}
		for _, d := range days {
			date := time.Date(d.Day.Year(), d.Day.Month(), d.Day.Day(), 0, 0, 0, 0, e.loc)
			end := date.AddDate(0, 0, 1)
			if e.now.Before(end) {
				end = e.now
			}
			span := int(end.Sub(date) / time.Minute)
			if span <= 0 {
				continue
			}
			key := e.periodLabel(date, by)
			if len(groups) == 0 || groups[len(groups)-1].key != key {
				groups = append(groups, &dayGroup{key: key, weekday: date.Format("Mon"), energy: map[domain.EnergyCounter]float64{}})
			}
			for _, g := range []*dayGroup{groups[len(groups)-1], total} {
				g.days++
				off := min(d.OffGridMinutes, span)
				g.withMin += span - off
				g.offMin += off
				g.outages += d.Outages
				g.longest = max(g.longest, d.LongestOutageMinutes)
				for c, v := range d.Energy {
					g.energy[c] += v
					solar = solar || (c == domain.CounterPV && v > 0)
				}
				g.vMin = minPtr(g.vMin, d.GridVoltageMin)
				g.vMax = maxPtr(g.vMax, d.GridVoltageMax)
				if d.GridVoltageAvg != nil {
					g.vSum += *d.GridVoltageAvg
					g.vDays++
				}
				g.episodes += d.VoltageEpisodes
			}
		}
		prefix := ""
		if multi {
			prefix = name(inv) + ": "
		}
		want := int(until.Sub(from).Hours()/24 + 0.5)
		if len(days) == 0 {
			t.note("%sno day summaries from %s to %s.", prefix, from.Format(time.DateOnly), until.AddDate(0, 0, -1).Format(time.DateOnly))
			continue
		}
		t.note("%s%s to %s: %d of %d days have data. Totals: with grid %s h, without grid %s h, %d outages, longest %d min, "+
			"house %s kWh, from grid %s kWh, battery gave %s kWh, battery took %s kWh%s.",
			prefix, from.Format(time.DateOnly), until.AddDate(0, 0, -1).Format(time.DateOnly), total.days, want,
			hours(total.withMin), hours(total.offMin), total.outages, total.longest,
			f1(total.energy[domain.CounterLoad]), f1(total.energy[domain.CounterGridImport]),
			f1(total.energy[domain.CounterBatteryDischarge]), f1(total.energy[domain.CounterBatteryCharge]),
			solarNote(solar, total))
		if total.vMin != nil && total.vMax != nil {
			cfg := domain.DefaultMonitorConfig()
			t.note("%sGrid voltage %s to %s V (average %s), left the norm %.0f-%.0f V %d times (counted only since the bot records them).",
				prefix, f1(*total.vMin), f1(*total.vMax), optF1(total.vAvg()), cfg.VoltageLow, cfg.VoltageHigh, total.episodes)
		}
		if by == "total" {
			continue
		}
		if t.headers == nil {
			t.headers = []string{"period"}
			if multi {
				t.headers = append([]string{"inverter"}, t.headers...)
			}
			if by == "day" {
				t.headers = append(t.headers, "weekday")
			}
			t.headers = append(t.headers, "days", "grid_h", "no_grid_h", "outages", "longest_min", "house_kwh", "grid_in_kwh",
				"batt_out_kwh", "batt_in_kwh")
			if solar {
				t.headers = append(t.headers, "solar_kwh")
			}
			t.headers = append(t.headers, "grid_v_min", "grid_v_avg", "grid_v_max", "v_out_of_norm")
		}
		for _, g := range groups {
			row := []string{g.key}
			if multi {
				row = append([]string{name(inv)}, row...)
			}
			if by == "day" {
				row = append(row, g.weekday)
			}
			row = append(row, strconv.Itoa(g.days), hours(g.withMin), hours(g.offMin), strconv.Itoa(g.outages),
				strconv.Itoa(g.longest), f1(g.energy[domain.CounterLoad]), f1(g.energy[domain.CounterGridImport]),
				f1(g.energy[domain.CounterBatteryDischarge]), f1(g.energy[domain.CounterBatteryCharge]))
			if solar {
				row = append(row, f1(g.energy[domain.CounterPV]))
			}
			row = append(row, optF1(g.vMin), optF1(g.vAvg()), optF1(g.vMax), strconv.Itoa(g.episodes))
			t.add(row...)
		}
	}
	if len(e.inverters) == 0 {
		t.note("The home has no inverters.")
	}
	t.keepLast(maxDayRows)
	if t.truncated() {
		t.note("For a longer range ask with group_by week or month.")
	}
	return t, nil
}

// periodLabel names the row of a date: the date, the Monday of its week or
// its month, with "yesterday", "last week", "the week before last", ...
// when it is one of those, so the model need not match dates itself.
func (e *env) periodLabel(date time.Time, by string) string {
	today := e.midnight(e.now)
	monday := func(t time.Time) time.Time { return t.AddDate(0, 0, -((int(t.Weekday()) + 6) % 7)) }
	rel := func(label, name string) string { return label + " (" + name + ")" }
	switch by {
	case "week":
		label := monday(date).Format(time.DateOnly) + " to " + monday(date).AddDate(0, 0, 6).Format(time.DateOnly)
		switch int(monday(today).Sub(monday(date)).Hours()/24+0.5) / 7 {
		case 0:
			return rel(label, "this week")
		case 1:
			return rel(label, "last week")
		case 2:
			return rel(label, "the week before last")
		}
		return label
	case "month":
		label := date.Format("2006-01")
		this := time.Date(today.Year(), today.Month(), 1, 0, 0, 0, 0, e.loc)
		switch {
		case date.Year() == this.Year() && date.Month() == this.Month():
			return rel(label, "this month")
		case date.Year() == this.AddDate(0, -1, 0).Year() && date.Month() == this.AddDate(0, -1, 0).Month():
			return rel(label, "last month")
		}
		return label
	case "total":
		return "total"
	}
	label := date.Format(time.DateOnly)
	switch int(today.Sub(date).Hours()/24 + 0.5) {
	case 0:
		return rel(label, "today")
	case 1:
		return rel(label, "yesterday")
	case 2:
		return rel(label, "the day before yesterday")
	}
	return label
}

func solarNote(solar bool, g *dayGroup) string {
	if !solar {
		return ""
	}
	return ", solar " + f1(g.energy[domain.CounterPV]) + " kWh"
}

func minPtr(a, b *float64) *float64 {
	if b == nil || (a != nil && *a <= *b) {
		return a
	}
	v := *b
	return &v
}

func maxPtr(a, b *float64) *float64 {
	if b == nil || (a != nil && *a >= *b) {
		return a
	}
	v := *b
	return &v
}

// --- outages ----------------------------------------------------------------

func toolOutages(ctx context.Context, e *env, args map[string]any) (*table, error) {
	from, until, err := e.dateRange(args)
	if err != nil {
		return nil, err
	}
	minMinutes, err := intArg(args, "min_minutes", 0)
	if err != nil {
		return nil, err
	}
	limit, err := limitArg(args)
	if err != nil {
		return nil, err
	}
	order := strArg(args, "order")
	if order != "" && order != "recent" && order != "longest" {
		return nil, argErr("order must be recent or longest")
	}
	if err := e.load(ctx); err != nil {
		return nil, err
	}
	type item struct {
		inv string
		o   *domain.GridOutage
	}
	var all []item
	for _, inv := range e.inverters {
		list, err := e.a.repos.InverterStates.GridOutages(ctx, inv.ID, from, until, e.now)
		if err != nil {
			return nil, err
		}
		for _, o := range list {
			if o.Minutes() >= minMinutes {
				all = append(all, item{name(inv), o})
			}
		}
	}
	t := &table{headers: []string{"start", "end", "minutes", "charge_start", "charge_end", "lowest_charge", "avg_load_w", "v_before", "v_after"}}
	multi := len(e.inverters) > 1
	if multi {
		t.headers = append([]string{"inverter"}, t.headers...)
	}
	rangeText := from.Format(time.DateOnly) + " to " + until.AddDate(0, 0, -1).Format(time.DateOnly)
	if minMinutes > 0 {
		rangeText += fmt.Sprintf(", at least %d min", minMinutes)
	}
	if len(all) == 0 {
		t.note("No outages began %s.", rangeText)
		return t, nil
	}
	total, longest, lowest := 0, all[0], -1
	for _, it := range all {
		m := it.o.Minutes()
		total += m
		if m > longest.o.Minutes() {
			longest = it
		}
		for _, p := range []*int{it.o.SOCMin, it.o.SOCEnd} {
			if p != nil && (lowest < 0 || *p < lowest) {
				lowest = *p
			}
		}
	}
	t.note("Outages that began %s: %d, without grid %s h in total, %d min on average, the longest %d min (began %s).",
		rangeText, len(all), hours(total), int(math.Round(float64(total)/float64(len(all)))),
		longest.o.Minutes(), e.localTime(longest.o.Began))
	if lowest >= 0 {
		t.note("The lowest battery charge during them: %d%%.", lowest)
	}
	for _, it := range all {
		if it.o.Ongoing {
			t.note("Going on now: without grid since %s, %d min so far.", e.localTime(it.o.Began), it.o.Minutes())
		}
	}
	if order == "longest" {
		sort.SliceStable(all, func(i, j int) bool { return all[i].o.Minutes() > all[j].o.Minutes() })
	} else {
		slices.Reverse(all)
	}
	for _, it := range all {
		o := it.o
		end := e.localTime(o.Ended)
		if o.Ongoing {
			end = "going on"
		} else if !o.Restored {
			end += " (return not seen)"
		}
		row := []string{e.localTime(o.Began), end, strconv.Itoa(o.Minutes()), optInt(o.SOCStart), optInt(o.SOCEnd),
			optInt(o.SOCMin), optInt(o.LoadAvgW), optF1(o.VoltageBefore), optF1(o.VoltageAfter)}
		if multi {
			row = append([]string{it.inv}, row...)
		}
		t.add(row...)
	}
	t.keepFirst(limit)
	return t, nil
}

// --- battery ----------------------------------------------------------------

func toolBattery(ctx context.Context, e *env, args map[string]any) (*table, error) {
	loadW, err := intArg(args, "load_w", 0)
	if err != nil {
		return nil, err
	}
	if err := e.load(ctx); err != nil {
		return nil, err
	}
	t := &table{headers: []string{"inverter", "load", "load_w", "hours_from_charge_now"}}
	t.note("Hours run the charge now down to 0%%; the inverter may stop earlier, at its own shutdown charge.")
	for _, inv := range e.inverters {
		n := name(inv)
		st := e.states[inv.ID]
		if st == nil || st.Last == nil {
			t.note("%s: no data yet.", n)
			continue
		}
		soc := st.Last.BatterySOC
		kwh, known := 0.0, false
		if e.a.battery != nil {
			kwh, known = e.a.battery.BatteryKWh(ctx, inv.ID)
		}
		if !known {
			t.note("%s: charge %d%%; the usable energy of the battery is not learnt yet (too few discharges).", n, soc)
			continue
		}
		left := kwh * float64(soc) / 100
		t.note("%s: usable energy %s kWh, charge %d%% (about %s kWh left).", n, f1(kwh), soc, f1(left))
		estimate := func(label string, w int) {
			if w <= 0 {
				return
			}
			t.add(n, label, strconv.Itoa(w), f1(left*1000/float64(w)))
		}
		estimate("now", st.Last.LoadPowerW)
		// The average load of the last 7 full days.
		today := e.midnight(e.now)
		if days, err := e.a.repos.InverterStates.Days(ctx, inv.ID, today.AddDate(0, 0, -7), today.AddDate(0, 0, -1)); err == nil {
			var kwhSum float64
			n := 0
			for _, d := range days {
				if v, ok := d.Energy[domain.CounterLoad]; ok {
					kwhSum += v
					n++
				}
			}
			if n > 0 {
				estimate("average of the last 7 days", int(math.Round(kwhSum*1000/float64(n*24))))
			}
		} else {
			return nil, err
		}
		// The average load during the outages of the last 14 days.
		if outs, err := e.a.repos.InverterStates.GridOutages(ctx, inv.ID, today.AddDate(0, 0, -14), e.now, e.now); err == nil {
			var sum, samples int
			for _, o := range outs {
				if o.LoadAvgW != nil && o.Samples > 0 {
					sum += *o.LoadAvgW * o.Samples
					samples += o.Samples
				}
			}
			if samples > 0 {
				estimate("average during outages of the last 14 days", int(math.Round(float64(sum)/float64(samples))))
			}
		} else {
			return nil, err
		}
		estimate("asked", loadW)
	}
	if len(e.inverters) == 0 {
		t.note("The home has no inverters.")
	}
	return t, nil
}

// --- journal ----------------------------------------------------------------

func toolJournal(ctx context.Context, e *env, args map[string]any) (*table, error) {
	from, until, err := e.dateRange(args)
	if err != nil {
		return nil, err
	}
	limit, err := limitArg(args)
	if err != nil {
		return nil, err
	}
	category, typ := domain.JournalCategory(strArg(args, "category")), strArg(args, "type")
	role := e.actor.Role
	hidden := func(c domain.JournalCategory) bool {
		return (c == domain.JournalFinance && !role.SeesFinance()) || (c == domain.JournalPeople && !role.Configures())
	}
	if category != "" && hidden(category) {
		return nil, argErr("the %s entries are not available to this person", category)
	}
	entries, err := e.a.repos.Journal.List(ctx, e.home.ID, from, until)
	if err != nil {
		return nil, err
	}
	t := &table{headers: []string{"time", "category", "type", "details"}}
	counts := map[string]int{}
	for _, en := range entries {
		if hidden(en.Category) || (category != "" && en.Category != category) || (typ != "" && en.Type != typ) {
			continue
		}
		counts[en.Type]++
		t.add(e.localTime(en.OccurredAt), string(en.Category), en.Type, details(en.Details))
	}
	if len(t.rows) == 0 {
		t.note("No journal entries from %s to %s.", from.Format(time.DateOnly), until.AddDate(0, 0, -1).Format(time.DateOnly))
		return t, nil
	}
	types := make([]string, 0, len(counts))
	for k := range counts {
		types = append(types, k)
	}
	sort.Slice(types, func(i, j int) bool {
		return counts[types[i]] > counts[types[j]] || (counts[types[i]] == counts[types[j]] && types[i] < types[j])
	})
	parts := make([]string, 0, len(types))
	for _, k := range types {
		parts = append(parts, fmt.Sprintf("%s %d", k, counts[k]))
	}
	t.note("Entries from %s to %s by type: %s.", from.Format(time.DateOnly), until.AddDate(0, 0, -1).Format(time.DateOnly), strings.Join(parts, ", "))
	slices.Reverse(t.rows)
	t.keepFirst(limit)
	return t, nil
}

// details renders the values of an entry as "key=value" pairs.
func details(d map[string]any) string {
	keys := make([]string, 0, len(d))
	for k := range d {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	parts := make([]string, 0, len(keys))
	for _, k := range keys {
		v := fmt.Sprint(d[k])
		if r := []rune(v); len(r) > 40 {
			v = string(r[:40]) + "…"
		}
		parts = append(parts, k+"="+v)
	}
	return strings.Join(parts, " ")
}

// --- payments ---------------------------------------------------------------

func toolPayments(ctx context.Context, e *env, args map[string]any) (*table, error) {
	from, err := domain.ParsePeriod(strArg(args, "month_from"))
	if err != nil {
		return nil, argErr("month_from must be YYYY-MM")
	}
	to, err := domain.ParsePeriod(strArg(args, "month_to"))
	if err != nil {
		return nil, argErr("month_to must be YYYY-MM")
	}
	if to.Start(time.UTC).Before(from.Start(time.UTC)) {
		from, to = to, from
	}
	// A payment belongs to the range by the month it is for or by the month
	// it was paid in (a utility bill is paid the month after).
	all, err := e.a.repos.Payments.List(ctx, domain.PaymentFilter{UserID: e.home.ID, From: from.AddMonths(-paidLaterMonths), To: to})
	if err != nil {
		return nil, err
	}
	in := func(p domain.Period) bool {
		return !p.Start(time.UTC).Before(from.Start(time.UTC)) && !p.Start(time.UTC).After(to.Start(time.UTC))
	}
	var list []*domain.Payment
	for _, p := range all {
		if in(p.Period) || in(domain.PeriodOf(p.PaidAt.In(e.loc))) {
			list = append(list, p)
		}
	}
	t := &table{headers: []string{"for_month", "kind", "category", "amount", "paid_on", "note"}}
	if len(list) == 0 {
		t.note("No payments for %s to %s or paid then.", from, to)
		return t, nil
	}
	totals := map[string]int64{}
	var keys []string
	for _, p := range list {
		for _, k := range []string{string(p.Currency), string(p.Kind) + " " + string(p.Currency)} {
			if _, ok := totals[k]; !ok {
				keys = append(keys, k)
			}
			totals[k] += p.Amount
		}
		t.add(p.Period.String(), string(p.Kind), p.Category, domain.FormatAmount(p.Amount)+" "+string(p.Currency),
			p.PaidAt.In(e.loc).Format(time.DateOnly), p.Note)
	}
	parts := make([]string, 0, len(keys))
	for _, k := range keys {
		parts = append(parts, k+" "+domain.FormatAmount(totals[k]))
	}
	t.note("Payments for %s to %s or paid then: %d. Totals: %s.", from, to, len(list), strings.Join(parts, "; "))
	return t, nil
}

// --- meter_readings ---------------------------------------------------------

func toolMeters(ctx context.Context, e *env, args map[string]any) (*table, error) {
	months, err := intArg(args, "months", 12)
	if err != nil {
		return nil, err
	}
	months = min(max(months, 1), 36)
	meters := e.settings.Meters
	if m := domain.MeterType(strArg(args, "meter")); m != "" {
		if !m.Valid() {
			return nil, argErr("unknown meter %q", m)
		}
		meters = []domain.MeterType{m}
	}
	t := &table{headers: []string{"meter", "month", "value", "unit", "used_since_previous", "submitted"}}
	if len(meters) == 0 {
		t.note("The home tracks no meters.")
		return t, nil
	}
	for _, m := range meters {
		hist, err := e.a.repos.MeterReadings.History(ctx, e.home.ID, m, months+1)
		if err != nil {
			return nil, err
		}
		slices.Reverse(hist) // oldest first
		unit := "m3"
		if m.Electricity() {
			unit = "kWh"
		}
		for i, r := range hist {
			used := "—"
			if i > 0 && hist[i-1].Period == r.Period.Prev() {
				used = strconv.FormatFloat(math.Round((r.Value-hist[i-1].Value)*1000)/1000, 'f', -1, 64)
			}
			if i == 0 && len(hist) > months {
				continue // only the base of the first month's consumption
			}
			submitted := "no"
			if r.SubmittedAt != nil {
				submitted = "yes"
			}
			t.add(string(m), r.Period.String(), strconv.FormatFloat(r.Value, 'f', -1, 64), unit, used, submitted)
		}
	}
	if len(t.rows) == 0 {
		t.note("No meter readings.")
	}
	return t, nil
}
