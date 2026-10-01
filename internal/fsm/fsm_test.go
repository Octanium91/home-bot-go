package fsm

import (
	"context"
	"errors"
	"testing"
)

const (
	stAskName State = "ask_name"
	stAskAge  State = "ask_age"
)

func newTestMachine() *Machine {
	m := New(NewMemoryStore())
	m.Register(stAskName, func(_ context.Context, s *Session, ev Event) (State, error) {
		if ev.Text == "" {
			return stAskName, errors.New("name required")
		}
		s.Set("name", ev.Text)
		return stAskAge, nil
	})
	m.Register(stAskAge, func(_ context.Context, s *Session, ev Event) (State, error) {
		if ev.Text == "cancel" {
			return StateIdle, nil
		}
		s.Set("age", 42)
		return StateIdle, nil
	})
	return m
}

func TestDispatchIdle(t *testing.T) {
	m := newTestMachine()
	handled, err := m.Dispatch(context.Background(), 1, Event{Kind: EventText, Text: "hi"})
	if err != nil || handled {
		t.Fatalf("idle dispatch: handled=%v err=%v", handled, err)
	}
}

func TestWizardFlow(t *testing.T) {
	ctx := context.Background()
	m := newTestMachine()
	if err := m.Start(ctx, 7, stAskName, map[string]any{"lang": "en"}); err != nil {
		t.Fatal(err)
	}

	// Error keeps the state.
	handled, err := m.Dispatch(ctx, 7, Event{Kind: EventText})
	if !handled || err == nil {
		t.Fatalf("expected handled with error, got %v %v", handled, err)
	}
	s, _ := m.Current(ctx, 7)
	if s == nil || s.State != stAskName || s.String("lang") != "en" {
		t.Fatalf("state after error: %+v", s)
	}

	handled, err = m.Dispatch(ctx, 7, Event{Kind: EventText, Text: "Ann"})
	if !handled || err != nil {
		t.Fatalf("dispatch name: %v %v", handled, err)
	}
	s, _ = m.Current(ctx, 7)
	if s.State != stAskAge || s.String("name") != "Ann" {
		t.Fatalf("state after name: %+v", s)
	}

	handled, err = m.Dispatch(ctx, 7, Event{Kind: EventText, Text: "30"})
	if !handled || err != nil {
		t.Fatalf("dispatch age: %v %v", handled, err)
	}
	s, _ = m.Current(ctx, 7)
	if s != nil {
		t.Fatalf("session should be cleared, got %+v", s)
	}
}

func TestUnknownState(t *testing.T) {
	ctx := context.Background()
	store := NewMemoryStore()
	m := New(store)
	_ = store.Save(ctx, &Session{UserID: 3, State: "gone"})
	handled, err := m.Dispatch(ctx, 3, Event{})
	if handled || !errors.Is(err, ErrUnknownState) {
		t.Fatalf("got handled=%v err=%v", handled, err)
	}
	if s, _ := store.Load(ctx, 3); s != nil {
		t.Fatalf("session should be cleared")
	}
}

func TestSessionGetters(t *testing.T) {
	s := &Session{Data: map[string]any{"f": 12.0, "i": 5, "b": true, "str": "x"}}
	if s.Int("f") != 12 || s.Int("i") != 5 || s.Int64("f") != 12 || !s.Bool("b") || s.String("str") != "x" {
		t.Fatalf("getters broken: %+v", s.Data)
	}
	if s.Int("missing") != 0 || s.String("missing") != "" {
		t.Fatalf("missing keys should be zero")
	}
}
