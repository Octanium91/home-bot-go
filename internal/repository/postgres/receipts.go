package postgres

import (
	"context"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Octanium91/home-bot-go/internal/domain"
)

// Receipts implements domain.ReceiptRepository on the receipt_templates and
// receipt_services tables.
type Receipts struct {
	pool *pgxpool.Pool
}

const (
	sqlReceiptTemplateSave = `
INSERT INTO receipt_templates (user_id, name, signature, spec, model, created_by)
VALUES ($1, $2, $3, $4::jsonb, $5, $6)
ON CONFLICT (user_id, signature) DO UPDATE
   SET name = EXCLUDED.name, spec = EXCLUDED.spec, model = EXCLUDED.model, created_by = EXCLUDED.created_by,
       created_at = now(), hits = 0, last_used_at = NULL
RETURNING id, created_at`

	sqlReceiptTemplates = `
SELECT id, user_id, name, signature, spec::text, model, created_by, created_at, hits, last_used_at
  FROM receipt_templates WHERE user_id = $1 ORDER BY id`

	sqlReceiptTemplateUsed = `
UPDATE receipt_templates SET hits = hits + 1, last_used_at = $3 WHERE user_id = $1 AND id = $2`

	sqlReceiptTemplateDelete = `DELETE FROM receipt_templates WHERE user_id = $1 AND id = $2`

	sqlReceiptServices = `SELECT service, category FROM receipt_services WHERE user_id = $1`

	// What a person said stays when a model says something else.
	sqlReceiptServiceSet = `
INSERT INTO receipt_services (user_id, service, category, source)
VALUES ($1, $2, $3, $4)
ON CONFLICT (user_id, service) DO UPDATE
   SET category = EXCLUDED.category, source = EXCLUDED.source, updated_at = now()
 WHERE EXCLUDED.source = 'user' OR receipt_services.source <> 'user'`
)

// SaveTemplate implements domain.ReceiptRepository.
func (r *Receipts) SaveTemplate(ctx context.Context, t *domain.ReceiptTemplate) error {
	err := r.pool.QueryRow(ctx, sqlReceiptTemplateSave, t.UserID, t.Name, t.Signature, string(t.Spec), t.Model, t.CreatedBy).
		Scan(&t.ID, &t.CreatedAt)
	if err != nil {
		return wrapErr("save a receipt template", err)
	}
	t.Hits, t.LastUsedAt = 0, time.Time{}
	return nil
}

// Templates implements domain.ReceiptRepository.
func (r *Receipts) Templates(ctx context.Context, userID int64) ([]*domain.ReceiptTemplate, error) {
	return queryAll(ctx, r.pool, "list receipt templates", func(row rowScanner) (*domain.ReceiptTemplate, error) {
		var (
			t    domain.ReceiptTemplate
			spec string
			used *time.Time
		)
		if err := row.Scan(&t.ID, &t.UserID, &t.Name, &t.Signature, &spec, &t.Model, &t.CreatedBy, &t.CreatedAt, &t.Hits, &used); err != nil {
			return nil, err
		}
		t.Spec = []byte(spec)
		if used != nil {
			t.LastUsedAt = *used
		}
		return &t, nil
	}, sqlReceiptTemplates, userID)
}

// TemplateUsed implements domain.ReceiptRepository.
func (r *Receipts) TemplateUsed(ctx context.Context, userID, id int64, at time.Time) error {
	return execAffecting(ctx, r.pool, "count a receipt template", sqlReceiptTemplateUsed, userID, id, at)
}

// DeleteTemplate implements domain.ReceiptRepository.
func (r *Receipts) DeleteTemplate(ctx context.Context, userID, id int64) error {
	return execAffecting(ctx, r.pool, "delete a receipt template", sqlReceiptTemplateDelete, userID, id)
}

// Services implements domain.ReceiptRepository.
func (r *Receipts) Services(ctx context.Context, userID int64) (map[string]domain.UtilityCategory, error) {
	rows, err := r.pool.Query(ctx, sqlReceiptServices, userID)
	if err != nil {
		return nil, wrapErr("list receipt services", err)
	}
	defer rows.Close()
	out := map[string]domain.UtilityCategory{}
	for rows.Next() {
		var service, category string
		if err := rows.Scan(&service, &category); err != nil {
			return nil, wrapErr("list receipt services", err)
		}
		out[service] = domain.UtilityCategory(category)
	}
	return out, wrapErr("list receipt services", rows.Err())
}

// SetService implements domain.ReceiptRepository.
func (r *Receipts) SetService(ctx context.Context, userID int64, service string, c domain.UtilityCategory, source string) error {
	if service == "" || !c.Valid() || (source != domain.ServiceFromUser && source != domain.ServiceFromModel) {
		return domain.ErrValidation
	}
	_, err := r.pool.Exec(ctx, sqlReceiptServiceSet, userID, service, string(c), source)
	return wrapErr("remember a receipt service", err)
}
