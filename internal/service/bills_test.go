package service

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/Octanium91/home-bot-go/internal/domain"
)

func TestBillsAdd(t *testing.T) {
	ctx := context.Background()
	repos := newRepos()
	svc := NewBills(repos)
	fixed := time.Date(2026, time.September, 10, 8, 0, 0, 0, time.UTC)
	svc.now = func() time.Time { return fixed }
	user := seedUser(t, repos, "Europe/Kyiv")
	sep := period(2026, time.September)

	cases := []struct {
		name   string
		userID int64
		cat    domain.UtilityCategory
		amount int64
		cur    domain.Currency
		period domain.Period
		paidAt time.Time
		note   string
		source domain.PaymentSource
		reason string
	}{
		{"ok", user.ID, domain.CategoryElectricity, 45000, domain.CurrencyUAH, sep, fixed, " note ", "", ""},
		{"defaults from zero paidAt/period", user.ID, domain.CategoryGas, 100, domain.CurrencyUAH, domain.Period{}, time.Time{}, "", domain.SourceOCR, ""},
		{"period from paidAt", user.ID, domain.CategoryWater, 100, domain.CurrencyEUR, domain.Period{}, time.Date(2026, time.July, 31, 23, 0, 0, 0, time.UTC), "", "", ""},
		{"no user", 0, domain.CategoryGas, 100, domain.CurrencyUAH, sep, fixed, "", "", ReasonUser},
		{"bad category", user.ID, "cable", 100, domain.CurrencyUAH, sep, fixed, "", "", ReasonCategory},
		{"zero amount", user.ID, domain.CategoryGas, 0, domain.CurrencyUAH, sep, fixed, "", "", ReasonAmount},
		{"negative amount", user.ID, domain.CategoryGas, -1, domain.CurrencyUAH, sep, fixed, "", "", ReasonAmount},
		{"bad currency", user.ID, domain.CategoryGas, 100, "GBP", sep, fixed, "", "", ReasonCurrency},
		{"note too long", user.ID, domain.CategoryGas, 100, domain.CurrencyUAH, sep, fixed, strings.Repeat("x", MaxTextLen+1), "", ReasonNote},
		// The note limit counts characters: 500 Cyrillic letters are 1000
		// bytes but still fit, one more letter does not.
		{"cyrillic note at the limit", user.ID, domain.CategoryGas, 100, domain.CurrencyUAH, sep, fixed, strings.Repeat("ж", MaxTextLen), "", ""},
		{"cyrillic note too long", user.ID, domain.CategoryGas, 100, domain.CurrencyUAH, sep, fixed, strings.Repeat("ж", MaxTextLen+1), "", ReasonNote},
		{"bad source", user.ID, domain.CategoryGas, 100, domain.CurrencyUAH, sep, fixed, "", "sms", ReasonSource},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			pay, err := svc.Add(ctx, tc.userID, tc.cat, tc.amount, tc.cur, tc.period, tc.paidAt, tc.note, tc.source)
			if got := ValidationReason(err); got != tc.reason {
				t.Fatalf("Add = %v (reason %q), want %q", err, got, tc.reason)
			}
			if tc.reason != "" {
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if pay.ID == 0 || pay.Kind != domain.PaymentUtility || pay.Category != string(tc.cat) || pay.UserID != tc.userID {
				t.Fatalf("payment fields wrong: %+v", pay)
			}
			if pay.Note != strings.TrimSpace(tc.note) {
				t.Fatalf("note not trimmed: %q", pay.Note)
			}
			wantPaidAt := tc.paidAt
			if wantPaidAt.IsZero() {
				wantPaidAt = fixed
			}
			if !pay.PaidAt.Equal(wantPaidAt) {
				t.Fatalf("PaidAt = %v, want %v", pay.PaidAt, wantPaidAt)
			}
			wantPeriod := tc.period
			if wantPeriod.IsZero() {
				wantPeriod = domain.PeriodOf(wantPaidAt)
			}
			if pay.Period != wantPeriod {
				t.Fatalf("Period = %s, want %s", pay.Period, wantPeriod)
			}
			wantSource := tc.source
			if wantSource == "" {
				wantSource = domain.SourceManual
			}
			if pay.Source != wantSource {
				t.Fatalf("Source = %q, want %q", pay.Source, wantSource)
			}
		})
	}
}

// TestBillsChange: the month, the date and the note of a payment are
// corrected, checked first, and the journal keeps what they were.
func TestBillsChange(t *testing.T) {
	ctx := context.Background()
	repos := newRepos()
	j := repos.Journal.(*fakeJournal)
	svc := NewBills(repos)
	user := seedUser(t, repos, "Europe/Kyiv")
	sep := period(2026, time.September)
	paid := time.Date(2026, time.October, 5, 0, 0, 0, 0, time.UTC)
	bill := seedBill(t, repos, user.ID, sep, domain.CategoryGas, 200, domain.CurrencyUAH, paid)

	got, err := svc.Change(ctx, user.ID, bill.ID, func(p *domain.Payment) {
		p.Period, p.PaidAt, p.Note = sep.Prev(), paid.AddDate(0, 0, -1), "No. 42"
	})
	if err != nil {
		t.Fatalf("Change: %v", err)
	}
	if got.Period != sep.Prev() || got.PaidAt.Day() != 4 || got.Note != "No. 42" {
		t.Fatalf("changed = %+v", got)
	}
	if stored, _ := svc.Get(ctx, user.ID, bill.ID); stored.Period != sep.Prev() || stored.Note != "No. 42" {
		t.Fatalf("stored = %+v", stored)
	}
	entries := j.recorded()
	if len(entries) != 1 || entries[0].Type != domain.EntryPaymentChanged {
		t.Fatalf("journal = %+v", entries)
	}
	d := entries[0].Details
	if d["payment_id"] != bill.ID || !reflect.DeepEqual(d["period"], map[string]any{"from": "2026-09", "to": "2026-08"}) ||
		!reflect.DeepEqual(d["paid_at"], map[string]any{"from": "2026-10-05", "to": "2026-10-04"}) ||
		!reflect.DeepEqual(d["note"], map[string]any{"from": "", "to": "No. 42"}) {
		t.Errorf("details = %v", d)
	}

	// Refused: a note too long, a month taken away; another user's payment.
	if _, err := svc.Change(ctx, user.ID, bill.ID, func(p *domain.Payment) { p.Note = strings.Repeat("x", MaxTextLen+1) }); ValidationReason(err) != ReasonNote {
		t.Errorf("long note = %v", err)
	}
	if _, err := svc.Change(ctx, user.ID, bill.ID, func(p *domain.Payment) { p.Period = domain.Period{} }); ValidationReason(err) != ReasonPeriod {
		t.Errorf("no month = %v", err)
	}
	other := &domain.User{TelegramID: 7, ChatID: 7}
	_ = repos.Users.Create(ctx, other)
	if _, err := svc.Change(ctx, other.ID, bill.ID, func(*domain.Payment) {}); !errors.Is(err, domain.ErrNotFound) {
		t.Errorf("another user's payment = %v", err)
	}
	if n := len(j.recorded()); n != 1 {
		t.Errorf("refused changes were journaled: %d entries", n)
	}
}

func TestBillsListAndDelete(t *testing.T) {
	ctx := context.Background()
	repos := newRepos()
	svc := NewBills(repos)
	user := seedUser(t, repos, "Europe/Kyiv")
	other := &domain.User{TelegramID: 7, ChatID: 7}
	_ = repos.Users.Create(ctx, other)
	sep := period(2026, time.September)
	base := time.Date(2026, time.September, 1, 0, 0, 0, 0, time.UTC)

	rent := seedRent(t, repos, user.ID, sep, 1000, domain.CurrencyUAH, base.AddDate(0, 0, 5))
	bill := seedBill(t, repos, user.ID, sep, domain.CategoryGas, 200, domain.CurrencyUAH, base.AddDate(0, 0, 2))
	seedBill(t, repos, user.ID, sep.Prev(), domain.CategoryGas, 999, domain.CurrencyUAH, base.AddDate(0, 0, -10))
	seedBill(t, repos, other.ID, sep, domain.CategoryGas, 5, domain.CurrencyUAH, base)

	list, err := svc.List(ctx, user.ID, sep)
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(list) != 2 || list[0].ID != bill.ID || list[1].ID != rent.ID {
		t.Fatalf("List must return both kinds of the month ordered by paid_at, got %+v", list)
	}
	if _, err := svc.List(ctx, user.ID, domain.Period{}); ValidationReason(err) != ReasonPeriod {
		t.Fatalf("List zero period = %v", err)
	}

	if err := svc.Delete(ctx, other.ID, bill.ID); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("Delete by another user = %v, want ErrNotFound", err)
	}
	if err := svc.Delete(ctx, user.ID, bill.ID); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	list, _ = svc.List(ctx, user.ID, sep)
	if len(list) != 1 || list[0].ID != rent.ID {
		t.Fatalf("bill not deleted: %+v", list)
	}
}
