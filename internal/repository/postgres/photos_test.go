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
		Caption: "kitchen", Period: p, Image: []byte{0xff, 0xd8, 0}}
	mustNoErr(t, "create", photos.Create(ctx, first))
	if first.ID == 0 || first.Status != domain.PhotoQueued || first.Purpose != domain.PhotoAuto || first.CreatedAt.IsZero() {
		t.Fatalf("created = %+v", first)
	}
	second := &domain.Photo{UserID: u.ID, ChatID: 1, FileID: "f2", Period: p, Purpose: domain.PhotoMeter,
		Meter: domain.MeterGas, MeterChosen: true}
	mustNoErr(t, "create second", photos.Create(ctx, second))
	// A photo sent as the receipt of a utilities payment keeps that, and
	// the month chosen for the bill.
	sent := &domain.Photo{UserID: other.ID, ChatID: 2, FileID: "f3", Period: p, AsReceipt: true, BillPeriod: p.Prev()}
	mustNoErr(t, "create other", photos.Create(ctx, sent))
	if asSent, err := photos.Get(ctx, other.ID, sent.ID); err != nil || !asSent.AsReceipt || asSent.BillPeriod != p.Prev() {
		t.Errorf("a photo sent as a receipt = %+v, %v", asSent, err)
	}

	_, err := photos.Get(ctx, other.ID, first.ID)
	mustErrIs(t, "someone else's photo", err, domain.ErrNotFound)
	got, err := photos.Get(ctx, u.ID, first.ID)
	mustNoErr(t, "get", err)
	if got.FileUniqueID != "u1" || got.Caption != "kitchen" || got.Period != p || got.Image != nil || got.Value != nil ||
		len(got.Readers) != 0 || got.ReadingID != 0 || got.Receipt != nil || got.GroupID != "" || got.LeadID != 0 || !got.RetryAt.IsZero() ||
		got.AsReceipt || !got.BillPeriod.IsZero() {
		t.Errorf("get (the image is loaded on its own) = %+v", got)
	}
	img, err := photos.Image(ctx, first.ID)
	mustNoErr(t, "image", err)
	if string(img) != "\xff\xd8\x00" {
		t.Errorf("image = %v", img)
	}

	// The queue serves the oldest photo first; a restart puts the photo
	// being read back (only those last touched before the given time).
	claimed, err := photos.Claim(ctx)
	mustNoErr(t, "claim", err)
	if claimed.ID != first.ID || claimed.Status != domain.PhotoReading || claimed.Image != nil {
		t.Fatalf("claimed = %+v", claimed)
	}
	n, err := photos.Requeue(ctx, claimed.UpdatedAt.Add(-time.Minute))
	mustNoErr(t, "requeue nothing stale", err)
	if n != 0 {
		t.Errorf("requeued %d photos read a minute after the cut-off", n)
	}
	n, err = photos.Requeue(ctx, time.Now().Add(time.Hour))
	mustNoErr(t, "requeue", err)
	if n != 1 {
		t.Errorf("requeued %d", n)
	}
	claimed, err = photos.Claim(ctx)
	mustNoErr(t, "claim again", err)
	if claimed.ID != first.ID {
		t.Fatalf("claimed after requeue = %d", claimed.ID)
	}

	// Every mutable field but the image survives an update.
	reading := &domain.MeterReading{UserID: u.ID, Meter: domain.MeterElectricity, Value: 12345.6, Period: p, PhotoFileID: "f1"}
	mustNoErr(t, "reading", db.repos.MeterReadings.Create(ctx, reading))
	v := 12345.6
	claimed.ReplyID, claimed.Image, claimed.Period = 99, []byte{1, 2}, period(2026, time.September)
	claimed.Status, claimed.Meter, claimed.MeterChosen, claimed.Value = domain.PhotoDone, domain.MeterElectricity, true, &v
	claimed.Kind, claimed.ReadBy, claimed.Model, claimed.Confidence = "meter", "gemini", "gemini-3.5-flash", 0.75
	claimed.Readers, claimed.Tried, claimed.Failures = []string{"gemini"}, []string{"ollama", "gemini"}, []string{"ollama:unavailable"}
	claimed.ReadingID, claimed.Attempts, claimed.CardPending = reading.ID, 2, true
	claimed.RetryAt = time.Date(2026, 10, 2, 12, 0, 0, 0, time.UTC)
	claimed.Receipt = &domain.Receipt{Amount: 104250, Currency: domain.CurrencyUAH, Category: domain.CategoryUtilities,
		Date: "2026-10-02", Period: "2026-09", Photos: 2, Items: []domain.ReceiptItem{
			{Name: "Газ", Category: domain.CategoryGas, Amount: 18000}, {Name: "Вода", Category: domain.CategoryWater, Amount: 86250},
		}}
	before := claimed.UpdatedAt
	mustNoErr(t, "update", photos.Update(ctx, claimed))
	if claimed.UpdatedAt.Before(before) {
		t.Errorf("UpdatedAt went back: %v -> %v", before, claimed.UpdatedAt)
	}
	got, err = photos.Get(ctx, u.ID, first.ID)
	mustNoErr(t, "get updated", err)
	got.UpdatedAt, got.CreatedAt, got.RetryAt = claimed.UpdatedAt, claimed.CreatedAt, got.RetryAt.UTC()
	want := *claimed
	want.Image = nil
	if !reflect.DeepEqual(got, &want) {
		t.Errorf("updated =\n%+v\nwant\n%+v", got, &want)
	}
	if img, _ := photos.Image(ctx, first.ID); string(img) != "\xff\xd8\x00" {
		t.Errorf("Update must leave the image alone: %v", img)
	}
	mustNoErr(t, "drop image", photos.SetImage(ctx, first.ID, nil))
	if img, _ := photos.Image(ctx, first.ID); img != nil {
		t.Errorf("image after SetImage(nil) = %v", img)
	}

	// The card: where it is and whether it still has to go out.
	pending, err := photos.PendingCards(ctx, 10)
	mustNoErr(t, "pending cards", err)
	if len(pending) != 1 || pending[0].ID != first.ID {
		t.Fatalf("pending = %+v", pending)
	}
	mustNoErr(t, "set card", photos.SetCard(ctx, first.ID, 123, false))
	if pending, _ := photos.PendingCards(ctx, 10); len(pending) != 0 {
		t.Errorf("pending after delivery = %+v", pending)
	}
	if got, _ := photos.Get(ctx, u.ID, first.ID); got.ReplyID != 123 || got.CardPending {
		t.Errorf("card = %d pending %v", got.ReplyID, got.CardPending)
	}
	mustErrIs(t, "card of a missing photo", photos.SetCard(ctx, 999999, 1, false), domain.ErrNotFound)

	// A status moves only from the expected ones.
	moved, err := photos.Transition(ctx, first.ID, domain.PhotoReview, domain.PhotoQueued, domain.PhotoManual)
	mustNoErr(t, "transition refused", err)
	if moved {
		t.Error("a done photo is neither queued nor manual")
	}
	moved, err = photos.Transition(ctx, first.ID, domain.PhotoReview, domain.PhotoDone)
	mustNoErr(t, "transition", err)
	if got, _ := photos.Get(ctx, u.ID, first.ID); !moved || got.Status != domain.PhotoReview {
		t.Errorf("transition = %v, status %q", moved, got.Status)
	}

	// The queue ahead of a photo: the photos queued or being read before it.
	ahead, err := photos.Ahead(ctx, u.ID, "", 0)
	mustNoErr(t, "ahead of a new photo", err)
	if ahead != 2 { // the second and the other home's photo
		t.Errorf("ahead of a new photo = %d", ahead)
	}
	if ahead, _ := photos.Ahead(ctx, u.ID, "", second.ID); ahead != 0 {
		t.Errorf("ahead of the second = %d", ahead)
	}

	// A card waiting for its check, untouched for a while, is brought back
	// a few times; bringing it back touches nothing else.
	now := time.Now()
	waiting, err := photos.Waiting(ctx, now.Add(-time.Hour), now.Add(time.Minute), 1, 10)
	mustNoErr(t, "waiting", err)
	if len(waiting) != 1 || waiting[0].ID != first.ID || waiting[0].Nudges != 0 || !waiting[0].NudgedAt.IsZero() {
		t.Fatalf("waiting = %+v", waiting)
	}
	if w, _ := photos.Waiting(ctx, now.Add(-time.Hour), now.Add(-time.Hour/2), 1, 10); len(w) != 0 {
		t.Errorf("a card touched just now waits = %+v", w)
	}
	mustNoErr(t, "nudged", photos.Nudged(ctx, first.ID, now))
	got, err = photos.Get(ctx, u.ID, first.ID)
	mustNoErr(t, "get nudged", err)
	if got.Nudges != 1 || got.NudgedAt.IsZero() || !got.UpdatedAt.Equal(waiting[0].UpdatedAt) {
		t.Errorf("nudged = %d at %v, updated %v (was %v)", got.Nudges, got.NudgedAt, got.UpdatedAt, waiting[0].UpdatedAt)
	}
	if w, _ := photos.Waiting(ctx, now.Add(-time.Hour), now.Add(time.Minute), 1, 10); len(w) != 0 {
		t.Errorf("waiting after its last nudge = %+v", w)
	}
	mustErrIs(t, "nudge a missing photo", photos.Nudged(ctx, 999999, now), domain.ErrNotFound)

	// Only queued photos that are due are served: the second one, then the
	// other user's.
	claimed, err = photos.Claim(ctx)
	mustNoErr(t, "claim second", err)
	if claimed.ID != second.ID || claimed.Meter != domain.MeterGas || !claimed.MeterChosen || claimed.Purpose != domain.PhotoMeter {
		t.Fatalf("second claim = %+v", claimed)
	}
	_, err = photos.Claim(ctx)
	mustNoErr(t, "claim other", err)
	later := &domain.Photo{UserID: u.ID, ChatID: 1, FileID: "f-later", Period: p, RetryAt: time.Now().Add(time.Hour)}
	mustNoErr(t, "create later", photos.Create(ctx, later))
	_, err = photos.Claim(ctx)
	mustErrIs(t, "nothing due", err, domain.ErrNotFound)
	mustNoErr(t, "delete later", photos.Delete(ctx, u.ID, later.ID))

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

// TestPhotoAlbums: the photos of an album are held while it arrives, listed
// together, and the ones that follow the photo carrying the album's receipt
// go when it is deleted.
func TestPhotoAlbums(t *testing.T) {
	db := newTestDB(t)
	ctx, photos := db.ctx, db.repos.Photos
	u := db.newUser(t, 1)
	other := db.newUser(t, 2)
	p := period(2026, time.October)

	var album []*domain.Photo
	for i, file := range []string{"a1", "a2", "a3"} {
		ph := &domain.Photo{UserID: u.ID, ChatID: 1, MessageID: 20 + i, FileID: file, GroupID: "g1", Period: p}
		mustNoErr(t, "create "+file, photos.Create(ctx, ph))
		album = append(album, ph)
	}
	mustNoErr(t, "create elsewhere", photos.Create(ctx, &domain.Photo{UserID: other.ID, ChatID: 2, FileID: "b1", GroupID: "g1", Period: p}))
	mustNoErr(t, "hold", photos.Hold(ctx, u.ID, "g1", time.Now().Add(time.Hour)))
	claimed, err := photos.Claim(ctx)
	mustNoErr(t, "claim", err)
	if claimed.UserID != other.ID {
		t.Fatalf("a held album was claimed: %+v", claimed)
	}
	mustNoErr(t, "release", photos.Hold(ctx, u.ID, "g1", time.Now().Add(-time.Hour)))
	claimed, err = photos.Claim(ctx)
	mustNoErr(t, "claim released", err)
	if claimed.ID != album[0].ID || claimed.GroupID != "g1" {
		t.Fatalf("claimed = %+v", claimed)
	}

	got, err := photos.Album(ctx, u.ID, "g1")
	mustNoErr(t, "album", err)
	if len(got) != 3 || got[0].ID != album[0].ID || got[2].ID != album[2].ID {
		t.Fatalf("album = %+v", got)
	}
	if none, err := photos.Album(ctx, u.ID, ""); err != nil || len(none) != 0 {
		t.Errorf("photos without an album = %+v, %v", none, err)
	}

	for _, ph := range album[1:] {
		ph.Status, ph.LeadID = domain.PhotoDone, album[0].ID
		mustNoErr(t, "follow", photos.Update(ctx, ph))
	}
	if got, _ := photos.Get(ctx, u.ID, album[1].ID); got.LeadID != album[0].ID {
		t.Errorf("lead = %d", got.LeadID)
	}
	mustNoErr(t, "delete the lead", photos.Delete(ctx, u.ID, album[0].ID))
	if n := db.count(t, "photos", "user_id = $1", u.ID); n != 0 {
		t.Errorf("%d album photos left after the lead was deleted", n)
	}
}

// TestReviewFixesMigration: the photos and settings kept before migration 6
// read as they were, with nothing pending, held or grouped.
func TestReviewFixesMigration(t *testing.T) {
	ctx, pool := newTestPool(t)
	provider, err := goose.NewProvider(goose.DialectPostgres, stdlib.OpenDBFromPool(pool), migrations.FS)
	mustNoErr(t, "provider", err)
	t.Cleanup(func() { _ = provider.Close() })
	_, err = provider.UpTo(ctx, 5)
	mustNoErr(t, "migrate to 5", err)

	var userID, photoID int64
	mustNoErr(t, "user", pool.QueryRow(ctx, `INSERT INTO users (telegram_id, chat_id) VALUES (7, 7) RETURNING id`).Scan(&userID))
	_, err = pool.Exec(ctx, `INSERT INTO home_settings (user_id, rent_amount) VALUES ($1, 100)`, userID)
	mustNoErr(t, "settings before the migration", err)
	mustNoErr(t, "photo before the migration", pool.QueryRow(ctx, `
INSERT INTO photos (user_id, chat_id, file_id, period, status, kind)
VALUES ($1, 7, 'f', DATE '2026-09-01', 'review', 'meter') RETURNING id`, userID).Scan(&photoID))

	_, err = provider.Up(ctx)
	mustNoErr(t, "migrate up", err)
	repos := NewRepositories(pool)
	ph, err := repos.Photos.Get(context.Background(), userID, photoID)
	mustNoErr(t, "get photo", err)
	if ph.Status != domain.PhotoReview || ph.Attempts != 0 || !ph.RetryAt.IsZero() || ph.CardPending || ph.Receipt != nil ||
		ph.GroupID != "" || ph.LeadID != 0 {
		t.Errorf("migrated photo = %+v", ph)
	}
	s, err := repos.HomeSettings.Get(context.Background(), userID)
	mustNoErr(t, "get settings", err)
	if !s.RentSince.IsZero() || !s.MetersSince.IsZero() {
		t.Errorf("migrated settings = %+v", s)
	}
	_, err = provider.DownTo(ctx, 5)
	mustNoErr(t, "migrate down to 5", err)
}

// TestVoiceSettingsMigration: migration 31 keeps the voice of the homes
// that had it (the assistant on with a Google key: Google's model heard
// their voice messages) and leaves speech recognition off for the others.
func TestVoiceSettingsMigration(t *testing.T) {
	ctx, pool := newTestPool(t)
	provider, err := goose.NewProvider(goose.DialectPostgres, stdlib.OpenDBFromPool(pool), migrations.FS)
	mustNoErr(t, "provider", err)
	t.Cleanup(func() { _ = provider.Close() })
	_, err = provider.UpTo(ctx, 30)
	mustNoErr(t, "migrate to 30", err)

	homes := map[string]struct {
		assistant bool
		provider  string
		key       string
		want      string
	}{
		"heard by Google":              {true, "gemini", "sealed-key", domain.VoiceGemini},
		"assistant on the home server": {true, "ollama", "sealed-key", domain.VoiceGemini},
		"assistant off":                {false, "gemini", "sealed-key", domain.VoiceOff},
		"no key":                       {true, "gemini", "", domain.VoiceOff},
		"nothing":                      {false, "gemini", "", domain.VoiceOff},
	}
	ids := map[string]int64{}
	var n int64 = 100
	for name, h := range homes {
		n++
		var id int64
		mustNoErr(t, "user", pool.QueryRow(ctx, `INSERT INTO users (telegram_id, chat_id, role) VALUES ($1, $1, 'superuser') RETURNING id`, n).Scan(&id))
		_, err = pool.Exec(ctx, `INSERT INTO home_settings (user_id, assistant_enabled, assistant_provider, ocr_gemini_key) VALUES ($1, $2, $3, $4)`,
			id, h.assistant, h.provider, h.key)
		mustNoErr(t, "settings before the migration: "+name, err)
		ids[name] = id
	}

	_, err = provider.Up(ctx)
	mustNoErr(t, "migrate up", err)
	for name, h := range homes {
		var v domain.VoiceSettings
		mustNoErr(t, "voice of "+name, pool.QueryRow(ctx, `
SELECT voice_provider, voice_local_url, voice_local_model, voice_ollama_model, voice_language, voice_fallback
  FROM home_settings WHERE user_id = $1`, ids[name]).Scan(&v.Provider, &v.LocalURL, &v.LocalModel, &v.OllamaModel, &v.Language, &v.Fallback))
		if v != (domain.VoiceSettings{Provider: h.want}) {
			t.Errorf("%s: voice = %+v, want only the provider %q", name, v, h.want)
		}
	}
	// A home that registers after the migration has it off.
	var fresh string
	mustNoErr(t, "user", pool.QueryRow(ctx, `INSERT INTO users (telegram_id, chat_id, role) VALUES (999, 999, 'superuser') RETURNING id`).Scan(&n))
	mustNoErr(t, "new settings", pool.QueryRow(ctx, `INSERT INTO home_settings (user_id) VALUES ($1) RETURNING voice_provider`, n).Scan(&fresh))
	if fresh != domain.VoiceOff {
		t.Errorf("a new home listens with %q", fresh)
	}
	_, err = provider.DownTo(ctx, 30)
	mustNoErr(t, "migrate down to 30", err)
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
