package postgres

import (
	"context"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Octanium91/home-bot-go/internal/domain"
)

// Payments implements domain.PaymentRepository on the payments table.
type Payments struct {
	pool *pgxpool.Pool
}

// paymentColumns is the column list every payment query selects, in
// scanPayment order.
const paymentColumns = `id, user_id, kind, category, amount, currency, period, paid_at, note, source,
       COALESCE(created_by, 0), created_at`

const (
	sqlPaymentInsert = `
INSERT INTO payments (user_id, kind, category, amount, currency, period, paid_at, note, source, created_by)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10)
RETURNING id, created_at`

	// NULL bounds mean "unbounded"; an empty kind means "any kind".
	sqlPaymentList = `
SELECT ` + paymentColumns + `
  FROM payments
 WHERE user_id = $1
   AND ($2::date IS NULL OR period >= $2::date)
   AND ($3::date IS NULL OR period <= $3::date)
   AND ($4::text = '' OR kind = $4::text)
 ORDER BY paid_at, id`

	sqlPaymentHasRent = `
SELECT EXISTS (
  SELECT 1 FROM payments WHERE user_id = $1 AND kind = 'rent' AND period = $2)`

	// One aggregate for the whole range; foldTotals turns the grouped rows
	// into one domain.MonthTotals per month and currency, so the rows must
	// arrive ordered by (period, currency) first.
	sqlPaymentTotals = `
SELECT period, kind, category, currency, SUM(amount)::bigint
  FROM payments
 WHERE user_id = $1 AND period BETWEEN $2 AND $3
 GROUP BY period, kind, category, currency
 ORDER BY period, currency, kind, category`

	sqlPaymentDelete = `DELETE FROM payments WHERE user_id = $1 AND id = $2`

	sqlPaymentGet = `SELECT ` + paymentColumns + ` FROM payments WHERE user_id = $1 AND id = $2`

	sqlPaymentUpdate = `UPDATE payments SET period = $3, paid_at = $4, note = $5 WHERE user_id = $1 AND id = $2`
)

// scanPayment reads one payments row in paymentColumns order.
func scanPayment(r rowScanner) (*domain.Payment, error) {
	var (
		p      domain.Payment
		period time.Time
	)
	err := r.Scan(&p.ID, &p.UserID, &p.Kind, &p.Category, &p.Amount, &p.Currency, &period,
		&p.PaidAt, &p.Note, &p.Source, &p.CreatedBy, &p.CreatedAt)
	if err != nil {
		return nil, err
	}
	p.Period = domain.PeriodOf(period)
	return &p, nil
}

// Create implements domain.PaymentRepository. Besides setting p.ID it fills
// the conveniences a caller may leave empty: PaidAt (now), Source (manual)
// and Category ("rent" for rent payments).
func (r *Payments) Create(ctx context.Context, p *domain.Payment) error {
	p.PaidAt = nowIfZero(p.PaidAt)
	if p.Source == "" {
		p.Source = domain.SourceManual
	}
	if p.Category == "" && p.Kind == domain.PaymentRent {
		p.Category = string(domain.PaymentRent)
	}
	err := r.pool.QueryRow(ctx, sqlPaymentInsert,
		p.UserID, p.Kind, p.Category, p.Amount, p.Currency, p.Period.Date(), p.PaidAt, p.Note, p.Source, nullableID(p.CreatedBy),
	).Scan(&p.ID, &p.CreatedAt)
	if err != nil {
		return wrapErr("create payment", err)
	}
	return nil
}

// List implements domain.PaymentRepository. A zero From / To leaves that
// side of the range open; an empty Kind matches both kinds.
func (r *Payments) List(ctx context.Context, f domain.PaymentFilter) ([]*domain.Payment, error) {
	return queryAll(ctx, r.pool, "list payments", scanPayment, sqlPaymentList,
		f.UserID, nullablePeriod(f.From), nullablePeriod(f.To), string(f.Kind))
}

// HasRentForPeriod implements domain.PaymentRepository.
func (r *Payments) HasRentForPeriod(ctx context.Context, userID int64, p domain.Period) (bool, error) {
	return queryExists(ctx, r.pool, "check rent payment", sqlPaymentHasRent, userID, p.Date())
}

// totalsRow is one GROUP BY row of sqlPaymentTotals.
type totalsRow struct {
	period   domain.Period
	kind     domain.PaymentKind
	category string
	currency domain.Currency
	amount   int64
}

// scanTotalsRow reads one aggregate row.
func scanTotalsRow(r rowScanner) (totalsRow, error) {
	var (
		row    totalsRow
		period time.Time
	)
	if err := r.Scan(&period, &row.kind, &row.category, &row.currency, &row.amount); err != nil {
		return totalsRow{}, err
	}
	row.period = domain.PeriodOf(period)
	return row, nil
}

// foldTotals collapses the aggregate rows (ordered by period, then currency)
// into one MonthTotals per month and currency. Rent goes to Rent, everything
// else to Utilities and ByCategory; Total = Rent + Utilities. Amounts of
// different currencies are never added together: a month whose payments all
// share one currency (the normal case, bills are entered in the household
// currency) yields exactly one element, while a month that mixes currencies
// yields one element per currency, in currency-code order, each carrying only
// the amounts of that currency. Months without payments are simply absent;
// the reports service fills the gaps.
func foldTotals(rows []totalsRow) []domain.MonthTotals {
	out := make([]domain.MonthTotals, 0)
	for _, row := range rows {
		if n := len(out); n == 0 || !out[n-1].Period.Equal(row.period) || out[n-1].Currency != row.currency {
			out = append(out, domain.MonthTotals{Period: row.period, Currency: row.currency, ByCategory: map[string]int64{}})
		}
		cur := &out[len(out)-1]
		switch row.kind {
		case domain.PaymentRent:
			cur.Rent += row.amount
		default:
			cur.Utilities += row.amount
			cur.ByCategory[row.category] += row.amount
		}
		cur.Total = cur.Rent + cur.Utilities
	}
	return out
}

// Totals implements domain.PaymentRepository with a single GROUP BY query.
// Every returned element is single-currency: a month holds one element per
// currency its payments were recorded in (see foldTotals), so a caller that
// expects exactly one element per month must group by Period itself when a
// month mixes currencies instead of adding the amounts together.
func (r *Payments) Totals(ctx context.Context, userID int64, from, to domain.Period) ([]domain.MonthTotals, error) {
	rows, err := queryAll(ctx, r.pool, "payment totals", scanTotalsRow, sqlPaymentTotals, userID, from.Date(), to.Date())
	if err != nil {
		return nil, err
	}
	return foldTotals(rows), nil
}

// Delete implements domain.PaymentRepository. The user id is part of the
// predicate, so deleting somebody else's payment reports domain.ErrNotFound.
func (r *Payments) Delete(ctx context.Context, userID, paymentID int64) error {
	return execAffecting(ctx, r.pool, "delete payment", sqlPaymentDelete, userID, paymentID)
}

// Get implements domain.PaymentRepository.
func (r *Payments) Get(ctx context.Context, userID, paymentID int64) (*domain.Payment, error) {
	p, err := scanPayment(r.pool.QueryRow(ctx, sqlPaymentGet, userID, paymentID))
	if err != nil {
		return nil, wrapErr("get payment", err)
	}
	return p, nil
}

// Update implements domain.PaymentRepository.
func (r *Payments) Update(ctx context.Context, p *domain.Payment) error {
	return execAffecting(ctx, r.pool, "update payment", sqlPaymentUpdate, p.UserID, p.ID, p.Period.Date(), p.PaidAt, p.Note)
}
