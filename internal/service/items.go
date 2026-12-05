package service

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/Octanium91/home-bot-go/internal/domain"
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

// ReasonItemText: an empty or too long text of an item.
const ReasonItemText = "item_text"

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
			return nil
		}
		_, w := ParseWhen(text, s.now().In(home.Location()))
		if w.Date.IsZero() {
			return invalid(ReasonDate)
		}
		i.Date, i.Time = w.Date, w.Minutes
		return nil
	})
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
