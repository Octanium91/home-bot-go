package postgres

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Octanium91/home-bot-go/internal/domain"
)

// Items implements domain.ItemRepository on the home_items table.
type Items struct {
	pool *pgxpool.Pool
}

const (
	itemColumns = `id, user_id, COALESCE(owner_id, 0), kind, text, due_date, due_time, done, done_at,
       COALESCE(created_by, 0), created_at, notes, repeat_days, until_date, remind, last_done, snooze_until, skip_from, skip_until`

	sqlItemAdd = `
INSERT INTO home_items (user_id, owner_id, kind, text, due_date, due_time, done, done_at, created_by,
                        notes, repeat_days, until_date, remind, last_done, snooze_until, skip_from, skip_until)
VALUES ($1, NULLIF($2, 0), $3, $4, $5, $6, $7, $8, NULLIF($9, 0), $10, $11, $12, $13, $14, $15, $16, $17)
RETURNING id, created_at`

	sqlItemGet = `SELECT ` + itemColumns + ` FROM home_items WHERE user_id = $1 AND id = $2`

	sqlItemUpdate = `
UPDATE home_items SET owner_id = NULLIF($3, 0), text = $4, due_date = $5, due_time = $6, done = $7, done_at = $8,
       notes = $9, repeat_days = $10, until_date = $11, remind = $12, last_done = $13, snooze_until = $14,
       skip_from = $15, skip_until = $16, updated_at = now()
 WHERE user_id = $1 AND id = $2`

	// sqlItemReminding: the plans with a reminder whose last day is not
	// before $1 (a repeating one without an end never ends).
	sqlItemReminding = `SELECT ` + itemColumns + ` FROM home_items
 WHERE remind AND kind = 'plan' AND NOT done
   AND ((repeat_days <> 0 AND until_date IS NULL) OR COALESCE(until_date, due_date) >= $1::date)
 ORDER BY id`

	sqlItemDelete = `DELETE FROM home_items WHERE user_id = $1 AND id = $2`

	sqlItemClearDone = `
DELETE FROM home_items WHERE user_id = $1 AND kind = $3 AND done AND (owner_id IS NULL OR owner_id = $2)`
)

// Add implements domain.ItemRepository.
func (r *Items) Add(ctx context.Context, i *domain.HomeItem) error {
	args := append([]any{i.HomeID, i.OwnerID, string(i.Kind), i.Text, itemDate(i), itemTime(i),
		i.Done, nullableTime(i.DoneAt), i.CreatedBy}, itemPlanArgs(i)...)
	err := r.pool.QueryRow(ctx, sqlItemAdd, args...).Scan(&i.ID, &i.CreatedAt)
	if err != nil {
		return wrapErr("add an item", err)
	}
	return nil
}

// Get implements domain.ItemRepository.
func (r *Items) Get(ctx context.Context, homeID, id int64) (*domain.HomeItem, error) {
	i, err := scanItem(r.pool.QueryRow(ctx, sqlItemGet, homeID, id))
	if err != nil {
		return nil, wrapErr("get an item", err)
	}
	return i, nil
}

// Update implements domain.ItemRepository.
func (r *Items) Update(ctx context.Context, i *domain.HomeItem) error {
	args := append([]any{i.HomeID, i.ID, i.OwnerID, i.Text, itemDate(i), itemTime(i), i.Done, nullableTime(i.DoneAt)},
		itemPlanArgs(i)...)
	return execAffecting(ctx, r.pool, "update an item", sqlItemUpdate, args...)
}

// Reminding implements domain.ItemRepository.
func (r *Items) Reminding(ctx context.Context, since time.Time) ([]*domain.HomeItem, error) {
	return queryAll(ctx, r.pool, "list the reminders", scanItem, sqlItemReminding, since.Format(time.DateOnly))
}

// Delete implements domain.ItemRepository.
func (r *Items) Delete(ctx context.Context, homeID, id int64) error {
	return execAffecting(ctx, r.pool, "delete an item", sqlItemDelete, homeID, id)
}

// ClearDone implements domain.ItemRepository.
func (r *Items) ClearDone(ctx context.Context, homeID, viewer int64, kind domain.ItemKind) (int, error) {
	tag, err := r.pool.Exec(ctx, sqlItemClearDone, homeID, viewer, string(kind))
	if err != nil {
		return 0, wrapErr("clear the done items", err)
	}
	return int(tag.RowsAffected()), nil
}

// List implements domain.ItemRepository.
func (r *Items) List(ctx context.Context, f domain.ItemFilter) ([]*domain.HomeItem, error) {
	where := []string{"user_id = $1", "(owner_id IS NULL OR owner_id = $2)", "kind = $3"}
	args := []any{f.HomeID, f.Viewer, string(f.Kind)}
	if !f.WithDone {
		where = append(where, "NOT done")
	}
	// A plan once is in by its day; a repeating one when its days overlap
	// the range (which of its weekdays fall in it is checked below).
	once, repeating := []string{"repeat_days = 0"}, []string{"repeat_days <> 0"}
	if !f.From.IsZero() {
		args = append(args, f.From.Format(time.DateOnly))
		once = append(once, fmt.Sprintf("due_date >= $%d::date", len(args)))
		repeating = append(repeating, fmt.Sprintf("(until_date IS NULL OR until_date >= $%d::date)", len(args)))
	}
	if !f.To.IsZero() {
		args = append(args, f.To.Format(time.DateOnly))
		once = append(once, fmt.Sprintf("due_date <= $%d::date", len(args)))
		repeating = append(repeating, fmt.Sprintf("due_date <= $%d::date", len(args)))
	}
	if len(once) > 1 {
		cond := "((" + strings.Join(once, " AND ") + ") OR (" + strings.Join(repeating, " AND ") + "))"
		if f.Undated {
			cond = "(" + cond + " OR due_date IS NULL)"
		}
		where = append(where, cond)
	}
	order := "created_at, id"
	if f.Kind == domain.ItemPlan {
		order = "due_date NULLS LAST, due_time NULLS FIRST, created_at, id"
	}
	sql := `SELECT ` + itemColumns + ` FROM home_items WHERE ` + strings.Join(where, " AND ") + ` ORDER BY ` + order
	items, err := queryAll(ctx, r.pool, "list the items", scanItem, sql, args...)
	if err != nil || (f.From.IsZero() && f.To.IsZero()) {
		return items, err
	}
	return inRange(items, f.From, f.To), nil
}

// inRange keeps the items with a day in from..to (a repeating plan by its
// next day from from); the plans of one day go by their time.
func inRange(items []*domain.HomeItem, from, to time.Time) []*domain.HomeItem {
	out := items[:0]
	for _, i := range items {
		if i.Repeats() && !i.InRange(from, to) {
			continue
		}
		out = append(out, i)
	}
	if !from.IsZero() && from.Equal(to) {
		sort.SliceStable(out, func(a, b int) bool { return out[a].Time < out[b].Time })
	}
	return out
}

// scanItem reads one home_items row in itemColumns order.
func scanItem(row rowScanner) (*domain.HomeItem, error) {
	var (
		i                     domain.HomeItem
		kind                  string
		date, until, lastDone *time.Time
		skip, skipFrom        *time.Time
		doneAt, snooze        *time.Time
		tod                   pgtype.Time
		repeat                int16
	)
	if err := row.Scan(&i.ID, &i.HomeID, &i.OwnerID, &kind, &i.Text, &date, &tod, &i.Done, &doneAt,
		&i.CreatedBy, &i.CreatedAt, &i.Notes, &repeat, &until, &i.Remind, &lastDone, &snooze, &skipFrom, &skip); err != nil {
		return nil, err
	}
	i.Repeat = int(repeat)
	i.Until, i.LastDone, i.SkipFrom, i.SkipUntil = dayOf(until), dayOf(lastDone), dayOf(skipFrom), dayOf(skip)
	if snooze != nil {
		i.SnoozeUntil = *snooze
	}
	i.Kind, i.Time = domain.ItemKind(kind), -1
	if date != nil {
		i.Date = time.Date(date.Year(), date.Month(), date.Day(), 0, 0, 0, 0, time.UTC)
	}
	if tod.Valid {
		i.Time = int(tod.Microseconds / 60_000_000)
	}
	if doneAt != nil {
		i.DoneAt = *doneAt
	}
	return &i, nil
}

// dayOf is a DATE as the midnight UTC of its day (zero for NULL).
func dayOf(d *time.Time) time.Time {
	if d == nil {
		return time.Time{}
	}
	return time.Date(d.Year(), d.Month(), d.Day(), 0, 0, 0, 0, time.UTC)
}

// dateArg is a day as a DATE (nil for none).
func dateArg(d time.Time) any {
	if d.IsZero() {
		return nil
	}
	return d.Format(time.DateOnly)
}

// itemPlanArgs are the steps, the repeat and the reminder of an item, in
// the order of the columns from notes on.
func itemPlanArgs(i *domain.HomeItem) []any {
	return []any{i.Notes, int16(i.Repeat), dateArg(i.Until), i.Remind, dateArg(i.LastDone),
		nullableTime(i.SnoozeUntil), dateArg(i.SkipFrom), dateArg(i.SkipUntil)}
}

// itemDate is the DATE of an item (nil without a day).
func itemDate(i *domain.HomeItem) any {
	if !i.HasDate() {
		return nil
	}
	return i.Date.Format(time.DateOnly)
}

// itemTime is the TIME of an item (nil without one).
func itemTime(i *domain.HomeItem) any {
	if !i.HasTime() {
		return nil
	}
	return pgtype.Time{Microseconds: int64(i.Time) * 60_000_000, Valid: true}
}
