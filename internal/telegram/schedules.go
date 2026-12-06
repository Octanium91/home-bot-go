package telegram

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/go-telegram/bot/models"

	"github.com/Octanium91/home-bot-go/internal/devices"
	"github.com/Octanium91/home-bot-go/internal/domain"
	"github.com/Octanium91/home-bot-go/internal/fsm"
	"github.com/Octanium91/home-bot-go/internal/service"
)

// schedules.go is ⏰ Schedules of the devices ("sch:" callbacks): an action
// of a device every chosen weekday or once, at a time of the home
// (devices.Schedules). Everybody sees them; the owner keeps any, a helper
// those of the actions they may use. A new one is an action filled in as
// on the card (the params), then when.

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
}

// cbSchedules prefixes the buttons of the schedules:
//
//	sch:l (all of the home) | sch:l:<device> | sch:c:<id> (a card; domain.CBSchedule)
//	sch:n:<device> (new: pick the action) | sch:na:<device>:<action>
//	sch:w:<token>:d|wd|we|once (the days) | sch:wd:<token>:<0-6> (a day on or off)
//	sch:t:<token> (type the time) | sch:y:<token> (save) | sch:x:<token> (cancel)
//	sch:e:<id> (change when) | sch:p:<id> | sch:r:<id> (pause, resume)
//	sch:rf:<id> | sch:ra:<id> (report the failures only, or all) | sch:rq:<id> (failures only, from a report)
//	sch:rm:<id> | sch:rmy:<id> (remove)
const cbSchedules = "sch:"

// stSchTime is the time of a schedule being typed.
const stSchTime fsm.State = "sch_time"

// Validation reasons of the schedules ("bot.validation.<reason>").
const (
	reasonScheduleTime = "schedule_time"
	reasonSchedulePast = "schedule_past"
)

// scheduleDraft is when a schedule being made runs: on days, or once on
// onDate, at minute (-1: not typed yet); id is the schedule changed, 0 for
// a new one.
type scheduleDraft struct {
	id     int64
	days   int
	once   bool
	onDate time.Time
	minute int
}

// weekOrder lists the weekdays from Monday.
var weekOrder = []time.Weekday{time.Monday, time.Tuesday, time.Wednesday, time.Thursday, time.Friday, time.Saturday, time.Sunday}

const (
	daysWeekdays = 1<<time.Monday | 1<<time.Tuesday | 1<<time.Wednesday | 1<<time.Thursday | 1<<time.Friday
	daysWeekends = 1<<time.Saturday | 1<<time.Sunday
)

// daysText renders the days of a schedule.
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

// scheduleWhen renders when a schedule runs: "weekdays, 07:30" / "Dec 12, 07:30".
func (b *Bot) scheduleWhen(lang domain.Language, days int, onDate time.Time, minute int) string {
	day := b.daysText(lang, days)
	if days == 0 {
		day = b.shortDate(lang, onDate)
	}
	if minute < 0 {
		return day
	}
	return day + ", " + hhmm(minute)
}

// draftWhen renders when a draft runs.
func (b *Bot) draftWhen(lang domain.Language, d *scheduleDraft) string {
	if d.once {
		return b.scheduleWhen(lang, 0, d.onDate, d.minute)
	}
	return b.scheduleWhen(lang, d.days, time.Time{}, d.minute)
}

// actionTitle is the title of a schedule's action, with its params.
func (b *Bot) actionTitle(lang domain.Language, v *devices.View, action string, params map[string]any) string {
	return devices.ActionLabel(b.tr, lang, v, action, params)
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
		mark, when := "⏰", b.scheduleWhen(lang, s.Days, s.OnDate, s.Minute)
		if !s.Enabled {
			mark = "⏸"
		} else if next, ok := s.Next(b.now(), loc); ok && s.Days != 0 {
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
		b.t(lang, "devices.sch_when", map[string]any{"When": b.scheduleWhen(lang, s.Days, s.OnDate, s.Minute)})}
	if s.Enabled {
		if next, ok := s.Next(b.now(), loc); ok {
			lines = append(lines, b.t(lang, "devices.sch_next", map[string]any{"At": b.clock(lang, loc, next)}))
		}
	} else {
		lines = append(lines, b.t(lang, "devices.sch_paused_"+s.PausedWhy))
	}
	if runs, err := b.deps.Schedules.LastRuns(ctx, c.home.ID); err == nil {
		if run, ok := runs[s.ID]; ok {
			line := b.t(lang, "devices.sch_last_"+run.Status, map[string]any{"At": b.clock(lang, loc, run.DueAt)})
			switch {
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
	show := func(toast, text string, kb *models.InlineKeyboardMarkup) {
		b.answer(ctx, c, toast, false)
		b.edit(ctx, c, text, kb)
	}
	parts := strings.Split(arg, ":")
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
	list := func(toast string, deviceID int64) {
		var dv *devices.View
		if deviceID != 0 {
			v, ok := b.deps.Devices.Get(c.home.ID, deviceID)
			if !ok {
				text, kb := b.devicesScreen(ctx, c)
				show(toast, text, kb)
				return
			}
			dv = &v
		}
		text, kb, err := b.schedulesScreen(ctx, c, dv)
		if err != nil {
			b.reportError(ctx, c, err)
			return
		}
		show(toast, text, kb)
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
	// taken tells the person who saved or resumed someone's schedule that
	// it runs on their behalf now.
	taken := func(before int64, toast string) string {
		if before != c.actor.ID {
			return b.t(lang, "devices.sch_now_yours")
		}
		return toast
	}
	draft := func() (*pendingAction, string, bool) {
		token := part(parts, 1)
		p, ok := b.pending.get(token, c.actor.ID, b.now())
		if !ok || p.sched == nil {
			b.answer(ctx, c, b.t(lang, "devices.expired"), true)
			return nil, "", false
		}
		return p, token, true
	}

	switch parts[0] {
	case "l":
		list("", id)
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
			params: map[string]any{}, at: b.now(), sched: &scheduleDraft{days: domain.EveryDay, minute: -1}})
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
		d := &scheduleDraft{id: s.ID, days: s.Days, once: s.Once(), onDate: s.OnDate, minute: s.Minute}
		if d.once {
			d.days = domain.EveryDay
		}
		token := b.pending.put(&pendingAction{homeID: c.home.ID, device: s.DeviceID, actor: c.actor.ID, action: s.Action,
			params: params, at: b.now(), sched: d})
		b.answer(ctx, c, "", false)
		if fresh {
			b.askParam(ctx, c, token)
			return
		}
		b.whenScreen(ctx, c, token)
	case "w", "wd":
		p, token, ok := draft()
		if !ok {
			return
		}
		d := p.sched
		if parts[0] == "wd" {
			day, err := strconv.Atoi(part(parts, 2))
			if err != nil || day < 0 || day > 6 {
				b.answer(ctx, c, b.t(lang, "core.invalid_choice"), false)
				return
			}
			switch {
			case d.once:
				d.once, d.days = false, 1<<day
			case d.days^(1<<day) == 0:
				b.answer(ctx, c, b.t(lang, "devices.sch_one_day"), true)
				return
			default:
				d.days ^= 1 << day
			}
		} else {
			d.once = false
			switch part(parts, 2) {
			case "d":
				d.days = domain.EveryDay
			case "wd":
				d.days = daysWeekdays
			case "we":
				d.days = daysWeekends
			case "once":
				// Today, or tomorrow when today's time has passed.
				loc := c.home.Location()
				now := b.now().In(loc)
				d.once, d.onDate = true, localDay(now, loc)
				if d.minute >= 0 && d.minute <= now.Hour()*60+now.Minute() {
					d.onDate = d.onDate.AddDate(0, 0, 1)
				}
			}
		}
		b.answer(ctx, c, "", false)
		b.whenScreen(ctx, c, token)
	case "t":
		_, token, ok := draft()
		if !ok {
			return
		}
		b.answer(ctx, c, "", false)
		b.startInput(ctx, c, stSchTime, map[string]any{"token": token})
	case "y":
		p, token, ok := draft()
		if !ok {
			return
		}
		d := p.sched
		if d.minute < 0 || d.once && d.onDate.IsZero() {
			b.answer(ctx, c, b.t(lang, "devices.sch_no_time"), true)
			return
		}
		s := &domain.DeviceSchedule{ID: d.id, HomeID: c.home.ID, DeviceID: p.device, Action: p.action, Params: p.params,
			Days: d.days, Minute: d.minute}
		if d.once {
			s.Days, s.OnDate = 0, d.onDate
		}
		toast := b.t(lang, "devices.sch_saved")
		var err error
		if d.id == 0 {
			err = b.deps.Schedules.Add(ctx, c.actor, s)
		} else {
			var old *domain.DeviceSchedule
			if old, err = b.deps.Schedules.Get(ctx, c.home.ID, d.id); err == nil {
				s.Enabled, s.PausedWhy, s.Report = old.Enabled, old.PausedWhy, old.Report
				toast = taken(old.CreatedBy, toast)
				err = b.deps.Schedules.Change(ctx, c.actor, s)
			}
		}
		if err != nil {
			failed(err)
			return
		}
		b.pending.drop(token)
		b.cancelInput(ctx, c)
		if fresh, err := b.deps.Schedules.Get(ctx, c.home.ID, s.ID); err == nil {
			s = fresh
		}
		card(toast, s)
	case "x":
		token := part(parts, 1)
		p, ok := b.pending.get(token, c.actor.ID, b.now())
		b.pending.drop(token)
		b.cancelInput(ctx, c)
		switch {
		case ok && p.sched != nil && p.sched.id != 0:
			if s, err := b.deps.Schedules.Get(ctx, c.home.ID, p.sched.id); err == nil {
				card(b.t(lang, "devices.cancelled"), s)
				return
			}
			list(b.t(lang, "devices.cancelled"), p.device)
		case ok:
			list(b.t(lang, "devices.cancelled"), p.device)
		default:
			text, kb := b.devicesScreen(ctx, c)
			show(b.t(lang, "devices.cancelled"), text, kb)
		}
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
		if parts[0] == "r" {
			toast = taken(before.CreatedBy, "")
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
		list(b.t(lang, "devices.sch_removed"), s.DeviceID)
	default:
		b.answer(ctx, c, b.t(lang, "core.invalid_choice"), false)
	}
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
	case errors.Is(err, devices.ErrParam), errors.Is(err, devices.ErrNoAction), errors.Is(err, domain.ErrNotFound):
		return b.t(lang, "devices.err_changed"), true
	case errors.Is(err, domain.ErrValidation):
		return b.t(lang, "bot.validation."+reasonScheduleTime), true
	}
	return "", false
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
	lines := []string{"⏰ " + v.Name(lang) + " · " + b.actionTitle(lang, &v, p.action, p.params), ""}
	lines = append(lines, b.t(lang, "devices.sch_when", map[string]any{"When": b.draftWhen(lang, d)}))
	ready := d.minute >= 0 && (!d.once || !d.onDate.IsZero())
	switch {
	case d.once && !ready:
		lines = append(lines, b.t(lang, "devices.sch_type_once"))
	case !ready:
		lines = append(lines, b.t(lang, "devices.sch_type_time"))
	default:
		lines = append(lines, "", b.t(lang, "devices.sch_unattended"))
	}

	var dayRow []models.InlineKeyboardButton
	for _, wd := range weekOrder {
		label := b.t(lang, "devices.wd_"+strconv.Itoa(int(wd)))
		if !d.once && d.days&(1<<wd) != 0 {
			label = "✅" + label
		}
		dayRow = append(dayRow, btn(label, cbSchedules+"wd:"+token+":"+strconv.Itoa(int(wd))))
	}
	w := cbSchedules + "w:" + token + ":"
	once := b.t(lang, "devices.sch_btn_once")
	if d.once {
		once = "✅" + once
	}
	rows := [][]models.InlineKeyboardButton{
		dayRow[:4], dayRow[4:],
		row(btn(b.t(lang, "devices.sch_every_day"), w+"d"), btn(b.t(lang, "devices.sch_weekdays"), w+"wd"),
			btn(b.t(lang, "devices.sch_weekends"), w+"we")),
		row(btn(once, w+"once"), btn(b.t(lang, "devices.sch_btn_time"), cbSchedules+"t:"+token)),
	}
	if ready {
		rows = append(rows, row(btn(b.t(lang, "devices.sch_btn_save"), cbSchedules+"y:"+token)))
	}
	rows = append(rows, b.cancelRow(lang, cbSchedules+"x:"+token))
	b.edit(ctx, c, strings.Join(lines, "\n"), keyboard(rows...))
}

// reClock is a time alone: "7:30", "07.30", "07.10".
var reClock = regexp.MustCompile(`^([01]?\d|2[0-3])[:.]([0-5]\d)$`)

// parseScheduleTime reads the time typed for a schedule: the time of day
// for one that repeats; for a once one also the day ("12.12 07:30",
// "tomorrow 7:30"), today or tomorrow when only a time is given. The time
// is the last word when it looks like one, so "07.10" is ten past seven,
// not the 7th of October. now is in the home's zone; the day comes back as
// midnight UTC.
func parseScheduleTime(text string, once bool, now time.Time) (minute int, day time.Time, ok bool) {
	words := strings.Fields(text)
	if len(words) == 0 {
		return 0, time.Time{}, false
	}
	m := reClock.FindStringSubmatch(words[len(words)-1])
	if m != nil {
		h, _ := strconv.Atoi(m[1])
		mi, _ := strconv.Atoi(m[2])
		minute = h*60 + mi
	}
	if !once {
		return minute, time.Time{}, m != nil && len(words) == 1
	}
	if m == nil {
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

// registerScheduleStates registers the typed time of a schedule.
func (b *Bot) registerScheduleStates() {
	b.registerTextInput(stSchTime, textInput{
		prompt: func(_ context.Context, c *call, s *fsm.Session) (string, *models.InlineKeyboardMarkup) {
			token, _ := s.Data["token"].(string)
			id := "devices.sch_prompt_time"
			if p, ok := b.pending.get(token, c.actor.ID, b.now()); ok && p.sched != nil && p.sched.once {
				id = "devices.sch_prompt_once"
			}
			return b.t(c.lang, id), keyboard(b.cancelRow(c.lang, cbSchedules+"x:"+token))
		},
		apply: func(_ context.Context, c *call, s *fsm.Session, text string) error {
			token, _ := s.Data["token"].(string)
			p, ok := b.pending.get(token, c.actor.ID, b.now())
			if !ok || p.sched == nil {
				return nil // done says it expired
			}
			loc := c.home.Location()
			now := b.now().In(loc)
			minute, day, ok := parseScheduleTime(text, p.sched.once, now)
			if !ok {
				return &service.ValidationError{Reason: reasonScheduleTime}
			}
			if p.sched.once {
				at := time.Date(day.Year(), day.Month(), day.Day(), minute/60, minute%60, 0, 0, loc)
				if !at.After(now) {
					return &service.ValidationError{Reason: reasonSchedulePast}
				}
				p.sched.onDate = day
			}
			p.sched.minute = minute
			return nil
		},
		done: func(ctx context.Context, c *call, s *fsm.Session) {
			token, _ := s.Data["token"].(string)
			b.whenScreen(ctx, c, token)
		},
	})
}
