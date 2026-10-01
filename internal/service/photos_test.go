package service

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/Octanium91/home-bot-go/internal/domain"
)

func TestPhotosSaveAndQueue(t *testing.T) {
	ctx := context.Background()
	repos := newRepos()
	user := seedUser(t, repos, "Europe/Kyiv")
	photos := NewPhotos(repos, NewMeters(repos))
	p := period(2026, time.October)

	for _, tc := range []struct {
		photo  *domain.Photo
		reason string
	}{
		{&domain.Photo{FileID: "f", Period: p}, ReasonUser},
		{&domain.Photo{UserID: user.ID, Period: p}, ReasonPhoto},
		{&domain.Photo{UserID: user.ID, FileID: "f"}, ReasonPeriod},
		{&domain.Photo{UserID: user.ID, FileID: "f", Period: p, Meter: "steam"}, ReasonMeter},
	} {
		if err := photos.Save(ctx, tc.photo); ValidationReason(err) != tc.reason {
			t.Errorf("Save(%+v) = %v, want reason %q", tc.photo, err, tc.reason)
		}
	}

	first := &domain.Photo{UserID: user.ID, FileID: "f1", Period: p}
	second := &domain.Photo{UserID: user.ID, FileID: "f2", Period: p, Purpose: domain.PhotoMeter}
	for _, ph := range []*domain.Photo{first, second} {
		if err := photos.Save(ctx, ph); err != nil {
			t.Fatalf("Save: %v", err)
		}
	}
	if first.Status != domain.PhotoQueued {
		t.Errorf("status = %q", first.Status)
	}
	got, err := photos.Next(ctx)
	if err != nil || got.ID != first.ID || got.Status != domain.PhotoReading {
		t.Fatalf("Next = %+v, %v; want the oldest photo", got, err)
	}
	// A restart puts the photo being read back in the queue.
	if n, err := photos.Requeue(ctx); err != nil || n != 1 {
		t.Fatalf("Requeue = %d, %v", n, err)
	}
	if got, _ := photos.Next(ctx); got == nil || got.ID != first.ID {
		t.Fatalf("Next after requeue = %+v", got)
	}
	if got, _ := photos.Next(ctx); got == nil || got.ID != second.ID {
		t.Fatalf("second Next = %+v", got)
	}
	if _, err := photos.Next(ctx); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("empty queue = %v", err)
	}
	if _, err := photos.Get(ctx, user.ID+1, first.ID); !errors.Is(err, domain.ErrNotFound) {
		t.Errorf("someone else's photo = %v", err)
	}
	if err := photos.Delete(ctx, user.ID, second.ID); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if _, err := photos.Get(ctx, user.ID, second.ID); !errors.Is(err, domain.ErrNotFound) {
		t.Errorf("deleted photo = %v", err)
	}
}

func TestPhotosConfirm(t *testing.T) {
	ctx := context.Background()
	repos := newRepos()
	j := repos.Journal.(*fakeJournal)
	user := seedUser(t, repos, "Europe/Kyiv")
	photos := NewPhotos(repos, NewMeters(repos))
	p := period(2026, time.October)
	read := 12345.6

	ph := &domain.Photo{UserID: user.ID, FileID: "f1", Period: p, Status: domain.PhotoReview,
		Meter: domain.MeterElectricity, Value: &read, ReadBy: "ollama", Model: "gemma"}
	if err := photos.Save(ctx, ph); err != nil {
		t.Fatal(err)
	}
	photos.RecordRead(ctx, ph, 1500*time.Millisecond)

	// Confirmed as read: source ocr, the photo is attached.
	r, err := photos.Confirm(ctx, ph, read)
	if err != nil {
		t.Fatalf("Confirm: %v", err)
	}
	if r.Source != domain.SourceOCR || r.PhotoFileID != "f1" || r.Meter != domain.MeterElectricity || r.Period != p {
		t.Errorf("reading = %+v", r)
	}
	stored, _ := photos.Get(ctx, user.ID, ph.ID)
	if stored.Status != domain.PhotoDone || stored.ReadingID != r.ID {
		t.Errorf("photo after confirm = %+v", stored)
	}
	// A second confirm (a double tap) is refused.
	if _, err := photos.Confirm(ctx, stored, read); ValidationReason(err) != ReasonPhoto {
		t.Errorf("second Confirm = %v", err)
	}

	// Corrected by the user: source manual.
	ph2 := &domain.Photo{UserID: user.ID, FileID: "f2", Period: p, Status: domain.PhotoReview,
		Meter: domain.MeterGas, Value: &read, ReadBy: "gemini"}
	if err := photos.Save(ctx, ph2); err != nil {
		t.Fatal(err)
	}
	if r, err := photos.Confirm(ctx, ph2, 2345.678); err != nil || r.Source != domain.SourceManual || r.Value != 2345.678 {
		t.Fatalf("corrected Confirm = %+v, %v", r, err)
	}
	// Nothing was read and no meter chosen yet.
	ph3 := &domain.Photo{UserID: user.ID, FileID: "f3", Period: p, Status: domain.PhotoManual}
	if err := photos.Save(ctx, ph3); err != nil {
		t.Fatal(err)
	}
	if _, err := photos.Confirm(ctx, ph3, 1); ValidationReason(err) != ReasonMeter {
		t.Errorf("Confirm without a meter = %v", err)
	}

	entries := j.recorded()
	if len(entries) != 3 || entries[0].Type != domain.EntryPhotoRead || entries[1].Type != domain.EntryMeterReading {
		t.Fatalf("journal = %+v", entries)
	}
	d := entries[0].Details
	if d["reader"] != "ollama" || d["meter"] != "electricity" || d["value"] != read || d["seconds"] != 1.5 || d["period"] != "2026-10" {
		t.Errorf("photo_read details = %+v", d)
	}
}
