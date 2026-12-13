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
// inverter_state (serialised FSM state), inverter_telemetry (down-sampled
// history) and inverter_days (the days of the home) tables.
type InverterStates struct {
	pool *pgxpool.Pool
}

const (
	sqlStateGet = `SELECT state, updated_at FROM inverter_state WHERE inverter_id = $1`

	sqlDischarges = `
SELECT taken_at, battery_soc, battery_power_w, battery_discharge_kwh
  FROM inverter_telemetry
 WHERE inverter_id = $1 AND taken_at >= $2 AND battery_power_w < $3
 ORDER BY taken_at`

	sqlStateSave = `
INSERT INTO inverter_state (inverter_id, state, updated_at)
VALUES ($1, $2, $3)
ON CONFLICT (inverter_id) DO UPDATE
   SET state = EXCLUDED.state, updated_at = EXCLUDED.updated_at`

	// (inverter_id, taken_at) is the primary key: a duplicate sample (same
	// timestamp) is silently dropped instead of failing the poller.
	sqlTelemetryInsert = `
INSERT INTO inverter_telemetry (inverter_id, taken_at, battery_soc, battery_power_w, grid_power_w,
                                load_power_w, pv_power_w, gen_power_w, temp_c, grid_present,
                                grid_voltage_v, grid_frequency_hz, battery_voltage_v, battery_temp_c, inverter_power_w,
                                grid_import_kwh, grid_export_kwh, load_kwh, pv_kwh,
                                battery_charge_kwh, battery_discharge_kwh, grid_voltage_min_v, grid_voltage_max_v)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16, $17, $18, $19, $20, $21, $22, $23)
ON CONFLICT (inverter_id, taken_at) DO NOTHING`

	// sqlRollUpDay folds the history rows of [$2, $3) and the outages of the
	// journal into the summary of the date $4; $5 ends an outage going on.
	// The energy of a counter is its growth since the end of the previous
	// summary (or since the first row of the day when there is none) to the
	// first reading, then what it grew by from one reading to the next: a
	// counter that started anew (another inverter behind the logger, a
	// reset; monitor.acceptEnergy takes it at once or after an hour) counts
	// from where it starts, nothing of the day is lost. An outage runs from
	// a grid_lost to the next grid event, so a missed grid_restored cannot
	// stretch it over the next one; events stamped after $5 (a clock that
	// jumped ahead) are left out.
	sqlRollUpDay = `
WITH day_rows AS (
    SELECT * FROM inverter_telemetry
     WHERE inverter_id = $1 AND taken_at >= $2 AND taken_at < $3
), agg AS (
    SELECT count(*)::int AS samples,
           -- The extremes of every sample of a minute when the row has
           -- them (migration 00025), its last sample otherwise.
           min(COALESCE(grid_voltage_min_v, CASE WHEN grid_present AND grid_voltage_v > 0 THEN grid_voltage_v END)) AS gv_min,
           avg(grid_voltage_v)    FILTER (WHERE grid_present AND grid_voltage_v > 0)    AS gv_avg,
           max(COALESCE(grid_voltage_max_v, CASE WHEN grid_present AND grid_voltage_v > 0 THEN grid_voltage_v END)) AS gv_max,
           min(grid_frequency_hz) FILTER (WHERE grid_present AND grid_frequency_hz > 0) AS gf_min,
           max(grid_frequency_hz) FILTER (WHERE grid_present AND grid_frequency_hz > 0) AS gf_max,
           min(battery_voltage_v) FILTER (WHERE battery_voltage_v > 0)                  AS bv_min,
           max(battery_voltage_v) FILTER (WHERE battery_voltage_v > 0)                  AS bv_max,
           -- A battery whose BMS has not answered yet reads -100 °C.
           min(battery_temp_c) FILTER (WHERE battery_temp_c > -40) AS bt_min,
           max(battery_temp_c) FILTER (WHERE battery_temp_c > -40) AS bt_max,
           (array_agg(grid_import_kwh ORDER BY taken_at) FILTER (WHERE grid_import_kwh IS NOT NULL))[1] AS gi_first,
           (array_agg(grid_import_kwh ORDER BY taken_at DESC) FILTER (WHERE grid_import_kwh IS NOT NULL))[1] AS gi_last,
           (array_agg(grid_export_kwh ORDER BY taken_at) FILTER (WHERE grid_export_kwh IS NOT NULL))[1] AS ge_first,
           (array_agg(grid_export_kwh ORDER BY taken_at DESC) FILTER (WHERE grid_export_kwh IS NOT NULL))[1] AS ge_last,
           (array_agg(load_kwh ORDER BY taken_at) FILTER (WHERE load_kwh IS NOT NULL))[1] AS ld_first,
           (array_agg(load_kwh ORDER BY taken_at DESC) FILTER (WHERE load_kwh IS NOT NULL))[1] AS ld_last,
           (array_agg(pv_kwh ORDER BY taken_at) FILTER (WHERE pv_kwh IS NOT NULL))[1] AS pv_first,
           (array_agg(pv_kwh ORDER BY taken_at DESC) FILTER (WHERE pv_kwh IS NOT NULL))[1] AS pv_last,
           (array_agg(battery_charge_kwh ORDER BY taken_at) FILTER (WHERE battery_charge_kwh IS NOT NULL))[1] AS bc_first,
           (array_agg(battery_charge_kwh ORDER BY taken_at DESC) FILTER (WHERE battery_charge_kwh IS NOT NULL))[1] AS bc_last,
           (array_agg(battery_discharge_kwh ORDER BY taken_at) FILTER (WHERE battery_discharge_kwh IS NOT NULL))[1] AS bd_first,
           (array_agg(battery_discharge_kwh ORDER BY taken_at DESC) FILTER (WHERE battery_discharge_kwh IS NOT NULL))[1] AS bd_last
      FROM day_rows
), counter_rows AS (
    SELECT c.name, c.v, d.taken_at
      FROM day_rows d
     CROSS JOIN LATERAL (VALUES ('gi', d.grid_import_kwh), ('ge', d.grid_export_kwh), ('ld', d.load_kwh),
                                ('pv', d.pv_kwh), ('bc', d.battery_charge_kwh), ('bd', d.battery_discharge_kwh)) AS c(name, v)
     WHERE c.v IS NOT NULL
), counter_steps AS (
    -- What each counter grew by from one reading to the next: a reading
    -- below the one before is a counter that started anew (another
    -- inverter, a reset), whose growth counts from there.
    SELECT name, GREATEST(v - lag(v) OVER (PARTITION BY name ORDER BY taken_at), 0) AS step
      FROM counter_rows
), grown AS (
    SELECT COALESCE(sum(step) FILTER (WHERE name = 'gi'), 0) AS gi,
           COALESCE(sum(step) FILTER (WHERE name = 'ge'), 0) AS ge,
           COALESCE(sum(step) FILTER (WHERE name = 'ld'), 0) AS ld,
           COALESCE(sum(step) FILTER (WHERE name = 'pv'), 0) AS pv,
           COALESCE(sum(step) FILTER (WHERE name = 'bc'), 0) AS bc,
           COALESCE(sum(step) FILTER (WHERE name = 'bd'), 0) AS bd
      FROM counter_steps
), prev AS (
    SELECT * FROM inverter_days
     WHERE inverter_id = $1 AND day < $4::date
     ORDER BY day DESC
     LIMIT 1
), grid_events AS (
    SELECT type, occurred_at, lead(occurred_at) OVER (ORDER BY occurred_at, id) AS next_at
      FROM event_log
     WHERE inverter_id = $1 AND category = 'inverter' AND type IN ('grid_lost', 'grid_restored')
       AND occurred_at <= $5
), lost AS (
    SELECT occurred_at AS began, COALESCE(next_at, $5) AS ended
      FROM grid_events
     WHERE type = 'grid_lost'
), off_grid AS (
    SELECT (count(*) FILTER (WHERE began >= $2))::int AS outages,
           COALESCE(sum(EXTRACT(EPOCH FROM LEAST(ended, $3) - GREATEST(began, $2))), 0) AS off_secs,
           max(EXTRACT(EPOCH FROM ended - began)) FILTER (WHERE began >= $2) AS longest_secs
      FROM lost
     WHERE began < $3 AND ended > $2
), voltage AS (
    SELECT count(*)::int AS episodes
      FROM event_log
     WHERE inverter_id = $1 AND category = 'inverter' AND type = 'grid_voltage'
       AND occurred_at >= $2 AND occurred_at < $3 AND occurred_at <= $5
)
INSERT INTO inverter_days (inverter_id, day, samples,
       grid_import_kwh, grid_export_kwh, load_kwh, pv_kwh, battery_charge_kwh, battery_discharge_kwh,
       grid_import_total_kwh, grid_export_total_kwh, load_total_kwh, pv_total_kwh,
       battery_charge_total_kwh, battery_discharge_total_kwh,
       outages, off_grid_minutes, longest_outage_minutes,
       grid_voltage_min, grid_voltage_avg, grid_voltage_max, grid_frequency_min, grid_frequency_max,
       battery_voltage_min, battery_voltage_max, battery_temp_min, battery_temp_max, voltage_episodes, updated_at)
SELECT $1, $4::date, a.samples,
       CASE WHEN a.gi_last IS NOT NULL THEN round((GREATEST(a.gi_first - COALESCE(p.grid_import_total_kwh, a.gi_first), 0) + g.gi)::numeric, 1)::float8 END,
       CASE WHEN a.ge_last IS NOT NULL THEN round((GREATEST(a.ge_first - COALESCE(p.grid_export_total_kwh, a.ge_first), 0) + g.ge)::numeric, 1)::float8 END,
       CASE WHEN a.ld_last IS NOT NULL THEN round((GREATEST(a.ld_first - COALESCE(p.load_total_kwh, a.ld_first), 0) + g.ld)::numeric, 1)::float8 END,
       CASE WHEN a.pv_last IS NOT NULL THEN round((GREATEST(a.pv_first - COALESCE(p.pv_total_kwh, a.pv_first), 0) + g.pv)::numeric, 1)::float8 END,
       CASE WHEN a.bc_last IS NOT NULL THEN round((GREATEST(a.bc_first - COALESCE(p.battery_charge_total_kwh, a.bc_first), 0) + g.bc)::numeric, 1)::float8 END,
       CASE WHEN a.bd_last IS NOT NULL THEN round((GREATEST(a.bd_first - COALESCE(p.battery_discharge_total_kwh, a.bd_first), 0) + g.bd)::numeric, 1)::float8 END,
       COALESCE(a.gi_last, p.grid_import_total_kwh), COALESCE(a.ge_last, p.grid_export_total_kwh),
       COALESCE(a.ld_last, p.load_total_kwh), COALESCE(a.pv_last, p.pv_total_kwh),
       COALESCE(a.bc_last, p.battery_charge_total_kwh), COALESCE(a.bd_last, p.battery_discharge_total_kwh),
       o.outages, round(o.off_secs / 60)::int, round(o.longest_secs / 60)::int,
       a.gv_min, a.gv_avg, a.gv_max, a.gf_min, a.gf_max, a.bv_min, a.bv_max, a.bt_min, a.bt_max, v.episodes, $5
  FROM agg a
 CROSS JOIN off_grid o
 CROSS JOIN voltage v
 CROSS JOIN grown g
  LEFT JOIN prev p ON TRUE
 WHERE a.samples > 0
ON CONFLICT (inverter_id, day) DO UPDATE SET
       samples = EXCLUDED.samples,
       grid_import_kwh = EXCLUDED.grid_import_kwh, grid_export_kwh = EXCLUDED.grid_export_kwh,
       load_kwh = EXCLUDED.load_kwh, pv_kwh = EXCLUDED.pv_kwh,
       battery_charge_kwh = EXCLUDED.battery_charge_kwh, battery_discharge_kwh = EXCLUDED.battery_discharge_kwh,
       grid_import_total_kwh = EXCLUDED.grid_import_total_kwh, grid_export_total_kwh = EXCLUDED.grid_export_total_kwh,
       load_total_kwh = EXCLUDED.load_total_kwh, pv_total_kwh = EXCLUDED.pv_total_kwh,
       battery_charge_total_kwh = EXCLUDED.battery_charge_total_kwh,
       battery_discharge_total_kwh = EXCLUDED.battery_discharge_total_kwh,
       outages = EXCLUDED.outages, off_grid_minutes = EXCLUDED.off_grid_minutes,
       longest_outage_minutes = EXCLUDED.longest_outage_minutes,
       grid_voltage_min = EXCLUDED.grid_voltage_min, grid_voltage_avg = EXCLUDED.grid_voltage_avg,
       grid_voltage_max = EXCLUDED.grid_voltage_max,
       grid_frequency_min = EXCLUDED.grid_frequency_min, grid_frequency_max = EXCLUDED.grid_frequency_max,
       battery_voltage_min = EXCLUDED.battery_voltage_min, battery_voltage_max = EXCLUDED.battery_voltage_max,
       battery_temp_min = EXCLUDED.battery_temp_min, battery_temp_max = EXCLUDED.battery_temp_max,
       voltage_episodes = EXCLUDED.voltage_episodes,
       updated_at = EXCLUDED.updated_at`

	// sqlGridOutages lists the outages that began in [$2, $3) as sqlRollUpDay
	// counts them: from a grid_lost to the next grid event (or $4 while none
	// came), the events stamped after $4 left out. The events give the
	// charge when the grid went and came back, the history rows within the
	// outage the lowest charge and the load of the house.
	sqlGridOutages = `
WITH grid_events AS (
    SELECT type, occurred_at, details,
           lead(occurred_at) OVER w AS next_at, lead(type) OVER w AS next_type, lead(details) OVER w AS next_details
      FROM event_log
     WHERE inverter_id = $1 AND category = 'inverter' AND type IN ('grid_lost', 'grid_restored')
       AND occurred_at <= $4
    WINDOW w AS (ORDER BY occurred_at, id)
), lost AS (
    SELECT occurred_at AS began, COALESCE(next_at, $4) AS ended, next_at IS NULL AS ongoing,
           COALESCE(next_type = 'grid_restored', FALSE) AS restored,
           round((details->>'soc')::numeric)::int AS soc_start,
           CASE WHEN next_type = 'grid_restored' THEN round((next_details->>'soc')::numeric)::int END AS soc_end
      FROM grid_events
     WHERE type = 'grid_lost' AND occurred_at >= $2 AND occurred_at < $3
)
SELECT l.began, l.ended, l.ongoing, l.restored, l.soc_start, l.soc_end,
       h.samples, h.soc_min, h.load_avg, h.load_max, vb.v, va.v
  FROM lost l
  LEFT JOIN LATERAL (
       SELECT grid_voltage_v AS v FROM inverter_telemetry
        WHERE inverter_id = $1 AND grid_present AND grid_voltage_v > 0
          AND taken_at < l.began AND taken_at >= l.began - interval '5 minutes'
        ORDER BY taken_at DESC LIMIT 1) vb ON TRUE
  LEFT JOIN LATERAL (
       SELECT grid_voltage_v AS v FROM inverter_telemetry
        WHERE inverter_id = $1 AND grid_present AND grid_voltage_v > 0 AND l.restored
          AND taken_at > l.ended AND taken_at <= l.ended + interval '5 minutes'
        ORDER BY taken_at LIMIT 1) va ON TRUE
 CROSS JOIN LATERAL (
       SELECT count(*)::int AS samples, min(battery_soc)::int AS soc_min,
              round(avg(load_power_w))::int AS load_avg, max(load_power_w) AS load_max
         FROM inverter_telemetry
        WHERE inverter_id = $1 AND taken_at >= l.began AND taken_at <= l.ended) h
 ORDER BY l.began`

	// sqlVoltageRows are the minutes of the history in [$2, $3), within
	// the local times $5..$6 of the zone $4 when given (through midnight
	// when $6 is earlier): the voltage with the grid, and its extremes of
	// the minute (the last sample for the rows before migration 00025),
	// as sqlRollUpDay takes them.
	sqlVoltageRows = `
WITH r AS (
    SELECT taken_at, taken_at AT TIME ZONE $4 AS local,
           grid_present AND grid_voltage_v > 0 AS on_grid,
           CASE WHEN grid_present AND grid_voltage_v > 0 THEN grid_voltage_v END AS v,
           COALESCE(grid_voltage_min_v, CASE WHEN grid_present AND grid_voltage_v > 0 THEN grid_voltage_v END) AS lo,
           COALESCE(grid_voltage_max_v, CASE WHEN grid_present AND grid_voltage_v > 0 THEN grid_voltage_v END) AS hi,
           grid_voltage_min_v IS NOT NULL AS ext
      FROM inverter_telemetry
     WHERE inverter_id = $1 AND taken_at >= $2 AND taken_at < $3
       AND ($5::text IS NULL OR CASE WHEN $5::text::time <= $6::text::time
            THEN (taken_at AT TIME ZONE $4)::time >= $5::text::time AND (taken_at AT TIME ZONE $4)::time < $6::text::time
            ELSE (taken_at AT TIME ZONE $4)::time >= $5::text::time OR (taken_at AT TIME ZONE $4)::time < $6::text::time END)
)
SELECT %s AS k, count(DISTINCT local::date)::int, count(*)::int, (count(*) FILTER (WHERE on_grid))::int,
       (count(*) FILTER (WHERE ext))::int,
       min(lo), avg(v), max(hi),
       (count(*) FILTER (WHERE lo < $7))::int, (count(*) FILTER (WHERE hi > $8))::int,
       (array_agg(taken_at ORDER BY lo) FILTER (WHERE lo IS NOT NULL))[1],
       (array_agg(taken_at ORDER BY hi DESC) FILTER (WHERE hi IS NOT NULL))[1]
  FROM r
 GROUP BY 1
 ORDER BY 1`

	sqlDays = `
SELECT inverter_id, day, samples,
       grid_import_kwh, grid_export_kwh, load_kwh, pv_kwh, battery_charge_kwh, battery_discharge_kwh,
       grid_import_total_kwh, grid_export_total_kwh, load_total_kwh, pv_total_kwh,
       battery_charge_total_kwh, battery_discharge_total_kwh,
       outages, off_grid_minutes, COALESCE(longest_outage_minutes, 0),
       grid_voltage_min, grid_voltage_avg, grid_voltage_max, grid_frequency_min, grid_frequency_max,
       battery_voltage_min, battery_voltage_max, battery_temp_min, battery_temp_max, voltage_episodes, updated_at
  FROM inverter_days
 WHERE inverter_id = $1 AND day BETWEEN $2::date AND $3::date
 ORDER BY day`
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
	args := []any{
		inverterID, nowIfZero(t.TakenAt), t.BatterySOC, t.BatteryPowerW, t.GridPowerW,
		t.LoadPowerW, t.PVPowerW, t.GenPowerW, t.TempC, t.GridPresent,
		t.GridVoltage, t.GridFrequencyHz, t.BatteryVoltage, t.BatteryTempC, t.InverterPowerW,
	}
	for _, c := range domain.EnergyCounters {
		if v, ok := t.Energy[c]; ok {
			args = append(args, v)
		} else {
			args = append(args, nil)
		}
	}
	args = append(args, positiveOrNil(t.GridVoltageMin), positiveOrNil(t.GridVoltageMax))
	if _, err := r.pool.Exec(ctx, sqlTelemetryInsert, args...); err != nil {
		return wrapErr("save inverter telemetry", err)
	}
	return nil
}

// RollUpDay implements domain.InverterStateRepository.
func (r *InverterStates) RollUpDay(ctx context.Context, inverterID int64, from, to, now time.Time) error {
	if _, err := r.pool.Exec(ctx, sqlRollUpDay, inverterID, from, to, from.Format(time.DateOnly), now); err != nil {
		return wrapErr("roll up an inverter day", err)
	}
	return nil
}

// Discharges implements domain.InverterStateRepository.
func (r *InverterStates) Discharges(ctx context.Context, inverterID int64, since time.Time, belowW int) ([]domain.BatterySample, error) {
	scan := func(row rowScanner) (domain.BatterySample, error) {
		var (
			s       domain.BatterySample
			counter *float64
		)
		if err := row.Scan(&s.At, &s.SOC, &s.PowerW, &counter); err != nil {
			return s, err
		}
		if counter != nil {
			s.DischargeKWh, s.HasCounter = *counter, true
		}
		return s, nil
	}
	return queryAll(ctx, r.pool, "battery discharges", scan, sqlDischarges, inverterID, since, belowW)
}

// Days implements domain.InverterStateRepository.
func (r *InverterStates) Days(ctx context.Context, inverterID int64, since, until time.Time) ([]*domain.InverterDay, error) {
	return queryAll(ctx, r.pool, "list inverter days", scanInverterDay, sqlDays,
		inverterID, since.Format(time.DateOnly), until.Format(time.DateOnly))
}

// GridOutages implements domain.InverterStateRepository.
func (r *InverterStates) GridOutages(ctx context.Context, inverterID int64, from, to, now time.Time) ([]*domain.GridOutage, error) {
	scan := func(row rowScanner) (*domain.GridOutage, error) {
		o := domain.GridOutage{InverterID: inverterID}
		err := row.Scan(&o.Began, &o.Ended, &o.Ongoing, &o.Restored, &o.SOCStart, &o.SOCEnd,
			&o.Samples, &o.SOCMin, &o.LoadAvgW, &o.LoadMaxW, &o.VoltageBefore, &o.VoltageAfter)
		if err != nil {
			return nil, err
		}
		return &o, nil
	}
	return queryAll(ctx, r.pool, "list grid outages", scan, sqlGridOutages, inverterID, from, to, now)
}

// VoltageBuckets groups the grid's voltage of the minute history as q asks.
func (r *InverterStates) VoltageBuckets(ctx context.Context, inverterID int64, q domain.VoltageQuery) ([]*domain.VoltageBucket, error) {
	var clockFrom, clockTo *string
	if q.ClockFrom != "" && q.ClockTo != "" {
		clockFrom, clockTo = &q.ClockFrom, &q.ClockTo
	}
	args := []any{inverterID, q.From, q.To, q.Zone, clockFrom, clockTo, q.Low, q.High}
	var key string
	switch q.By {
	case "time":
		if q.Step < time.Minute {
			return nil, fmt.Errorf("voltage buckets: step %v is under a minute", q.Step)
		}
		key = "date_bin(make_interval(secs => $9), taken_at, $2)"
		args = append(args, q.Step.Seconds())
	case "day":
		key = "local::date"
	case "hour":
		key = "extract(hour FROM local)::int"
	default:
		return nil, fmt.Errorf("voltage buckets: unknown grouping %q", q.By)
	}
	scan := func(row rowScanner) (*domain.VoltageBucket, error) {
		var b domain.VoltageBucket
		var k any = &b.Start
		if q.By == "hour" {
			k = &b.Hour
		}
		err := row.Scan(k, &b.Days, &b.Rows, &b.GridRows, &b.WithExtremes, &b.Min, &b.Avg, &b.Max,
			&b.Below, &b.Above, &b.MinAt, &b.MaxAt)
		if err != nil {
			return nil, err
		}
		return &b, nil
	}
	return queryAll(ctx, r.pool, "group grid voltage", scan, fmt.Sprintf(sqlVoltageRows, key), args...)
}

// scanInverterDay reads one inverter_days row in sqlDays order.
func scanInverterDay(row rowScanner) (*domain.InverterDay, error) {
	var (
		d              domain.InverterDay
		energy, totals [6]*float64
	)
	err := row.Scan(&d.InverterID, &d.Day, &d.Samples,
		&energy[0], &energy[1], &energy[2], &energy[3], &energy[4], &energy[5],
		&totals[0], &totals[1], &totals[2], &totals[3], &totals[4], &totals[5],
		&d.Outages, &d.OffGridMinutes, &d.LongestOutageMinutes,
		&d.GridVoltageMin, &d.GridVoltageAvg, &d.GridVoltageMax, &d.GridFrequencyMin, &d.GridFrequencyMax,
		&d.BatteryVoltageMin, &d.BatteryVoltageMax, &d.BatteryTempMin, &d.BatteryTempMax, &d.VoltageEpisodes, &d.UpdatedAt)
	if err != nil {
		return nil, err
	}
	d.Energy, d.Totals = counterMap(energy), counterMap(totals)
	return &d, nil
}

// counterMap names the values of the six counter columns (in
// domain.EnergyCounters order), leaving out the NULL ones.
func counterMap(vals [6]*float64) map[domain.EnergyCounter]float64 {
	out := make(map[domain.EnergyCounter]float64, len(vals))
	for i, c := range domain.EnergyCounters {
		if vals[i] != nil {
			out[c] = *vals[i]
		}
	}
	return out
}

// positiveOrNil stores 0 (unknown) as NULL.
func positiveOrNil(v float64) any {
	if v > 0 {
		return v
	}
	return nil
}
