package domain

import (
	"context"
	"time"
)

// The bot is private and serves one home. The first user who reaches it
// becomes the superuser, the owner of the home: the home's data (settings,
// payments, readings, inverters, photos, journal) is stored under their id.
// Nobody else gets in on their own: the superuser invites people with
// one-time links (Invite), each with a role, and can change the role, block
// or remove a member later. A removed member's row stays (RemovedAt), so
// what they recorded keeps naming them.

// Role is what a user may do in the home.
type Role string

const (
	// RoleSuperuser is the owner of the home: everything, the settings and
	// the people of the home included. There is one, the first user; the
	// role cannot be given to anybody.
	RoleSuperuser Role = "superuser"
	// RoleAdmin sees the money, records payments and meter readings (photos
	// and receipts too); it does not change the settings.
	RoleAdmin Role = "admin"
	// RoleObserver reads the home status and gets the inverter alerts; it
	// sees no money and changes nothing.
	RoleObserver Role = "observer"
)

// MemberRoles are the roles a member can be invited with or given.
var MemberRoles = []Role{RoleAdmin, RoleObserver}

// Valid reports whether r is a known role.
func (r Role) Valid() bool {
	switch r {
	case RoleSuperuser, RoleAdmin, RoleObserver:
		return true
	}
	return false
}

// Member reports whether r can be invited with or given to a member.
func (r Role) Member() bool { return r == RoleAdmin || r == RoleObserver }

// SeesFinance reports whether r sees the money: payments, reports, the rent
// and the utilities in the home status.
func (r Role) SeesFinance() bool { return r == RoleSuperuser || r == RoleAdmin }

// Records reports whether r records things: meter readings, payments,
// photos and receipts.
func (r Role) Records() bool { return r == RoleSuperuser || r == RoleAdmin }

// Configures reports whether r changes the settings, the inverters and the
// people of the home.
func (r Role) Configures() bool { return r == RoleSuperuser }

// Invite lets a newcomer join the home with a role: a one-time token valid
// until ExpiresAt. Only the hash of the token is stored.
type Invite struct {
	ID int64
	// HomeID is the superuser whose home the invitation is to.
	HomeID int64
	Role   Role
	// CreatedBy is the user who made the invitation.
	CreatedBy int64
	CreatedAt time.Time
	ExpiresAt time.Time
	// UsedAt and UsedBy: when and by whom it was used (zero while unused);
	// RevokedAt: when the superuser withdrew it.
	UsedAt    time.Time
	UsedBy    int64
	RevokedAt time.Time
}

// actorKey keys the acting user in a context.
type actorKey struct{}

// WithActor returns ctx carrying the user who acts: what is recorded while
// handling the request (payments, readings, journal entries) is theirs.
func WithActor(ctx context.Context, userID int64) context.Context {
	return context.WithValue(ctx, actorKey{}, userID)
}

// ActorFrom returns the user who acts in ctx, 0 when nobody does (the bot
// itself: the scheduler, the monitor).
func ActorFrom(ctx context.Context) int64 {
	id, _ := ctx.Value(actorKey{}).(int64)
	return id
}
