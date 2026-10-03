package postgres

// Pure unit tests for the mapping / helper code. They need no database; the
// end-to-end repository tests live in postgres_test.go.

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/Octanium91/home-bot-go/internal/domain"
)

func TestWrapErr(t *testing.T) {
	plain := errors.New("boom")
	tests := []struct {
		name          string
		err           error
		wantNil       bool
		wantIs        error // expected domain sentinel (nil = none)
		keepsOriginal bool  // errors.Is(got, err) must hold
	}{
		{name: "nil", err: nil, wantNil: true},
		{name: "no rows", err: pgx.ErrNoRows, wantIs: domain.ErrNotFound},
		{name: "wrapped no rows", err: fmt.Errorf("q: %w", pgx.ErrNoRows), wantIs: domain.ErrNotFound},
		{name: "foreign key", err: &pgconn.PgError{Code: sqlstateForeignKeyViolation}, wantIs: domain.ErrNotFound, keepsOriginal: true},
		{name: "check", err: &pgconn.PgError{Code: sqlstateCheckViolation}, wantIs: domain.ErrValidation, keepsOriginal: true},
		{name: "unique", err: &pgconn.PgError{Code: sqlstateUniqueViolation}, wantIs: domain.ErrValidation, keepsOriginal: true},
		{name: "numeric overflow", err: &pgconn.PgError{Code: sqlstateNumericOutOfRange, Message: "numeric field overflow"}, wantIs: domain.ErrValidation, keepsOriginal: true},
		{name: "other pg error", err: &pgconn.PgError{Code: "42P01"}, keepsOriginal: true},
		{name: "plain", err: plain, keepsOriginal: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := wrapErr("do thing", tc.err)
			if tc.wantNil {
				if got != nil {
					t.Fatalf("want nil, got %v", got)
				}
				return
			}
			if got == nil {
				t.Fatal("want error, got nil")
			}
			if !strings.Contains(got.Error(), "postgres: do thing") {
				t.Errorf("message %q lacks operation prefix", got)
			}
			if tc.wantIs != nil && !errors.Is(got, tc.wantIs) {
				t.Errorf("errors.Is(%v, %v) = false", got, tc.wantIs)
			}
			if tc.wantIs == nil {
				if errors.Is(got, domain.ErrNotFound) || errors.Is(got, domain.ErrValidation) {
					t.Errorf("%v unexpectedly maps to a domain sentinel", got)
				}
			}
			if tc.keepsOriginal && !errors.Is(got, tc.err) {
				t.Errorf("original error lost from chain: %v", got)
			}
		})
	}
}

// fakePinger fails the first `failures` pings and succeeds afterwards.
type fakePinger struct {
	failures int
	calls    int
	err      error
	onCall   func()
}

func (f *fakePinger) Ping(ctx context.Context) error {
	f.calls++
	if f.onCall != nil {
		f.onCall()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if f.calls <= f.failures {
		return f.err
	}
	return nil
}

func TestPingWithRetry(t *testing.T) {
	refused := errors.New("connection refused")

	t.Run("succeeds after transient failures", func(t *testing.T) {
		p := &fakePinger{failures: 3, err: refused}
		if err := pingWithRetry(context.Background(), p, time.Millisecond, time.Second); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if p.calls != 4 {
			t.Errorf("calls = %d, want 4", p.calls)
		}
	})

	t.Run("gives up after maxWait", func(t *testing.T) {
		p := &fakePinger{failures: 1 << 30, err: refused}
		err := pingWithRetry(context.Background(), p, 5*time.Millisecond, 40*time.Millisecond)
		if err == nil {
			t.Fatal("want error, got nil")
		}
		if !errors.Is(err, refused) {
			t.Errorf("last ping error not in chain: %v", err)
		}
		if p.calls < 2 || p.calls > 10 {
			t.Errorf("calls = %d, want a handful of retries", p.calls)
		}
	})

	t.Run("stops when the context is cancelled", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		p := &fakePinger{failures: 1 << 30, err: refused, onCall: cancel}
		err := pingWithRetry(ctx, p, time.Hour, time.Hour)
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("want context.Canceled, got %v", err)
		}
		if p.calls != 1 {
			t.Errorf("calls = %d, want 1", p.calls)
		}
	})
}

func TestConnectRejectsBadDSN(t *testing.T) {
	// A parse failure must be reported immediately, without the retry loop;
	// the short deadline guards the test should parsing ever accept it.
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if _, err := Connect(ctx, "host=localhost this-is-not-a-keyword-value-pair"); err == nil {
		t.Fatal("want error for malformed dsn")
	}
}

func TestFoldTotals(t *testing.T) {
	jan := domain.Period{Year: 2026, Month: time.January}
	feb := domain.Period{Year: 2026, Month: time.February}
	mar := domain.Period{Year: 2026, Month: time.March}
	// Rows arrive as sqlPaymentTotals orders them: period, currency, kind, category.
	rows := []totalsRow{
		{period: jan, kind: domain.PaymentUtility, category: "electricity", currency: domain.CurrencyUAH, amount: 1200},
		{period: jan, kind: domain.PaymentUtility, category: "gas", currency: domain.CurrencyUAH, amount: 800},
		{period: jan, kind: domain.PaymentRent, category: "rent", currency: domain.CurrencyUSD, amount: 50000},
		{period: feb, kind: domain.PaymentUtility, category: "water", currency: domain.CurrencyEUR, amount: 100},
		{period: feb, kind: domain.PaymentUtility, category: "water", currency: domain.CurrencyUAH, amount: 300},
		{period: mar, kind: domain.PaymentRent, category: "rent", currency: domain.CurrencyUAH, amount: 60000},
		{period: mar, kind: domain.PaymentUtility, category: "gas", currency: domain.CurrencyUAH, amount: 500},
	}
	got := foldTotals(rows)
	want := []domain.MonthTotals{
		// January mixes a USD rent with UAH bills: one element per currency,
		// never 50000 + 2000 under a single label.
		{Period: jan, Utilities: 2000, Total: 2000, Currency: domain.CurrencyUAH,
			ByCategory: map[string]int64{"electricity": 1200, "gas": 800}},
		{Period: jan, Rent: 50000, Total: 50000, Currency: domain.CurrencyUSD, ByCategory: map[string]int64{}},
		// Two water bills in different currencies stay apart as well.
		{Period: feb, Utilities: 100, Total: 100, Currency: domain.CurrencyEUR, ByCategory: map[string]int64{"water": 100}},
		{Period: feb, Utilities: 300, Total: 300, Currency: domain.CurrencyUAH, ByCategory: map[string]int64{"water": 300}},
		// A single-currency month (the normal case) is exactly one element.
		{Period: mar, Rent: 60000, Utilities: 500, Total: 60500, Currency: domain.CurrencyUAH,
			ByCategory: map[string]int64{"gas": 500}},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("foldTotals mismatch:\n got %+v\nwant %+v", got, want)
	}

	t.Run("every element is single-currency and internally consistent", func(t *testing.T) {
		sums := map[domain.Currency]int64{}
		for _, row := range rows {
			sums[row.currency] += row.amount
		}
		folded := map[domain.Currency]int64{}
		for _, mt := range got {
			if mt.Total != mt.Rent+mt.Utilities {
				t.Errorf("%s %s: Total %d != Rent %d + Utilities %d", mt.Period, mt.Currency, mt.Total, mt.Rent, mt.Utilities)
			}
			folded[mt.Currency] += mt.Total
		}
		if !reflect.DeepEqual(folded, sums) {
			t.Errorf("per-currency totals %v, want %v", folded, sums)
		}
	})

	t.Run("rent and utilities of one currency fold into one element", func(t *testing.T) {
		got := foldTotals([]totalsRow{
			{period: jan, kind: domain.PaymentRent, category: "rent", currency: domain.CurrencyEUR, amount: 20},
			{period: jan, kind: domain.PaymentUtility, category: "gas", currency: domain.CurrencyEUR, amount: 10},
		})
		if len(got) != 1 || got[0].Currency != domain.CurrencyEUR || got[0].Rent != 20 || got[0].Utilities != 10 || got[0].Total != 30 {
			t.Errorf("got %+v", got)
		}
	})

	t.Run("empty input yields empty non-nil slice", func(t *testing.T) {
		got := foldTotals(nil)
		if got == nil || len(got) != 0 {
			t.Errorf("got %#v", got)
		}
	})
}

func TestApplyInverterDefaults(t *testing.T) {
	t.Run("fills zero values from the column defaults", func(t *testing.T) {
		inv := &domain.Inverter{Host: "10.0.0.5", Protocol: domain.ProtocolSolarmanV5}
		applyInverterDefaults(inv)
		if inv.Name != "Inverter" || inv.Port != 8899 || inv.UnitID != 1 || inv.BatteryLowPct != 30 || inv.OverheatTempC != 65 ||
			inv.Mode != domain.ModeAuto {
			t.Errorf("defaults not applied: %+v", inv)
		}
	})
	t.Run("keeps explicit values", func(t *testing.T) {
		inv := &domain.Inverter{Name: "Garage", Host: "10.0.0.5", Port: 1502, Protocol: domain.ProtocolModbusTCP,
			UnitID: 3, BatteryLowPct: 20, OverheatTempC: 70, Mode: domain.ModeSolar}
		before := *inv
		applyInverterDefaults(inv)
		if *inv != before {
			t.Errorf("explicit values changed: %+v", inv)
		}
	})
}

func TestAlertArrays(t *testing.T) {
	events, enabled := alertArrays(map[domain.EventType]bool{
		domain.EventPVStopped: true,
		domain.EventGridLost:  false,
		domain.EventOverheat:  true,
	})
	wantEvents := []string{"grid_lost", "overheat", "pv_stopped"}
	wantEnabled := []bool{false, true, true}
	if !reflect.DeepEqual(events, wantEvents) || !reflect.DeepEqual(enabled, wantEnabled) {
		t.Errorf("got %v / %v, want %v / %v", events, enabled, wantEvents, wantEnabled)
	}
	if e, en := alertArrays(nil); len(e) != 0 || len(en) != 0 {
		t.Errorf("nil map: got %v / %v", e, en)
	}
}

func TestStateRoundTrip(t *testing.T) {
	since := time.Date(2026, 3, 1, 10, 0, 0, 0, time.UTC)
	updated := since.Add(25 * time.Minute)
	in := &domain.InverterState{
		InverterID:        1, // overridden by the key column on decode
		Initialized:       true,
		Online:            true,
		ConsecutiveErrors: 2,
		GridPresent:       true,
		OverheatSince:     &since,
		FullLoadAlerted:   true,
		Last: &domain.Telemetry{
			TakenAt: since, BatterySOC: 87, BatteryPowerW: -450, TempC: 41.5,
			Raw: map[string]float64{"pv1_power": 1234},
		},
		UpdatedAt: since,
	}
	raw, err := encodeState(in)
	if err != nil {
		t.Fatalf("encode: %v", err)
	}
	out, err := decodeState(raw, 42, updated)
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	if out.InverterID != 42 || !out.UpdatedAt.Equal(updated) {
		t.Errorf("key / updated_at not taken from the row: %+v", out)
	}
	if !out.Initialized || !out.Online || out.ConsecutiveErrors != 2 || !out.GridPresent || !out.FullLoadAlerted {
		t.Errorf("flags lost: %+v", out)
	}
	if out.OverheatSince == nil || !out.OverheatSince.Equal(since) {
		t.Errorf("overheat timer lost: %v", out.OverheatSince)
	}
	if out.FullLoadSince != nil || out.PVStoppedSince != nil {
		t.Errorf("nil timers became non-nil: %+v", out)
	}
	if out.Last == nil || out.Last.BatterySOC != 87 || out.Last.BatteryPowerW != -450 || out.Last.TempC != 41.5 || out.Last.Raw["pv1_power"] != 1234 {
		t.Errorf("last sample lost: %+v", out.Last)
	}

	t.Run("empty document decodes to a fresh state", func(t *testing.T) {
		out, err := decodeState(nil, 7, updated)
		if err != nil {
			t.Fatalf("decode: %v", err)
		}
		if out.InverterID != 7 || out.Initialized || out.Last != nil {
			t.Errorf("got %+v", out)
		}
	})
	t.Run("corrupt document is an error", func(t *testing.T) {
		if _, err := decodeState([]byte("{not json"), 7, updated); err == nil {
			t.Error("want error")
		}
	})
}

func TestSmallHelpers(t *testing.T) {
	if m := nonNilMap(nil); m == nil || len(m) != 0 {
		t.Errorf("nonNilMap(nil) = %#v", m)
	}
	orig := map[string]any{"a": 1}
	if m := nonNilMap(orig); reflect.ValueOf(m).Pointer() != reflect.ValueOf(orig).Pointer() {
		t.Error("nonNilMap must return the same map when non-nil")
	}

	if got := nowIfZero(time.Time{}); time.Since(got) > time.Minute {
		t.Errorf("nowIfZero(zero) = %v", got)
	}
	fixed := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	if got := nowIfZero(fixed); !got.Equal(fixed) {
		t.Errorf("nowIfZero(fixed) = %v", got)
	}

	for _, tc := range []struct{ limit, def, want int }{{0, 12, 12}, {-3, 12, 12}, {5, 12, 5}} {
		if got := limitOrDefault(tc.limit, tc.def); got != tc.want {
			t.Errorf("limitOrDefault(%d, %d) = %d, want %d", tc.limit, tc.def, got, tc.want)
		}
	}

	if got := nullablePeriod(domain.Period{}); got != nil {
		t.Errorf("nullablePeriod(zero) = %v, want nil", got)
	}
	p := domain.Period{Year: 2026, Month: time.September}
	if got := nullablePeriod(p); got == nil || !got.Equal(time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC)) {
		t.Errorf("nullablePeriod(%v) = %v", p, got)
	}
	// The DATE convention must round-trip through domain.PeriodOf.
	if back := domain.PeriodOf(p.Date()); back != p {
		t.Errorf("PeriodOf(Date()) = %v, want %v", back, p)
	}
}

func TestNewRepositoriesFillsEveryField(t *testing.T) {
	repos := NewRepositories(nil)
	v := reflect.ValueOf(*repos)
	for i := 0; i < v.NumField(); i++ {
		if v.Field(i).IsNil() {
			t.Errorf("Repositories.%s is nil", v.Type().Field(i).Name)
		}
	}
}
