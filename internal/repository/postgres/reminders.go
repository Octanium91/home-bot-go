package postgres

import (
	"context"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Octanium91/home-bot-go/internal/domain"
)

// ReminderLog implements domain.ReminderLogRepository on the reminder_log
// table, the at-most-once ledger of the scheduler keyed by
// (user, kind, period, stage).
type ReminderLog struct {
	pool *pgxpool.Pool
}

const (
	sqlReminderWasSent = `
SELECT EXISTS (
  SELECT 1 FROM reminder_log
   WHERE user_id = $1 AND kind = $2 AND period = $3 AND stage = $4)`

	// A repeated MarkSent for the same key is a no-op rather than an error,
	// so the scheduler can safely retry after a crash.
	sqlReminderMarkSent = `
INSERT INTO reminder_log (user_id, kind, period, stage)
VALUES ($1, $2, $3, $4)
ON CONFLICT (user_id, kind, period, stage) DO NOTHING`
)

// WasSent implements domain.ReminderLogRepository.
func (r *ReminderLog) WasSent(ctx context.Context, userID int64, kind domain.ReminderKind, p domain.Period, stage domain.ReminderStage) (bool, error) {
	return queryExists(ctx, r.pool, "check reminder log", sqlReminderWasSent, userID, kind, p.Date(), stage)
}

// MarkSent implements domain.ReminderLogRepository.
func (r *ReminderLog) MarkSent(ctx context.Context, userID int64, kind domain.ReminderKind, p domain.Period, stage domain.ReminderStage) error {
	if _, err := r.pool.Exec(ctx, sqlReminderMarkSent, userID, kind, p.Date(), stage); err != nil {
		return wrapErr("mark reminder sent", err)
	}
	return nil
}
