package telegram

import (
	"context"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/Octanium91/home-bot-go/internal/devices"
	"github.com/Octanium91/home-bot-go/internal/domain"
)

// fakeSchedules keeps the schedules in memory; who may keep them is as in
// devices.Schedules.
type fakeSchedules struct {
	mu   sync.Mutex
	hub  *fakeHub
	rows []*domain.DeviceSchedule
	runs map[int64]*domain.ScheduleRun
}

func (f *fakeSchedules) List(_ context.Context, homeID int64) ([]*domain.DeviceSchedule, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []*domain.DeviceSchedule
	for _, s := range f.rows {
		if s.HomeID == homeID {
			c := *s
			out = append(out, &c)
		}
	}
	return out, nil
}

func (f *fakeSchedules) Get(_ context.Context, homeID, id int64) (*domain.DeviceSchedule, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, s := range f.rows {
		if s.HomeID == homeID && s.ID == id {
			c := *s
			return &c, nil
		}
	}
	return nil, domain.ErrNotFound
}

func (f *fakeSchedules) LastRuns(context.Context, int64) (map[int64]*domain.ScheduleRun, error) {
	return f.runs, nil
}

func (f *fakeSchedules) MayManage(u *domain.User, s *domain.DeviceSchedule) bool {
	if u.Role == domain.RoleSuperuser {
		return true
	}
	v, ok := f.hub.Get(s.HomeID, s.DeviceID)
	return u.Role == domain.RoleAdmin && ok && v.MayUse(u, s.Action)
}

func (f *fakeSchedules) Add(_ context.Context, u *domain.User, s *domain.DeviceSchedule) error {
	if !f.MayManage(u, s) {
		return devices.ErrNotAllowed
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	s.ID, s.CreatedBy, s.Enabled, s.Report = int64(len(f.rows)+1), u.ID, true, domain.ReportAll
	c := *s
	f.rows = append(f.rows, &c)
	return nil
}

func (f *fakeSchedules) set(id int64, change func(*domain.DeviceSchedule)) (*domain.DeviceSchedule, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, s := range f.rows {
		if s.ID == id {
			change(s)
			c := *s
			return &c, nil
		}
	}
	return nil, domain.ErrNotFound
}

func (f *fakeSchedules) Change(_ context.Context, u *domain.User, s *domain.DeviceSchedule) error {
	if !f.MayManage(u, s) {
		return devices.ErrNotAllowed
	}
	_, err := f.set(s.ID, func(x *domain.DeviceSchedule) { *x = *s; x.CreatedBy = u.ID })
	return err
}

func (f *fakeSchedules) SetEnabled(ctx context.Context, u *domain.User, homeID, id int64, on bool) (*domain.DeviceSchedule, error) {
	s, err := f.Get(ctx, homeID, id)
	if err != nil {
		return nil, err
	}
	if !f.MayManage(u, s) {
		return nil, devices.ErrNotAllowed
	}
	return f.set(id, func(x *domain.DeviceSchedule) {
		x.Enabled, x.PausedWhy = on, ""
		if !on {
			x.PausedWhy = domain.PausedByUser
		}
	})
}

func (f *fakeSchedules) SetReport(_ context.Context, _ *domain.User, _, id int64, report string) (*domain.DeviceSchedule, error) {
	return f.set(id, func(x *domain.DeviceSchedule) { x.Report = report })
}

func (f *fakeSchedules) Remove(ctx context.Context, u *domain.User, homeID, id int64) error {
	s, err := f.Get(ctx, homeID, id)
	if err != nil {
		return err
	}
	if !f.MayManage(u, s) {
		return devices.ErrNotAllowed
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.rows = slices.DeleteFunc(f.rows, func(x *domain.DeviceSchedule) bool { return x.ID == id })
	return nil
}

func withSchedules(t *testing.T, tb *testBot) (*fakeHub, *fakeSchedules) {
	t.Helper()
	h := withDevices(t, tb)
	f := &fakeSchedules{hub: h, runs: map[int64]*domain.ScheduleRun{}}
	tb.deps.Schedules = f
	return h, f
}

// buttonWith returns the data of the first button that starts with prefix.
func buttonWith(t *testing.T, m sentMessage, prefix string) string {
	t.Helper()
	for _, d := range m.inlineData() {
		if strings.HasPrefix(d, prefix) {
			return d
		}
	}
	t.Fatalf("no button %s… in %v", prefix, m.inlineData())
	return ""
}

func TestSchedulesNew(t *testing.T) {
	tb := newTestBot(t)
	onboardWithoutInverter(t, tb)
	_, f := withSchedules(t, tb)

	tb.text(t, "/devices")
	tb.press(t, tb.api.last().messageID, domain.CBDevice+"1")
	card := tb.api.last()
	tb.press(t, card.messageID, cbSchedules+"l:1")
	list := tb.expectLast(t, "⏰ Schedules · Gate")
	tb.press(t, list.messageID, cbSchedules+"n:1")
	pick := tb.expectLast(t, "Which action to schedule?")
	tb.press(t, pick.messageID, cbSchedules+"na:1:mode")
	value := tb.expectLast(t, "mode?")
	tb.press(t, value.messageID, buttonWith(t, value, cbDevices+"v:"))

	// The params are in: when, not sent.
	when := tb.expectLast(t, "When: every day")
	if len(tb.deps.Devices.(*fakeHub).acts) != 0 {
		t.Fatal("a schedule being made was sent")
	}
	if when.hasButton(buttonWith(t, when, cbSchedules+"t:")) && strings.Contains(when.text, "⚠️") {
		t.Error("the warning before the time")
	}
	tb.press(t, when.messageID, buttonWith(t, when, cbSchedules+"w:")[:len(buttonWith(t, when, cbSchedules+"w:"))-1]+"wd")
	when = tb.expectLast(t, "When: weekdays")
	tb.press(t, when.messageID, buttonWith(t, when, cbSchedules+"t:"))
	if tb.state(t) != string(stSchTime) {
		t.Fatalf("state %q", tb.state(t))
	}
	tb.text(t, "25:99")
	tb.expectLast(t, "Type the time like 07:30")
	tb.text(t, "7:30")
	ready := tb.expectLast(t, "When: weekdays, 07:30")
	if !strings.Contains(ready.text, "⚠️ It goes out without asking") || tb.state(t) != "" {
		t.Errorf("ready %q, state %q", ready.text, tb.state(t))
	}
	tb.press(t, ready.messageID, buttonWith(t, ready, cbSchedules+"y:"))
	saved := tb.expectLast(t, "⏰ Gate · Mode: auto")
	if len(f.rows) != 1 {
		t.Fatalf("%d schedules", len(f.rows))
	}
	s := f.rows[0]
	if s.Days != daysWeekdays || s.Minute != 7*60+30 || s.Params["mode"] != "auto" || s.Action != "mode" {
		t.Errorf("saved %+v", s)
	}
	for _, want := range []string{"Next: ", "Reports: every run"} {
		if !strings.Contains(saved.text, want) {
			t.Errorf("card %q: no %q", saved.text, want)
		}
	}

	// Pause, failures only, then delete.
	tb.press(t, saved.messageID, cbSchedules+"p:1")
	tb.expectLast(t, "⏸ Paused")
	tb.press(t, saved.messageID, cbSchedules+"rf:1")
	tb.expectLast(t, "Reports: failures only")
	tb.press(t, saved.messageID, cbSchedules+"rm:1")
	tb.expectLast(t, "Delete this schedule?")
	tb.press(t, saved.messageID, cbSchedules+"rmy:1")
	tb.expectLast(t, "Nothing yet")
	if len(f.rows) != 0 {
		t.Error("not deleted")
	}
}

func TestSchedulesOnceAndChange(t *testing.T) {
	tb := newTestBot(t)
	onboardWithoutInverter(t, tb)
	_, f := withSchedules(t, tb)

	tb.text(t, "/devices")
	tb.press(t, tb.api.last().messageID, domain.CBDevice+"1")
	tb.press(t, tb.api.last().messageID, cbSchedules+"n:1")
	tb.press(t, tb.api.last().messageID, cbSchedules+"na:1:pulse")
	when := tb.expectLast(t, "When: every day")
	once := buttonWith(t, when, cbSchedules+"w:")
	once = once[:strings.LastIndex(once, ":")+1] + "once"
	tb.press(t, when.messageID, once)
	tb.expectLast(t, "day and the time")
	tb.press(t, when.messageID, buttonWith(t, when, cbSchedules+"t:"))
	tb.text(t, "tomorrow 7:30")
	ready := tb.expectLast(t, "07:30")
	tb.press(t, ready.messageID, buttonWith(t, ready, cbSchedules+"y:"))
	if len(f.rows) != 1 || f.rows[0].Days != 0 || f.rows[0].OnDate.IsZero() || f.rows[0].Minute != 450 {
		t.Fatalf("saved %+v", f.rows)
	}
	want := tb.now().In(tb.user(t).Location()).AddDate(0, 0, 1)
	if d := f.rows[0].OnDate; d.Day() != want.Day() || d.Month() != want.Month() {
		t.Errorf("on %v, want %v", d, want)
	}

	// Change when: every day at 08:00, the action and params kept.
	tb.press(t, ready.messageID, cbSchedules+"e:1")
	when = tb.api.last()
	every := buttonWith(t, when, cbSchedules+"w:")
	every = every[:strings.LastIndex(every, ":")+1] + "d"
	tb.press(t, when.messageID, every)
	tb.press(t, when.messageID, buttonWith(t, when, cbSchedules+"t:"))
	tb.text(t, "08:00")
	ready = tb.api.last()
	tb.press(t, ready.messageID, buttonWith(t, ready, cbSchedules+"y:"))
	if len(f.rows) != 1 || f.rows[0].Days != domain.EveryDay || f.rows[0].Minute != 480 || f.rows[0].Action != "pulse" {
		t.Errorf("changed %+v", f.rows)
	}
}

func TestSchedulesOthers(t *testing.T) {
	tb := newTestBot(t)
	onboardWithoutInverter(t, tb)
	h, f := withSchedules(t, tb)
	h.views[0].Helpers = []string{"mode"}
	owner := tb.user(t)
	f.rows = []*domain.DeviceSchedule{
		{ID: 1, HomeID: owner.ID, DeviceID: 1, Action: "mode", Params: map[string]any{"mode": "on"}, Days: domain.EveryDay, Minute: 600, Enabled: true, CreatedBy: owner.ID},
		{ID: 2, HomeID: owner.ID, DeviceID: 1, Action: "pulse", Params: map[string]any{}, Days: domain.EveryDay, Minute: 660, Enabled: true, CreatedBy: owner.ID},
	}
	f.runs[1] = &domain.ScheduleRun{ScheduleID: 1, DueAt: tb.now(), Status: domain.RunFailed, Text: "Skipped: it is raining"}
	tb.join(t, olga, tb.invite(t, domain.RoleAdmin))

	// A helper: the schedule of an action they may use is theirs to keep,
	// the other one only to see.
	tb.send(t, olga, "/devices")
	tb.tap(t, olga, tb.lastTo(t, olga.id).messageID, domain.CBDevice+"1")
	tb.tap(t, olga, tb.lastTo(t, olga.id).messageID, cbSchedules+"l:1")
	list := tb.lastTo(t, olga.id)
	if !list.hasButton(cbSchedules+"n:1") || !list.hasButton(domain.CBSchedule+"1") || !list.hasButton(domain.CBSchedule+"2") {
		t.Errorf("a helper's list: %v", list.inlineData())
	}
	tb.tap(t, olga, list.messageID, domain.CBSchedule+"1")
	mine := tb.lastTo(t, olga.id)
	if !mine.hasButton(cbSchedules+"p:1") || !strings.Contains(mine.text, "Skipped: it is raining") {
		t.Errorf("a helper's schedule: %q %v", mine.text, mine.inlineData())
	}
	tb.tap(t, olga, list.messageID, domain.CBSchedule+"2")
	if other := tb.lastTo(t, olga.id); other.hasButton(cbSchedules+"p:2") || other.hasButton(cbSchedules+"rm:2") {
		t.Errorf("a helper may keep the owner's pulse: %v", other.inlineData())
	}
	tb.tap(t, olga, list.messageID, cbSchedules+"rmy:2")
	if len(f.rows) != 2 {
		t.Error("a helper removed the owner's pulse")
	}
	tb.tap(t, olga, list.messageID, cbSchedules+"na:1:pulse")
	for _, d := range tb.lastTo(t, olga.id).inlineData() {
		if strings.HasPrefix(d, cbSchedules+"t:") || strings.HasPrefix(d, cbDevices+"y:") {
			t.Errorf("a helper schedules an action they may not use: %v", tb.lastTo(t, olga.id).inlineData())
		}
	}
}
