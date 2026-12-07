package postgres

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Octanium91/home-bot-go/internal/domain"
)

// DeviceSchedules implements domain.DeviceScheduleRepository on the
// device_schedules and device_schedule_runs tables.
type DeviceSchedules struct{ pool *pgxpool.Pool }

const (
	scheduleColumns = `id, home_id, device_id, action, params, kind, spec, conditions, enabled, paused_why, report,
       COALESCE(created_by, 0), created_at, updated_at`

	sqlScheduleCreate = `
INSERT INTO device_schedules (home_id, device_id, action, params, kind, spec, conditions, enabled, paused_why, report,
                              created_by, updated_at)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, NULLIF($11, 0), $12)
RETURNING id, created_at`
	sqlScheduleGet     = `SELECT ` + scheduleColumns + ` FROM device_schedules WHERE home_id = $1 AND id = $2`
	sqlScheduleList    = `SELECT ` + scheduleColumns + ` FROM device_schedules WHERE home_id = $1 ORDER BY device_id, id`
	sqlScheduleEnabled = `SELECT ` + scheduleColumns + ` FROM device_schedules WHERE enabled ORDER BY home_id, id`
	sqlScheduleUpdate  = `
UPDATE device_schedules SET action = $3, params = $4, kind = $5, spec = $6, conditions = $7, enabled = $8,
       paused_why = $9, report = $10, created_by = NULLIF($11, 0), updated_at = $12
WHERE home_id = $1 AND id = $2`
	sqlScheduleDelete = `DELETE FROM device_schedules WHERE home_id = $1 AND id = $2`
	sqlScheduleStop   = `UPDATE device_schedules SET enabled = FALSE, paused_why = $2 WHERE id = $1 AND updated_at = $3`
	sqlScheduleReport = `UPDATE device_schedules SET report = $3 WHERE home_id = $1 AND id = $2`

	sqlRunClaim = `
INSERT INTO device_schedule_runs (schedule_id, due_at, status, at) VALUES ($1, $2, $3, $4)
ON CONFLICT DO NOTHING`
	sqlRunPrune   = `DELETE FROM device_schedule_runs WHERE due_at < $1`
	sqlRunFinish  = `UPDATE device_schedule_runs SET status = $3, text = $4 WHERE schedule_id = $1 AND due_at = $2`
	sqlRunStarted = `
SELECT r.schedule_id, s.home_id, r.due_at, r.status, r.text, r.at
FROM device_schedule_runs r JOIN device_schedules s ON s.id = r.schedule_id
WHERE r.status = 'started' AND r.at < $1`
	sqlRunLast = `
SELECT DISTINCT ON (r.schedule_id) r.schedule_id, s.home_id, r.due_at, r.status, r.text, r.at
FROM device_schedule_runs r JOIN device_schedules s ON s.id = r.schedule_id
WHERE s.home_id = $1
ORDER BY r.schedule_id, r.due_at DESC`
)

func scanSchedule(row rowScanner) (*domain.DeviceSchedule, error) {
	var (
		s                   domain.DeviceSchedule
		params, spec, conds []byte
	)
	if err := row.Scan(&s.ID, &s.HomeID, &s.DeviceID, &s.Action, &params, &s.Kind, &spec, &conds, &s.Enabled,
		&s.PausedWhy, &s.Report, &s.CreatedBy, &s.CreatedAt, &s.UpdatedAt); err != nil {
		return nil, err
	}
	for _, f := range []struct {
		raw []byte
		to  any
	}{{params, &s.Params}, {spec, &s.Spec}, {conds, &s.Conditions}} {
		if err := json.Unmarshal(f.raw, f.to); err != nil {
			return nil, fmt.Errorf("schedule %d: %w", s.ID, err)
		}
	}
	return &s, nil
}

func scheduleArgs(s *domain.DeviceSchedule) (params, spec, conds []byte, err error) {
	p := s.Params
	if p == nil {
		p = map[string]any{}
	}
	c := s.Conditions
	if c == nil {
		c = []domain.ScheduleCondition{}
	}
	if params, err = json.Marshal(p); err == nil {
		if spec, err = json.Marshal(s.Spec); err == nil {
			conds, err = json.Marshal(c)
		}
	}
	if err != nil {
		return nil, nil, nil, fmt.Errorf("postgres: a schedule: %w", err)
	}
	return params, spec, conds, nil
}

// Create implements domain.DeviceScheduleRepository.
func (r *DeviceSchedules) Create(ctx context.Context, s *domain.DeviceSchedule) error {
	params, spec, conds, err := scheduleArgs(s)
	if err != nil {
		return err
	}
	return wrapErr("create schedule", r.pool.QueryRow(ctx, sqlScheduleCreate, s.HomeID, s.DeviceID, s.Action, params,
		s.Kind, spec, conds, s.Enabled, s.PausedWhy, s.Report, s.CreatedBy, s.UpdatedAt).Scan(&s.ID, &s.CreatedAt))
}

// Get implements domain.DeviceScheduleRepository.
func (r *DeviceSchedules) Get(ctx context.Context, homeID, id int64) (*domain.DeviceSchedule, error) {
	s, err := scanSchedule(r.pool.QueryRow(ctx, sqlScheduleGet, homeID, id))
	return s, wrapErr("get schedule", err)
}

// List implements domain.DeviceScheduleRepository.
func (r *DeviceSchedules) List(ctx context.Context, homeID int64) ([]*domain.DeviceSchedule, error) {
	return queryAll(ctx, r.pool, "list schedules", scanSchedule, sqlScheduleList, homeID)
}

// ListEnabled implements domain.DeviceScheduleRepository.
func (r *DeviceSchedules) ListEnabled(ctx context.Context) ([]*domain.DeviceSchedule, error) {
	return queryAll(ctx, r.pool, "list enabled schedules", scanSchedule, sqlScheduleEnabled)
}

// Update implements domain.DeviceScheduleRepository.
func (r *DeviceSchedules) Update(ctx context.Context, s *domain.DeviceSchedule) error {
	params, spec, conds, err := scheduleArgs(s)
	if err != nil {
		return err
	}
	return execAffecting(ctx, r.pool, "update schedule", sqlScheduleUpdate, s.HomeID, s.ID, s.Action, params, s.Kind,
		spec, conds, s.Enabled, s.PausedWhy, s.Report, s.CreatedBy, s.UpdatedAt)
}

// Delete implements domain.DeviceScheduleRepository.
func (r *DeviceSchedules) Delete(ctx context.Context, homeID, id int64) error {
	return execAffecting(ctx, r.pool, "delete schedule", sqlScheduleDelete, homeID, id)
}

// Stop implements domain.DeviceScheduleRepository.
func (r *DeviceSchedules) Stop(ctx context.Context, id int64, why string, updatedAt time.Time) (bool, error) {
	tag, err := r.pool.Exec(ctx, sqlScheduleStop, id, why, updatedAt)
	if err != nil {
		return false, wrapErr("stop schedule", err)
	}
	return tag.RowsAffected() == 1, nil
}

// SetReport implements domain.DeviceScheduleRepository.
func (r *DeviceSchedules) SetReport(ctx context.Context, homeID, id int64, report string) error {
	return execAffecting(ctx, r.pool, "set the report of a schedule", sqlScheduleReport, homeID, id, report)
}

// Claim implements domain.DeviceScheduleRepository.
func (r *DeviceSchedules) Claim(ctx context.Context, scheduleID int64, due time.Time, status string, at time.Time) (bool, error) {
	tag, err := r.pool.Exec(ctx, sqlRunClaim, scheduleID, due, status, at)
	if err != nil {
		return false, wrapErr("claim a run", err)
	}
	return tag.RowsAffected() == 1, nil
}

// Prune implements domain.DeviceScheduleRepository.
func (r *DeviceSchedules) Prune(ctx context.Context, before time.Time) error {
	_, err := r.pool.Exec(ctx, sqlRunPrune, before)
	return wrapErr("prune runs", err)
}

// Finish implements domain.DeviceScheduleRepository.
func (r *DeviceSchedules) Finish(ctx context.Context, scheduleID int64, due time.Time, status, text string) error {
	return execAffecting(ctx, r.pool, "finish a run", sqlRunFinish, scheduleID, due, status, text)
}

func scanRun(row rowScanner) (*domain.ScheduleRun, error) {
	var run domain.ScheduleRun
	err := row.Scan(&run.ScheduleID, &run.HomeID, &run.DueAt, &run.Status, &run.Text, &run.At)
	return &run, err
}

// Started implements domain.DeviceScheduleRepository.
func (r *DeviceSchedules) Started(ctx context.Context, before time.Time) ([]*domain.ScheduleRun, error) {
	return queryAll(ctx, r.pool, "started runs", scanRun, sqlRunStarted, before)
}

// LastRuns implements domain.DeviceScheduleRepository.
func (r *DeviceSchedules) LastRuns(ctx context.Context, homeID int64) (map[int64]*domain.ScheduleRun, error) {
	runs, err := queryAll(ctx, r.pool, "last runs", scanRun, sqlRunLast, homeID)
	if err != nil {
		return nil, err
	}
	out := make(map[int64]*domain.ScheduleRun, len(runs))
	for _, run := range runs {
		out[run.ScheduleID] = run
	}
	return out, nil
}
