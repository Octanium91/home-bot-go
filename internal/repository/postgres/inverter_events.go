package postgres

import (
	"context"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Octanium91/home-bot-go/internal/domain"
)

// InverterEvents implements domain.InverterEventRepository on the
// inverter_events table.
type InverterEvents struct {
	pool *pgxpool.Pool
}

const (
	sqlEventInsert = `
INSERT INTO inverter_events (inverter_id, event, occurred_at, details, notified)
VALUES ($1, $2, $3, $4, $5)
RETURNING id`

	sqlEventsRecent = `
SELECT id, inverter_id, event, occurred_at, details, notified
  FROM inverter_events
 WHERE inverter_id = $1
 ORDER BY occurred_at DESC, id DESC
 LIMIT $2`
)

// scanEvent reads one inverter_events row.
func scanEvent(r rowScanner) (*domain.InverterEvent, error) {
	var e domain.InverterEvent
	if err := r.Scan(&e.ID, &e.InverterID, &e.Type, &e.OccurredAt, &e.Details, &e.Notified); err != nil {
		return nil, err
	}
	e.Details = nonNilMap(e.Details)
	return &e, nil
}

// Create implements domain.InverterEventRepository. It sets e.ID and stamps
// a zero OccurredAt with the current time. An unknown inverter id is
// reported as domain.ErrNotFound (foreign key).
func (r *InverterEvents) Create(ctx context.Context, e *domain.InverterEvent) error {
	e.OccurredAt = nowIfZero(e.OccurredAt)
	e.Details = nonNilMap(e.Details)
	err := r.pool.QueryRow(ctx, sqlEventInsert, e.InverterID, e.Type, e.OccurredAt, e.Details, e.Notified).Scan(&e.ID)
	if err != nil {
		return wrapErr("create inverter event", err)
	}
	return nil
}

// ListRecent implements domain.InverterEventRepository: newest first, at most
// limit rows (20 when limit <= 0).
func (r *InverterEvents) ListRecent(ctx context.Context, inverterID int64, limit int) ([]*domain.InverterEvent, error) {
	return queryAll(ctx, r.pool, "list inverter events", scanEvent, sqlEventsRecent,
		inverterID, limitOrDefault(limit, defaultRecentEvents))
}
