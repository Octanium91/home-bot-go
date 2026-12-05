package postgres

import (
	"context"
	"fmt"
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
       COALESCE(created_by, 0), created_at`

	sqlItemAdd = `
INSERT INTO home_items (user_id, owner_id, kind, text, due_date, due_time, done, done_at, created_by)
VALUES ($1, NULLIF($2, 0), $3, $4, $5, $6, $7, $8, NULLIF($9, 0))
RETURNING id, created_at`

	sqlItemGet = `SELECT ` + itemColumns + ` FROM home_items WHERE user_id = $1 AND id = $2`

	sqlItemUpdate = `
UPDATE home_items SET owner_id = NULLIF($3, 0), text = $4, due_date = $5, due_time = $6, done = $7, done_at = $8,
       updated_at = now()
 WHERE user_id = $1 AND id = $2`

	sqlItemDelete = `DELETE FROM home_items WHERE user_id = $1 AND id = $2`

	sqlItemClearDone = `
DELETE FROM home_items WHERE user_id = $1 AND kind = $3 AND done AND (owner_id IS NULL OR owner_id = $2)`
)

// Add implements domain.ItemRepository.
func (r *Items) Add(ctx context.Context, i *domain.HomeItem) error {
	err := r.pool.QueryRow(ctx, sqlItemAdd, i.HomeID, i.OwnerID, string(i.Kind), i.Text, itemDate(i), itemTime(i),
		i.Done, nullableTime(i.DoneAt), i.CreatedBy).Scan(&i.ID, &i.CreatedAt)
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
	return execAffecting(ctx, r.pool, "update an item", sqlItemUpdate, i.HomeID, i.ID, i.OwnerID, i.Text,
		itemDate(i), itemTime(i), i.Done, nullableTime(i.DoneAt))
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
	var dated []string
	if !f.From.IsZero() {
		args = append(args, f.From.Format(time.DateOnly))
		dated = append(dated, fmt.Sprintf("due_date >= $%d::date", len(args)))
	}
	if !f.To.IsZero() {
		args = append(args, f.To.Format(time.DateOnly))
		dated = append(dated, fmt.Sprintf("due_date <= $%d::date", len(args)))
	}
	if len(dated) > 0 {
		cond := "(" + strings.Join(dated, " AND ") + ")"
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
	return queryAll(ctx, r.pool, "list the items", scanItem, sql, args...)
}

// scanItem reads one home_items row in itemColumns order.
func scanItem(row rowScanner) (*domain.HomeItem, error) {
	var (
		i      domain.HomeItem
		kind   string
		date   *time.Time
		tod    pgtype.Time
		doneAt *time.Time
	)
	if err := row.Scan(&i.ID, &i.HomeID, &i.OwnerID, &kind, &i.Text, &date, &tod, &i.Done, &doneAt,
		&i.CreatedBy, &i.CreatedAt); err != nil {
		return nil, err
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
