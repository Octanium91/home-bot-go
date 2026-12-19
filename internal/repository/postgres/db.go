package postgres

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/pressly/goose/v3"

	"github.com/Octanium91/home-bot-go/internal/domain"
	"github.com/Octanium91/home-bot-go/internal/secret"
	"github.com/Octanium91/home-bot-go/migrations"
)

// Connection retry parameters. In docker-compose the database container is
// usually still initialising when the bot starts, so the first pings are
// expected to fail and Connect keeps trying for about a minute.
const (
	connectRetryInterval  = 2 * time.Second
	connectMaxWait        = 60 * time.Second
	connectAttemptTimeout = 10 * time.Second
)

// PostgreSQL SQLSTATE codes that are translated into domain sentinel errors.
const (
	sqlstateNumericOutOfRange   = "22003"
	sqlstateForeignKeyViolation = "23503"
	sqlstateUniqueViolation     = "23505"
	sqlstateCheckViolation      = "23514"
)

// Connect parses dsn, creates the connection pool and waits until the
// database answers a ping, retrying every 2 seconds for up to about 60
// seconds. Cancelling ctx stops the retries early. The returned pool is
// ready for use; the caller owns it and must call Close.
func Connect(ctx context.Context, dsn string) (*pgxpool.Pool, error) {
	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		return nil, fmt.Errorf("postgres: parse dsn: %w", err)
	}
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		return nil, fmt.Errorf("postgres: create pool: %w", err)
	}
	if err := pingWithRetry(ctx, pool, connectRetryInterval, connectMaxWait); err != nil {
		pool.Close()
		return nil, err
	}
	slog.Info("postgres: connected",
		"host", cfg.ConnConfig.Host,
		"port", cfg.ConnConfig.Port,
		"database", cfg.ConnConfig.Database,
	)
	return pool, nil
}

// Check tries the connection string dsn once: it must parse, connect and
// answer a ping within connectAttemptTimeout. A connection string given
// over Telegram is checked before it is stored.
func Check(ctx context.Context, dsn string) error {
	cfg, err := pgx.ParseConfig(dsn)
	if err != nil {
		return fmt.Errorf("postgres: parse dsn: %w", err)
	}
	ctx, cancel := context.WithTimeout(ctx, connectAttemptTimeout)
	defer cancel()
	conn, err := pgx.ConnectConfig(ctx, cfg)
	if err != nil {
		return err
	}
	defer conn.Close(context.WithoutCancel(ctx))
	return conn.Ping(ctx)
}

// pinger is the part of *pgxpool.Pool that pingWithRetry needs. It is an
// interface so the retry loop can be unit tested without a database.
type pinger interface {
	Ping(ctx context.Context) error
}

// pingWithRetry pings p until it succeeds, waiting interval between attempts
// and giving up once the next attempt would start after maxWait has elapsed.
// Every attempt is bounded by connectAttemptTimeout so an unreachable host
// that silently drops packets cannot stall the loop. Cancelling ctx returns
// immediately with the context error.
func pingWithRetry(ctx context.Context, p pinger, interval, maxWait time.Duration) error {
	deadline := time.Now().Add(maxWait)
	for attempt := 1; ; attempt++ {
		attemptCtx, cancel := context.WithTimeout(ctx, connectAttemptTimeout)
		err := p.Ping(attemptCtx)
		cancel()
		if err == nil {
			return nil
		}
		if ctx.Err() != nil {
			return fmt.Errorf("postgres: ping cancelled: %w (last error: %v)", ctx.Err(), err)
		}
		if time.Now().Add(interval).After(deadline) {
			return fmt.Errorf("postgres: database not reachable after %d attempts within %s: %w", attempt, maxWait, err)
		}
		slog.Warn("postgres: database not ready, retrying",
			"attempt", attempt, "retry_in", interval, "err", err)
		select {
		case <-ctx.Done():
			return fmt.Errorf("postgres: ping cancelled: %w (last error: %v)", ctx.Err(), err)
		case <-time.After(interval):
		}
	}
}

// Migrate applies every pending goose migration embedded in the migrations
// package. It is safe to run on every start-up: versions that were already
// applied are skipped and the resulting schema version is logged.
func Migrate(ctx context.Context, pool *pgxpool.Pool) error {
	// goose speaks database/sql. stdlib wraps the pool without taking
	// ownership of it: closing the *sql.DB does not close the pool.
	db := stdlib.OpenDBFromPool(pool)
	provider, err := goose.NewProvider(goose.DialectPostgres, db, migrations.FS)
	if err != nil {
		_ = db.Close()
		return fmt.Errorf("postgres: create migration provider: %w", err)
	}
	// Provider.Close closes the *sql.DB it was given, so one close is enough.
	defer func() { _ = provider.Close() }()

	results, err := provider.Up(ctx)
	if err != nil {
		return fmt.Errorf("postgres: apply migrations: %w", err)
	}
	for _, r := range results {
		slog.Info("postgres: migration applied",
			"version", r.Source.Version, "path", r.Source.Path, "duration", r.Duration)
	}
	version, err := provider.GetDBVersion(ctx)
	if err != nil {
		return fmt.Errorf("postgres: read schema version: %w", err)
	}
	slog.Info("postgres: schema up to date", "version", version, "applied_now", len(results))
	return nil
}

// Option configures the repositories.
type Option func(*options)

type options struct {
	box *secret.Box
}

// WithSecrets seals the secrets kept in the tables (the Gemini keys) with
// box; without it they are stored as they are (tests).
func WithSecrets(box *secret.Box) Option {
	return func(o *options) { o.box = box }
}

// NewRepositories returns the domain.Repositories bundle with every
// repository backed by pool.
func NewRepositories(pool *pgxpool.Pool, opts ...Option) *domain.Repositories {
	var o options
	for _, opt := range opts {
		opt(&o)
	}
	return &domain.Repositories{
		Users:           &Users{pool: pool},
		Locations:       &Locations{pool: pool},
		HomeSettings:    &HomeSettings{pool: pool, box: o.box},
		DialogStates:    &DialogStates{pool: pool},
		Payments:        &Payments{pool: pool},
		MeterReadings:   &MeterReadings{pool: pool},
		ReminderLog:     &ReminderLog{pool: pool},
		Inverters:       &Inverters{pool: pool},
		InverterStates:  &InverterStates{pool: pool},
		InverterEvents:  &InverterEvents{pool: pool},
		GridTraces:      &GridTraces{pool: pool},
		Outbox:          &Outbox{pool: pool},
		Outages:         &Outages{pool: pool},
		Journal:         &Journal{pool: pool},
		Photos:          &Photos{pool: pool},
		Invites:         &Invites{pool: pool},
		AssistantLog:    &AssistantLog{pool: pool},
		AIUsage:         &AIUsage{pool: pool},
		Receipts:        &Receipts{pool: pool},
		Items:           &Items{pool: pool},
		Devices:         &Devices{pool: pool, box: o.box},
		DeviceSchedules: &DeviceSchedules{pool: pool},
	}
}

// querier is the subset of *pgxpool.Pool and pgx.Tx the repositories use, so
// the same helper can run inside or outside a transaction.
type querier interface {
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

// rowScanner is satisfied by pgx.Row, pgx.Rows and pgx.CollectableRow, so one
// scan function per entity serves single-row and multi-row queries.
type rowScanner interface {
	Scan(dest ...any) error
}

// wrapErr translates pgx / PostgreSQL errors into the domain vocabulary and
// prefixes them with the failing operation. nil stays nil.
//
//   - pgx.ErrNoRows                 -> domain.ErrNotFound
//   - foreign-key violation (23503) -> domain.ErrNotFound (the parent row,
//     e.g. the user or the inverter, does not exist)
//   - check (23514) / unique (23505) violation -> domain.ErrValidation
//   - numeric value out of range (22003), e.g. a meter value with more than
//     the 11 integer digits NUMERIC(14,3) holds -> domain.ErrValidation, so
//     out-of-range input is reported like any other invalid value instead
//     of as an internal failure
//
// The original error stays in the chain so errors.As(*pgconn.PgError) works.
func wrapErr(op string, err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, pgx.ErrNoRows) {
		return fmt.Errorf("postgres: %s: %w", op, domain.ErrNotFound)
	}
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		switch pgErr.Code {
		case sqlstateForeignKeyViolation:
			return fmt.Errorf("postgres: %s: %w: %w", op, domain.ErrNotFound, err)
		case sqlstateCheckViolation, sqlstateUniqueViolation, sqlstateNumericOutOfRange:
			return fmt.Errorf("postgres: %s: %w: %w", op, domain.ErrValidation, err)
		}
	}
	return fmt.Errorf("postgres: %s: %w", op, err)
}

// execAffecting runs a statement that must change at least one row and maps
// "0 rows affected" to domain.ErrNotFound (used by UPDATE / DELETE by id).
func execAffecting(ctx context.Context, q querier, op, sql string, args ...any) error {
	tag, err := q.Exec(ctx, sql, args...)
	if err != nil {
		return wrapErr(op, err)
	}
	if tag.RowsAffected() == 0 {
		return fmt.Errorf("postgres: %s: %w", op, domain.ErrNotFound)
	}
	return nil
}

// queryAll runs a multi-row query and converts every row with scan. An empty
// result yields an empty (non-nil) slice.
func queryAll[T any](ctx context.Context, q querier, op string, scan func(rowScanner) (T, error), sql string, args ...any) ([]T, error) {
	rows, err := q.Query(ctx, sql, args...)
	if err != nil {
		return nil, wrapErr(op, err)
	}
	out, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (T, error) { return scan(row) })
	if err != nil {
		return nil, wrapErr(op, err)
	}
	if out == nil {
		out = []T{}
	}
	return out, nil
}

// queryExists runs a SELECT EXISTS(...) query.
func queryExists(ctx context.Context, q querier, op, sql string, args ...any) (bool, error) {
	var exists bool
	if err := q.QueryRow(ctx, sql, args...).Scan(&exists); err != nil {
		return false, wrapErr(op, err)
	}
	return exists, nil
}

// nonNilMap returns m, or an empty map when m is nil, so that JSONB NOT NULL
// columns always receive a JSON object instead of JSON null.
func nonNilMap(m map[string]any) map[string]any {
	if m == nil {
		return map[string]any{}
	}
	return m
}

// nowIfZero returns t, or the current time when t is the zero value. It is
// used for "recorded at" columns that callers are allowed to leave unset.
func nowIfZero(t time.Time) time.Time {
	if t.IsZero() {
		return time.Now()
	}
	return t
}

// limitOrDefault returns limit when it is positive and def otherwise.
func limitOrDefault(limit, def int) int {
	if limit <= 0 {
		return def
	}
	return limit
}

// nullablePeriod converts a Period into the DATE parameter for optional range
// bounds: the zero Period becomes NULL, which the queries treat as "no bound".
func nullablePeriod(p domain.Period) *time.Time {
	if p.IsZero() {
		return nil
	}
	d := p.Date()
	return &d
}
