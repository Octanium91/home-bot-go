// Package postgres implements every repository interface declared in
// internal/domain on top of PostgreSQL using pgx v5 and pgxpool.
//
// Layout: one file per repository (users.go, locations.go, settings.go,
// dialog.go, payments.go, meters.go, reminders.go, inverters.go,
// inverter_state.go, inverter_events.go). Each file keeps its SQL in
// constants right next to the methods that run it. db.go holds the
// connection / migration entry points used by internal/app and the helpers
// shared by all repositories.
//
// # Conventions
//
//   - A missing row is reported as a wrapped domain.ErrNotFound. A violated
//     CHECK or UNIQUE constraint and a numeric value that does not fit its
//     column (SQLSTATE 22003) become domain.ErrValidation, a foreign-key
//     violation (parent user / inverter gone) becomes domain.ErrNotFound.
//     Every other error is wrapped with the name of the failing operation.
//   - domain.Period is stored in DATE columns as the first day of the month
//     (Period.Date) and read back with domain.PeriodOf.
//   - Money is BIGINT minor units; meter values are NUMERIC(14,3) selected as
//     float8; unit_id is SMALLINT (uint8) and logger_serial BIGINT (uint32).
//   - JSON payloads (dialogue data, inverter FSM state, event details) live in
//     JSONB columns. The inverter state is serialised with encoding/json as a
//     whole so the FSM timers survive restarts.
//   - Timestamps are TIMESTAMPTZ; nullable ones map to *time.Time.
//
// Schema changes are goose migrations embedded by the migrations package and
// applied by Migrate on start-up.
package postgres
