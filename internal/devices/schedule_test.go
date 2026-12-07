package devices

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Octanium91/home-bot-go/internal/domain"
)

// memSchedules is an in-memory DeviceScheduleRepository.
type memSchedules struct {
	mu     sync.Mutex
	next   int64
	rows   map[int64]domain.DeviceSchedule
	runs   map[runKey]domain.ScheduleRun
	claims int
	pruned time.Time
	// failFinish fails that many Finish calls.
	failFinish int
}

func newMemSchedules() *memSchedules {
	return &memSchedules{rows: map[int64]domain.DeviceSchedule{}, runs: map[runKey]domain.ScheduleRun{}}
}

func (m *memSchedules) Create(_ context.Context, s *domain.DeviceSchedule) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.next++
	s.ID = m.next
	m.rows[s.ID] = *s
	return nil
}

func (m *memSchedules) Get(_ context.Context, homeID, id int64) (*domain.DeviceSchedule, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	s, ok := m.rows[id]
	if !ok || s.HomeID != homeID {
		return nil, domain.ErrNotFound
	}
	return &s, nil
}

func (m *memSchedules) list(keep func(*domain.DeviceSchedule) bool) []*domain.DeviceSchedule {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []*domain.DeviceSchedule
	for _, s := range m.rows {
		if keep(&s) {
			out = append(out, &s)
		}
	}
	slices.SortFunc(out, func(a, b *domain.DeviceSchedule) int { return int(a.ID - b.ID) })
	return out
}

func (m *memSchedules) List(_ context.Context, homeID int64) ([]*domain.DeviceSchedule, error) {
	return m.list(func(s *domain.DeviceSchedule) bool { return s.HomeID == homeID }), nil
}

func (m *memSchedules) ListEnabled(context.Context) ([]*domain.DeviceSchedule, error) {
	return m.list(func(s *domain.DeviceSchedule) bool { return s.Enabled }), nil
}

func (m *memSchedules) Update(_ context.Context, s *domain.DeviceSchedule) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.rows[s.ID]; !ok {
		return domain.ErrNotFound
	}
	m.rows[s.ID] = *s
	return nil
}

func (m *memSchedules) Delete(_ context.Context, homeID, id int64) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if s, ok := m.rows[id]; !ok || s.HomeID != homeID {
		return domain.ErrNotFound
	}
	delete(m.rows, id)
	return nil
}

func (m *memSchedules) Stop(_ context.Context, id int64, why string, updatedAt time.Time) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	s, ok := m.rows[id]
	if !ok || !s.UpdatedAt.Equal(updatedAt) {
		return false, nil
	}
	s.Enabled, s.PausedWhy = false, why
	m.rows[id] = s
	return true, nil
}

func (m *memSchedules) SetReport(_ context.Context, homeID, id int64, report string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	s, ok := m.rows[id]
	if !ok || s.HomeID != homeID {
		return domain.ErrNotFound
	}
	s.Report = report
	m.rows[id] = s
	return nil
}

func (m *memSchedules) Prune(_ context.Context, before time.Time) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.pruned = before
	for k, r := range m.runs {
		if r.DueAt.Before(before) {
			delete(m.runs, k)
		}
	}
	return nil
}

func (m *memSchedules) Claim(_ context.Context, id int64, due time.Time, status string, at time.Time) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	k := runKey{id, due.Unix()}
	if _, ok := m.runs[k]; ok {
		return false, nil
	}
	m.claims++
	m.runs[k] = domain.ScheduleRun{ScheduleID: id, HomeID: m.rows[id].HomeID, DueAt: due, Status: status, At: at}
	return true, nil
}

func (m *memSchedules) Finish(_ context.Context, id int64, due time.Time, status, text string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.failFinish > 0 {
		m.failFinish--
		return errors.New("the database is away")
	}
	k := runKey{id, due.Unix()}
	run, ok := m.runs[k]
	if !ok {
		return domain.ErrNotFound
	}
	run.Status, run.Text = status, text
	m.runs[k] = run
	return nil
}

func (m *memSchedules) Started(context.Context, time.Time) ([]*domain.ScheduleRun, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []*domain.ScheduleRun
	for _, r := range m.runs {
		if r.Status == domain.RunStarted {
			out = append(out, &r)
		}
	}
	return out, nil
}

func (m *memSchedules) LastRuns(_ context.Context, homeID int64) (map[int64]*domain.ScheduleRun, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := map[int64]*domain.ScheduleRun{}
	for _, r := range m.runs {
		if r.HomeID != homeID {
			continue
		}
		if last, ok := out[r.ScheduleID]; !ok || r.DueAt.After(last.DueAt) {
			out[r.ScheduleID] = &r
		}
	}
	return out, nil
}

// runs returns the runs of a schedule, the earliest first.
func (m *memSchedules) runsOf(id int64) []domain.ScheduleRun {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []domain.ScheduleRun
	for _, r := range m.runs {
		if r.ScheduleID == id {
			out = append(out, r)
		}
	}
	slices.SortFunc(out, func(a, b domain.ScheduleRun) int { return a.DueAt.Compare(b.DueAt) })
	return out
}

// srig is a rig with the schedules of its hub.
type srig struct {
	*rig
	sch    *Schedules
	mem    *memSchedules
	server *domain.ServerTime
	dev    View
	key    []byte
}

// newSrig registers gate-1 and confirms the clock at r.now (12:00 UTC,
// Monday 2026-12-07).
func newSrig(t *testing.T) *srig {
	t.Helper()
	r := newRig(t)
	r.helper.HomeID = homeID
	r.viewer.HomeID = homeID
	v, key := r.added(t)
	mem := newMemSchedules()
	r.repos.DeviceSchedules = mem
	s := &srig{rig: r, mem: mem, server: &domain.ServerTime{}, dev: v, key: key}
	s.sch = NewSchedules(r.repos, r.hub, r.tr, s.server, nil)
	s.sch.now = func() time.Time { return s.now }
	s.sch.SetNotifier(r.notifier)
	s.server.Observe(r.now)
	return s
}

// at moves the clocks to hh:mm:ss of the day, Telegram's with them.
func (s *srig) at(hh, mm, ss int) {
	s.now = time.Date(2026, 12, 7, hh, mm, ss, 0, time.UTC)
	s.server.Observe(s.now)
}

func (s *srig) add(t *testing.T, u *domain.User, sc domain.DeviceSchedule) *domain.DeviceSchedule {
	t.Helper()
	sc.HomeID, sc.DeviceID = homeID, s.dev.ID
	if err := s.sch.Add(context.Background(), u, &sc); err != nil {
		t.Fatalf("Add: %v", err)
	}
	return &sc
}

func (s *srig) get(t *testing.T, id int64) *domain.DeviceSchedule {
	t.Helper()
	sc, err := s.mem.Get(context.Background(), homeID, id)
	if err != nil {
		t.Fatal(err)
	}
	return sc
}

func (s *srig) to(chat int64) []sent {
	var out []sent
	for _, m := range s.notifier.all() {
		if m.chat == chat {
			out = append(out, m)
		}
	}
	return out
}

func lightAt(minute int) domain.DeviceSchedule {
	return domain.DeviceSchedule{Action: "light", Params: map[string]any{"on": true}, Kind: domain.KindWeekly, Spec: domain.ScheduleSpec{Days: domain.EveryDay, Times: []int{minute}}}
}

func TestScheduleRunsOnce(t *testing.T) {
	s := newSrig(t)
	ctx := context.Background()
	cmds := s.answer(s.key, true, "Light on")
	sc := s.add(t, s.owner, lightAt(12*60+1))
	if e := s.journal.last(domain.EntryScheduleAdded); e == nil || e.Details["schedule"] != sc.ID || e.Details["device"] != "gate-1" {
		t.Errorf("journal added: %+v", e)
	}

	s.sch.Pass(ctx) // 12:00: not yet
	if len(s.broker.on(Topic("gate-1", KindCmd))) != 0 {
		t.Fatal("sent before its time")
	}
	s.at(12, 1, 10)
	s.sch.Pass(ctx)
	s.sch.Pass(ctx) // the same occurrence again: claimed already
	if c := <-cmds; c.Action != "light" || c.Params["on"] != true || c.By != "owner" {
		t.Errorf("command: %+v", c)
	}
	if n := len(s.broker.on(Topic("gate-1", KindCmd))); n != 1 {
		t.Fatalf("%d commands for one occurrence", n)
	}
	runs := s.mem.runsOf(sc.ID)
	if len(runs) != 1 || runs[0].Status != domain.RunOK || runs[0].Text != "Light on" ||
		!runs[0].DueAt.Equal(time.Date(2026, 12, 7, 12, 1, 0, 0, time.UTC)) {
		t.Errorf("runs: %+v", runs)
	}
	if e := s.journal.last(domain.EntryDeviceAction); e == nil || e.Details["schedule"] != sc.ID || e.Details["ok"] != true {
		t.Errorf("journal action: %+v", e)
	}
	got := s.to(s.owner.ChatID)
	if len(got) != 1 || !got[0].quiet || !strings.Contains(got[0].text, "Light on") || len(got[0].buttons) != 2 ||
		got[0].buttons[1][0].Data != "sch:rq:"+strconv.FormatInt(sc.ID, 10) {
		t.Errorf("report: %+v", got)
	}
	if len(s.to(s.helper.ChatID))+len(s.to(s.viewer.ChatID)) != 0 {
		t.Error("a success went to the others")
	}

	// Only the failures: a success is not told.
	if _, err := s.sch.SetReport(ctx, s.owner, homeID, sc.ID, domain.ReportFailures); err != nil {
		t.Fatal(err)
	}
	s.now = s.now.AddDate(0, 0, 1)
	s.server.Observe(s.now)
	s.sch.Pass(ctx)
	<-cmds
	if len(s.mem.runsOf(sc.ID)) != 2 || len(s.to(s.owner.ChatID)) != 1 {
		t.Errorf("the next day: runs %d, reports %d", len(s.mem.runsOf(sc.ID)), len(s.to(s.owner.ChatID)))
	}
}

func TestScheduleMissedAfterDowntime(t *testing.T) {
	s := newSrig(t)
	sc := s.add(t, s.helperWith(t, "light"), lightAt(12*60+1))
	s.at(12, 30, 0) // the bot was down at 12:01
	s.sch.Pass(context.Background())
	if n := len(s.broker.on(Topic("gate-1", KindCmd))); n != 0 {
		t.Fatalf("sent %d commands half an hour late", n)
	}
	runs := s.mem.runsOf(sc.ID)
	if len(runs) != 1 || runs[0].Status != domain.RunMissed || runs[0].Text != whyBotDown {
		t.Errorf("runs: %+v", runs)
	}
	if e := s.journal.last(domain.EntryScheduleMissed); e == nil || e.Details["why"] != whyBotDown {
		t.Errorf("journal: %+v", e)
	}
	// The author and the owner hear of it, out loud.
	if h, o := s.to(s.helper.ChatID), s.to(s.owner.ChatID); len(h) != 1 || len(o) != 1 || h[0].quiet || o[0].quiet {
		t.Errorf("reports: helper %+v, owner %+v", h, o)
	}
	s.sch.Pass(context.Background())
	if len(s.notifier.all()) != 2 {
		t.Error("a miss told twice")
	}
}

// helperWith lets the helper use the actions.
func (s *srig) helperWith(t *testing.T, actions ...string) *domain.User {
	t.Helper()
	if err := s.hub.SetHelpers(context.Background(), homeID, s.dev.ID, actions); err != nil {
		t.Fatal(err)
	}
	return s.helper
}

func (s *srig) status(st string) {
	s.broker.handlers().Message(Topic("gate-1", KindStatus), []byte(st))
}

func TestScheduleWaitsForTheDevice(t *testing.T) {
	s := newSrig(t)
	ctx := context.Background()
	cmds := s.answer(s.key, true, "")
	sc := s.add(t, s.owner, lightAt(12*60+1))
	s.status(StatusOffline)
	s.at(12, 1, 10)
	s.sch.Pass(ctx)
	if len(s.mem.runsOf(sc.ID)) != 0 {
		t.Fatal("claimed while the device is offline")
	}
	s.status(StatusOnline) // back within the grace
	s.at(12, 4, 0)
	s.sch.Pass(ctx)
	<-cmds
	if runs := s.mem.runsOf(sc.ID); len(runs) != 1 || runs[0].Status != domain.RunOK {
		t.Errorf("runs: %+v", runs)
	}

	// Offline past the grace: missed, because of the device.
	sc2 := s.add(t, s.owner, lightAt(12*60+10))
	s.status(StatusOffline)
	s.at(12, 10, 30)
	s.sch.Pass(ctx)
	s.at(12, 15, 30)
	s.sch.Pass(ctx)
	if runs := s.mem.runsOf(sc2.ID); len(runs) != 1 || runs[0].Status != domain.RunMissed || runs[0].Text != whyOffline {
		t.Errorf("runs: %+v", runs)
	}
}

func TestScheduleNoAnswerAndFailure(t *testing.T) {
	s := newSrig(t)
	ctx := context.Background()
	sc := s.add(t, s.helperWith(t, "light"), lightAt(12*60+1))
	s.at(12, 1, 0)
	s.sch.Pass(ctx) // nobody answers
	if runs := s.mem.runsOf(sc.ID); len(runs) != 1 || runs[0].Status != domain.RunNoAnswer {
		t.Errorf("runs: %+v", runs)
	}
	if h, o := s.to(s.helper.ChatID), s.to(s.owner.ChatID); len(h) != 1 || len(o) != 1 || h[0].quiet {
		t.Errorf("reports: helper %+v, owner %+v", h, o)
	}

	// The device refuses: the author hears its words.
	s.answer(s.key, false, "Skipped: it is raining")
	s.now = s.now.AddDate(0, 0, 1)
	s.server.Observe(s.now)
	s.sch.Pass(ctx)
	runs := s.mem.runsOf(sc.ID)
	if len(runs) != 2 || runs[1].Status != domain.RunFailed || runs[1].Text != "Skipped: it is raining" {
		t.Errorf("runs: %+v", runs)
	}
	if h := s.to(s.helper.ChatID); len(h) != 2 || !strings.Contains(h[1].text, "raining") {
		t.Errorf("reports: %+v", h)
	}
}

func TestSchedulePauses(t *testing.T) {
	s := newSrig(t)
	ctx := context.Background()
	byHelper := s.add(t, s.helperWith(t, "light"), lightAt(12*60+1))
	byOwner := s.add(t, s.owner, domain.DeviceSchedule{Action: "mode", Params: map[string]any{"mode": "auto"}, Kind: domain.KindWeekly, Spec: domain.ScheduleSpec{Days: domain.EveryDay, Times: []int{12*60 + 1}}})

	// The owner takes the leave back; the device drops the action "mode".
	if err := s.hub.SetHelpers(ctx, homeID, s.dev.ID, nil); err != nil {
		t.Fatal(err)
	}
	s.send(s.key, "gate-1", KindManifest, `{"v":1,"name":"Gate","actions":[{"id":"light","title":"Light","params":[{"id":"on","type":"bool"}]}]}`)
	s.at(12, 1, 0)
	s.sch.Pass(ctx)
	if n := len(s.broker.on(Topic("gate-1", KindCmd))); n != 0 {
		t.Fatalf("%d commands sent", n)
	}
	if got := s.get(t, byHelper.ID); got.Enabled || got.PausedWhy != domain.PausedNotAllowed {
		t.Errorf("the helper's: %+v", got)
	}
	if got := s.get(t, byOwner.ID); got.Enabled || got.PausedWhy != domain.PausedNoAction {
		t.Errorf("the owner's: %+v", got)
	}
	if n := len(slices.DeleteFunc(s.journal.types(), func(x string) bool { return x != domain.EntrySchedulePaused })); n != 2 {
		t.Errorf("%d pauses journaled", n)
	}

	// Resuming checks again: the helper still may not.
	if _, err := s.sch.SetEnabled(ctx, s.helper, homeID, byHelper.ID, true); !errors.Is(err, ErrNotAllowed) {
		t.Errorf("the helper resumes: %v", err)
	}
	// The owner resumes it and runs it from now on.
	s.at(12, 1, 30)
	got, err := s.sch.SetEnabled(ctx, s.owner, homeID, byHelper.ID, true)
	if err != nil || !got.Enabled || got.CreatedBy != s.owner.ID {
		t.Errorf("the owner resumes: %+v, %v", got, err)
	}
	if e := s.journal.last(domain.EntryScheduleResumed); e == nil {
		t.Error("resume not journaled")
	}
	// An occurrence before the change is not run.
	s.at(12, 2, 0)
	s.sch.Pass(ctx)
	if len(s.mem.runsOf(byHelper.ID)) != 0 {
		t.Error("ran the occurrence before it was resumed")
	}
}

func TestScheduleOnce(t *testing.T) {
	s := newSrig(t)
	ctx := context.Background()
	cmds := s.answer(s.key, true, "")
	sc := s.add(t, s.owner, domain.DeviceSchedule{Action: "pulse", Kind: domain.KindOnce, Spec: domain.ScheduleSpec{Date: "2026-12-07", Times: []int{12*60 + 1}}})
	s.at(12, 1, 0)
	s.sch.Pass(ctx)
	<-cmds
	if got := s.get(t, sc.ID); got.Enabled || got.PausedWhy != domain.PausedDone {
		t.Errorf("after the run: %+v", got)
	}

	// A once in the past is refused.
	past := domain.DeviceSchedule{HomeID: homeID, DeviceID: s.dev.ID, Action: "pulse", Kind: domain.KindOnce, Spec: domain.ScheduleSpec{Date: "2026-12-07", Times: []int{11 * 60}}}
	if err := s.sch.Add(ctx, s.owner, &past); !errors.Is(err, ErrPast) {
		t.Errorf("a once in the past: %v", err)
	}
	// An action the device wants confirmed has a shorter grace.
	late := s.add(t, s.owner, domain.DeviceSchedule{Action: "pulse", Kind: domain.KindWeekly, Spec: domain.ScheduleSpec{Days: domain.EveryDay, Times: []int{12*60 + 5}}})
	s.at(12, 8, 0)
	s.sch.Pass(ctx)
	if runs := s.mem.runsOf(late.ID); len(runs) != 1 || runs[0].Status != domain.RunMissed {
		t.Errorf("a confirmed action 3 min late: %+v", runs)
	}
}

func TestScheduleChecks(t *testing.T) {
	s := newSrig(t)
	ctx := context.Background()
	add := func(u *domain.User, sc domain.DeviceSchedule) error {
		sc.HomeID, sc.DeviceID = homeID, s.dev.ID
		return s.sch.Add(ctx, u, &sc)
	}
	if err := add(s.viewer, lightAt(600)); !errors.Is(err, ErrNotAllowed) {
		t.Errorf("a viewer: %v", err)
	}
	if err := add(s.helper, lightAt(600)); !errors.Is(err, ErrNotAllowed) {
		t.Errorf("a helper without leave: %v", err)
	}
	bad := lightAt(600)
	bad.Params = map[string]any{"on": "yes"}
	if err := add(s.owner, bad); !errors.Is(err, ErrParam) {
		t.Errorf("bad params: %v", err)
	}
	if err := add(s.owner, domain.DeviceSchedule{Action: "explode", Kind: domain.KindWeekly, Spec: domain.ScheduleSpec{Days: 1, Times: []int{1}}}); !errors.Is(err, ErrNoAction) {
		t.Errorf("no action: %v", err)
	}
	if err := add(s.owner, domain.DeviceSchedule{Action: "pulse", Kind: domain.KindWeekly, Spec: domain.ScheduleSpec{Days: 1, Times: []int{24 * 60}}}); !errors.Is(err, domain.ErrValidation) {
		t.Errorf("minute 1440: %v", err)
	}
	for i := range domain.MaxSchedules {
		if err := add(s.owner, lightAt(i)); err != nil {
			t.Fatal(err)
		}
	}
	if err := add(s.owner, lightAt(100)); !errors.Is(err, ErrTooMany) {
		t.Errorf("one too many: %v", err)
	}

	// Change and remove: whoever may use the action.
	list, _ := s.sch.List(ctx, homeID)
	sc := list[0]
	sc.Spec.Times = []int{700}
	if err := s.sch.Change(ctx, s.helper, sc); !errors.Is(err, ErrNotAllowed) {
		t.Errorf("a helper changes: %v", err)
	}
	if err := s.sch.Change(ctx, s.owner, sc); err != nil || s.get(t, sc.ID).Spec.Times[0] != 700 {
		t.Errorf("the owner changes: %v", err)
	}
	if err := s.sch.Remove(ctx, s.viewer, homeID, sc.ID); !errors.Is(err, ErrNotAllowed) {
		t.Errorf("a viewer removes: %v", err)
	}
	if err := s.sch.Remove(ctx, s.owner, homeID, sc.ID); err != nil {
		t.Fatal(err)
	}
	if e := s.journal.last(domain.EntryScheduleRemoved); e == nil || e.Details["schedule"] != sc.ID {
		t.Errorf("journal: %+v", e)
	}
}

func TestScheduleWaitsForTheClock(t *testing.T) {
	s := newSrig(t)
	ctx := context.Background()
	cmds := s.answer(s.key, true, "")
	sc := s.add(t, s.owner, lightAt(12*60+1))
	s.server = &domain.ServerTime{} // started without the internet
	s.sch.server = s.server
	s.now = time.Date(2026, 12, 7, 12, 1, 0, 0, time.UTC)
	s.sch.Pass(ctx)
	if len(s.mem.runsOf(sc.ID)) != 0 {
		t.Fatal("ran on a clock nobody confirmed")
	}
	// Telegram tells another time: still not.
	s.server.Observe(s.now.Add(time.Hour))
	s.sch.Pass(ctx)
	if len(s.mem.runsOf(sc.ID)) != 0 {
		t.Fatal("ran on a clock an hour off")
	}
	s.server.Observe(s.now)
	s.sch.Pass(ctx)
	<-cmds
	if len(s.mem.runsOf(sc.ID)) != 1 {
		t.Error("did not run once the clock was confirmed")
	}
}

func TestScheduleUnknownAfterRestart(t *testing.T) {
	s := newSrig(t)
	ctx := context.Background()
	sc := s.add(t, s.owner, lightAt(12*60+1))
	due := time.Date(2026, 12, 7, 12, 1, 0, 0, time.UTC)
	if ok, _ := s.mem.Claim(ctx, sc.ID, due, domain.RunStarted, due); !ok {
		t.Fatal("claim")
	}
	s.sch.unknown(ctx)
	if runs := s.mem.runsOf(sc.ID); len(runs) != 1 || runs[0].Status != domain.RunUnknown {
		t.Errorf("runs: %+v", runs)
	}
	if got := s.to(s.owner.ChatID); len(got) != 1 || got[0].quiet {
		t.Errorf("reports: %+v", got)
	}
	s.at(12, 2, 0)
	s.sch.Pass(ctx)
	if n := len(s.broker.on(Topic("gate-1", KindCmd))); n != 0 {
		t.Errorf("sent again after a restart: %d", n)
	}
}

// TestScheduleInAZone: in a home east of UTC the occurrence waiting for its
// device is the same one pass after pass, so a miss tells why.
func TestScheduleInAZone(t *testing.T) {
	s := newSrig(t)
	s.owner.Timezone = "Europe/Kyiv" // UTC+2 in December
	ctx := context.Background()
	sc := s.add(t, s.owner, lightAt(14*60+1)) // 12:01 UTC
	s.status(StatusOffline)
	s.at(12, 1, 30)
	s.sch.Pass(ctx)
	s.at(12, 3, 0)
	s.sch.Pass(ctx)
	s.at(12, 7, 0)
	s.sch.Pass(ctx)
	runs := s.mem.runsOf(sc.ID)
	if len(runs) != 1 || runs[0].Status != domain.RunMissed || runs[0].Text != whyOffline ||
		!runs[0].DueAt.Equal(time.Date(2026, 12, 7, 12, 1, 0, 0, time.UTC)) {
		t.Errorf("runs: %+v", runs)
	}
	if len(s.sch.waiting) != 0 {
		t.Errorf("waiting left: %v", s.sch.waiting)
	}
	// The report names the params and the home's time.
	if got := s.to(s.owner.ChatID); len(got) != 1 || !strings.Contains(got[0].text, "14:01") ||
		!strings.Contains(got[0].text, "Light: Yes") || !strings.Contains(got[0].text, "offline") {
		t.Errorf("report: %+v", got)
	}
}

// TestScheduleDatabaseErrors: a failing read of a person neither moves the
// time zone nor pauses the schedule; a failing write of an outcome is
// retried.
func TestScheduleDatabaseErrors(t *testing.T) {
	s := newSrig(t)
	ctx := context.Background()
	users := s.repos.Users.(*memUsers)
	cmds := s.answer(s.key, true, "")
	sc := s.add(t, s.owner, lightAt(12*60+1))
	users.fail = errors.New("the database is away")
	s.at(12, 1, 0)
	s.sch.Pass(ctx)
	if got := s.get(t, sc.ID); !got.Enabled || len(s.mem.runsOf(sc.ID)) != 0 {
		t.Fatalf("after a failed read: %+v, runs %+v", got, s.mem.runsOf(sc.ID))
	}
	users.fail = nil
	s.mem.failFinish = 2
	s.at(12, 2, 0)
	s.sch.Pass(ctx)
	<-cmds
	if runs := s.mem.runsOf(sc.ID); len(runs) != 1 || runs[0].Status != domain.RunStarted {
		t.Fatalf("runs: %+v", runs)
	}
	s.sch.Pass(ctx) // the outcome is stored now
	if runs := s.mem.runsOf(sc.ID); runs[0].Status != domain.RunOK {
		t.Errorf("runs: %+v", runs)
	}
	if n := len(s.broker.on(Topic("gate-1", KindCmd))); n != 1 {
		t.Errorf("%d commands", n)
	}
}

// TestScheduleChangedMeanwhile: the runner does not write back a schedule
// somebody changed while it ran.
func TestScheduleChangedMeanwhile(t *testing.T) {
	s := newSrig(t)
	ctx := context.Background()
	sc := s.add(t, s.owner, domain.DeviceSchedule{Action: "light", Params: map[string]any{"on": true}, Kind: domain.KindOnce, Spec: domain.ScheduleSpec{Date: "2026-12-07", Times: []int{12*60 + 1}}})
	s.answer(s.key, true, "")
	s.broker.mu.Lock()
	hook := s.broker.onPublish
	s.broker.onPublish = func(p published) {
		// While the command is out, the owner moves it to 13:00.
		if p.topic == Topic("gate-1", KindCmd) {
			moved := *s.get(t, sc.ID)
			moved.Spec.Times = []int{13 * 60}
			if err := s.sch.Change(ctx, s.owner, &moved); err != nil {
				t.Error(err)
			}
		}
		hook(p)
	}
	s.broker.mu.Unlock()
	s.at(12, 1, 0)
	s.sch.Pass(ctx)
	if got := s.get(t, sc.ID); !got.Enabled || got.Spec.Times[0] != 13*60 {
		t.Errorf("the change was lost: %+v", got)
	}
}

// TestScheduleOnceAfterUnknown: a once schedule whose run was cut by a
// restart ends.
func TestScheduleOnceAfterUnknown(t *testing.T) {
	s := newSrig(t)
	ctx := context.Background()
	sc := s.add(t, s.owner, domain.DeviceSchedule{Action: "pulse", Kind: domain.KindOnce, Spec: domain.ScheduleSpec{Date: "2026-12-07", Times: []int{12*60 + 1}}})
	due := time.Date(2026, 12, 7, 12, 1, 0, 0, time.UTC)
	_, _ = s.mem.Claim(ctx, sc.ID, due, domain.RunStarted, due)
	s.at(12, 2, 0)
	s.sch.Pass(ctx)
	if got := s.get(t, sc.ID); got.Enabled || got.PausedWhy != domain.PausedDone {
		t.Errorf("after unknown: %+v", got)
	}
	if n := len(s.broker.on(Topic("gate-1", KindCmd))); n != 0 {
		t.Errorf("%d commands", n)
	}
}

// TestScheduleSavedOnAWrongClock: a schedule saved while the wall clock ran
// a year ahead takes Telegram's time; one dated ahead anyway still runs.
func TestScheduleSavedOnAWrongClock(t *testing.T) {
	s := newSrig(t)
	ctx := context.Background()
	cmds := s.answer(s.key, true, "")
	s.now = s.now.AddDate(1, 0, 0) // Telegram still says 12:00 today
	sc := s.add(t, s.owner, lightAt(12*60+1))
	if sc.UpdatedAt.Year() != 2026 {
		t.Errorf("stamped %v", sc.UpdatedAt)
	}
	ahead := s.get(t, sc.ID)
	ahead.UpdatedAt = time.Date(2028, 1, 1, 0, 0, 0, 0, time.UTC)
	_ = s.mem.Update(ctx, ahead)
	s.at(12, 1, 0)
	s.sch.Pass(ctx)
	<-cmds
	if runs := s.mem.runsOf(sc.ID); len(runs) != 1 || runs[0].Status != domain.RunOK {
		t.Errorf("runs: %+v", runs)
	}
}

// TestScheduleMissedOnTheClock: an occurrence missed while the clock was
// not confirmed says so; the old runs are pruned.
func TestScheduleMissedOnTheClock(t *testing.T) {
	s := newSrig(t)
	ctx := context.Background()
	sc := s.add(t, s.owner, lightAt(12*60+5))
	s.at(12, 0, 0)
	s.sch.Pass(ctx) // confirmed at 12:00
	mono := time.Duration(0)
	s.sch.mono = func() time.Duration { return mono }
	s.server = &domain.ServerTime{} // Telegram unreachable...
	s.sch.server = s.server
	s.now = time.Date(2026, 12, 7, 13, 0, 0, 0, time.UTC) // ...and the clock jumps
	mono = time.Minute
	s.sch.Pass(ctx)
	s.at(12, 20, 0) // back, confirmed
	mono = 20 * time.Minute
	s.sch.Pass(ctx)
	if runs := s.mem.runsOf(sc.ID); len(runs) != 1 || runs[0].Status != domain.RunMissed || runs[0].Text != whyClock {
		t.Errorf("runs: %+v", runs)
	}
	if s.mem.pruned.IsZero() {
		t.Error("old runs not pruned")
	}
}

// TestScheduleConditions: an occurrence whose condition does not hold is
// skipped, journaled and told quietly to its author only; one whose
// conditions hold runs.
func TestScheduleConditions(t *testing.T) {
	s := newSrig(t)
	ctx := context.Background()
	cmds := s.answer(s.key, true, "")
	s.send(s.key, "gate-1", KindState, `{"v":1,"door":"closed"}`)
	helper := s.helperWith(t, "light")
	withIf := func(minute int, conds ...domain.ScheduleCondition) domain.DeviceSchedule {
		sc := lightAt(minute)
		sc.Conditions = conds
		return sc
	}
	noGrid := s.add(t, helper, withIf(12*60+1, domain.ScheduleCondition{Kind: domain.CondGrid, Value: "off"}))
	closed := s.add(t, helper, withIf(12*60+1, domain.ScheduleCondition{Kind: domain.CondGrid, Value: "on"},
		domain.ScheduleCondition{Kind: domain.CondState, State: "door", Value: "closed"}))
	battery := s.add(t, helper, withIf(12*60+1, domain.ScheduleCondition{Kind: domain.CondBatteryMin, Number: 50}))
	s.at(12, 1, 10)
	s.sch.Pass(ctx)
	<-cmds
	if n := len(s.broker.on(Topic("gate-1", KindCmd))); n != 1 {
		t.Fatalf("%d commands, want the one whose conditions hold", n)
	}
	if runs := s.mem.runsOf(closed.ID); len(runs) != 1 || runs[0].Status != domain.RunOK {
		t.Errorf("conditions held: %+v", runs)
	}
	for _, c := range []struct {
		sc  *domain.DeviceSchedule
		now string
	}{{noGrid, "on"}, {battery, ""}} {
		runs := s.mem.runsOf(c.sc.ID)
		var why domain.SkippedText
		if len(runs) != 1 || runs[0].Status != domain.RunSkipped || json.Unmarshal([]byte(runs[0].Text), &why) != nil ||
			why.Now != c.now || why.Cond.Kind != c.sc.Conditions[0].Kind {
			t.Errorf("skipped %d: %+v", c.sc.ID, runs)
		}
	}
	if e := s.journal.last(domain.EntryScheduleSkipped); e == nil || e.Details["schedule"] == nil {
		t.Errorf("journal: %+v", e)
	}
	got := s.to(helper.ChatID)
	skipped := 0
	for _, m := range got {
		if !m.quiet {
			t.Errorf("a loud report: %q", m.text)
		}
		if strings.Contains(m.text, "⏭") {
			skipped++
		}
	}
	if skipped != 2 || !strings.Contains(got[0].text+got[1].text+got[2].text, "(зараз: невідомо)") {
		t.Errorf("reports: %+v", got)
	}
	if n := len(s.to(s.owner.ChatID)); n != 0 {
		t.Errorf("%d reports to the owner of good runs", n)
	}

	// A condition on a state the device has not, or a value it never has.
	for _, c := range []domain.ScheduleCondition{{Kind: domain.CondState, State: "temp", Value: "1"},
		{Kind: domain.CondState, State: "door", Value: "ajar"}, {Kind: domain.CondState, State: "nope", Value: "true"}} {
		sc := withIf(600, c)
		sc.HomeID, sc.DeviceID = homeID, s.dev.ID
		if err := s.sch.Add(ctx, s.owner, &sc); !errors.Is(err, domain.ErrValidation) {
			t.Errorf("%+v: %v", c, err)
		}
	}
}

// TestScheduleSunAndInterval: a sun schedule needs the place of the home;
// an interval runs every step of its window once.
func TestScheduleSunAndInterval(t *testing.T) {
	s := newSrig(t)
	ctx := context.Background()
	sun := domain.DeviceSchedule{HomeID: homeID, DeviceID: s.dev.ID, Action: "light", Params: map[string]any{"on": true},
		Kind: domain.KindSun, Spec: domain.ScheduleSpec{Days: domain.EveryDay, Sun: domain.Sunrise, Offset: -15}}
	if err := s.sch.Add(ctx, s.owner, &sun); !errors.Is(err, ErrNoPlace) {
		t.Errorf("no place: %v", err)
	}
	asked := 0
	s.sch.SetPlace(func(context.Context, int64) (float64, float64, error) {
		asked++
		return 50.45, 30.52, nil // Kyiv
	})
	sc := s.add(t, s.owner, sun)
	next, ok := s.sch.NextRun(ctx, sc)
	// The sunrise in Kyiv on 2026-12-08 is about 05:50 UTC.
	if lo, hi := time.Date(2026, 12, 8, 5, 25, 0, 0, time.UTC), time.Date(2026, 12, 8, 5, 45, 0, 0, time.UTC); !ok ||
		next.Before(lo) || next.After(hi) {
		t.Errorf("next sunrise less 15 min: %v %v", next, ok)
	}
	if rise, set, ok := s.sch.SunToday(ctx, homeID); !ok || !rise.Before(set) {
		t.Errorf("today: %v %v %v", rise, set, ok)
	}
	s.sch.NextRun(ctx, sc)
	if asked != 1 {
		t.Errorf("the place asked %d times", asked)
	}

	cmds := s.answer(s.key, true, "")
	every := s.add(t, s.owner, domain.DeviceSchedule{Action: "light", Params: map[string]any{"on": false},
		Kind: domain.KindInterval, Spec: domain.ScheduleSpec{Days: domain.EveryDay, Every: 15, From: 12 * 60, To: 13 * 60}})
	for _, at := range [][2]int{{15, 10}, {16, 0}, {30, 5}, {31, 0}} {
		s.at(12, at[0], at[1])
		s.sch.Pass(ctx)
	}
	<-cmds
	<-cmds
	runs := s.mem.runsOf(every.ID)
	if len(runs) != 2 || !runs[0].DueAt.Equal(time.Date(2026, 12, 7, 12, 15, 0, 0, time.UTC)) ||
		!runs[1].DueAt.Equal(time.Date(2026, 12, 7, 12, 30, 0, 0, time.UTC)) {
		t.Errorf("interval runs: %+v", runs)
	}
}

// TestWiFiScheduleWithoutTheBroker: a schedule of a Wi-Fi device runs
// while the MQTT broker is away; one of an own device waits for it.
func TestWiFiScheduleWithoutTheBroker(t *testing.T) {
	s := newSrig(t)
	ctx := context.Background()
	drv := &fakeDriver{secret: "pw"}
	s.hub.SetDrivers(drv)
	plug := s.addPlug(t, drv)
	s.broker.handlers().Lost(errors.New("gone"))

	wifi := domain.DeviceSchedule{HomeID: homeID, DeviceID: plug.ID, Action: "turn_on", Kind: domain.KindWeekly,
		Spec: domain.ScheduleSpec{Days: domain.EveryDay, Times: []int{12*60 + 1}}}
	if err := s.sch.Add(ctx, s.owner, &wifi); err != nil {
		t.Fatal(err)
	}
	own := s.add(t, s.owner, lightAt(12*60+1))
	s.at(12, 1, 10)
	s.sch.Pass(ctx)
	if runs := s.mem.runsOf(wifi.ID); len(runs) != 1 || runs[0].Status != domain.RunOK {
		t.Errorf("Wi-Fi runs: %+v", runs)
	}
	drv.mu.Lock()
	acts := slices.Clone(drv.acts)
	drv.mu.Unlock()
	if !slices.Equal(acts, []string{"turn_on"}) {
		t.Errorf("actions %v", acts)
	}
	if runs := s.mem.runsOf(own.ID); len(runs) != 0 {
		t.Errorf("an own device's schedule ran without the broker: %+v", runs)
	}
}
