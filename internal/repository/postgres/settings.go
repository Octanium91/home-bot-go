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
SELECT user_id, rent_amount, rent_currency, rent_day, rent_remind_days, rent_enabled, utilities_enabled,
       meter_day, meter_remind_days, notify_hour, history_months, meters,
       ocr_ollama_enabled, ocr_ollama_url, ocr_ollama_model,
       ocr_gemini_enabled, ocr_gemini_key, ocr_gemini_model, updated_at
  FROM home_settings
 WHERE user_id = $1`

	sqlSettingsUpsert = `
INSERT INTO home_settings (user_id, rent_amount, rent_currency, rent_day, rent_remind_days,
                           meter_day, meter_remind_days, notify_hour, history_months, meters,
                           ocr_ollama_enabled, ocr_ollama_url, ocr_ollama_model,
                           ocr_gemini_enabled, ocr_gemini_key, ocr_gemini_model,
                           rent_enabled, utilities_enabled)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16, $17, $18)
ON CONFLICT (user_id) DO UPDATE
   SET rent_amount        = EXCLUDED.rent_amount,
       rent_currency      = EXCLUDED.rent_currency,
       rent_day           = EXCLUDED.rent_day,
       rent_remind_days   = EXCLUDED.rent_remind_days,
       rent_enabled       = EXCLUDED.rent_enabled,
       utilities_enabled  = EXCLUDED.utilities_enabled,
       meter_day          = EXCLUDED.meter_day,
       meter_remind_days  = EXCLUDED.meter_remind_days,
       notify_hour        = EXCLUDED.notify_hour,
       history_months     = EXCLUDED.history_months,
       meters             = EXCLUDED.meters,
       ocr_ollama_enabled = EXCLUDED.ocr_ollama_enabled,
       ocr_ollama_url     = EXCLUDED.ocr_ollama_url,
       ocr_ollama_model   = EXCLUDED.ocr_ollama_model,
       ocr_gemini_enabled = EXCLUDED.ocr_gemini_enabled,
       ocr_gemini_key     = EXCLUDED.ocr_gemini_key,
       ocr_gemini_model   = EXCLUDED.ocr_gemini_model,
       updated_at         = now()
RETURNING updated_at`
)

// Get implements domain.HomeSettingsRepository; it returns
// domain.ErrNotFound while the wizard has not stored settings yet.
func (r *HomeSettings) Get(ctx context.Context, userID int64) (*domain.HomeSettings, error) {
	var (
		s      domain.HomeSettings
		meters []string
	)
	o := &s.OCR
	err := r.pool.QueryRow(ctx, sqlSettingsGet, userID).Scan(
		&s.UserID, &s.RentAmount, &s.RentCurrency, &s.RentDay, &s.RentRemindDays, &s.RentEnabled, &s.UtilitiesEnabled,
		&s.MeterDay, &s.MeterRemindDays, &s.NotifyHour, &s.HistoryMonths, &meters,
		&o.OllamaEnabled, &o.OllamaURL, &o.OllamaModel,
		&o.GeminiEnabled, &o.GeminiKey, &o.GeminiModel, &s.UpdatedAt,
	)
	if err != nil {
		return nil, wrapErr("get home settings", err)
	}
	s.Meters = make([]domain.MeterType, 0, len(meters))
	for _, m := range meters {
		s.Meters = append(s.Meters, domain.MeterType(m))
	}
	return &s, nil
}

// Upsert implements domain.HomeSettingsRepository. An empty currency and a
// zero history retention fall back to the column defaults (UAH, 3 months);
// values outside the CHECK constraints surface as domain.ErrValidation.
// Meters is stored as given (nil: no meters). s.UpdatedAt is refreshed.
func (r *HomeSettings) Upsert(ctx context.Context, s *domain.HomeSettings) error {
	currency := s.RentCurrency
	if currency == "" {
		currency = domain.CurrencyUAH
	}
	history := s.HistoryMonths
	if history == 0 {
		history = domain.DefaultHistoryMonths
	}
	meters := make([]string, 0, len(s.Meters))
	for _, m := range s.Meters {
		meters = append(meters, string(m))
	}
	o := s.OCR
	err := r.pool.QueryRow(ctx, sqlSettingsUpsert,
		s.UserID, s.RentAmount, currency, s.RentDay, s.RentRemindDays,
		s.MeterDay, s.MeterRemindDays, s.NotifyHour, history, meters,
		o.OllamaEnabled, o.OllamaURL, o.OllamaModel,
		o.GeminiEnabled, o.GeminiKey, o.GeminiModel,
		s.RentEnabled, s.UtilitiesEnabled,
	).Scan(&s.UpdatedAt)
	if err != nil {
		return wrapErr("upsert home settings", err)
	}
	s.RentCurrency = currency
	s.HistoryMonths = history
	return nil
}
