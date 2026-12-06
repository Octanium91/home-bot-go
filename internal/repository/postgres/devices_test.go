package postgres

import (
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Octanium91/home-bot-go/internal/domain"
	"github.com/Octanium91/home-bot-go/internal/secret"
)

// TestDevices: a device is stored with its key sealed, its manifest, state,
// status and helpers updated, the id unique across homes, and it goes with
// its home.
func TestDevices(t *testing.T) {
	db := newTestDB(t)
	ctx := db.ctx
	box, err := secret.Open(filepath.Join(t.TempDir(), secret.KeyFile))
	if err != nil {
		t.Fatal(err)
	}
	repo := NewRepositories(db.pool, WithSecrets(box)).Devices
	home := db.newUser(t, 1)
	other := db.newUser(t, 2)

	const key = "c2VjcmV0LWtleS1vZi10aGUtZGV2aWNlLTMyYnl0ZXM="
	d := &domain.Device{HomeID: home.ID, DeviceID: "gate-1", Key: key, CreatedBy: home.ID}
	mustNoErr(t, "create", repo.Create(ctx, d))
	if d.ID == 0 || d.CreatedAt.IsZero() {
		t.Fatalf("created %+v", d)
	}
	var stored string
	mustNoErr(t, "read the key", db.pool.QueryRow(ctx, `SELECT key FROM devices WHERE id = $1`, d.ID).Scan(&stored))
	if !secret.Sealed(stored) || strings.Contains(stored, key) {
		t.Errorf("the key column holds %q", stored)
	}
	mustErrIs(t, "the same id in another home",
		repo.Create(ctx, &domain.Device{HomeID: other.ID, DeviceID: "gate-1", Key: key}), domain.ErrValidation)

	at := micro(time.Now().UTC())
	mustNoErr(t, "manifest", repo.SetManifest(ctx, d.ID, []byte(`{"v": 1, "name": "Gate"}`), at))
	mustNoErr(t, "state", repo.SetState(ctx, d.ID, []byte(`{"v": 1, "door": "closed"}`), at.Add(time.Second)))
	mustNoErr(t, "online", repo.SetOnline(ctx, d.ID, true, at.Add(2*time.Second)))
	mustNoErr(t, "helpers", repo.SetHelpers(ctx, d.ID, []string{"pulse", "light"}))
	mustNoErr(t, "key", repo.SetKey(ctx, d.ID, "bmV3"))
	mustErrIs(t, "a device that is not there", repo.SetOnline(ctx, d.ID+100, true, at), domain.ErrNotFound)

	list, err := repo.ListAll(ctx)
	mustNoErr(t, "list", err)
	if len(list) != 1 {
		t.Fatalf("%d devices", len(list))
	}
	g := list[0]
	if g.DeviceID != "gate-1" || g.HomeID != home.ID || g.Key != "bmV3" || g.CreatedBy != home.ID ||
		!strings.Contains(string(g.Manifest), `"Gate"`) || !g.ManifestAt.Equal(at) ||
		!strings.Contains(string(g.State), `"closed"`) || !g.StateAt.Equal(at.Add(time.Second)) ||
		!g.Online || !g.StatusAt.Equal(at.Add(2*time.Second)) || !slices.Equal(g.Helpers, []string{"pulse", "light"}) {
		t.Errorf("listed %+v", g)
	}
	mustNoErr(t, "no helpers", repo.SetHelpers(ctx, d.ID, nil))
	if list, _ := repo.ListAll(ctx); len(list[0].Helpers) != 0 {
		t.Errorf("helpers %v", list[0].Helpers)
	}

	// Not of another home; then gone.
	mustErrIs(t, "delete from another home", repo.Delete(ctx, other.ID, d.ID), domain.ErrNotFound)
	mustNoErr(t, "delete", repo.Delete(ctx, home.ID, d.ID))
	if n := db.count(t, "devices", "TRUE"); n != 0 {
		t.Errorf("%d devices left", n)
	}

	// A device that has not registered yet lists with no manifest and no
	// times; the devices of a home go with it.
	fresh := &domain.Device{HomeID: other.ID, DeviceID: "pi-2", Key: key}
	mustNoErr(t, "create fresh", repo.Create(ctx, fresh))
	list, err = repo.ListAll(ctx)
	mustNoErr(t, "list fresh", err)
	if f := list[0]; f.Manifest != nil || f.State != nil || !f.ManifestAt.IsZero() || f.Online || f.CreatedBy != 0 || f.Key != key {
		t.Errorf("fresh %+v", f)
	}
	mustNoErr(t, "delete the home", db.repos.Users.DeleteAllData(ctx, other.ID))
	if n := db.count(t, "devices", "TRUE"); n != 0 {
		t.Errorf("%d devices left with the home gone", n)
	}
}
