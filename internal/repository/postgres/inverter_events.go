package postgres

import (
	"context"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Octanium91/home-bot-go/internal/domain"
)

// InverterEvents implements domain.InverterEventRepository on the event
// journal: inverter events are the event_log rows of category "inverter",
// owned by the user of the inverter.
type InverterEvents struct {
	pool *pgxpool.Pool
}

const (
	// The owner is taken from the inverter; an unknown inverter inserts
	// nothing, which surfaces as domain.ErrNotFound.
	sqlEventInsert = `
INSERT INTO event_log (user_id, inverter_id, category, type, occurred_at, details, notified)
SELECT i.user_id, i.id, 'inverter', $2, $3, $4, $5
  FROM inverters i
 WHERE i.id = $1
RETURNING id`

	sqlEventsRecent = `
SELECT id, inverter_id, type, occurred_at, details, notified
  FROM event_log
 WHERE inverter_id = $1 AND category = 'inverter'
 ORDER BY occurred_at DESC, id DESC
 LIMIT $2`
)

// scanEvent reads one inverter event row.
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
// reported as domain.ErrNotFound.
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
