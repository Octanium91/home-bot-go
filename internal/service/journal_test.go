package service

import (
	"context"
	"errors"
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
	settings.RentEnabled = true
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

// TestSaveSettingsJournal: switching the rent on or off and changing the
// meters go to the journal; the rent switched on and the first meters of a
// home without any are dated, so the months before are never overdue.
func TestSaveSettingsJournal(t *testing.T) {
	ctx := context.Background()
	repos := newRepos()
	j := repos.Journal.(*fakeJournal)
	home := NewHome(repos, "Europe/Kyiv")
	user := seedUser(t, repos, "Europe/Kyiv")

	s := domain.DefaultHomeSettings(user.ID)
	s.RentEnabled, s.Meters = false, nil
	if err := home.SaveSettings(ctx, s); err != nil {
		t.Fatal(err)
	}
	if n := len(j.recorded()); n != 0 {
		t.Fatalf("the first save records nothing, got %d entries", n)
	}
	// Saving the same again records nothing either.
	if err := home.SaveSettings(ctx, s); err != nil || len(j.recorded()) != 0 {
		t.Fatalf("unchanged save: %v, %d entries", err, len(j.recorded()))
	}

	before := time.Now()
	s.RentEnabled, s.RentAmount = true, 900_000
	s.Meters = []domain.MeterType{domain.MeterElectricity}
	if err := home.SaveSettings(ctx, s); err != nil {
		t.Fatal(err)
	}
	stored, _ := home.Settings(ctx, user.ID)
	if stored.RentSince.Before(before) || stored.MetersSince.Before(before) {
		t.Errorf("since = %v / %v, want now", stored.RentSince, stored.MetersSince)
	}
	s.RentEnabled = false
	s.Meters = []domain.MeterType{domain.MeterElectricity, domain.MeterGas}
	if err := home.SaveSettings(ctx, s); err != nil {
		t.Fatal(err)
	}
	if again, _ := home.Settings(ctx, user.ID); !again.MetersSince.Equal(stored.MetersSince) {
		t.Errorf("a second meter keeps the date of the first: %v -> %v", stored.MetersSince, again.MetersSince)
	}

	var types []string
	for _, e := range j.recorded() {
		types = append(types, e.Type)
		if e.Category != domain.JournalSettings || e.UserID != user.ID {
			t.Errorf("%s: category %q user %d", e.Type, e.Category, e.UserID)
		}
	}
	want := []string{domain.EntryRentEnabled, domain.EntryMetersChanged, domain.EntryRentDisabled, domain.EntryMetersChanged}
	if !reflect.DeepEqual(types, want) {
		t.Fatalf("journal types = %v, want %v", types, want)
	}
	entries := j.recorded()
	if d := entries[0].Details; d["amount"] != int64(900_000) {
		t.Errorf("rent_enabled details = %+v", d)
	}
	if d := entries[3].Details; !reflect.DeepEqual(d["meters"], []string{"electricity", "gas"}) {
		t.Errorf("meters_changed details = %+v", d)
	}
}

// TestPhotoDeletedJournal: deleting a photo is journaled.
func TestPhotoDeletedJournal(t *testing.T) {
	ctx := context.Background()
	repos := newRepos()
	j := repos.Journal.(*fakeJournal)
	user := seedUser(t, repos, "Europe/Kyiv")
	photos := NewPhotos(repos, NewMeters(repos), NewBills(repos))
	ph := &domain.Photo{UserID: user.ID, FileID: "f", Period: domain.Period{Year: 2026, Month: time.October}, Meter: domain.MeterGas}
	if err := photos.Save(ctx, ph); err != nil {
		t.Fatal(err)
	}
	if err := photos.Delete(ctx, ph); err != nil {
		t.Fatal(err)
	}
	entries := j.recorded()
	if len(entries) != 1 || entries[0].Type != domain.EntryPhotoDeleted || entries[0].Category != domain.JournalFinance ||
		entries[0].Details["photo_id"] != ph.ID || entries[0].Details["meter"] != "gas" || entries[0].Details["period"] != "2026-10" {
		t.Fatalf("journal = %+v", entries)
	}
}

// TestBillsRemoveJournal: a payment removed from a report is journaled with
// what it was.
func TestBillsRemoveJournal(t *testing.T) {
	ctx := context.Background()
	repos := newRepos()
	j := repos.Journal.(*fakeJournal)
	user := seedUser(t, repos, "Europe/Kyiv")
	bills := NewBills(repos)
	p := domain.Period{Year: 2026, Month: time.September}
	bill, err := bills.Add(ctx, user.ID, domain.CategoryWater, 32_000, domain.CurrencyUAH, p, time.Time{}, "", "")
	if err != nil {
		t.Fatal(err)
	}
	if err := bills.Remove(ctx, user.ID, bill); err != nil {
		t.Fatal(err)
	}
	if err := bills.Remove(ctx, user.ID, bill); !errors.Is(err, domain.ErrNotFound) {
		t.Errorf("removed twice = %v", err)
	}
	entries := j.recorded()
	last := entries[len(entries)-1]
	want := map[string]any{"payment_id": bill.ID, "kind": string(domain.PaymentUtility), "category": "water",
		"amount": int64(32_000), "currency": "UAH", "period": "2026-09"}
	if last.Type != domain.EntryPaymentDeleted || !reflect.DeepEqual(last.Details, want) {
		t.Errorf("entry = %s %+v", last.Type, last.Details)
	}
}

// TestSaveSettingsRentBackOn: the rent switched off and on again within a
// day keeps its date (a month already due stays due); after a longer break
// it starts anew.
func TestSaveSettingsRentBackOn(t *testing.T) {
	ctx := context.Background()
	repos := newRepos()
	j := repos.Journal.(*fakeJournal)
	home := NewHome(repos, "Europe/Kyiv")
	user := seedUser(t, repos, "Europe/Kyiv")

	s := domain.DefaultHomeSettings(user.ID)
	s.RentEnabled = false
	if err := home.SaveSettings(ctx, s); err != nil {
		t.Fatal(err)
	}
	s.RentEnabled = true
	if err := home.SaveSettings(ctx, s); err != nil {
		t.Fatal(err)
	}
	// Dated three days back, so that a new date tells from it.
	first, _ := home.Settings(ctx, user.ID)
	since := first.RentSince.Add(-72 * time.Hour)
	first.RentSince = since
	if err := repos.HomeSettings.Upsert(ctx, first); err != nil {
		t.Fatal(err)
	}
	toggle := func(on bool) *domain.HomeSettings {
		t.Helper()
		cur, _ := home.Settings(ctx, user.ID)
		cur.RentEnabled = on
		if err := home.SaveSettings(ctx, cur); err != nil {
			t.Fatal(err)
		}
		got, _ := home.Settings(ctx, user.ID)
		return got
	}
	toggle(false)
	if got := toggle(true); !got.RentSince.Equal(since) {
		t.Errorf("back on at once: since %v, want %v", got.RentSince, since)
	}

	// Switched off two days ago: a new rent.
	toggle(false)
	j.mu.Lock()
	for i := range j.entries {
		j.entries[i].OccurredAt = j.entries[i].OccurredAt.Add(-48 * time.Hour)
	}
	j.mu.Unlock()
	if got := toggle(true); !got.RentSince.After(since) {
		t.Errorf("back on after two days: since %v, want after %v", got.RentSince, since)
	}
}
