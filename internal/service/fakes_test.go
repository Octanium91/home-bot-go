package service

import (
	"context"
	"fmt"
	"slices"
	"sort"
	"sync"
	"time"

	"github.com/Octanium91/home-bot-go/internal/domain"
)

// This file holds in-memory fakes of every domain repository plus a fake
// scanner and driver. They implement just enough semantics (ownership,
// ordering, aggregation) for the service rules to be exercised without a
// database.

// newRepos returns a Repositories value backed by fresh fakes.
func newRepos() *domain.Repositories {
	return &domain.Repositories{
		Users:          &fakeUsers{byID: map[int64]*domain.User{}},
		Locations:      &fakeLocations{byUser: map[int64]*domain.Location{}},
		HomeSettings:   &fakeSettings{byUser: map[int64]*domain.HomeSettings{}},
		DialogStates:   &fakeDialogs{byUser: map[int64]*domain.DialogState{}},
		Payments:       &fakePayments{},
		MeterReadings:  &fakeReadings{},
		ReminderLog:    &fakeReminderLog{sent: map[string]bool{}},
		Inverters:      &fakeInverters{byID: map[int64]*domain.Inverter{}, alerts: map[int64]map[domain.EventType]bool{}},
		InverterStates: &fakeInverterStates{byID: map[int64]*domain.InverterState{}},
		InverterEvents: &fakeInverterEvents{},
		Journal:        &fakeJournal{},
		Photos:         &fakePhotos{byID: map[int64]*domain.Photo{}},
		Invites:        &fakeInvites{byID: map[int64]*fakeInvite{}},
	}
}

// fakeInvite is a stored invitation with the hash of its token.
type fakeInvite struct {
	inv  domain.Invite
	hash string
}

// fakeInvites keeps invitations in memory.
type fakeInvites struct {
	mu     sync.Mutex
	byID   map[int64]*fakeInvite
	nextID int64
}

func (f *fakeInvites) Create(_ context.Context, inv *domain.Invite, tokenHash []byte) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.nextID++
	inv.ID, inv.CreatedAt = f.nextID, time.Now()
	f.byID[inv.ID] = &fakeInvite{inv: *inv, hash: string(tokenHash)}
	return nil
}

func (f *fakeInvites) Redeem(_ context.Context, tokenHash []byte, now time.Time) (*domain.Invite, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, m := range f.byID {
		if m.hash == string(tokenHash) && m.inv.UsedAt.IsZero() && m.inv.RevokedAt.IsZero() && m.inv.ExpiresAt.After(now) {
			m.inv.UsedAt = now
			inv := m.inv
			return &inv, nil
		}
	}
	return nil, domain.ErrNotFound
}

func (f *fakeInvites) SetUsedBy(_ context.Context, id, userID int64) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	m, ok := f.byID[id]
	if !ok {
		return domain.ErrNotFound
	}
	m.inv.UsedBy = userID
	return nil
}

func (f *fakeInvites) Active(_ context.Context, homeID int64, now time.Time) ([]*domain.Invite, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []*domain.Invite
	for _, m := range f.byID {
		if m.inv.HomeID == homeID && m.inv.UsedAt.IsZero() && m.inv.RevokedAt.IsZero() && m.inv.ExpiresAt.After(now) {
			inv := m.inv
			out = append(out, &inv)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID > out[j].ID })
	return out, nil
}

func (f *fakeInvites) Revoke(_ context.Context, homeID, id int64, now time.Time) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	m, ok := f.byID[id]
	if !ok || m.inv.HomeID != homeID || !m.inv.UsedAt.IsZero() || !m.inv.RevokedAt.IsZero() {
		return domain.ErrNotFound
	}
	m.inv.RevokedAt = now
	return nil
}

// fakePhotos keeps photos in memory; Claim serves the oldest queued one.
type fakePhotos struct {
	mu     sync.Mutex
	byID   map[int64]*domain.Photo
	nextID int64
}

func copyPhoto(p *domain.Photo) *domain.Photo { c := *p; return &c }

func (f *fakePhotos) Create(_ context.Context, p *domain.Photo) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.nextID++
	p.ID = f.nextID
	if p.Status == "" {
		p.Status = domain.PhotoQueued
	}
	p.CreatedAt, p.UpdatedAt = time.Now(), time.Now()
	f.byID[p.ID] = copyPhoto(p)
	return nil
}

func (f *fakePhotos) Get(_ context.Context, userID, id int64) (*domain.Photo, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	p, ok := f.byID[id]
	if !ok || p.UserID != userID {
		return nil, domain.ErrNotFound
	}
	return copyPhoto(p), nil
}

func (f *fakePhotos) Update(_ context.Context, p *domain.Photo) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	old, ok := f.byID[p.ID]
	if !ok {
		return domain.ErrNotFound
	}
	p.UpdatedAt = time.Now()
	c := copyPhoto(p)
	c.Image = old.Image // the image is stored on its own
	f.byID[p.ID] = c
	return nil
}

func (f *fakePhotos) Claim(context.Context) (*domain.Photo, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var oldest *domain.Photo
	for _, p := range f.byID {
		if p.Status == domain.PhotoQueued && !p.RetryAt.After(time.Now()) && (oldest == nil || p.ID < oldest.ID) {
			oldest = p
		}
	}
	if oldest == nil {
		return nil, domain.ErrNotFound
	}
	oldest.Status = domain.PhotoReading
	oldest.UpdatedAt = time.Now()
	return copyPhoto(oldest), nil
}

func (f *fakePhotos) Requeue(_ context.Context, before time.Time) (int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var n int64
	for _, p := range f.byID {
		if p.Status == domain.PhotoReading && p.UpdatedAt.Before(before) {
			p.Status = domain.PhotoQueued
			n++
		}
	}
	return n, nil
}

func (f *fakePhotos) Image(_ context.Context, id int64) ([]byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	p, ok := f.byID[id]
	if !ok {
		return nil, domain.ErrNotFound
	}
	return p.Image, nil
}

func (f *fakePhotos) SetImage(_ context.Context, id int64, image []byte) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	p, ok := f.byID[id]
	if !ok {
		return domain.ErrNotFound
	}
	p.Image = image
	return nil
}

func (f *fakePhotos) SetCard(_ context.Context, id int64, replyID int, pending bool) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	p, ok := f.byID[id]
	if !ok {
		return domain.ErrNotFound
	}
	p.ReplyID, p.CardPending = replyID, pending
	return nil
}

func (f *fakePhotos) Transition(_ context.Context, id int64, to domain.PhotoStatus, from ...domain.PhotoStatus) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	p, ok := f.byID[id]
	if !ok {
		return false, nil
	}
	for _, s := range from {
		if p.Status == s {
			p.Status = to
			return true, nil
		}
	}
	return false, nil
}

func (f *fakePhotos) Ahead(_ context.Context, userID int64, groupID string, beforeID int64) (int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, p := range f.byID {
		if (p.Status == domain.PhotoQueued || p.Status == domain.PhotoReading) && (beforeID == 0 || p.ID < beforeID) &&
			(groupID == "" || p.UserID != userID || p.GroupID != groupID) {
			n++
		}
	}
	return n, nil
}

func (f *fakePhotos) Waiting(context.Context, time.Time, time.Time, int, int) ([]*domain.Photo, error) {
	return nil, nil
}

func (f *fakePhotos) Nudged(context.Context, int64, time.Time) error { return nil }

func (f *fakePhotos) PendingCards(_ context.Context, limit int) ([]*domain.Photo, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []*domain.Photo
	for _, p := range f.byID {
		if p.CardPending {
			out = append(out, copyPhoto(p))
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	if len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

func (f *fakePhotos) Album(_ context.Context, userID int64, groupID string) ([]*domain.Photo, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []*domain.Photo
	for _, p := range f.byID {
		if groupID != "" && p.UserID == userID && p.GroupID == groupID {
			out = append(out, copyPhoto(p))
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, nil
}

func (f *fakePhotos) Hold(_ context.Context, userID int64, groupID string, until time.Time) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, p := range f.byID {
		if groupID != "" && p.UserID == userID && p.GroupID == groupID && p.Status == domain.PhotoQueued {
			p.RetryAt = until
		}
	}
	return nil
}

func (f *fakePhotos) Delete(_ context.Context, userID, id int64) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if p, ok := f.byID[id]; !ok || p.UserID != userID {
		return domain.ErrNotFound
	}
	delete(f.byID, id)
	for qid, q := range f.byID {
		if q.LeadID == id {
			delete(f.byID, qid) // ON DELETE CASCADE
		}
	}
	return nil
}

// fakeJournal records journal entries in memory.
type fakeJournal struct {
	mu      sync.Mutex
	entries []domain.JournalEntry
}

func (f *fakeJournal) Add(_ context.Context, e *domain.JournalEntry) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	e.ID = int64(len(f.entries) + 1)
	f.entries = append(f.entries, *e)
	return nil
}

func (f *fakeJournal) List(_ context.Context, userID int64, from, to time.Time, types ...string) ([]*domain.JournalEntry, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []*domain.JournalEntry
	for _, e := range f.entries {
		if e.UserID == userID && !e.OccurredAt.Before(from) && e.OccurredAt.Before(to) && (len(types) == 0 || slices.Contains(types, e.Type)) {
			cp := e
			out = append(out, &cp)
		}
	}
	return out, nil
}

func (f *fakeJournal) Prune(context.Context, time.Time) (int64, error) { return 0, nil }

// recorded returns a copy of the entries.
func (f *fakeJournal) recorded() []domain.JournalEntry {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]domain.JournalEntry(nil), f.entries...)
}

// ---------------------------------------------------------------------------
// users
// ---------------------------------------------------------------------------

type fakeUsers struct {
	mu      sync.Mutex
	byID    map[int64]*domain.User
	nextID  int64
	deleted []int64
}

func (f *fakeUsers) GetByTelegramID(_ context.Context, telegramID int64) (*domain.User, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, u := range f.byID {
		if u.TelegramID == telegramID {
			cp := *u
			return &cp, nil
		}
	}
	return nil, domain.ErrNotFound
}

func (f *fakeUsers) GetByID(_ context.Context, id int64) (*domain.User, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	u, ok := f.byID[id]
	if !ok {
		return nil, domain.ErrNotFound
	}
	cp := *u
	return &cp, nil
}

// Create mirrors the documented contract: a known Telegram id is refused,
// an empty role is a superuser. A new row gets created_at = now unless the
// caller pre-set u.CreatedAt (tests pin the registration time that way).
func (f *fakeUsers) Create(_ context.Context, u *domain.User) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, s := range f.byID {
		if s.TelegramID == u.TelegramID {
			return fmt.Errorf("telegram id taken: %w", domain.ErrValidation)
		}
	}
	if u.Role == "" {
		u.Role = domain.RoleSuperuser
	}
	if !u.Language.Valid() {
		u.Language = domain.DefaultLanguage
	}
	f.nextID++
	u.ID = f.nextID
	if u.CreatedAt.IsZero() {
		u.CreatedAt = time.Now()
	}
	u.UpdatedAt = u.CreatedAt
	cp := *u
	f.byID[cp.ID] = &cp
	return nil
}

func (f *fakeUsers) ListHomes(context.Context) ([]*domain.User, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []*domain.User
	for _, u := range f.byID {
		if u.Role == domain.RoleSuperuser && u.Onboarded {
			cp := *u
			out = append(out, &cp)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, nil
}

func (f *fakeUsers) HasSuperuser(context.Context) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, u := range f.byID {
		if u.Role == domain.RoleSuperuser {
			return true, nil
		}
	}
	return false, nil
}

func (f *fakeUsers) Members(_ context.Context, homeID int64, withRemoved bool) ([]*domain.User, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []*domain.User
	for _, u := range f.byID {
		if (u.ID == homeID || u.HomeID == homeID) && (withRemoved || u.RemovedAt.IsZero()) {
			cp := *u
			out = append(out, &cp)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if (out[i].HomeID == 0) != (out[j].HomeID == 0) {
			return out[i].HomeID == 0
		}
		return out[i].ID < out[j].ID
	})
	return out, nil
}

// member applies fn to the member with id (not the superuser).
func (f *fakeUsers) member(id int64, fn func(*domain.User)) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	u, ok := f.byID[id]
	if !ok || u.HomeID == 0 {
		return domain.ErrNotFound
	}
	fn(u)
	return nil
}

func (f *fakeUsers) SetProfile(_ context.Context, id, chatID int64, name, username string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	u, ok := f.byID[id]
	if !ok {
		return domain.ErrNotFound
	}
	u.ChatID, u.Name, u.Username = chatID, name, username
	return nil
}

func (f *fakeUsers) SetRole(_ context.Context, id int64, role domain.Role) error {
	return f.member(id, func(u *domain.User) { u.Role = role })
}

func (f *fakeUsers) SetEvening(_ context.Context, id int64, on bool, hour int, parts []domain.DigestPart) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	u, ok := f.byID[id]
	if !ok {
		return domain.ErrNotFound
	}
	u.EveningEnabled, u.EveningHour, u.EveningParts = on, hour, parts
	return nil
}

func (f *fakeUsers) SetDigestStyle(_ context.Context, id int64, style domain.DigestStyle) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	u, ok := f.byID[id]
	if !ok {
		return domain.ErrNotFound
	}
	u.DigestStyle = style
	return nil
}

func (f *fakeUsers) SetNewsOff(_ context.Context, id int64, off bool) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	u, ok := f.byID[id]
	if !ok {
		return domain.ErrNotFound
	}
	u.NewsOff = off
	return nil
}

func (f *fakeUsers) SetDigest(_ context.Context, id int64, on bool, hour int, parts []domain.DigestPart) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	u, ok := f.byID[id]
	if !ok {
		return domain.ErrNotFound
	}
	u.DigestEnabled, u.DigestHour, u.DigestParts = on, hour, parts
	return nil
}

func (f *fakeUsers) SetAlerts(_ context.Context, id int64, level domain.AlertLevel, quiet bool) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	u, ok := f.byID[id]
	if !ok {
		return domain.ErrNotFound
	}
	u.Alerts, u.QuietNight = level, quiet
	return nil
}

func (f *fakeUsers) SetBlocked(_ context.Context, id int64, blocked bool) error {
	return f.member(id, func(u *domain.User) { u.Blocked = blocked })
}

func (f *fakeUsers) Remove(_ context.Context, id int64, at time.Time) error {
	return f.member(id, func(u *domain.User) { u.RemovedAt, u.Blocked = at, false })
}

func (f *fakeUsers) Rejoin(_ context.Context, u *domain.User) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	s, ok := f.byID[u.ID]
	if !ok {
		return domain.ErrNotFound
	}
	s.Role, s.HomeID, s.InvitedBy, s.Name, s.Username = u.Role, u.HomeID, u.InvitedBy, u.Name, u.Username
	s.ChatID, s.Language, s.Timezone, s.Onboarded = u.ChatID, u.Language, u.Timezone, true
	s.Blocked, s.RemovedAt = false, time.Time{}
	return nil
}

func (f *fakeUsers) Update(_ context.Context, u *domain.User) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	s, ok := f.byID[u.ID]
	if !ok {
		return domain.ErrNotFound
	}
	s.Language, s.Timezone, s.Onboarded, s.ChatID = u.Language, u.Timezone, u.Onboarded, u.ChatID
	s.UpdatedAt = time.Now()
	return nil
}

func (f *fakeUsers) ListOnboarded(context.Context) ([]*domain.User, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []*domain.User
	for _, u := range f.byID {
		if u.Onboarded {
			cp := *u
			out = append(out, &cp)
		}
	}
	return out, nil
}

func (f *fakeUsers) DeleteAllData(_ context.Context, userID int64) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.byID, userID)
	for id, u := range f.byID {
		if u.HomeID == userID {
			delete(f.byID, id) // ON DELETE CASCADE: the members of the home
		}
	}
	f.deleted = append(f.deleted, userID)
	return nil
}

// ---------------------------------------------------------------------------
// locations / settings / dialog states
// ---------------------------------------------------------------------------

type fakeLocations struct {
	mu     sync.Mutex
	byUser map[int64]*domain.Location
}

func (f *fakeLocations) Get(_ context.Context, userID int64) (*domain.Location, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	l, ok := f.byUser[userID]
	if !ok {
		return nil, domain.ErrNotFound
	}
	cp := *l
	return &cp, nil
}

func (f *fakeLocations) Upsert(_ context.Context, l *domain.Location) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	cp := *l
	f.byUser[l.UserID] = &cp
	return nil
}

type fakeSettings struct {
	mu     sync.Mutex
	byUser map[int64]*domain.HomeSettings
	err    error
}

func (f *fakeSettings) Get(_ context.Context, userID int64) (*domain.HomeSettings, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.err != nil {
		return nil, f.err
	}
	s, ok := f.byUser[userID]
	if !ok {
		return nil, domain.ErrNotFound
	}
	cp := *s
	return &cp, nil
}

func (f *fakeSettings) Upsert(_ context.Context, s *domain.HomeSettings) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.err != nil {
		return f.err
	}
	cp := *s
	f.byUser[s.UserID] = &cp
	return nil
}

type fakeDialogs struct {
	mu     sync.Mutex
	byUser map[int64]*domain.DialogState
}

func (f *fakeDialogs) Get(_ context.Context, userID int64) (*domain.DialogState, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	s, ok := f.byUser[userID]
	if !ok {
		return nil, domain.ErrNotFound
	}
	return s, nil
}

func (f *fakeDialogs) Save(_ context.Context, s *domain.DialogState) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.byUser[s.UserID] = s
	return nil
}

func (f *fakeDialogs) Delete(_ context.Context, userID int64) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.byUser, userID)
	return nil
}

// ---------------------------------------------------------------------------
// payments
// ---------------------------------------------------------------------------

type fakePayments struct {
	mu     sync.Mutex
	rows   []*domain.Payment
	nextID int64
	// err, when set, is returned by every method (error-wrapping tests).
	err error
}

func (f *fakePayments) Create(_ context.Context, p *domain.Payment) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.err != nil {
		return f.err
	}
	f.nextID++
	p.ID = f.nextID
	cp := *p
	f.rows = append(f.rows, &cp)
	return nil
}

func inRange(p, from, to domain.Period) bool {
	return !p.Before(from) && !to.Before(p)
}

func (f *fakePayments) List(_ context.Context, fl domain.PaymentFilter) ([]*domain.Payment, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.err != nil {
		return nil, f.err
	}
	var out []*domain.Payment
	for _, r := range f.rows {
		if r.UserID != fl.UserID || !inRange(r.Period, fl.From, fl.To) {
			continue
		}
		if fl.Kind != "" && r.Kind != fl.Kind {
			continue
		}
		cp := *r
		out = append(out, &cp)
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].PaidAt.Before(out[j].PaidAt) })
	return out, nil
}

func (f *fakePayments) HasRentForPeriod(_ context.Context, userID int64, p domain.Period) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.err != nil {
		return false, f.err
	}
	for _, r := range f.rows {
		if r.UserID == userID && r.Kind == domain.PaymentRent && r.Period == p {
			return true, nil
		}
	}
	return false, nil
}

// Totals aggregates like the SQL GROUP BY and the Postgres foldTotals do:
// one element per month and currency (amounts of different currencies are
// never added together), only for months that have at least one payment,
// ordered by period and then by currency code.
func (f *fakePayments) Totals(_ context.Context, userID int64, from, to domain.Period) ([]domain.MonthTotals, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.err != nil {
		return nil, f.err
	}
	type key struct {
		period   domain.Period
		currency domain.Currency
	}
	agg := map[key]*domain.MonthTotals{}
	for _, r := range f.rows {
		if r.UserID != userID || !inRange(r.Period, from, to) {
			continue
		}
		k := key{r.Period, r.Currency}
		mt, ok := agg[k]
		if !ok {
			mt = &domain.MonthTotals{Period: r.Period, ByCategory: map[string]int64{}, Currency: r.Currency}
			agg[k] = mt
		}
		switch r.Kind {
		case domain.PaymentRent:
			mt.Rent += r.Amount
		default:
			mt.Utilities += r.Amount
			mt.ByCategory[r.Category] += r.Amount
		}
		mt.Total = mt.Rent + mt.Utilities
	}
	out := make([]domain.MonthTotals, 0, len(agg))
	for _, mt := range agg {
		out = append(out, *mt)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Period != out[j].Period {
			return out[i].Period.Before(out[j].Period)
		}
		return out[i].Currency < out[j].Currency
	})
	return out, nil
}

func (f *fakePayments) Get(_ context.Context, userID, paymentID int64) (*domain.Payment, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.err != nil {
		return nil, f.err
	}
	for _, p := range f.rows {
		if p.ID == paymentID && p.UserID == userID {
			cp := *p
			return &cp, nil
		}
	}
	return nil, domain.ErrNotFound
}

func (f *fakePayments) Update(_ context.Context, p *domain.Payment) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.err != nil {
		return f.err
	}
	for _, q := range f.rows {
		if q.ID == p.ID && q.UserID == p.UserID {
			q.Period, q.PaidAt, q.Note = p.Period, p.PaidAt, p.Note
			return nil
		}
	}
	return domain.ErrNotFound
}

func (f *fakePayments) Delete(_ context.Context, userID, paymentID int64) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.err != nil {
		return f.err
	}
	for i, r := range f.rows {
		if r.ID == paymentID && r.UserID == userID {
			f.rows = append(f.rows[:i], f.rows[i+1:]...)
			return nil
		}
	}
	return domain.ErrNotFound
}

// ---------------------------------------------------------------------------
// meter readings
// ---------------------------------------------------------------------------

type fakeReadings struct {
	mu     sync.Mutex
	rows   []*domain.MeterReading
	nextID int64
}

func (f *fakeReadings) Create(_ context.Context, r *domain.MeterReading) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.nextID++
	r.ID = f.nextID
	cp := *r
	f.rows = append(f.rows, &cp)
	return nil
}

func (f *fakeReadings) ListByPeriod(_ context.Context, userID int64, p domain.Period) ([]*domain.MeterReading, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []*domain.MeterReading
	for _, r := range f.rows {
		if r.UserID == userID && r.Period == p {
			cp := *r
			out = append(out, &cp)
		}
	}
	return out, nil
}

func (f *fakeReadings) Latest(_ context.Context, userID int64, m domain.MeterType) (*domain.MeterReading, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var best *domain.MeterReading
	for _, r := range f.rows {
		if r.UserID != userID || r.Meter != m {
			continue
		}
		if best == nil || r.TakenAt.After(best.TakenAt) || (r.TakenAt.Equal(best.TakenAt) && r.ID > best.ID) {
			best = r
		}
	}
	if best == nil {
		return nil, domain.ErrNotFound
	}
	cp := *best
	return &cp, nil
}

func (f *fakeReadings) MarkSubmitted(_ context.Context, userID int64, p domain.Period, at time.Time, by int64) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, r := range f.rows {
		if r.UserID == userID && r.Period == p {
			t := at
			r.SubmittedAt, r.SubmittedBy = &t, by
		}
	}
	return nil
}

func (f *fakeReadings) HasSubmittedForPeriod(_ context.Context, userID int64, p domain.Period) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, r := range f.rows {
		if r.UserID == userID && r.Period == p && r.SubmittedAt != nil {
			return true, nil
		}
	}
	return false, nil
}

func (f *fakeReadings) History(_ context.Context, userID int64, m domain.MeterType, limit int) ([]*domain.MeterReading, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []*domain.MeterReading
	for _, r := range f.rows {
		if r.UserID == userID && r.Meter == m {
			cp := *r
			out = append(out, &cp)
		}
	}
	// Newest first: by period, then by insertion order.
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].Period != out[j].Period {
			return out[j].Period.Before(out[i].Period)
		}
		return out[i].ID > out[j].ID
	})
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

// ---------------------------------------------------------------------------
// reminder log
// ---------------------------------------------------------------------------

type fakeReminderLog struct {
	mu   sync.Mutex
	sent map[string]bool
}

func reminderKey(userID int64, kind domain.ReminderKind, p domain.Period, stage domain.ReminderStage) string {
	return fmt.Sprintf("%d|%s|%s|%s", userID, kind, p, stage)
}

func (f *fakeReminderLog) WasSent(_ context.Context, userID int64, kind domain.ReminderKind, p domain.Period, stage domain.ReminderStage) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.sent[reminderKey(userID, kind, p, stage)], nil
}

func (f *fakeReminderLog) MarkSent(_ context.Context, userID int64, kind domain.ReminderKind, p domain.Period, stage domain.ReminderStage) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.sent[reminderKey(userID, kind, p, stage)] = true
	return nil
}

// ---------------------------------------------------------------------------
// inverters
// ---------------------------------------------------------------------------

type fakeInverters struct {
	mu     sync.Mutex
	byID   map[int64]*domain.Inverter
	alerts map[int64]map[domain.EventType]bool
	nextID int64
	err    error
}

func (f *fakeInverters) Create(_ context.Context, inv *domain.Inverter) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.err != nil {
		return f.err
	}
	for _, e := range f.byID {
		if e.UserID == inv.UserID && e.Host == inv.Host && e.Port == inv.Port {
			return fmt.Errorf("unique violation inverters_user_host_port_idx")
		}
	}
	f.nextID++
	inv.ID = f.nextID
	cp := *inv
	f.byID[cp.ID] = &cp
	f.alerts[cp.ID] = domain.DefaultAlertSettings()
	return nil
}

func (f *fakeInverters) Update(_ context.Context, inv *domain.Inverter) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.err != nil {
		return f.err
	}
	if _, ok := f.byID[inv.ID]; !ok {
		return domain.ErrNotFound
	}
	cp := *inv
	f.byID[inv.ID] = &cp
	return nil
}

func (f *fakeInverters) Get(_ context.Context, id int64) (*domain.Inverter, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.err != nil {
		return nil, f.err
	}
	inv, ok := f.byID[id]
	if !ok {
		return nil, domain.ErrNotFound
	}
	cp := *inv
	return &cp, nil
}

func (f *fakeInverters) ListByUser(_ context.Context, userID int64) ([]*domain.Inverter, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.err != nil {
		return nil, f.err
	}
	var out []*domain.Inverter
	for _, inv := range f.byID {
		if inv.UserID == userID {
			cp := *inv
			out = append(out, &cp)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, nil
}

func (f *fakeInverters) ListEnabled(context.Context) ([]*domain.Inverter, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []*domain.Inverter
	for _, inv := range f.byID {
		if inv.Enabled {
			cp := *inv
			out = append(out, &cp)
		}
	}
	return out, nil
}

func (f *fakeInverters) Delete(_ context.Context, userID, inverterID int64) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	inv, ok := f.byID[inverterID]
	if !ok || inv.UserID != userID {
		return domain.ErrNotFound
	}
	delete(f.byID, inverterID)
	delete(f.alerts, inverterID)
	return nil
}

func (f *fakeInverters) TouchLastSeen(_ context.Context, inverterID int64, at time.Time) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if inv, ok := f.byID[inverterID]; ok {
		t := at
		inv.LastSeenAt = &t
	}
	return nil
}

func (f *fakeInverters) GetAlerts(_ context.Context, inverterID int64) (map[domain.EventType]bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := map[domain.EventType]bool{}
	for e, on := range f.alerts[inverterID] {
		out[e] = on
	}
	return out, nil
}

func (f *fakeInverters) SetAlert(_ context.Context, inverterID int64, e domain.EventType, enabled bool) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.alerts[inverterID] == nil {
		f.alerts[inverterID] = map[domain.EventType]bool{}
	}
	f.alerts[inverterID][e] = enabled
	return nil
}

func (f *fakeInverters) SetAlerts(_ context.Context, inverterID int64, m map[domain.EventType]bool) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.alerts[inverterID] == nil {
		f.alerts[inverterID] = map[domain.EventType]bool{}
	}
	for e, on := range m {
		f.alerts[inverterID][e] = on
	}
	return nil
}

// ---------------------------------------------------------------------------
// inverter state / events
// ---------------------------------------------------------------------------

type fakeInverterStates struct {
	mu        sync.Mutex
	byID      map[int64]*domain.InverterState
	telemetry []*domain.Telemetry
}

func (f *fakeInverterStates) Get(_ context.Context, inverterID int64) (*domain.InverterState, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	s, ok := f.byID[inverterID]
	if !ok {
		return nil, domain.ErrNotFound
	}
	return s, nil
}

func (f *fakeInverterStates) Save(_ context.Context, s *domain.InverterState) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.byID[s.InverterID] = s
	return nil
}

func (f *fakeInverterStates) SaveTelemetry(_ context.Context, _ int64, t *domain.Telemetry) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.telemetry = append(f.telemetry, t)
	return nil
}

func (f *fakeInverterStates) RollUpDay(context.Context, int64, time.Time, time.Time, time.Time) error {
	return nil
}

func (f *fakeInverterStates) Discharges(context.Context, int64, time.Time, int) ([]domain.BatterySample, error) {
	return nil, nil
}

func (f *fakeInverterStates) GridOutages(context.Context, int64, time.Time, time.Time, time.Time) ([]*domain.GridOutage, error) {
	return nil, nil
}

func (f *fakeInverterStates) Days(context.Context, int64, time.Time, time.Time) ([]*domain.InverterDay, error) {
	return nil, nil
}

type fakeInverterEvents struct {
	mu     sync.Mutex
	rows   []*domain.InverterEvent
	nextID int64
}

func (f *fakeInverterEvents) Create(_ context.Context, e *domain.InverterEvent) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.nextID++
	e.ID = f.nextID
	f.rows = append(f.rows, e)
	return nil
}

func (f *fakeInverterEvents) ListRecent(_ context.Context, inverterID int64, limit int) ([]*domain.InverterEvent, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []*domain.InverterEvent
	for i := len(f.rows) - 1; i >= 0 && (limit <= 0 || len(out) < limit); i-- {
		if f.rows[i].InverterID == inverterID {
			out = append(out, f.rows[i])
		}
	}
	return out, nil
}

// ---------------------------------------------------------------------------
// scanner / driver
// ---------------------------------------------------------------------------

// fakeScanner records Probe calls and answers from canned functions.
type fakeScanner struct {
	mu        sync.Mutex
	probeFn   func(host string, port int, proto domain.Protocol, serial uint32) (*domain.DiscoveredDevice, error)
	scanFn    func() ([]domain.DiscoveredDevice, error)
	probeArgs []string
}

func (f *fakeScanner) Scan(context.Context) ([]domain.DiscoveredDevice, error) {
	if f.scanFn == nil {
		return nil, nil
	}
	return f.scanFn()
}

// unreachableReason is the Error text the fake scanner uses for a host that
// does not answer (the real scanner's describe() wording).
const unreachableReason = "connection failed: connection refused"

// Probe answers from probeFn. Without one it mirrors the real scanner's
// contract for a host that does not answer: the failure is described in the
// device's Error field and the error return is nil, so the service cannot
// rely on domain.ErrDeviceUnreachable alone.
func (f *fakeScanner) Probe(_ context.Context, host string, port int, proto domain.Protocol, serial uint32) (*domain.DiscoveredDevice, error) {
	f.mu.Lock()
	f.probeArgs = append(f.probeArgs, fmt.Sprintf("%s:%d/%s/%d", host, port, proto, serial))
	f.mu.Unlock()
	if f.probeFn == nil {
		return &domain.DiscoveredDevice{Host: host, Port: port, Protocol: proto, LoggerSerial: serial, Error: unreachableReason}, nil
	}
	return f.probeFn(host, port, proto, serial)
}

// fakeDialer records the addresses the service checks for reachability and
// answers with err (nil = something listens there).
type fakeDialer struct {
	mu    sync.Mutex
	addrs []string
	err   error
}

func (d *fakeDialer) dial(_ context.Context, addr string) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.addrs = append(d.addrs, addr)
	return d.err
}

// fakeDriver returns canned info / telemetry and records Close.
type fakeDriver struct {
	info      *domain.DeviceInfo
	infoErr   error
	telemetry *domain.Telemetry
	readErr   error
	closed    bool
}

func (d *fakeDriver) Read(context.Context) (*domain.Telemetry, error) {
	if d.readErr != nil {
		return nil, d.readErr
	}
	return d.telemetry, nil
}

func (d *fakeDriver) Info(context.Context) (*domain.DeviceInfo, error) {
	if d.infoErr != nil {
		return nil, d.infoErr
	}
	return d.info, nil
}

func (d *fakeDriver) Close() error {
	d.closed = true
	return nil
}

// factoryFor returns a DriverFactory that always hands out d.
func factoryFor(d *fakeDriver) domain.DriverFactory {
	return func(context.Context, *domain.Inverter) (domain.Driver, error) { return d, nil }
}

// ---------------------------------------------------------------------------
// shared helpers
// ---------------------------------------------------------------------------

// kyiv loads the Europe/Kyiv zone (fails the test when tzdata is missing).
func kyiv(t testingT) *time.Location {
	t.Helper()
	loc, err := time.LoadLocation("Europe/Kyiv")
	if err != nil {
		t.Fatalf("load Europe/Kyiv: %v", err)
	}
	return loc
}

// at parses "2006-01-02 15:04" in loc.
func at(t testingT, loc *time.Location, s string) time.Time {
	t.Helper()
	v, err := time.ParseInLocation("2006-01-02 15:04", s, loc)
	if err != nil {
		t.Fatalf("parse %q: %v", s, err)
	}
	return v
}

// period builds a Period.
func period(y int, m time.Month) domain.Period { return domain.Period{Year: y, Month: m} }

// testingT is the subset of *testing.T used by the helpers.
type testingT interface {
	Helper()
	Fatalf(format string, args ...any)
}

// longAgo is the registration time of users seeded by seedUser: early enough
// that every period the tests look at counts as tracked (Rent.Applicable).
var longAgo = time.Date(2020, time.January, 1, 12, 0, 0, 0, time.UTC)

// seedUser inserts an onboarded user registered longAgo and returns it.
func seedUser(t testingT, repos *domain.Repositories, tz string) *domain.User {
	return seedUserRegistered(t, repos, tz, longAgo)
}

// seedUserRegistered inserts an onboarded user whose CreatedAt is registered.
func seedUserRegistered(t testingT, repos *domain.Repositories, tz string, registered time.Time) *domain.User {
	t.Helper()
	u := &domain.User{TelegramID: 100, ChatID: 100, Language: domain.LangUK, Timezone: tz, Onboarded: true, CreatedAt: registered,
		Role: domain.RoleSuperuser, Name: "Owner"}
	if err := repos.Users.Create(context.Background(), u); err != nil {
		t.Fatalf("seed user: %v", err)
	}
	return u
}

// seedRent records a rent payment for the period.
func seedRent(t testingT, repos *domain.Repositories, userID int64, p domain.Period, amount int64, cur domain.Currency, paidAt time.Time) *domain.Payment {
	t.Helper()
	pay := &domain.Payment{UserID: userID, Kind: domain.PaymentRent, Category: "rent", Amount: amount, Currency: cur, Period: p, PaidAt: paidAt, Source: domain.SourceManual}
	if err := repos.Payments.Create(context.Background(), pay); err != nil {
		t.Fatalf("seed rent: %v", err)
	}
	return pay
}

// seedBill records a utility payment for the period.
func seedBill(t testingT, repos *domain.Repositories, userID int64, p domain.Period, cat domain.UtilityCategory, amount int64, cur domain.Currency, paidAt time.Time) *domain.Payment {
	t.Helper()
	pay := &domain.Payment{UserID: userID, Kind: domain.PaymentUtility, Category: string(cat), Amount: amount, Currency: cur, Period: p, PaidAt: paidAt, Source: domain.SourceManual}
	if err := repos.Payments.Create(context.Background(), pay); err != nil {
		t.Fatalf("seed bill: %v", err)
	}
	return pay
}

func (*fakeInverterStates) VoltageBuckets(context.Context, int64, domain.VoltageQuery) ([]*domain.VoltageBucket, error) {
	return nil, nil
}
