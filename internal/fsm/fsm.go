// Package fsm implements a small persisted finite-state machine used for
// Telegram dialogues (the cold-start wizard, meter input, bill entry, ...).
//
// Design:
//
//   - Every user has at most one Session: a State name plus a JSON scratch map.
//   - A Handler is registered per State. It receives the Session and the
//     incoming Event, performs side effects (sends messages) and returns the
//     next State. Returning StateIdle ends the dialogue and clears the session.
//   - Sessions are persisted through Store (backed by the dialog_states table)
//     so a restart in the middle of the wizard does not lose progress.
//   - Dispatch is serialised per user with a mutex because the Telegram
//     library processes updates concurrently.
//
// The package knows nothing about Telegram: handlers close over whatever
// they need (bot client, services, translator).
package fsm

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"
)

// State is the name of a dialogue step. StateIdle means "no dialogue".
type State string

// StateIdle is the empty state; returning it from a Handler clears the session.
const StateIdle State = ""

// EventKind classifies the input that triggered a dispatch.
type EventKind int

const (
	// EventText is a plain text message.
	EventText EventKind = iota
	// EventCallback is an inline keyboard press (Data holds callback_data).
	EventCallback
	// EventPhoto is a photo message (FileID holds the largest photo's file id).
	EventPhoto
	// EventCommand is a bot command ("/cancel"); Text holds the command.
	EventCommand
	// EventDocument is a file that is not an image (FileID holds its file
	// id, Text its name).
	EventDocument
)

// Event is one piece of user input.
type Event struct {
	Kind EventKind
	// Text is the message text (or command).
	Text string
	// Data is the callback payload for EventCallback.
	Data string
	// FileID is the Telegram file id for EventPhoto and EventDocument.
	FileID string
	// ChatID is the chat the input came from.
	ChatID int64
	// MessageID is the id of the incoming message (or the message the callback
	// button belongs to) so handlers can edit it.
	MessageID int
	// CallbackID is the callback query id (must be answered by the handler layer).
	CallbackID string
	// Raw carries the transport-specific update for handlers that need it.
	Raw any
}

// Session is the per-user dialogue state.
type Session struct {
	UserID int64
	State  State
	// Data is scratch storage; values must be JSON serialisable. Numbers read
	// back from storage arrive as float64, use the typed getters.
	Data      map[string]any
	UpdatedAt time.Time
}

// Set stores a value.
func (s *Session) Set(key string, v any) {
	if s.Data == nil {
		s.Data = map[string]any{}
	}
	s.Data[key] = v
}

// Del removes a value.
func (s *Session) Del(key string) { delete(s.Data, key) }

// Has reports whether key is present.
func (s *Session) Has(key string) bool {
	_, ok := s.Data[key]
	return ok
}

// String returns the value as a string ("" when missing).
func (s *Session) String(key string) string {
	if v, ok := s.Data[key].(string); ok {
		return v
	}
	return ""
}

// Int returns the value as an int (0 when missing). JSON numbers decode as
// float64, which is handled here.
func (s *Session) Int(key string) int {
	switch v := s.Data[key].(type) {
	case int:
		return v
	case int64:
		return int(v)
	case float64:
		return int(v)
	case uint32:
		return int(v)
	}
	return 0
}

// Int64 returns the value as an int64 (0 when missing).
func (s *Session) Int64(key string) int64 {
	switch v := s.Data[key].(type) {
	case int:
		return int64(v)
	case int64:
		return v
	case float64:
		return int64(v)
	case uint32:
		return int64(v)
	}
	return 0
}

// Float returns the value as float64 (0 when missing).
func (s *Session) Float(key string) float64 {
	switch v := s.Data[key].(type) {
	case float64:
		return v
	case int:
		return float64(v)
	case int64:
		return float64(v)
	}
	return 0
}

// Bool returns the value as bool (false when missing).
func (s *Session) Bool(key string) bool {
	v, _ := s.Data[key].(bool)
	return v
}

// Handler processes an Event in a State and returns the next State.
//
// Returning an error keeps the session in its current state (the caller
// reports the error to the user); returning StateIdle clears the session.
type Handler func(ctx context.Context, s *Session, ev Event) (State, error)

// Store persists sessions. Load must return (nil, nil) for idle users.
type Store interface {
	Load(ctx context.Context, userID int64) (*Session, error)
	Save(ctx context.Context, s *Session) error
	Clear(ctx context.Context, userID int64) error
}

// ErrUnknownState is returned by Dispatch when the stored state has no handler
// (for example after a deploy that removed a step). The session is cleared.
var ErrUnknownState = errors.New("fsm: unknown state")

// Machine routes events to handlers by state.
type Machine struct {
	store    Store
	handlers map[State]Handler

	mu    sync.Mutex
	locks map[int64]*sync.Mutex
}

// New creates a Machine backed by store.
func New(store Store) *Machine {
	return &Machine{
		store:    store,
		handlers: make(map[State]Handler),
		locks:    make(map[int64]*sync.Mutex),
	}
}

// Register binds a handler to a state. Registering a state twice panics; it
// is a programming error.
func (m *Machine) Register(state State, h Handler) {
	if state == StateIdle {
		panic("fsm: cannot register handler for StateIdle")
	}
	if _, dup := m.handlers[state]; dup {
		panic(fmt.Sprintf("fsm: duplicate handler for state %q", state))
	}
	m.handlers[state] = h
}

// Registered reports whether a handler exists for the state.
func (m *Machine) Registered(state State) bool {
	_, ok := m.handlers[state]
	return ok
}

// userLock returns the per-user mutex.
func (m *Machine) userLock(userID int64) *sync.Mutex {
	m.mu.Lock()
	defer m.mu.Unlock()
	l, ok := m.locks[userID]
	if !ok {
		l = &sync.Mutex{}
		m.locks[userID] = l
	}
	return l
}

// Current returns the user's session or nil when idle.
func (m *Machine) Current(ctx context.Context, userID int64) (*Session, error) {
	return m.store.Load(ctx, userID)
}

// Dispatch feeds ev to the handler of the user's current state.
//
// It returns handled=false (and no error) when the user is idle, so the
// caller can fall back to command / help handling. When the handler returns
// a new state the session is saved; StateIdle clears it.
func (m *Machine) Dispatch(ctx context.Context, userID int64, ev Event) (handled bool, err error) {
	l := m.userLock(userID)
	l.Lock()
	defer l.Unlock()

	s, err := m.store.Load(ctx, userID)
	if err != nil {
		return false, fmt.Errorf("fsm: load session: %w", err)
	}
	if s == nil || s.State == StateIdle {
		return false, nil
	}
	h, ok := m.handlers[s.State]
	if !ok {
		_ = m.store.Clear(ctx, userID)
		return false, fmt.Errorf("%w: %q", ErrUnknownState, s.State)
	}
	if s.Data == nil {
		s.Data = map[string]any{}
	}
	next, herr := h(ctx, s, ev)
	if herr != nil {
		// Keep the current state but persist any data the handler touched.
		_ = m.store.Save(ctx, s)
		return true, herr
	}
	return true, m.transition(ctx, s, next)
}

// Start forces the user into state with the given initial data, replacing any
// running dialogue. Use it from command handlers to begin a flow; the
// caller is responsible for sending the first prompt.
func (m *Machine) Start(ctx context.Context, userID int64, state State, data map[string]any) error {
	l := m.userLock(userID)
	l.Lock()
	defer l.Unlock()
	if state != StateIdle && !m.Registered(state) {
		return fmt.Errorf("%w: %q", ErrUnknownState, state)
	}
	s := &Session{UserID: userID, State: state, Data: data}
	if s.Data == nil {
		s.Data = map[string]any{}
	}
	return m.transition(ctx, s, state)
}

// Cancel clears the user's dialogue (used by /cancel).
func (m *Machine) Cancel(ctx context.Context, userID int64) error {
	l := m.userLock(userID)
	l.Lock()
	defer l.Unlock()
	return m.store.Clear(ctx, userID)
}

func (m *Machine) transition(ctx context.Context, s *Session, next State) error {
	if next == StateIdle {
		if err := m.store.Clear(ctx, s.UserID); err != nil {
			return fmt.Errorf("fsm: clear session: %w", err)
		}
		return nil
	}
	if !m.Registered(next) {
		_ = m.store.Clear(ctx, s.UserID)
		return fmt.Errorf("%w: %q", ErrUnknownState, next)
	}
	s.State = next
	s.UpdatedAt = time.Now()
	if err := m.store.Save(ctx, s); err != nil {
		return fmt.Errorf("fsm: save session: %w", err)
	}
	return nil
}

// MemoryStore is an in-memory Store for tests.
type MemoryStore struct {
	mu       sync.Mutex
	sessions map[int64]*Session
}

// NewMemoryStore creates an empty MemoryStore.
func NewMemoryStore() *MemoryStore {
	return &MemoryStore{sessions: make(map[int64]*Session)}
}

// Load implements Store.
func (m *MemoryStore) Load(_ context.Context, userID int64) (*Session, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	s, ok := m.sessions[userID]
	if !ok {
		return nil, nil
	}
	cp := *s
	cp.Data = make(map[string]any, len(s.Data))
	for k, v := range s.Data {
		cp.Data[k] = v
	}
	return &cp, nil
}

// Save implements Store.
func (m *MemoryStore) Save(_ context.Context, s *Session) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	cp := *s
	cp.Data = make(map[string]any, len(s.Data))
	for k, v := range s.Data {
		cp.Data[k] = v
	}
	m.sessions[s.UserID] = &cp
	return nil
}

// Clear implements Store.
func (m *MemoryStore) Clear(_ context.Context, userID int64) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.sessions, userID)
	return nil
}
