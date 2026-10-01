package service

import (
	"context"
	"fmt"
	"time"

	"github.com/Octanium91/home-bot-go/internal/domain"
	"github.com/Octanium91/home-bot-go/internal/journal"
)

// Photos keeps the photos sent to the bot (stored before they are read, see
// domain.Photo) and records the meter readings confirmed from them.
type Photos struct {
	repos  *domain.Repositories
	meters *Meters
}

// NewPhotos creates the Photos service; meters records the readings.
func NewPhotos(repos *domain.Repositories, meters *Meters) *Photos {
	return &Photos{repos: repos, meters: meters}
}

// Save stores a new photo: queued for the readers unless p.Status says
// otherwise (PhotoManual when nobody can read it).
func (s *Photos) Save(ctx context.Context, p *domain.Photo) error {
	switch {
	case p == nil || p.UserID <= 0:
		return invalid(ReasonUser)
	case p.FileID == "":
		return invalid(ReasonPhoto)
	case p.Period.IsZero():
		return invalid(ReasonPeriod)
	case p.Meter != "" && !p.Meter.Valid():
		return invalid(ReasonMeter)
	}
	if err := s.repos.Photos.Create(ctx, p); err != nil {
		return fmt.Errorf("save photo of user %d: %w", p.UserID, err)
	}
	return nil
}

// Get returns a photo of the user (domain.ErrNotFound for anyone else's).
func (s *Photos) Get(ctx context.Context, userID, id int64) (*domain.Photo, error) {
	p, err := s.repos.Photos.Get(ctx, userID, id)
	if err != nil {
		return nil, fmt.Errorf("photo %d of user %d: %w", id, userID, err)
	}
	return p, nil
}

// Update saves the photo.
func (s *Photos) Update(ctx context.Context, p *domain.Photo) error {
	if err := s.repos.Photos.Update(ctx, p); err != nil {
		return fmt.Errorf("update photo %d: %w", p.ID, err)
	}
	return nil
}

// Delete forgets a photo of the user; a reading recorded from it stays.
func (s *Photos) Delete(ctx context.Context, userID, id int64) error {
	if err := s.repos.Photos.Delete(ctx, userID, id); err != nil {
		return fmt.Errorf("delete photo %d of user %d: %w", id, userID, err)
	}
	return nil
}

// Next takes the oldest queued photo for reading (domain.ErrNotFound when
// the queue is empty).
func (s *Photos) Next(ctx context.Context) (*domain.Photo, error) {
	p, err := s.repos.Photos.Claim(ctx)
	if err != nil {
		return nil, fmt.Errorf("next photo: %w", err)
	}
	return p, nil
}

// Requeue puts the photos whose reading was cut short (the bot stopped)
// back into the queue.
func (s *Photos) Requeue(ctx context.Context) (int64, error) {
	n, err := s.repos.Photos.Requeue(ctx)
	if err != nil {
		return 0, fmt.Errorf("requeue photos: %w", err)
	}
	return n, nil
}

// RecordRead journals the outcome of reading a photo: who read what (or
// why nobody could), and how long it took.
func (s *Photos) RecordRead(ctx context.Context, p *domain.Photo, elapsed time.Duration) {
	details := map[string]any{
		"photo_id": p.ID, "purpose": string(p.Purpose), "kind": p.Kind, "period": p.Period.String(),
		"seconds": elapsed.Round(100 * time.Millisecond).Seconds(),
	}
	if p.ReadBy != "" {
		details["reader"], details["model"] = p.ReadBy, p.Model
	}
	if p.Meter != "" {
		details["meter"] = string(p.Meter)
	}
	if p.Value != nil {
		details["value"] = *p.Value
	}
	if len(p.Failures) > 0 {
		details["failures"] = p.Failures
	}
	journal.Record(ctx, s.repos.Journal, domain.JournalEntry{
		UserID: p.UserID, Category: domain.JournalFinance, Type: domain.EntryPhotoRead, Details: details,
	})
}

// Confirm records the meter reading of a photo waiting for the user
// (PhotoReview or PhotoManual) and marks the photo done. The source is
// "ocr" when value is what the reader read, "manual" when the user typed
// another one; the photo is attached to the reading either way.
func (s *Photos) Confirm(ctx context.Context, p *domain.Photo, value float64) (*domain.MeterReading, error) {
	if p.Status != domain.PhotoReview && p.Status != domain.PhotoManual {
		return nil, invalid(ReasonPhoto)
	}
	if !p.Meter.Valid() {
		return nil, invalid(ReasonMeter)
	}
	source := domain.SourceManual
	if p.ReadBy != "" && p.Value != nil && *p.Value == value {
		source = domain.SourceOCR
	}
	r, err := s.meters.Record(ctx, p.UserID, p.Period, p.Meter, value, source, p.FileID)
	if err != nil {
		return nil, err
	}
	p.Status, p.Value, p.ReadingID = domain.PhotoDone, &value, r.ID
	if err := s.Update(ctx, p); err != nil {
		return r, err
	}
	return r, nil
}
