package service

import (
	"context"
	"fmt"
	"math"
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
		CreatedBy:   domain.ActorFrom(ctx),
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
	if err := m.repos.MeterReadings.MarkSubmitted(ctx, userID, p, now, domain.ActorFrom(ctx)); err != nil {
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

// MeterStatus describes the submission of the readings of one period.
type MeterStatus struct {
	// Period is the month the readings belong to.
	Period domain.Period
	// DueDate is local midnight of the submission day.
	DueDate time.Time
	// Submitted is true once the readings were confirmed as submitted.
	Submitted bool
	// DaysOverdue counts the days since DueDate while the readings are not
	// submitted (0 otherwise); DaysUntilDue the days until DueDate (0 on the
	// day and after).
	DaysOverdue  int
	DaysUntilDue int
}

// DueToday reports whether the readings are due today and not submitted.
func (s *MeterStatus) DueToday() bool {
	return !s.Submitted && s.DaysOverdue == 0 && s.DaysUntilDue == 0
}

// Upcoming returns the readings the user should care about now: the previous
// month while its readings are overdue, otherwise the current month. Like the
// rent (Rent.Applicable) a period whose submission day lies before the day
// the user registered is not tracked: it is never overdue, and when that is
// the current month the next one is shown instead.
func (m *Meters) Upcoming(ctx context.Context, user *domain.User, settings *domain.HomeSettings, now time.Time) (*MeterStatus, error) {
	if user == nil || settings == nil {
		return nil, invalid(ReasonUser)
	}
	loc := user.Location()
	today := startOfDay(now, loc)
	tracked := func(due time.Time) bool {
		if user.CreatedAt.IsZero() {
			return true
		}
		// From the later of the registration and the moment the home got
		// its meters.
		registered := startOfDay(settings.MetersTrackedSince(user.CreatedAt), loc)
		return registered.After(today) || daysBetween(registered, due) >= 0
	}
	status := func(p domain.Period) (*MeterStatus, error) {
		submitted, err := m.IsSubmitted(ctx, user.ID, p)
		if err != nil {
			return nil, err
		}
		st := &MeterStatus{Period: p, DueDate: settings.MeterDueDate(p, loc), Submitted: submitted}
		switch d := daysBetween(today, st.DueDate); {
		case d > 0:
			st.DaysUntilDue = d
		case d < 0 && !submitted && tracked(st.DueDate):
			st.DaysOverdue = -d
		}
		return st, nil
	}

	cur := domain.PeriodOf(now.In(loc))
	if prev := cur.Prev(); tracked(settings.MeterDueDate(prev, loc)) {
		st, err := status(prev)
		if err != nil || st.DaysOverdue > 0 {
			return st, err
		}
	}
	if tracked(settings.MeterDueDate(cur, loc)) {
		return status(cur)
	}
	return status(cur.Next())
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

// ReadingDoubt tells why a reading looks wrong: the consumption since the
// previous reading (Delta, over Months months) is far beyond what the
// meter used to show (Limit). Suggest, when not 0, is the reading with its
// decimal point back: a photo read 01234,567 as 1234567.
type ReadingDoubt struct {
	Prev    *domain.MeterReading
	Delta   float64
	Limit   float64
	Months  int
	Suggest float64
}

// readingFloor is the consumption of a month no home of the meter's kind
// reaches: below it a reading is never doubted, whatever the history.
var readingFloor = map[domain.MeterType]float64{
	domain.MeterElectricity: 3000, domain.MeterElectricityDay: 3000, domain.MeterElectricityNight: 3000,
	domain.MeterGas: 2000, domain.MeterColdWater: 100, domain.MeterHotWater: 100, domain.MeterHeating: 30,
}

// doubtFactor is how many times the largest monthly consumption of the
// history a month may use before the reading is doubted.
const doubtFactor = 5

// Doubt checks value as the reading of the meter for period p against the
// readings before it. It returns nil when the reading looks right, when it
// is lower than the previous one (a replaced meter, asked about apart) and
// when there is nothing before it to compare with.
func (m *Meters) Doubt(ctx context.Context, userID int64, meter domain.MeterType, p domain.Period, value float64) (*ReadingDoubt, error) {
	hist, err := m.History(ctx, userID, meter, historyDepth)
	if err != nil {
		return nil, err
	}
	return readingDoubt(meter, p, value, hist), nil
}

// readingDoubt is Doubt on the history (newest first; the latest reading
// of a period counts).
func readingDoubt(meter domain.MeterType, p domain.Period, value float64, hist []*domain.MeterReading) *ReadingDoubt {
	var before []*domain.MeterReading // one per period, newest first
	for _, r := range hist {
		if r.Period.Before(p) && (len(before) == 0 || before[len(before)-1].Period != r.Period) {
			before = append(before, r)
		}
	}
	if len(before) == 0 || value < before[0].Value {
		return nil
	}
	monthly := 0.0
	for i := 0; i+1 < len(before); i++ {
		months := monthsBetween(before[i+1].Period, before[i].Period)
		if d := (before[i].Value - before[i+1].Value) / float64(months); d > monthly {
			monthly = d
		}
	}
	prev := before[0]
	months := monthsBetween(prev.Period, p)
	limit := max(doubtFactor*monthly, readingFloor[meter]) * float64(months)
	if limit <= 0 || value-prev.Value <= limit {
		return nil
	}
	d := &ReadingDoubt{Prev: prev, Delta: value - prev.Value, Limit: limit, Months: months}
	for k, div := 1, 10.0; k <= 4; k, div = k+1, div*10 {
		v := math.Round(value/div*1000) / 1000
		if v >= prev.Value && v-prev.Value <= limit {
			d.Suggest = v
			break
		}
	}
	return d
}

// monthsBetween counts the months from a to b, at least 1.
func monthsBetween(a, b domain.Period) int {
	n := (b.Year-a.Year)*12 + int(b.Month) - int(a.Month)
	return max(n, 1)
}
