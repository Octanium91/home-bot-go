package postgres

import (
	"context"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Octanium91/home-bot-go/internal/domain"
)

// DialogStates implements domain.DialogStateRepository on the dialog_states
// table. The scratch data of a dialogue is a JSONB object, so numbers come
// back as float64 (see fsm.Session's typed getters).
type DialogStates struct {
	pool *pgxpool.Pool
}

const (
	sqlDialogGet = `SELECT user_id, state, data, updated_at FROM dialog_states WHERE user_id = $1`

	sqlDialogSave = `
INSERT INTO dialog_states (user_id, state, data)
VALUES ($1, $2, $3)
ON CONFLICT (user_id) DO UPDATE
   SET state = EXCLUDED.state, data = EXCLUDED.data, updated_at = now()
RETURNING updated_at`

	sqlDialogDelete = `DELETE FROM dialog_states WHERE user_id = $1`
)

// Get implements domain.DialogStateRepository; it returns domain.ErrNotFound
// when the user has no running dialogue.
func (r *DialogStates) Get(ctx context.Context, userID int64) (*domain.DialogState, error) {
	var s domain.DialogState
	err := r.pool.QueryRow(ctx, sqlDialogGet, userID).Scan(&s.UserID, &s.State, &s.Data, &s.UpdatedAt)
	if err != nil {
		return nil, wrapErr("get dialog state", err)
	}
	s.Data = nonNilMap(s.Data)
	return &s, nil
}

// Save implements domain.DialogStateRepository (insert or replace) and
// refreshes s.UpdatedAt.
func (r *DialogStates) Save(ctx context.Context, s *domain.DialogState) error {
	err := r.pool.QueryRow(ctx, sqlDialogSave, s.UserID, s.State, nonNilMap(s.Data)).Scan(&s.UpdatedAt)
	if err != nil {
		return wrapErr("save dialog state", err)
	}
	return nil
}

// Delete implements domain.DialogStateRepository. Deleting an idle user's
// (missing) state is not an error, so /cancel is idempotent.
func (r *DialogStates) Delete(ctx context.Context, userID int64) error {
	if _, err := r.pool.Exec(ctx, sqlDialogDelete, userID); err != nil {
		return wrapErr("delete dialog state", err)
	}
	return nil
}
