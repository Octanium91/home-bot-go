package postgres

import (
	"context"
	"fmt"
	"log/slog"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Octanium91/home-bot-go/internal/secret"
)

// Secrets keeps the secrets of the bot itself (the Telegram token) in the
// bot_secrets table; the values come sealed (internal/secret) and are
// stored as they come.
type Secrets struct {
	pool *pgxpool.Pool
}

// NewSecrets returns the secrets of the bot in pool.
func NewSecrets(pool *pgxpool.Pool) *Secrets { return &Secrets{pool: pool} }

const (
	sqlSecretGet = `SELECT value FROM bot_secrets WHERE name = $1`
	sqlSecretSet = `
INSERT INTO bot_secrets (name, value) VALUES ($1, $2)
ON CONFLICT (name) DO UPDATE SET value = EXCLUDED.value, updated_at = now()`

	// The Gemini keys an earlier version kept as they are.
	sqlPlainGeminiKeys = `
SELECT user_id, ocr_gemini_key FROM home_settings
 WHERE ocr_gemini_key <> '' AND ocr_gemini_key NOT LIKE '` + secret.Prefix + `%'`
	sqlSealGeminiKey = `
UPDATE home_settings SET ocr_gemini_key = $3 WHERE user_id = $1 AND ocr_gemini_key = $2`
)

// Get returns the secret name (domain.ErrNotFound when there is none).
func (r *Secrets) Get(ctx context.Context, name string) (string, error) {
	var v string
	if err := r.pool.QueryRow(ctx, sqlSecretGet, name).Scan(&v); err != nil {
		return "", wrapErr("get secret", err)
	}
	return v, nil
}

// Set stores the secret name.
func (r *Secrets) Set(ctx context.Context, name, value string) error {
	if _, err := r.pool.Exec(ctx, sqlSecretSet, name, value); err != nil {
		return wrapErr("store secret", err)
	}
	return nil
}

// SealSecrets seals the secrets an earlier version kept in the tables as
// they are (the Gemini keys of home_settings) and returns how many it
// sealed.
func SealSecrets(ctx context.Context, pool *pgxpool.Pool, box *secret.Box) (int, error) {
	type plain struct {
		user int64
		key  string
	}
	rows, err := pool.Query(ctx, sqlPlainGeminiKeys)
	if err != nil {
		return 0, wrapErr("find plain secrets", err)
	}
	var keys []plain
	for rows.Next() {
		var p plain
		if err := rows.Scan(&p.user, &p.key); err != nil {
			rows.Close()
			return 0, wrapErr("read plain secrets", err)
		}
		keys = append(keys, p)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, wrapErr("read plain secrets", err)
	}
	n := 0
	for _, p := range keys {
		sealed, err := box.Seal(geminiKeyName, p.key)
		if err != nil {
			return n, fmt.Errorf("seal a Gemini key: %w", err)
		}
		tag, err := pool.Exec(ctx, sqlSealGeminiKey, p.user, p.key, sealed)
		if err != nil {
			return n, wrapErr("seal a Gemini key", err)
		}
		n += int(tag.RowsAffected())
	}
	return n, nil
}

// geminiKeyName is the use the Gemini keys are sealed for.
const geminiKeyName = "gemini_key"

// sealKey seals a Gemini key for storing (as it is without a box).
func sealKey(box *secret.Box, key string) (string, error) {
	if box == nil {
		return key, nil
	}
	return box.Seal(geminiKeyName, key)
}

// openKey opens a stored Gemini key: one this key does not open (the key
// file was replaced) is as good as none, the owner enters it again.
func openKey(box *secret.Box, userID int64, stored string) string {
	if box == nil {
		return stored
	}
	key, err := box.Unseal(geminiKeyName, stored)
	if err != nil {
		slog.Warn("postgres: the Gemini key of a home cannot be decrypted (the key file of the bot changed?): it has to be entered again",
			"user", userID)
		return ""
	}
	return key
}
