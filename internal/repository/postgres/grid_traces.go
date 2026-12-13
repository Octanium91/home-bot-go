package postgres

import (
	"context"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Octanium91/home-bot-go/internal/domain"
)

// GridTraces implements domain.GridTraceRepository.
type GridTraces struct {
	pool *pgxpool.Pool
}

const (
	sqlTraceInsert = `
INSERT INTO grid_traces (inverter_id, event_id, kind, occurred_at, samples, done)
VALUES ($1, $2, $3, $4, $5, $6)
RETURNING id`

	sqlTraceFinish = `UPDATE grid_traces SET samples = $3, done = TRUE WHERE inverter_id = $1 AND id = $2`

	sqlTraceList = `
SELECT id, inverter_id, event_id, kind, occurred_at, '[]'::jsonb, done
  FROM grid_traces
 WHERE inverter_id = $1
 ORDER BY occurred_at DESC, id DESC
 LIMIT $2`

	sqlTraceGet = `
SELECT id, inverter_id, event_id, kind, occurred_at, samples, done
  FROM grid_traces
 WHERE inverter_id = $1 AND id = $2`
)

func scanTrace(r rowScanner) (*domain.GridTrace, error) {
	var t domain.GridTrace
	if err := r.Scan(&t.ID, &t.InverterID, &t.EventID, &t.Kind, &t.At, &t.Samples, &t.Done); err != nil {
		return nil, err
	}
	return &t, nil
}

// samplesArg keeps a record without samples an empty array, not null.
func samplesArg(s []domain.TraceSample) []domain.TraceSample {
	if s == nil {
		return []domain.TraceSample{}
	}
	return s
}

// Create implements domain.GridTraceRepository.
func (r *GridTraces) Create(ctx context.Context, t *domain.GridTrace) error {
	err := r.pool.QueryRow(ctx, sqlTraceInsert, t.InverterID, t.EventID, t.Kind, t.At, samplesArg(t.Samples), t.Done).Scan(&t.ID)
	return wrapErr("create grid trace", err)
}

// Finish implements domain.GridTraceRepository.
func (r *GridTraces) Finish(ctx context.Context, t *domain.GridTrace) error {
	if err := execAffecting(ctx, r.pool, "finish grid trace", sqlTraceFinish, t.InverterID, t.ID, samplesArg(t.Samples)); err != nil {
		return err
	}
	t.Done = true
	return nil
}

// List implements domain.GridTraceRepository.
func (r *GridTraces) List(ctx context.Context, inverterID int64, limit int) ([]*domain.GridTrace, error) {
	return queryAll(ctx, r.pool, "list grid traces", scanTrace, sqlTraceList, inverterID, limit)
}

// Get implements domain.GridTraceRepository.
func (r *GridTraces) Get(ctx context.Context, inverterID, id int64) (*domain.GridTrace, error) {
	t, err := scanTrace(r.pool.QueryRow(ctx, sqlTraceGet, inverterID, id))
	if err != nil {
		return nil, wrapErr("get grid trace", err)
	}
	return t, nil
}
