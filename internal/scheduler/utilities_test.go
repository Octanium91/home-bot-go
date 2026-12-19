package scheduler

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/Octanium91/home-bot-go/internal/domain"
)

func TestUtilityStages(t *testing.T) {
	loc, err := time.LoadLocation("Europe/Kyiv")
	if err != nil {
		t.Skip(err)
	}
	s := &domain.HomeSettings{UtilitiesDay: 12, UtilitiesRepeatDays: 3}
	nov := domain.Period{Year: 2026, Month: time.November}
	day := func(m time.Month, d int) time.Time { return time.Date(2026, m, d, 0, 0, 0, 0, loc) }
	for d, want := range map[int]string{
		11: "", 12: "due", 13: "due", 14: "due", 15: "repeat:2026-12-15", 17: "repeat:2026-12-15",
		18: "repeat:2026-12-18", 31: "repeat:2026-12-30",
	} {
		got := ""
		if st := utilityStages(s, loc, day(time.December, d), nov); len(st) == 1 {
			got = string(st[0])
		}
		if got != want {
			t.Errorf("%d.12: %q, want %q", d, got, want)
		}
	}
	// The 31st of a month of 30 days is its last day.
	s.UtilitiesDay = 31
	if st := utilityStages(s, loc, day(time.November, 29), domain.Period{Year: 2026, Month: time.October}); len(st) != 0 {
		t.Errorf("before the day: %v", st)
	}
	if st := utilityStages(s, loc, day(time.November, 30), domain.Period{Year: 2026, Month: time.October}); len(st) != 1 || st[0] != domain.StageDue {
		t.Errorf("the 31st of November: %v", st)
	}
	s.UtilitiesDay = 0
	if st := utilityStages(s, loc, day(time.December, 12), nov); len(st) != 0 {
		t.Errorf("without a day: %v", st)
	}
}

func TestUtilityReminders(t *testing.T) {
	settings := rentOnly(5, 0, 9)
	settings.RentEnabled = false
	settings.UtilitiesEnabled, settings.UtilitiesDay, settings.UtilitiesRepeatDays = true, 12, 3
	f := newFixture(t, domain.LangEN, settings)
	ctx := context.Background()
	run := func(d, h int) []sentMsg {
		t.Helper()
		f.notifier.reset()
		if err := f.sched.RunOnce(ctx, at(t, "Europe/Kyiv", 2026, 12, d, h, 0)); err != nil {
			t.Fatal(err)
		}
		return f.notifier.messages()
	}
	if got := run(11, 10); len(got) != 0 {
		t.Fatalf("the day before: %+v", got)
	}
	if got := run(12, 8); len(got) != 0 {
		t.Fatalf("before the notify hour: %+v", got)
	}
	got := run(12, 9)
	if len(got) != 1 || got[0].Text != "🧾 The utilities for November 2026: they are usually paid around Dec 12, 2026. Paid already?" {
		t.Fatalf("on the day: %+v", got)
	}
	if b := got[0].Buttons; len(b) != 3 || b[0][0].Data != domain.CBUtilPaid+"2026-11" || b[1][0].Data != domain.CBUtilReceipt+"2026-11" ||
		b[1][0].Text != "📄 Upload receipt" || b[2][1].Data != domain.CBUtilSkip+"2026-11" {
		t.Errorf("buttons = %+v", b)
	}
	for _, d := range []int{12, 13, 14} {
		if got := run(d, 15); len(got) != 0 {
			t.Errorf("again on %d.12: %+v", d, got)
		}
	}
	if got := run(15, 9); len(got) != 1 || !strings.Contains(got[0].Text, "are still not recorded (due Dec 12, 2026)") {
		t.Errorf("3 days later: %+v", got)
	}
	// Recorded: no more.
	f.payments.utilities = map[string]bool{paidKey(1, domain.Period{Year: 2026, Month: time.November}): true}
	if got := run(18, 9); len(got) != 0 {
		t.Errorf("after the bill: %+v", got)
	}
	// Put aside for the month.
	f.payments.utilities = nil
	_ = f.log.MarkSent(ctx, 1, domain.ReminderUtility, domain.Period{Year: 2026, Month: time.November}, domain.StageSkip)
	if got := run(21, 9); len(got) != 0 {
		t.Errorf("after not this month: %+v", got)
	}
	// Off with the utilities line.
	settings.UtilitiesEnabled = false
	if got := run(24, 9); len(got) != 0 {
		t.Errorf("utilities off: %+v", got)
	}
}

func TestRunOnceWaitsForTheClock(t *testing.T) {
	f := newFixture(t, domain.LangEN, rentOnly(1, 0, 9))
	server := &domain.ServerTime{}
	f.sched.SetServerTime(server)
	server.Observe(time.Now())
	// A clock two years ahead tells no rent.
	if err := f.sched.RunOnce(context.Background(), time.Now().AddDate(2, 0, 0)); err != nil {
		t.Fatal(err)
	}
	if got := f.notifier.messages(); len(got) != 0 {
		t.Fatalf("a wrong clock reminded: %+v", got)
	}
}

func TestDigestTellsWhatIsDue(t *testing.T) {
	f, _, _ := digestFixture(t)
	settings := f.settings.byUser[1]
	settings.UtilitiesEnabled, settings.UtilitiesDay = true, 12
	owner := f.users.users[0]
	owner.EveningEnabled, owner.EveningHour = true, 21
	owner.EveningParts = append([]domain.DigestPart(nil), domain.DefaultEveningParts...)
	ctx := context.Background()

	// The evening of the 11th: the utilities tomorrow.
	if err := f.sched.RunOnce(ctx, at(t, "Europe/Kyiv", 2026, 12, 11, 21, 5)); err != nil {
		t.Fatal(err)
	}
	var evening string
	for _, m := range f.notifier.messages() {
		if strings.Contains(m.Text, "Good evening") && m.ChatID == 100 {
			evening = m.Text
		}
	}
	if !strings.Contains(evening, "📌 Tomorrow: the utilities for November 2026 are due") {
		t.Errorf("evening digest:\n%s", evening)
	}
	// The morning of the 14th: not recorded since the 12th; the rent of the
	// 5th is overdue too.
	f.notifier.reset()
	if err := f.sched.RunOnce(ctx, at(t, "Europe/Kyiv", 2026, 12, 14, 10, 5)); err != nil {
		t.Fatal(err)
	}
	var morning string
	for _, m := range f.digests() {
		if m.ChatID == 100 {
			morning = m.Text
		}
	}
	if !strings.Contains(morning, "📅 Today: the rent is 9 days overdue; the utilities for November 2026 are not recorded (due Dec 12, 2026)") {
		t.Errorf("morning digest:\n%s", morning)
	}
	// The evening of the 4th: the rent tomorrow.
	f.notifier.reset()
	f.payments.utilities = map[string]bool{paidKey(1, domain.Period{Year: 2026, Month: time.November}): true}
	if err := f.sched.RunOnce(ctx, at(t, "Europe/Kyiv", 2027, 1, 4, 21, 5)); err != nil {
		t.Fatal(err)
	}
	for _, m := range f.notifier.messages() {
		if strings.Contains(m.Text, "Good evening") && m.ChatID == 100 && !strings.Contains(m.Text, "📌 Tomorrow: the rent is due") {
			t.Errorf("evening of 4.01:\n%s", m.Text)
		}
	}
}
