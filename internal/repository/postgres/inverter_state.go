package postgres

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Octanium91/home-bot-go/internal/domain"
)

// InverterStates implements domain.InverterStateRepository on the
// inverter_state (serialised FSM state) and inverter_telemetry (down-sampled
// history) tables.
type InverterStates struct {
	pool *pgxpool.Pool
}

const (
	sqlStateGet = `SELECT state, updated_at FROM inverter_state WHERE inverter_id = $1`

	sqlStateSave = `
INSERT INTO inverter_state (inverter_id, state, updated_at)
VALUES ($1, $2, $3)
ON CONFLICT (inverter_id) DO UPDATE
   SET state = EXCLUDED.state, updated_at = EXCLUDED.updated_at`

	// (inverter_id, taken_at) is the primary key: a duplicate sample (same
	// timestamp) is silently dropped instead of failing the poller.
	sqlTelemetryInsert = `
INSERT INTO inverter_telemetry (inverter_id, taken_at, battery_soc, battery_power_w, grid_power_w,
                                load_power_w, pv_power_w, gen_power_w, temp_c, grid_present)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10)
ON CONFLICT (inverter_id, taken_at) DO NOTHING`
)

// encodeState serialises the whole FSM state (including the *Since timers
// and the last sample) as the JSONB document stored in inverter_state.state.
func encodeState(s *domain.InverterState) ([]byte, error) {
	raw, err := json.Marshal(s)
	if err != nil {
		return nil, fmt.Errorf("encode inverter state: %w", err)
	}
	return raw, nil
}

// decodeState restores a state document. The key column and updated_at are
// authoritative over whatever the document carries for them.
func decodeState(raw []byte, inverterID int64, updatedAt time.Time) (*domain.InverterState, error) {
	var s domain.InverterState
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &s); err != nil {
			return nil, fmt.Errorf("decode inverter state: %w", err)
		}
	}
	s.InverterID = inverterID
	s.UpdatedAt = updatedAt
	return &s, nil
}

// Get implements domain.InverterStateRepository; it returns
// domain.ErrNotFound before the first Save.
func (r *InverterStates) Get(ctx context.Context, inverterID int64) (*domain.InverterState, error) {
	const op = "get inverter state"
	var (
		raw       []byte
		updatedAt time.Time
	)
	if err := r.pool.QueryRow(ctx, sqlStateGet, inverterID).Scan(&raw, &updatedAt); err != nil {
		return nil, wrapErr(op, err)
	}
	s, err := decodeState(raw, inverterID, updatedAt)
	if err != nil {
		return nil, wrapErr(op, err)
	}
	return s, nil
}

// Save implements domain.InverterStateRepository (insert or replace). A zero
// s.UpdatedAt is set to now before the document is written so the JSON and
// the updated_at column agree.
func (r *InverterStates) Save(ctx context.Context, s *domain.InverterState) error {
	const op = "save inverter state"
	s.UpdatedAt = nowIfZero(s.UpdatedAt)
	raw, err := encodeState(s)
	if err != nil {
		return wrapErr(op, err)
	}
	if _, err := r.pool.Exec(ctx, sqlStateSave, s.InverterID, raw, s.UpdatedAt); err != nil {
		return wrapErr(op, err)
	}
	return nil
}

// SaveTelemetry implements domain.InverterStateRepository by appending one
// history row; a zero TakenAt is stamped with the current time.
func (r *InverterStates) SaveTelemetry(ctx context.Context, inverterID int64, t *domain.Telemetry) error {
	_, err := r.pool.Exec(ctx, sqlTelemetryInsert,
		inverterID, nowIfZero(t.TakenAt), t.BatterySOC, t.BatteryPowerW, t.GridPowerW,
		t.LoadPowerW, t.PVPowerW, t.GenPowerW, t.TempC, t.GridPresent,
	)
	if err != nil {
		return wrapErr("save inverter telemetry", err)
	}
	return nil
}
