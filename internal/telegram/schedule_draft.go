package telegram

import (
	"context"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/go-telegram/bot/models"

	"github.com/Octanium91/home-bot-go/internal/devices"
	"github.com/Octanium91/home-bot-go/internal/domain"
	"github.com/Octanium91/home-bot-go/internal/fsm"
	"github.com/Octanium91/home-bot-go/internal/service"
)

// schedule_draft.go is the making of a schedule: once the params of the
// action are in (devices.go, nextParam), the when screen picks the kind
// and its days, times, interval or sun, and the conditions; the times are
// typed (stSchTime).

// stSchTime is the times of a schedule being typed.
const stSchTime fsm.State = "sch_time"

// Validation reasons of the schedules ("bot.validation.<reason>").
const (
	reasonScheduleTime = "schedule_time"
	reasonSchedulePast = "schedule_past"
)

// scheduleDraft is a schedule being made or changed (id 0: a new one).
type scheduleDraft struct {
	id    int64
	kind  string
	spec  domain.ScheduleSpec
	conds []domain.ScheduleCondition
}

// The kinds in the order of their buttons, and the steps of the
// interval and the sun offset.
var (
	draftKinds   = []string{domain.KindWeekly, domain.KindInterval, domain.KindMonthly, domain.KindSun, domain.KindOnce}
	everySteps   = []int{15, 30, 60, 120, 180, 360, 720}
	offsetSteps  = []int{-60, -30, -15, 0, 15, 30, 60}
	batterySteps = []int{20, 50, 80}
)

func newDraft() *scheduleDraft {
	return &scheduleDraft{kind: domain.KindWeekly, spec: domain.ScheduleSpec{Days: domain.EveryDay}}
}

// draftOf is a draft of a schedule to change.
func draftOf(s *domain.DeviceSchedule) *scheduleDraft {
	d := &scheduleDraft{id: s.ID, kind: s.Kind, spec: s.Spec, conds: slices.Clone(s.Conditions)}
	d.spec.Times = slices.Clone(s.Spec.Times)
	d.spec.MonthDays = slices.Clone(s.Spec.MonthDays)
	if d.spec.Days == 0 {
		d.spec.Days = domain.EveryDay
	}
	return d
}

// ready reports whether the draft says enough to be saved.
func (d *scheduleDraft) ready() bool {
	sp := &d.spec
	switch d.kind {
	case domain.KindWeekly:
		return len(sp.Times) > 0
	case domain.KindOnce:
		return sp.Date != "" && len(sp.Times) == 1
	case domain.KindMonthly:
		return len(sp.MonthDays) > 0 && len(sp.Times) > 0
	case domain.KindInterval:
		return sp.Every > 0
	case domain.KindSun:
		return sp.Sun != ""
	}
	return false
}

// usesDays: the kinds that run on weekdays.
func (d *scheduleDraft) usesDays() bool {
	return d.kind == domain.KindWeekly || d.kind == domain.KindInterval || d.kind == domain.KindSun
}

// setKind switches the draft to kind, with what it needs to start.
func (d *scheduleDraft) setKind(kind string, now time.Time) {
	d.kind = kind
	sp := &d.spec
	switch kind {
	case domain.KindInterval:
		if sp.Every == 0 {
			sp.Every, sp.From, sp.To = 60, 0, 24*60-1
		}
	case domain.KindSun:
		if sp.Sun == "" {
			sp.Sun = domain.Sunrise
		}
	case domain.KindOnce:
		if len(sp.Times) > 1 {
			sp.Times = sp.Times[:1]
		}
		if sp.Date == "" {
			// Today, or tomorrow when today's time has passed.
			day := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC)
			if len(sp.Times) == 1 && sp.Times[0] <= now.Hour()*60+now.Minute() {
				day = day.AddDate(0, 0, 1)
			}
			sp.Date = day.Format(time.DateOnly)
		}
	}
}

// cbDraft handles the buttons of a draft; false for the others.
func (b *Bot) cbDraft(ctx context.Context, c *call, parts []string) bool {
	switch parts[0] {
	case "k", "w", "wd", "ev", "su", "of", "t", "cn", "cg", "cb", "cs", "cx", "wb", "y", "x":
	default:
		return false
	}
	lang := c.lang
	token := part(parts, 1)
	p, ok := b.pending.get(token, c.actor.ID, b.now())
	if parts[0] == "x" {
		b.pending.drop(token)
		b.cancelInput(ctx, c)
		toast := b.t(lang, "devices.cancelled")
		switch {
		case ok && p.sched != nil && p.sched.id != 0:
			if s, err := b.deps.Schedules.Get(ctx, c.home.ID, p.sched.id); err == nil {
				text, kb := b.scheduleCard(ctx, c, s)
				b.answer(ctx, c, toast, false)
				b.edit(ctx, c, text, kb)
				return true
			}
			b.showSchedules(ctx, c, toast, p.device)
		case ok:
			b.showSchedules(ctx, c, toast, p.device)
		default:
			text, kb := b.devicesScreen(ctx, c)
			b.answer(ctx, c, toast, false)
			b.edit(ctx, c, text, kb)
		}
		return true
	}
	if !ok || p.sched == nil {
		b.answer(ctx, c, b.t(lang, "devices.expired"), true)
		return true
	}
	d := p.sched
	sp := &d.spec
	loc := c.home.Location()
	arg := part(parts, 2)
	n, _ := strconv.Atoi(arg)
	switch parts[0] {
	case "k":
		if !slices.Contains(draftKinds, arg) {
			b.answer(ctx, c, b.t(lang, "core.invalid_choice"), false)
			return true
		}
		d.setKind(arg, b.now().In(loc))
	case "w":
		switch arg {
		case "d":
			sp.Days = domain.EveryDay
		case "wd":
			sp.Days = daysWeekdays
		case "we":
			sp.Days = daysWeekends
		}
	case "wd":
		if n < 0 || n > 6 || arg == "" {
			b.answer(ctx, c, b.t(lang, "core.invalid_choice"), false)
			return true
		}
		if sp.Days^(1<<n) == 0 {
			b.answer(ctx, c, b.t(lang, "devices.sch_one_day"), true)
			return true
		}
		sp.Days ^= 1 << n
	case "ev":
		if !slices.Contains(everySteps, n) {
			b.answer(ctx, c, b.t(lang, "core.invalid_choice"), false)
			return true
		}
		sp.Every = n
	case "su":
		sp.Sun = domain.Sunrise
		if arg == "s" {
			sp.Sun = domain.Sunset
		}
	case "of":
		if !slices.Contains(offsetSteps, n) {
			b.answer(ctx, c, b.t(lang, "core.invalid_choice"), false)
			return true
		}
		sp.Offset = n
	case "t":
		b.answer(ctx, c, "", false)
		b.startInput(ctx, c, stSchTime, map[string]any{"token": token})
		return true
	case "cn":
		b.answer(ctx, c, "", false)
		b.conditionScreen(ctx, c, token, p)
		return true
	case "cg", "cb", "cs":
		if len(d.conds) >= domain.MaxConditions {
			b.answer(ctx, c, b.t(lang, "core.invalid_choice"), false)
			return true
		}
		cond, ok := b.pickedCondition(c, p, parts)
		if !ok {
			b.answer(ctx, c, b.t(lang, "core.invalid_choice"), false)
			return true
		}
		// One condition per subject: a new one replaces the old.
		d.conds = slices.DeleteFunc(d.conds, func(x domain.ScheduleCondition) bool {
			return x.Kind == cond.Kind && x.State == cond.State
		})
		d.conds = append(d.conds, cond)
	case "cx":
		if n < 0 || n >= len(d.conds) {
			b.answer(ctx, c, b.t(lang, "core.invalid_choice"), false)
			return true
		}
		d.conds = slices.Delete(d.conds, n, n+1)
	case "wb":
		b.cancelInput(ctx, c)
	case "y":
		b.saveDraft(ctx, c, token, p)
		return true
	}
	b.answer(ctx, c, "", false)
	b.whenScreen(ctx, c, token)
	return true
}

// saveDraft saves a draft and shows the schedule.
func (b *Bot) saveDraft(ctx context.Context, c *call, token string, p *pendingAction) {
	lang := c.lang
	d := p.sched
	if !d.ready() {
		b.answer(ctx, c, b.t(lang, "devices.sch_no_time"), true)
		return
	}
	s := &domain.DeviceSchedule{ID: d.id, HomeID: c.home.ID, DeviceID: p.device, Action: p.action, Params: p.params,
		Kind: d.kind, Spec: d.spec, Conditions: slices.Clone(d.conds)}
	s.Spec.Times = slices.Clone(d.spec.Times)
	s.Spec.MonthDays = slices.Clone(d.spec.MonthDays)
	toast := b.t(lang, "devices.sch_saved")
	var err error
	if d.id == 0 {
		err = b.deps.Schedules.Add(ctx, c.actor, s)
	} else {
		var old *domain.DeviceSchedule
		if old, err = b.deps.Schedules.Get(ctx, c.home.ID, d.id); err == nil {
			s.Enabled, s.PausedWhy, s.Report = old.Enabled, old.PausedWhy, old.Report
			if old.CreatedBy != c.actor.ID {
				toast = b.t(lang, "devices.sch_now_yours")
			}
			err = b.deps.Schedules.Change(ctx, c.actor, s)
		}
	}
	if err != nil {
		if msg, ok := b.scheduleError(lang, c.actor, err); ok {
			b.answer(ctx, c, msg, true)
			return
		}
		b.reportError(ctx, c, err)
		return
	}
	b.pending.drop(token)
	b.cancelInput(ctx, c)
	if fresh, err := b.deps.Schedules.Get(ctx, c.home.ID, s.ID); err == nil {
		s = fresh
	}
	text, kb := b.scheduleCard(ctx, c, s)
	b.answer(ctx, c, toast, false)
	b.edit(ctx, c, text, kb)
}

// whenScreen asks when a schedule being made runs, then to save it.
func (b *Bot) whenScreen(ctx context.Context, c *call, token string) {
	lang := c.lang
	p, ok := b.pending.get(token, c.actor.ID, b.now())
	if !ok || p.sched == nil {
		b.edit(ctx, c, b.t(lang, "devices.expired"), nil)
		return
	}
	v, ok := b.deps.Devices.Get(c.home.ID, p.device)
	if !ok {
		b.pending.drop(token)
		b.edit(ctx, c, b.t(lang, "devices.gone"), nil)
		return
	}
	d := p.sched
	sp := &d.spec
	lines := []string{"⏰ " + v.Name(lang) + " · " + b.actionTitle(lang, &v, p.action, p.params), ""}
	lines = append(lines, b.t(lang, "devices.sch_when", map[string]any{"When": b.scheduleWhen(lang, d.kind, sp)}))
	if conds := b.conditionsText(lang, &v, d.conds); conds != "" {
		lines = append(lines, conds)
	}
	if d.kind == domain.KindSun {
		loc := c.home.Location()
		if rise, set, ok := b.deps.Schedules.SunToday(ctx, c.home.ID); ok {
			lines = append(lines, b.t(lang, "devices.sch_sun_today", map[string]any{
				"Rise": rise.In(loc).Format("15:04"), "Set": set.In(loc).Format("15:04")}))
		} else {
			lines = append(lines, b.t(lang, "devices.sch_no_place"))
		}
	}
	if d.ready() {
		lines = append(lines, "", b.t(lang, "devices.sch_unattended"))
	} else {
		lines = append(lines, b.t(lang, "devices.sch_hint_"+d.kind))
	}

	mark := func(on bool, label string) string {
		if on {
			return "✅" + label
		}
		return label
	}
	var kinds []models.InlineKeyboardButton
	for _, k := range draftKinds {
		kinds = append(kinds, btn(mark(d.kind == k, b.t(lang, "devices.sch_kind_"+k)), cbSchedules+"k:"+token+":"+k))
	}
	rows := [][]models.InlineKeyboardButton{kinds[:3], kinds[3:]}
	if d.usesDays() {
		var dayRow []models.InlineKeyboardButton
		for _, wd := range weekOrder {
			label := mark(sp.Days&(1<<wd) != 0, b.t(lang, "devices.wd_"+strconv.Itoa(int(wd))))
			dayRow = append(dayRow, btn(label, cbSchedules+"wd:"+token+":"+strconv.Itoa(int(wd))))
		}
		w := cbSchedules + "w:" + token + ":"
		rows = append(rows, dayRow[:4], dayRow[4:],
			row(btn(b.t(lang, "devices.sch_every_day"), w+"d"), btn(b.t(lang, "devices.sch_weekdays"), w+"wd"),
				btn(b.t(lang, "devices.sch_weekends"), w+"we")))
	}
	switch d.kind {
	case domain.KindInterval:
		var every []models.InlineKeyboardButton
		for _, m := range everySteps {
			every = append(every, btn(mark(sp.Every == m, b.durationText(lang, m)), cbSchedules+"ev:"+token+":"+strconv.Itoa(m)))
		}
		rows = append(rows, every[:4], every[4:])
	case domain.KindSun:
		rows = append(rows, row(
			btn(mark(sp.Sun == domain.Sunrise, b.t(lang, "devices.sch_btn_sunrise")), cbSchedules+"su:"+token+":r"),
			btn(mark(sp.Sun == domain.Sunset, b.t(lang, "devices.sch_btn_sunset")), cbSchedules+"su:"+token+":s")))
		var offs []models.InlineKeyboardButton
		for _, m := range offsetSteps {
			label := "±0"
			if m > 0 {
				label = "+" + strconv.Itoa(m)
			} else if m < 0 {
				label = "−" + strconv.Itoa(-m)
			}
			offs = append(offs, btn(mark(sp.Offset == m, label), cbSchedules+"of:"+token+":"+strconv.Itoa(m)))
		}
		rows = append(rows, offs[:4], offs[4:])
	}
	if d.kind != domain.KindSun {
		rows = append(rows, row(btn(b.t(lang, "devices.sch_btn_time_"+d.kind), cbSchedules+"t:"+token)))
	}
	for i, cond := range d.conds {
		rows = append(rows, row(btn("✖ "+devices.Clean(devices.CondText(b.tr, lang, &v, cond, nil), 40),
			cbSchedules+"cx:"+token+":"+strconv.Itoa(i))))
	}
	if len(d.conds) < domain.MaxConditions {
		rows = append(rows, row(btn(b.t(lang, "devices.sch_btn_condition"), cbSchedules+"cn:"+token)))
	}
	if d.ready() {
		rows = append(rows, row(btn(b.t(lang, "devices.sch_btn_save"), cbSchedules+"y:"+token)))
	}
	rows = append(rows, b.cancelRow(lang, cbSchedules+"x:"+token))
	b.edit(ctx, c, strings.Join(lines, "\n"), keyboard(rows...))
}

// conditionStates lists the states of a device a condition can be on.
func conditionStates(v *devices.View) []*devices.StateDef {
	if v.Manifest == nil {
		return nil
	}
	var out []*devices.StateDef
	for i := range v.Manifest.States {
		if d := &v.Manifest.States[i]; d.Type == devices.TypeBool || d.Type == devices.TypeEnum {
			out = append(out, d)
		}
	}
	return out
}

// stateValues are the values of a state a condition can want.
func stateValues(d *devices.StateDef) []string {
	if d.Type == devices.TypeBool {
		return []string{"true", "false"}
	}
	return d.Values
}

// conditionScreen offers the conditions: the grid and the battery when the
// home knows them, the states of the device.
func (b *Bot) conditionScreen(ctx context.Context, c *call, token string, p *pendingAction) {
	lang := c.lang
	v, ok := b.deps.Devices.Get(c.home.ID, p.device)
	if !ok {
		b.edit(ctx, c, b.t(lang, "devices.gone"), nil)
		return
	}
	var rows [][]models.InlineKeyboardButton
	if b.deps.Schedules.PowerKnown(ctx) {
		rows = append(rows, row(
			btn(b.t(lang, "devices.cond_btn_grid_on"), cbSchedules+"cg:"+token+":on"),
			btn(b.t(lang, "devices.cond_btn_grid_off"), cbSchedules+"cg:"+token+":off")))
		for _, kind := range []string{"min", "max"} {
			var r []models.InlineKeyboardButton
			for _, n := range batterySteps {
				r = append(r, btn(b.t(lang, "devices.cond_battery_"+kind, map[string]any{"N": n}),
					cbSchedules+"cb:"+token+":"+kind+":"+strconv.Itoa(n)))
			}
			rows = append(rows, r)
		}
	}
	for i, st := range conditionStates(&v) {
		var r []models.InlineKeyboardButton
		for j, x := range stateValues(st) {
			label := devices.CondText(b.tr, lang, &v, domain.ScheduleCondition{Kind: domain.CondState, State: st.ID, Value: x}, nil)
			r = append(r, btn(devices.Clean(label, 40), cbSchedules+"cs:"+token+":"+strconv.Itoa(i)+":"+strconv.Itoa(j)))
		}
		for k := 0; k < len(r); k += 2 {
			rows = append(rows, r[k:min(k+2, len(r))])
		}
	}
	text := b.t(lang, "devices.cond_pick")
	if len(rows) == 0 {
		text = b.t(lang, "devices.cond_none")
	}
	rows = append(rows, b.backRow(lang, cbSchedules+"wb:"+token))
	b.edit(ctx, c, text, keyboard(rows...))
}

// pickedCondition is the condition of a button of conditionScreen.
func (b *Bot) pickedCondition(c *call, p *pendingAction, parts []string) (domain.ScheduleCondition, bool) {
	switch parts[0] {
	case "cg":
		v := part(parts, 2)
		return domain.ScheduleCondition{Kind: domain.CondGrid, Value: v}, v == "on" || v == "off"
	case "cb":
		n, err := strconv.Atoi(part(parts, 3))
		if err != nil || !slices.Contains(batterySteps, n) {
			return domain.ScheduleCondition{}, false
		}
		switch part(parts, 2) {
		case "min":
			return domain.ScheduleCondition{Kind: domain.CondBatteryMin, Number: n}, true
		case "max":
			return domain.ScheduleCondition{Kind: domain.CondBatteryMax, Number: n}, true
		}
	case "cs":
		v, ok := b.deps.Devices.Get(c.home.ID, p.device)
		if !ok {
			return domain.ScheduleCondition{}, false
		}
		states := conditionStates(&v)
		i, err1 := strconv.Atoi(part(parts, 2))
		j, err2 := strconv.Atoi(part(parts, 3))
		if err1 != nil || err2 != nil || i < 0 || i >= len(states) {
			return domain.ScheduleCondition{}, false
		}
		values := stateValues(states[i])
		if j < 0 || j >= len(values) {
			return domain.ScheduleCondition{}, false
		}
		return domain.ScheduleCondition{Kind: domain.CondState, State: states[i].ID, Value: values[j]}, true
	}
	return domain.ScheduleCondition{}, false
}

// reClock is a time alone: "7:30", "07.30", "07.10".
var reClock = regexp.MustCompile(`^([01]?\d|2[0-3])[:.]([0-5]\d)$`)

// clockMinute reads a time alone; false when word is not one.
func clockMinute(word string) (int, bool) {
	m := reClock.FindStringSubmatch(strings.Trim(word, ",;"))
	if m == nil {
		return 0, false
	}
	h, _ := strconv.Atoi(m[1])
	mi, _ := strconv.Atoi(m[2])
	return h*60 + mi, true
}

// lastDayWords name the last day of a month.
var lastDayWords = map[string]bool{"last": true, "останній": true, "остання": true, "последний": true, "последнее": true}

// parseTimes reads the times typed for a schedule of kind into sp: the
// times of day (weekly), the days of the month and times (monthly), the
// window "08:00-20:00" (interval). A time is a word like 7:30 or 07.10
// (ten past seven, not a date).
func parseTimes(kind, text string, sp *domain.ScheduleSpec) bool {
	words := strings.FieldsFunc(text, func(r rune) bool {
		return r == ' ' || r == ',' || r == ';' || r == '\n' || r == '\t'
	})
	switch kind {
	case domain.KindWeekly:
		var times []int
		for _, w := range words {
			m, ok := clockMinute(w)
			if !ok {
				return false
			}
			times = append(times, m)
		}
		if len(times) == 0 || len(times) > domain.MaxTimes {
			return false
		}
		slices.Sort(times)
		sp.Times = slices.Compact(times)
		return true
	case domain.KindMonthly:
		var days, times []int
		for _, w := range words {
			if m, ok := clockMinute(w); ok {
				times = append(times, m)
				continue
			}
			if lastDayWords[strings.ToLower(w)] {
				days = append(days, domain.LastDay)
				continue
			}
			n, err := strconv.Atoi(w)
			if err != nil || n < 1 || n > 31 {
				return false
			}
			days = append(days, n)
		}
		if len(days) == 0 || len(times) == 0 || len(times) > domain.MaxTimes {
			return false
		}
		slices.Sort(days)
		slices.Sort(times)
		sp.MonthDays, sp.Times = slices.Compact(days), slices.Compact(times)
		return true
	case domain.KindInterval:
		ends := strings.FieldsFunc(text, func(r rune) bool { return r == ' ' || r == '-' || r == '–' || r == '—' })
		if len(ends) != 2 {
			return false
		}
		from, ok1 := clockMinute(ends[0])
		to, ok2 := clockMinute(ends[1])
		if !ok1 || !ok2 || to < from {
			return false
		}
		sp.From, sp.To = from, to
		return true
	}
	return false
}

// parseScheduleTime reads the time typed for a once schedule: the day and
// the time ("12.12 07:30", "tomorrow 7:30"), or a time alone (today, or
// tomorrow when it has passed). The time is the last word when it looks
// like one, so "07.10" is ten past seven. now is in the home's zone; the
// day comes back as midnight UTC.
func parseScheduleTime(text string, now time.Time) (minute int, day time.Time, ok bool) {
	words := strings.Fields(text)
	if len(words) == 0 {
		return 0, time.Time{}, false
	}
	minute, isClock := clockMinute(words[len(words)-1])
	if !isClock {
		_, w := service.ParseWhen(text, now)
		return w.Minutes, w.Date, w.Minutes >= 0 && !w.Date.IsZero()
	}
	today := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC)
	if len(words) == 1 {
		day = today
		if minute <= now.Hour()*60+now.Minute() {
			day = today.AddDate(0, 0, 1)
		}
		return minute, day, true
	}
	rest, w := service.ParseWhen(strings.Join(words[:len(words)-1], " "), now)
	if w.Date.IsZero() || w.Minutes >= 0 || strings.TrimSpace(rest) != "" {
		return 0, time.Time{}, false
	}
	return minute, w.Date, true
}

// registerScheduleStates registers the typed times of a schedule.
func (b *Bot) registerScheduleStates() {
	b.registerTextInput(stSchTime, textInput{
		prompt: func(_ context.Context, c *call, s *fsm.Session) (string, *models.InlineKeyboardMarkup) {
			token, _ := s.Data["token"].(string)
			kind := domain.KindWeekly
			if p, ok := b.pending.get(token, c.actor.ID, b.now()); ok && p.sched != nil {
				kind = p.sched.kind
			}
			return b.t(c.lang, "devices.sch_prompt_"+kind), keyboard(b.cancelRow(c.lang, cbSchedules+"wb:"+token))
		},
		apply: func(_ context.Context, c *call, s *fsm.Session, text string) error {
			token, _ := s.Data["token"].(string)
			p, ok := b.pending.get(token, c.actor.ID, b.now())
			if !ok || p.sched == nil {
				return nil // done says it expired
			}
			d := p.sched
			if d.kind != domain.KindOnce {
				if !parseTimes(d.kind, text, &d.spec) {
					return &service.ValidationError{Reason: reasonScheduleTime + "_" + d.kind}
				}
				return nil
			}
			loc := c.home.Location()
			now := b.now().In(loc)
			minute, day, ok := parseScheduleTime(text, now)
			if !ok {
				return &service.ValidationError{Reason: reasonScheduleTime + "_" + d.kind}
			}
			if at := time.Date(day.Year(), day.Month(), day.Day(), minute/60, minute%60, 0, 0, loc); !at.After(now) {
				return &service.ValidationError{Reason: reasonSchedulePast}
			}
			d.spec.Date, d.spec.Times = day.Format(time.DateOnly), []int{minute}
			return nil
		},
		done: func(ctx context.Context, c *call, s *fsm.Session) {
			token, _ := s.Data["token"].(string)
			b.whenScreen(ctx, c, token)
		},
	})
}
