package postgres

import (
	"context"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Octanium91/home-bot-go/internal/domain"
)

// MeterReadings implements domain.MeterReadingRepository on the
// meter_readings table.
type MeterReadings struct {
	pool *pgxpool.Pool
}

// defaultHistoryLimit is used by History when the caller passes limit <= 0.
const defaultHistoryLimit = 12

// meterRawColumns lists the columns as stored; meterColumns is the same list
// with the NUMERIC value cast to float8 so it scans straight into float64.
const (
	meterRawColumns = `id, user_id, meter_type, value, period, taken_at, submitted_at, submitted_by, source, photo_file_id,
       created_by, created_at`
	meterColumns = `id, user_id, meter_type, value::float8, period, taken_at, submitted_at, COALESCE(submitted_by, 0),
       source, photo_file_id, COALESCE(created_by, 0), created_at`
)

const (
	sqlMeterInsert = `
INSERT INTO meter_readings (user_id, meter_type, value, period, taken_at, submitted_at, submitted_by, source,
                            photo_file_id, created_by)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10)
RETURNING id, created_at`

	sqlMetersByPeriod = `
SELECT ` + meterColumns + `
  FROM meter_readings
 WHERE user_id = $1 AND period = $2
 ORDER BY taken_at, id`

	sqlMeterLatest = `
SELECT ` + meterColumns + `
  FROM meter_readings
 WHERE user_id = $1 AND meter_type = $2
 ORDER BY period DESC, taken_at DESC, id DESC
 LIMIT 1`

	sqlMetersMarkSubmitted = `
UPDATE meter_readings SET submitted_at = $3, submitted_by = $4 WHERE user_id = $1 AND period = $2`

	sqlMetersHasSubmitted = `
SELECT EXISTS (
  SELECT 1 FROM meter_readings
   WHERE user_id = $1 AND period = $2 AND submitted_at IS NOT NULL)`

	// One row per period (the most recent reading of that period), newest
	// period first, at most $3 rows.
	sqlMeterHistory = `
SELECT ` + meterColumns + `
  FROM (
    SELECT DISTINCT ON (period) ` + meterRawColumns + `
      FROM meter_readings
     WHERE user_id = $1 AND meter_type = $2
     ORDER BY period DESC, taken_at DESC, id DESC
  ) AS latest
 ORDER BY period DESC
 LIMIT $3`
)

// scanMeterReading reads one meter_readings row in meterColumns order.
func scanMeterReading(r rowScanner) (*domain.MeterReading, error) {
	var (
		m      domain.MeterReading
		period time.Time
	)
	err := r.Scan(&m.ID, &m.UserID, &m.Meter, &m.Value, &period, &m.TakenAt, &m.SubmittedAt, &m.SubmittedBy,
		&m.Source, &m.PhotoFileID, &m.CreatedBy, &m.CreatedAt)
	if err != nil {
		return nil, err
	}
	m.Period = domain.PeriodOf(period)
	return &m, nil
}

// Create implements domain.MeterReadingRepository. It sets r.ID and
// CreatedAt, and defaults TakenAt to now and Source to manual when unset.
func (r *MeterReadings) Create(ctx context.Context, m *domain.MeterReading) error {
	m.TakenAt = nowIfZero(m.TakenAt)
	if m.Source == "" {
		m.Source = domain.SourceManual
	}
	err := r.pool.QueryRow(ctx, sqlMeterInsert,
		m.UserID, m.Meter, m.Value, m.Period.Date(), m.TakenAt, m.SubmittedAt, nullableID(m.SubmittedBy), m.Source,
		m.PhotoFileID, nullableID(m.CreatedBy),
	).Scan(&m.ID, &m.CreatedAt)
	if err != nil {
		return wrapErr("create meter reading", err)
	}
	return nil
}

// ListByPeriod implements domain.MeterReadingRepository (oldest first).
func (r *MeterReadings) ListByPeriod(ctx context.Context, userID int64, p domain.Period) ([]*domain.MeterReading, error) {
	return queryAll(ctx, r.pool, "list meter readings", scanMeterReading, sqlMetersByPeriod, userID, p.Date())
}

// Latest implements domain.MeterReadingRepository.
func (r *MeterReadings) Latest(ctx context.Context, userID int64, m domain.MeterType) (*domain.MeterReading, error) {
	reading, err := scanMeterReading(r.pool.QueryRow(ctx, sqlMeterLatest, userID, m))
	if err != nil {
		return nil, wrapErr("latest meter reading", err)
	}
	return reading, nil
}

// MarkSubmitted implements domain.MeterReadingRepository. A period without
// readings is not an error (nothing to stamp).
func (r *MeterReadings) MarkSubmitted(ctx context.Context, userID int64, p domain.Period, at time.Time, by int64) error {
	if _, err := r.pool.Exec(ctx, sqlMetersMarkSubmitted, userID, p.Date(), nowIfZero(at), nullableID(by)); err != nil {
		return wrapErr("mark meter readings submitted", err)
	}
	return nil
}

// HasSubmittedForPeriod implements domain.MeterReadingRepository.
func (r *MeterReadings) HasSubmittedForPeriod(ctx context.Context, userID int64, p domain.Period) (bool, error) {
	return queryExists(ctx, r.pool, "check meter readings submitted", sqlMetersHasSubmitted, userID, p.Date())
}

// History implements domain.MeterReadingRepository: the latest reading of
// each of the last limit periods, newest first. limit <= 0 means 12.
func (r *MeterReadings) History(ctx context.Context, userID int64, m domain.MeterType, limit int) ([]*domain.MeterReading, error) {
	return queryAll(ctx, r.pool, "meter reading history", scanMeterReading, sqlMeterHistory,
		userID, m, limitOrDefault(limit, defaultHistoryLimit))
}
