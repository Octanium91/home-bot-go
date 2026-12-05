package domain

import (
	"context"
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

// MaxItemText bounds the text of an item.
const MaxItemText = 500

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
	// From and To bound the day of plans (inclusive, zero: open); Undated
	// includes plans without a day.
	From, To time.Time
	Undated  bool
}

// ItemRepository keeps the lists of the homes (items.go).
type ItemRepository interface {
	// Add stores the item and sets its ID and CreatedAt.
	Add(ctx context.Context, i *HomeItem) error
	// Get returns an item of the home (ErrNotFound).
	Get(ctx context.Context, homeID, id int64) (*HomeItem, error)
	// Update stores the text, day, time, owner and done of an item.
	Update(ctx context.Context, i *HomeItem) error
	// Delete removes an item of the home (ErrNotFound).
	Delete(ctx context.Context, homeID, id int64) error
	// List returns the items the filter selects: plans by day and time
	// (the undated last), shopping in the order added.
	List(ctx context.Context, f ItemFilter) ([]*HomeItem, error)
	// ClearDone deletes the ticked items of a list the viewer sees and
	// returns how many went.
	ClearDone(ctx context.Context, homeID, viewer int64, kind ItemKind) (int, error)
}
