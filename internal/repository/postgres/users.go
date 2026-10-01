package postgres

import (
	"context"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Octanium91/home-bot-go/internal/domain"
)

// Users implements domain.UserRepository on the users table.
type Users struct {
	pool *pgxpool.Pool
}

// defaultTimezone mirrors the users.timezone column default. It is applied
// when a brand-new user is upserted without a time zone so the row never
// carries an empty zone name.
const defaultTimezone = "Europe/Kyiv"

// userColumns is the column list every user query selects, in scanUser order.
const userColumns = `id, telegram_id, chat_id, language, timezone, onboarded, created_at, updated_at`

const (
	sqlUserByTelegramID = `SELECT ` + userColumns + ` FROM users WHERE telegram_id = $1`

	sqlUserByID = `SELECT ` + userColumns + ` FROM users WHERE id = $1`

	// On conflict only the chat id is refreshed: language, timezone and the
	// onboarded flag are owned by Update and the field-specific setters so a
	// repeated /start cannot undo the settings of an existing user.
	sqlUserUpsert = `
INSERT INTO users (telegram_id, chat_id, language, timezone, onboarded)
VALUES ($1, $2, $3, $4, $5)
ON CONFLICT (telegram_id) DO UPDATE
   SET chat_id = EXCLUDED.chat_id, updated_at = now()
RETURNING ` + userColumns

	// onboarded is monotonic: "users.onboarded OR $4" means that a stale
	// snapshot written back by a concurrent handler (every Telegram update
	// loads its own *domain.User and the handlers run in parallel) can never
	// revert a completed wizard. The only way back to onboarded = false is
	// the factory reset, which deletes the row.
	sqlUserUpdate = `
UPDATE users
   SET language = $2, timezone = $3, onboarded = users.onboarded OR $4, chat_id = $5, updated_at = now()
 WHERE id = $1
RETURNING onboarded, updated_at`

	// Field-specific updates for the settings that are changed one at a time
	// (/language, time zone, wizard completion). Unlike sqlUserUpdate they do
	// not write the caller's snapshot of the other columns, so two concurrent
	// updates of the same user cannot overwrite each other's change.
	sqlUserSetLanguage   = `UPDATE users SET language = $2, updated_at = now() WHERE id = $1`
	sqlUserSetTimezone   = `UPDATE users SET timezone = $2, updated_at = now() WHERE id = $1`
	sqlUserMarkOnboarded = `UPDATE users SET onboarded = TRUE, updated_at = now() WHERE id = $1`

	sqlUsersOnboarded = `SELECT ` + userColumns + ` FROM users WHERE onboarded ORDER BY id`

	// Every dependent table references users(id) ON DELETE CASCADE, so this
	// single statement is the whole factory reset.
	sqlUserDelete = `DELETE FROM users WHERE id = $1`
)

// scanUser reads one users row in userColumns order.
func scanUser(r rowScanner) (*domain.User, error) {
	var u domain.User
	if err := r.Scan(&u.ID, &u.TelegramID, &u.ChatID, &u.Language, &u.Timezone, &u.Onboarded, &u.CreatedAt, &u.UpdatedAt); err != nil {
		return nil, err
	}
	return &u, nil
}

// GetByTelegramID implements domain.UserRepository.
func (r *Users) GetByTelegramID(ctx context.Context, telegramID int64) (*domain.User, error) {
	u, err := scanUser(r.pool.QueryRow(ctx, sqlUserByTelegramID, telegramID))
	if err != nil {
		return nil, wrapErr("get user by telegram id", err)
	}
	return u, nil
}

// GetByID implements domain.UserRepository.
func (r *Users) GetByID(ctx context.Context, id int64) (*domain.User, error) {
	u, err := scanUser(r.pool.QueryRow(ctx, sqlUserByID, id))
	if err != nil {
		return nil, wrapErr("get user by id", err)
	}
	return u, nil
}

// Upsert implements domain.UserRepository. After the call u mirrors the
// stored row: for a new user that is the inserted values (with the language
// and time zone defaulted when empty), for an existing user the stored
// language / timezone / onboarded flag with the refreshed chat id.
func (r *Users) Upsert(ctx context.Context, u *domain.User) error {
	tz := u.Timezone
	if tz == "" {
		tz = defaultTimezone
	}
	stored, err := scanUser(r.pool.QueryRow(ctx, sqlUserUpsert, u.TelegramID, u.ChatID, u.Lang(), tz, u.Onboarded))
	if err != nil {
		return wrapErr("upsert user", err)
	}
	*u = *stored
	return nil
}

// Update implements domain.UserRepository. It returns domain.ErrNotFound when
// u.ID does not exist and refreshes u.UpdatedAt on success. The onboarded
// flag only ever moves to true: u.Onboarded == false does not clear a flag
// that is already stored (see sqlUserUpdate), and u.Onboarded is refreshed
// from the row so the caller sees the stored value. Callers that change a
// single field should prefer SetLanguage / SetTimezone / MarkOnboarded, which
// do not write the other columns from a possibly stale snapshot.
func (r *Users) Update(ctx context.Context, u *domain.User) error {
	err := r.pool.QueryRow(ctx, sqlUserUpdate, u.ID, u.Lang(), u.Timezone, u.Onboarded, u.ChatID).Scan(&u.Onboarded, &u.UpdatedAt)
	if err != nil {
		return wrapErr("update user", err)
	}
	return nil
}

// SetLanguage stores only the UI language of the user with the given id and
// leaves every other column untouched. It is the race-free alternative to
// Update for the /language command. An unknown id yields domain.ErrNotFound,
// a language outside the column's CHECK constraint domain.ErrValidation.
func (r *Users) SetLanguage(ctx context.Context, id int64, lang domain.Language) error {
	return execAffecting(ctx, r.pool, "set user language", sqlUserSetLanguage, id, lang)
}

// SetTimezone stores only the IANA time zone of the user with the given id
// and leaves every other column untouched. An unknown id yields
// domain.ErrNotFound.
func (r *Users) SetTimezone(ctx context.Context, id int64, tz string) error {
	return execAffecting(ctx, r.pool, "set user timezone", sqlUserSetTimezone, id, tz)
}

// MarkOnboarded sets the onboarded flag of the user with the given id without
// touching language, time zone or chat id, so finishing the wizard cannot be
// interleaved with (or undone by) another handler's full-row Update. An
// unknown id yields domain.ErrNotFound.
func (r *Users) MarkOnboarded(ctx context.Context, id int64) error {
	return execAffecting(ctx, r.pool, "mark user onboarded", sqlUserMarkOnboarded, id)
}

// ListOnboarded implements domain.UserRepository.
func (r *Users) ListOnboarded(ctx context.Context) ([]*domain.User, error) {
	return queryAll(ctx, r.pool, "list onboarded users", scanUser, sqlUsersOnboarded)
}

// DeleteAllData implements domain.UserRepository. Deleting the user row
// cascades to every dependent table; it returns domain.ErrNotFound when the
// user does not exist.
func (r *Users) DeleteAllData(ctx context.Context, userID int64) error {
	return execAffecting(ctx, r.pool, "delete user data", sqlUserDelete, userID)
}
