package service

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/Octanium91/home-bot-go/internal/domain"
	"github.com/Octanium91/home-bot-go/internal/journal"
)

// Items keeps the lists of a home: plans and notes, the shopping list. An
// item is the home's (everybody of it sees and changes it, the default) or
// a person's own (only they see it).
type Items struct {
	repos *domain.Repositories
	now   func() time.Time
}

// NewItems creates the service.
func NewItems(repos *domain.Repositories) *Items {
	return &Items{repos: repos, now: time.Now}
}

// The reasons a change of an item is refused.
const (
	// ReasonItemText: an empty or too long text of an item.
	ReasonItemText = "item_text"
	// ReasonItemNotes: too long steps.
	ReasonItemNotes = "item_notes"
	// ReasonItemUntil: a last day before the first, or of a plan that does
	// not repeat.
	ReasonItemUntil = "item_until"
	// ReasonItemRemind: a reminder of a plan without a time.
	ReasonItemRemind = "item_remind"
)

// maxShoppingAtOnce bounds the entries one message adds to the shopping list.
const maxShoppingAtOnce = 30

// Plan adds a plan or a note from text, its day and time taken from it
// (ParseWhen, in the home's time zone); personal makes it the actor's own.
func (s *Items) Plan(ctx context.Context, home, actor *domain.User, text string, personal bool) (*domain.HomeItem, error) {
	rest, w := ParseWhen(text, s.now().In(home.Location()))
	if rest == "" {
		rest = strings.TrimSpace(text)
	}
	i := &domain.HomeItem{HomeID: home.ID, Kind: domain.ItemPlan, Text: rest, Date: w.Date, Time: w.Minutes, CreatedBy: actor.ID}
	if personal {
		i.OwnerID = actor.ID
	}
	if err := checkText(i.Text); err != nil {
		return nil, err
	}
	if err := s.repos.Items.Add(ctx, i); err != nil {
		return nil, fmt.Errorf("add a plan: %w", err)
	}
	return i, nil
}

// Shop adds entries to the shopping list: one per line or comma ("milk,
// bread"); personal makes them the actor's own.
func (s *Items) Shop(ctx context.Context, home, actor *domain.User, text string, personal bool) ([]*domain.HomeItem, error) {
	var names []string
	for _, line := range strings.FieldsFunc(text, func(r rune) bool { return r == '\n' || r == ',' || r == ';' }) {
		if n := strings.TrimSpace(strings.TrimLeft(strings.TrimSpace(line), "-•*")); n != "" {
			names = append(names, n)
		}
	}
	if len(names) == 0 {
		return nil, invalid(ReasonItemText)
	}
	if len(names) > maxShoppingAtOnce {
		names = names[:maxShoppingAtOnce]
	}
	var out []*domain.HomeItem
	for _, n := range names {
		if err := checkText(n); err != nil {
			return out, err
		}
		i := &domain.HomeItem{HomeID: home.ID, Kind: domain.ItemShopping, Text: n, Time: -1, CreatedBy: actor.ID}
		if personal {
			i.OwnerID = actor.ID
		}
		if err := s.repos.Items.Add(ctx, i); err != nil {
			return out, fmt.Errorf("add to the shopping list: %w", err)
		}
		out = append(out, i)
	}
	return out, nil
}

// Get returns an item the actor sees (ErrNotFound otherwise).
func (s *Items) Get(ctx context.Context, home, actor *domain.User, id int64) (*domain.HomeItem, error) {
	i, err := s.repos.Items.Get(ctx, home.ID, id)
	if err != nil {
		return nil, err
	}
	if !i.VisibleTo(actor.ID) {
		return nil, domain.ErrNotFound
	}
	return i, nil
}

// change applies fn to an item the actor sees and stores it.
func (s *Items) change(ctx context.Context, home, actor *domain.User, id int64, fn func(*domain.HomeItem) error) (*domain.HomeItem, error) {
	i, err := s.Get(ctx, home, actor, id)
	if err != nil {
		return nil, err
	}
	if err := fn(i); err != nil {
		return nil, err
	}
	if err := s.repos.Items.Update(ctx, i); err != nil {
		return nil, fmt.Errorf("change an item: %w", err)
	}
	return i, nil
}

// SetText replaces the text of an item; a plan takes its day and time from
// the new text when it names them.
func (s *Items) SetText(ctx context.Context, home, actor *domain.User, id int64, text string) (*domain.HomeItem, error) {
	return s.change(ctx, home, actor, id, func(i *domain.HomeItem) error {
		t := strings.TrimSpace(text)
		if i.Kind == domain.ItemPlan {
			rest, w := ParseWhen(t, s.now().In(home.Location()))
			if !w.Date.IsZero() {
				i.Date, i.Time = w.Date, w.Minutes
				if rest != "" {
					t = rest
				}
			}
		}
		if err := checkText(t); err != nil {
			return err
		}
		i.Text = t
		return nil
	})
}

// SetWhen sets the day and the time of a plan from text ("20.12 18:00",
// "завтра"); "-" takes them away (a note).
func (s *Items) SetWhen(ctx context.Context, home, actor *domain.User, id int64, text string) (*domain.HomeItem, error) {
	return s.change(ctx, home, actor, id, func(i *domain.HomeItem) error {
		if strings.TrimSpace(text) == "-" {
			i.Date, i.Time = time.Time{}, -1
			i.Repeat, i.Until, i.SkipFrom, i.SkipUntil, i.Remind = 0, time.Time{}, time.Time{}, time.Time{}, false
			i.SnoozeUntil = time.Time{}
			return nil
		}
		_, w := ParseWhen(text, s.now().In(home.Location()))
		if w.Date.IsZero() {
			return invalid(ReasonDate)
		}
		if i.Repeats() && !i.Until.IsZero() && w.Date.After(i.Until) {
			return invalid(ReasonItemUntil)
		}
		i.Date, i.Time, i.SnoozeUntil = w.Date, w.Minutes, time.Time{}
		if w.Minutes < 0 {
			i.Remind = false
		}
		return nil
	})
}

// ItemPlan is a change of the steps, the repeat and the reminder of a plan;
// nil fields stay.
type ItemPlan struct {
	Notes *string
	// Repeat: the weekdays (domain.EveryDay, RepeatWeekdays), 0 for once. A
	// plan without a day that starts to repeat starts today.
	Repeat *int
	// Until: the last day (zero: for good).
	Until  *time.Time
	Remind *bool
	// SkipFrom..Skip: the days skipped (Skip zero: none; SkipFrom zero:
	// from now on).
	SkipFrom, Skip *time.Time
}

// SetPlan changes the steps, the repeat and the reminder of a plan.
func (s *Items) SetPlan(ctx context.Context, home, actor *domain.User, id int64, ch ItemPlan) (*domain.HomeItem, error) {
	return s.change(ctx, home, actor, id, func(i *domain.HomeItem) error {
		if ch.Notes != nil {
			n := strings.TrimSpace(*ch.Notes)
			if n == "-" {
				n = ""
			}
			if len([]rune(n)) > domain.MaxItemNotes {
				return invalid(ReasonItemNotes)
			}
			i.Notes = n
		}
		if ch.Repeat != nil {
			i.Repeat = *ch.Repeat & domain.EveryDay
			if i.Repeat != 0 && !i.HasDate() {
				i.Date, i.Time = s.Today(home), -1
			}
			if i.Repeat == 0 {
				i.Until, i.SkipFrom, i.SkipUntil = time.Time{}, time.Time{}, time.Time{}
			}
		}
		if ch.Until != nil {
			if !ch.Until.IsZero() && (!i.Repeats() || ch.Until.Before(i.Date)) {
				return invalid(ReasonItemUntil)
			}
			i.Until = *ch.Until
		}
		if ch.Remind != nil {
			if *ch.Remind && !i.HasTime() {
				return invalid(ReasonItemRemind)
			}
			i.Remind = *ch.Remind
		}
		if ch.Skip != nil {
			i.SkipFrom, i.SkipUntil = time.Time{}, *ch.Skip
			if ch.SkipFrom != nil && !ch.Skip.IsZero() {
				i.SkipFrom = *ch.SkipFrom
			}
		}
		return nil
	})
}

// Done marks a plan done on day (its reminder says no more that day).
func (s *Items) Done(ctx context.Context, home, actor *domain.User, id int64, day time.Time) (*domain.HomeItem, error) {
	i, err := s.change(ctx, home, actor, id, func(i *domain.HomeItem) error {
		if day.After(i.LastDone) {
			i.LastDone = day
		}
		i.SnoozeUntil = time.Time{}
		return nil
	})
	if err == nil {
		journal.Record(ctx, s.repos.Journal, domain.JournalEntry{
			UserID: home.ID, Category: domain.JournalReminder, Type: domain.EntryPlanDone,
			Details: map[string]any{"item_id": i.ID, "text": i.Text, "day": day.Format(time.DateOnly), "by": actor.ID},
		})
	}
	return i, err
}

// Snooze moves the reminder of a plan to at.
func (s *Items) Snooze(ctx context.Context, home, actor *domain.User, id int64, at time.Time) (*domain.HomeItem, error) {
	i, err := s.change(ctx, home, actor, id, func(i *domain.HomeItem) error {
		i.SnoozeUntil = at
		return nil
	})
	if err == nil {
		journal.Record(ctx, s.repos.Journal, domain.JournalEntry{
			UserID: home.ID, Category: domain.JournalReminder, Type: domain.EntryPlanSnoozed,
			Details: map[string]any{"item_id": i.ID, "text": i.Text, "until": at.UTC().Format(time.RFC3339), "by": actor.ID},
		})
	}
	return i, err
}

// SetShared makes an item the home's or the actor's own.
func (s *Items) SetShared(ctx context.Context, home, actor *domain.User, id int64, shared bool) (*domain.HomeItem, error) {
	return s.change(ctx, home, actor, id, func(i *domain.HomeItem) error {
		i.OwnerID = 0
		if !shared {
			i.OwnerID = actor.ID
		}
		return nil
	})
}

// Toggle ticks an item (bought) or unticks it.
func (s *Items) Toggle(ctx context.Context, home, actor *domain.User, id int64) (*domain.HomeItem, error) {
	return s.change(ctx, home, actor, id, func(i *domain.HomeItem) error {
		i.Done = !i.Done
		i.DoneAt = time.Time{}
		if i.Done {
			i.DoneAt = s.now()
		}
		return nil
	})
}

// Delete removes an item the actor sees and returns it (for an undo).
func (s *Items) Delete(ctx context.Context, home, actor *domain.User, id int64) (*domain.HomeItem, error) {
	i, err := s.Get(ctx, home, actor, id)
	if err != nil {
		return nil, err
	}
	if err := s.repos.Items.Delete(ctx, home.ID, id); err != nil {
		return nil, err
	}
	return i, nil
}

// Put stores an earlier state of an item the actor sees (the undo of a
// change).
func (s *Items) Put(ctx context.Context, home, actor *domain.User, i *domain.HomeItem) error {
	if _, err := s.Get(ctx, home, actor, i.ID); err != nil {
		return err
	}
	return s.repos.Items.Update(ctx, i)
}

// Restore adds a deleted item back (the undo of Delete).
func (s *Items) Restore(ctx context.Context, i *domain.HomeItem) error {
	cp := *i
	cp.ID = 0
	if err := s.repos.Items.Add(ctx, &cp); err != nil {
		return err
	}
	*i = cp
	return nil
}

// Shopping lists what the actor sees of the shopping list (the bought
// ones too when withDone).
func (s *Items) Shopping(ctx context.Context, home, actor *domain.User, withDone bool) ([]*domain.HomeItem, error) {
	return s.repos.Items.List(ctx, domain.ItemFilter{HomeID: home.ID, Viewer: actor.ID, Kind: domain.ItemShopping, WithDone: withDone})
}

// Plans lists the plans the actor sees from the day of from on (the
// earlier ones are past), with the notes without a day when undated.
func (s *Items) Plans(ctx context.Context, home, actor *domain.User, from, to time.Time, undated bool) ([]*domain.HomeItem, error) {
	return s.repos.Items.List(ctx, domain.ItemFilter{HomeID: home.ID, Viewer: actor.ID, Kind: domain.ItemPlan,
		From: from, To: to, Undated: undated})
}

// ClearBought deletes the ticked entries of the shopping list the actor sees.
func (s *Items) ClearBought(ctx context.Context, home, actor *domain.User) (int, error) {
	return s.repos.Items.ClearDone(ctx, home.ID, actor.ID, domain.ItemShopping)
}

// Today returns the local midnight of today in the home, as the date of an
// item (midnight UTC).
func (s *Items) Today(home *domain.User) time.Time {
	t := s.now().In(home.Location())
	return time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, time.UTC)
}

func checkText(t string) error {
	if t == "" || len([]rune(t)) > domain.MaxItemText {
		return invalid(ReasonItemText)
	}
	return nil
}

// IsNotFound tells an item that is gone or not the actor's to see.
func IsNotFound(err error) bool { return errors.Is(err, domain.ErrNotFound) }
