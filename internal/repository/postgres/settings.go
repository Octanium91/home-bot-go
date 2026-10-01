package postgres

import (
	"context"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Octanium91/home-bot-go/internal/domain"
)

// HomeSettings implements domain.HomeSettingsRepository on the home_settings
// table (one row per user, keyed by user_id).
type HomeSettings struct {
	pool *pgxpool.Pool
}

const (
	sqlSettingsGet = `
SELECT user_id, rent_amount, rent_currency, rent_day, rent_remind_days,
       meter_day, meter_remind_days, notify_hour, updated_at
  FROM home_settings
 WHERE user_id = $1`

	sqlSettingsUpsert = `
INSERT INTO home_settings (user_id, rent_amount, rent_currency, rent_day, rent_remind_days,
                           meter_day, meter_remind_days, notify_hour)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8)
ON CONFLICT (user_id) DO UPDATE
   SET rent_amount       = EXCLUDED.rent_amount,
       rent_currency     = EXCLUDED.rent_currency,
       rent_day          = EXCLUDED.rent_day,
       rent_remind_days  = EXCLUDED.rent_remind_days,
       meter_day         = EXCLUDED.meter_day,
       meter_remind_days = EXCLUDED.meter_remind_days,
       notify_hour       = EXCLUDED.notify_hour,
       updated_at        = now()
RETURNING updated_at`
)

// Get implements domain.HomeSettingsRepository; it returns
// domain.ErrNotFound while the wizard has not stored settings yet.
func (r *HomeSettings) Get(ctx context.Context, userID int64) (*domain.HomeSettings, error) {
	var s domain.HomeSettings
	err := r.pool.QueryRow(ctx, sqlSettingsGet, userID).Scan(
		&s.UserID, &s.RentAmount, &s.RentCurrency, &s.RentDay, &s.RentRemindDays,
		&s.MeterDay, &s.MeterRemindDays, &s.NotifyHour, &s.UpdatedAt,
	)
	if err != nil {
		return nil, wrapErr("get home settings", err)
	}
	return &s, nil
}

// Upsert implements domain.HomeSettingsRepository. An empty currency falls
// back to the column default (UAH); day / hour values outside the CHECK
// constraints surface as domain.ErrValidation. s.UpdatedAt is refreshed.
func (r *HomeSettings) Upsert(ctx context.Context, s *domain.HomeSettings) error {
	currency := s.RentCurrency
	if currency == "" {
		currency = domain.CurrencyUAH
	}
	err := r.pool.QueryRow(ctx, sqlSettingsUpsert,
		s.UserID, s.RentAmount, currency, s.RentDay, s.RentRemindDays,
		s.MeterDay, s.MeterRemindDays, s.NotifyHour,
	).Scan(&s.UpdatedAt)
	if err != nil {
		return wrapErr("upsert home settings", err)
	}
	s.RentCurrency = currency
	return nil
}
