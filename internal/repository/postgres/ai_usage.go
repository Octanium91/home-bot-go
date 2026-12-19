package postgres

import (
	"context"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Octanium91/home-bot-go/internal/domain"
)

// AIUsage implements domain.AIUsageRepository over ai_usage and ai_prices.
type AIUsage struct {
	pool *pgxpool.Pool
}

const (
	sqlAIUsageAdd = `
INSERT INTO ai_usage (user_id, actor_id, day, feature, provider, model, requests, failed, prompt_tokens, output_tokens, searches)
VALUES ($1, $2, $3::date, $4, $5, $6, $7, $8, $9, $10, $11)
ON CONFLICT (user_id, day, actor_id, feature, provider, model) DO UPDATE
   SET requests      = ai_usage.requests + EXCLUDED.requests,
       failed        = ai_usage.failed + EXCLUDED.failed,
       prompt_tokens = ai_usage.prompt_tokens + EXCLUDED.prompt_tokens,
       output_tokens = ai_usage.output_tokens + EXCLUDED.output_tokens,
       searches      = ai_usage.searches + EXCLUDED.searches`

	sqlAIUsageList = `
SELECT user_id, actor_id, day, feature, provider, model, requests, failed, prompt_tokens, output_tokens, searches
  FROM ai_usage
 WHERE user_id = $1 AND day BETWEEN $2::date AND $3::date
 ORDER BY day, feature, provider, model, actor_id`

	sqlAIPrices = `SELECT model, input::float8, output::float8, search::float8 FROM ai_prices WHERE user_id = $1`

	sqlAIPriceSet = `
INSERT INTO ai_prices (user_id, model, input, output, search)
VALUES ($1, $2, $3, $4, $5)
ON CONFLICT (user_id, model) DO UPDATE
   SET input = EXCLUDED.input, output = EXCLUDED.output, search = EXCLUDED.search, updated_at = now()`

	sqlAIPriceDelete = `DELETE FROM ai_prices WHERE user_id = $1 AND model = $2`
)

// date is the calendar date of t as written, for a DATE column.
func date(t time.Time) string { return t.Format(time.DateOnly) }

// Add implements domain.AIUsageRepository.
func (r *AIUsage) Add(ctx context.Context, u domain.AIUsage) error {
	if !u.Feature.Valid() || u.HomeID <= 0 {
		return domain.ErrValidation
	}
	_, err := r.pool.Exec(ctx, sqlAIUsageAdd, u.HomeID, u.ActorID, date(u.Day), string(u.Feature), u.Provider, u.Model,
		u.Requests, u.Failed, u.PromptTokens, u.OutputTokens, u.Searches)
	return wrapErr("add AI usage", err)
}

// List implements domain.AIUsageRepository.
func (r *AIUsage) List(ctx context.Context, homeID int64, from, to time.Time) ([]domain.AIUsage, error) {
	rows, err := queryAll(ctx, r.pool, "list AI usage", func(s rowScanner) (*domain.AIUsage, error) {
		var (
			u       domain.AIUsage
			feature string
		)
		if err := s.Scan(&u.HomeID, &u.ActorID, &u.Day, &feature, &u.Provider, &u.Model,
			&u.Requests, &u.Failed, &u.PromptTokens, &u.OutputTokens, &u.Searches); err != nil {
			return nil, err
		}
		u.Feature = domain.AIFeature(feature)
		return &u, nil
	}, sqlAIUsageList, homeID, date(from), date(to))
	if err != nil {
		return nil, err
	}
	out := make([]domain.AIUsage, len(rows))
	for i, u := range rows {
		out[i] = *u
	}
	return out, nil
}

// Prices implements domain.AIUsageRepository.
func (r *AIUsage) Prices(ctx context.Context, homeID int64) (map[string]domain.AIPrice, error) {
	rows, err := queryAll(ctx, r.pool, "list AI prices", func(s rowScanner) (*domain.AIPrice, error) {
		var p domain.AIPrice
		return &p, s.Scan(&p.Model, &p.Input, &p.Output, &p.Search)
	}, sqlAIPrices, homeID)
	if err != nil {
		return nil, err
	}
	out := make(map[string]domain.AIPrice, len(rows))
	for _, p := range rows {
		out[p.Model] = *p
	}
	return out, nil
}

// SetPrice implements domain.AIUsageRepository.
func (r *AIUsage) SetPrice(ctx context.Context, homeID int64, p domain.AIPrice) error {
	_, err := r.pool.Exec(ctx, sqlAIPriceSet, homeID, p.Model, p.Input, p.Output, p.Search)
	return wrapErr("set AI price", err)
}

// DeletePrice implements domain.AIUsageRepository.
func (r *AIUsage) DeletePrice(ctx context.Context, homeID int64, model string) error {
	_, err := r.pool.Exec(ctx, sqlAIPriceDelete, homeID, model)
	return wrapErr("delete AI price", err)
}
