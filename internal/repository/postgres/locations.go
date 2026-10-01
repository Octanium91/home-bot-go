package postgres

import (
	"context"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Octanium91/home-bot-go/internal/domain"
)

// Locations implements domain.LocationRepository on the locations table
// (one row per user, keyed by user_id).
type Locations struct {
	pool *pgxpool.Pool
}

const (
	sqlLocationGet = `SELECT user_id, city, address, updated_at FROM locations WHERE user_id = $1`

	sqlLocationUpsert = `
INSERT INTO locations (user_id, city, address)
VALUES ($1, $2, $3)
ON CONFLICT (user_id) DO UPDATE
   SET city = EXCLUDED.city, address = EXCLUDED.address, updated_at = now()
RETURNING updated_at`
)

// Get implements domain.LocationRepository; it returns domain.ErrNotFound
// when the user has not entered an address yet.
func (r *Locations) Get(ctx context.Context, userID int64) (*domain.Location, error) {
	var l domain.Location
	err := r.pool.QueryRow(ctx, sqlLocationGet, userID).Scan(&l.UserID, &l.City, &l.Address, &l.UpdatedAt)
	if err != nil {
		return nil, wrapErr("get location", err)
	}
	return &l, nil
}

// Upsert implements domain.LocationRepository and refreshes l.UpdatedAt.
func (r *Locations) Upsert(ctx context.Context, l *domain.Location) error {
	err := r.pool.QueryRow(ctx, sqlLocationUpsert, l.UserID, l.City, l.Address).Scan(&l.UpdatedAt)
	if err != nil {
		return wrapErr("upsert location", err)
	}
	return nil
}
