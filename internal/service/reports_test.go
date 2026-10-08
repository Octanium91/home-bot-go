package service

import (
	"context"
	"testing"
	"time"

	"github.com/Octanium91/home-bot-go/internal/domain"
)

func TestReportsRangeGapFillingAndAverage(t *testing.T) {
	ctx := context.Background()
	repos := newRepos()
	svc := NewReports(repos)
	user := seedUser(t, repos, "Europe/Kyiv")
	loc := kyiv(t)
	now := at(t, loc, "2026-09-15 12:00")
	jul, aug, sep := period(2026, time.July), period(2026, time.August), period(2026, time.September)

	seedRent(t, repos, user.ID, jul, 100000, domain.CurrencyUAH, jul.Start(loc))
	seedBill(t, repos, user.ID, jul, domain.CategoryElectricity, 20000, domain.CurrencyUAH, jul.Start(loc))
	seedRent(t, repos, user.ID, sep, 100000, domain.CurrencyUAH, sep.Start(loc))
	seedBill(t, repos, user.ID, sep, domain.CategoryElectricity, 5000, domain.CurrencyUAH, sep.Start(loc))
	seedBill(t, repos, user.ID, sep, domain.CategoryWater, 3000, domain.CurrencyUAH, sep.Start(loc))
	// Outside the window: must be ignored.
	seedRent(t, repos, user.ID, jul.Prev(), 777, domain.CurrencyUAH, jul.Prev().Start(loc))

	rep, err := svc.Range(ctx, user.ID, 3, now, loc)
	if err != nil {
		t.Fatalf("Range: %v", err)
	}
	if rep.From != jul || rep.To != sep {
		t.Fatalf("From/To = %s/%s, want %s/%s", rep.From, rep.To, jul, sep)
	}
	if len(rep.Months) != 3 {
		t.Fatalf("len(Months) = %d, want 3", len(rep.Months))
	}
	for i, want := range []domain.Period{jul, aug, sep} {
		if rep.Months[i].Period != want {
			t.Errorf("Months[%d].Period = %s, want %s", i, rep.Months[i].Period, want)
		}
		if rep.Months[i].ByCategory == nil {
			t.Errorf("Months[%d].ByCategory is nil", i)
		}
		if rep.Months[i].Currency != domain.CurrencyUAH {
			t.Errorf("Months[%d].Currency = %q", i, rep.Months[i].Currency)
		}
	}
	if m := rep.Months[1]; m.Total != 0 || m.Rent != 0 || m.Utilities != 0 || len(m.ByCategory) != 0 {
		t.Errorf("gap month must be zero: %+v", m)
	}
	if rep.Months[0].Total != 120000 || rep.Months[2].Total != 108000 {
		t.Errorf("month totals wrong: %+v", rep.Months)
	}
	if rep.Total != 228000 || rep.Rent != 200000 || rep.Utilities != 28000 {
		t.Errorf("sums wrong: total=%d rent=%d util=%d", rep.Total, rep.Rent, rep.Utilities)
	}
	if rep.Average != 60000 {
		t.Errorf("Average = %d, want 60000 ((120000+0)/2, the running September aside)", rep.Average)
	}
	if rep.ByCategory["electricity"] != 25000 || rep.ByCategory["water"] != 3000 || len(rep.ByCategory) != 2 {
		t.Errorf("ByCategory = %v", rep.ByCategory)
	}
	if rep.Currency != domain.CurrencyUAH {
		t.Errorf("Currency = %q", rep.Currency)
	}
}

func TestReportsRangeAverageTruncates(t *testing.T) {
	ctx := context.Background()
	repos := newRepos()
	svc := NewReports(repos)
	user := seedUser(t, repos, "UTC")
	now := time.Date(2026, time.September, 1, 0, 0, 0, 0, time.UTC)
	sep := period(2026, time.September)
	seedRent(t, repos, user.ID, sep.Prev(), 1003, domain.CurrencyUSD, now)

	rep, err := svc.Range(ctx, user.ID, 6, now, time.UTC)
	if err != nil {
		t.Fatalf("Range: %v", err)
	}
	if len(rep.Months) != 6 || rep.From != sep.AddMonths(-5) {
		t.Fatalf("window wrong: %d months from %s", len(rep.Months), rep.From)
	}
	// The five complete months: 1003 / 5 = 200.6 -> integer division.
	if rep.Average != 200 {
		t.Fatalf("Average = %d, want 200", rep.Average)
	}
	if rep.Currency != domain.CurrencyUSD {
		t.Fatalf("Currency = %q, want USD from payments", rep.Currency)
	}
}

func TestReportsRangeEmptyUsesSettingsCurrency(t *testing.T) {
	ctx := context.Background()
	repos := newRepos()
	svc := NewReports(repos)
	user := seedUser(t, repos, "UTC")
	now := time.Date(2026, time.January, 20, 0, 0, 0, 0, time.UTC)

	rep, err := svc.Range(ctx, user.ID, 12, now, nil)
	if err != nil {
		t.Fatalf("Range: %v", err)
	}
	if len(rep.Months) != 12 || rep.Total != 0 || rep.Average != 0 {
		t.Fatalf("empty report wrong: %+v", rep)
	}
	if rep.From != period(2025, time.February) || rep.To != period(2026, time.January) {
		t.Fatalf("year-crossing window wrong: %s..%s", rep.From, rep.To)
	}
	if rep.Currency != domain.CurrencyUAH {
		t.Fatalf("default currency = %q, want UAH", rep.Currency)
	}

	s := domain.DefaultHomeSettings(user.ID)
	s.RentCurrency = domain.CurrencyEUR
	_ = repos.HomeSettings.Upsert(ctx, s)
	rep, err = svc.Range(ctx, user.ID, 3, now, nil)
	if err != nil {
		t.Fatalf("Range: %v", err)
	}
	if rep.Currency != domain.CurrencyEUR || rep.Months[0].Currency != domain.CurrencyEUR {
		t.Fatalf("settings currency not used: %q / %q", rep.Currency, rep.Months[0].Currency)
	}
}

// A USD rent and a UAH electricity bill in the same month must not become
// "1700.50 USD": the report is expressed in the household currency and the
// other currency is summed separately.
func TestReportsCurrentMonthMixedCurrencies(t *testing.T) {
	ctx := context.Background()
	repos := newRepos()
	svc := NewReports(repos)
	user := seedUser(t, repos, "Europe/Kyiv")
	loc := kyiv(t)
	oct := period(2026, time.October)
	settings := domain.DefaultHomeSettings(user.ID)
	settings.RentCurrency = domain.CurrencyUSD
	if err := repos.HomeSettings.Upsert(ctx, settings); err != nil {
		t.Fatalf("seed settings: %v", err)
	}
	seedRent(t, repos, user.ID, oct, 50000, domain.CurrencyUSD, at(t, loc, "2026-10-05 10:00"))
	seedBill(t, repos, user.ID, oct, domain.CategoryElectricity, 120050, domain.CurrencyUAH, at(t, loc, "2026-10-12 10:00"))
	seedBill(t, repos, user.ID, oct, domain.CategoryWater, 30000, domain.CurrencyUAH, at(t, loc, "2026-10-13 10:00"))
	seedBill(t, repos, user.ID, oct, domain.CategoryInternet, 1500, domain.CurrencyUSD, at(t, loc, "2026-10-14 10:00"))

	rep, err := svc.CurrentMonth(ctx, user.ID, at(t, loc, "2026-10-20 10:00"), loc)
	if err != nil {
		t.Fatalf("CurrentMonth: %v", err)
	}
	tot := rep.Totals
	if tot.Currency != domain.CurrencyUSD || tot.Period != oct {
		t.Fatalf("Totals currency/period = %q/%s, want USD/%s", tot.Currency, tot.Period, oct)
	}
	if tot.Rent != 50000 || tot.Utilities != 1500 || tot.Total != 51500 {
		t.Fatalf("USD totals must exclude the UAH bills: %+v", tot)
	}
	if len(tot.ByCategory) != 1 || tot.ByCategory["internet"] != 1500 {
		t.Fatalf("USD ByCategory = %v", tot.ByCategory)
	}
	if len(rep.Other) != 1 {
		t.Fatalf("Other = %+v, want one UAH entry", rep.Other)
	}
	other := rep.Other[0]
	if other.Currency != domain.CurrencyUAH || other.Rent != 0 || other.Utilities != 150050 || other.Total != 150050 {
		t.Fatalf("UAH totals = %+v", other)
	}
	if other.ByCategory["electricity"] != 120050 || other.ByCategory["water"] != 30000 || len(other.ByCategory) != 2 {
		t.Fatalf("UAH ByCategory = %v", other.ByCategory)
	}
	if len(rep.Payments) != 4 {
		t.Fatalf("Payments = %d, want all four", len(rep.Payments))
	}

	// Single-currency months report nothing under Other.
	rep, err = svc.CurrentMonth(ctx, user.ID, at(t, loc, "2026-11-20 10:00"), loc)
	if err != nil {
		t.Fatalf("CurrentMonth: %v", err)
	}
	if rep.Other != nil || rep.Totals.Currency != domain.CurrencyUSD || rep.Totals.Total != 0 {
		t.Fatalf("empty month = %+v", rep)
	}
}

// After the household switched its currency the older months must not be
// added to the newer ones: the report is in the configured currency and the
// old currency is summed separately.
func TestReportsRangeMixedCurrencies(t *testing.T) {
	ctx := context.Background()
	repos := newRepos()
	svc := NewReports(repos)
	user := seedUser(t, repos, "Europe/Kyiv")
	loc := kyiv(t)
	jan := period(2026, time.January)
	settings := domain.DefaultHomeSettings(user.ID)
	settings.RentCurrency = domain.CurrencyUSD
	if err := repos.HomeSettings.Upsert(ctx, settings); err != nil {
		t.Fatalf("seed settings: %v", err)
	}
	// January..March: 20 000 UAH rent; April..June: 500 USD rent.
	for i := 0; i < 3; i++ {
		p := jan.AddMonths(i)
		seedRent(t, repos, user.ID, p, 2_000_000, domain.CurrencyUAH, p.Start(loc))
	}
	for i := 3; i < 6; i++ {
		p := jan.AddMonths(i)
		seedRent(t, repos, user.ID, p, 50000, domain.CurrencyUSD, p.Start(loc))
	}
	seedBill(t, repos, user.ID, jan.AddMonths(1), domain.CategoryGas, 70000, domain.CurrencyUAH, jan.AddMonths(1).Start(loc))

	rep, err := svc.Range(ctx, user.ID, 6, at(t, loc, "2026-06-15 12:00"), loc)
	if err != nil {
		t.Fatalf("Range: %v", err)
	}
	if rep.Currency != domain.CurrencyUSD {
		t.Fatalf("Currency = %q, want the configured USD", rep.Currency)
	}
	if rep.Total != 150000 || rep.Rent != 150000 || rep.Utilities != 0 || rep.Average != 20000 {
		t.Fatalf("USD sums must exclude the UAH months: total=%d rent=%d util=%d avg=%d", rep.Total, rep.Rent, rep.Utilities, rep.Average)
	}
	if len(rep.ByCategory) != 0 {
		t.Fatalf("ByCategory = %v, want no USD utilities", rep.ByCategory)
	}
	if len(rep.Months) != 6 {
		t.Fatalf("len(Months) = %d", len(rep.Months))
	}
	for i, mt := range rep.Months {
		if mt.Currency != domain.CurrencyUSD {
			t.Errorf("Months[%d].Currency = %q, want USD", i, mt.Currency)
		}
		want := int64(0)
		if i >= 3 {
			want = 50000
		}
		if mt.Total != want {
			t.Errorf("Months[%d].Total = %d, want %d", i, mt.Total, want)
		}
	}
	if len(rep.Other) != 1 {
		t.Fatalf("Other = %+v, want one UAH entry", rep.Other)
	}
	other := rep.Other[0]
	if other.Currency != domain.CurrencyUAH || other.Rent != 6_000_000 || other.Utilities != 70000 || other.Total != 6_070_000 {
		t.Fatalf("UAH totals = %+v", other)
	}
	if other.ByCategory["gas"] != 70000 || len(other.ByCategory) != 1 {
		t.Fatalf("UAH ByCategory = %v", other.ByCategory)
	}

	// Several extra currencies come back ordered by code.
	seedBill(t, repos, user.ID, jan, domain.CategoryOther, 999, domain.CurrencyEUR, jan.Start(loc))
	rep, err = svc.Range(ctx, user.ID, 6, at(t, loc, "2026-06-15 12:00"), loc)
	if err != nil {
		t.Fatalf("Range: %v", err)
	}
	if len(rep.Other) != 2 || rep.Other[0].Currency != domain.CurrencyEUR || rep.Other[1].Currency != domain.CurrencyUAH {
		t.Fatalf("Other order = %+v, want EUR then UAH", rep.Other)
	}
	if rep.Other[0].Total != 999 || rep.Total != 150000 {
		t.Fatalf("EUR bill must not leak into another currency: %+v / total %d", rep.Other[0], rep.Total)
	}
}

func TestReportsRangeInvalidMonths(t *testing.T) {
	svc := NewReports(newRepos())
	for _, n := range []int{0, 1, 4, 24, -3} {
		if _, err := svc.Range(context.Background(), 1, n, time.Now(), time.UTC); ValidationReason(err) != ReasonMonths {
			t.Errorf("Range(%d) = %v, want reason %q", n, err, ReasonMonths)
		}
	}
}

func TestReportsCurrentMonth(t *testing.T) {
	ctx := context.Background()
	repos := newRepos()
	svc := NewReports(repos)
	user := seedUser(t, repos, "Europe/Kyiv")
	loc := kyiv(t)
	sep, oct := period(2026, time.September), period(2026, time.October)

	seedRent(t, repos, user.ID, sep, 1000, domain.CurrencyUAH, at(t, loc, "2026-09-02 10:00"))
	seedBill(t, repos, user.ID, sep, domain.CategoryInternet, 300, domain.CurrencyUAH, at(t, loc, "2026-09-01 10:00"))

	rep, err := svc.CurrentMonth(ctx, user.ID, at(t, loc, "2026-09-20 10:00"), loc)
	if err != nil {
		t.Fatalf("CurrentMonth: %v", err)
	}
	if rep.Totals.Period != sep || rep.Totals.Total != 1300 || rep.Totals.Rent != 1000 || rep.Totals.Utilities != 300 {
		t.Fatalf("Totals = %+v", rep.Totals)
	}
	if rep.Totals.ByCategory["internet"] != 300 {
		t.Fatalf("ByCategory = %v", rep.Totals.ByCategory)
	}
	if len(rep.Payments) != 2 || rep.Payments[0].Category != "internet" {
		t.Fatalf("Payments = %+v", rep.Payments)
	}

	// 22:30 UTC on Sep 30 is already October in Kyiv: an empty month.
	rep, err = svc.CurrentMonth(ctx, user.ID, time.Date(2026, time.September, 30, 22, 30, 0, 0, time.UTC), loc)
	if err != nil {
		t.Fatalf("CurrentMonth: %v", err)
	}
	if rep.Totals.Period != oct || rep.Totals.Total != 0 || rep.Totals.ByCategory == nil || len(rep.Payments) != 0 {
		t.Fatalf("empty month wrong: %+v", rep)
	}
	if rep.Totals.Currency != domain.CurrencyUAH {
		t.Fatalf("empty month currency = %q", rep.Totals.Currency)
	}
}
