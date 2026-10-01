package postgres

import (
	"context"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Octanium91/home-bot-go/internal/domain"
)

// Outbox implements domain.OutboxRepository on the outbox table.
type Outbox struct {
	pool *pgxpool.Pool
}

// Outages implements domain.OutageRepository on the bot_outages and
// bot_heartbeat tables.
type Outages struct {
	pool *pgxpool.Pool
}

const (
	sqlOutboxInsert = `
INSERT INTO outbox (chat_id, text, buttons, created_at)
VALUES ($1, $2, $3, $4)
RETURNING id`

	sqlOutboxList = `SELECT id, chat_id, text, buttons, created_at FROM outbox ORDER BY id`

	sqlOutboxDelete = `DELETE FROM outbox WHERE id = ANY($1)`

	sqlOutageInsert = `
INSERT INTO bot_outages (kind, started_at, ended_at, readings, reported)
VALUES ($1, $2, $3, $4, $5)
RETURNING id`

	sqlOutageEnd = `UPDATE bot_outages SET ended_at = $2 WHERE id = $1`

	sqlOutageColumns = `id, kind, started_at, ended_at, readings, reported`

	sqlOutageOpen = `
SELECT ` + sqlOutageColumns + `
  FROM bot_outages
 WHERE kind = $1 AND ended_at IS NULL
 ORDER BY id DESC
 LIMIT 1`

	sqlOutageUnreported = `
SELECT ` + sqlOutageColumns + `
  FROM bot_outages
 WHERE NOT reported AND ended_at IS NOT NULL
 ORDER BY started_at, id`

	sqlOutageReported = `UPDATE bot_outages SET reported = TRUE WHERE id = ANY($1)`

	sqlHeartbeatSet = `
INSERT INTO bot_heartbeat (id, alive_at) VALUES (1, $1)
ON CONFLICT (id) DO UPDATE SET alive_at = EXCLUDED.alive_at`

	sqlHeartbeatGet = `SELECT alive_at FROM bot_heartbeat WHERE id = 1`
)

// scanOutboxMessage reads one outbox row.
func scanOutboxMessage(r rowScanner) (*domain.OutboxMessage, error) {
	var m domain.OutboxMessage
	if err := r.Scan(&m.ID, &m.ChatID, &m.Text, &m.Buttons, &m.CreatedAt); err != nil {
		return nil, err
	}
	return &m, nil
}

// Add implements domain.OutboxRepository.
func (r *Outbox) Add(ctx context.Context, m *domain.OutboxMessage) error {
	m.CreatedAt = nowIfZero(m.CreatedAt)
	buttons := m.Buttons
	if buttons == nil {
		buttons = [][]domain.InlineButton{}
	}
	if err := r.pool.QueryRow(ctx, sqlOutboxInsert, m.ChatID, m.Text, buttons, m.CreatedAt).Scan(&m.ID); err != nil {
		return wrapErr("add outbox message", err)
	}
	return nil
}

// List implements domain.OutboxRepository: oldest first.
func (r *Outbox) List(ctx context.Context) ([]*domain.OutboxMessage, error) {
	return queryAll(ctx, r.pool, "list outbox", scanOutboxMessage, sqlOutboxList)
}

// Delete implements domain.OutboxRepository; unknown ids are ignored.
func (r *Outbox) Delete(ctx context.Context, ids []int64) error {
	if len(ids) == 0 {
		return nil
	}
	if _, err := r.pool.Exec(ctx, sqlOutboxDelete, ids); err != nil {
		return wrapErr("delete outbox messages", err)
	}
	return nil
}

// scanOutage reads one bot_outages row.
func scanOutage(r rowScanner) (*domain.Outage, error) {
	var o domain.Outage
	if err := r.Scan(&o.ID, &o.Kind, &o.StartedAt, &o.EndedAt, &o.Readings, &o.Reported); err != nil {
		return nil, err
	}
	return &o, nil
}

// Create implements domain.OutageRepository.
func (r *Outages) Create(ctx context.Context, o *domain.Outage) error {
	readings := o.Readings
	if readings == nil {
		readings = []domain.OutageReading{}
	}
	err := r.pool.QueryRow(ctx, sqlOutageInsert, o.Kind, o.StartedAt, o.EndedAt, readings, o.Reported).Scan(&o.ID)
	if err != nil {
		return wrapErr("create outage", err)
	}
	return nil
}

// End implements domain.OutageRepository; an unknown id is domain.ErrNotFound.
func (r *Outages) End(ctx context.Context, id int64, at time.Time) error {
	return execAffecting(ctx, r.pool, "end outage", sqlOutageEnd, id, at)
}

// Open implements domain.OutageRepository.
func (r *Outages) Open(ctx context.Context, kind domain.OutageKind) (*domain.Outage, error) {
	o, err := scanOutage(r.pool.QueryRow(ctx, sqlOutageOpen, kind))
	if err != nil {
		return nil, wrapErr(fmt.Sprintf("open %s outage", kind), err)
	}
	return o, nil
}

// Unreported implements domain.OutageRepository: oldest first.
func (r *Outages) Unreported(ctx context.Context) ([]*domain.Outage, error) {
	return queryAll(ctx, r.pool, "list unreported outages", scanOutage, sqlOutageUnreported)
}

// MarkReported implements domain.OutageRepository; unknown ids are ignored.
func (r *Outages) MarkReported(ctx context.Context, ids []int64) error {
	if len(ids) == 0 {
		return nil
	}
	if _, err := r.pool.Exec(ctx, sqlOutageReported, ids); err != nil {
		return wrapErr("mark outages reported", err)
	}
	return nil
}

// Heartbeat implements domain.OutageRepository.
func (r *Outages) Heartbeat(ctx context.Context, at time.Time) error {
	if _, err := r.pool.Exec(ctx, sqlHeartbeatSet, at); err != nil {
		return wrapErr("store heartbeat", err)
	}
	return nil
}

// LastHeartbeat implements domain.OutageRepository.
func (r *Outages) LastHeartbeat(ctx context.Context) (time.Time, error) {
	var at time.Time
	if err := r.pool.QueryRow(ctx, sqlHeartbeatGet).Scan(&at); err != nil {
		return time.Time{}, wrapErr("read heartbeat", err)
	}
	return at, nil
}
