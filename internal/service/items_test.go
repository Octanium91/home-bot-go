package service

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/Octanium91/home-bot-go/internal/domain"
)

// oneItem keeps the items of a test in memory.
type oneItem struct {
	domain.ItemRepository
	items map[int64]*domain.HomeItem
}

func (o *oneItem) Add(_ context.Context, i *domain.HomeItem) error {
	i.ID = int64(len(o.items) + 1)
	c := *i
	o.items[i.ID] = &c
	return nil
}

func (o *oneItem) Get(_ context.Context, _, id int64) (*domain.HomeItem, error) {
	i, ok := o.items[id]
	if !ok {
		return nil, domain.ErrNotFound
	}
	c := *i
	return &c, nil
}

func (o *oneItem) Update(_ context.Context, i *domain.HomeItem) error {
	c := *i
	o.items[i.ID] = &c
	return nil
}

func TestItemPlan(t *testing.T) {
	ctx := context.Background()
	repos := newRepos()
	repos.Items = &oneItem{items: map[int64]*domain.HomeItem{}}
	j := &fakeJournal{}
	repos.Journal = j
	s := NewItems(repos)
	home := &domain.User{ID: 1, Timezone: "Europe/Kyiv"}
	s.now = func() time.Time { return time.Date(2026, 12, 19, 10, 0, 0, 0, time.UTC) }
	today := time.Date(2026, 12, 19, 0, 0, 0, 0, time.UTC)
	reason := func(err error) string { return ValidationReason(err) }

	i, err := s.Plan(ctx, home, home, "the neighbours' plants", true)
	if err != nil {
		t.Fatal(err)
	}
	on, daily, until := true, domain.EveryDay, time.Date(2026, 12, 30, 0, 0, 0, 0, time.UTC)
	if _, err := s.SetPlan(ctx, home, home, i.ID, ItemPlan{Remind: &on}); reason(err) != ReasonItemRemind {
		t.Errorf("a reminder without a time = %v", err)
	}
	if _, err := s.SetPlan(ctx, home, home, i.ID, ItemPlan{Until: &until}); reason(err) != ReasonItemUntil {
		t.Errorf("a last day of a plan once = %v", err)
	}
	// Repeating, a note gets today as its first day.
	if i, err = s.SetPlan(ctx, home, home, i.ID, ItemPlan{Repeat: &daily, Until: &until}); err != nil || !i.Date.Equal(today) || !i.Until.Equal(until) {
		t.Fatalf("repeat = %+v, %v", i, err)
	}
	if i, err = s.SetWhen(ctx, home, home, i.ID, "19:00"); err != nil || i.Time != 19*60 {
		t.Fatalf("the time = %+v, %v", i, err)
	}
	steps := "feed\nclean up"
	if i, err = s.SetPlan(ctx, home, home, i.ID, ItemPlan{Remind: &on, Notes: &steps}); err != nil || !i.Remind || len(i.Steps()) != 2 {
		t.Fatalf("remind = %+v, %v", i, err)
	}
	long := string(make([]rune, domain.MaxItemNotes+1))
	if _, err := s.SetPlan(ctx, home, home, i.ID, ItemPlan{Notes: &long}); reason(err) != ReasonItemNotes {
		t.Errorf("too long steps = %v", err)
	}
	early := today.AddDate(0, 0, -1)
	if _, err := s.SetPlan(ctx, home, home, i.ID, ItemPlan{Until: &early}); reason(err) != ReasonItemUntil {
		t.Errorf("a last day before the first = %v", err)
	}
	if _, err := s.SetWhen(ctx, home, home, i.ID, "31.12.2026 19:00"); reason(err) != ReasonItemUntil {
		t.Errorf("a first day after the last = %v", err)
	}

	// Done and put off are journaled.
	if i, err = s.Done(ctx, home, home, i.ID, today); err != nil || !i.DoneOn(today) {
		t.Fatalf("done = %+v, %v", i, err)
	}
	later := s.now().Add(30 * time.Minute)
	if i, err = s.Snooze(ctx, home, home, i.ID, later); err != nil || !i.SnoozeUntil.Equal(later) {
		t.Fatalf("snooze = %+v, %v", i, err)
	}
	// Done an earlier day keeps the later one.
	if i, _ = s.Done(ctx, home, home, i.ID, today.AddDate(0, 0, -3)); !i.LastDone.Equal(today) || !i.SnoozeUntil.IsZero() {
		t.Errorf("an earlier done = %+v", i)
	}
	got := j.recorded()
	if len(got) != 3 || got[0].Type != domain.EntryPlanDone || got[1].Type != domain.EntryPlanSnoozed ||
		got[0].Category != domain.JournalReminder || got[0].Details["day"] != "2026-12-19" || got[1].Details["text"] != "the neighbours' plants" {
		t.Errorf("journal = %+v", got)
	}

	// Without a day it is a note again: no repeat, no reminder.
	if i, err = s.SetWhen(ctx, home, home, i.ID, "-"); err != nil || i.Repeats() || i.Remind || !i.Until.IsZero() {
		t.Errorf("a note = %+v, %v", i, err)
	}
	if _, err := s.Done(ctx, home, home, 99, today); !errors.Is(err, domain.ErrNotFound) {
		t.Errorf("done of a missing plan = %v", err)
	}
}
