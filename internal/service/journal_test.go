package service

import (
	"context"
	"reflect"
	"testing"
	"time"

	"github.com/Octanium91/home-bot-go/internal/domain"
)

func TestServicesRecordJournalEntries(t *testing.T) {
	ctx := context.Background()
	repos := newRepos()
	j := repos.Journal.(*fakeJournal)
	user := seedUser(t, repos, "Europe/Kyiv")
	settings := domain.DefaultHomeSettings(user.ID)
	settings.RentAmount = 1_000_000
	p := domain.Period{Year: 2026, Month: time.October}

	rent := NewRent(repos)
	if _, err := rent.MarkPaid(ctx, user, settings, p, 0, ""); err != nil {
		t.Fatalf("MarkPaid: %v", err)
	}
	// A refused action records nothing.
	if _, err := rent.MarkPaid(ctx, user, settings, p, 0, ""); ValidationReason(err) != ReasonAlreadyPaid {
		t.Fatalf("second MarkPaid = %v", err)
	}
	bills := NewBills(repos)
	bill, err := bills.Add(ctx, user.ID, domain.CategoryGas, 45_000, domain.CurrencyUAH, p, time.Time{}, "", "")
	if err != nil {
		t.Fatalf("Bills.Add: %v", err)
	}
	if err := bills.Delete(ctx, user.ID, bill.ID); err != nil {
		t.Fatalf("Bills.Delete: %v", err)
	}
	meters := NewMeters(repos)
	if _, err := meters.Record(ctx, user.ID, p, domain.MeterGas, 1234.5, "", ""); err != nil {
		t.Fatalf("Meters.Record: %v", err)
	}
	if err := meters.ConfirmSubmitted(ctx, user.ID, p, time.Time{}); err != nil {
		t.Fatalf("ConfirmSubmitted: %v", err)
	}
	invs := NewInverters(repos, &fakeScanner{}, nil)
	inv, err := invs.AddDiscovered(ctx, user.ID, discovered("10.0.0.1", 502, domain.ProtocolModbusTCP, nil), "Garage")
	if err != nil {
		t.Fatalf("AddDiscovered: %v", err)
	}
	if err := invs.SetEnabled(ctx, user.ID, inv.ID, false); err != nil {
		t.Fatalf("SetEnabled: %v", err)
	}
	if err := invs.Delete(ctx, user.ID, inv.ID); err != nil {
		t.Fatalf("Delete: %v", err)
	}

	entries := j.recorded()
	var types []string
	for _, e := range entries {
		types = append(types, e.Type)
		if e.UserID != user.ID || e.OccurredAt.IsZero() {
			t.Errorf("%s: user %d at %v", e.Type, e.UserID, e.OccurredAt)
		}
	}
	want := []string{
		domain.EntryRentPaid, domain.EntryBillAdded, domain.EntryPaymentDeleted, domain.EntryMeterReading,
		domain.EntryMetersSubmitted, domain.EntryInverterAdded, domain.EntryInverterDisabled, domain.EntryInverterRemoved,
	}
	if !reflect.DeepEqual(types, want) {
		t.Fatalf("journal types = %v, want %v", types, want)
	}
	if e := entries[0]; e.Category != domain.JournalFinance || e.Details["amount"] != int64(1_000_000) || e.Details["period"] != "2026-10" {
		t.Errorf("rent_paid = %+v", e)
	}
	if e := entries[5]; e.Category != domain.JournalDevice || e.InverterID != inv.ID || e.Details["name"] != "Garage" {
		t.Errorf("inverter_added = %+v", e)
	}
	// The removed inverter is named in the details; its row is gone.
	if e := entries[7]; e.InverterID != 0 || e.Details["inverter_id"] != inv.ID || e.Details["name"] != "Garage" {
		t.Errorf("inverter_removed = %+v", e)
	}
}

func TestSaveSettingsHistoryMonths(t *testing.T) {
	ctx := context.Background()
	repos := newRepos()
	home := NewHome(repos, "Europe/Kyiv")
	user := seedUser(t, repos, "Europe/Kyiv")

	s := domain.DefaultHomeSettings(user.ID)
	s.HistoryMonths = 0 // means the default
	if err := home.SaveSettings(ctx, s); err != nil || s.HistoryMonths != domain.DefaultHistoryMonths {
		t.Fatalf("SaveSettings with 0 months: %v, months=%d", err, s.HistoryMonths)
	}
	for _, months := range []int{domain.MinHistoryMonths, 12, domain.MaxHistoryMonths} {
		s.HistoryMonths = months
		if err := home.SaveSettings(ctx, s); err != nil {
			t.Errorf("SaveSettings with %d months: %v", months, err)
		}
	}
	for _, months := range []int{-1, domain.MaxHistoryMonths + 1} {
		s.HistoryMonths = months
		if err := home.SaveSettings(ctx, s); ValidationReason(err) != ReasonHistoryMonths {
			t.Errorf("SaveSettings with %d months = %v, want reason %q", months, err, ReasonHistoryMonths)
		}
	}
}
