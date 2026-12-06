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
		Days: domain.EveryDay, Minute: 7*60 + 30, Enabled: true, Report: domain.ReportAll, CreatedBy: home.ID, UpdatedAt: now}
	mustNoErr(t, "create", repo.Create(ctx, s))
	once := &domain.DeviceSchedule{HomeID: home.ID, DeviceID: dev.ID, Action: "pulse", OnDate: time.Date(2026, 12, 24, 0, 0, 0, 0, time.UTC),
		Minute: 60, Enabled: true, Report: domain.ReportFailures, UpdatedAt: now}
	mustNoErr(t, "create once", repo.Create(ctx, once))
	mustErrIs(t, "no days, no date", repo.Create(ctx, &domain.DeviceSchedule{HomeID: home.ID, DeviceID: dev.ID, Action: "x",
		Minute: 1, Report: domain.ReportAll, UpdatedAt: now}), domain.ErrValidation)

	got, err := repo.Get(ctx, home.ID, s.ID)
	mustNoErr(t, "get", err)
	if got.Action != "light" || got.Params["on"] != true || got.Days != domain.EveryDay || got.Minute != 450 ||
		!got.Enabled || got.CreatedBy != home.ID || !got.UpdatedAt.Equal(now) || !got.OnDate.IsZero() {
		t.Errorf("got %+v", got)
	}
	g, err := repo.Get(ctx, home.ID, once.ID)
	mustNoErr(t, "get once", err)
	if !g.OnDate.Equal(once.OnDate) || g.Report != domain.ReportFailures || g.CreatedBy != 0 {
		t.Errorf("got once %+v", g)
	}
	_, err = repo.Get(ctx, other.ID, s.ID)
	mustErrIs(t, "another home's", err, domain.ErrNotFound)

	got.Enabled, got.PausedWhy, got.Minute = false, domain.PausedByUser, 480
	mustNoErr(t, "update", repo.Update(ctx, got))
	enabled, err := repo.ListEnabled(ctx)
	mustNoErr(t, "enabled", err)
	if len(enabled) != 1 || enabled[0].ID != once.ID {
		t.Errorf("enabled %+v", enabled)
	}
	list, err := repo.List(ctx, home.ID)
	mustNoErr(t, "list", err)
	if len(list) != 2 || list[1].PausedWhy != domain.PausedByUser || list[1].Minute != 480 {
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
	started, err := repo.Started(ctx)
	mustNoErr(t, "started", err)
	if len(started) != 1 || started[0].ScheduleID != s.ID || started[0].HomeID != home.ID || !started[0].DueAt.Equal(due) {
		t.Errorf("started %+v", started)
	}
	mustNoErr(t, "finish", repo.Finish(ctx, s.ID, due, domain.RunOK, "Light on"))
	started, _ = repo.Started(ctx)
	if len(started) != 0 {
		t.Errorf("still started %+v", started)
	}
	_, _ = repo.Claim(ctx, s.ID, due.Add(-24*time.Hour), domain.RunMissed, now)
	last, err := repo.LastRuns(ctx, home.ID)
	mustNoErr(t, "last runs", err)
	if r := last[s.ID]; r == nil || r.Status != domain.RunOK || r.Text != "Light on" || !r.DueAt.Equal(due) || len(last) != 1 {
		t.Errorf("last runs %+v", last)
	}
	// The old runs go when a new one is claimed.
	_, _ = repo.Claim(ctx, s.ID, due.Add(-100*24*time.Hour), domain.RunMissed, now)
	_, _ = repo.Claim(ctx, s.ID, due.Add(time.Hour), domain.RunStarted, now)
	var n int
	mustNoErr(t, "count", db.pool.QueryRow(ctx, `SELECT count(*) FROM device_schedule_runs`).Scan(&n))
	if n != 3 {
		t.Errorf("%d runs kept, want 3", n)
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
