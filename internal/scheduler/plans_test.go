package scheduler

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/Octanium91/home-bot-go/internal/domain"
)

// planItems serves the plans with a reminder.
type planItems struct {
	domain.ItemRepository
	items []*domain.HomeItem
}

func (p *planItems) Reminding(context.Context, time.Time) ([]*domain.HomeItem, error) {
	return p.items, nil
}

func dayUTC(y int, m time.Month, d int) time.Time { return time.Date(y, m, d, 0, 0, 0, 0, time.UTC) }

func TestRemindPlans(t *testing.T) {
	f := newFixture(t, domain.LangEN, rentOnly(1, 0, 23))
	plants := &domain.HomeItem{ID: 7, HomeID: 1, OwnerID: 1, Kind: domain.ItemPlan, Text: "Neighbours' plants",
		Date: dayUTC(2026, 12, 19), Time: 19 * 60, Repeat: domain.EveryDay, Until: dayUTC(2026, 12, 30), Remind: true,
		Notes: "water\nair the rooms\n\nsend a photo"}
	f.sched.repos.Items = &planItems{items: []*domain.HomeItem{plants}}
	run := func(y int, m time.Month, d, h, min int) []sentMsg {
		t.Helper()
		f.notifier.reset()
		if err := f.sched.RemindPlans(context.Background(), at(t, "Europe/Kyiv", y, m, d, h, min)); err != nil {
			t.Fatal(err)
		}
		return f.notifier.messages()
	}

	if got := run(2026, 12, 19, 18, 59); len(got) != 0 {
		t.Fatalf("before its time: %+v", got)
	}
	got := run(2026, 12, 19, 19, 0)
	if len(got) != 1 {
		t.Fatalf("at its time: %+v", got)
	}
	want := "🔔 19:00 · Neighbours' plants\n• water\n• air the rooms\n• send a photo\n\n📅 Until Dec 30, 2026: 12 days left, today included."
	if got[0].Text != want || got[0].ChatID != 100 {
		t.Errorf("reminder = %q", got[0].Text)
	}
	if b := got[0].Buttons; len(b) != 3 || b[0][0].Data != domain.CBPlanDone+"7:2026-12-19" ||
		b[1][1].Data != domain.CBPlanSnooze+"7:60" || b[2][0].Data != domain.CBPlanCard+"7" {
		t.Errorf("buttons = %+v", b)
	}
	if got := run(2026, 12, 19, 19, 1); len(got) != 0 {
		t.Errorf("told twice: %+v", got)
	}

	// Put off: told again at the new time.
	plants.SnoozeUntil = at(t, "Europe/Kyiv", 2026, 12, 19, 19, 30)
	if got := run(2026, 12, 19, 19, 29); len(got) != 0 {
		t.Errorf("before the time put off: %+v", got)
	}
	if got := run(2026, 12, 19, 19, 30); len(got) != 1 || !strings.HasPrefix(got[0].Text, "🔔 19:30 · ") {
		t.Errorf("put off = %+v", got)
	}

	// Done today: no more that day; the next day it comes again.
	plants.LastDone = dayUTC(2026, 12, 20)
	if got := run(2026, 12, 20, 19, 5); len(got) != 0 {
		t.Errorf("done today: %+v", got)
	}
	if got := run(2026, 12, 21, 19, 5); len(got) != 1 {
		t.Errorf("the next day: %+v", got)
	}
	// Late by more than planLate: skipped.
	if got := run(2026, 12, 22, 22, 1); len(got) != 0 {
		t.Errorf("3 h late: %+v", got)
	}
	// Paused.
	plants.SkipFrom, plants.SkipUntil = dayUTC(2026, 12, 23), dayUTC(2026, 12, 24)
	if got := run(2026, 12, 24, 19, 0); len(got) != 0 {
		t.Errorf("paused: %+v", got)
	}
	// The last day, and none after it.
	if got := run(2026, 12, 30, 19, 0); len(got) != 1 || !strings.HasSuffix(got[0].Text, "\n\n🏁 Today is the last day.") {
		t.Errorf("the last day = %+v", got)
	}
	if got := run(2026, 12, 31, 19, 0); len(got) != 0 {
		t.Errorf("after the last day: %+v", got)
	}

	// Each reminder went to the journal.
	n := 0
	for _, e := range f.journal.recorded() {
		if e.Type == domain.EntryReminderSent && e.Details["kind"] == string(domain.ReminderPlan) {
			n++
		}
	}
	if n != 4 {
		t.Errorf("journaled %d reminders, want 4", n)
	}
}

func TestRemindPlansRecipientAndOnce(t *testing.T) {
	f := newFixture(t, domain.LangEN, rentOnly(1, 0, 23))
	f.users.users = append(f.users.users,
		&domain.User{ID: 2, ChatID: 200, Language: domain.LangEN, Onboarded: true},
		&domain.User{ID: 3, ChatID: 300, Language: domain.LangEN, Onboarded: true, Blocked: true})
	f.sched.repos.Items = &planItems{items: []*domain.HomeItem{
		// The home's plan once, added by 2: told to 2.
		{ID: 1, HomeID: 1, CreatedBy: 2, Kind: domain.ItemPlan, Text: "Doctor", Date: dayUTC(2026, 12, 19), Time: 10 * 60, Remind: true},
		// Of a blocked person: nobody.
		{ID: 2, HomeID: 1, OwnerID: 3, Kind: domain.ItemPlan, Text: "Gym", Date: dayUTC(2026, 12, 19), Time: 10 * 60, Remind: true},
		// Without a reminder.
		{ID: 3, HomeID: 1, Kind: domain.ItemPlan, Text: "Guests", Date: dayUTC(2026, 12, 19), Time: 10 * 60},
	}}
	if err := f.sched.RemindPlans(context.Background(), at(t, "Europe/Kyiv", 2026, 12, 19, 10, 0)); err != nil {
		t.Fatal(err)
	}
	got := f.notifier.messages()
	if len(got) != 1 || got[0].ChatID != 200 || got[0].Text != "🔔 10:00 · Doctor" {
		t.Fatalf("sent = %+v", got)
	}
	f.notifier.reset()
	_ = f.sched.RemindPlans(context.Background(), at(t, "Europe/Kyiv", 2026, 12, 20, 10, 0))
	if got := f.notifier.messages(); len(got) != 0 {
		t.Errorf("a plan once told the next day: %+v", got)
	}
}

func TestRemindPlansClock(t *testing.T) {
	f := newFixture(t, domain.LangEN, rentOnly(1, 0, 23))
	f.sched.repos.Items = &planItems{items: []*domain.HomeItem{
		{ID: 1, HomeID: 1, OwnerID: 1, Kind: domain.ItemPlan, Text: "Plants", Date: dayUTC(2028, 1, 1), Time: 0, Repeat: domain.EveryDay, Remind: true},
	}}
	server := &domain.ServerTime{}
	f.sched.SetServerTime(server)
	ahead := time.Date(2028, 1, 1, 0, 1, 0, 0, time.UTC)

	// Telegram's time not known yet after a start: nothing.
	if err := f.sched.RemindPlans(context.Background(), ahead); err != nil {
		t.Fatal(err)
	}
	// Telegram tells today's time: a clock two years ahead tells nothing.
	server.Observe(time.Now())
	_ = f.sched.RemindPlans(context.Background(), ahead)
	if got := f.notifier.messages(); len(got) != 0 {
		t.Fatalf("a wrong clock reminded: %+v", got)
	}
	// The clock agrees: it goes.
	server.Observe(ahead)
	_ = f.sched.RemindPlans(context.Background(), ahead)
	if got := f.notifier.messages(); len(got) != 1 {
		t.Fatalf("with the clock confirmed: %+v", got)
	}
}
