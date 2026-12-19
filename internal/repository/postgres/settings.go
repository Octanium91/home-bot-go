package postgres

import (
	"context"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Octanium91/home-bot-go/internal/domain"
	"github.com/Octanium91/home-bot-go/internal/secret"
)

// HomeSettings implements domain.HomeSettingsRepository on the home_settings
// table (one row per user, keyed by user_id). The Gemini key is stored
// sealed with box (WithSecrets).
type HomeSettings struct {
	pool *pgxpool.Pool
	box  *secret.Box
}

const (
	sqlSettingsGet = `
SELECT user_id, rent_amount, rent_currency, rent_day, rent_remind_days, rent_enabled, utilities_enabled, rent_since, meters_since,
       meter_day, meter_remind_days, notify_hour, history_months, meters,
       ocr_ollama_enabled, ocr_ollama_url, ocr_ollama_model,
       ocr_gemini_enabled, ocr_gemini_key, ocr_gemini_model,
       assistant_enabled, assistant_provider, assistant_model, utilities_day, utilities_repeat_days,
       voice_provider, voice_local_url, voice_local_model, voice_ollama_model, voice_language, voice_fallback,
       ai_limit_home_day, ai_limit_home_month, ai_limit_person_day, ai_limit_searches_month,
       assistant_memory, assistant_links, assistant_url_context, updated_at
  FROM home_settings
 WHERE user_id = $1`

	sqlSettingsUpsert = `
INSERT INTO home_settings (user_id, rent_amount, rent_currency, rent_day, rent_remind_days,
                           meter_day, meter_remind_days, notify_hour, history_months, meters,
                           ocr_ollama_enabled, ocr_ollama_url, ocr_ollama_model,
                           ocr_gemini_enabled, ocr_gemini_key, ocr_gemini_model,
                           rent_enabled, utilities_enabled, rent_since, meters_since,
                           assistant_enabled, assistant_provider, assistant_model, utilities_day, utilities_repeat_days,
                           voice_provider, voice_local_url, voice_local_model, voice_ollama_model, voice_language, voice_fallback,
                           ai_limit_home_day, ai_limit_home_month, ai_limit_person_day, ai_limit_searches_month,
                           assistant_memory, assistant_links, assistant_url_context)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16, $17, $18, $19, $20, $21, $22, $23, $24, $25,
        $26, $27, $28, $29, $30, $31, $32, $33, $34, $35, $36, $37, $38)
ON CONFLICT (user_id) DO UPDATE
   SET rent_amount        = EXCLUDED.rent_amount,
       rent_currency      = EXCLUDED.rent_currency,
       rent_day           = EXCLUDED.rent_day,
       rent_remind_days   = EXCLUDED.rent_remind_days,
       rent_enabled       = EXCLUDED.rent_enabled,
       utilities_enabled  = EXCLUDED.utilities_enabled,
       rent_since         = EXCLUDED.rent_since,
       meters_since       = EXCLUDED.meters_since,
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
       assistant_enabled  = EXCLUDED.assistant_enabled,
       assistant_provider = EXCLUDED.assistant_provider,
       assistant_model    = EXCLUDED.assistant_model,
       utilities_day      = EXCLUDED.utilities_day,
       utilities_repeat_days = EXCLUDED.utilities_repeat_days,
       voice_provider     = EXCLUDED.voice_provider,
       voice_local_url    = EXCLUDED.voice_local_url,
       voice_local_model  = EXCLUDED.voice_local_model,
       voice_ollama_model = EXCLUDED.voice_ollama_model,
       voice_language     = EXCLUDED.voice_language,
       voice_fallback     = EXCLUDED.voice_fallback,
       ai_limit_home_day       = EXCLUDED.ai_limit_home_day,
       ai_limit_home_month     = EXCLUDED.ai_limit_home_month,
       ai_limit_person_day     = EXCLUDED.ai_limit_person_day,
       ai_limit_searches_month = EXCLUDED.ai_limit_searches_month,
       assistant_memory        = EXCLUDED.assistant_memory,
       assistant_links         = EXCLUDED.assistant_links,
       assistant_url_context   = EXCLUDED.assistant_url_context,
       updated_at         = now()
RETURNING updated_at`
)

// Get implements domain.HomeSettingsRepository; it returns
// domain.ErrNotFound while the wizard has not stored settings yet.
func (r *HomeSettings) Get(ctx context.Context, userID int64) (*domain.HomeSettings, error) {
	var (
		s                      domain.HomeSettings
		meters                 []string
		rentSince, metersSince *time.Time
	)
	o := &s.OCR
	err := r.pool.QueryRow(ctx, sqlSettingsGet, userID).Scan(
		&s.UserID, &s.RentAmount, &s.RentCurrency, &s.RentDay, &s.RentRemindDays, &s.RentEnabled, &s.UtilitiesEnabled, &rentSince, &metersSince,
		&s.MeterDay, &s.MeterRemindDays, &s.NotifyHour, &s.HistoryMonths, &meters,
		&o.OllamaEnabled, &o.OllamaURL, &o.OllamaModel,
		&o.GeminiEnabled, &o.GeminiKey, &o.GeminiModel,
		&s.Assistant.Enabled, &s.Assistant.Provider, &s.Assistant.Model, &s.UtilitiesDay, &s.UtilitiesRepeatDays,
		&s.Voice.Provider, &s.Voice.LocalURL, &s.Voice.LocalModel, &s.Voice.OllamaModel, &s.Voice.Language, &s.Voice.Fallback,
		&s.AILimits.HomeDay, &s.AILimits.HomeMonth, &s.AILimits.PersonDay, &s.AILimits.SearchesMonth,
		&s.Assistant.Memory, &s.Assistant.Links, &s.Assistant.URLContext, &s.UpdatedAt,
	)
	if err != nil {
		return nil, wrapErr("get home settings", err)
	}
	o.GeminiKey = openKey(r.box, userID, o.GeminiKey)
	s.Meters = make([]domain.MeterType, 0, len(meters))
	for _, m := range meters {
		s.Meters = append(s.Meters, domain.MeterType(m))
	}
	if rentSince != nil {
		s.RentSince = *rentSince
	}
	if metersSince != nil {
		s.MetersSince = *metersSince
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
	repeat := s.UtilitiesRepeatDays
	if repeat == 0 {
		repeat = domain.DefaultUtilitiesRepeat
	}
	o := s.OCR
	ast := s.Assistant
	if ast.Provider == "" {
		ast.Provider = "gemini"
	}
	key, err := sealKey(r.box, o.GeminiKey)
	if err != nil {
		return fmt.Errorf("seal the Gemini key: %w", err)
	}
	err = r.pool.QueryRow(ctx, sqlSettingsUpsert,
		s.UserID, s.RentAmount, currency, s.RentDay, s.RentRemindDays,
		s.MeterDay, s.MeterRemindDays, s.NotifyHour, history, meters,
		o.OllamaEnabled, o.OllamaURL, o.OllamaModel,
		o.GeminiEnabled, key, o.GeminiModel,
		s.RentEnabled, s.UtilitiesEnabled, nullableTime(s.RentSince), nullableTime(s.MetersSince),
		ast.Enabled, ast.Provider, ast.Model, s.UtilitiesDay, repeat,
		s.Voice.Provider, s.Voice.LocalURL, s.Voice.LocalModel, s.Voice.OllamaModel, s.Voice.Language, s.Voice.Fallback,
		s.AILimits.HomeDay, s.AILimits.HomeMonth, s.AILimits.PersonDay, s.AILimits.SearchesMonth,
		ast.MemoryMode(), ast.Links, ast.URLContext,
	).Scan(&s.UpdatedAt)
	if err != nil {
		return wrapErr("upsert home settings", err)
	}
	s.RentCurrency = currency
	s.HistoryMonths = history
	s.UtilitiesRepeatDays = repeat
	s.Assistant.Provider = ast.Provider
	s.Assistant.Memory = ast.MemoryMode()
	return nil
}
