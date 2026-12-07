package telegram

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/go-telegram/bot/models"

	"github.com/Octanium91/home-bot-go/internal/devices"
	"github.com/Octanium91/home-bot-go/internal/domain"
)

// schedules.go is ⏰ Schedules of the devices ("sch:" callbacks): an action
// of a device at times of the home — on weekdays, every N minutes, on days
// of the month, at the sunrise or the sunset, or once — when its
// conditions hold (devices.Schedules). Everybody sees them; the owner
// keeps any, a helper those of the actions they may use. A new one is an
// action filled in as on the card (the params), then when
// (schedule_draft.go).

// DeviceSchedules keeps the schedules of the devices (devices.Schedules).
type DeviceSchedules interface {
	List(ctx context.Context, homeID int64) ([]*domain.DeviceSchedule, error)
	Get(ctx context.Context, homeID, id int64) (*domain.DeviceSchedule, error)
	LastRuns(ctx context.Context, homeID int64) (map[int64]*domain.ScheduleRun, error)
	Add(ctx context.Context, u *domain.User, s *domain.DeviceSchedule) error
	Change(ctx context.Context, u *domain.User, s *domain.DeviceSchedule) error
	SetEnabled(ctx context.Context, u *domain.User, homeID, id int64, on bool) (*domain.DeviceSchedule, error)
	SetReport(ctx context.Context, u *domain.User, homeID, id int64, report string) (*domain.DeviceSchedule, error)
	Remove(ctx context.Context, u *domain.User, homeID, id int64) error
	MayManage(u *domain.User, s *domain.DeviceSchedule) bool
	// NextRun is the next time of a schedule; SunToday the sunrise and
	// the sunset at the home today; PowerKnown whether the grid and the
	// battery are known (conditions on them can hold).
	NextRun(ctx context.Context, s *domain.DeviceSchedule) (time.Time, bool)
	SunToday(ctx context.Context, homeID int64) (rise, set time.Time, ok bool)
	PowerKnown(ctx context.Context) bool
}

// cbSchedules prefixes the buttons of the schedules:
//
//	sch:l (all of the home) | sch:l:<device> | sch:c:<id> (a card; domain.CBSchedule)
//	sch:n:<device> (new: pick the action) | sch:na:<device>:<action>
//	sch:e:<id> (change when) | sch:p:<id> | sch:r:<id> (pause, resume)
//	sch:rf:<id> | sch:ra:<id> (report the failures only, or all) | sch:rq:<id> (failures only, from a report)
//	sch:rm:<id> | sch:rmy:<id> (remove)
//	a draft (schedule_draft.go), by its token:
//	sch:k:<t>:<kind> | sch:w:<t>:d|wd|we | sch:wd:<t>:<0-6> | sch:ev:<t>:<minutes>
//	sch:su:<t>:r|s | sch:of:<t>:<minutes> | sch:t:<t> (type) | sch:cn:<t> (add a condition)
//	sch:cg:<t>:on|off | sch:cb:<t>:min|max:<n> | sch:cs:<t>:<state>:<value> | sch:cx:<t>:<i>
//	sch:wb:<t> (back to when) | sch:y:<t> (save) | sch:x:<t> (cancel)
const cbSchedules = "sch:"

// weekOrder lists the weekdays from Monday.
var weekOrder = []time.Weekday{time.Monday, time.Tuesday, time.Wednesday, time.Thursday, time.Friday, time.Saturday, time.Sunday}

const (
	daysWeekdays = 1<<time.Monday | 1<<time.Tuesday | 1<<time.Wednesday | 1<<time.Thursday | 1<<time.Friday
	daysWeekends = 1<<time.Saturday | 1<<time.Sunday
)

// daysText renders weekdays.
func (b *Bot) daysText(lang domain.Language, days int) string {
	switch days {
	case domain.EveryDay:
		return b.t(lang, "devices.sch_every_day")
	case daysWeekdays:
		return b.t(lang, "devices.sch_weekdays")
	case daysWeekends:
		return b.t(lang, "devices.sch_weekends")
	}
	var names []string
	for _, d := range weekOrder {
		if days&(1<<d) != 0 {
			names = append(names, b.t(lang, "devices.wd_"+strconv.Itoa(int(d))))
		}
	}
	return strings.Join(names, ", ")
}

func hhmm(minute int) string {
	return fmt.Sprintf("%02d:%02d", minute/60, minute%60)
}

func timesText(times []int) string {
	out := make([]string, len(times))
	for i, m := range times {
		out[i] = hhmm(m)
	}
	return strings.Join(out, ", ")
}

// durationText renders minutes: "15 min", "2 h", "1 h 30 min".
func (b *Bot) durationText(lang domain.Language, minutes int) string {
	h, m := minutes/60, minutes%60
	switch {
	case h == 0:
		return b.t(lang, "devices.dur_min", map[string]any{"N": m})
	case m == 0:
		return b.t(lang, "devices.dur_h", map[string]any{"N": h})
	}
	return b.t(lang, "devices.dur_h", map[string]any{"N": h}) + " " + b.t(lang, "devices.dur_min", map[string]any{"N": m})
}

// scheduleWhen renders when a schedule runs: "weekdays, 07:30, 19:00",
// "every 2 h, 08:00–20:00, every day", "sunset +30 min, weekends".
func (b *Bot) scheduleWhen(lang domain.Language, kind string, sp *domain.ScheduleSpec) string {
	switch kind {
	case domain.KindOnce:
		day, err := time.Parse(time.DateOnly, sp.Date)
		text := "?"
		if err == nil {
			text = b.shortDate(lang, day)
		}
		if len(sp.Times) > 0 {
			text += ", " + hhmm(sp.Times[0])
		}
		return text
	case domain.KindInterval:
		return b.t(lang, "devices.sch_every", map[string]any{"Every": b.durationText(lang, sp.Every)}) +
			", " + hhmm(sp.From) + "–" + hhmm(sp.To) + ", " + b.daysText(lang, sp.Days)
	case domain.KindMonthly:
		var days []string
		last := false
		for _, d := range sp.MonthDays {
			if d == domain.LastDay {
				last = true
			} else {
				days = append(days, strconv.Itoa(d))
			}
		}
		if last {
			days = append(days, b.t(lang, "devices.sch_last_day"))
		}
		text := b.t(lang, "devices.sch_month_days", map[string]any{"Days": strings.Join(days, ", ")})
		if len(days) == 0 {
			text = b.t(lang, "devices.sch_month_days_none")
		}
		if len(sp.Times) > 0 {
			text += ", " + timesText(sp.Times)
		}
		return text
	case domain.KindSun:
		text := b.t(lang, "devices.sch_"+sp.Sun)
		if sp.Offset != 0 {
			sign := "+"
			if sp.Offset < 0 {
				sign = "−"
			}
			text += " " + sign + b.durationText(lang, abs(sp.Offset))
		}
		return text + ", " + b.daysText(lang, sp.Days)
	}
	text := b.daysText(lang, sp.Days)
	if len(sp.Times) > 0 {
		text += ", " + timesText(sp.Times)
	}
	return text
}

func abs(n int) int {
	if n < 0 {
		return -n
	}
	return n
}

// actionTitle is the title of a schedule's action, with its params.
func (b *Bot) actionTitle(lang domain.Language, v *devices.View, action string, params map[string]any) string {
	return devices.ActionLabel(b.tr, lang, v, action, params)
}

// conditionsText renders the conditions of a schedule: "If: grid on, …";
// "" without any.
func (b *Bot) conditionsText(lang domain.Language, v *devices.View, conds []domain.ScheduleCondition) string {
	if len(conds) == 0 {
		return ""
	}
	parts := make([]string, len(conds))
	for i, c := range conds {
		parts[i] = devices.CondText(b.tr, lang, v, c, nil)
	}
	return b.t(lang, "devices.sch_if", map[string]any{"Conds": strings.Join(parts, "; ")})
}

// mayAddSchedule: whoever may use an action of the device may schedule it.
func mayAddSchedule(u *domain.User, v *devices.View) bool {
	if v.Manifest == nil {
		return false
	}
	for i := range v.Manifest.Actions {
		if v.MayUse(u, v.Manifest.Actions[i].ID) {
			return true
		}
	}
	return false
}

// schedulesLine is the button of the schedules of the home on 📡 Devices:
// "" without any.
func (b *Bot) schedulesLine(ctx context.Context, c *call) string {
	if b.deps.Schedules == nil {
		return ""
	}
	list, err := b.deps.Schedules.List(ctx, c.home.ID)
	if err != nil || len(list) == 0 {
		return ""
	}
	return b.t(c.lang, "devices.sch_btn_all", map[string]any{"Count": len(list)})
}

// schedulesScreen lists the schedules of a device, or of the home (v nil),
// with the next time of each.
func (b *Bot) schedulesScreen(ctx context.Context, c *call, v *devices.View) (string, *models.InlineKeyboardMarkup, error) {
	lang := c.lang
	all, err := b.deps.Schedules.List(ctx, c.home.ID)
	if err != nil {
		return "", nil, err
	}
	list := all
	title := b.t(lang, "devices.sch_title_all")
	back := cbDevices + "list"
	if v != nil {
		list = nil
		for _, s := range all {
			if s.DeviceID == v.ID {
				list = append(list, s)
			}
		}
		title = b.t(lang, "devices.sch_title", map[string]any{"Device": v.Name(lang)})
		back = domain.CBDevice + strconv.FormatInt(v.ID, 10)
	}
	lines := []string{title}
	if len(list) == 0 {
		lines = append(lines, "", b.t(lang, "devices.sch_empty"))
	}
	loc := c.home.Location()
	var rows [][]models.InlineKeyboardButton
	for _, s := range list {
		dv := v
		if dv == nil {
			if x, ok := b.deps.Devices.Get(c.home.ID, s.DeviceID); ok {
				dv = &x
			}
		}
		mark, when := "⏰", b.scheduleWhen(lang, s.Kind, &s.Spec)
		if !s.Enabled {
			mark = "⏸"
		} else if next, ok := b.deps.Schedules.NextRun(ctx, s); ok {
			when = b.clock(lang, loc, next)
		}
		label := mark + " " + when + " · " + b.actionTitle(lang, dv, s.Action, s.Params)
		if v == nil && dv != nil {
			label += " · " + dv.Name(lang)
		}
		rows = append(rows, row(btn(devices.Clean(label, 60), domain.CBSchedule+strconv.FormatInt(s.ID, 10))))
	}
	if v != nil && mayAddSchedule(c.actor, v) && len(all) < domain.MaxSchedules {
		rows = append(rows, row(btn(b.t(lang, "devices.sch_btn_new"), cbSchedules+"n:"+strconv.FormatInt(v.ID, 10))))
	}
	rows = append(rows, b.backRow(lang, back))
	return strings.Join(lines, "\n"), keyboard(rows...), nil
}

// scheduleCard shows a schedule.
func (b *Bot) scheduleCard(ctx context.Context, c *call, s *domain.DeviceSchedule) (string, *models.InlineKeyboardMarkup) {
	lang := c.lang
	loc := c.home.Location()
	var view *devices.View
	if v, ok := b.deps.Devices.Get(c.home.ID, s.DeviceID); ok {
		view = &v
	}
	name := "?"
	if view != nil {
		name = view.Name(lang)
	}
	lines := []string{"⏰ " + name + " · " + b.actionTitle(lang, view, s.Action, s.Params),
		b.t(lang, "devices.sch_when", map[string]any{"When": b.scheduleWhen(lang, s.Kind, &s.Spec)})}
	if conds := b.conditionsText(lang, view, s.Conditions); conds != "" {
		lines = append(lines, conds)
	}
	if s.Enabled {
		if next, ok := b.deps.Schedules.NextRun(ctx, s); ok {
			lines = append(lines, b.t(lang, "devices.sch_next", map[string]any{"At": b.clock(lang, loc, next)}))
		}
	} else {
		lines = append(lines, b.t(lang, "devices.sch_paused_"+s.PausedWhy))
	}
	if runs, err := b.deps.Schedules.LastRuns(ctx, c.home.ID); err == nil {
		if run, ok := runs[s.ID]; ok {
			line := b.t(lang, "devices.sch_last_"+run.Status, map[string]any{"At": b.clock(lang, loc, run.DueAt)})
			switch {
			case run.Status == domain.RunSkipped:
				var skip domain.SkippedText
				if json.Unmarshal([]byte(run.Text), &skip) == nil {
					line += " — " + devices.CondText(b.tr, lang, view, skip.Cond, &skip.Now)
				}
			case run.Status == domain.RunMissed && run.Text != "":
				line += " — " + b.t(lang, "devices.sch_why_"+run.Text)
			case run.Text != "":
				line += " — " + run.Text
			}
			lines = append(lines, line)
		}
	}
	if u, err := b.deps.Repos.Users.GetByID(ctx, s.CreatedBy); err == nil {
		lines = append(lines, b.t(lang, "devices.sch_runs_as", map[string]any{"Name": u.DisplayName()}))
	}
	report := "devices.sch_report_all"
	if s.Report == domain.ReportFailures {
		report = "devices.sch_report_failures"
	}
	lines = append(lines, b.t(lang, report))

	id := strconv.FormatInt(s.ID, 10)
	var rows [][]models.InlineKeyboardButton
	if b.deps.Schedules.MayManage(c.actor, s) {
		toggle := btn(b.t(lang, "devices.sch_btn_pause"), cbSchedules+"p:"+id)
		if !s.Enabled {
			toggle = btn(b.t(lang, "devices.sch_btn_resume"), cbSchedules+"r:"+id)
		}
		rows = append(rows, row(toggle, btn(b.t(lang, "devices.sch_btn_when"), cbSchedules+"e:"+id)))
		rep := btn(b.t(lang, "devices.sch_btn_failures_only"), cbSchedules+"rf:"+id)
		if s.Report == domain.ReportFailures {
			rep = btn(b.t(lang, "devices.sch_btn_report_all"), cbSchedules+"ra:"+id)
		}
		rows = append(rows, row(rep, btn(b.t(lang, "devices.sch_btn_remove"), cbSchedules+"rm:"+id)))
	}
	rows = append(rows, b.backRow(lang, cbSchedules+"l:"+strconv.FormatInt(s.DeviceID, 10)))
	return strings.Join(lines, "\n"), keyboard(rows...)
}

// localDay is the day of t in loc as midnight UTC (how dates are kept).
func localDay(t time.Time, loc *time.Location) time.Time {
	l := t.In(loc)
	return time.Date(l.Year(), l.Month(), l.Day(), 0, 0, 0, 0, time.UTC)
}

// cbSchedule handles the "sch:" buttons.
func (b *Bot) cbSchedule(ctx context.Context, c *call, arg string) {
	lang := c.lang
	if b.deps.Devices == nil || b.deps.Schedules == nil {
		b.answer(ctx, c, b.t(lang, "core.invalid_choice"), false)
		return
	}
	parts := strings.Split(arg, ":")
	if b.cbDraft(ctx, c, parts) {
		return
	}
	show := func(toast, text string, kb *models.InlineKeyboardMarkup) {
		b.answer(ctx, c, toast, false)
		b.edit(ctx, c, text, kb)
	}
	id, _ := strconv.ParseInt(part(parts, 1), 10, 64)
	device := func() (*devices.View, bool) {
		v, ok := b.deps.Devices.Get(c.home.ID, id)
		if !ok {
			text, kb := b.devicesScreen(ctx, c)
			show(b.t(lang, "devices.gone"), text, kb)
			return nil, false
		}
		return &v, true
	}
	schedule := func() (*domain.DeviceSchedule, bool) {
		s, err := b.deps.Schedules.Get(ctx, c.home.ID, id)
		if errors.Is(err, domain.ErrNotFound) {
			b.answer(ctx, c, b.t(lang, "devices.sch_gone"), true)
			return nil, false
		}
		if err != nil {
			b.reportError(ctx, c, err)
			return nil, false
		}
		return s, true
	}
	card := func(toast string, s *domain.DeviceSchedule) {
		text, kb := b.scheduleCard(ctx, c, s)
		show(toast, text, kb)
	}
	failed := func(err error) {
		if msg, ok := b.scheduleError(lang, c.actor, err); ok {
			b.answer(ctx, c, msg, true)
			return
		}
		b.reportError(ctx, c, err)
	}

	switch parts[0] {
	case "l":
		b.showSchedules(ctx, c, "", id)
	case "c":
		if s, ok := schedule(); ok {
			card("", s)
		}
	case "n":
		v, ok := device()
		if !ok {
			return
		}
		if !mayAddSchedule(c.actor, v) {
			b.deny(ctx, c)
			return
		}
		sid := strconv.FormatInt(v.ID, 10)
		var actions []models.InlineKeyboardButton
		for i := range v.Manifest.Actions {
			a := &v.Manifest.Actions[i]
			if v.MayUse(c.actor, a.ID) {
				actions = append(actions, btn(a.TitleIn(lang), cbSchedules+"na:"+sid+":"+a.ID))
			}
		}
		var rows [][]models.InlineKeyboardButton
		for i := 0; i < len(actions); i += 2 {
			rows = append(rows, actions[i:min(i+2, len(actions))])
		}
		rows = append(rows, b.cancelRow(lang, cbSchedules+"l:"+sid))
		show("", "⏰ "+v.Name(lang)+"\n\n"+b.t(lang, "devices.sch_pick_action"), keyboard(rows...))
	case "na":
		v, ok := device()
		if !ok {
			return
		}
		action := part(parts, 2)
		if v.Manifest == nil || !v.MayUse(c.actor, action) {
			b.deny(ctx, c)
			return
		}
		if _, ok := v.Manifest.Action(action); !ok {
			b.answer(ctx, c, b.t(lang, "devices.gone"), true)
			return
		}
		b.cancelInput(ctx, c)
		token := b.pending.put(&pendingAction{homeID: c.home.ID, device: v.ID, actor: c.actor.ID, action: action,
			params: map[string]any{}, at: b.now(), sched: newDraft()})
		b.answer(ctx, c, "", false)
		b.askParam(ctx, c, token)
	case "e":
		s, ok := schedule()
		if !ok {
			return
		}
		if !b.deps.Schedules.MayManage(c.actor, s) {
			b.deny(ctx, c)
			return
		}
		v, ok := b.deps.Devices.Get(c.home.ID, s.DeviceID)
		var def *devices.ActionDef
		if ok && v.Manifest != nil {
			def, ok = v.Manifest.Action(s.Action)
		}
		if !ok || def == nil {
			b.answer(ctx, c, b.t(lang, "devices.err_changed"), true)
			return
		}
		b.cancelInput(ctx, c)
		params := make(map[string]any, len(s.Params))
		for k, x := range s.Params {
			params[k] = x
		}
		// Values the device no longer takes are asked again.
		fresh := false
		if _, err := def.CheckParams(params); err != nil {
			params, fresh = map[string]any{}, true
		}
		token := b.pending.put(&pendingAction{homeID: c.home.ID, device: s.DeviceID, actor: c.actor.ID, action: s.Action,
			params: params, at: b.now(), sched: draftOf(s)})
		b.answer(ctx, c, "", false)
		if fresh {
			b.askParam(ctx, c, token)
			return
		}
		b.whenScreen(ctx, c, token)
	case "p", "r":
		before, ok := schedule()
		if !ok {
			return
		}
		s, err := b.deps.Schedules.SetEnabled(ctx, c.actor, c.home.ID, id, parts[0] == "r")
		if err != nil {
			failed(err)
			return
		}
		toast := ""
		if parts[0] == "r" && before.CreatedBy != c.actor.ID {
			toast = b.t(lang, "devices.sch_now_yours")
		}
		card(toast, s)
	case "rf", "ra":
		report := domain.ReportAll
		if parts[0] == "rf" {
			report = domain.ReportFailures
		}
		s, err := b.deps.Schedules.SetReport(ctx, c.actor, c.home.ID, id, report)
		if err != nil {
			failed(err)
			return
		}
		card("", s)
	case "rq":
		// Under a report of a run: the report keeps its words, a toast
		// tells it.
		if _, err := b.deps.Schedules.SetReport(ctx, c.actor, c.home.ID, id, domain.ReportFailures); err != nil {
			failed(err)
			return
		}
		b.answer(ctx, c, b.t(lang, "devices.sch_report_failures"), true)
	case "rm":
		s, ok := schedule()
		if !ok {
			return
		}
		if !b.deps.Schedules.MayManage(c.actor, s) {
			b.deny(ctx, c)
			return
		}
		sid := strconv.FormatInt(s.ID, 10)
		show("", b.t(lang, "devices.sch_remove_ask"), keyboard(
			row(btn(b.t(lang, "devices.sch_btn_remove_yes"), cbSchedules+"rmy:"+sid)),
			b.cancelRow(lang, domain.CBSchedule+sid)))
	case "rmy":
		s, ok := schedule()
		if !ok {
			return
		}
		if err := b.deps.Schedules.Remove(ctx, c.actor, c.home.ID, s.ID); err != nil {
			failed(err)
			return
		}
		b.showSchedules(ctx, c, b.t(lang, "devices.sch_removed"), s.DeviceID)
	default:
		b.answer(ctx, c, b.t(lang, "core.invalid_choice"), false)
	}
}

// showSchedules shows the schedules of a device (of the home for 0), or the
// devices when the device is gone.
func (b *Bot) showSchedules(ctx context.Context, c *call, toast string, deviceID int64) {
	var dv *devices.View
	if deviceID != 0 {
		v, ok := b.deps.Devices.Get(c.home.ID, deviceID)
		if !ok {
			text, kb := b.devicesScreen(ctx, c)
			b.answer(ctx, c, toast, false)
			b.edit(ctx, c, text, kb)
			return
		}
		dv = &v
	}
	text, kb, err := b.schedulesScreen(ctx, c, dv)
	if err != nil {
		b.reportError(ctx, c, err)
		return
	}
	b.answer(ctx, c, toast, false)
	b.edit(ctx, c, text, kb)
}

// scheduleError renders an error of a schedule the person can act on.
func (b *Bot) scheduleError(lang domain.Language, u *domain.User, err error) (string, bool) {
	switch {
	case errors.Is(err, devices.ErrNotAllowed):
		return b.t(lang, "bot.members.denied", map[string]any{"Role": b.roleName(lang, u.Role)}), true
	case errors.Is(err, devices.ErrTooMany):
		return b.t(lang, "devices.sch_too_many", map[string]any{"Max": domain.MaxSchedules}), true
	case errors.Is(err, devices.ErrPast):
		return b.t(lang, "devices.sch_past"), true
	case errors.Is(err, devices.ErrNoPlace):
		return b.t(lang, "devices.sch_no_place"), true
	case errors.Is(err, devices.ErrParam), errors.Is(err, devices.ErrNoAction), errors.Is(err, domain.ErrNotFound):
		return b.t(lang, "devices.err_changed"), true
	case errors.Is(err, domain.ErrValidation):
		return b.t(lang, "devices.sch_invalid"), true
	}
	return "", false
}
