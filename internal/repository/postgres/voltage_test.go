package postgres

import (
	"errors"
	"testing"
	"time"

	"github.com/Octanium91/home-bot-go/internal/domain"
)

func TestVoltageBuckets(t *testing.T) {
	db := newTestDB(t)
	ctx, states := db.ctx, db.repos.InverterStates
	u := db.newUser(t, 1)
	inv := db.newInverter(t, u.ID, "10.0.0.9")
	kyiv, err := time.LoadLocation("Europe/Kyiv")
	mustNoErr(t, "zone", err)
	at := func(day, hour, minute int) time.Time { return time.Date(2026, 11, day, hour, minute, 0, 0, kyiv) }
	row := func(when time.Time, grid bool, v, lo, hi float64) {
		t.Helper()
		mustNoErr(t, "save telemetry", states.SaveTelemetry(ctx, inv.ID, &domain.Telemetry{
			TakenAt: when, GridPresent: grid, GridVoltage: v, GridVoltageMin: lo, GridVoltageMax: hi, BatterySOC: 80}))
	}
	row(at(1, 18, 0), true, 210, 201, 214)  // a sag within the minute
	row(at(1, 18, 1), true, 220, 0, 0)      // an old row: its last sample only
	row(at(1, 18, 7), false, 0, 0, 0)       // no grid
	row(at(1, 23, 50), true, 256, 250, 258) // above the norm
	row(at(2, 0, 10), true, 230, 229, 231)
	row(at(2, 18, 30), true, 200, 190, 205)
	q := domain.VoltageQuery{From: at(1, 0, 0), To: at(3, 0, 0), Zone: "Europe/Kyiv", Low: 207, High: 253}

	q.By, q.Step = "time", 5*time.Minute
	got, err := states.VoltageBuckets(ctx, inv.ID, q)
	mustNoErr(t, "by time", err)
	if len(got) != 5 {
		t.Fatalf("buckets = %d, want 5", len(got))
	}
	first := got[0]
	if !first.Start.Equal(at(1, 18, 0)) || first.Rows != 2 || first.GridRows != 2 || first.WithExtremes != 1 ||
		*first.Min != 201 || *first.Max != 220 || *first.Avg != 215 || first.Below != 1 || first.Above != 0 ||
		!first.MinAt.Equal(at(1, 18, 0)) || !first.MaxAt.Equal(at(1, 18, 1)) {
		t.Errorf("18:00 bucket = %+v", first)
	}
	if g := got[1]; !g.Start.Equal(at(1, 18, 5)) || g.Rows != 1 || g.GridRows != 0 || g.Min != nil || g.Avg != nil {
		t.Errorf("no-grid bucket = %+v", g)
	}

	// Days, through midnight 22:00-02:00.
	q.By, q.ClockFrom, q.ClockTo = "day", "22:00", "02:00"
	got, err = states.VoltageBuckets(ctx, inv.ID, q)
	mustNoErr(t, "by day", err)
	if len(got) != 2 || got[0].Start.Day() != 1 || got[0].Above != 1 || *got[0].Max != 258 ||
		got[1].Start.Day() != 2 || *got[1].Min != 229 {
		t.Errorf("days 22-02 = %+v / %+v", got[0], got[len(got)-1])
	}

	// Hours of the day across both days.
	q.By, q.ClockFrom, q.ClockTo = "hour", "", ""
	got, err = states.VoltageBuckets(ctx, inv.ID, q)
	mustNoErr(t, "by hour", err)
	if len(got) != 3 || got[1].Hour != 18 || got[1].Days != 2 || got[1].Rows != 4 || got[1].Below != 2 || *got[1].Min != 190 {
		t.Errorf("hours = %+v", got)
	}
	if _, err := states.VoltageBuckets(ctx, inv.ID, domain.VoltageQuery{By: "week"}); err == nil {
		t.Error("an unknown grouping accepted")
	}
}

func TestGridTraces(t *testing.T) {
	db := newTestDB(t)
	ctx, traces := db.ctx, db.repos.GridTraces
	u := db.newUser(t, 1)
	inv := db.newInverter(t, u.ID, "10.0.0.11")
	if inv.GridTrace {
		t.Fatal("records on by default")
	}
	inv.GridTrace = true
	mustNoErr(t, "turn the records on", db.repos.Inverters.Update(ctx, inv))
	got, err := db.repos.Inverters.Get(ctx, inv.ID)
	mustNoErr(t, "inverter", err)
	if !got.GridTrace {
		t.Fatal("records not kept on")
	}

	now := time.Now().UTC().Truncate(time.Millisecond)
	ev := &domain.InverterEvent{InverterID: inv.ID, Type: domain.EventGridLost, OccurredAt: now}
	mustNoErr(t, "event", db.repos.InverterEvents.Create(ctx, ev))
	tr := &domain.GridTrace{InverterID: inv.ID, EventID: &ev.ID, Kind: domain.EventGridLost, At: now,
		Samples: []domain.TraceSample{{At: now.Add(-2 * time.Second), V: 196.4, Relay: 1, LoadW: 500, SOC: 90, Full: true, Hz: 49.9}}}
	mustNoErr(t, "create", traces.Create(ctx, tr))
	if tr.ID == 0 {
		t.Fatal("no id")
	}
	tr.Samples = append(tr.Samples, domain.TraceSample{At: now, V: 0, Relay: 0, SOC: 90})
	mustNoErr(t, "finish", traces.Finish(ctx, tr))
	old := &domain.GridTrace{InverterID: inv.ID, Kind: domain.EventGridRestored, At: now.AddDate(0, -7, 0)}
	mustNoErr(t, "create an old one", traces.Create(ctx, old))

	list, err := traces.List(ctx, inv.ID, 5)
	mustNoErr(t, "list", err)
	if len(list) != 2 || list[0].ID != tr.ID || !list[0].Done || len(list[0].Samples) != 0 || list[1].Done || *list[0].EventID != ev.ID {
		t.Fatalf("list = %+v", list)
	}
	one, err := traces.Get(ctx, inv.ID, tr.ID)
	mustNoErr(t, "get", err)
	if len(one.Samples) != 2 || one.Samples[0].V != 196.4 || !one.Samples[0].At.Equal(now.Add(-2*time.Second)) || one.Samples[1].Relay != 0 {
		t.Fatalf("samples = %+v", one.Samples)
	}
	if _, err := traces.Get(ctx, inv.ID+1, tr.ID); !errors.Is(err, domain.ErrNotFound) {
		t.Errorf("another inverter's record = %v", err)
	}
	if err := traces.Finish(ctx, &domain.GridTrace{InverterID: inv.ID, ID: 999}); !errors.Is(err, domain.ErrNotFound) {
		t.Errorf("finish a missing record = %v", err)
	}

	// The records go with the history of the home (3 months by default).
	_, err = db.repos.Journal.Prune(ctx, now)
	mustNoErr(t, "prune", err)
	if n := db.count(t, "grid_traces", "TRUE"); n != 1 {
		t.Errorf("records after the prune = %d, want 1", n)
	}
	mustNoErr(t, "delete inverter", db.repos.Inverters.Delete(ctx, u.ID, inv.ID))
	if n := db.count(t, "grid_traces", "TRUE"); n != 0 {
		t.Errorf("records left after the inverter = %d", n)
	}
}
