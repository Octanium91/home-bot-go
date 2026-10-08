package service

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"time"

	"github.com/Octanium91/home-bot-go/internal/domain"
)

// Reports aggregates payments into monthly and multi-month statistics.
//
// Amounts of different currencies are never added together. Every report
// is expressed in one report currency (the household's rent currency, see
// currency); payments recorded in any other currency are summed separately
// per currency and exposed in the report's Other field, so that a USD rent
// and a UAH electricity bill never collapse into one meaningless total. The
// repository's Totals delivers one MonthTotals per month and currency; the
// service groups them by period and fills the months without payments.
type Reports struct {
	repos *domain.Repositories
}

// NewReports creates the Reports service.
func NewReports(repos *domain.Repositories) *Reports {
	return &Reports{repos: repos}
}

// ReportMonths lists the accepted lengths of Range reports.
var ReportMonths = []int{3, 6, 12}

// CurrencyTotals sums the payments of a report that were recorded in a
// currency other than the report currency.
type CurrencyTotals struct {
	Currency domain.Currency
	// Rent, Utilities and Total are minor units of Currency;
	// Total = Rent + Utilities.
	Rent, Utilities, Total int64
	// ByCategory maps utility category -> minor units of Currency.
	ByCategory map[string]int64
}

// MonthReport is the /current_month view: totals plus the individual
// payments of one month.
type MonthReport struct {
	// Totals holds the sums of the month in the report currency
	// (Totals.Currency).
	Totals domain.MonthTotals
	// Other holds the sums of the month's payments in every other currency,
	// one entry per currency ordered by code; empty for a single-currency
	// month.
	Other []CurrencyTotals
	// Payments lists rent and utility payments of the month by payment date,
	// each in its own currency.
	Payments []*domain.Payment
	// TracksRent tells that the home's rent is followed (a rent line shows
	// even when nothing was paid yet).
	TracksRent bool
}

// RangeReport is the /report view over the last N months (current included).
type RangeReport struct {
	// From and To are the inclusive bounds; To is the current month.
	From, To domain.Period
	// Months holds one entry per month, oldest first, in the report
	// currency, with zero entries for months without payments in it, so
	// len(Months) == the requested length.
	Months []domain.MonthTotals
	// Total, Rent and Utilities are sums over the range in minor units of
	// Currency.
	Total, Rent, Utilities int64
	// Average is the monthly average of the complete months: the total of
	// the months before the current one divided by their number (integer
	// division); the running month is not over and would pull it down.
	Average int64
	// ByCategory sums utility payments per category over the range, in
	// Currency.
	ByCategory map[string]int64
	// Currency is the report currency every amount above is expressed in.
	Currency domain.Currency
	// Other sums the payments of the range recorded in any other currency,
	// one entry per currency ordered by code; empty for a single-currency
	// range.
	Other []CurrencyTotals
	// TracksRent tells that the home's rent is followed.
	TracksRent bool
}

// CurrentMonth returns the totals and payments of the month containing now
// in loc.
func (r *Reports) CurrentMonth(ctx context.Context, userID int64, now time.Time, loc *time.Location) (*MonthReport, error) {
	if loc == nil {
		loc = time.UTC
	}
	p := domain.PeriodOf(now.In(loc))

	totals, err := r.repos.Payments.Totals(ctx, userID, p, p)
	if err != nil {
		return nil, fmt.Errorf("totals of user %d for %s: %w", userID, p, err)
	}
	payments, err := r.repos.Payments.List(ctx, domain.PaymentFilter{UserID: userID, From: p, To: p})
	if err != nil {
		return nil, fmt.Errorf("payments of user %d for %s: %w", userID, p, err)
	}
	settings := r.settings(ctx, userID)
	cur := reportCurrency(userID, settings, totals)

	rep := &MonthReport{Totals: zeroTotals(p, cur), Payments: payments, TracksRent: settings != nil && settings.TracksRent()}
	other := map[domain.Currency]*CurrencyTotals{}
	for _, mt := range totals {
		if mt.Period != p {
			continue
		}
		mt = normaliseTotals(mt)
		if mt.Currency == cur {
			rep.Totals = mergeTotals(rep.Totals, mt)
			continue
		}
		addOther(other, mt)
	}
	rep.Other = sortedOther(other)
	return rep, nil
}

// Range aggregates the last months months including the current one (the
// month containing now in loc). months must be 3, 6 or 12.
func (r *Reports) Range(ctx context.Context, userID int64, months int, now time.Time, loc *time.Location) (*RangeReport, error) {
	if !validMonths(months) {
		return nil, invalid(ReasonMonths)
	}
	if loc == nil {
		loc = time.UTC
	}
	to := domain.PeriodOf(now.In(loc))
	from := to.AddMonths(-(months - 1))

	totals, err := r.repos.Payments.Totals(ctx, userID, from, to)
	if err != nil {
		return nil, fmt.Errorf("totals of user %d for %s..%s: %w", userID, from, to, err)
	}
	settings := r.settings(ctx, userID)
	cur := reportCurrency(userID, settings, totals)

	// One element per month in the report currency; everything else goes to
	// Other, summed per currency over the whole range.
	byPeriod := make(map[domain.Period]domain.MonthTotals, months)
	other := map[domain.Currency]*CurrencyTotals{}
	for _, mt := range totals {
		mt = normaliseTotals(mt)
		if mt.Currency != cur {
			addOther(other, mt)
			continue
		}
		if prev, ok := byPeriod[mt.Period]; ok {
			mt = mergeTotals(prev, mt)
		}
		byPeriod[mt.Period] = mt
	}

	rep := &RangeReport{
		From:       from,
		To:         to,
		Months:     make([]domain.MonthTotals, 0, months),
		ByCategory: make(map[string]int64),
		Currency:   cur,
		Other:      sortedOther(other),
		TracksRent: settings != nil && settings.TracksRent(),
	}
	// Walk the range month by month so that gaps become explicit zero rows;
	// the Telegram layer can then render a fixed-length table.
	for p := from; !to.Before(p); p = p.Next() {
		mt, ok := byPeriod[p]
		if !ok {
			mt = zeroTotals(p, cur)
		}
		rep.Months = append(rep.Months, mt)
		rep.Total += mt.Total
		rep.Rent += mt.Rent
		rep.Utilities += mt.Utilities
		for cat, v := range mt.ByCategory {
			rep.ByCategory[cat] += v
		}
	}
	rep.Average = (rep.Total - rep.Months[len(rep.Months)-1].Total) / int64(months-1)
	return rep, nil
}

// validMonths reports whether n is one of ReportMonths.
func validMonths(n int) bool {
	for _, m := range ReportMonths {
		if m == n {
			return true
		}
	}
	return false
}

// reportCurrency picks the report currency: the household's rent currency when
// settings are stored, otherwise the first currency found in the totals,
// otherwise the default (UAH). Preferring the configured currency means a
// report made after the household switched currency is expressed in the new
// one, with the older payments summed under Other.
func reportCurrency(userID int64, s *domain.HomeSettings, totals []domain.MonthTotals) domain.Currency {
	if s != nil && s.RentCurrency.Valid() {
		return s.RentCurrency
	}
	for _, mt := range totals {
		if mt.Currency != "" {
			return mt.Currency
		}
	}
	return domain.DefaultHomeSettings(userID).RentCurrency
}

// settings loads the home settings of the user for a report; nil when there
// are none or they cannot be read (a storage hiccup must not fail a report
// over a cosmetic detail).
func (r *Reports) settings(ctx context.Context, userID int64) *domain.HomeSettings {
	s, err := r.repos.HomeSettings.Get(ctx, userID)
	if err != nil {
		if !errors.Is(err, domain.ErrNotFound) {
			slog.Warn("service: cannot load settings for a report", "user_id", userID, "err", err)
		}
		return nil
	}
	return s
}

// zeroTotals returns an empty aggregate for p.
func zeroTotals(p domain.Period, cur domain.Currency) domain.MonthTotals {
	return domain.MonthTotals{Period: p, ByCategory: map[string]int64{}, Currency: cur}
}

// normaliseTotals guarantees a non-nil ByCategory map and a consistent
// Total so that callers never have to nil-check.
func normaliseTotals(mt domain.MonthTotals) domain.MonthTotals {
	if mt.ByCategory == nil {
		mt.ByCategory = map[string]int64{}
	}
	if mt.Total == 0 {
		mt.Total = mt.Rent + mt.Utilities
	}
	return mt
}

// mergeTotals adds b into a; both must be aggregates of the same month and
// currency (a repository returning two elements for one month and currency
// is tolerated rather than trusted). The result owns a fresh ByCategory map.
func mergeTotals(a, b domain.MonthTotals) domain.MonthTotals {
	out := a
	out.ByCategory = make(map[string]int64, len(a.ByCategory)+len(b.ByCategory))
	for cat, v := range a.ByCategory {
		out.ByCategory[cat] += v
	}
	for cat, v := range b.ByCategory {
		out.ByCategory[cat] += v
	}
	out.Rent += b.Rent
	out.Utilities += b.Utilities
	out.Total = out.Rent + out.Utilities
	if out.Currency == "" {
		out.Currency = b.Currency
	}
	return out
}

// addOther merges a month aggregate in a non-report currency into other.
func addOther(other map[domain.Currency]*CurrencyTotals, mt domain.MonthTotals) {
	ct, ok := other[mt.Currency]
	if !ok {
		ct = &CurrencyTotals{Currency: mt.Currency, ByCategory: map[string]int64{}}
		other[mt.Currency] = ct
	}
	ct.Rent += mt.Rent
	ct.Utilities += mt.Utilities
	ct.Total += mt.Total
	for cat, v := range mt.ByCategory {
		ct.ByCategory[cat] += v
	}
}

// sortedOther flattens other into a slice ordered by currency code; it
// returns nil when there is nothing to report.
func sortedOther(other map[domain.Currency]*CurrencyTotals) []CurrencyTotals {
	if len(other) == 0 {
		return nil
	}
	out := make([]CurrencyTotals, 0, len(other))
	for _, ct := range other {
		out = append(out, *ct)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Currency < out[j].Currency })
	return out
}
