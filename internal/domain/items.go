package domain

import (
	"context"
	"strings"
	"time"
)

// ItemKind is the list an item belongs to.
type ItemKind string

// The lists of a home.
const (
	// ItemPlan is a plan or a note: with a day (and maybe a time) it is a
	// plan the digests tell ("guests on 20.12 at 18:00"), without one a note.
	ItemPlan ItemKind = "plan"
	// ItemShopping is an entry of the shopping list, ticked when bought.
	ItemShopping ItemKind = "shopping"
)

// Valid reports whether k is a known list.
func (k ItemKind) Valid() bool { return k == ItemPlan || k == ItemShopping }

// MaxItemText bounds the text of an item; MaxItemNotes its steps.
const (
	MaxItemText  = 500
	MaxItemNotes = 1000
)

// The weekdays a plan repeats on (HomeItem.Repeat, bit 1<<time.Weekday, as
// ScheduleSpec.Days): every day is EveryDay.
const (
	RepeatWeekdays = 1<<time.Monday | 1<<time.Tuesday | 1<<time.Wednesday | 1<<time.Thursday | 1<<time.Friday
	RepeatWeekends = 1<<time.Saturday | 1<<time.Sunday
)

// HomeItem is one entry of a list of a home.
type HomeItem struct {
	ID int64
	// HomeID is the home (its superuser); OwnerID the person whose own item
	// it is, 0 for the home's (everybody sees and changes it).
	HomeID  int64
	OwnerID int64
	Kind    ItemKind
	Text    string
	// Date is the day of a plan (midnight UTC of the local date), zero for
	// none; Time its minutes after midnight, -1 for none.
	Date time.Time
	Time int
	Done bool
	// DoneAt is when it was ticked.
	DoneAt    time.Time
	CreatedBy int64
	CreatedAt time.Time

	// Notes are the steps of a plan, one per line ("feed\nclean").
	Notes string
	// Repeat is the weekdays a plan repeats on (RepeatWeekdays, EveryDay),
	// 0 for once; Date is then its first day and Until, when set, its last
	// (inclusive).
	Repeat int
	Until  time.Time
	// Remind sends a message at Time on every day of the plan (it needs a
	// time).
	Remind bool
	// LastDone is the last day the plan was done (✅ on its reminder): that
	// day it reminds no more. SnoozeUntil moves the reminder of a day later;
	// SkipFrom..SkipUntil are days skipped (inclusive; no SkipFrom: every
	// day up to SkipUntil). Dates are midnight UTC of the local date, as
	// Date.
	LastDone    time.Time
	SnoozeUntil time.Time
	SkipFrom    time.Time
	SkipUntil   time.Time
}

// Repeats tells a plan that repeats.
func (i *HomeItem) Repeats() bool { return i.Repeat != 0 && i.HasDate() }

// OccursOn tells whether the plan falls on day (midnight UTC of a local
// date): its day, or one of its weekdays from its first day to its last.
func (i *HomeItem) OccursOn(day time.Time) bool {
	if !i.HasDate() {
		return false
	}
	if !i.Repeats() {
		return day.Equal(i.Date)
	}
	if day.Before(i.Date) || (!i.Until.IsZero() && day.After(i.Until)) {
		return false
	}
	return i.Repeat&(1<<int(day.Weekday())) != 0
}

// NextOn returns the first day of the plan on or after from; false when it
// has none (past, or ended).
func (i *HomeItem) NextOn(from time.Time) (time.Time, bool) {
	if !i.HasDate() {
		return time.Time{}, false
	}
	if !i.Repeats() {
		return i.Date, !i.Date.Before(from)
	}
	day := from
	if day.Before(i.Date) {
		day = i.Date
	}
	for n := 0; n < 7; n, day = n+1, day.AddDate(0, 0, 1) {
		if !i.Until.IsZero() && day.After(i.Until) {
			break
		}
		if i.OccursOn(day) {
			return day, true
		}
	}
	return time.Time{}, false
}

// InRange tells whether the plan has a day in from..to (inclusive, zero:
// open); a repeating plan by its next day from from.
func (i *HomeItem) InRange(from, to time.Time) bool {
	day, ok := i.NextOn(from)
	return ok && (to.IsZero() || !day.After(to))
}

// Skipped tells a day the plan is paused on; DoneOn one it was done on.
func (i *HomeItem) Skipped(day time.Time) bool {
	return !i.SkipUntil.IsZero() && !day.After(i.SkipUntil) && !day.Before(i.SkipFrom)
}
func (i *HomeItem) DoneOn(day time.Time) bool { return !i.LastDone.IsZero() && !i.LastDone.Before(day) }

// LastDay tells the last day of a repeating plan.
func (i *HomeItem) LastDay(day time.Time) bool { return i.Repeats() && day.Equal(i.Until) }

// Steps are the lines of Notes.
func (i *HomeItem) Steps() []string {
	var out []string
	for _, l := range strings.Split(i.Notes, "\n") {
		if l = strings.TrimSpace(l); l != "" {
			out = append(out, l)
		}
	}
	return out
}

// Shared tells an item of the whole home.
func (i *HomeItem) Shared() bool { return i.OwnerID == 0 }

// HasDate and HasTime tell a plan's day and time.
func (i *HomeItem) HasDate() bool { return !i.Date.IsZero() }
func (i *HomeItem) HasTime() bool { return i.HasDate() && i.Time >= 0 }

// VisibleTo tells whether person (of the home) sees the item: the home's,
// or their own.
func (i *HomeItem) VisibleTo(personID int64) bool { return i.Shared() || i.OwnerID == personID }

// ItemFilter selects the items a person sees.
type ItemFilter struct {
	HomeID int64
	// Viewer sees the home's items and their own.
	Viewer int64
	Kind   ItemKind
	// WithDone includes ticked items.
	WithDone bool
	// From and To bound the day of plans (inclusive, zero: open); a
	// repeating plan is in when one of its days is. Undated includes plans
	// without a day.
	From, To time.Time
	Undated  bool
}

// ItemRepository keeps the lists of the homes (items.go).
type ItemRepository interface {
	// Add stores the item and sets its ID and CreatedAt.
	Add(ctx context.Context, i *HomeItem) error
	// Get returns an item of the home (ErrNotFound).
	Get(ctx context.Context, homeID, id int64) (*HomeItem, error)
	// Update stores the text, day, time, owner, done and the reminder of an
	// item.
	Update(ctx context.Context, i *HomeItem) error
	// Delete removes an item of the home (ErrNotFound).
	Delete(ctx context.Context, homeID, id int64) error
	// List returns the items the filter selects: plans by day and time
	// (the undated last), shopping in the order added.
	List(ctx context.Context, f ItemFilter) ([]*HomeItem, error)
	// Reminding returns the plans with a reminder (Remind) whose last day is
	// on or after since, of every home.
	Reminding(ctx context.Context, since time.Time) ([]*HomeItem, error)
	// ClearDone deletes the ticked items of a list the viewer sees and
	// returns how many went.
	ClearDone(ctx context.Context, homeID, viewer int64, kind ItemKind) (int, error)
}
