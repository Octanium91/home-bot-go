package assistant

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/Octanium91/home-bot-go/internal/domain"
	"github.com/Octanium91/home-bot-go/internal/llm"
	"github.com/Octanium91/home-bot-go/internal/service"
)

// lists.go gives the assistant the home's lists (📝 Lists): it reads them
// and changes them when a person asks ("add milk and bread", "guests on
// Saturday at 18:00", "move the doctor to Thursday", "we bought the milk"),
// by text or by voice. Every change is kept in the Result (Changes), so the
// chat can offer to undo all of them at once.

// ListKeeper keeps the lists (service.Items).
type ListKeeper interface {
	Plan(ctx context.Context, home, actor *domain.User, text string, personal bool) (*domain.HomeItem, error)
	Shop(ctx context.Context, home, actor *domain.User, text string, personal bool) ([]*domain.HomeItem, error)
	Get(ctx context.Context, home, actor *domain.User, id int64) (*domain.HomeItem, error)
	SetText(ctx context.Context, home, actor *domain.User, id int64, text string) (*domain.HomeItem, error)
	SetWhen(ctx context.Context, home, actor *domain.User, id int64, text string) (*domain.HomeItem, error)
	SetShared(ctx context.Context, home, actor *domain.User, id int64, shared bool) (*domain.HomeItem, error)
	SetPlan(ctx context.Context, home, actor *domain.User, id int64, ch service.ItemPlan) (*domain.HomeItem, error)
	Done(ctx context.Context, home, actor *domain.User, id int64, day time.Time) (*domain.HomeItem, error)
	Put(ctx context.Context, home, actor *domain.User, i *domain.HomeItem) error
	Toggle(ctx context.Context, home, actor *domain.User, id int64) (*domain.HomeItem, error)
	Delete(ctx context.Context, home, actor *domain.User, id int64) (*domain.HomeItem, error)
	Shopping(ctx context.Context, home, actor *domain.User, withDone bool) ([]*domain.HomeItem, error)
	Plans(ctx context.Context, home, actor *domain.User, from, to time.Time, undated bool) ([]*domain.HomeItem, error)
}

// SetLists gives the assistant the lists; nil leaves them out.
func (a *Assistant) SetLists(l ListKeeper) { a.lists = l }

// ChangeKind is what a change did to an item.
type ChangeKind string

// The changes the assistant makes.
const (
	ChangeAdded   ChangeKind = "added"
	ChangeUpdated ChangeKind = "updated"
	ChangeDeleted ChangeKind = "deleted"
)

// Change is one change of the lists: the item before it (nil for an added
// one) and after it (nil for a deleted one), to undo it.
type Change struct {
	Kind   ChangeKind
	Before *domain.HomeItem
	After  *domain.HomeItem
}

// listTools are the tools of the lists, offered when the assistant has them.
func listTools() []*tool {
	id := map[string]any{"type": "integer", "description": "the item's id from list_items"}
	date := map[string]any{"type": "string", "description": "the day, YYYY-MM-DD"}
	hm := map[string]any{"type": "string", "description": "the time, HH:MM (24 h)"}
	personal := map[string]any{"type": "boolean",
		"description": "true only when the person says it is just for them (\"remind me\", \"I need to\"); otherwise it is for the whole family"}
	notes := map[string]any{"type": "string", "description": "the steps of the plan, one per line (\"feed\\nclean up\\nwrite a report\"); \"-\" removes them"}
	repeat := map[string]any{"type": "string", "enum": []string{"once", "daily", "weekdays", "weekends"},
		"description": "how the plan repeats (\"every evening\": daily); a repeating plan's date is its first day"}
	days := map[string]any{"type": "array", "items": map[string]any{"type": "string", "enum": weekdayNames},
		"description": "instead of repeat: the weekdays it repeats on"}
	until := map[string]any{"type": "string", "description": "the last day of a repeating plan, YYYY-MM-DD, that day included"}
	remind := map[string]any{"type": "boolean", "description": "send a reminder at the plan's time on each of its days (\"remind me\"); needs a time"}
	return []*tool{
		{list: true, def: llm.Tool{Name: "list_items",
			Description: "The family's lists: plans and notes (with their day and time) or the shopping list. Every row has the id " +
				"to change it with. Call it before changing or deleting an item.",
			Parameters: object(map[string]any{
				"list":         map[string]any{"type": "string", "enum": []string{"plans", "shopping"}},
				"include_done": map[string]any{"type": "boolean", "description": "shopping: the bought entries too"},
			}, "list")},
			run: toolListItems},
		{list: true, mutates: true, def: llm.Tool{Name: "add_plan",
			Description: "Adds a plan (with a day and maybe a time) or a note (without them): guests, a birthday, a movie night, " +
				"a doctor, a holiday at home; or a reminder, once or repeating until a day (\"every evening until 30 December\").",
			Parameters: object(map[string]any{
				"text": map[string]any{"type": "string", "description": "what is planned, short, without the date, the time and the steps"},
				"date": date, "time": hm, "personal": personal, "notes": notes, "repeat": repeat, "days": days, "until": until,
				"remind": remind,
			}, "text")},
			run: toolAddPlan},
		{list: true, mutates: true, def: llm.Tool{Name: "add_shopping",
			Description: "Adds entries to the shopping list, one per thing to buy.",
			Parameters: object(map[string]any{
				"items":    map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "the things to buy"},
				"personal": personal,
			}, "items")},
			run: toolAddShopping},
		{list: true, mutates: true, def: llm.Tool{Name: "update_item",
			Description: "Changes a plan or a note: its text, its day and time (moving it; a time alone keeps the day), takes the day " +
				"away (a note), its steps, how it repeats and until when, its reminder; pauses a repeating plan or marks it done today.",
			Parameters: object(map[string]any{
				"id": id, "text": map[string]any{"type": "string", "description": "the new text"}, "date": date, "time": hm,
				"no_date": map[string]any{"type": "boolean", "description": "true to take the day and the time away"},
				"notes":   notes, "repeat": repeat, "days": days, "until": until, "remind": remind,
				"no_until":   map[string]any{"type": "boolean", "description": "true: it repeats for good"},
				"skip_from":  map[string]any{"type": "string", "description": "pause a repeating plan from this day, YYYY-MM-DD (default today)"},
				"skip_until": map[string]any{"type": "string", "description": "pause it up to this day, YYYY-MM-DD, that day included"},
				"resume":     map[string]any{"type": "boolean", "description": "true: end a pause"},
				"done_today": map[string]any{"type": "boolean", "description": "true: it is done today, no more reminders today"},
			}, "id")},
			run: toolUpdateItem},
		{list: true, mutates: true, def: llm.Tool{Name: "mark_bought",
			Description: "Ticks an entry of the shopping list as bought (or not bought).",
			Parameters:  object(map[string]any{"id": id, "bought": map[string]any{"type": "boolean", "description": "false to untick"}}, "id")},
			run: toolMarkBought},
		{list: true, mutates: true, def: llm.Tool{Name: "delete_item",
			Description: "Deletes a plan, a note or an entry of the shopping list. Only what the person asked to delete.",
			Parameters:  object(map[string]any{"id": id}, "id")},
			run: toolDeleteItem},
	}
}

// itemID reads the id argument.
func itemID(args map[string]any) (int64, error) {
	n, err := intArg(args, "id", 0)
	if err != nil || n <= 0 {
		return 0, argErr("id is required: the number from list_items")
	}
	return int64(n), nil
}

// boolArg reads a boolean argument (false when absent).
func boolArg(args map[string]any, key string) bool {
	switch v := args[key].(type) {
	case bool:
		return v
	case string:
		return v == "true"
	}
	return false
}

// whenArg turns the date and time arguments into the text ParseWhen reads
// ("20.12.2026 18:00"), "" when there is no date.
func whenArg(args map[string]any) (string, error) {
	d := strArg(args, "date")
	if d == "" {
		if strArg(args, "time") != "" {
			return "", argErr("a time needs its date")
		}
		return "", nil
	}
	day, err := time.Parse(time.DateOnly, d)
	if err != nil {
		return "", argErr("date must be YYYY-MM-DD, got %q", d)
	}
	out := day.Format("02.01.2006")
	if t := strArg(args, "time"); t != "" {
		hm, err := time.Parse("15:04", t)
		if err != nil {
			return "", argErr("time must be HH:MM, got %q", t)
		}
		out += " " + hm.Format("15:04")
	}
	return out, nil
}

// weekdayNames are the weekdays of the days argument, Sunday first (as
// time.Weekday).
var weekdayNames = []string{"sun", "mon", "tue", "wed", "thu", "fri", "sat"}

// itemHeaders are the columns of an item for the model.
var itemHeaders = []string{"id", "text", "when", "whose", "done", "repeat", "until", "remind", "steps", "today"}

// planArgs reads the steps, the repeat, the last day, the reminder and the
// pause of a plan; given tells whether any was.
func (e *env) planArgs(args map[string]any) (ch service.ItemPlan, given bool, err error) {
	if _, ok := args["notes"]; ok {
		n := strArg(args, "notes")
		ch.Notes, given = &n, true
	}
	r := -1
	switch strArg(args, "repeat") {
	case "":
	case "once":
		r = 0
	case "daily":
		r = domain.EveryDay
	case "weekdays":
		r = domain.RepeatWeekdays
	case "weekends":
		r = domain.RepeatWeekends
	default:
		return ch, false, argErr("repeat must be once, daily, weekdays or weekends")
	}
	if v, ok := args["days"].([]any); ok && len(v) > 0 {
		r = 0
		for _, d := range v {
			n := -1
			for k, name := range weekdayNames {
				if strings.EqualFold(fmt.Sprint(d), name) {
					n = k
				}
			}
			if n < 0 {
				return ch, false, argErr("days must be of %s", strings.Join(weekdayNames, ", "))
			}
			r |= 1 << n
		}
	}
	if r >= 0 {
		ch.Repeat, given = &r, true
	}
	day := func(key string) (*time.Time, error) {
		v := strArg(args, key)
		if v == "" {
			return nil, nil
		}
		d, err := time.Parse(time.DateOnly, v)
		if err != nil {
			return nil, argErr("%s must be YYYY-MM-DD, got %q", key, v)
		}
		return &d, nil
	}
	if ch.Until, err = day("until"); err != nil {
		return ch, false, err
	}
	if boolArg(args, "no_until") {
		ch.Until = &time.Time{}
	}
	if _, ok := args["remind"]; ok {
		on := boolArg(args, "remind")
		ch.Remind = &on
	}
	if ch.Skip, err = day("skip_until"); err != nil {
		return ch, false, err
	}
	if ch.SkipFrom, err = day("skip_from"); err != nil {
		return ch, false, err
	}
	if ch.Skip != nil && ch.SkipFrom == nil {
		today := e.midnightUTC()
		ch.SkipFrom = &today
	}
	if boolArg(args, "resume") {
		ch.Skip, ch.SkipFrom = &time.Time{}, nil
	}
	given = given || ch.Until != nil || ch.Remind != nil || ch.Skip != nil
	return ch, given, nil
}

// itemRow renders an item for the model.
func (e *env) itemRow(i *domain.HomeItem) []string {
	when := ""
	if i.HasDate() {
		when = i.Date.Format("2006-01-02 Mon")
		if i.HasTime() {
			when += fmt.Sprintf(" %02d:%02d", i.Time/60, i.Time%60)
		}
	}
	whose := "family"
	if !i.Shared() {
		whose = "personal"
	}
	done := ""
	if i.Done {
		done = "bought"
	}
	repeat, until, remind, today := "", "", "", ""
	if i.Repeats() {
		switch i.Repeat {
		case domain.EveryDay:
			repeat = "daily"
		case domain.RepeatWeekdays:
			repeat = "weekdays"
		case domain.RepeatWeekends:
			repeat = "weekends"
		default:
			var ds []string
			for n, name := range weekdayNames {
				if i.Repeat&(1<<n) != 0 {
					ds = append(ds, name)
				}
			}
			repeat = strings.Join(ds, ",")
		}
		if !i.Until.IsZero() {
			until = i.Until.Format(time.DateOnly)
		}
	}
	if i.Remind {
		remind = "yes"
	}
	day := e.midnightUTC()
	switch {
	case i.DoneOn(day):
		today = "done"
	case i.Skipped(day):
		today = "paused until " + i.SkipUntil.Format(time.DateOnly)
	case i.Repeats() && !i.SkipUntil.IsZero() && i.SkipUntil.After(day):
		today = fmt.Sprintf("paused %s..%s", i.SkipFrom.Format(time.DateOnly), i.SkipUntil.Format(time.DateOnly))
	}
	return []string{strconv.FormatInt(i.ID, 10), i.Text, when, whose, done, repeat, until, remind, strings.Join(i.Steps(), "; "), today}
}

// changed reports a change back to the model and keeps it.
func (e *env) changed(kind ChangeKind, before, after *domain.HomeItem) *table {
	e.changes = append(e.changes, Change{Kind: kind, Before: before, After: after})
	t := &table{headers: itemHeaders}
	switch kind {
	case ChangeDeleted:
		t.note("Deleted.")
		t.add(e.itemRow(before)...)
	default:
		t.note("Done (%s).", kind)
		t.add(e.itemRow(after)...)
	}
	return t
}

// listErr turns a failure of the lists into what the model is told.
func listErr(err error) error {
	if errors.Is(err, domain.ErrNotFound) {
		return argErr("there is no such item (call list_items for the ids)")
	}
	switch service.ValidationReason(err) {
	case service.ReasonItemRemind:
		return argErr("a reminder needs a time: give time")
	case service.ReasonItemUntil:
		return argErr("until must be on or after the plan's first day, and only for a repeating plan (give repeat)")
	case service.ReasonItemNotes:
		return argErr("the steps are too long (up to 1000 characters)")
	}
	if errors.Is(err, domain.ErrValidation) {
		return argErr("the text is empty or too long, or the date is wrong")
	}
	return err
}

func toolListItems(ctx context.Context, e *env, args map[string]any) (*table, error) {
	t := &table{headers: itemHeaders}
	var (
		items []*domain.HomeItem
		err   error
	)
	switch strArg(args, "list") {
	case "plans":
		items, err = e.a.lists.Plans(ctx, e.home, e.actor, e.midnightUTC(), time.Time{}, true)
		t.note("Plans from today on, then the notes without a day.")
	case "shopping":
		items, err = e.a.lists.Shopping(ctx, e.home, e.actor, boolArg(args, "include_done"))
		t.note("The shopping list.")
	default:
		return nil, argErr("list must be plans or shopping")
	}
	if err != nil {
		return nil, err
	}
	if len(items) == 0 {
		t.note("It is empty.")
	}
	for _, i := range items {
		t.add(e.itemRow(i)...)
	}
	t.keepFirst(maxListRows)
	return t, nil
}

// midnightUTC is today in the home as the date of an item.
func (e *env) midnightUTC() time.Time {
	return time.Date(e.now.Year(), e.now.Month(), e.now.Day(), 0, 0, 0, 0, time.UTC)
}

func toolAddPlan(ctx context.Context, e *env, args map[string]any) (*table, error) {
	text := strArg(args, "text")
	if text == "" {
		return nil, argErr("text is required")
	}
	plan, planned, err := e.planArgs(args)
	if err != nil {
		return nil, err
	}
	if plan.Remind != nil && *plan.Remind && strArg(args, "time") == "" {
		return nil, argErr("remind needs a time: take the person's, or the default of the part of the day they said")
	}
	if plan.Until != nil && !plan.Until.IsZero() && (plan.Repeat == nil || *plan.Repeat == 0) {
		return nil, argErr("until is for a repeating plan: give repeat or days too")
	}
	if plan.Repeat != nil && *plan.Repeat != 0 && strArg(args, "date") == "" && strArg(args, "time") != "" {
		args["date"] = e.midnightUTC().Format(time.DateOnly) // a repeating plan starts today
	}
	when, err := whenArg(args)
	if err != nil {
		return nil, err
	}
	i, err := e.a.lists.Plan(ctx, e.home, e.actor, text, boolArg(args, "personal"))
	if err != nil {
		return nil, listErr(err)
	}
	if when != "" {
		if i, err = e.a.lists.SetWhen(ctx, e.home, e.actor, i.ID, when); err != nil {
			_, _ = e.a.lists.Delete(ctx, e.home, e.actor, i.ID)
			return nil, listErr(err)
		}
	}
	if planned {
		if i, err = e.a.lists.SetPlan(ctx, e.home, e.actor, i.ID, plan); err != nil {
			_, _ = e.a.lists.Delete(ctx, e.home, e.actor, i.ID)
			return nil, listErr(err)
		}
	}
	return e.changed(ChangeAdded, nil, i), nil
}

func toolAddShopping(ctx context.Context, e *env, args map[string]any) (*table, error) {
	var names []string
	switch v := args["items"].(type) {
	case []any:
		for _, x := range v {
			if s := strings.TrimSpace(fmt.Sprint(x)); s != "" {
				names = append(names, strings.ReplaceAll(s, ",", " "))
			}
		}
	case string:
		names = append(names, v)
	}
	if len(names) == 0 {
		return nil, argErr("items is required: the things to buy")
	}
	added, err := e.a.lists.Shop(ctx, e.home, e.actor, strings.Join(names, "\n"), boolArg(args, "personal"))
	if err != nil && len(added) == 0 {
		return nil, listErr(err)
	}
	t := &table{headers: itemHeaders}
	t.note("Added %d to the shopping list.", len(added))
	for _, i := range added {
		e.changes = append(e.changes, Change{Kind: ChangeAdded, After: i})
		t.add(e.itemRow(i)...)
	}
	return t, nil
}

func toolUpdateItem(ctx context.Context, e *env, args map[string]any) (*table, error) {
	id, err := itemID(args)
	if err != nil {
		return nil, err
	}
	before, err := e.a.lists.Get(ctx, e.home, e.actor, id)
	if err != nil {
		return nil, listErr(err)
	}
	after := before
	if text := strArg(args, "text"); text != "" {
		if after, err = e.a.lists.SetText(ctx, e.home, e.actor, id, text); err != nil {
			return nil, listErr(err)
		}
	}
	if strArg(args, "date") == "" && strArg(args, "time") != "" && before.HasDate() {
		args["date"] = before.Date.Format(time.DateOnly)
	}
	when, err := whenArg(args)
	if err != nil {
		return nil, err
	}
	plan, planned, err := e.planArgs(args)
	if err != nil {
		return nil, err
	}
	switch {
	case boolArg(args, "no_date"):
		after, err = e.a.lists.SetWhen(ctx, e.home, e.actor, id, "-")
	case when != "":
		after, err = e.a.lists.SetWhen(ctx, e.home, e.actor, id, when)
	}
	if err == nil && planned {
		after, err = e.a.lists.SetPlan(ctx, e.home, e.actor, id, plan)
	}
	if err == nil && boolArg(args, "done_today") {
		after, err = e.a.lists.Done(ctx, e.home, e.actor, id, e.midnightUTC())
	}
	if err != nil {
		if after != before {
			_ = e.a.lists.Put(ctx, e.home, e.actor, before)
		}
		return nil, listErr(err)
	}
	return e.changed(ChangeUpdated, before, after), nil
}

func toolMarkBought(ctx context.Context, e *env, args map[string]any) (*table, error) {
	id, err := itemID(args)
	if err != nil {
		return nil, err
	}
	before, err := e.a.lists.Get(ctx, e.home, e.actor, id)
	if err != nil {
		return nil, listErr(err)
	}
	want := true
	if _, given := args["bought"]; given {
		want = boolArg(args, "bought")
	}
	if before.Done == want {
		t := &table{}
		t.note("It is already so.")
		return t, nil
	}
	after, err := e.a.lists.Toggle(ctx, e.home, e.actor, id)
	if err != nil {
		return nil, listErr(err)
	}
	return e.changed(ChangeUpdated, before, after), nil
}

func toolDeleteItem(ctx context.Context, e *env, args map[string]any) (*table, error) {
	id, err := itemID(args)
	if err != nil {
		return nil, err
	}
	gone, err := e.a.lists.Delete(ctx, e.home, e.actor, id)
	if err != nil {
		return nil, listErr(err)
	}
	return e.changed(ChangeDeleted, gone, nil), nil
}
