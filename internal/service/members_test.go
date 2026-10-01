package service

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/Octanium91/home-bot-go/internal/domain"
)

// TestMembers covers the people of a home: an invitation lets one newcomer
// in with its role, once and in time; the superuser changes the role,
// blocks and removes members, every step journaled; a removed member keeps
// their row and comes back with a new invitation only.
func TestMembers(t *testing.T) {
	ctx := context.Background()
	repos := newRepos()
	j := repos.Journal.(*fakeJournal)
	h := NewHome(repos, "Europe/Kyiv")
	clock := time.Date(2026, 10, 2, 12, 0, 0, 0, time.UTC)
	h.now = func() time.Time { return clock }
	owner := seedUser(t, repos, "Europe/Kyiv")

	// Only the superuser invites, with a member role and a known lifetime.
	if _, _, err := h.Invite(ctx, owner, domain.RoleSuperuser, time.Hour); ValidationReason(err) != ReasonRole {
		t.Errorf("an invitation to be a superuser = %v", err)
	}
	if _, _, err := h.Invite(ctx, owner, domain.RoleAdmin, 2*time.Hour); ValidationReason(err) != ReasonTTL {
		t.Errorf("an invitation for 2 hours = %v", err)
	}
	if _, _, err := h.Invite(ctx, &domain.User{ID: 5, Role: domain.RoleAdmin}, domain.RoleObserver, time.Hour); ValidationReason(err) != ReasonMember {
		t.Errorf("an invitation by an administrator = %v", err)
	}
	token, inv, err := h.Invite(ctx, owner, domain.RoleAdmin, 24*time.Hour)
	if err != nil || len(token) != 32 || inv.ExpiresAt != clock.Add(24*time.Hour) || inv.HomeID != owner.ID {
		t.Fatalf("Invite = %q %+v %v", token, inv, err)
	}
	if invs, _ := h.Invites(ctx, owner.ID); len(invs) != 1 {
		t.Fatalf("active invitations = %+v", invs)
	}

	// Nobody gets in without a link, a wrong link is refused.
	ivan := Visitor{TelegramID: 7, ChatID: 70, Name: "Ivan", Language: domain.LangUK}
	if _, _, err := h.Admit(ctx, ivan, "", true); !errors.Is(err, ErrNoAccess) {
		t.Fatalf("no link = %v", err)
	}
	if _, _, err := h.Admit(ctx, ivan, "nonsense", true); !errors.Is(err, ErrInviteInvalid) {
		t.Fatalf("a wrong link = %v", err)
	}
	m, joined, err := h.Admit(ctx, ivan, token, false)
	if err != nil || !joined || m.Role != domain.RoleAdmin || m.HomeID != owner.ID || !m.Onboarded || m.Language != domain.LangUK ||
		m.InvitedBy != owner.ID || m.Timezone != "Europe/Kyiv" {
		t.Fatalf("joined = %+v, %v, %v", m, joined, err)
	}
	// The link works once; the member is let in as they are.
	if _, _, err := h.Admit(ctx, Visitor{TelegramID: 8, ChatID: 80}, token, false); !errors.Is(err, ErrInviteInvalid) {
		t.Errorf("a used link = %v", err)
	}
	if again, joined, err := h.Admit(ctx, ivan, token, false); err != nil || joined || again.ID != m.ID {
		t.Errorf("the member again = %+v, %v, %v", again, joined, err)
	}
	if invs, _ := h.Invites(ctx, owner.ID); len(invs) != 0 {
		t.Errorf("a used invitation is not active: %+v", invs)
	}

	// An expired or withdrawn link lets nobody in.
	late, _, _ := h.Invite(ctx, owner, domain.RoleObserver, time.Hour)
	clock = clock.Add(2 * time.Hour)
	if _, _, err := h.Admit(ctx, Visitor{TelegramID: 9, ChatID: 90}, late, false); !errors.Is(err, ErrInviteInvalid) {
		t.Errorf("an expired link = %v", err)
	}
	withdrawn, winv, _ := h.Invite(ctx, owner, domain.RoleObserver, time.Hour)
	if err := h.RevokeInvite(ctx, owner.ID, winv.ID); err != nil {
		t.Fatal(err)
	}
	if err := h.RevokeInvite(ctx, owner.ID, winv.ID); ValidationReason(err) != ReasonInvite {
		t.Errorf("revoking twice = %v", err)
	}
	if _, _, err := h.Admit(ctx, Visitor{TelegramID: 9, ChatID: 90}, withdrawn, false); !errors.Is(err, ErrInviteInvalid) {
		t.Errorf("a withdrawn link = %v", err)
	}

	// The superuser changes the member: the role, a block, the removal.
	if _, err := h.SetRole(ctx, owner.ID, owner.ID, domain.RoleObserver); ValidationReason(err) != ReasonMember {
		t.Errorf("the superuser's own role = %v", err)
	}
	if _, err := h.SetRole(ctx, owner.ID+100, m.ID, domain.RoleObserver); ValidationReason(err) != ReasonMember {
		t.Errorf("a member of another home = %v", err)
	}
	if u, err := h.SetRole(ctx, owner.ID, m.ID, domain.RoleObserver); err != nil || u.Role != domain.RoleObserver {
		t.Fatalf("SetRole = %+v, %v", u, err)
	}
	if _, err := h.SetBlocked(ctx, owner.ID, m.ID, true); err != nil {
		t.Fatal(err)
	}
	if _, _, err := h.Admit(ctx, ivan, "", true); !errors.Is(err, ErrNoAccess) {
		t.Errorf("a blocked member = %v", err)
	}
	if _, err := h.SetBlocked(ctx, owner.ID, m.ID, false); err != nil {
		t.Fatal(err)
	}
	if u, _, err := h.Admit(ctx, ivan, "", true); err != nil || u.Role != domain.RoleObserver {
		t.Errorf("an unblocked member = %+v, %v", u, err)
	}
	if _, err := h.RemoveMember(ctx, owner.ID, m.ID); err != nil {
		t.Fatal(err)
	}
	if _, _, err := h.Admit(ctx, ivan, "", true); !errors.Is(err, ErrNoAccess) {
		t.Errorf("a removed member = %v", err)
	}
	people, _ := h.Members(ctx, owner.ID, false)
	everybody, _ := h.Members(ctx, owner.ID, true)
	if len(people) != 1 || len(everybody) != 2 || everybody[1].RemovedAt.IsZero() || everybody[1].Name != "Ivan" {
		t.Fatalf("people = %+v, with the removed = %+v", people, everybody)
	}

	// Back with a new invitation: the same row, the new role.
	back, _, _ := h.Invite(ctx, owner, domain.RoleAdmin, time.Hour)
	u, joined, err := h.Admit(ctx, ivan, back, false)
	if err != nil || !joined || u.ID != m.ID || u.Role != domain.RoleAdmin || !u.RemovedAt.IsZero() {
		t.Fatalf("back = %+v, %v, %v", u, joined, err)
	}

	var types []string
	for _, e := range j.recorded() {
		if e.Category == domain.JournalPeople {
			types = append(types, e.Type)
		}
	}
	want := []string{
		domain.EntryInviteCreated, domain.EntryMemberJoined, domain.EntryInviteCreated, domain.EntryInviteCreated,
		domain.EntryInviteRevoked, domain.EntryMemberRole, domain.EntryMemberBlocked, domain.EntryMemberUnblocked,
		domain.EntryMemberRemoved, domain.EntryInviteCreated, domain.EntryMemberJoined,
	}
	if len(types) != len(want) {
		t.Fatalf("journal = %v, want %v", types, want)
	}
	for i := range want {
		if types[i] != want[i] {
			t.Fatalf("journal = %v, want %v", types, want)
		}
	}
}

// TestRecordsNameTheActor: what a request records is attributed to the user
// who acts (domain.WithActor).
func TestRecordsNameTheActor(t *testing.T) {
	repos := newRepos()
	j := repos.Journal.(*fakeJournal)
	owner := seedUser(t, repos, "Europe/Kyiv")
	ctx := domain.WithActor(context.Background(), 77)
	p := domain.Period{Year: 2026, Month: time.September}

	pay, err := NewBills(repos).Add(ctx, owner.ID, domain.CategoryGas, 1000, domain.CurrencyUAH, p, time.Time{}, "", "")
	if err != nil || pay.CreatedBy != 77 {
		t.Fatalf("bill = %+v, %v", pay, err)
	}
	meters := NewMeters(repos)
	r, err := meters.Record(ctx, owner.ID, p, domain.MeterGas, 12, "", "")
	if err != nil || r.CreatedBy != 77 {
		t.Fatalf("reading = %+v, %v", r, err)
	}
	if err := meters.ConfirmSubmitted(ctx, owner.ID, p, time.Time{}); err != nil {
		t.Fatal(err)
	}
	if rs, _ := meters.Readings(ctx, owner.ID, p); len(rs) != 1 || rs[0].SubmittedBy != 77 {
		t.Errorf("submitted = %+v", rs)
	}
	for _, e := range j.recorded() {
		if e.ActorID != 77 {
			t.Errorf("%s: actor %d", e.Type, e.ActorID)
		}
	}
}

// TestAdmitKeepsTheAllowList: a superuser row left from before the
// allow-list was set (or since dropped from it) does not get in; members
// come in whatever the list says.
func TestAdmitKeepsTheAllowList(t *testing.T) {
	ctx := context.Background()
	repos := newRepos()
	h := NewHome(repos, "Europe/Kyiv")
	owner := seedUser(t, repos, "Europe/Kyiv")
	if _, _, err := h.Admit(ctx, Visitor{TelegramID: owner.TelegramID, ChatID: owner.ChatID}, "", false); !errors.Is(err, ErrNoAccess) {
		t.Errorf("a superuser the list does not name = %v", err)
	}
	if u, _, err := h.Admit(ctx, Visitor{TelegramID: owner.TelegramID, ChatID: owner.ChatID}, "", true); err != nil || u.ID != owner.ID {
		t.Errorf("the superuser = %+v, %v", u, err)
	}
	token, _, err := h.Invite(ctx, owner, domain.RoleObserver, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	m, joined, err := h.Admit(ctx, Visitor{TelegramID: 9, ChatID: 9}, token, false)
	if err != nil || !joined {
		t.Fatalf("a newcomer with a link = %+v, %v", m, err)
	}
	if again, _, err := h.Admit(ctx, Visitor{TelegramID: 9, ChatID: 9}, "", false); err != nil || again.ID != m.ID {
		t.Errorf("a member the list does not name = %+v, %v", again, err)
	}
}

// TestAdmitTwoUpdatesAtOnce: the first user's two quick updates both get
// in, as do a newcomer's two taps on the link.
func TestAdmitTwoUpdatesAtOnce(t *testing.T) {
	ctx := context.Background()
	repos := newRepos()
	h := NewHome(repos, "Europe/Kyiv")
	admit := func(v Visitor, token string) chan error {
		done := make(chan error, 2)
		for i := 0; i < 2; i++ {
			go func() {
				_, _, err := h.Admit(ctx, v, token, true)
				done <- err
			}()
		}
		return done
	}
	first := admit(Visitor{TelegramID: 1, ChatID: 1}, "")
	for i := 0; i < 2; i++ {
		if err := <-first; err != nil {
			t.Errorf("the first user's update %d = %v", i, err)
		}
	}
	owner, _ := repos.Users.GetByTelegramID(ctx, 1)
	token, _, err := h.Invite(ctx, owner, domain.RoleAdmin, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	taps := admit(Visitor{TelegramID: 2, ChatID: 2}, token)
	for i := 0; i < 2; i++ {
		if err := <-taps; err != nil {
			t.Errorf("tap %d on the link = %v", i, err)
		}
	}
}
