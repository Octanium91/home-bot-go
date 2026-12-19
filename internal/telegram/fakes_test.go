package telegram

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"

	"github.com/Octanium91/home-bot-go/internal/aiusage"
	"github.com/Octanium91/home-bot-go/internal/config"
	"github.com/Octanium91/home-bot-go/internal/domain"
	"github.com/Octanium91/home-bot-go/internal/i18n"
	"github.com/Octanium91/home-bot-go/internal/service"
)

// --- in-memory repositories ---------------------------------------------------

// memDB backs the fake repositories used by the handler tests. Only the
// tables the core Telegram layer touches are implemented; the finance
// repositories stay nil.
type memDB struct {
	mu        sync.Mutex
	users     map[int64]*domain.User
	nextUser  int64
	locations map[int64]*domain.Location
	settings  map[int64]*domain.HomeSettings
	dialogs   map[int64]*domain.DialogState
	inverters map[int64]*domain.Inverter
	nextInv   int64
	alerts    map[int64]map[domain.EventType]bool
	// failDialogGet injects an error into DialogStates.Get.
	failDialogGet error
	// failUsers injects an error into Users.GetByTelegramID (Home.Admit).
	failUsers error
	// invites are the invitations (memInvites).
	invites    map[int64]*memInvite
	nextInvite int64
	// Finance tables (finance_fakes_test.go).
	payments    []*domain.Payment
	nextPayment int64
	readings    []*domain.MeterReading
	nextReading int64
	reminders   map[string]bool
	photos      map[int64]*domain.Photo
	nextPhoto   int64
	// aiUsage and aiPrices are the usage ledger (memAIUsage).
	aiUsage  []domain.AIUsage
	aiPrices map[string]domain.AIPrice
	// aiNotices are the limits the owner was told about (LimitNotice).
	aiNotices map[string]bool
	// clock is the time the photo rows see (RetryAt, UpdatedAt): the bot's.
	clock func() time.Time
	// rentCheckDelay makes Payments.HasRentForPeriod pause after its lookup
	// (outside the lock) so that races between the check and the insert of
	// Rent.MarkPaid can be provoked deterministically.
	rentCheckDelay time.Duration
}

func newMemDB() *memDB {
	return &memDB{
		users:     map[int64]*domain.User{},
		locations: map[int64]*domain.Location{},
		settings:  map[int64]*domain.HomeSettings{},
		dialogs:   map[int64]*domain.DialogState{},
		inverters: map[int64]*domain.Inverter{},
		alerts:    map[int64]map[domain.EventType]bool{},
		reminders: map[string]bool{},
		photos:    map[int64]*domain.Photo{},
		invites:   map[int64]*memInvite{},
	}
}

func (db *memDB) repos() *domain.Repositories {
	return &domain.Repositories{
		Users:         &memUsers{db},
		Locations:     &memLocations{db},
		HomeSettings:  &memSettings{db},
		DialogStates:  &memDialogs{db},
		Inverters:     &memInverters{db},
		Payments:      &memPayments{db},
		MeterReadings: &memMeterReadings{db},
		ReminderLog:   &memReminderLog{db},
		Photos:        &memPhotos{db},
		Invites:       &memInvites{db},
		AIUsage:       &memAIUsage{db},
	}
}

// memAIUsage implements domain.AIUsageRepository: rows are kept as added
// (List sums nothing, Summarize does).
type memAIUsage struct{ db *memDB }

func (m *memAIUsage) Add(_ context.Context, u domain.AIUsage) error {
	m.db.mu.Lock()
	defer m.db.mu.Unlock()
	m.db.aiUsage = append(m.db.aiUsage, u)
	return nil
}

func (m *memAIUsage) List(_ context.Context, homeID int64, from, to time.Time) ([]domain.AIUsage, error) {
	m.db.mu.Lock()
	defer m.db.mu.Unlock()
	var out []domain.AIUsage
	for _, u := range m.db.aiUsage {
		if u.HomeID == homeID && !u.Day.Before(from) && !u.Day.After(to) {
			out = append(out, u)
		}
	}
	return out, nil
}

func (m *memAIUsage) Prices(context.Context, int64) (map[string]domain.AIPrice, error) {
	m.db.mu.Lock()
	defer m.db.mu.Unlock()
	return maps.Clone(m.db.aiPrices), nil
}

func (m *memAIUsage) SetPrice(_ context.Context, _ int64, p domain.AIPrice) error {
	m.db.mu.Lock()
	defer m.db.mu.Unlock()
	if m.db.aiPrices == nil {
		m.db.aiPrices = map[string]domain.AIPrice{}
	}
	m.db.aiPrices[p.Model] = p
	return nil
}

func (m *memAIUsage) DeletePrice(_ context.Context, _ int64, model string) error {
	m.db.mu.Lock()
	defer m.db.mu.Unlock()
	delete(m.db.aiPrices, model)
	return nil
}

func (m *memAIUsage) Used(_ context.Context, homeID, actorID int64, day time.Time) (domain.AIUsed, error) {
	m.db.mu.Lock()
	defer m.db.mu.Unlock()
	var rows []domain.AIUsage
	for _, u := range m.db.aiUsage {
		if u.HomeID == homeID && !u.Day.Before(aiusage.MonthStart(day)) && !u.Day.After(day) {
			rows = append(rows, u)
		}
	}
	return aiusage.Used(rows, actorID, day), nil
}

func (m *memAIUsage) LimitNotice(_ context.Context, homeID int64, kind domain.AILimitKind, period time.Time) (bool, error) {
	m.db.mu.Lock()
	defer m.db.mu.Unlock()
	key := fmt.Sprint(homeID, kind, period.Format(time.DateOnly))
	if m.db.aiNotices[key] {
		return false, nil
	}
	if m.db.aiNotices == nil {
		m.db.aiNotices = map[string]bool{}
	}
	m.db.aiNotices[key] = true
	return true, nil
}

// aiRows returns the usage rows recorded.
func (tb *testBot) aiRows() []domain.AIUsage {
	tb.db.mu.Lock()
	defer tb.db.mu.Unlock()
	return slices.Clone(tb.db.aiUsage)
}

// now is the time the rows see: the bot's clock in the tests.
func (db *memDB) now() time.Time {
	if db.clock != nil {
		return db.clock()
	}
	return time.Now()
}

func copyUser(u *domain.User) *domain.User { c := *u; return &c }

type memUsers struct{ db *memDB }

func (r *memUsers) GetByTelegramID(_ context.Context, tid int64) (*domain.User, error) {
	r.db.mu.Lock()
	defer r.db.mu.Unlock()
	if r.db.failUsers != nil {
		return nil, r.db.failUsers
	}
	for _, u := range r.db.users {
		if u.TelegramID == tid {
			return copyUser(u), nil
		}
	}
	return nil, domain.ErrNotFound
}

func (r *memUsers) GetByID(_ context.Context, id int64) (*domain.User, error) {
	r.db.mu.Lock()
	defer r.db.mu.Unlock()
	if u, ok := r.db.users[id]; ok {
		return copyUser(u), nil
	}
	return nil, domain.ErrNotFound
}

func (r *memUsers) Create(_ context.Context, u *domain.User) error {
	r.db.mu.Lock()
	defer r.db.mu.Unlock()
	for _, e := range r.db.users {
		if e.TelegramID == u.TelegramID {
			return fmt.Errorf("telegram id taken: %w", domain.ErrValidation)
		}
	}
	if u.Role == "" {
		u.Role = domain.RoleSuperuser
	}
	if u.Timezone == "" {
		u.Timezone = "Europe/Kyiv"
	}
	u.Language = u.Lang()
	u.DigestHour = domain.DefaultDigestHour
	u.DigestParts = append([]domain.DigestPart(nil), domain.DefaultDigestParts...)
	u.EveningHour = domain.DefaultEveningHour
	u.EveningParts = append([]domain.DigestPart(nil), domain.DefaultEveningParts...)
	r.db.nextUser++
	u.ID = r.db.nextUser
	// Registered well before the fixed bot clock (newTestBot: 2026-03-10),
	// so every rent period the tests look at is tracked by the normal
	// registration-day rule (service.Rent.Applicable) rather than through
	// the clock-skew escape hatch a real time.Now() in the future of the bot
	// clock would take.
	u.CreatedAt = time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	r.db.users[u.ID] = copyUser(u)
	return nil
}

func (r *memUsers) ListHomes(context.Context) ([]*domain.User, error) {
	r.db.mu.Lock()
	defer r.db.mu.Unlock()
	var out []*domain.User
	for _, u := range r.db.users {
		if u.Role == domain.RoleSuperuser && u.Onboarded {
			out = append(out, copyUser(u))
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, nil
}

func (r *memUsers) HasSuperuser(context.Context) (bool, error) {
	r.db.mu.Lock()
	defer r.db.mu.Unlock()
	for _, u := range r.db.users {
		if u.Role == domain.RoleSuperuser {
			return true, nil
		}
	}
	return false, nil
}

func (r *memUsers) Members(_ context.Context, homeID int64, withRemoved bool) ([]*domain.User, error) {
	r.db.mu.Lock()
	defer r.db.mu.Unlock()
	var out []*domain.User
	for _, u := range r.db.users {
		if (u.ID == homeID || u.HomeID == homeID) && (withRemoved || u.RemovedAt.IsZero()) {
			out = append(out, copyUser(u))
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
func (r *memUsers) member(id int64, fn func(*domain.User)) error {
	r.db.mu.Lock()
	defer r.db.mu.Unlock()
	u, ok := r.db.users[id]
	if !ok || u.HomeID == 0 {
		return domain.ErrNotFound
	}
	fn(u)
	return nil
}

func (r *memUsers) SetProfile(_ context.Context, id, chatID int64, name, username string) error {
	r.db.mu.Lock()
	defer r.db.mu.Unlock()
	u, ok := r.db.users[id]
	if !ok {
		return domain.ErrNotFound
	}
	u.ChatID, u.Name, u.Username = chatID, name, username
	return nil
}

func (r *memUsers) SetRole(_ context.Context, id int64, role domain.Role) error {
	return r.member(id, func(u *domain.User) { u.Role = role })
}

func (r *memUsers) SetEvening(_ context.Context, id int64, on bool, hour int, parts []domain.DigestPart) error {
	r.db.mu.Lock()
	defer r.db.mu.Unlock()
	u, ok := r.db.users[id]
	if !ok {
		return domain.ErrNotFound
	}
	u.EveningEnabled, u.EveningHour, u.EveningParts = on, hour, parts
	return nil
}

func (r *memUsers) SetDigestStyle(_ context.Context, id int64, style domain.DigestStyle) error {
	r.db.mu.Lock()
	defer r.db.mu.Unlock()
	u, ok := r.db.users[id]
	if !ok {
		return domain.ErrNotFound
	}
	u.DigestStyle = style
	return nil
}

func (r *memUsers) SetNewsOff(_ context.Context, id int64, off bool) error {
	r.db.mu.Lock()
	defer r.db.mu.Unlock()
	u, ok := r.db.users[id]
	if !ok {
		return domain.ErrNotFound
	}
	u.NewsOff = off
	return nil
}

func (r *memUsers) SetDigest(_ context.Context, id int64, on bool, hour int, parts []domain.DigestPart) error {
	r.db.mu.Lock()
	defer r.db.mu.Unlock()
	u, ok := r.db.users[id]
	if !ok {
		return domain.ErrNotFound
	}
	u.DigestEnabled, u.DigestHour, u.DigestParts = on, hour, parts
	return nil
}

func (r *memUsers) SetAlerts(_ context.Context, id int64, level domain.AlertLevel, quiet bool) error {
	r.db.mu.Lock()
	defer r.db.mu.Unlock()
	for _, u := range r.db.users {
		if u.ID == id {
			u.Alerts, u.QuietNight = level, quiet
			return nil
		}
	}
	return domain.ErrNotFound
}

func (r *memUsers) SetBlocked(_ context.Context, id int64, blocked bool) error {
	return r.member(id, func(u *domain.User) { u.Blocked = blocked })
}

func (r *memUsers) Remove(_ context.Context, id int64, at time.Time) error {
	return r.member(id, func(u *domain.User) { u.RemovedAt, u.Blocked = at, false })
}

func (r *memUsers) Rejoin(_ context.Context, u *domain.User) error {
	r.db.mu.Lock()
	defer r.db.mu.Unlock()
	s, ok := r.db.users[u.ID]
	if !ok {
		return domain.ErrNotFound
	}
	s.Role, s.HomeID, s.InvitedBy, s.Name, s.Username = u.Role, u.HomeID, u.InvitedBy, u.Name, u.Username
	s.ChatID, s.Language, s.Timezone, s.Onboarded = u.ChatID, u.Language, u.Timezone, true
	s.Blocked, s.RemovedAt = false, time.Time{}
	return nil
}

// memInvite is a stored invitation with the hash of its token.
type memInvite struct {
	inv  domain.Invite
	hash string
}

type memInvites struct{ db *memDB }

func (r *memInvites) Create(_ context.Context, inv *domain.Invite, tokenHash []byte) error {
	r.db.mu.Lock()
	defer r.db.mu.Unlock()
	r.db.nextInvite++
	inv.ID, inv.CreatedAt = r.db.nextInvite, r.db.now()
	r.db.invites[inv.ID] = &memInvite{inv: *inv, hash: string(tokenHash)}
	return nil
}

func (r *memInvites) Redeem(_ context.Context, tokenHash []byte, now time.Time) (*domain.Invite, error) {
	r.db.mu.Lock()
	defer r.db.mu.Unlock()
	for _, m := range r.db.invites {
		if m.hash == string(tokenHash) && m.inv.UsedAt.IsZero() && m.inv.RevokedAt.IsZero() && m.inv.ExpiresAt.After(now) {
			m.inv.UsedAt = now
			inv := m.inv
			return &inv, nil
		}
	}
	return nil, domain.ErrNotFound
}

func (r *memInvites) SetUsedBy(_ context.Context, id, userID int64) error {
	r.db.mu.Lock()
	defer r.db.mu.Unlock()
	m, ok := r.db.invites[id]
	if !ok {
		return domain.ErrNotFound
	}
	m.inv.UsedBy = userID
	return nil
}

func (r *memInvites) Active(_ context.Context, homeID int64, now time.Time) ([]*domain.Invite, error) {
	r.db.mu.Lock()
	defer r.db.mu.Unlock()
	var out []*domain.Invite
	for _, m := range r.db.invites {
		if m.inv.HomeID == homeID && m.inv.UsedAt.IsZero() && m.inv.RevokedAt.IsZero() && m.inv.ExpiresAt.After(now) {
			inv := m.inv
			out = append(out, &inv)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID > out[j].ID })
	return out, nil
}

func (r *memInvites) Revoke(_ context.Context, homeID, id int64, now time.Time) error {
	r.db.mu.Lock()
	defer r.db.mu.Unlock()
	m, ok := r.db.invites[id]
	if !ok || m.inv.HomeID != homeID || !m.inv.UsedAt.IsZero() || !m.inv.RevokedAt.IsZero() {
		return domain.ErrNotFound
	}
	m.inv.RevokedAt = now
	return nil
}

func (r *memUsers) Update(_ context.Context, u *domain.User) error {
	r.db.mu.Lock()
	defer r.db.mu.Unlock()
	if _, ok := r.db.users[u.ID]; !ok {
		return domain.ErrNotFound
	}
	r.db.users[u.ID] = copyUser(u)
	return nil
}

func (r *memUsers) ListOnboarded(context.Context) ([]*domain.User, error) {
	r.db.mu.Lock()
	defer r.db.mu.Unlock()
	var out []*domain.User
	for _, u := range r.db.users {
		if u.Onboarded {
			out = append(out, copyUser(u))
		}
	}
	return out, nil
}

func (r *memUsers) DeleteAllData(_ context.Context, id int64) error {
	r.db.mu.Lock()
	defer r.db.mu.Unlock()
	if _, ok := r.db.users[id]; !ok {
		return domain.ErrNotFound
	}
	delete(r.db.users, id)
	delete(r.db.locations, id)
	delete(r.db.settings, id)
	delete(r.db.dialogs, id)
	// ON DELETE CASCADE: the members of the home and its invitations.
	for mid, m := range r.db.users {
		if m.HomeID == id {
			delete(r.db.users, mid)
			delete(r.db.dialogs, mid)
		}
	}
	for iid, inv := range r.db.invites {
		if inv.inv.HomeID == id {
			delete(r.db.invites, iid)
		}
	}
	for iid, inv := range r.db.inverters {
		if inv.UserID == id {
			delete(r.db.inverters, iid)
			delete(r.db.alerts, iid)
		}
	}
	return nil
}

type memLocations struct{ db *memDB }

func (r *memLocations) Get(_ context.Context, uid int64) (*domain.Location, error) {
	r.db.mu.Lock()
	defer r.db.mu.Unlock()
	if l, ok := r.db.locations[uid]; ok {
		c := *l
		return &c, nil
	}
	return nil, domain.ErrNotFound
}

func (r *memLocations) Upsert(_ context.Context, l *domain.Location) error {
	r.db.mu.Lock()
	defer r.db.mu.Unlock()
	c := *l
	r.db.locations[l.UserID] = &c
	return nil
}

type memSettings struct{ db *memDB }

func (r *memSettings) Get(_ context.Context, uid int64) (*domain.HomeSettings, error) {
	r.db.mu.Lock()
	defer r.db.mu.Unlock()
	if s, ok := r.db.settings[uid]; ok {
		c := *s
		return &c, nil
	}
	return nil, domain.ErrNotFound
}

func (r *memSettings) Upsert(_ context.Context, s *domain.HomeSettings) error {
	r.db.mu.Lock()
	defer r.db.mu.Unlock()
	c := *s
	r.db.settings[s.UserID] = &c
	return nil
}

type memDialogs struct{ db *memDB }

func (r *memDialogs) Get(_ context.Context, uid int64) (*domain.DialogState, error) {
	r.db.mu.Lock()
	defer r.db.mu.Unlock()
	if r.db.failDialogGet != nil {
		return nil, r.db.failDialogGet
	}
	s, ok := r.db.dialogs[uid]
	if !ok {
		return nil, domain.ErrNotFound
	}
	c := *s
	c.Data = make(map[string]any, len(s.Data))
	for k, v := range s.Data {
		c.Data[k] = v
	}
	return &c, nil
}

func (r *memDialogs) Save(_ context.Context, s *domain.DialogState) error {
	r.db.mu.Lock()
	defer r.db.mu.Unlock()
	c := *s
	c.Data = make(map[string]any, len(s.Data))
	for k, v := range s.Data {
		c.Data[k] = v
	}
	r.db.dialogs[s.UserID] = &c
	return nil
}

func (r *memDialogs) Delete(_ context.Context, uid int64) error {
	r.db.mu.Lock()
	defer r.db.mu.Unlock()
	delete(r.db.dialogs, uid)
	return nil
}

type memInverters struct{ db *memDB }

func copyInv(i *domain.Inverter) *domain.Inverter { c := *i; return &c }

func (r *memInverters) Create(_ context.Context, inv *domain.Inverter) error {
	r.db.mu.Lock()
	defer r.db.mu.Unlock()
	r.db.nextInv++
	inv.ID = r.db.nextInv
	r.db.inverters[inv.ID] = copyInv(inv)
	r.db.alerts[inv.ID] = domain.DefaultAlertSettings()
	return nil
}

func (r *memInverters) Update(_ context.Context, inv *domain.Inverter) error {
	r.db.mu.Lock()
	defer r.db.mu.Unlock()
	if _, ok := r.db.inverters[inv.ID]; !ok {
		return domain.ErrNotFound
	}
	r.db.inverters[inv.ID] = copyInv(inv)
	return nil
}

func (r *memInverters) Get(_ context.Context, id int64) (*domain.Inverter, error) {
	r.db.mu.Lock()
	defer r.db.mu.Unlock()
	if inv, ok := r.db.inverters[id]; ok {
		return copyInv(inv), nil
	}
	return nil, domain.ErrNotFound
}

func (r *memInverters) ListByUser(_ context.Context, uid int64) ([]*domain.Inverter, error) {
	r.db.mu.Lock()
	defer r.db.mu.Unlock()
	var out []*domain.Inverter
	for id := int64(1); id <= r.db.nextInv; id++ {
		if inv, ok := r.db.inverters[id]; ok && inv.UserID == uid {
			out = append(out, copyInv(inv))
		}
	}
	return out, nil
}

func (r *memInverters) ListEnabled(context.Context) ([]*domain.Inverter, error) {
	r.db.mu.Lock()
	defer r.db.mu.Unlock()
	var out []*domain.Inverter
	for _, inv := range r.db.inverters {
		if inv.Enabled {
			out = append(out, copyInv(inv))
		}
	}
	return out, nil
}

func (r *memInverters) Delete(_ context.Context, uid, id int64) error {
	r.db.mu.Lock()
	defer r.db.mu.Unlock()
	inv, ok := r.db.inverters[id]
	if !ok || inv.UserID != uid {
		return domain.ErrNotFound
	}
	delete(r.db.inverters, id)
	delete(r.db.alerts, id)
	return nil
}

func (r *memInverters) TouchLastSeen(_ context.Context, id int64, at time.Time) error {
	r.db.mu.Lock()
	defer r.db.mu.Unlock()
	if inv, ok := r.db.inverters[id]; ok {
		inv.LastSeenAt = &at
		return nil
	}
	return domain.ErrNotFound
}

func (r *memInverters) GetAlerts(_ context.Context, id int64) (map[domain.EventType]bool, error) {
	r.db.mu.Lock()
	defer r.db.mu.Unlock()
	out := domain.DefaultAlertSettings()
	for e, on := range r.db.alerts[id] {
		out[e] = on
	}
	return out, nil
}

func (r *memInverters) SetAlert(_ context.Context, id int64, e domain.EventType, on bool) error {
	r.db.mu.Lock()
	defer r.db.mu.Unlock()
	if _, ok := r.db.alerts[id]; !ok {
		r.db.alerts[id] = domain.DefaultAlertSettings()
	}
	r.db.alerts[id][e] = on
	return nil
}

func (r *memInverters) SetAlerts(_ context.Context, id int64, m map[domain.EventType]bool) error {
	for e, on := range m {
		if err := r.SetAlert(context.Background(), id, e, on); err != nil {
			return err
		}
	}
	return nil
}

// --- fake Telegram API --------------------------------------------------------

// sentMessage records one SendMessage / EditMessageText call.
type sentMessage struct {
	chatID    int64
	messageID int
	text      string
	markup    models.ReplyMarkup
	edit      bool
	// replyTo is the message a sent message answers (0: none).
	replyTo int
	// parseMode is the parse mode of the text ("" plain).
	parseMode models.ParseMode
}

// inlineData returns every callback_data of the message's inline keyboard.
func (m sentMessage) inlineData() []string {
	kb, ok := m.markup.(*models.InlineKeyboardMarkup)
	if !ok || kb == nil {
		return nil
	}
	var out []string
	for _, r := range kb.InlineKeyboard {
		for _, b := range r {
			out = append(out, b.CallbackData)
		}
	}
	return out
}

func (m sentMessage) hasButton(data string) bool {
	for _, d := range m.inlineData() {
		if d == data {
			return true
		}
	}
	return false
}

// fakeAPI is an in-memory implementation of the api interface.
type fakeAPI struct {
	mu       sync.Mutex
	msgs     []sentMessage
	nextID   int
	answers  []string
	commands []*bot.SetMyCommandsParams
	// drops lists the chat menus deleted, each with the index of the last
	// published list before it.
	drops   []commandDrop
	markups []sentMessage
	// sendErr and getMeErr, when set, make SendMessage and GetMe fail (link
	// tests); sendAttempts counts SendMessage calls, failed ones included.
	sendErr      error
	getMeErr     error
	sendAttempts int
	// nextSendErrs fail the next SendMessage calls, one each, before sendErr.
	nextSendErrs []error
	// editErr, when set, makes EditMessageText fail; nextEditErrs fail the
	// next calls, one each, before it.
	editErr      error
	nextEditErrs []error
	// deleted lists the ids of the deleted messages.
	deleted []int
	// docs are the files sent.
	docs []sentDocument
}

// sentDocument is a file the bot sent.
type sentDocument struct {
	chat     int64
	filename string
	data     string
	caption  string
}

func (f *fakeAPI) SendDocument(_ context.Context, p *bot.SendDocumentParams) (*models.Message, error) {
	up, ok := p.Document.(*models.InputFileUpload)
	if !ok {
		return nil, errors.New("fake api: not an upload")
	}
	data, err := io.ReadAll(up.Data)
	if err != nil {
		return nil, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.docs = append(f.docs, sentDocument{chat: p.ChatID.(int64), filename: up.Filename, data: string(data), caption: p.Caption})
	f.nextID++
	return &models.Message{ID: f.nextID}, nil
}

func (f *fakeAPI) sentDocs() []sentDocument {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]sentDocument(nil), f.docs...)
}

func newFakeAPI() *fakeAPI { return &fakeAPI{nextID: 100} }

// commandDrop is one deleted chat menu.
type commandDrop struct {
	chat  int64
	after int
}

// fail sets the errors of SendMessage and GetMe (nil restores success).
func (f *fakeAPI) fail(send, getMe error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.sendErr, f.getMeErr = send, getMe
}

// failNext makes the next SendMessage calls fail with errs, one each (nil:
// that call succeeds).
func (f *fakeAPI) failNext(errs ...error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.nextSendErrs = append(f.nextSendErrs, errs...)
}

func (f *fakeAPI) SendMessage(_ context.Context, p *bot.SendMessageParams) (*models.Message, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.sendAttempts++
	if len(f.nextSendErrs) > 0 {
		err := f.nextSendErrs[0]
		f.nextSendErrs = f.nextSendErrs[1:]
		if err != nil {
			return nil, err
		}
	} else if f.sendErr != nil {
		return nil, f.sendErr
	}
	f.nextID++
	chat, _ := p.ChatID.(int64)
	m := sentMessage{chatID: chat, messageID: f.nextID, text: p.Text, markup: p.ReplyMarkup}
	if p.ReplyParameters != nil {
		m.replyTo = p.ReplyParameters.MessageID
	}
	f.msgs = append(f.msgs, m)
	return &models.Message{ID: f.nextID, Chat: models.Chat{ID: chat}, Text: p.Text}, nil
}

func (f *fakeAPI) DeleteMessage(_ context.Context, p *bot.DeleteMessageParams) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.deleted = append(f.deleted, p.MessageID)
	return true, nil
}

// failEdits sets the error of EditMessageText (nil restores success).
func (f *fakeAPI) failEdits(err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.editErr = err
}

func (f *fakeAPI) EditMessageText(_ context.Context, p *bot.EditMessageTextParams) (*models.Message, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.nextEditErrs) > 0 {
		err := f.nextEditErrs[0]
		f.nextEditErrs = f.nextEditErrs[1:]
		return nil, err
	}
	if f.editErr != nil {
		return nil, f.editErr
	}
	chat, _ := p.ChatID.(int64)
	f.msgs = append(f.msgs, sentMessage{chatID: chat, messageID: p.MessageID, text: p.Text, markup: p.ReplyMarkup, edit: true, parseMode: p.ParseMode})
	return &models.Message{ID: p.MessageID, Chat: models.Chat{ID: chat}, Text: p.Text}, nil
}

func (f *fakeAPI) EditMessageReplyMarkup(_ context.Context, p *bot.EditMessageReplyMarkupParams) (*models.Message, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	chat, _ := p.ChatID.(int64)
	f.markups = append(f.markups, sentMessage{chatID: chat, messageID: p.MessageID, markup: p.ReplyMarkup, edit: true})
	return &models.Message{ID: p.MessageID}, nil
}

func (f *fakeAPI) AnswerCallbackQuery(_ context.Context, p *bot.AnswerCallbackQueryParams) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.answers = append(f.answers, p.Text)
	return true, nil
}

func (f *fakeAPI) SendChatAction(context.Context, *bot.SendChatActionParams) (bool, error) {
	return true, nil
}

func (f *fakeAPI) SetMyCommands(_ context.Context, p *bot.SetMyCommandsParams) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.commands = append(f.commands, p)
	return true, nil
}

func (f *fakeAPI) DeleteMyCommands(_ context.Context, p *bot.DeleteMyCommandsParams) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if s, ok := p.Scope.(*models.BotCommandScopeChat); ok {
		chat, _ := s.ChatID.(int64)
		f.drops = append(f.drops, commandDrop{chat: chat, after: len(f.commands) - 1})
	}
	return true, nil
}

// chatCommands returns the command menu last published for chat (nil when it
// was dropped since, or never set).
func (f *fakeAPI) chatCommands(chat int64) []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var (
		last   []string
		lastAt = -1
	)
	for i, p := range f.commands {
		if s, ok := p.Scope.(*models.BotCommandScopeChat); ok {
			if id, _ := s.ChatID.(int64); id == chat {
				last, lastAt = nil, i
				for _, c := range p.Commands {
					last = append(last, c.Command)
				}
			}
		}
	}
	for _, d := range f.drops {
		if d.chat == chat && d.after >= lastAt {
			return nil
		}
	}
	return last
}

func (f *fakeAPI) GetFile(context.Context, *bot.GetFileParams) (*models.File, error) {
	return nil, errors.New("fake: no files")
}

func (f *fakeAPI) FileDownloadLink(*models.File) string { return "" }

func (f *fakeAPI) GetMe(context.Context) (*models.BotFullInfo, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.getMeErr != nil {
		return nil, f.getMeErr
	}
	return &models.BotFullInfo{ID: 1, Username: "home_test_bot"}, nil
}

func (f *fakeAPI) Start(ctx context.Context) { <-ctx.Done() }

// last returns the most recent sent or edited message.
func (f *fakeAPI) last() sentMessage {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.msgs) == 0 {
		return sentMessage{}
	}
	return f.msgs[len(f.msgs)-1]
}

// all returns a copy of every sent / edited message.
func (f *fakeAPI) all() []sentMessage {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]sentMessage(nil), f.msgs...)
}

// find returns the newest message whose text contains substr.
func (f *fakeAPI) find(substr string) (sentMessage, bool) {
	msgs := f.all()
	for i := len(msgs) - 1; i >= 0; i-- {
		if strings.Contains(msgs[i].text, substr) {
			return msgs[i], true
		}
	}
	return sentMessage{}, false
}

// reset forgets recorded messages (not the id counter).
func (f *fakeAPI) reset() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.msgs = nil
	f.answers = nil
	f.markups = nil
}

// --- fake scanner / monitor ---------------------------------------------------

// fakeScanner implements domain.Scanner with canned results.
type fakeScanner struct {
	mu      sync.Mutex
	devices []domain.DiscoveredDevice
	err     error
	// probe is called by Probe when set; otherwise the request is echoed
	// back as an identified device with probeInfo.
	probe     func(host string, port int, proto domain.Protocol, serial uint32) (*domain.DiscoveredDevice, error)
	probeInfo *domain.DeviceInfo
	scans     atomic.Int32
	// delay makes Scan block so "still scanning" can be tested.
	delay time.Duration
}

func (s *fakeScanner) Scan(ctx context.Context) ([]domain.DiscoveredDevice, error) {
	s.scans.Add(1)
	if s.delay > 0 {
		select {
		case <-time.After(s.delay):
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]domain.DiscoveredDevice(nil), s.devices...), s.err
}

func (s *fakeScanner) Probe(_ context.Context, host string, port int, proto domain.Protocol, serial uint32) (*domain.DiscoveredDevice, error) {
	if s.probe != nil {
		return s.probe(host, port, proto, serial)
	}
	d := &domain.DiscoveredDevice{Host: host, Port: port, Protocol: proto, LoggerSerial: serial}
	if s.probeInfo != nil {
		info := *s.probeInfo
		d.Info = &info
	}
	return d, nil
}

// fakeMonitor implements the Monitor interface.
type fakeMonitor struct {
	mu         sync.Mutex
	reloads    atomic.Int32
	states     map[int64]*domain.InverterState
	refreshErr error
	// batteryKWh is what BatteryKWh answers per inverter (none: not known).
	batteryKWh map[int64]float64
}

func (m *fakeMonitor) Reload(context.Context) error { m.reloads.Add(1); return nil }

func (m *fakeMonitor) BatteryKWh(_ context.Context, id int64) (float64, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	kwh, ok := m.batteryKWh[id]
	return kwh, ok
}

func (m *fakeMonitor) State(id int64) (*domain.InverterState, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	st, ok := m.states[id]
	return st, ok
}

func (m *fakeMonitor) Refresh(_ context.Context, id int64) (*domain.Telemetry, error) {
	if m.refreshErr != nil {
		return nil, m.refreshErr
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if st, ok := m.states[id]; ok && st.Last != nil {
		return st.Last, nil
	}
	return nil, fmt.Errorf("refresh %d: %w", id, domain.ErrNotFound)
}

// --- test harness -------------------------------------------------------------

// testBot bundles a Bot wired to fakes.
type testBot struct {
	*Bot
	api     *fakeAPI
	db      *memDB
	scanner *fakeScanner
	mon     *fakeMonitor
	// counters for synthetic updates
	nextMsg int
}

// newTestBot builds a Bot with in-memory repositories and a fake API.
func newTestBot(t *testing.T) *testBot {
	t.Helper()
	tr, err := i18n.New()
	if err != nil {
		t.Fatalf("i18n.New: %v", err)
	}
	db := newMemDB()
	repos := db.repos()
	scanner := &fakeScanner{}
	mon := &fakeMonitor{states: map[int64]*domain.InverterState{}}
	cfg := &config.Config{TelegramToken: "test-token", DefaultTimezone: "Europe/Kyiv"}
	meters := service.NewMeters(repos)
	deps := Deps{
		Repos:      repos,
		Translator: tr,
		Home:       service.NewHome(repos, cfg.DefaultTimezone),
		Rent:       service.NewRent(repos),
		Meters:     meters,
		Photos:     service.NewPhotos(repos, meters, service.NewBills(repos)),
		Bills:      service.NewBills(repos),
		Reports:    service.NewReports(repos),
		Inverters:  service.NewInverters(repos, scanner, nil),
		Monitor:    mon,
	}
	api := newFakeAPI()
	b := newBot(cfg, deps, api)
	b.now = func() time.Time { return time.Date(2026, 3, 10, 12, 0, 0, 0, time.UTC) }
	db.clock = func() time.Time { return b.now() }
	return &testBot{Bot: b, api: api, db: db, scanner: scanner, mon: mon}
}

// Telegram ids used by the tests.
const (
	tgUser int64 = 4242
	tgChat int64 = 4242
)

// text delivers a text message (or command) from the test user.
func (tb *testBot) text(t *testing.T, text string) {
	t.Helper()
	tb.nextMsg++
	tb.handleUpdate(context.Background(), &models.Update{Message: &models.Message{
		ID:   tb.nextMsg,
		From: &models.User{ID: tgUser, LanguageCode: "en"},
		Chat: models.Chat{ID: tgChat},
		Text: text,
	}})
}

// press delivers a callback query on message msgID.
func (tb *testBot) press(t *testing.T, msgID int, data string) {
	t.Helper()
	tb.nextMsg++
	tb.handleUpdate(context.Background(), &models.Update{CallbackQuery: &models.CallbackQuery{
		ID:   fmt.Sprintf("cb%d", tb.nextMsg),
		From: models.User{ID: tgUser, LanguageCode: "en"},
		Data: data,
		Message: models.MaybeInaccessibleMessage{
			Type:    models.MaybeInaccessibleMessageTypeMessage,
			Message: &models.Message{ID: msgID, Chat: models.Chat{ID: tgChat}},
		},
	}})
}

// user returns the stored user row of the test account.
func (tb *testBot) user(t *testing.T) *domain.User {
	t.Helper()
	u, err := tb.db.repos().Users.GetByTelegramID(context.Background(), tgUser)
	if err != nil {
		t.Fatalf("user not registered: %v", err)
	}
	return u
}

// state returns the current dialogue state of the test user ("" when idle).
func (tb *testBot) state(t *testing.T) string {
	t.Helper()
	u := tb.user(t)
	tb.db.mu.Lock()
	defer tb.db.mu.Unlock()
	if s, ok := tb.db.dialogs[u.ID]; ok {
		return s.State
	}
	return ""
}

// waitFor polls cond for up to two seconds.
func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

// expectLast asserts that the newest message contains substr.
func (tb *testBot) expectLast(t *testing.T, substr string) sentMessage {
	t.Helper()
	m := tb.api.last()
	if !strings.Contains(m.text, substr) {
		t.Fatalf("last message = %q, want it to contain %q", m.text, substr)
	}
	return m
}

// sampleDevice is an identified Modbus TCP inverter.
func sampleDevice() domain.DiscoveredDevice {
	return domain.DiscoveredDevice{
		Host: "192.168.1.10", Port: 502, Protocol: domain.ProtocolModbusTCP,
		Info: &domain.DeviceInfo{Serial: "2306012345", Model: "Deye SUN-6K-SG04LP1", RatedPowerW: 6000,
			Protocol: domain.ProtocolModbusTCP, Host: "192.168.1.10", Port: 502},
	}
}
