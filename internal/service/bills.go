package service

import (
	"context"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/Octanium91/home-bot-go/internal/domain"
	"github.com/Octanium91/home-bot-go/internal/journal"
)

// Bills records utility bills (electricity, gas, water, ...) entered by hand
// or recognised from receipt photos.
type Bills struct {
	repos *domain.Repositories
	// now is overridable in tests.
	now func() time.Time
}

// NewBills creates the Bills service.
func NewBills(repos *domain.Repositories) *Bills {
	return &Bills{repos: repos, now: time.Now}
}

// Add records a utility bill. paidAt zero means "now"; the period defaults
// to the month of paidAt when zero; source "" means manual. The amount must
// be positive and the note at most MaxTextLen characters.
func (b *Bills) Add(ctx context.Context, userID int64, cat domain.UtilityCategory, amountMinor int64, cur domain.Currency, p domain.Period, paidAt time.Time, note string, source domain.PaymentSource) (*domain.Payment, error) {
	if userID <= 0 {
		return nil, invalid(ReasonUser)
	}
	if !cat.Valid() {
		return nil, invalid(ReasonCategory)
	}
	if amountMinor <= 0 {
		return nil, invalid(ReasonAmount)
	}
	if !cur.Valid() {
		return nil, invalid(ReasonCurrency)
	}
	now := b.now()
	if paidAt.IsZero() {
		paidAt = now
	}
	if p.IsZero() {
		p = domain.PeriodOf(paidAt)
	}
	note = strings.TrimSpace(note)
	if utf8.RuneCountInString(note) > MaxTextLen {
		return nil, invalid(ReasonNote)
	}
	source = defaultSource(source)
	if !validSource(source) {
		return nil, invalid(ReasonSource)
	}
	pay := &domain.Payment{
		UserID:    userID,
		Kind:      domain.PaymentUtility,
		Category:  string(cat),
		Amount:    amountMinor,
		Currency:  cur,
		Period:    p,
		PaidAt:    paidAt,
		Note:      note,
		Source:    source,
		CreatedBy: domain.ActorFrom(ctx),
		CreatedAt: now,
	}
	if err := b.repos.Payments.Create(ctx, pay); err != nil {
		return nil, fmt.Errorf("record %s bill of user %d for %s: %w", cat, userID, p, err)
	}
	journal.Record(ctx, b.repos.Journal, domain.JournalEntry{
		UserID: userID, Category: domain.JournalFinance, Type: domain.EntryBillAdded, OccurredAt: now,
		Details: map[string]any{"payment_id": pay.ID, "category": string(cat), "amount": amountMinor,
			"currency": string(cur), "period": p.String(), "source": string(source)},
	})
	return pay, nil
}

// List returns every payment (rent and utilities) recorded for the period,
// ordered by payment date.
func (b *Bills) List(ctx context.Context, userID int64, p domain.Period) ([]*domain.Payment, error) {
	if p.IsZero() {
		return nil, invalid(ReasonPeriod)
	}
	ps, err := b.repos.Payments.List(ctx, domain.PaymentFilter{UserID: userID, From: p, To: p})
	if err != nil {
		return nil, fmt.Errorf("list payments of user %d for %s: %w", userID, p, err)
	}
	return ps, nil
}

// Delete removes one payment owned by the user (domain.ErrNotFound when the
// id does not exist or belongs to someone else).
func (b *Bills) Delete(ctx context.Context, userID, paymentID int64) error {
	return b.remove(ctx, userID, paymentID, map[string]any{"payment_id": paymentID})
}

// Get returns one payment of the user (domain.ErrNotFound otherwise).
func (b *Bills) Get(ctx context.Context, userID, paymentID int64) (*domain.Payment, error) {
	return b.repos.Payments.Get(ctx, userID, paymentID)
}

// Change corrects what a person may correct of a recorded payment: the
// month it is for, the date it was paid and the note (fn sets them on a
// copy); the change goes to the journal with what it was before.
func (b *Bills) Change(ctx context.Context, userID, paymentID int64, fn func(p *domain.Payment)) (*domain.Payment, error) {
	p, err := b.repos.Payments.Get(ctx, userID, paymentID)
	if err != nil {
		return nil, fmt.Errorf("get payment %d of user %d: %w", paymentID, userID, err)
	}
	before := *p
	fn(p)
	if utf8.RuneCountInString(p.Note) > MaxTextLen {
		return nil, invalid(ReasonNote)
	}
	if p.Period.IsZero() || p.PaidAt.IsZero() {
		return nil, invalid(ReasonPeriod)
	}
	if err := b.repos.Payments.Update(ctx, p); err != nil {
		return nil, fmt.Errorf("update payment %d of user %d: %w", paymentID, userID, err)
	}
	details := map[string]any{"payment_id": p.ID}
	if p.Period != before.Period {
		details["period"] = map[string]any{"from": before.Period.String(), "to": p.Period.String()}
	}
	if !p.PaidAt.Equal(before.PaidAt) {
		details["paid_at"] = map[string]any{"from": before.PaidAt.Format(time.DateOnly), "to": p.PaidAt.Format(time.DateOnly)}
	}
	if p.Note != before.Note {
		details["note"] = map[string]any{"from": before.Note, "to": p.Note}
	}
	journal.Record(ctx, b.repos.Journal, domain.JournalEntry{
		UserID: userID, Category: domain.JournalFinance, Type: domain.EntryPaymentChanged, OccurredAt: b.now(),
		Details: details,
	})
	return p, nil
}

// Remove deletes payment p of the user, a bill or a rent payment (a rent
// month is then due again), and journals what it was.
func (b *Bills) Remove(ctx context.Context, userID int64, p *domain.Payment) error {
	return b.remove(ctx, userID, p.ID, map[string]any{
		"payment_id": p.ID, "kind": string(p.Kind), "category": p.Category, "amount": p.Amount,
		"currency": string(p.Currency), "period": p.Period.String(),
	})
}

// Replace deletes bill p of the user that the receipt of photo photoID was
// saved in the place of, and journals it so.
func (b *Bills) Replace(ctx context.Context, userID int64, p *domain.Payment, photoID int64) error {
	return b.remove(ctx, userID, p.ID, map[string]any{
		"payment_id": p.ID, "kind": string(p.Kind), "category": p.Category, "amount": p.Amount,
		"currency": string(p.Currency), "period": p.Period.String(), "replaced_by_photo": photoID,
	})
}

func (b *Bills) remove(ctx context.Context, userID, paymentID int64, details map[string]any) error {
	if err := b.repos.Payments.Delete(ctx, userID, paymentID); err != nil {
		return fmt.Errorf("delete payment %d of user %d: %w", paymentID, userID, err)
	}
	journal.Record(ctx, b.repos.Journal, domain.JournalEntry{
		UserID: userID, Category: domain.JournalFinance, Type: domain.EntryPaymentDeleted, OccurredAt: b.now(),
		Details: details,
	})
	return nil
}
