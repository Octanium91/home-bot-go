package telegram

import (
	"context"
	"sort"
	"strconv"
	"time"

	"github.com/Octanium91/home-bot-go/internal/domain"
)

// finance_fakes_test.go adds the in-memory payment, meter reading and
// reminder-log repositories to memDB (fakes_test.go) so that the finance
// handlers can be exercised end to end. The aggregates mirror the SQL of
// internal/repository/postgres (foldTotals): rent and utilities per month,
// utilities also per category, currency from the first row.

// --- payments -----------------------------------------------------------------

type memPayments struct{ db *memDB }

func copyPayment(p *domain.Payment) *domain.Payment { c := *p; return &c }

func (r *memPayments) Create(_ context.Context, p *domain.Payment) error {
	r.db.mu.Lock()
	defer r.db.mu.Unlock()
	r.db.nextPayment++
	p.ID = r.db.nextPayment
	if p.CreatedAt.IsZero() {
		p.CreatedAt = time.Now()
	}
	r.db.payments = append(r.db.payments, copyPayment(p))
	return nil
}

// inRange reports whether p lies within [from, to] (inclusive months).
func inRange(p, from, to domain.Period) bool {
	return !p.Before(from) && !to.Before(p)
}

func (r *memPayments) List(_ context.Context, f domain.PaymentFilter) ([]*domain.Payment, error) {
	r.db.mu.Lock()
	defer r.db.mu.Unlock()
	var out []*domain.Payment
	for _, p := range r.db.payments {
		if p.UserID != f.UserID || !inRange(p.Period, f.From, f.To) {
			continue
		}
		if f.Kind != "" && p.Kind != f.Kind {
			continue
		}
		out = append(out, copyPayment(p))
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].PaidAt.Before(out[j].PaidAt) })
	return out, nil
}

func (r *memPayments) HasRentForPeriod(_ context.Context, userID int64, p domain.Period) (bool, error) {
	r.db.mu.Lock()
	found := false
	for _, pay := range r.db.payments {
		if pay.UserID == userID && pay.Kind == domain.PaymentRent && pay.Period == p {
			found = true
			break
		}
	}
	delay := r.db.rentCheckDelay
	r.db.mu.Unlock()
	if delay > 0 {
		time.Sleep(delay)
	}
	return found, nil
}

// Totals mirrors postgres.Payments.Totals: one element per month AND
// currency, ordered by period and then by currency code, so amounts of
// different currencies are never added together.
func (r *memPayments) Totals(_ context.Context, userID int64, from, to domain.Period) ([]domain.MonthTotals, error) {
	r.db.mu.Lock()
	defer r.db.mu.Unlock()
	type key struct {
		period   domain.Period
		currency domain.Currency
	}
	agg := map[key]*domain.MonthTotals{}
	for _, p := range r.db.payments {
		if p.UserID != userID || !inRange(p.Period, from, to) {
			continue
		}
		k := key{p.Period, p.Currency}
		mt, ok := agg[k]
		if !ok {
			mt = &domain.MonthTotals{Period: p.Period, Currency: p.Currency, ByCategory: map[string]int64{}}
			agg[k] = mt
		}
		if p.Kind == domain.PaymentRent {
			mt.Rent += p.Amount
		} else {
			mt.Utilities += p.Amount
			mt.ByCategory[p.Category] += p.Amount
		}
		mt.Total = mt.Rent + mt.Utilities
	}
	out := make([]domain.MonthTotals, 0, len(agg))
	for _, mt := range agg {
		out = append(out, *mt)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Period != out[j].Period {
			return out[i].Period.Before(out[j].Period)
		}
		return out[i].Currency < out[j].Currency
	})
	return out, nil
}

func (r *memPayments) Get(_ context.Context, userID, paymentID int64) (*domain.Payment, error) {
	r.db.mu.Lock()
	defer r.db.mu.Unlock()
	for _, p := range r.db.payments {
		if p.ID == paymentID && p.UserID == userID {
			return copyPayment(p), nil
		}
	}
	return nil, domain.ErrNotFound
}

func (r *memPayments) Update(_ context.Context, p *domain.Payment) error {
	r.db.mu.Lock()
	defer r.db.mu.Unlock()
	for _, q := range r.db.payments {
		if q.ID == p.ID && q.UserID == p.UserID {
			q.Period, q.PaidAt, q.Note = p.Period, p.PaidAt, p.Note
			return nil
		}
	}
	return domain.ErrNotFound
}

func (r *memPayments) Delete(_ context.Context, userID, paymentID int64) error {
	r.db.mu.Lock()
	defer r.db.mu.Unlock()
	for i, p := range r.db.payments {
		if p.ID == paymentID && p.UserID == userID {
			r.db.payments = append(r.db.payments[:i], r.db.payments[i+1:]...)
			return nil
		}
	}
	return domain.ErrNotFound
}

// --- meter readings ------------------------------------------------------------

type memMeterReadings struct{ db *memDB }

func copyReading(x *domain.MeterReading) *domain.MeterReading { c := *x; return &c }

func (r *memMeterReadings) Create(_ context.Context, m *domain.MeterReading) error {
	r.db.mu.Lock()
	defer r.db.mu.Unlock()
	r.db.nextReading++
	m.ID = r.db.nextReading
	if m.TakenAt.IsZero() {
		m.TakenAt = time.Now()
	}
	r.db.readings = append(r.db.readings, copyReading(m))
	return nil
}

func (r *memMeterReadings) ListByPeriod(_ context.Context, userID int64, p domain.Period) ([]*domain.MeterReading, error) {
	r.db.mu.Lock()
	defer r.db.mu.Unlock()
	var out []*domain.MeterReading
	for _, x := range r.db.readings {
		if x.UserID == userID && x.Period == p {
			out = append(out, copyReading(x))
		}
	}
	return out, nil
}

func (r *memMeterReadings) Latest(_ context.Context, userID int64, m domain.MeterType) (*domain.MeterReading, error) {
	r.db.mu.Lock()
	defer r.db.mu.Unlock()
	var best *domain.MeterReading
	for _, x := range r.db.readings {
		if x.UserID != userID || x.Meter != m {
			continue
		}
		if best == nil || x.TakenAt.After(best.TakenAt) || (x.TakenAt.Equal(best.TakenAt) && x.ID > best.ID) {
			best = x
		}
	}
	if best == nil {
		return nil, domain.ErrNotFound
	}
	return copyReading(best), nil
}

func (r *memMeterReadings) MarkSubmitted(_ context.Context, userID int64, p domain.Period, at time.Time, by int64) error {
	r.db.mu.Lock()
	defer r.db.mu.Unlock()
	for _, x := range r.db.readings {
		if x.UserID == userID && x.Period == p {
			t := at
			x.SubmittedAt, x.SubmittedBy = &t, by
		}
	}
	return nil
}

func (r *memMeterReadings) HasSubmittedForPeriod(_ context.Context, userID int64, p domain.Period) (bool, error) {
	r.db.mu.Lock()
	defer r.db.mu.Unlock()
	for _, x := range r.db.readings {
		if x.UserID == userID && x.Period == p && x.SubmittedAt != nil {
			return true, nil
		}
	}
	return false, nil
}

// History returns the readings of the meter newest first (by period, then
// by time), limited to n rows like the SQL implementation.
func (r *memMeterReadings) History(_ context.Context, userID int64, m domain.MeterType, limit int) ([]*domain.MeterReading, error) {
	r.db.mu.Lock()
	defer r.db.mu.Unlock()
	var out []*domain.MeterReading
	for _, x := range r.db.readings {
		if x.UserID == userID && x.Meter == m {
			out = append(out, copyReading(x))
		}
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].Period != out[j].Period {
			return out[j].Period.Before(out[i].Period)
		}
		if !out[i].TakenAt.Equal(out[j].TakenAt) {
			return out[i].TakenAt.After(out[j].TakenAt)
		}
		return out[i].ID > out[j].ID
	})
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

// --- reminder log --------------------------------------------------------------

type memReminderLog struct{ db *memDB }

func reminderKey(userID int64, kind domain.ReminderKind, p domain.Period, stage domain.ReminderStage) string {
	return strconv.FormatInt(userID, 10) + "|" + string(kind) + "|" + p.String() + "|" + string(stage)
}

func (r *memReminderLog) WasSent(_ context.Context, userID int64, kind domain.ReminderKind, p domain.Period, stage domain.ReminderStage) (bool, error) {
	r.db.mu.Lock()
	defer r.db.mu.Unlock()
	return r.db.reminders[reminderKey(userID, kind, p, stage)], nil
}

func (r *memReminderLog) MarkSent(_ context.Context, userID int64, kind domain.ReminderKind, p domain.Period, stage domain.ReminderStage) error {
	r.db.mu.Lock()
	defer r.db.mu.Unlock()
	r.db.reminders[reminderKey(userID, kind, p, stage)] = true
	return nil
}

// Compile-time checks.
var (
	_ domain.PaymentRepository      = (*memPayments)(nil)
	_ domain.MeterReadingRepository = (*memMeterReadings)(nil)
	_ domain.ReminderLogRepository  = (*memReminderLog)(nil)
)
