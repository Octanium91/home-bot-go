package postgres

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/Octanium91/home-bot-go/internal/domain"
	"github.com/Octanium91/home-bot-go/internal/secret"
)

// TestDeviceSchedules: a schedule is stored and changed, a run is claimed
// once and finished, the runs that did not finish are found, and both go
// with their device.
func TestDeviceSchedules(t *testing.T) {
	db := newTestDB(t)
	ctx := db.ctx
	box, err := secret.Open(filepath.Join(t.TempDir(), secret.KeyFile))
	if err != nil {
		t.Fatal(err)
	}
	repos := NewRepositories(db.pool, WithSecrets(box))
	repo := repos.DeviceSchedules
	home := db.newUser(t, 1)
	other := db.newUser(t, 2)
	dev := &domain.Device{HomeID: home.ID, DeviceID: "gate-1", Key: "a2V5", CreatedBy: home.ID}
	mustNoErr(t, "device", repos.Devices.Create(ctx, dev))

	now := micro(time.Now().UTC())
	s := &domain.DeviceSchedule{HomeID: home.ID, DeviceID: dev.ID, Action: "light", Params: map[string]any{"on": true},
		Kind: domain.KindWeekly, Spec: domain.ScheduleSpec{Days: domain.EveryDay, Times: []int{7*60 + 30, 19 * 60}},
		Conditions: []domain.ScheduleCondition{{Kind: domain.CondGrid, Value: "off"}, {Kind: domain.CondState, State: "open", Value: "false"}},
		Enabled:    true, Report: domain.ReportAll, CreatedBy: home.ID, UpdatedAt: now}
	mustNoErr(t, "create", repo.Create(ctx, s))
	once := &domain.DeviceSchedule{HomeID: home.ID, DeviceID: dev.ID, Action: "pulse", Kind: domain.KindOnce,
		Spec: domain.ScheduleSpec{Date: "2026-12-24", Times: []int{60}}, Enabled: true, Report: domain.ReportFailures, UpdatedAt: now}
	mustNoErr(t, "create once", repo.Create(ctx, once))
	mustErrIs(t, "a kind not known", repo.Create(ctx, &domain.DeviceSchedule{HomeID: home.ID, DeviceID: dev.ID, Action: "x",
		Kind: "yearly", Spec: domain.ScheduleSpec{Days: 1, Times: []int{1}}, Report: domain.ReportAll, UpdatedAt: now}), domain.ErrValidation)

	got, err := repo.Get(ctx, home.ID, s.ID)
	mustNoErr(t, "get", err)
	if got.Action != "light" || got.Params["on"] != true || got.Kind != domain.KindWeekly || got.Spec.Days != domain.EveryDay ||
		len(got.Spec.Times) != 2 || got.Spec.Times[1] != 19*60 || len(got.Conditions) != 2 || got.Conditions[1].State != "open" ||
		got.Conditions[1].Value != "false" || !got.Enabled || got.CreatedBy != home.ID || !got.UpdatedAt.Equal(now) || got.Spec.Date != "" {
		t.Errorf("got %+v", got)
	}
	g, err := repo.Get(ctx, home.ID, once.ID)
	mustNoErr(t, "get once", err)
	if g.Kind != domain.KindOnce || g.Spec.Date != "2026-12-24" || g.Spec.Times[0] != 60 || g.Conditions == nil || g.Report != domain.ReportFailures || g.CreatedBy != 0 || !g.UpdatedAt.Equal(now) {
		t.Errorf("got once %+v", g)
	}
	_, err = repo.Get(ctx, other.ID, s.ID)
	mustErrIs(t, "another home's", err, domain.ErrNotFound)

	// Stop only what was not changed since it was read.
	stopped, err := repo.Stop(ctx, once.ID, domain.PausedDone, now.Add(-time.Second))
	mustNoErr(t, "stop a changed one", err)
	if stopped {
		t.Error("stopped a schedule changed meanwhile")
	}
	mustNoErr(t, "report", repo.SetReport(ctx, home.ID, once.ID, domain.ReportAll))
	mustErrIs(t, "report of another home's", repo.SetReport(ctx, other.ID, once.ID, domain.ReportAll), domain.ErrNotFound)
	got.Enabled, got.PausedWhy = false, domain.PausedByUser
	got.Kind, got.Spec, got.Conditions = domain.KindSun, domain.ScheduleSpec{Days: 3, Sun: domain.Sunset, Offset: -15}, nil
	mustNoErr(t, "update", repo.Update(ctx, got))
	enabled, err := repo.ListEnabled(ctx)
	mustNoErr(t, "enabled", err)
	if len(enabled) != 1 || enabled[0].ID != once.ID {
		t.Errorf("enabled %+v", enabled)
	}
	list, err := repo.List(ctx, home.ID)
	mustNoErr(t, "list", err)
	if len(list) != 2 || list[0].ID != s.ID || list[0].PausedWhy != domain.PausedByUser || list[0].Kind != domain.KindSun ||
		list[0].Spec.Offset != -15 || list[0].Spec.Sun != domain.Sunset || len(list[0].Conditions) != 0 {
		t.Errorf("list %+v", list)
	}

	// A run: claimed once, finished, and found while it is started.
	due := now.Truncate(time.Minute)
	ok, err := repo.Claim(ctx, s.ID, due, domain.RunStarted, now)
	mustNoErr(t, "claim", err)
	again, err := repo.Claim(ctx, s.ID, due, domain.RunMissed, now)
	mustNoErr(t, "claim again", err)
	if !ok || again {
		t.Errorf("claimed %v, again %v", ok, again)
	}
	started, err := repo.Started(ctx, now.Add(time.Hour))
	mustNoErr(t, "started", err)
	if len(started) != 1 || started[0].ScheduleID != s.ID || started[0].HomeID != home.ID || !started[0].DueAt.Equal(due) {
		t.Errorf("started %+v", started)
	}
	mustNoErr(t, "finish", repo.Finish(ctx, s.ID, due, domain.RunOK, "Light on"))
	started, _ = repo.Started(ctx, now.Add(time.Hour))
	if len(started) != 0 {
		t.Errorf("still started %+v", started)
	}
	skipped, err := repo.Claim(ctx, s.ID, due.Add(-24*time.Hour), domain.RunSkipped, now)
	mustNoErr(t, "claim skipped", err)
	if !skipped {
		t.Error("a skipped run not claimed")
	}
	last, err := repo.LastRuns(ctx, home.ID)
	mustNoErr(t, "last runs", err)
	if r := last[s.ID]; r == nil || r.Status != domain.RunOK || r.Text != "Light on" || !r.DueAt.Equal(due) || len(last) != 1 {
		t.Errorf("last runs %+v", last)
	}
	// A run started only now is not taken for a stale one.
	if old, _ := repo.Started(ctx, now.Add(-time.Minute)); len(old) != 0 {
		t.Errorf("stale runs %+v", old)
	}
	// Old runs are pruned.
	_, _ = repo.Claim(ctx, s.ID, due.Add(-100*24*time.Hour), domain.RunMissed, now)
	_, _ = repo.Claim(ctx, s.ID, due.Add(time.Hour), domain.RunStarted, now)
	mustNoErr(t, "prune", repo.Prune(ctx, due.Add(-90*24*time.Hour)))
	var n int
	mustNoErr(t, "count", db.pool.QueryRow(ctx, `SELECT count(*) FROM device_schedule_runs`).Scan(&n))
	if n != 3 {
		t.Errorf("%d runs kept, want 3", n)
	}

	stopped, err = repo.Stop(ctx, once.ID, domain.PausedDone, g.UpdatedAt)
	mustNoErr(t, "stop", err)
	if g, _ = repo.Get(ctx, home.ID, once.ID); !stopped || g.Enabled || g.PausedWhy != domain.PausedDone {
		t.Errorf("stopped %v: %+v", stopped, g)
	}
	mustNoErr(t, "delete", repo.Delete(ctx, home.ID, once.ID))
	mustErrIs(t, "delete again", repo.Delete(ctx, home.ID, once.ID), domain.ErrNotFound)
	mustNoErr(t, "remove the device", repos.Devices.Delete(ctx, home.ID, dev.ID))
	list, _ = repo.List(ctx, home.ID)
	mustNoErr(t, "count runs", db.pool.QueryRow(ctx, `SELECT count(*) FROM device_schedule_runs`).Scan(&n))
	if len(list) != 0 || n != 0 {
		t.Errorf("after the device: %d schedules, %d runs", len(list), n)
	}
}
