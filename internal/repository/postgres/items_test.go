package postgres

import (
	"strings"
	"testing"
	"time"

	"github.com/Octanium91/home-bot-go/internal/domain"
)

func TestItemReminders(t *testing.T) {
	db := newTestDB(t)
	ctx, items := db.ctx, db.repos.Items
	home := db.newUser(t, 1)
	day := func(m time.Month, d int) time.Time { return time.Date(2026, m, d, 0, 0, 0, 0, time.UTC) }
	add := func(i *domain.HomeItem) *domain.HomeItem {
		t.Helper()
		i.HomeID, i.CreatedBy, i.Kind = home.ID, home.ID, domain.ItemPlan
		mustNoErr(t, "add "+i.Text, items.Add(ctx, i))
		return i
	}
	snooze := time.Date(2026, 12, 19, 17, 30, 0, 0, time.UTC)
	plants := add(&domain.HomeItem{Text: "Plants", Date: day(12, 19), Time: 19 * 60, Repeat: domain.EveryDay, Until: day(12, 30),
		Remind: true, Notes: "water\nair the rooms", LastDone: day(12, 19), SnoozeUntil: snooze, SkipFrom: day(12, 23), SkipUntil: day(12, 24)})
	add(&domain.HomeItem{Text: "Gym", Date: day(12, 1), Time: 8 * 60, Repeat: domain.RepeatWeekdays, Remind: true})
	add(&domain.HomeItem{Text: "Guests", Date: day(12, 20), Time: 18 * 60})
	add(&domain.HomeItem{Text: "Old", Date: day(11, 1), Time: 9 * 60, Remind: true})

	got, err := items.Get(ctx, home.ID, plants.ID)
	mustNoErr(t, "get", err)
	if got.Repeat != domain.EveryDay || !got.Until.Equal(day(12, 30)) || !got.Remind || got.Notes != "water\nair the rooms" ||
		!got.LastDone.Equal(day(12, 19)) || !got.SnoozeUntil.Equal(snooze) || !got.SkipFrom.Equal(day(12, 23)) || !got.SkipUntil.Equal(day(12, 24)) {
		t.Fatalf("plants = %+v", got)
	}

	names := func(l []*domain.HomeItem) string {
		var s []string
		for _, i := range l {
			s = append(s, i.Text)
		}
		return strings.Join(s, ",")
	}
	list := func(from, to time.Time) string {
		t.Helper()
		l, err := items.List(ctx, domain.ItemFilter{HomeID: home.ID, Viewer: home.ID, Kind: domain.ItemPlan, From: from, To: to})
		mustNoErr(t, "list", err)
		return names(l)
	}
	// Sunday the 20th: the plants (19:00) after the guests (18:00); no gym.
	if got := list(day(12, 20), day(12, 20)); got != "Guests,Plants" {
		t.Errorf("the 20th = %s", got)
	}
	if got := list(day(12, 21), day(12, 21)); got != "Gym,Plants" {
		t.Errorf("the 21st = %s", got)
	}
	if got := list(day(12, 31), time.Time{}); got != "Gym" {
		t.Errorf("from the 31st = %s", got)
	}

	rem, err := items.Reminding(ctx, day(12, 18))
	mustNoErr(t, "reminding", err)
	if names(rem) != "Plants,Gym" {
		t.Errorf("reminding = %s", names(rem))
	}

	// The constraints.
	mustErrIs(t, "a reminder without a time", items.Add(ctx, &domain.HomeItem{HomeID: home.ID, Kind: domain.ItemPlan,
		Text: "x", Date: day(12, 20), Time: -1, Remind: true}), domain.ErrValidation)
	mustErrIs(t, "a last day before the first", items.Add(ctx, &domain.HomeItem{HomeID: home.ID, Kind: domain.ItemPlan,
		Text: "x", Date: day(12, 20), Time: -1, Repeat: domain.EveryDay, Until: day(12, 19)}), domain.ErrValidation)

	// A repeating plan goes with its last day; one for good stays.
	_, err = db.repos.Journal.Prune(ctx, time.Date(2027, 3, 20, 0, 0, 0, 0, time.UTC))
	mustNoErr(t, "prune", err)
	if got := db.count(t, "home_items", "TRUE"); got != 3 {
		t.Errorf("after a prune at 20.03: %d items, want 3 (the old one went)", got)
	}
	_, err = db.repos.Journal.Prune(ctx, time.Date(2027, 4, 5, 0, 0, 0, 0, time.UTC))
	mustNoErr(t, "prune", err)
	if got := db.count(t, "home_items", "TRUE"); got != 1 {
		t.Errorf("after a prune at 05.04: %d items, want the gym only", got)
	}
}
