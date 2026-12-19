package postgres

import (
	"context"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Octanium91/home-bot-go/internal/domain"
)

// Journal implements domain.JournalRepository on the event_log table and
// prunes the other history tables with it.
type Journal struct {
	pool *pgxpool.Pool
}

const (
	sqlJournalInsert = `
INSERT INTO event_log (user_id, inverter_id, actor_id, category, type, occurred_at, details)
VALUES (NULLIF($1::bigint, 0), NULLIF($2::bigint, 0), NULLIF($3::bigint, 0), $4, $5, $6, $7)
RETURNING id`

	sqlJournalList = `
SELECT id, COALESCE(user_id, 0), COALESCE(inverter_id, 0), COALESCE(actor_id, 0), category, type, occurred_at, details
  FROM event_log
 WHERE (user_id = $1 OR user_id IS NULL) AND occurred_at >= $2 AND occurred_at < $3
 ORDER BY occurred_at, id`

	// sqlJournalListTypes is sqlJournalList of some types only (the index
	// event_log_type_time_idx).
	sqlJournalListTypes = `
SELECT id, COALESCE(user_id, 0), COALESCE(inverter_id, 0), COALESCE(actor_id, 0), category, type, occurred_at, details
  FROM event_log
 WHERE type = ANY($4) AND (user_id = $1 OR user_id IS NULL) AND occurred_at >= $2 AND occurred_at < $3
 ORDER BY occurred_at, id`

	// The retention of bot-wide rows: the longest of any user, so that no
	// user loses history they asked to keep.
	sqlLongestRetention = `(SELECT COALESCE(MAX(history_months), $2::int) FROM home_settings)`
)

// sqlPrune deletes, in order: the users' journal entries (their own
// retention, the default one without settings), bot-wide entries, telemetry
// samples, reported outages and the assistant's log, and forgets the downloaded copies of the
// photos older than the retention of their home (the most personal and the
// heaviest rows: bills carry account numbers and addresses; a copy needed
// again is downloaded anew by its file id). $1 is now, $2 the default
// retention in months; every statement takes both.
var sqlPrune = []string{
	`DELETE FROM event_log e
	  WHERE e.user_id IS NOT NULL
	    AND e.occurred_at < $1::timestamptz - make_interval(months => COALESCE(
	          (SELECT s.history_months::int FROM home_settings s WHERE s.user_id = e.user_id), $2::int))`,
	`DELETE FROM event_log
	  WHERE user_id IS NULL
	    AND occurred_at < $1::timestamptz - make_interval(months => ` + sqlLongestRetention + `)`,
	`DELETE FROM inverter_telemetry t
	   USING inverters i
	   LEFT JOIN home_settings s ON s.user_id = i.user_id
	  WHERE t.inverter_id = i.id
	    AND t.taken_at < $1::timestamptz - make_interval(months => COALESCE(s.history_months::int, $2::int))`,
	`DELETE FROM grid_traces g
	   USING inverters i
	   LEFT JOIN home_settings s ON s.user_id = i.user_id
	  WHERE g.inverter_id = i.id
	    AND g.occurred_at < $1::timestamptz - make_interval(months => COALESCE(s.history_months::int, $2::int))`,
	`DELETE FROM bot_outages
	  WHERE reported
	    AND ended_at < $1::timestamptz - make_interval(months => ` + sqlLongestRetention + `)`,
	`DELETE FROM home_items i
	  WHERE (i.kind = 'shopping' AND i.done AND i.done_at < $1::timestamptz - interval '7 days')
	     OR (i.due_date IS NOT NULL AND NOT (i.repeat_days <> 0 AND i.until_date IS NULL)
	         AND COALESCE(i.until_date, i.due_date) < ($1::timestamptz - make_interval(months => COALESCE(
	          (SELECT s.history_months::int FROM home_settings s WHERE s.user_id = i.user_id), $2::int)))::date)`,
	`DELETE FROM assistant_requests a
	  WHERE a.asked_at < $1::timestamptz - make_interval(months => COALESCE(
	          (SELECT s.history_months::int FROM home_settings s WHERE s.user_id = a.user_id), $2::int))`,
	`DELETE FROM ai_usage
	  WHERE day < ($1::timestamptz - make_interval(months => ` + aiUsageMonths + `))::date AND $2::int IS NOT NULL`,
	`DELETE FROM ai_limit_notices
	  WHERE period < ($1::timestamptz - make_interval(months => ` + aiUsageMonths + `))::date AND $2::int IS NOT NULL`,
	`UPDATE photos p SET image = NULL
	  WHERE p.image IS NOT NULL
	    AND p.created_at < $1::timestamptz - make_interval(months => COALESCE(
	          (SELECT s.history_months::int FROM home_settings s WHERE s.user_id = p.user_id), $2::int))`,
}

// sqlPruneFuture deletes what a wall clock that ran ahead dated more than a
// day after now (the days of the homes are their local dates): journal
// entries, telemetry samples, the days of the inverters and outages. now is
// a checked time (journal.Pruner), so this cleans up after a jump of the
// host's clock. $1 is now.
var sqlPruneFuture = []string{
	`DELETE FROM event_log WHERE occurred_at > $1::timestamptz + interval '1 day'`,
	`DELETE FROM inverter_telemetry WHERE taken_at > $1::timestamptz + interval '1 day'`,
	`DELETE FROM inverter_days WHERE day > ($1::timestamptz + interval '1 day')::date`,
	`DELETE FROM bot_outages WHERE started_at > $1::timestamptz + interval '1 day'`,
	`DELETE FROM assistant_requests WHERE asked_at > $1::timestamptz + interval '1 day'`,
	`DELETE FROM ai_usage WHERE day > ($1::timestamptz + interval '1 day')::date`,
	`DELETE FROM ai_limit_notices WHERE period > ($1::timestamptz + interval '1 day')::date`,
}

// aiUsageMonths is domain.AIUsageMonths in SQL.
var aiUsageMonths = strconv.Itoa(domain.AIUsageMonths)

// scanJournalEntry reads one event_log row in sqlJournalList order.
func scanJournalEntry(r rowScanner) (*domain.JournalEntry, error) {
	var e domain.JournalEntry
	if err := r.Scan(&e.ID, &e.UserID, &e.InverterID, &e.ActorID, &e.Category, &e.Type, &e.OccurredAt, &e.Details); err != nil {
		return nil, err
	}
	e.Details = nonNilMap(e.Details)
	return &e, nil
}

// Add implements domain.JournalRepository. Unknown user or inverter ids are
// reported as domain.ErrNotFound (foreign keys).
func (r *Journal) Add(ctx context.Context, e *domain.JournalEntry) error {
	e.OccurredAt = nowIfZero(e.OccurredAt)
	e.Details = nonNilMap(e.Details)
	err := r.pool.QueryRow(ctx, sqlJournalInsert,
		e.UserID, e.InverterID, e.ActorID, e.Category, e.Type, e.OccurredAt, e.Details,
	).Scan(&e.ID)
	if err != nil {
		return wrapErr("add journal entry", err)
	}
	return nil
}

// List implements domain.JournalRepository.
func (r *Journal) List(ctx context.Context, userID int64, from, to time.Time, types ...string) ([]*domain.JournalEntry, error) {
	if len(types) > 0 {
		return queryAll(ctx, r.pool, "list journal", scanJournalEntry, sqlJournalListTypes, userID, from, to, types)
	}
	return queryAll(ctx, r.pool, "list journal", scanJournalEntry, sqlJournalList, userID, from, to)
}

// Prune implements domain.JournalRepository.
func (r *Journal) Prune(ctx context.Context, now time.Time) (int64, error) {
	var removed int64
	for _, q := range sqlPrune {
		tag, err := r.pool.Exec(ctx, q, now, domain.DefaultHistoryMonths)
		if err != nil {
			return removed, wrapErr("prune history", err)
		}
		removed += tag.RowsAffected()
	}
	for _, q := range sqlPruneFuture {
		tag, err := r.pool.Exec(ctx, q, now)
		if err != nil {
			return removed, wrapErr("prune the future", err)
		}
		removed += tag.RowsAffected()
	}
	return removed, nil
}
