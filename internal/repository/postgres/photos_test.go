package postgres

import (
	"context"
	"reflect"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/stdlib"
	"github.com/pressly/goose/v3"

	"github.com/Octanium91/home-bot-go/internal/domain"
	"github.com/Octanium91/home-bot-go/migrations"
)

func TestPhotos(t *testing.T) {
	db := newTestDB(t)
	ctx, photos := db.ctx, db.repos.Photos
	u := db.newUser(t, 1)
	other := db.newUser(t, 2)
	p := period(2026, time.October)

	first := &domain.Photo{UserID: u.ID, ChatID: 1, MessageID: 10, ReplyID: 11, FileID: "f1", FileUniqueID: "u1",
		Caption: "kitchen", Period: p}
	mustNoErr(t, "create", photos.Create(ctx, first))
	if first.ID == 0 || first.Status != domain.PhotoQueued || first.Purpose != domain.PhotoAuto || first.CreatedAt.IsZero() {
		t.Fatalf("created = %+v", first)
	}
	second := &domain.Photo{UserID: u.ID, ChatID: 1, FileID: "f2", Period: p, Purpose: domain.PhotoMeter,
		Meter: domain.MeterGas, MeterChosen: true}
	mustNoErr(t, "create second", photos.Create(ctx, second))
	mustNoErr(t, "create other", photos.Create(ctx, &domain.Photo{UserID: other.ID, ChatID: 2, FileID: "f3", Period: p}))

	_, err := photos.Get(ctx, other.ID, first.ID)
	mustErrIs(t, "someone else's photo", err, domain.ErrNotFound)
	got, err := photos.Get(ctx, u.ID, first.ID)
	mustNoErr(t, "get", err)
	if got.FileUniqueID != "u1" || got.Caption != "kitchen" || got.Period != p || got.Image != nil || got.Value != nil ||
		len(got.Readers) != 0 || got.ReadingID != 0 {
		t.Errorf("get = %+v", got)
	}

	// The queue serves the oldest photo first; a restart puts the photo
	// being read back.
	claimed, err := photos.Claim(ctx)
	mustNoErr(t, "claim", err)
	if claimed.ID != first.ID || claimed.Status != domain.PhotoReading {
		t.Fatalf("claimed = %+v", claimed)
	}
	n, err := photos.Requeue(ctx)
	mustNoErr(t, "requeue", err)
	if n != 1 {
		t.Errorf("requeued %d", n)
	}
	claimed, err = photos.Claim(ctx)
	mustNoErr(t, "claim again", err)
	if claimed.ID != first.ID {
		t.Fatalf("claimed after requeue = %d", claimed.ID)
	}

	// Every mutable field survives an update.
	reading := &domain.MeterReading{UserID: u.ID, Meter: domain.MeterElectricity, Value: 12345.6, Period: p, PhotoFileID: "f1"}
	mustNoErr(t, "reading", db.repos.MeterReadings.Create(ctx, reading))
	v := 12345.6
	claimed.ReplyID, claimed.Image, claimed.Period = 99, []byte{0xff, 0xd8, 1, 2}, period(2026, time.September)
	claimed.Status, claimed.Meter, claimed.MeterChosen, claimed.Value = domain.PhotoDone, domain.MeterElectricity, true, &v
	claimed.Kind, claimed.ReadBy, claimed.Model, claimed.Confidence = "meter", "gemini", "gemini-3.5-flash", 0.75
	claimed.Readers, claimed.Tried, claimed.Failures = []string{"gemini"}, []string{"ollama", "gemini"}, []string{"ollama:unavailable"}
	claimed.ReadingID = reading.ID
	before := claimed.UpdatedAt
	mustNoErr(t, "update", photos.Update(ctx, claimed))
	if !claimed.UpdatedAt.After(before) && !claimed.UpdatedAt.Equal(before) {
		t.Errorf("UpdatedAt went back: %v -> %v", before, claimed.UpdatedAt)
	}
	got, err = photos.Get(ctx, u.ID, first.ID)
	mustNoErr(t, "get updated", err)
	got.UpdatedAt, got.CreatedAt = claimed.UpdatedAt, claimed.CreatedAt
	if !reflect.DeepEqual(got, claimed) {
		t.Errorf("updated =\n%+v\nwant\n%+v", got, claimed)
	}

	// Only queued photos are served: the second one, then the other user's.
	claimed, err = photos.Claim(ctx)
	mustNoErr(t, "claim second", err)
	if claimed.ID != second.ID || claimed.Meter != domain.MeterGas || !claimed.MeterChosen || claimed.Purpose != domain.PhotoMeter {
		t.Fatalf("second claim = %+v", claimed)
	}
	_, err = photos.Claim(ctx)
	mustNoErr(t, "claim other", err)
	_, err = photos.Claim(ctx)
	mustErrIs(t, "empty queue", err, domain.ErrNotFound)

	mustErrIs(t, "delete someone else's", photos.Delete(ctx, other.ID, second.ID), domain.ErrNotFound)
	mustNoErr(t, "delete", photos.Delete(ctx, u.ID, second.ID))
	_, err = photos.Get(ctx, u.ID, second.ID)
	mustErrIs(t, "deleted", err, domain.ErrNotFound)
	gone := &domain.Photo{ID: second.ID, Period: p, Status: domain.PhotoDone}
	mustErrIs(t, "update deleted", photos.Update(ctx, gone), domain.ErrNotFound)

	// Bad values are refused by the schema.
	bad := &domain.Photo{UserID: u.ID, ChatID: 1, FileID: "f4", Period: p, Status: "lost"}
	mustErrIs(t, "unknown status", photos.Create(ctx, bad), domain.ErrValidation)
	mustErrIs(t, "unknown user", photos.Create(ctx, &domain.Photo{UserID: 9999, ChatID: 1, FileID: "f5", Period: p}), domain.ErrNotFound)

	// The user's reset removes the photos.
	mustNoErr(t, "reset", db.repos.Users.DeleteAllData(ctx, u.ID))
	if n := db.count(t, "photos", "user_id = $1", u.ID); n != 0 {
		t.Errorf("photos left after the reset: %d", n)
	}
}

func TestHomeSettingsMetersAndOCR(t *testing.T) {
	db := newTestDB(t)
	ctx, settings := db.ctx, db.repos.HomeSettings
	u := db.newUser(t, 1)

	s := domain.DefaultHomeSettings(u.ID)
	mustNoErr(t, "upsert defaults", settings.Upsert(ctx, s))
	got, err := settings.Get(ctx, u.ID)
	mustNoErr(t, "get", err)
	if !reflect.DeepEqual(got.Meters, domain.MeterTypes) || got.OCR != (domain.OCRSettings{OllamaEnabled: true}) {
		t.Errorf("defaults = %v %+v", got.Meters, got.OCR)
	}

	s.Meters = []domain.MeterType{domain.MeterElectricity, domain.MeterColdWater}
	s.OCR = domain.OCRSettings{OllamaEnabled: false, OllamaURL: "http://10.0.0.5:11434", OllamaModel: "gemma3:12b",
		GeminiEnabled: true, GeminiKey: "AIzaSyTest0123456789abcdefghijklmnopq", GeminiModel: "gemini-3.5-flash"}
	mustNoErr(t, "upsert", settings.Upsert(ctx, s))
	got, err = settings.Get(ctx, u.ID)
	mustNoErr(t, "get updated", err)
	if !reflect.DeepEqual(got.Meters, s.Meters) || got.OCR != s.OCR {
		t.Errorf("stored = %v %+v", got.Meters, got.OCR)
	}

	s.Meters = nil
	mustNoErr(t, "upsert without meters", settings.Upsert(ctx, s))
	got, err = settings.Get(ctx, u.ID)
	mustNoErr(t, "get without meters", err)
	if got.Meters == nil || len(got.Meters) != 0 {
		t.Errorf("no meters = %#v, want an empty list", got.Meters)
	}
}

// TestPhotosMigrationKeepsEveryMeter: homes set up before the meters were
// selectable keep all of them, and Ollama stays the photo reader.
func TestPhotosMigrationKeepsEveryMeter(t *testing.T) {
	ctx, pool := newTestPool(t)
	provider, err := goose.NewProvider(goose.DialectPostgres, stdlib.OpenDBFromPool(pool), migrations.FS)
	mustNoErr(t, "provider", err)
	t.Cleanup(func() { _ = provider.Close() })
	_, err = provider.UpTo(ctx, 3)
	mustNoErr(t, "migrate to 3", err)

	var userID int64
	mustNoErr(t, "user", pool.QueryRow(ctx, `INSERT INTO users (telegram_id, chat_id) VALUES (7, 7) RETURNING id`).Scan(&userID))
	_, err = pool.Exec(ctx, `INSERT INTO home_settings (user_id, rent_amount, meter_day) VALUES ($1, 100, 25)`, userID)
	mustNoErr(t, "settings before the migration", err)

	_, err = provider.Up(ctx)
	mustNoErr(t, "migrate up", err)
	s, err := NewRepositories(pool).HomeSettings.Get(context.Background(), userID)
	mustNoErr(t, "get", err)
	if !reflect.DeepEqual(s.Meters, domain.MeterTypes) || !s.OCR.OllamaEnabled || s.OCR.GeminiEnabled || s.MeterDay != 25 {
		t.Errorf("migrated settings = %+v", s)
	}
}

// TestRentOptionalMigration: a home whose rent was 0 had no rent; every
// home keeps the utilities line.
func TestRentOptionalMigration(t *testing.T) {
	ctx, pool := newTestPool(t)
	provider, err := goose.NewProvider(goose.DialectPostgres, stdlib.OpenDBFromPool(pool), migrations.FS)
	mustNoErr(t, "provider", err)
	t.Cleanup(func() { _ = provider.Close() })
	_, err = provider.UpTo(ctx, 4)
	mustNoErr(t, "migrate to 4", err)

	var rented, owned int64
	mustNoErr(t, "user 1", pool.QueryRow(ctx, `INSERT INTO users (telegram_id, chat_id) VALUES (8, 8) RETURNING id`).Scan(&rented))
	mustNoErr(t, "user 2", pool.QueryRow(ctx, `INSERT INTO users (telegram_id, chat_id) VALUES (9, 9) RETURNING id`).Scan(&owned))
	_, err = pool.Exec(ctx, `INSERT INTO home_settings (user_id, rent_amount) VALUES ($1, 5000000), ($2, 0)`, rented, owned)
	mustNoErr(t, "settings before the migration", err)

	_, err = provider.Up(ctx)
	mustNoErr(t, "migrate up", err)
	repo := NewRepositories(pool).HomeSettings
	for id, want := range map[int64]bool{rented: true, owned: false} {
		s, err := repo.Get(context.Background(), id)
		mustNoErr(t, "get", err)
		if s.RentEnabled != want || !s.UtilitiesEnabled {
			t.Errorf("user %d: rent %v utilities %v, want rent %v", id, s.RentEnabled, s.UtilitiesEnabled, want)
		}
	}

	// Both switches round-trip.
	s, err := repo.Get(context.Background(), rented)
	mustNoErr(t, "get rented", err)
	s.RentEnabled, s.UtilitiesEnabled = false, false
	mustNoErr(t, "upsert", repo.Upsert(context.Background(), s))
	s, err = repo.Get(context.Background(), rented)
	mustNoErr(t, "get again", err)
	if s.RentEnabled || s.UtilitiesEnabled || s.RentAmount != 5000000 {
		t.Errorf("switches = %+v", s)
	}
}
