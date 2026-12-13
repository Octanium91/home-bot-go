package postgres

import (
	"context"
	"sort"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Octanium91/home-bot-go/internal/domain"
)

// Inverters implements domain.InverterRepository on the inverters and
// inverter_alerts tables.
type Inverters struct {
	pool *pgxpool.Pool
}

// Column defaults mirrored from the inverters table for fields a caller may
// leave at their zero value (which would violate the CHECK constraints or
// mean nothing useful).
const (
	defaultInverterName  = "Inverter"
	defaultUnitID        = 1
	defaultBatteryLowPct = 30
	defaultOverheatTempC = 65.0
	// defaultRecentEvents is the ListRecent page size when limit <= 0.
	defaultRecentEvents = 20
)

// inverterColumns is the column list every inverter query selects, in
// scanInverter order. overheat_temp_c is DOUBLE PRECISION (migration 00001,
// so a user-typed 70.3 reads back as 70.3); the ::float8 cast is kept so
// that a database created from the earlier REAL definition of the column
// still scans straight into float64.
const inverterColumns = `id, user_id, name, model, serial, host, port, protocol, logger_serial, unit_id,
       rated_power_w, rated_power_source, battery_low_pct, overheat_temp_c::float8, enabled, mode,
       grid_trace, created_at, updated_at, last_seen_at`

const (
	sqlInverterInsert = `
INSERT INTO inverters (user_id, name, model, serial, host, port, protocol, logger_serial, unit_id,
                       rated_power_w, rated_power_source, battery_low_pct, overheat_temp_c, enabled, mode, grid_trace)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16)
RETURNING id, created_at, updated_at`

	sqlInverterUpdate = `
UPDATE inverters
   SET name = $2, model = $3, serial = $4, host = $5, port = $6, protocol = $7, logger_serial = $8,
       unit_id = $9, rated_power_w = $10, rated_power_source = $11, battery_low_pct = $12,
       overheat_temp_c = $13, enabled = $14, mode = $15, grid_trace = $16, updated_at = now()
 WHERE id = $1
RETURNING updated_at`

	sqlInverterByID = `SELECT ` + inverterColumns + ` FROM inverters WHERE id = $1`

	sqlInvertersByUser = `SELECT ` + inverterColumns + ` FROM inverters WHERE user_id = $1 ORDER BY id`

	sqlInvertersEnabled = `SELECT ` + inverterColumns + ` FROM inverters WHERE enabled ORDER BY id`

	sqlInverterDelete = `DELETE FROM inverters WHERE user_id = $1 AND id = $2`

	sqlInverterTouch = `UPDATE inverters SET last_seen_at = $2 WHERE id = $1`

	sqlAlertsByInverter = `SELECT event, enabled FROM inverter_alerts WHERE inverter_id = $1`

	// Both upserts share the same conflict clause; the many-row variant
	// expands parallel arrays with unnest so one round trip stores a whole
	// toggle map.
	sqlAlertUpsert = `
INSERT INTO inverter_alerts (inverter_id, event, enabled)
VALUES ($1, $2, $3)
ON CONFLICT (inverter_id, event) DO UPDATE SET enabled = EXCLUDED.enabled`

	sqlAlertsUpsertMany = `
INSERT INTO inverter_alerts (inverter_id, event, enabled)
SELECT $1::bigint, t.event, t.enabled
  FROM unnest($2::text[], $3::boolean[]) AS t(event, enabled)
ON CONFLICT (inverter_id, event) DO UPDATE SET enabled = EXCLUDED.enabled`
)

// applyInverterDefaults fills zero-valued fields with the table defaults so
// a freshly discovered device can be stored with only host / protocol set.
func applyInverterDefaults(inv *domain.Inverter) {
	if inv.Name == "" {
		inv.Name = defaultInverterName
	}
	if inv.Port == 0 {
		inv.Port = inv.Protocol.DefaultPort()
	}
	if inv.UnitID == 0 {
		inv.UnitID = defaultUnitID
	}
	if inv.BatteryLowPct == 0 {
		inv.BatteryLowPct = defaultBatteryLowPct
	}
	if inv.OverheatTempC == 0 {
		inv.OverheatTempC = defaultOverheatTempC
	}
	if inv.Mode == "" {
		inv.Mode = domain.ModeAuto
	}
}

// inverterArgs returns the insert / update parameters ($2..$16 of the
// statements above) with the Go types mapped onto the column types:
// uint32 logger serial -> BIGINT, uint8 unit id -> SMALLINT.
func inverterArgs(inv *domain.Inverter) []any {
	return []any{
		inv.Name, inv.Model, inv.Serial, inv.Host, inv.Port, inv.Protocol,
		int64(inv.LoggerSerial), int16(inv.UnitID),
		inv.RatedPowerW, inv.RatedPowerSource, inv.BatteryLowPct, inv.OverheatTempC, inv.Enabled, inv.Mode,
		inv.GridTrace,
	}
}

// scanInverter reads one inverters row in inverterColumns order.
func scanInverter(r rowScanner) (*domain.Inverter, error) {
	var (
		inv          domain.Inverter
		loggerSerial int64
		unitID       int16
	)
	err := r.Scan(&inv.ID, &inv.UserID, &inv.Name, &inv.Model, &inv.Serial, &inv.Host, &inv.Port, &inv.Protocol,
		&loggerSerial, &unitID, &inv.RatedPowerW, &inv.RatedPowerSource, &inv.BatteryLowPct, &inv.OverheatTempC,
		&inv.Enabled, &inv.Mode, &inv.GridTrace, &inv.CreatedAt, &inv.UpdatedAt, &inv.LastSeenAt)
	if err != nil {
		return nil, err
	}
	inv.LoggerSerial = uint32(loggerSerial)
	inv.UnitID = uint8(unitID)
	return &inv, nil
}

// Create implements domain.InverterRepository. The inverter row and its
// alert toggles (every domain.AllEvents entry enabled) are written in one
// transaction; inv.ID / CreatedAt / UpdatedAt are set only on success.
func (r *Inverters) Create(ctx context.Context, inv *domain.Inverter) error {
	const op = "create inverter"
	applyInverterDefaults(inv)

	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return wrapErr(op, err)
	}
	// Rollback after a successful Commit is a harmless no-op.
	defer func() { _ = tx.Rollback(ctx) }()

	var (
		id                   int64
		createdAt, updatedAt time.Time
	)
	args := append([]any{inv.UserID}, inverterArgs(inv)...)
	if err := tx.QueryRow(ctx, sqlInverterInsert, args...).Scan(&id, &createdAt, &updatedAt); err != nil {
		return wrapErr(op, err)
	}
	if err := upsertAlerts(ctx, tx, op, id, domain.DefaultAlertSettings()); err != nil {
		return err
	}
	if err := tx.Commit(ctx); err != nil {
		return wrapErr(op, err)
	}
	inv.ID, inv.CreatedAt, inv.UpdatedAt = id, createdAt, updatedAt
	return nil
}

// Update implements domain.InverterRepository; it returns domain.ErrNotFound
// for an unknown id and refreshes inv.UpdatedAt.
func (r *Inverters) Update(ctx context.Context, inv *domain.Inverter) error {
	applyInverterDefaults(inv)
	args := append([]any{inv.ID}, inverterArgs(inv)...)
	if err := r.pool.QueryRow(ctx, sqlInverterUpdate, args...).Scan(&inv.UpdatedAt); err != nil {
		return wrapErr("update inverter", err)
	}
	return nil
}

// Get implements domain.InverterRepository.
func (r *Inverters) Get(ctx context.Context, id int64) (*domain.Inverter, error) {
	inv, err := scanInverter(r.pool.QueryRow(ctx, sqlInverterByID, id))
	if err != nil {
		return nil, wrapErr("get inverter", err)
	}
	return inv, nil
}

// ListByUser implements domain.InverterRepository (ordered by id).
func (r *Inverters) ListByUser(ctx context.Context, userID int64) ([]*domain.Inverter, error) {
	return queryAll(ctx, r.pool, "list inverters", scanInverter, sqlInvertersByUser, userID)
}

// ListEnabled implements domain.InverterRepository (all users, ordered by id).
func (r *Inverters) ListEnabled(ctx context.Context) ([]*domain.Inverter, error) {
	return queryAll(ctx, r.pool, "list enabled inverters", scanInverter, sqlInvertersEnabled)
}

// Delete implements domain.InverterRepository. Alerts, state, events and
// telemetry cascade; a foreign user's inverter reports domain.ErrNotFound.
func (r *Inverters) Delete(ctx context.Context, userID, inverterID int64) error {
	return execAffecting(ctx, r.pool, "delete inverter", sqlInverterDelete, userID, inverterID)
}

// TouchLastSeen implements domain.InverterRepository.
func (r *Inverters) TouchLastSeen(ctx context.Context, inverterID int64, at time.Time) error {
	return execAffecting(ctx, r.pool, "touch inverter last seen", sqlInverterTouch, inverterID, nowIfZero(at))
}

// alertRow is one inverter_alerts row.
type alertRow struct {
	event   domain.EventType
	enabled bool
}

// scanAlertRow reads one inverter_alerts row.
func scanAlertRow(r rowScanner) (alertRow, error) {
	var a alertRow
	if err := r.Scan(&a.event, &a.enabled); err != nil {
		return alertRow{}, err
	}
	return a, nil
}

// GetAlerts implements domain.InverterRepository. The result always contains
// every domain.AllEvents entry: events without a row default to enabled.
func (r *Inverters) GetAlerts(ctx context.Context, inverterID int64) (map[domain.EventType]bool, error) {
	rows, err := queryAll(ctx, r.pool, "get inverter alerts", scanAlertRow, sqlAlertsByInverter, inverterID)
	if err != nil {
		return nil, err
	}
	m := domain.DefaultAlertSettings()
	for _, a := range rows {
		m[a.event] = a.enabled
	}
	return m, nil
}

// SetAlert implements domain.InverterRepository. An unknown inverter id
// violates the foreign key and is reported as domain.ErrNotFound.
func (r *Inverters) SetAlert(ctx context.Context, inverterID int64, e domain.EventType, enabled bool) error {
	if _, err := r.pool.Exec(ctx, sqlAlertUpsert, inverterID, e, enabled); err != nil {
		return wrapErr("set inverter alert", err)
	}
	return nil
}

// SetAlerts implements domain.InverterRepository: every entry of m is
// upserted in one statement. An empty map is a no-op.
func (r *Inverters) SetAlerts(ctx context.Context, inverterID int64, m map[domain.EventType]bool) error {
	return upsertAlerts(ctx, r.pool, "set inverter alerts", inverterID, m)
}

// alertArrays splits the toggle map into the parallel arrays consumed by
// sqlAlertsUpsertMany, sorted by event name so the statement is
// deterministic (which keeps tests and query logs readable).
func alertArrays(m map[domain.EventType]bool) (events []string, enabled []bool) {
	events = make([]string, 0, len(m))
	for e := range m {
		events = append(events, string(e))
	}
	sort.Strings(events)
	enabled = make([]bool, len(events))
	for i, e := range events {
		enabled[i] = m[domain.EventType(e)]
	}
	return events, enabled
}

// upsertAlerts stores m for the inverter using q (pool or transaction).
func upsertAlerts(ctx context.Context, q querier, op string, inverterID int64, m map[domain.EventType]bool) error {
	if len(m) == 0 {
		return nil
	}
	events, enabled := alertArrays(m)
	if _, err := q.Exec(ctx, sqlAlertsUpsertMany, inverterID, events, enabled); err != nil {
		return wrapErr(op, err)
	}
	return nil
}
