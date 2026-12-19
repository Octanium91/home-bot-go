package postgres

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Octanium91/home-bot-go/internal/domain"
)

// Photos implements domain.PhotoRepository on the photos table. The image
// (up to 10 MB) is stored and loaded on its own (Image / SetImage), so that
// reading a card or pressing a button never moves it.
type Photos struct {
	pool *pgxpool.Pool
}

const photoColumns = `id, user_id, chat_id, message_id, reply_id, file_id, file_unique_id, caption, group_id,
       purpose, period, status, meter_type, meter_chosen, value, kind, read_by, model, confidence,
       readers, tried, failures, receipt, attempts, retry_at, card_pending, reading_id, lead_id,
       COALESCE(sent_by, 0), nudged_at, nudges, as_receipt, bill_period, created_at, updated_at`

const (
	sqlPhotoInsert = `
INSERT INTO photos (user_id, chat_id, message_id, reply_id, file_id, file_unique_id, image, caption, group_id,
                    purpose, period, status, meter_type, meter_chosen, value, kind, read_by, model, confidence,
                    readers, tried, failures, receipt, attempts, retry_at, card_pending, reading_id, lead_id, sent_by,
                    as_receipt, bill_period)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16, $17, $18, $19, $20, $21, $22, $23,
        $24, $25, $26, $27, $28, $29, $30, $31)
RETURNING id, created_at, updated_at`

	sqlPhotoGet = `
SELECT ` + photoColumns + `
  FROM photos
 WHERE user_id = $1 AND id = $2`

	sqlPhotoUpdate = `
UPDATE photos
   SET reply_id = $2, period = $3, status = $4, meter_type = $5, meter_chosen = $6, value = $7,
       kind = $8, read_by = $9, model = $10, confidence = $11, readers = $12, tried = $13,
       failures = $14, receipt = $15, attempts = $16, retry_at = $17, card_pending = $18,
       reading_id = $19, lead_id = $20, chat_id = $21, message_id = $22, sent_by = $23, updated_at = now()
 WHERE id = $1
RETURNING updated_at`

	sqlPhotoImage    = `SELECT image FROM photos WHERE id = $1`
	sqlPhotoSetImage = `UPDATE photos SET image = $2 WHERE id = $1`
	sqlPhotoSetCard  = `UPDATE photos SET reply_id = $2, card_pending = $3 WHERE id = $1`

	sqlPhotoTransition = `
UPDATE photos SET status = $2, updated_at = now() WHERE id = $1 AND status = ANY($3)`

	// The oldest queued photo that is due; SKIP LOCKED keeps two workers (a
	// second bot instance by mistake) from reading the same photo.
	sqlPhotoClaim = `
UPDATE photos
   SET status = 'reading', updated_at = now()
 WHERE id = (SELECT id FROM photos
              WHERE status = 'queued' AND (retry_at IS NULL OR retry_at <= now())
              ORDER BY id LIMIT 1 FOR UPDATE SKIP LOCKED)
RETURNING ` + photoColumns

	sqlPhotoRequeue = `
UPDATE photos SET status = 'queued', updated_at = now() WHERE status = 'reading' AND updated_at < $1`

	sqlPhotoPendingCards = `
SELECT ` + photoColumns + `
  FROM photos
 WHERE card_pending
 ORDER BY id
 LIMIT $1`

	sqlPhotoAlbum = `
SELECT ` + photoColumns + `
  FROM photos
 WHERE user_id = $1 AND group_id = $2 AND group_id <> ''
 ORDER BY id`

	sqlPhotoHold = `
UPDATE photos SET retry_at = $3 WHERE user_id = $1 AND group_id = $2 AND group_id <> '' AND status = 'queued'`

	// The photos of the album that follow the deleted one go with it
	// (lead_id ON DELETE CASCADE).
	sqlPhotoDelete = `DELETE FROM photos WHERE user_id = $1 AND id = $2`

	sqlPhotoAhead = `
SELECT count(*)
  FROM photos
 WHERE status IN ('queued', 'reading') AND ($3::bigint = 0 OR id < $3)
   AND NOT (user_id = $1 AND group_id = $2 AND group_id <> '')`

	sqlPhotoWaiting = `
SELECT ` + photoColumns + `
  FROM photos
 WHERE status IN ('review', 'manual') AND NOT card_pending AND reply_id <> 0 AND lead_id IS NULL
   AND updated_at > $1 AND updated_at < $2 AND nudges < $3
 ORDER BY id
 LIMIT $4`

	sqlPhotoNudged = `UPDATE photos SET nudged_at = $2, nudges = nudges + 1 WHERE id = $1`
)

// scanPhoto reads one photos row in photoColumns order.
func scanPhoto(r rowScanner) (*domain.Photo, error) {
	var (
		p                       domain.Photo
		period                  time.Time
		meter                   string
		readingID, leadID       *int64
		retryAt, nudgedAt, bill *time.Time
		receipt                 []byte
		readers, tried, failure []string
	)
	err := r.Scan(&p.ID, &p.UserID, &p.ChatID, &p.MessageID, &p.ReplyID, &p.FileID, &p.FileUniqueID, &p.Caption, &p.GroupID,
		&p.Purpose, &period, &p.Status, &meter, &p.MeterChosen, &p.Value, &p.Kind, &p.ReadBy, &p.Model, &p.Confidence,
		&readers, &tried, &failure, &receipt, &p.Attempts, &retryAt, &p.CardPending, &readingID, &leadID,
		&p.SentBy, &nudgedAt, &p.Nudges, &p.AsReceipt, &bill, &p.CreatedAt, &p.UpdatedAt)
	if err != nil {
		return nil, err
	}
	p.Period = domain.PeriodOf(period)
	p.Meter = domain.MeterType(meter)
	p.Readers, p.Tried, p.Failures = readers, tried, failure
	if readingID != nil {
		p.ReadingID = *readingID
	}
	if leadID != nil {
		p.LeadID = *leadID
	}
	if retryAt != nil {
		p.RetryAt = *retryAt
	}
	if nudgedAt != nil {
		p.NudgedAt = *nudgedAt
	}
	if bill != nil {
		p.BillPeriod = domain.PeriodOf(*bill)
	}
	if len(receipt) > 0 && string(receipt) != "null" {
		p.Receipt = new(domain.Receipt)
		if err := json.Unmarshal(receipt, p.Receipt); err != nil {
			return nil, fmt.Errorf("decode the receipt of photo %d: %w", p.ID, err)
		}
	}
	return &p, nil
}

// receiptJSON encodes the receipt of a photo (NULL when there is none).
func receiptJSON(p *domain.Photo) ([]byte, error) {
	if p.Receipt == nil {
		return nil, nil
	}
	data, err := json.Marshal(p.Receipt)
	if err != nil {
		return nil, fmt.Errorf("encode the receipt of photo %d: %w", p.ID, err)
	}
	return data, nil
}

// billPeriod is the month the sender chose for the bill of a receipt (NULL
// when none was chosen).
func billPeriod(p *domain.Photo) *time.Time {
	if p.BillPeriod.IsZero() {
		return nil
	}
	t := p.BillPeriod.Date()
	return &t
}

// nullableTime maps the zero time to NULL.
func nullableTime(t time.Time) *time.Time {
	if t.IsZero() {
		return nil
	}
	return &t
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
	receipt, err := receiptJSON(p)
	if err != nil {
		return err
	}
	err = r.pool.QueryRow(ctx, sqlPhotoInsert,
		p.UserID, p.ChatID, p.MessageID, p.ReplyID, p.FileID, p.FileUniqueID, p.Image, p.Caption, p.GroupID,
		p.Purpose, p.Period.Date(), p.Status, string(p.Meter), p.MeterChosen, p.Value, p.Kind, p.ReadBy, p.Model, p.Confidence,
		nonNilStrings(p.Readers), nonNilStrings(p.Tried), nonNilStrings(p.Failures), receipt, p.Attempts,
		nullableTime(p.RetryAt), p.CardPending, nullableID(p.ReadingID), nullableID(p.LeadID), nullableID(p.SentBy),
		p.AsReceipt, billPeriod(p),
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
	receipt, err := receiptJSON(p)
	if err != nil {
		return err
	}
	err = r.pool.QueryRow(ctx, sqlPhotoUpdate,
		p.ID, p.ReplyID, p.Period.Date(), p.Status, string(p.Meter), p.MeterChosen, p.Value,
		p.Kind, p.ReadBy, p.Model, p.Confidence, nonNilStrings(p.Readers), nonNilStrings(p.Tried),
		nonNilStrings(p.Failures), receipt, p.Attempts, nullableTime(p.RetryAt), p.CardPending, nullableID(p.ReadingID),
		nullableID(p.LeadID), p.ChatID, p.MessageID, nullableID(p.SentBy),
	).Scan(&p.UpdatedAt)
	if err != nil {
		return wrapErr("update photo", err)
	}
	return nil
}

// Image implements domain.PhotoRepository.
func (r *Photos) Image(ctx context.Context, id int64) ([]byte, error) {
	var image []byte
	if err := r.pool.QueryRow(ctx, sqlPhotoImage, id).Scan(&image); err != nil {
		return nil, wrapErr("load photo image", err)
	}
	return image, nil
}

// SetImage implements domain.PhotoRepository.
func (r *Photos) SetImage(ctx context.Context, id int64, image []byte) error {
	return execAffecting(ctx, r.pool, "store photo image", sqlPhotoSetImage, id, image)
}

// SetCard implements domain.PhotoRepository.
func (r *Photos) SetCard(ctx context.Context, id int64, replyID int, pending bool) error {
	return execAffecting(ctx, r.pool, "store photo card", sqlPhotoSetCard, id, replyID, pending)
}

// Transition implements domain.PhotoRepository.
func (r *Photos) Transition(ctx context.Context, id int64, to domain.PhotoStatus, from ...domain.PhotoStatus) (bool, error) {
	names := make([]string, 0, len(from))
	for _, s := range from {
		names = append(names, string(s))
	}
	tag, err := r.pool.Exec(ctx, sqlPhotoTransition, id, to, names)
	if err != nil {
		return false, wrapErr("change photo status", err)
	}
	return tag.RowsAffected() == 1, nil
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
func (r *Photos) Requeue(ctx context.Context, before time.Time) (int64, error) {
	tag, err := r.pool.Exec(ctx, sqlPhotoRequeue, before)
	if err != nil {
		return 0, wrapErr("requeue photos", err)
	}
	return tag.RowsAffected(), nil
}

// PendingCards implements domain.PhotoRepository.
func (r *Photos) PendingCards(ctx context.Context, limit int) ([]*domain.Photo, error) {
	return queryAll(ctx, r.pool, "pending photo cards", scanPhoto, sqlPhotoPendingCards, limitOrDefault(limit, 20))
}

// Album implements domain.PhotoRepository.
func (r *Photos) Album(ctx context.Context, userID int64, groupID string) ([]*domain.Photo, error) {
	return queryAll(ctx, r.pool, "album photos", scanPhoto, sqlPhotoAlbum, userID, groupID)
}

// Hold implements domain.PhotoRepository.
func (r *Photos) Hold(ctx context.Context, userID int64, groupID string, until time.Time) error {
	if _, err := r.pool.Exec(ctx, sqlPhotoHold, userID, groupID, until); err != nil {
		return wrapErr("hold album photos", err)
	}
	return nil
}

// Delete implements domain.PhotoRepository.
func (r *Photos) Delete(ctx context.Context, userID, id int64) error {
	return execAffecting(ctx, r.pool, "delete photo", sqlPhotoDelete, userID, id)
}

// Ahead implements domain.PhotoRepository.
func (r *Photos) Ahead(ctx context.Context, userID int64, groupID string, beforeID int64) (int, error) {
	var n int
	if err := r.pool.QueryRow(ctx, sqlPhotoAhead, userID, groupID, beforeID).Scan(&n); err != nil {
		return 0, wrapErr("count the photos ahead", err)
	}
	return n, nil
}

// Waiting implements domain.PhotoRepository.
func (r *Photos) Waiting(ctx context.Context, from, to time.Time, maxNudges, limit int) ([]*domain.Photo, error) {
	return queryAll(ctx, r.pool, "photos waiting for a check", scanPhoto, sqlPhotoWaiting, from, to, maxNudges, limitOrDefault(limit, 20))
}

// Nudged implements domain.PhotoRepository.
func (r *Photos) Nudged(ctx context.Context, id int64, at time.Time) error {
	return execAffecting(ctx, r.pool, "record a nudge", sqlPhotoNudged, id, at)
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
