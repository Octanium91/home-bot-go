package service

import (
	"context"
	"fmt"
	"time"

	"github.com/Octanium91/home-bot-go/internal/domain"
	"github.com/Octanium91/home-bot-go/internal/journal"
)

// Meters records utility meter readings and their submission to the provider.
type Meters struct {
	repos *domain.Repositories
	// now is overridable in tests.
	now func() time.Time
}

// NewMeters creates the Meters service.
func NewMeters(repos *domain.Repositories) *Meters {
	return &Meters{repos: repos, now: time.Now}
}

// historyDepth is how many past periods PreviousBefore inspects when looking
// for the last reading before a period.
const historyDepth = 24

// Record stores one meter value for the period. photoFileID is the Telegram
// file id of the photo the value was recognised from (empty for manual
// input); source "" means manual. The value must be a finite number in
// 0..MaxMeterValue (ReasonValue otherwise).
func (m *Meters) Record(ctx context.Context, userID int64, p domain.Period, meter domain.MeterType, value float64, source domain.PaymentSource, photoFileID string) (*domain.MeterReading, error) {
	if userID <= 0 {
		return nil, invalid(ReasonUser)
	}
	if p.IsZero() {
		return nil, invalid(ReasonPeriod)
	}
	if !meter.Valid() {
		return nil, invalid(ReasonMeter)
	}
	if !finite(value) || value < 0 || value > MaxMeterValue {
		return nil, invalid(ReasonValue)
	}
	source = defaultSource(source)
	if !validSource(source) {
		return nil, invalid(ReasonSource)
	}
	now := m.now()
	r := &domain.MeterReading{
		UserID:      userID,
		Meter:       meter,
		Value:       value,
		Period:      p,
		TakenAt:     now,
		Source:      source,
		PhotoFileID: photoFileID,
		CreatedAt:   now,
	}
	if err := m.repos.MeterReadings.Create(ctx, r); err != nil {
		return nil, fmt.Errorf("record %s reading of user %d for %s: %w", meter, userID, p, err)
	}
	journal.Record(ctx, m.repos.Journal, domain.JournalEntry{
		UserID: userID, Category: domain.JournalFinance, Type: domain.EntryMeterReading, OccurredAt: now,
		Details: map[string]any{"meter": string(meter), "value": value, "period": p.String(), "source": string(source)},
	})
	return r, nil
}

// Readings returns every reading recorded for the period.
func (m *Meters) Readings(ctx context.Context, userID int64, p domain.Period) ([]*domain.MeterReading, error) {
	rs, err := m.repos.MeterReadings.ListByPeriod(ctx, userID, p)
	if err != nil {
		return nil, fmt.Errorf("list readings of user %d for %s: %w", userID, p, err)
	}
	return rs, nil
}

// Previous returns the most recent reading of the meter (any period) so the
// bot can show the consumption delta while the user types a new value.
// It returns domain.ErrNotFound when the meter has no readings yet.
func (m *Meters) Previous(ctx context.Context, userID int64, meter domain.MeterType) (*domain.MeterReading, error) {
	if !meter.Valid() {
		return nil, invalid(ReasonMeter)
	}
	r, err := m.repos.MeterReadings.Latest(ctx, userID, meter)
	if err != nil {
		return nil, fmt.Errorf("latest %s reading of user %d: %w", meter, userID, err)
	}
	return r, nil
}

// PreviousBefore returns the newest reading of the meter taken for a period
// strictly before p (domain.ErrNotFound when there is none). Unlike
// Previous it ignores values already entered for p itself, which matters
// when the user re-enters a reading for the current month.
func (m *Meters) PreviousBefore(ctx context.Context, userID int64, meter domain.MeterType, p domain.Period) (*domain.MeterReading, error) {
	if !meter.Valid() {
		return nil, invalid(ReasonMeter)
	}
	hist, err := m.repos.MeterReadings.History(ctx, userID, meter, historyDepth)
	if err != nil {
		return nil, fmt.Errorf("history of %s readings of user %d: %w", meter, userID, err)
	}
	for _, r := range hist { // newest first
		if r.Period.Before(p) {
			return r, nil
		}
	}
	return nil, fmt.Errorf("previous %s reading of user %d before %s: %w", meter, userID, p, domain.ErrNotFound)
}

// History returns the last limit readings of the meter, newest first.
func (m *Meters) History(ctx context.Context, userID int64, meter domain.MeterType, limit int) ([]*domain.MeterReading, error) {
	if !meter.Valid() {
		return nil, invalid(ReasonMeter)
	}
	if limit <= 0 {
		limit = 12
	}
	hist, err := m.repos.MeterReadings.History(ctx, userID, meter, limit)
	if err != nil {
		return nil, fmt.Errorf("history of %s readings of user %d: %w", meter, userID, err)
	}
	return hist, nil
}

// Consumption returns cur.Value - prev.Value, i.e. the units consumed
// between two readings. It returns 0 when either reading is nil. A negative
// result means the meter was replaced or reset; callers decide how to show it.
func (m *Meters) Consumption(prev, cur *domain.MeterReading) float64 {
	if prev == nil || cur == nil {
		return 0
	}
	return cur.Value - prev.Value
}

// ConfirmSubmitted marks the readings of the period as submitted to the
// provider at the given time. It refuses (ReasonNoReadings) when the period
// has no readings, because there would be nothing to confirm.
func (m *Meters) ConfirmSubmitted(ctx context.Context, userID int64, p domain.Period, now time.Time) error {
	if p.IsZero() {
		return invalid(ReasonPeriod)
	}
	rs, err := m.Readings(ctx, userID, p)
	if err != nil {
		return err
	}
	if len(rs) == 0 {
		return invalid(ReasonNoReadings)
	}
	if now.IsZero() {
		now = m.now()
	}
	if err := m.repos.MeterReadings.MarkSubmitted(ctx, userID, p, now); err != nil {
		return fmt.Errorf("mark readings of user %d for %s submitted: %w", userID, p, err)
	}
	journal.Record(ctx, m.repos.Journal, domain.JournalEntry{
		UserID: userID, Category: domain.JournalFinance, Type: domain.EntryMetersSubmitted, OccurredAt: now,
		Details: map[string]any{"period": p.String(), "readings": len(rs)},
	})
	return nil
}

// IsSubmitted reports whether the readings of the period were confirmed as
// submitted (used by the scheduler to stop reminding).
func (m *Meters) IsSubmitted(ctx context.Context, userID int64, p domain.Period) (bool, error) {
	ok, err := m.repos.MeterReadings.HasSubmittedForPeriod(ctx, userID, p)
	if err != nil {
		return false, fmt.Errorf("check submission of user %d for %s: %w", userID, p, err)
	}
	return ok, nil
}

// DueDate returns local midnight of the meter submission day of p in loc
// (settings.MeterDay clamped into the month; 31 means the last day).
func (m *Meters) DueDate(settings *domain.HomeSettings, p domain.Period, loc *time.Location) time.Time {
	return settings.MeterDueDate(p, loc)
}

// RemindDate returns the day of the "before" reminder: DueDate minus
// settings.MeterRemindDays.
func (m *Meters) RemindDate(settings *domain.HomeSettings, p domain.Period, loc *time.Location) time.Time {
	return settings.MeterDueDate(p, loc).AddDate(0, 0, -settings.MeterRemindDays)
}
