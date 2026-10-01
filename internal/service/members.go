package service

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"time"

	"github.com/Octanium91/home-bot-go/internal/domain"
	"github.com/Octanium91/home-bot-go/internal/journal"
)

// members.go lets people in (see domain/member.go): the first user of the
// bot claims it as its superuser; everybody else needs an invitation from
// the superuser, a one-time link with a role and an expiry. The superuser
// changes the roles, blocks and removes members; a removed member keeps
// their row, so that what they recorded still names them.

var (
	// ErrNoAccess: the visitor is not one of the home (the bot is private),
	// or is blocked.
	ErrNoAccess = errors.New("service: the bot is private")
	// ErrInviteInvalid: the invitation is unknown, used, withdrawn or
	// expired.
	ErrInviteInvalid = errors.New("service: the invitation is not valid")
)

// InviteTTLs are the lifetimes an invitation can be given.
var InviteTTLs = []time.Duration{time.Hour, 24 * time.Hour, 7 * 24 * time.Hour}

// inviteTokenBytes is the randomness of an invitation token: 24 bytes make
// 32 characters of a Telegram start parameter (64 at most).
const inviteTokenBytes = 24

// Visitor is the Telegram user an update comes from.
type Visitor struct {
	TelegramID int64
	ChatID     int64
	Name       string
	Username   string
	// Language is the language of the user's Telegram client when the bot
	// speaks it ("" otherwise).
	Language domain.Language
}

// Admit lets the visitor in and returns them; joined tells that they joined
// the home just now. A member is returned as they are (their chat and
// names refreshed); a token makes a newcomer, or a member removed earlier,
// a member with the invitation's role (somebody who is a member already
// keeps their role and leaves the invitation unused). The first visitor of
// the bot becomes its superuser. mayClaim tells whether the allow-list lets
// the visitor be a superuser: it is needed to claim the bot and, for a
// superuser, to get in at all. Anybody else gets ErrNoAccess, a token that
// is unknown, used, withdrawn or expired ErrInviteInvalid.
func (h *Home) Admit(ctx context.Context, v Visitor, token string, mayClaim bool) (*domain.User, bool, error) {
	u, err := h.lookup(ctx, v.TelegramID)
	if err != nil {
		return nil, false, err
	}
	if u != nil && u.RemovedAt.IsZero() {
		return h.letIn(ctx, u, v, mayClaim)
	}
	// Not of the home (yet): admissions run one at a time, so that two
	// updates of one newcomer (a double tap on the link, the first user's
	// quick second message) see each other's outcome.
	h.claimMu.Lock()
	defer h.claimMu.Unlock()
	if u, err = h.lookup(ctx, v.TelegramID); err != nil {
		return nil, false, err
	}
	if u != nil && u.RemovedAt.IsZero() {
		return h.letIn(ctx, u, v, mayClaim)
	}
	if token != "" {
		return h.join(ctx, u, v, token)
	}
	if u != nil || !mayClaim {
		// A removed member comes back with a new invitation only.
		return nil, false, ErrNoAccess
	}
	return h.claim(ctx, v)
}

// lookup finds the user of a Telegram account, nil when there is none.
func (h *Home) lookup(ctx context.Context, telegramID int64) (*domain.User, error) {
	u, err := h.repos.Users.GetByTelegramID(ctx, telegramID)
	switch {
	case errors.Is(err, domain.ErrNotFound):
		return nil, nil
	case err != nil:
		return nil, fmt.Errorf("load user %d: %w", telegramID, err)
	}
	return u, nil
}

// letIn admits one of the home: a member unless blocked, a superuser only
// while the allow-list lets them (a row left from before the list was set
// does not get past it).
func (h *Home) letIn(ctx context.Context, u *domain.User, v Visitor, mayClaim bool) (*domain.User, bool, error) {
	if u.Blocked || (u.Role == domain.RoleSuperuser && !mayClaim) {
		return nil, false, ErrNoAccess
	}
	h.refreshProfile(ctx, u, v)
	return u, false, nil
}

// refreshProfile stores the chat and the names the user has on Telegram
// now, when they changed.
func (h *Home) refreshProfile(ctx context.Context, u *domain.User, v Visitor) {
	if u.ChatID == v.ChatID && u.Name == v.Name && u.Username == v.Username {
		return
	}
	if err := h.repos.Users.SetProfile(ctx, u.ID, v.ChatID, v.Name, v.Username); err != nil {
		slog.Warn("service: refresh the profile of a user", "user_id", u.ID, "err", err)
		return
	}
	u.ChatID, u.Name, u.Username = v.ChatID, v.Name, v.Username
}

// claim makes the visitor the superuser of a bot that has none yet (with
// claimMu held: two first visitors at once cannot both win).
func (h *Home) claim(ctx context.Context, v Visitor) (*domain.User, bool, error) {
	has, err := h.repos.Users.HasSuperuser(ctx)
	if err != nil {
		return nil, false, fmt.Errorf("look for the superuser: %w", err)
	}
	if has {
		return nil, false, ErrNoAccess
	}
	u, err := h.newSuperuser(ctx, v)
	if err != nil {
		return nil, false, err
	}
	slog.Info("service: the bot has its superuser", "user_id", u.ID)
	return u, false, nil
}

// newSuperuser stores the visitor as a superuser who has the wizard ahead.
func (h *Home) newSuperuser(ctx context.Context, v Visitor) (*domain.User, error) {
	u := &domain.User{
		TelegramID: v.TelegramID, ChatID: v.ChatID, Language: domain.DefaultLanguage, Timezone: h.defaultTZ,
		Role: domain.RoleSuperuser, Name: v.Name, Username: v.Username,
	}
	if err := h.repos.Users.Create(ctx, u); err != nil {
		return nil, fmt.Errorf("register the superuser: %w", err)
	}
	return u, nil
}

// join makes the visitor (prev: their row, when they were removed earlier)
// a member with the invitation behind token.
func (h *Home) join(ctx context.Context, prev *domain.User, v Visitor, token string) (*domain.User, bool, error) {
	inv, err := h.repos.Invites.Redeem(ctx, hashToken(token), h.now())
	if errors.Is(err, domain.ErrNotFound) {
		return nil, false, ErrInviteInvalid
	}
	if err != nil {
		return nil, false, fmt.Errorf("redeem an invitation: %w", err)
	}
	home, err := h.repos.Users.GetByID(ctx, inv.HomeID)
	if err != nil {
		return nil, false, fmt.Errorf("load home %d: %w", inv.HomeID, err)
	}
	u := &domain.User{
		TelegramID: v.TelegramID, ChatID: v.ChatID, Language: v.Language, Timezone: home.Timezone, Onboarded: true,
		Role: inv.Role, HomeID: home.ID, Name: v.Name, Username: v.Username, InvitedBy: inv.CreatedBy,
	}
	if !u.Language.Valid() {
		u.Language = home.Lang()
	}
	if prev != nil {
		u.ID, u.CreatedAt = prev.ID, prev.CreatedAt
		if prev.Language.Valid() {
			u.Language = prev.Language
		}
		err = h.repos.Users.Rejoin(ctx, u)
	} else {
		err = h.repos.Users.Create(ctx, u)
	}
	if err != nil {
		return nil, false, fmt.Errorf("add a member to home %d: %w", home.ID, err)
	}
	if err := h.repos.Invites.SetUsedBy(ctx, inv.ID, u.ID); err != nil {
		slog.Warn("service: record who used an invitation", "invite_id", inv.ID, "err", err)
	}
	slog.Info("service: a member joined the home", "home_id", home.ID, "user_id", u.ID, "role", u.Role)
	journal.Record(ctx, h.repos.Journal, domain.JournalEntry{
		UserID: home.ID, ActorID: u.ID, Category: domain.JournalPeople, Type: domain.EntryMemberJoined,
		Details: map[string]any{"member_id": u.ID, "name": u.DisplayName(), "role": string(u.Role), "invite_id": inv.ID, "again": prev != nil},
	})
	return u, true, nil
}

// hashToken is what is stored of an invitation token.
func hashToken(token string) []byte {
	sum := sha256.Sum256([]byte(token))
	return sum[:]
}

// Invite makes a one-time invitation to the home of superuser with role,
// valid for ttl (one of InviteTTLs). It returns the token for the link;
// only its hash is kept.
func (h *Home) Invite(ctx context.Context, superuser *domain.User, role domain.Role, ttl time.Duration) (string, *domain.Invite, error) {
	switch {
	case superuser == nil || superuser.Role != domain.RoleSuperuser:
		return "", nil, invalid(ReasonMember)
	case !role.Member():
		return "", nil, invalid(ReasonRole)
	case !slices.Contains(InviteTTLs, ttl):
		return "", nil, invalid(ReasonTTL)
	}
	raw := make([]byte, inviteTokenBytes)
	if _, err := rand.Read(raw); err != nil {
		return "", nil, fmt.Errorf("make an invitation token: %w", err)
	}
	token := base64.RawURLEncoding.EncodeToString(raw)
	inv := &domain.Invite{HomeID: superuser.ID, Role: role, CreatedBy: superuser.ID, ExpiresAt: h.now().Add(ttl)}
	if err := h.repos.Invites.Create(ctx, inv, hashToken(token)); err != nil {
		return "", nil, fmt.Errorf("store an invitation to home %d: %w", superuser.ID, err)
	}
	journal.Record(ctx, h.repos.Journal, domain.JournalEntry{
		UserID: superuser.ID, Category: domain.JournalPeople, Type: domain.EntryInviteCreated,
		Details: map[string]any{"invite_id": inv.ID, "role": string(role), "expires_at": inv.ExpiresAt.UTC().Format(time.RFC3339)},
	})
	return token, inv, nil
}

// Invites lists the invitations of the home that can still be used.
func (h *Home) Invites(ctx context.Context, homeID int64) ([]*domain.Invite, error) {
	invs, err := h.repos.Invites.Active(ctx, homeID, h.now())
	if err != nil {
		return nil, fmt.Errorf("invitations of home %d: %w", homeID, err)
	}
	return invs, nil
}

// RevokeInvite withdraws an unused invitation of the home.
func (h *Home) RevokeInvite(ctx context.Context, homeID, id int64) error {
	err := h.repos.Invites.Revoke(ctx, homeID, id, h.now())
	if errors.Is(err, domain.ErrNotFound) {
		return invalid(ReasonInvite)
	}
	if err != nil {
		return fmt.Errorf("revoke invitation %d: %w", id, err)
	}
	journal.Record(ctx, h.repos.Journal, domain.JournalEntry{
		UserID: homeID, Category: domain.JournalPeople, Type: domain.EntryInviteRevoked,
		Details: map[string]any{"invite_id": id},
	})
	return nil
}

// Members returns the people of the home, the superuser first; removed
// members too when withRemoved (to name what they recorded).
func (h *Home) Members(ctx context.Context, homeID int64, withRemoved bool) ([]*domain.User, error) {
	ms, err := h.repos.Users.Members(ctx, homeID, withRemoved)
	if err != nil {
		return nil, fmt.Errorf("people of home %d: %w", homeID, err)
	}
	return ms, nil
}

// member loads a member of the home: not the superuser, not removed.
func (h *Home) member(ctx context.Context, homeID, memberID int64) (*domain.User, error) {
	u, err := h.repos.Users.GetByID(ctx, memberID)
	switch {
	case errors.Is(err, domain.ErrNotFound):
		return nil, invalid(ReasonMember)
	case err != nil:
		return nil, fmt.Errorf("load member %d: %w", memberID, err)
	case u.HomeID != homeID || !u.RemovedAt.IsZero():
		return nil, invalid(ReasonMember)
	}
	return u, nil
}

// SetRole gives a member of the home another role.
func (h *Home) SetRole(ctx context.Context, homeID, memberID int64, role domain.Role) (*domain.User, error) {
	if !role.Member() {
		return nil, invalid(ReasonRole)
	}
	u, err := h.member(ctx, homeID, memberID)
	if err != nil || u.Role == role {
		return u, err
	}
	if err := h.repos.Users.SetRole(ctx, u.ID, role); err != nil {
		return nil, fmt.Errorf("set the role of member %d: %w", u.ID, err)
	}
	h.dropDialogue(ctx, u.ID)
	journal.Record(ctx, h.repos.Journal, domain.JournalEntry{
		UserID: homeID, Category: domain.JournalPeople, Type: domain.EntryMemberRole,
		Details: map[string]any{"member_id": u.ID, "name": u.DisplayName(), "from": string(u.Role), "to": string(role)},
	})
	u.Role = role
	return u, nil
}

// SetBlocked keeps a member of the home out of the bot, or lets them in
// again.
func (h *Home) SetBlocked(ctx context.Context, homeID, memberID int64, blocked bool) (*domain.User, error) {
	u, err := h.member(ctx, homeID, memberID)
	if err != nil || u.Blocked == blocked {
		return u, err
	}
	if err := h.repos.Users.SetBlocked(ctx, u.ID, blocked); err != nil {
		return nil, fmt.Errorf("block member %d: %w", u.ID, err)
	}
	typ := domain.EntryMemberUnblocked
	if blocked {
		typ = domain.EntryMemberBlocked
		h.dropDialogue(ctx, u.ID)
	}
	journal.Record(ctx, h.repos.Journal, domain.JournalEntry{
		UserID: homeID, Category: domain.JournalPeople, Type: typ,
		Details: map[string]any{"member_id": u.ID, "name": u.DisplayName(), "role": string(u.Role)},
	})
	u.Blocked = blocked
	return u, nil
}

// RemoveMember takes a member out of the home. Their row stays (removed),
// so that what they recorded still names them; they can come back with a
// new invitation.
func (h *Home) RemoveMember(ctx context.Context, homeID, memberID int64) (*domain.User, error) {
	u, err := h.member(ctx, homeID, memberID)
	if err != nil {
		return nil, err
	}
	now := h.now()
	if err := h.repos.Users.Remove(ctx, u.ID, now); err != nil {
		return nil, fmt.Errorf("remove member %d: %w", u.ID, err)
	}
	h.dropDialogue(ctx, u.ID)
	journal.Record(ctx, h.repos.Journal, domain.JournalEntry{
		UserID: homeID, Category: domain.JournalPeople, Type: domain.EntryMemberRemoved,
		Details: map[string]any{"member_id": u.ID, "name": u.DisplayName(), "role": string(u.Role)},
	})
	u.RemovedAt, u.Blocked = now, false
	return u, nil
}

// dropDialogue ends the dialogue of a member who may no longer have it.
func (h *Home) dropDialogue(ctx context.Context, userID int64) {
	if err := h.repos.DialogStates.Delete(ctx, userID); err != nil && !errors.Is(err, domain.ErrNotFound) {
		slog.Warn("service: end the dialogue of a member", "user_id", userID, "err", err)
	}
}
