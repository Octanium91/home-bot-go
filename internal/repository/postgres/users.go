package postgres

import (
	"context"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Octanium91/home-bot-go/internal/domain"
)

// Users implements domain.UserRepository on the users table.
type Users struct {
	pool *pgxpool.Pool
}

// defaultTimezone mirrors the users.timezone column default. It is applied
// when a brand-new user is created without a time zone so the row never
// carries an empty zone name.
const defaultTimezone = "Europe/Kyiv"

// userColumns is the column list every user query selects, in scanUser order.
const userColumns = `id, telegram_id, chat_id, language, timezone, onboarded, role, home_id, name, username,
       blocked, removed_at, invited_by, alerts, quiet_night, digest_enabled, digest_hour, digest_parts,
       evening_enabled, evening_hour, evening_parts, news_off, digest_style, created_at, updated_at`

const (
	sqlUserByTelegramID = `SELECT ` + userColumns + ` FROM users WHERE telegram_id = $1`

	sqlUserByID = `SELECT ` + userColumns + ` FROM users WHERE id = $1`

	sqlUserCreate = `
INSERT INTO users (telegram_id, chat_id, language, timezone, onboarded, role, home_id, name, username, invited_by)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10)
RETURNING id, digest_hour, digest_parts, evening_hour, evening_parts, digest_style, created_at, updated_at`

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
	sqlUserSetProfile    = `UPDATE users SET chat_id = $2, name = $3, username = $4, updated_at = now() WHERE id = $1`
	sqlUserSetRole       = `UPDATE users SET role = $2, updated_at = now() WHERE id = $1 AND home_id IS NOT NULL`
	sqlUserSetBlocked    = `UPDATE users SET blocked = $2, updated_at = now() WHERE id = $1 AND home_id IS NOT NULL`
	sqlUserSetAlerts     = `UPDATE users SET alerts = $2, quiet_night = $3, updated_at = now() WHERE id = $1`
	sqlUserSetDigest     = `UPDATE users SET digest_enabled = $2, digest_hour = $3, digest_parts = $4, updated_at = now() WHERE id = $1`
	sqlUserSetEvening    = `UPDATE users SET evening_enabled = $2, evening_hour = $3, evening_parts = $4, updated_at = now() WHERE id = $1`
	sqlUserSetNewsOff    = `UPDATE users SET news_off = $2, updated_at = now() WHERE id = $1`
	sqlUserSetStyle      = `UPDATE users SET digest_style = $2, updated_at = now() WHERE id = $1`
	sqlUserRemove        = `
UPDATE users SET removed_at = $2, blocked = FALSE, updated_at = now() WHERE id = $1 AND home_id IS NOT NULL`
	sqlUserRejoin = `
UPDATE users
   SET role = $2, home_id = $3, invited_by = $4, name = $5, username = $6, chat_id = $7, language = $8,
       timezone = $9, onboarded = TRUE, blocked = FALSE, removed_at = NULL, updated_at = now()
 WHERE id = $1`

	sqlUsersOnboarded = `
SELECT ` + userColumns + ` FROM users WHERE onboarded AND removed_at IS NULL AND NOT blocked ORDER BY id`

	sqlUsersHomes = `
SELECT ` + userColumns + ` FROM users WHERE role = 'superuser' AND onboarded ORDER BY id`

	sqlUserHasSuperuser = `SELECT EXISTS (SELECT 1 FROM users WHERE role = 'superuser')`

	sqlUserMembers = `
SELECT ` + userColumns + `
  FROM users
 WHERE (id = $1 OR home_id = $1) AND ($2 OR removed_at IS NULL)
 ORDER BY home_id NULLS FIRST, created_at, id`

	// Every dependent table references users(id) ON DELETE CASCADE (the
	// members of a home included), so this single statement is the whole
	// factory reset.
	sqlUserDelete = `DELETE FROM users WHERE id = $1`
)

// scanUser reads one users row in userColumns order.
func scanUser(r rowScanner) (*domain.User, error) {
	var (
		u                 domain.User
		homeID, invitedBy *int64
		removedAt         *time.Time
		parts, evening    []string
	)
	if err := r.Scan(&u.ID, &u.TelegramID, &u.ChatID, &u.Language, &u.Timezone, &u.Onboarded, &u.Role, &homeID,
		&u.Name, &u.Username, &u.Blocked, &removedAt, &invitedBy, &u.Alerts, &u.QuietNight, &u.DigestEnabled, &u.DigestHour, &parts,
		&u.EveningEnabled, &u.EveningHour, &evening, &u.NewsOff, &u.DigestStyle, &u.CreatedAt, &u.UpdatedAt); err != nil {
		return nil, err
	}
	u.DigestParts, u.EveningParts = digestParts(parts), digestParts(evening)
	if homeID != nil {
		u.HomeID = *homeID
	}
	if invitedBy != nil {
		u.InvitedBy = *invitedBy
	}
	if removedAt != nil {
		u.RemovedAt = *removedAt
	}
	return &u, nil
}

// SetDigest implements domain.UserRepository.
func (r *Users) SetDigest(ctx context.Context, id int64, enabled bool, hour int, parts []domain.DigestPart) error {
	names := make([]string, 0, len(parts))
	for _, p := range parts {
		names = append(names, string(p))
	}
	return execAffecting(ctx, r.pool, "set user digest", sqlUserSetDigest, id, enabled, hour, names)
}

// SetEvening implements domain.UserRepository.
func (r *Users) SetEvening(ctx context.Context, id int64, enabled bool, hour int, parts []domain.DigestPart) error {
	names := make([]string, 0, len(parts))
	for _, p := range parts {
		names = append(names, string(p))
	}
	return execAffecting(ctx, r.pool, "set user evening digest", sqlUserSetEvening, id, enabled, hour, names)
}

// SetDigestStyle implements domain.UserRepository.
func (r *Users) SetDigestStyle(ctx context.Context, id int64, style domain.DigestStyle) error {
	return execAffecting(ctx, r.pool, "set user digest style", sqlUserSetStyle, id, string(style))
}

// SetNewsOff implements domain.UserRepository.
func (r *Users) SetNewsOff(ctx context.Context, id int64, off bool) error {
	return execAffecting(ctx, r.pool, "set user news", sqlUserSetNewsOff, id, off)
}

// digestParts converts the stored part names.
func digestParts(names []string) []domain.DigestPart {
	out := make([]domain.DigestPart, 0, len(names))
	for _, n := range names {
		out = append(out, domain.DigestPart(n))
	}
	return out
}

// SetAlerts implements domain.UserRepository.
func (r *Users) SetAlerts(ctx context.Context, id int64, level domain.AlertLevel, quietNight bool) error {
	return execAffecting(ctx, r.pool, "set user alerts", sqlUserSetAlerts, id, level.OrAll(), quietNight)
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

// Create implements domain.UserRepository. A Telegram id that is known
// already violates a unique constraint and yields domain.ErrValidation.
func (r *Users) Create(ctx context.Context, u *domain.User) error {
	if u.Timezone == "" {
		u.Timezone = defaultTimezone
	}
	if u.Role == "" {
		u.Role = domain.RoleSuperuser
	}
	u.Language = u.Lang()
	var parts, evening []string
	err := r.pool.QueryRow(ctx, sqlUserCreate, u.TelegramID, u.ChatID, u.Language, u.Timezone, u.Onboarded, u.Role,
		nullableID(u.HomeID), u.Name, u.Username, nullableID(u.InvitedBy)).Scan(&u.ID, &u.DigestHour, &parts, &u.EveningHour, &evening, &u.DigestStyle, &u.CreatedAt, &u.UpdatedAt)
	if err != nil {
		return wrapErr("create user", err)
	}
	u.DigestParts, u.EveningParts = digestParts(parts), digestParts(evening)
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

// SetProfile implements domain.UserRepository.
func (r *Users) SetProfile(ctx context.Context, id, chatID int64, name, username string) error {
	return execAffecting(ctx, r.pool, "set user profile", sqlUserSetProfile, id, chatID, name, username)
}

// SetRole implements domain.UserRepository; the superuser (no home_id) is
// left alone (domain.ErrNotFound).
func (r *Users) SetRole(ctx context.Context, id int64, role domain.Role) error {
	return execAffecting(ctx, r.pool, "set member role", sqlUserSetRole, id, role)
}

// SetBlocked implements domain.UserRepository; the superuser is left alone.
func (r *Users) SetBlocked(ctx context.Context, id int64, blocked bool) error {
	return execAffecting(ctx, r.pool, "block member", sqlUserSetBlocked, id, blocked)
}

// Remove implements domain.UserRepository; the superuser is left alone.
func (r *Users) Remove(ctx context.Context, id int64, at time.Time) error {
	return execAffecting(ctx, r.pool, "remove member", sqlUserRemove, id, at)
}

// Rejoin implements domain.UserRepository.
func (r *Users) Rejoin(ctx context.Context, u *domain.User) error {
	if u.Timezone == "" {
		u.Timezone = defaultTimezone
	}
	return execAffecting(ctx, r.pool, "rejoin user", sqlUserRejoin, u.ID, u.Role, nullableID(u.HomeID),
		nullableID(u.InvitedBy), u.Name, u.Username, u.ChatID, u.Lang(), u.Timezone)
}

// ListOnboarded implements domain.UserRepository.
func (r *Users) ListOnboarded(ctx context.Context) ([]*domain.User, error) {
	return queryAll(ctx, r.pool, "list onboarded users", scanUser, sqlUsersOnboarded)
}

// ListHomes implements domain.UserRepository.
func (r *Users) ListHomes(ctx context.Context) ([]*domain.User, error) {
	return queryAll(ctx, r.pool, "list homes", scanUser, sqlUsersHomes)
}

// HasSuperuser implements domain.UserRepository.
func (r *Users) HasSuperuser(ctx context.Context) (bool, error) {
	var ok bool
	if err := r.pool.QueryRow(ctx, sqlUserHasSuperuser).Scan(&ok); err != nil {
		return false, wrapErr("has superuser", err)
	}
	return ok, nil
}

// Members implements domain.UserRepository.
func (r *Users) Members(ctx context.Context, homeID int64, withRemoved bool) ([]*domain.User, error) {
	return queryAll(ctx, r.pool, "list home members", scanUser, sqlUserMembers, homeID, withRemoved)
}

// DeleteAllData implements domain.UserRepository. Deleting the user row
// cascades to every dependent table (the members of the superuser's home
// with it); it returns domain.ErrNotFound when the user does not exist.
func (r *Users) DeleteAllData(ctx context.Context, userID int64) error {
	return execAffecting(ctx, r.pool, "delete user data", sqlUserDelete, userID)
}
