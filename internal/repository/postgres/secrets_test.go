package postgres

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/Octanium91/home-bot-go/internal/domain"
	"github.com/Octanium91/home-bot-go/internal/secret"
)

// TestSecrets: the secrets of the bot are kept as they come; the Gemini key
// of a home is sealed in the table and opened on the way out, and one an
// earlier version kept as it is gets sealed.
func TestSecrets(t *testing.T) {
	db := newTestDB(t)
	ctx := db.ctx
	secrets := NewSecrets(db.pool)

	_, err := secrets.Get(ctx, "telegram_token")
	mustErrIs(t, "no token yet", err, domain.ErrNotFound)
	mustNoErr(t, "set", secrets.Set(ctx, "telegram_token", "enc1:first"))
	mustNoErr(t, "replace", secrets.Set(ctx, "telegram_token", "enc1:second"))
	if v, err := secrets.Get(ctx, "telegram_token"); err != nil || v != "enc1:second" {
		t.Errorf("token = %q, %v", v, err)
	}

	box, err := secret.Open(filepath.Join(t.TempDir(), secret.KeyFile))
	if err != nil {
		t.Fatal(err)
	}
	const key = "AIzaSyTest0123456789abcdefghijklmnopq"
	sealed := NewRepositories(db.pool, WithSecrets(box)).HomeSettings
	u := db.newUser(t, 1)
	s := domain.DefaultHomeSettings(u.ID)
	s.OCR.GeminiEnabled, s.OCR.GeminiKey = true, key
	mustNoErr(t, "upsert", sealed.Upsert(ctx, s))
	var stored string
	mustNoErr(t, "read the column", db.pool.QueryRow(ctx, `SELECT ocr_gemini_key FROM home_settings WHERE user_id = $1`, u.ID).Scan(&stored))
	if !secret.Sealed(stored) || strings.Contains(stored, "AIza") {
		t.Fatalf("the column holds %q", stored)
	}
	if got, err := sealed.Get(ctx, u.ID); err != nil || got.OCR.GeminiKey != key {
		t.Errorf("opened key = %q, %v", got.OCR.GeminiKey, err)
	}
	// Another key (the key file replaced) opens nothing: no key.
	other, _ := secret.Open(filepath.Join(t.TempDir(), secret.KeyFile))
	if got, err := NewRepositories(db.pool, WithSecrets(other)).HomeSettings.Get(ctx, u.ID); err != nil || got.OCR.GeminiKey != "" {
		t.Errorf("with another key = %q, %v", got.OCR.GeminiKey, err)
	}

	// A key kept as it is by an earlier version is sealed once.
	plain := db.newUser(t, 2)
	p := domain.DefaultHomeSettings(plain.ID)
	p.OCR.GeminiKey = "AIzaPlainKey"
	mustNoErr(t, "plain upsert", db.repos.HomeSettings.Upsert(ctx, p))
	n, err := SealSecrets(ctx, db.pool, box)
	mustNoErr(t, "seal", err)
	if n != 1 {
		t.Errorf("sealed %d keys", n)
	}
	if n, _ := SealSecrets(ctx, db.pool, box); n != 0 {
		t.Errorf("sealed %d keys again", n)
	}
	if got, err := sealed.Get(ctx, plain.ID); err != nil || got.OCR.GeminiKey != "AIzaPlainKey" {
		t.Errorf("sealed plain key = %q, %v", got.OCR.GeminiKey, err)
	}
}
