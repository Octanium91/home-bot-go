package service

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"github.com/Octanium91/home-bot-go/internal/domain"
	"github.com/Octanium91/home-bot-go/internal/journal"
)

// Photos keeps the photos sent to the bot (stored before they are read, see
// domain.Photo) and records the meter readings and the bills confirmed from
// them.
type Photos struct {
	repos  *domain.Repositories
	meters *Meters
	bills  *Bills
}

// NewPhotos creates the Photos service; meters records the readings, bills
// the bills of the receipts.
func NewPhotos(repos *domain.Repositories, meters *Meters, bills *Bills) *Photos {
	return &Photos{repos: repos, meters: meters, bills: bills}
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
	if p.SentBy == 0 {
		p.SentBy = domain.ActorFrom(ctx)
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

// Delete forgets a photo of the user (and the photos of its album that
// follow it); a reading or a bill recorded from it stays.
func (s *Photos) Delete(ctx context.Context, p *domain.Photo) error {
	if err := s.repos.Photos.Delete(ctx, p.UserID, p.ID); err != nil {
		return fmt.Errorf("delete photo %d of user %d: %w", p.ID, p.UserID, err)
	}
	details := map[string]any{"photo_id": p.ID, "status": string(p.Status), "kind": p.Kind, "period": p.Period.String()}
	if p.Meter != "" {
		details["meter"] = string(p.Meter)
	}
	journal.Record(ctx, s.repos.Journal, domain.JournalEntry{
		UserID: p.UserID, Category: domain.JournalFinance, Type: domain.EntryPhotoDeleted, Details: details,
	})
	return nil
}

// Image returns the downloaded copy of a photo (nil when there is none).
func (s *Photos) Image(ctx context.Context, id int64) ([]byte, error) {
	img, err := s.repos.Photos.Image(ctx, id)
	if err != nil {
		return nil, fmt.Errorf("image of photo %d: %w", id, err)
	}
	return img, nil
}

// SetImage stores (nil: drops) the downloaded copy of a photo.
func (s *Photos) SetImage(ctx context.Context, id int64, image []byte) error {
	if err := s.repos.Photos.SetImage(ctx, id, image); err != nil {
		return fmt.Errorf("store the image of photo %d: %w", id, err)
	}
	return nil
}

// SetCard records which message carries the card of a photo and whether it
// still has to reach the user.
func (s *Photos) SetCard(ctx context.Context, id int64, replyID int, pending bool) error {
	if err := s.repos.Photos.SetCard(ctx, id, replyID, pending); err != nil {
		return fmt.Errorf("store the card of photo %d: %w", id, err)
	}
	return nil
}

// Transition moves a photo to status to when it is in one of from, and
// reports whether it did.
func (s *Photos) Transition(ctx context.Context, id int64, to domain.PhotoStatus, from ...domain.PhotoStatus) (bool, error) {
	ok, err := s.repos.Photos.Transition(ctx, id, to, from...)
	if err != nil {
		return false, fmt.Errorf("move photo %d to %s: %w", id, to, err)
	}
	return ok, nil
}

// PendingCards returns photos whose card still has to reach the user.
func (s *Photos) PendingCards(ctx context.Context, limit int) ([]*domain.Photo, error) {
	ps, err := s.repos.Photos.PendingCards(ctx, limit)
	if err != nil {
		return nil, fmt.Errorf("pending photo cards: %w", err)
	}
	return ps, nil
}

// Album returns the photos of an album of the user, oldest first.
func (s *Photos) Album(ctx context.Context, userID int64, groupID string) ([]*domain.Photo, error) {
	ps, err := s.repos.Photos.Album(ctx, userID, groupID)
	if err != nil {
		return nil, fmt.Errorf("album %q of user %d: %w", groupID, userID, err)
	}
	return ps, nil
}

// Hold keeps the queued photos of an album waiting until the given time:
// the rest of the album may still be on its way.
func (s *Photos) Hold(ctx context.Context, userID int64, groupID string, until time.Time) error {
	if err := s.repos.Photos.Hold(ctx, userID, groupID, until); err != nil {
		return fmt.Errorf("hold album %q of user %d: %w", groupID, userID, err)
	}
	return nil
}

// Ahead counts the photos queued or being read before the photo with id
// beforeID (every one when it is 0), the album groupID of the user apart.
func (s *Photos) Ahead(ctx context.Context, userID int64, groupID string, beforeID int64) (int, error) {
	n, err := s.repos.Photos.Ahead(ctx, userID, groupID, beforeID)
	if err != nil {
		return 0, fmt.Errorf("count the photos ahead: %w", err)
	}
	return n, nil
}

// Waiting returns up to limit photos whose card waits for its check, last
// touched between from and to, brought back fewer than maxNudges times.
func (s *Photos) Waiting(ctx context.Context, from, to time.Time, maxNudges, limit int) ([]*domain.Photo, error) {
	ps, err := s.repos.Photos.Waiting(ctx, from, to, maxNudges, limit)
	if err != nil {
		return nil, fmt.Errorf("load the photos waiting for a check: %w", err)
	}
	return ps, nil
}

// Nudged records that the card of the photo was brought back at at.
func (s *Photos) Nudged(ctx context.Context, id int64, at time.Time) error {
	if err := s.repos.Photos.Nudged(ctx, id, at); err != nil {
		return fmt.Errorf("record the nudge of photo %d: %w", id, err)
	}
	return nil
}

// Next takes the oldest queued photo that is due for reading
// (domain.ErrNotFound when none is).
func (s *Photos) Next(ctx context.Context) (*domain.Photo, error) {
	p, err := s.repos.Photos.Claim(ctx)
	if err != nil {
		return nil, fmt.Errorf("next photo: %w", err)
	}
	return p, nil
}

// Requeue puts the photos whose reading was cut short (the bot stopped, a
// write failed) and that were last touched before the given time back into
// the queue.
func (s *Photos) Requeue(ctx context.Context, before time.Time) (int64, error) {
	n, err := s.repos.Photos.Requeue(ctx, before)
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
	if p.AsReceipt {
		details["as_receipt"] = true
	}
	if r := p.Receipt; r != nil {
		details["amount"], details["currency"] = r.Amount, string(r.Currency)
		if len(r.Items) > 0 {
			details["items"] = len(r.Items)
		}
		if r.Photos > 1 {
			details["photos"] = r.Photos
		}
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
// another one; the photo is attached to the reading either way (its file id)
// and its downloaded copy is dropped.
//
// The photo is moved to done before the reading is recorded (and back when
// recording fails), so two confirmations racing each other, or one retried
// after a failed write, can never record the reading twice.
func (s *Photos) Confirm(ctx context.Context, p *domain.Photo, value float64) (*domain.MeterReading, error) {
	if p.Status != domain.PhotoReview && p.Status != domain.PhotoManual {
		return nil, invalid(ReasonPhoto)
	}
	if !p.Meter.Valid() {
		return nil, invalid(ReasonMeter)
	}
	if !finite(value) || value < 0 || value > MaxMeterValue {
		return nil, invalid(ReasonValue)
	}
	claimed, err := s.Transition(ctx, p.ID, domain.PhotoDone, domain.PhotoReview, domain.PhotoManual)
	if err != nil {
		return nil, err
	}
	if !claimed {
		return nil, invalid(ReasonPhoto)
	}
	source := domain.SourceManual
	if p.ReadBy != "" && p.Value != nil && *p.Value == value {
		source = domain.SourceOCR
	}
	r, err := s.meters.Record(ctx, p.UserID, p.Period, p.Meter, value, source, p.FileID)
	if err != nil {
		if _, rerr := s.Transition(context.WithoutCancel(ctx), p.ID, p.Status, domain.PhotoDone); rerr != nil {
			slog.Error("service: put the photo back after a failed reading", "photo", p.ID, "err", rerr)
		}
		return nil, err
	}
	p.Status, p.Value, p.ReadingID = domain.PhotoDone, &value, r.ID
	if err := s.Update(context.WithoutCancel(ctx), p); err != nil {
		// The reading is recorded and the photo done; only the link to the
		// reading is missing.
		slog.Warn("service: link the reading to its photo", "photo", p.ID, "reading", r.ID, "err", err)
	}
	s.dropImages(context.WithoutCancel(ctx), p)
	return r, nil
}

// ReceiptBill is one bill recorded from a receipt.
type ReceiptBill struct {
	Category domain.UtilityCategory
	Amount   int64
	Currency domain.Currency
	Period   domain.Period
	PaidAt   time.Time
	Note     string
}

// SaveReceipt records bills (source "ocr") from the receipt of photo p,
// which waits on its card (PhotoReview), and marks the photo done; its copy
// and those of the other photos of its album are dropped.
//
// The photo is moved to done before the first bill is recorded, so a double
// tap, or a press retried after a failed write, never records a bill twice
// (ReasonPhoto: saved already, or no longer waiting). When a bill cannot be
// stored the photo waits again; perService tells that bills[i] is item i of
// the receipt, and the services stored before the failure then leave the
// receipt so that saving it again does not record them twice.
func (s *Photos) SaveReceipt(ctx context.Context, p *domain.Photo, bills []ReceiptBill, perService bool) ([]*domain.Payment, error) {
	if p.Status != domain.PhotoReview || p.Receipt == nil || len(bills) == 0 ||
		(perService && len(bills) != len(p.Receipt.Items)) {
		return nil, invalid(ReasonPhoto)
	}
	claimed, err := s.Transition(ctx, p.ID, domain.PhotoDone, domain.PhotoReview)
	if err != nil {
		return nil, err
	}
	if !claimed {
		return nil, invalid(ReasonPhoto)
	}
	pays := make([]*domain.Payment, 0, len(bills))
	for i, bl := range bills {
		pay, err := s.bills.Add(ctx, p.UserID, bl.Category, bl.Amount, bl.Currency, bl.Period, bl.PaidAt, bl.Note, domain.SourceOCR)
		if err != nil {
			s.reopenReceipt(context.WithoutCancel(ctx), p, perService, i)
			return pays, err
		}
		pays = append(pays, pay)
	}
	p.Status = domain.PhotoDone
	s.dropImages(context.WithoutCancel(ctx), p)
	return pays, nil
}

// reopenReceipt puts the receipt of p back on its card after its save broke
// off with saved bills recorded; per service, those leave the receipt. When
// that write fails too, a receipt with nothing saved still goes back (its
// status alone); one with services saved stays done rather than risk saving
// them twice.
func (s *Photos) reopenReceipt(ctx context.Context, p *domain.Photo, perService bool, saved int) {
	full := *p
	p.Status = domain.PhotoReview
	if perService && saved > 0 {
		r := *p.Receipt
		r.Items = append([]domain.ReceiptItem(nil), r.Items[saved:]...)
		r.Amount, r.Fee = 0, 0
		for _, it := range r.Items {
			r.Amount += it.Amount
			r.Fee += it.Fee
		}
		if len(r.Items) == 1 {
			// One service left: a plain bill of its utility.
			r.Category, r.Items = r.Items[0].Category, nil
		}
		p.Receipt = &r
	}
	err := s.repos.Photos.Update(ctx, p)
	if err == nil {
		return
	}
	slog.Error("service: put the receipt back on its card", "photo", p.ID, "saved", saved, "err", err)
	if saved == 0 {
		if _, err := s.Transition(ctx, p.ID, domain.PhotoReview, domain.PhotoDone); err == nil {
			return
		}
	}
	*p = full
}

// dropImages forgets the downloaded copies of a photo that is done with:
// its own and those of the photos of its album that follow it. A copy needed
// again (read again) is downloaded anew by its file id.
func (s *Photos) dropImages(ctx context.Context, p *domain.Photo) {
	ids := []int64{p.ID}
	if p.GroupID != "" {
		album, err := s.repos.Photos.Album(ctx, p.UserID, p.GroupID)
		if err != nil {
			slog.Warn("service: load the album of a saved receipt", "photo", p.ID, "err", err)
		}
		for _, q := range album {
			if q.LeadID == p.ID {
				ids = append(ids, q.ID)
			}
		}
	}
	for _, id := range ids {
		if err := s.repos.Photos.SetImage(ctx, id, nil); err != nil {
			slog.Warn("service: drop the copy of a saved receipt", "photo", id, "err", err)
		}
	}
}
