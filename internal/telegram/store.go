package telegram

import (
	"context"
	"errors"
	"fmt"

	"github.com/Octanium91/home-bot-go/internal/domain"
	"github.com/Octanium91/home-bot-go/internal/fsm"
)

// dialogStore adapts domain.DialogStateRepository (the dialog_states table)
// to the fsm.Store interface so dialogue progress survives restarts.
type dialogStore struct {
	repo domain.DialogStateRepository
}

var _ fsm.Store = (*dialogStore)(nil)

// Load implements fsm.Store; an idle user (no row) yields (nil, nil).
func (s *dialogStore) Load(ctx context.Context, userID int64) (*fsm.Session, error) {
	st, err := s.repo.Get(ctx, userID)
	if errors.Is(err, domain.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("load dialog state of user %d: %w", userID, err)
	}
	if st.State == "" {
		return nil, nil
	}
	return &fsm.Session{
		UserID:    st.UserID,
		State:     fsm.State(st.State),
		Data:      st.Data,
		UpdatedAt: st.UpdatedAt,
	}, nil
}

// Save implements fsm.Store.
func (s *dialogStore) Save(ctx context.Context, sess *fsm.Session) error {
	st := &domain.DialogState{
		UserID:    sess.UserID,
		State:     string(sess.State),
		Data:      sess.Data,
		UpdatedAt: sess.UpdatedAt,
	}
	if err := s.repo.Save(ctx, st); err != nil {
		return fmt.Errorf("save dialog state of user %d: %w", sess.UserID, err)
	}
	return nil
}

// Clear implements fsm.Store.
func (s *dialogStore) Clear(ctx context.Context, userID int64) error {
	if err := s.repo.Delete(ctx, userID); err != nil {
		return fmt.Errorf("clear dialog state of user %d: %w", userID, err)
	}
	return nil
}
