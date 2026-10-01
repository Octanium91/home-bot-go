package postgres

import (
	"context"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Octanium91/home-bot-go/internal/domain"
)

// Photos implements domain.PhotoRepository on the photos table.
type Photos struct {
	pool *pgxpool.Pool
}

const photoColumns = `id, user_id, chat_id, message_id, reply_id, file_id, file_unique_id, image, caption,
       purpose, period, status, meter_type, meter_chosen, value, kind, read_by, model, confidence,
       readers, tried, failures, reading_id, created_at, updated_at`

const (
	sqlPhotoInsert = `
INSERT INTO photos (user_id, chat_id, message_id, reply_id, file_id, file_unique_id, image, caption,
                    purpose, period, status, meter_type, meter_chosen, value, kind, read_by, model, confidence,
                    readers, tried, failures, reading_id)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16, $17, $18, $19, $20, $21, $22)
RETURNING id, created_at, updated_at`

	sqlPhotoGet = `
SELECT ` + photoColumns + `
  FROM photos
 WHERE user_id = $1 AND id = $2`

	sqlPhotoUpdate = `
UPDATE photos
   SET reply_id = $2, image = $3, period = $4, status = $5, meter_type = $6, meter_chosen = $7,
       value = $8, kind = $9, read_by = $10, model = $11, confidence = $12, readers = $13,
       tried = $14, failures = $15, reading_id = $16, updated_at = now()
 WHERE id = $1
RETURNING updated_at`

	// The oldest queued photo; SKIP LOCKED keeps two workers (a second bot
	// instance by mistake) from reading the same photo.
	sqlPhotoClaim = `
UPDATE photos
   SET status = 'reading', updated_at = now()
 WHERE id = (SELECT id FROM photos WHERE status = 'queued' ORDER BY id LIMIT 1 FOR UPDATE SKIP LOCKED)
RETURNING ` + photoColumns

	sqlPhotoRequeue = `UPDATE photos SET status = 'queued', updated_at = now() WHERE status = 'reading'`

	sqlPhotoDelete = `DELETE FROM photos WHERE user_id = $1 AND id = $2`
)

// scanPhoto reads one photos row in photoColumns order.
func scanPhoto(r rowScanner) (*domain.Photo, error) {
	var (
		p                       domain.Photo
		period                  time.Time
		meter                   string
		readingID               *int64
		readers, tried, failure []string
	)
	err := r.Scan(&p.ID, &p.UserID, &p.ChatID, &p.MessageID, &p.ReplyID, &p.FileID, &p.FileUniqueID, &p.Image, &p.Caption,
		&p.Purpose, &period, &p.Status, &meter, &p.MeterChosen, &p.Value, &p.Kind, &p.ReadBy, &p.Model, &p.Confidence,
		&readers, &tried, &failure, &readingID, &p.CreatedAt, &p.UpdatedAt)
	if err != nil {
		return nil, err
	}
	p.Period = domain.PeriodOf(period)
	p.Meter = domain.MeterType(meter)
	p.Readers, p.Tried, p.Failures = readers, tried, failure
	if readingID != nil {
		p.ReadingID = *readingID
	}
	return &p, nil
}

// Create implements domain.PhotoRepository. An empty status means queued,
// an empty purpose auto.
func (r *Photos) Create(ctx context.Context, p *domain.Photo) error {
	if p.Status == "" {
		p.Status = domain.PhotoQueued
	}
	if p.Purpose == "" {
		p.Purpose = domain.PhotoAuto
	}
	err := r.pool.QueryRow(ctx, sqlPhotoInsert,
		p.UserID, p.ChatID, p.MessageID, p.ReplyID, p.FileID, p.FileUniqueID, p.Image, p.Caption,
		p.Purpose, p.Period.Date(), p.Status, string(p.Meter), p.MeterChosen, p.Value, p.Kind, p.ReadBy, p.Model, p.Confidence,
		nonNilStrings(p.Readers), nonNilStrings(p.Tried), nonNilStrings(p.Failures), nullableID(p.ReadingID),
	).Scan(&p.ID, &p.CreatedAt, &p.UpdatedAt)
	if err != nil {
		return wrapErr("create photo", err)
	}
	return nil
}

// Get implements domain.PhotoRepository.
func (r *Photos) Get(ctx context.Context, userID, id int64) (*domain.Photo, error) {
	p, err := scanPhoto(r.pool.QueryRow(ctx, sqlPhotoGet, userID, id))
	if err != nil {
		return nil, wrapErr("get photo", err)
	}
	return p, nil
}

// Update implements domain.PhotoRepository.
func (r *Photos) Update(ctx context.Context, p *domain.Photo) error {
	err := r.pool.QueryRow(ctx, sqlPhotoUpdate,
		p.ID, p.ReplyID, p.Image, p.Period.Date(), p.Status, string(p.Meter), p.MeterChosen, p.Value,
		p.Kind, p.ReadBy, p.Model, p.Confidence, nonNilStrings(p.Readers), nonNilStrings(p.Tried),
		nonNilStrings(p.Failures), nullableID(p.ReadingID),
	).Scan(&p.UpdatedAt)
	if err != nil {
		return wrapErr("update photo", err)
	}
	return nil
}

// Claim implements domain.PhotoRepository.
func (r *Photos) Claim(ctx context.Context) (*domain.Photo, error) {
	p, err := scanPhoto(r.pool.QueryRow(ctx, sqlPhotoClaim))
	if err != nil {
		return nil, wrapErr("claim photo", err)
	}
	return p, nil
}

// Requeue implements domain.PhotoRepository.
func (r *Photos) Requeue(ctx context.Context) (int64, error) {
	tag, err := r.pool.Exec(ctx, sqlPhotoRequeue)
	if err != nil {
		return 0, wrapErr("requeue photos", err)
	}
	return tag.RowsAffected(), nil
}

// Delete implements domain.PhotoRepository.
func (r *Photos) Delete(ctx context.Context, userID, id int64) error {
	return execAffecting(ctx, r.pool, "delete photo", sqlPhotoDelete, userID, id)
}

// nonNilStrings returns s, or an empty slice for nil, so TEXT[] NOT NULL
// columns never receive NULL.
func nonNilStrings(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}

// nullableID maps the zero id to NULL.
func nullableID(id int64) *int64 {
	if id == 0 {
		return nil
	}
	return &id
}
