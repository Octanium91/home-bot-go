package telegram

import (
	"context"
	"errors"
	"testing"

	"github.com/Octanium91/home-bot-go/internal/domain"
	"github.com/Octanium91/home-bot-go/internal/fsm"
)

func TestDialogStoreRoundTrip(t *testing.T) {
	ctx := context.Background()
	db := newMemDB()
	store := &dialogStore{repo: &memDialogs{db}}

	// Idle user: no row -> (nil, nil).
	if s, err := store.Load(ctx, 1); err != nil || s != nil {
		t.Fatalf("Load idle = (%v, %v), want (nil, nil)", s, err)
	}

	sess := &fsm.Session{UserID: 1, State: stOnbCity, Data: map[string]any{"flow": "onboarding", "n": 3}}
	if err := store.Save(ctx, sess); err != nil {
		t.Fatalf("Save: %v", err)
	}
	got, err := store.Load(ctx, 1)
	if err != nil || got == nil {
		t.Fatalf("Load = (%v, %v)", got, err)
	}
	if got.State != stOnbCity || got.String("flow") != "onboarding" || got.Int("n") != 3 {
		t.Errorf("loaded session = %+v", got)
	}
	// The stored copy is independent of the caller's map.
	sess.Data["flow"] = "changed"
	if again, _ := store.Load(ctx, 1); again.String("flow") != "onboarding" {
		t.Error("store must copy the data map")
	}

	// An empty state persisted by someone else counts as idle.
	if err := db.repos().DialogStates.Save(ctx, &domain.DialogState{UserID: 2, State: ""}); err != nil {
		t.Fatal(err)
	}
	if s, err := store.Load(ctx, 2); err != nil || s != nil {
		t.Errorf("empty state should load as idle, got (%v, %v)", s, err)
	}

	if err := store.Clear(ctx, 1); err != nil {
		t.Fatalf("Clear: %v", err)
	}
	if s, _ := store.Load(ctx, 1); s != nil {
		t.Error("session should be gone after Clear")
	}
	// Clearing an idle user is not an error.
	if err := store.Clear(ctx, 99); err != nil {
		t.Errorf("Clear idle: %v", err)
	}

	// Repository failures other than ErrNotFound are wrapped and returned.
	db.failDialogGet = errors.New("db down")
	if _, err := store.Load(ctx, 1); err == nil || !errors.Is(err, db.failDialogGet) {
		t.Errorf("Load should wrap the repository error, got %v", err)
	}
}

func TestDialogStoreThroughMachine(t *testing.T) {
	ctx := context.Background()
	db := newMemDB()
	m := fsm.New(&dialogStore{repo: &memDialogs{db}})
	m.Register("step", func(_ context.Context, s *fsm.Session, ev fsm.Event) (fsm.State, error) {
		s.Set("seen", ev.Text)
		return fsm.StateIdle, nil
	})
	if err := m.Start(ctx, 7, "step", map[string]any{"a": 1}); err != nil {
		t.Fatalf("Start: %v", err)
	}
	if st := db.dialogs[7]; st == nil || st.State != "step" {
		t.Fatalf("session not persisted: %+v", st)
	}
	handled, err := m.Dispatch(ctx, 7, fsm.Event{Kind: fsm.EventText, Text: "hi"})
	if err != nil || !handled {
		t.Fatalf("Dispatch = (%v, %v)", handled, err)
	}
	if _, ok := db.dialogs[7]; ok {
		t.Error("returning StateIdle must clear the persisted session")
	}
}
