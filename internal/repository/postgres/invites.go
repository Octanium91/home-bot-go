package postgres

import (
	"context"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Octanium91/home-bot-go/internal/domain"
)

// Invites implements domain.InviteRepository on the invites table. Only the
// hash of a token is stored: the link itself is shown once, to the
// superuser who made it.
type Invites struct {
	pool *pgxpool.Pool
}

const inviteColumns = `id, home_id, role, COALESCE(created_by, 0), created_at, expires_at, used_at,
       COALESCE(used_by, 0), revoked_at`

const (
	sqlInviteCreate = `
INSERT INTO invites (home_id, role, token_hash, created_by, expires_at)
VALUES ($1, $2, $3, $4, $5)
RETURNING id, created_at`

	// One statement marks the token used, so two newcomers racing with the
	// same link cannot both get in.
	sqlInviteRedeem = `
UPDATE invites SET used_at = $2
 WHERE token_hash = $1 AND used_at IS NULL AND revoked_at IS NULL AND expires_at > $2
RETURNING ` + inviteColumns

	sqlInviteSetUsedBy = `UPDATE invites SET used_by = $2 WHERE id = $1`

	sqlInviteActive = `
SELECT ` + inviteColumns + `
  FROM invites
 WHERE home_id = $1 AND used_at IS NULL AND revoked_at IS NULL AND expires_at > $2
 ORDER BY created_at DESC, id DESC`

	sqlInviteRevoke = `
UPDATE invites SET revoked_at = $3
 WHERE home_id = $1 AND id = $2 AND used_at IS NULL AND revoked_at IS NULL`
)

// scanInvite reads one invites row in inviteColumns order.
func scanInvite(r rowScanner) (*domain.Invite, error) {
	var (
		inv             domain.Invite
		used, revokedAt *time.Time
	)
	if err := r.Scan(&inv.ID, &inv.HomeID, &inv.Role, &inv.CreatedBy, &inv.CreatedAt, &inv.ExpiresAt, &used,
		&inv.UsedBy, &revokedAt); err != nil {
		return nil, err
	}
	if used != nil {
		inv.UsedAt = *used
	}
	if revokedAt != nil {
		inv.RevokedAt = *revokedAt
	}
	return &inv, nil
}

// Create implements domain.InviteRepository.
func (r *Invites) Create(ctx context.Context, inv *domain.Invite, tokenHash []byte) error {
	err := r.pool.QueryRow(ctx, sqlInviteCreate, inv.HomeID, inv.Role, tokenHash, nullableID(inv.CreatedBy), inv.ExpiresAt).
		Scan(&inv.ID, &inv.CreatedAt)
	if err != nil {
		return wrapErr("create invite", err)
	}
	return nil
}

// Redeem implements domain.InviteRepository.
func (r *Invites) Redeem(ctx context.Context, tokenHash []byte, now time.Time) (*domain.Invite, error) {
	inv, err := scanInvite(r.pool.QueryRow(ctx, sqlInviteRedeem, tokenHash, now))
	if err != nil {
		return nil, wrapErr("redeem invite", err)
	}
	return inv, nil
}

// SetUsedBy implements domain.InviteRepository.
func (r *Invites) SetUsedBy(ctx context.Context, id, userID int64) error {
	return execAffecting(ctx, r.pool, "record invite user", sqlInviteSetUsedBy, id, userID)
}

// Active implements domain.InviteRepository.
func (r *Invites) Active(ctx context.Context, homeID int64, now time.Time) ([]*domain.Invite, error) {
	return queryAll(ctx, r.pool, "list active invites", scanInvite, sqlInviteActive, homeID, now)
}

// Revoke implements domain.InviteRepository.
func (r *Invites) Revoke(ctx context.Context, homeID, id int64, now time.Time) error {
	return execAffecting(ctx, r.pool, "revoke invite", sqlInviteRevoke, homeID, id, now)
}
