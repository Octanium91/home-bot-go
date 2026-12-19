package postgres

// Integration tests. They need a real PostgreSQL reachable through
// TEST_DATABASE_URL, e.g.
//
//	TEST_DATABASE_URL=postgres://homebot:homebot@localhost:5432/homebot?sslmode=disable go test ./internal/repository/postgres/
//
// Every test creates its own throw-away schema, points the pool's search_path
// at it, runs the embedded migrations and drops the schema on cleanup, so the
// tests can run in parallel against a shared database and leave nothing
// behind. Without the variable they are skipped.

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"math"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/pressly/goose/v3"

	"github.com/Octanium91/home-bot-go/internal/domain"
	"github.com/Octanium91/home-bot-go/migrations"
)

// testDB is a migrated scratch schema plus the repositories bound to it.
type testDB struct {
	ctx   context.Context
	pool  *pgxpool.Pool
	repos *domain.Repositories
}

// testDSN returns TEST_DATABASE_URL or skips the test.
func testDSN(t *testing.T) string {
	t.Helper()
	dsn := os.Getenv("TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("TEST_DATABASE_URL is not set; skipping PostgreSQL integration test")
	}
	return dsn
}

// newTestDB creates a random schema, migrates it and returns repositories
// whose connections default to that schema.
func newTestDB(t *testing.T) *testDB {
	t.Helper()
	ctx, pool := newTestPool(t)
	if err := Migrate(ctx, pool); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	return &testDB{ctx: ctx, pool: pool, repos: NewRepositories(pool)}
}

// newTestPool creates a random empty schema and a pool whose connections
// default to it; the schema is dropped on cleanup.
func newTestPool(t *testing.T) (context.Context, *pgxpool.Pool) {
	t.Helper()
	dsn := testDSN(t)
	ctx := context.Background()

	var b [6]byte
	if _, err := rand.Read(b[:]); err != nil {
		t.Fatalf("random schema name: %v", err)
	}
	schema := "test_" + hex.EncodeToString(b[:])
	ident := pgx.Identifier{schema}.Sanitize()

	admin, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatalf("connect admin: %v", err)
	}
	if _, err := admin.Exec(ctx, "CREATE SCHEMA "+ident); err != nil {
		t.Fatalf("create schema: %v", err)
	}
	// Registered first, so it runs last (after the pool is closed).
	t.Cleanup(func() {
		if _, err := admin.Exec(ctx, "DROP SCHEMA "+ident+" CASCADE"); err != nil {
			t.Errorf("drop schema %s: %v", schema, err)
		}
		_ = admin.Close(ctx)
	})

	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatalf("parse dsn: %v", err)
	}
	if cfg.ConnConfig.RuntimeParams == nil {
		cfg.ConnConfig.RuntimeParams = map[string]string{}
	}
	cfg.ConnConfig.RuntimeParams["search_path"] = schema
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatalf("create pool: %v", err)
	}
	t.Cleanup(pool.Close)
	return ctx, pool
}

// newUser creates a superuser (a home of their own) with the given
// Telegram id.
func (db *testDB) newUser(t *testing.T, telegramID int64) *domain.User {
	t.Helper()
	u := &domain.User{TelegramID: telegramID, ChatID: telegramID, Language: domain.LangUK, Timezone: "Europe/Kyiv"}
	if err := db.repos.Users.Create(db.ctx, u); err != nil {
		t.Fatalf("create user: %v", err)
	}
	return u
}

// newInverter creates an enabled Modbus TCP inverter for the user.
func (db *testDB) newInverter(t *testing.T, userID int64, host string) *domain.Inverter {
	t.Helper()
	inv := &domain.Inverter{UserID: userID, Host: host, Protocol: domain.ProtocolModbusTCP, Enabled: true}
	if err := db.repos.Inverters.Create(db.ctx, inv); err != nil {
		t.Fatalf("create inverter: %v", err)
	}
	return inv
}

// count returns SELECT count(*) FROM table WHERE where.
func (db *testDB) count(t *testing.T, table, where string, args ...any) int64 {
	t.Helper()
	var n int64
	if err := db.pool.QueryRow(db.ctx, "SELECT count(*) FROM "+table+" WHERE "+where, args...).Scan(&n); err != nil {
		t.Fatalf("count %s: %v", table, err)
	}
	return n
}

func mustNoErr(t *testing.T, what string, err error) {
	t.Helper()
	if err != nil {
		t.Fatalf("%s: %v", what, err)
	}
}

func mustErrIs(t *testing.T, what string, err, want error) {
	t.Helper()
	if !errors.Is(err, want) {
		t.Fatalf("%s: got %v, want %v", what, err, want)
	}
}

// micro truncates to PostgreSQL's timestamp precision.
func micro(t time.Time) time.Time { return t.Truncate(time.Microsecond) }

func period(year int, month time.Month) domain.Period {
	return domain.Period{Year: year, Month: month}
}

func TestConnectIntegration(t *testing.T) {
	dsn := testDSN(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	pool, err := Connect(ctx, dsn)
	mustNoErr(t, "connect", err)
	defer pool.Close()
	mustNoErr(t, "ping", pool.Ping(ctx))

	// Check: once, and an error for a database that does not answer.
	mustNoErr(t, "check", Check(ctx, dsn))
	if err := Check(ctx, "postgres://homebot:x@127.0.0.1:1/homebot?sslmode=disable&connect_timeout=2"); err == nil {
		t.Error("Check of a closed port passed")
	}
	if err := Check(ctx, "postgres://homebot:x@[::1"); err == nil || strings.Contains(err.Error(), ":x@") {
		t.Errorf("Check of nonsense = %v", err)
	}
}

func TestMigrateIsIdempotent(t *testing.T) {
	db := newTestDB(t)
	mustNoErr(t, "second migrate", Migrate(db.ctx, db.pool))
	if n := db.count(t, "goose_db_version", "version_id > 0"); n < 1 {
		t.Errorf("goose_db_version rows = %d, want >= 1", n)
	}
}

func TestUsers(t *testing.T) {
	db := newTestDB(t)
	ctx, users := db.ctx, db.repos.Users
	// The field-specific updates are not (yet) part of domain.UserRepository.
	pgUsers := users.(*Users)

	u := &domain.User{TelegramID: 1001, ChatID: 1001, Name: "Ann", Username: "ann"}
	mustNoErr(t, "create", users.Create(ctx, u))
	if u.ID == 0 || u.CreatedAt.IsZero() || u.UpdatedAt.IsZero() {
		t.Fatalf("ids / timestamps not set: %+v", u)
	}
	if u.Language != domain.LangEN || u.Timezone != defaultTimezone || u.Onboarded || u.Role != domain.RoleSuperuser {
		t.Errorf("defaults not applied: %+v", u)
	}
	mustErrIs(t, "a known telegram id", users.Create(ctx, &domain.User{TelegramID: 1001, ChatID: 1}), domain.ErrValidation)

	got, err := users.GetByTelegramID(ctx, 1001)
	mustNoErr(t, "get by telegram id", err)
	if got.ID != u.ID || got.ChatID != 1001 || got.Language != domain.LangEN || got.Name != "Ann" || got.Username != "ann" ||
		got.Role != domain.RoleSuperuser || got.HomeID != 0 || got.Blocked || !got.RemovedAt.IsZero() {
		t.Errorf("GetByTelegramID = %+v", got)
	}
	got, err = users.GetByID(ctx, u.ID)
	mustNoErr(t, "get by id", err)
	if got.TelegramID != 1001 {
		t.Errorf("GetByID = %+v", got)
	}

	// The profile refresh changes the chat and the names only.
	mustNoErr(t, "set profile", users.SetProfile(ctx, u.ID, 2002, "Anna", "anna"))
	again, err := users.GetByID(ctx, u.ID)
	mustNoErr(t, "get after profile", err)
	if again.ChatID != 2002 || again.Name != "Anna" || again.Username != "anna" || again.Language != domain.LangEN || again.Onboarded {
		t.Errorf("profile refresh = %+v", again)
	}

	again.Language, again.Timezone, again.Onboarded = domain.LangUK, "Europe/Warsaw", true
	mustNoErr(t, "update", users.Update(ctx, again))
	got, err = users.GetByID(ctx, u.ID)
	mustNoErr(t, "get after update", err)
	if got.Language != domain.LangUK || got.Timezone != "Europe/Warsaw" || !got.Onboarded || got.ChatID != 2002 {
		t.Errorf("Update not persisted: %+v", got)
	}

	// A concurrent handler writing back a snapshot taken before the wizard
	// finished must not revert the flag: onboarded only ever moves to true,
	// and the caller's struct is refreshed with the stored value.
	stale := &domain.User{ID: u.ID, ChatID: 2002, Language: domain.LangRU, Timezone: "Europe/Warsaw", Onboarded: false}
	mustNoErr(t, "update from stale snapshot", users.Update(ctx, stale))
	got, err = users.GetByID(ctx, u.ID)
	mustNoErr(t, "get after stale update", err)
	if !got.Onboarded || got.Language != domain.LangRU {
		t.Errorf("stale Update reverted onboarded or dropped the language: %+v", got)
	}
	if !stale.Onboarded {
		t.Error("Update did not refresh u.Onboarded from the row")
	}

	// Field-specific updates touch only their own column.
	mustNoErr(t, "set language", pgUsers.SetLanguage(ctx, u.ID, domain.LangEN))
	mustNoErr(t, "set timezone", pgUsers.SetTimezone(ctx, u.ID, "UTC"))
	got, err = users.GetByID(ctx, u.ID)
	mustNoErr(t, "get after field updates", err)
	if got.Language != domain.LangEN || got.Timezone != "UTC" || !got.Onboarded || got.ChatID != 2002 {
		t.Errorf("field-specific updates = %+v", got)
	}
	mustErrIs(t, "set invalid language", pgUsers.SetLanguage(ctx, u.ID, domain.Language("xx")), domain.ErrValidation)

	// The alerts a person wants start at all, loud at night.
	if got.Alerts != domain.AlertsAll || got.QuietNight {
		t.Errorf("default alerts = %q quiet %v", got.Alerts, got.QuietNight)
	}
	mustNoErr(t, "set alerts", pgUsers.SetAlerts(ctx, u.ID, domain.AlertsImportant, true))
	got, err = users.GetByID(ctx, u.ID)
	mustNoErr(t, "get after alerts", err)
	if got.Alerts != domain.AlertsImportant || !got.QuietNight || got.Language != domain.LangEN {
		t.Errorf("alerts = %q quiet %v (%+v)", got.Alerts, got.QuietNight, got)
	}
	mustErrIs(t, "alerts of nobody", pgUsers.SetAlerts(ctx, 999999, domain.AlertsAll, false), domain.ErrNotFound)

	// A superuser's role and block are not the member methods' business.
	mustErrIs(t, "role of a superuser", users.SetRole(ctx, u.ID, domain.RoleAdmin), domain.ErrNotFound)
	mustErrIs(t, "block a superuser", users.SetBlocked(ctx, u.ID, true), domain.ErrNotFound)
	mustErrIs(t, "remove a superuser", users.Remove(ctx, u.ID, time.Now()), domain.ErrNotFound)
	// A superuser cannot have a home, a member must have one.
	mustErrIs(t, "a member without a home", users.Create(ctx, &domain.User{TelegramID: 1003, ChatID: 1, Role: domain.RoleAdmin}), domain.ErrValidation)

	second := db.newUser(t, 1002) // not onboarded
	list, err := users.ListOnboarded(ctx)
	mustNoErr(t, "list onboarded", err)
	if len(list) != 1 || list[0].ID != u.ID {
		t.Errorf("ListOnboarded = %+v", list)
	}
	mustNoErr(t, "mark onboarded", pgUsers.MarkOnboarded(ctx, second.ID))
	got, err = users.GetByID(ctx, second.ID)
	mustNoErr(t, "get marked", err)
	if !got.Onboarded || got.Language != domain.LangUK || got.Timezone != "Europe/Kyiv" || got.ChatID != 1002 {
		t.Errorf("MarkOnboarded changed more than the flag: %+v", got)
	}
	list, err = users.ListOnboarded(ctx)
	mustNoErr(t, "list onboarded after mark", err)
	if len(list) != 2 {
		t.Errorf("ListOnboarded after MarkOnboarded = %+v", list)
	}

	_, err = users.GetByID(ctx, 999999)
	mustErrIs(t, "get unknown id", err, domain.ErrNotFound)
	_, err = users.GetByTelegramID(ctx, 999999)
	mustErrIs(t, "get unknown telegram id", err, domain.ErrNotFound)
	mustErrIs(t, "update unknown", users.Update(ctx, &domain.User{ID: 999999}), domain.ErrNotFound)
	mustErrIs(t, "set language unknown", pgUsers.SetLanguage(ctx, 999999, domain.LangEN), domain.ErrNotFound)
	mustErrIs(t, "set timezone unknown", pgUsers.SetTimezone(ctx, 999999, "UTC"), domain.ErrNotFound)
	mustErrIs(t, "mark onboarded unknown", pgUsers.MarkOnboarded(ctx, 999999), domain.ErrNotFound)
	mustErrIs(t, "delete unknown", users.DeleteAllData(ctx, 999999), domain.ErrNotFound)

	mustNoErr(t, "delete", users.DeleteAllData(ctx, u.ID))
	_, err = users.GetByID(ctx, u.ID)
	mustErrIs(t, "get deleted", err, domain.ErrNotFound)
}

func TestLocations(t *testing.T) {
	db := newTestDB(t)
	ctx, locs := db.ctx, db.repos.Locations
	u := db.newUser(t, 1)

	_, err := locs.Get(ctx, u.ID)
	mustErrIs(t, "get missing", err, domain.ErrNotFound)

	l := &domain.Location{UserID: u.ID, City: "Kyiv", Address: "Khreshchatyk 1"}
	mustNoErr(t, "upsert", locs.Upsert(ctx, l))
	if l.UpdatedAt.IsZero() {
		t.Error("UpdatedAt not set")
	}
	got, err := locs.Get(ctx, u.ID)
	mustNoErr(t, "get", err)
	if got.City != "Kyiv" || got.Address != "Khreshchatyk 1" || got.UserID != u.ID {
		t.Errorf("Get = %+v", got)
	}

	l.City = "Lviv"
	mustNoErr(t, "upsert again", locs.Upsert(ctx, l))
	got, err = locs.Get(ctx, u.ID)
	mustNoErr(t, "get after update", err)
	if got.City != "Lviv" {
		t.Errorf("update not persisted: %+v", got)
	}

	mustErrIs(t, "upsert for unknown user", locs.Upsert(ctx, &domain.Location{UserID: 999999, City: "x", Address: "y"}), domain.ErrNotFound)
}

func TestHomeSettings(t *testing.T) {
	db := newTestDB(t)
	ctx, settings := db.ctx, db.repos.HomeSettings
	u := db.newUser(t, 1)

	_, err := settings.Get(ctx, u.ID)
	mustErrIs(t, "get missing", err, domain.ErrNotFound)

	s := domain.DefaultHomeSettings(u.ID)
	s.RentAmount = 1_500_000
	s.RentCurrency = ""
	s.RentDay = 10
	s.RentRemindDays = 5
	s.MeterDay = 25
	s.NotifyHour = 20
	mustNoErr(t, "upsert", settings.Upsert(ctx, s))
	if s.RentCurrency != domain.CurrencyUAH || s.UpdatedAt.IsZero() {
		t.Errorf("currency default / UpdatedAt not applied: %+v", s)
	}

	got, err := settings.Get(ctx, u.ID)
	mustNoErr(t, "get", err)
	got.UpdatedAt = s.UpdatedAt
	if !reflect.DeepEqual(got, s) {
		t.Errorf("Get = %+v, want %+v", got, s)
	}

	s.RentDay = 0 // violates CHECK (rent_day BETWEEN 1 AND 31)
	mustErrIs(t, "invalid day", settings.Upsert(ctx, s), domain.ErrValidation)

	s.RentDay = 15
	s.RentCurrency = domain.CurrencyEUR
	mustNoErr(t, "upsert update", settings.Upsert(ctx, s))
	got, err = settings.Get(ctx, u.ID)
	mustNoErr(t, "get after update", err)
	if got.RentDay != 15 || got.RentCurrency != domain.CurrencyEUR || got.HistoryMonths != domain.DefaultHistoryMonths {
		t.Errorf("update not persisted: %+v", got)
	}

	// The assistant: switched on with the home server and a model of its
	// own; an empty provider is Google's; another one fails.
	s.Assistant = domain.AssistantSettings{Enabled: true, Provider: "ollama", Model: "gemma4:12b"}
	mustNoErr(t, "upsert the assistant", settings.Upsert(ctx, s))
	if got, err = settings.Get(ctx, u.ID); err != nil || got.Assistant != s.Assistant {
		t.Errorf("assistant = %+v, %v", got.Assistant, err)
	}
	s.Assistant.Provider = ""
	mustNoErr(t, "upsert without a provider", settings.Upsert(ctx, s))
	if got, err = settings.Get(ctx, u.ID); err != nil || got.Assistant.Provider != "gemini" || s.Assistant.Provider != "gemini" {
		t.Errorf("assistant without a provider = %+v / %+v, %v", got.Assistant, s.Assistant, err)
	}
	s.Assistant.Provider = "openai"
	mustErrIs(t, "unknown provider", settings.Upsert(ctx, s), domain.ErrValidation)
	s.Assistant.Provider = "gemini"
	// Its memory, the links and Google's reading of pages; no memory named
	// is no memory.
	if got.Assistant.Memory != domain.AssistantMemoryOff || got.Assistant.Links || got.Assistant.URLContext {
		t.Errorf("assistant extras not asked for = %+v", got.Assistant)
	}
	s.Assistant.Memory, s.Assistant.Links, s.Assistant.URLContext = domain.AssistantMemoryLog, true, true
	mustNoErr(t, "upsert the memory of the assistant", settings.Upsert(ctx, s))
	if got, err = settings.Get(ctx, u.ID); err != nil || got.Assistant != s.Assistant {
		t.Errorf("assistant with a memory = %+v, %v", got.Assistant, err)
	}

	// Speech recognition: off until picked; every field is kept; a provider
	// or a language nobody knows fails.
	if got.Voice != (domain.VoiceSettings{}) {
		t.Errorf("voice of a home that picked nothing = %+v", got.Voice)
	}
	s.Voice = domain.VoiceSettings{Provider: domain.VoiceLocal, LocalURL: "http://192.168.1.20:8178", LocalModel: "large-v3-turbo",
		OllamaModel: "gemma4:e4b", Language: "uk", Fallback: true}
	mustNoErr(t, "upsert the voice", settings.Upsert(ctx, s))
	if got, err = settings.Get(ctx, u.ID); err != nil || got.Voice != s.Voice {
		t.Errorf("voice = %+v, %v", got.Voice, err)
	}
	s.Voice.Provider = "vosk"
	mustErrIs(t, "unknown voice provider", settings.Upsert(ctx, s), domain.ErrValidation)
	s.Voice.Provider, s.Voice.Language = domain.VoiceOllama, "pl"
	mustErrIs(t, "unknown voice language", settings.Upsert(ctx, s), domain.ErrValidation)
	s.Voice = domain.VoiceSettings{}
	mustNoErr(t, "upsert the voice off", settings.Upsert(ctx, s))

	// History retention: 0 means the default, 1..24 is stored, beyond fails.
	s.HistoryMonths = 0
	mustNoErr(t, "upsert default history", settings.Upsert(ctx, s))
	if s.HistoryMonths != domain.DefaultHistoryMonths {
		t.Errorf("history default not applied: %d", s.HistoryMonths)
	}
	s.HistoryMonths = 24
	mustNoErr(t, "upsert 24 months", settings.Upsert(ctx, s))
	if got, err = settings.Get(ctx, u.ID); err != nil || got.HistoryMonths != 24 {
		t.Errorf("history months = %v, %v; want 24", got, err)
	}
	s.HistoryMonths = 25
	mustErrIs(t, "history beyond 24 months", settings.Upsert(ctx, s), domain.ErrValidation)
}

func TestDialogStates(t *testing.T) {
	db := newTestDB(t)
	ctx, states := db.ctx, db.repos.DialogStates
	u := db.newUser(t, 1)

	_, err := states.Get(ctx, u.ID)
	mustErrIs(t, "get idle", err, domain.ErrNotFound)

	s := &domain.DialogState{UserID: u.ID, State: "onb_city", Data: map[string]any{
		"lang": "uk", "step": 2, "ok": true, "list": []int{1, 2},
	}}
	mustNoErr(t, "save", states.Save(ctx, s))
	got, err := states.Get(ctx, u.ID)
	mustNoErr(t, "get", err)
	want := map[string]any{"lang": "uk", "step": float64(2), "ok": true, "list": []any{float64(1), float64(2)}}
	if got.State != "onb_city" || !reflect.DeepEqual(got.Data, want) || got.UpdatedAt.IsZero() {
		t.Errorf("Get = %+v", got)
	}

	s.State, s.Data = "onb_address", nil
	mustNoErr(t, "save nil data", states.Save(ctx, s))
	got, err = states.Get(ctx, u.ID)
	mustNoErr(t, "get after update", err)
	if got.State != "onb_address" || got.Data == nil || len(got.Data) != 0 {
		t.Errorf("Get after update = %+v", got)
	}

	mustNoErr(t, "delete", states.Delete(ctx, u.ID))
	_, err = states.Get(ctx, u.ID)
	mustErrIs(t, "get after delete", err, domain.ErrNotFound)
	mustNoErr(t, "delete again", states.Delete(ctx, u.ID))
}

func TestPayments(t *testing.T) {
	db := newTestDB(t)
	ctx, payments := db.ctx, db.repos.Payments
	u := db.newUser(t, 1)
	other := db.newUser(t, 2)
	jan, feb, mar := period(2026, time.January), period(2026, time.February), period(2026, time.March)
	t0 := micro(time.Date(2026, 1, 5, 12, 0, 0, 0, time.UTC))

	mk := func(kind domain.PaymentKind, cat string, amount int64, cur domain.Currency, p domain.Period, paidAt time.Time) *domain.Payment {
		t.Helper()
		pay := &domain.Payment{UserID: u.ID, Kind: kind, Category: cat, Amount: amount, Currency: cur, Period: p, PaidAt: paidAt}
		mustNoErr(t, "create payment", payments.Create(ctx, pay))
		if pay.ID == 0 || pay.CreatedAt.IsZero() {
			t.Fatalf("id / created_at not set: %+v", pay)
		}
		return pay
	}
	rentJan := mk(domain.PaymentRent, "", 50000, domain.CurrencyUSD, jan, t0)
	mk(domain.PaymentUtility, "electricity", 1200, domain.CurrencyUAH, jan, t0.Add(time.Minute))
	mk(domain.PaymentUtility, "gas", 800, domain.CurrencyUAH, jan, t0.Add(2*time.Minute))
	mk(domain.PaymentUtility, "water", 300, domain.CurrencyUAH, feb, t0.Add(3*time.Minute))
	rentMar := mk(domain.PaymentRent, "", 60000, domain.CurrencyUAH, mar, time.Time{})

	if rentJan.Category != "rent" || rentJan.Source != domain.SourceManual {
		t.Errorf("rent defaults not applied: %+v", rentJan)
	}
	if rentMar.PaidAt.IsZero() {
		t.Error("zero PaidAt was not stamped")
	}

	all, err := payments.List(ctx, domain.PaymentFilter{UserID: u.ID})
	mustNoErr(t, "list all", err)
	if len(all) != 5 {
		t.Fatalf("list all: %d rows", len(all))
	}
	for i := 1; i < len(all); i++ {
		if all[i].PaidAt.Before(all[i-1].PaidAt) {
			t.Errorf("list not ordered by paid_at at %d", i)
		}
	}
	if all[0].ID != rentJan.ID || !all[0].PaidAt.Equal(t0) || all[0].Period != jan || all[0].Currency != domain.CurrencyUSD {
		t.Errorf("first payment = %+v", all[0])
	}

	util, err := payments.List(ctx, domain.PaymentFilter{UserID: u.ID, From: jan, To: jan, Kind: domain.PaymentUtility})
	mustNoErr(t, "list jan utilities", err)
	if len(util) != 2 {
		t.Errorf("jan utilities: %d rows", len(util))
	}
	fromFeb, err := payments.List(ctx, domain.PaymentFilter{UserID: u.ID, From: feb})
	mustNoErr(t, "list from feb", err)
	if len(fromFeb) != 2 {
		t.Errorf("from feb: %d rows", len(fromFeb))
	}
	none, err := payments.List(ctx, domain.PaymentFilter{UserID: other.ID})
	mustNoErr(t, "list other user", err)
	if none == nil || len(none) != 0 {
		t.Errorf("other user: %#v", none)
	}

	has, err := payments.HasRentForPeriod(ctx, u.ID, jan)
	mustNoErr(t, "has rent jan", err)
	if !has {
		t.Error("HasRentForPeriod(jan) = false")
	}
	has, err = payments.HasRentForPeriod(ctx, u.ID, feb)
	mustNoErr(t, "has rent feb", err)
	if has {
		t.Error("HasRentForPeriod(feb) = true")
	}

	totals, err := payments.Totals(ctx, u.ID, jan, mar)
	mustNoErr(t, "totals", err)
	want := []domain.MonthTotals{
		// January mixes a USD rent with UAH bills: one single-currency element
		// per currency instead of 50000 + 2000 labelled USD.
		{Period: jan, Utilities: 2000, Total: 2000, Currency: domain.CurrencyUAH, ByCategory: map[string]int64{"electricity": 1200, "gas": 800}},
		{Period: jan, Rent: 50000, Total: 50000, Currency: domain.CurrencyUSD, ByCategory: map[string]int64{}},
		{Period: feb, Utilities: 300, Total: 300, Currency: domain.CurrencyUAH, ByCategory: map[string]int64{"water": 300}},
		{Period: mar, Rent: 60000, Total: 60000, Currency: domain.CurrencyUAH, ByCategory: map[string]int64{}},
	}
	if !reflect.DeepEqual(totals, want) {
		t.Errorf("Totals:\n got %+v\nwant %+v", totals, want)
	}
	empty, err := payments.Totals(ctx, u.ID, period(2025, time.January), period(2025, time.June))
	mustNoErr(t, "totals empty", err)
	if empty == nil || len(empty) != 0 {
		t.Errorf("empty totals = %#v", empty)
	}

	// A payment is read back and corrected: its month, date and note.
	got, err := payments.Get(ctx, u.ID, rentJan.ID)
	mustNoErr(t, "get", err)
	if got.Amount != 50000 || got.Currency != domain.CurrencyUSD || got.Period != jan || !got.PaidAt.Equal(t0) {
		t.Errorf("get = %+v", got)
	}
	_, err = payments.Get(ctx, other.ID, rentJan.ID)
	mustErrIs(t, "get foreign payment", err, domain.ErrNotFound)
	got.Period, got.PaidAt, got.Note, got.Amount = feb, t0.AddDate(0, 0, 1), "fixed", 1
	mustNoErr(t, "update", payments.Update(ctx, got))
	got, err = payments.Get(ctx, u.ID, rentJan.ID)
	mustNoErr(t, "get after update", err)
	if got.Period != feb || !got.PaidAt.Equal(t0.AddDate(0, 0, 1)) || got.Note != "fixed" || got.Amount != 50000 {
		t.Errorf("after update = %+v (the amount is not touched)", got)
	}
	mustErrIs(t, "update foreign payment", payments.Update(ctx, &domain.Payment{ID: rentJan.ID, UserID: other.ID, Period: jan, PaidAt: t0}), domain.ErrNotFound)
	got.Period, got.PaidAt, got.Note = jan, t0, ""
	mustNoErr(t, "update back", payments.Update(ctx, got))

	mustErrIs(t, "delete foreign payment", payments.Delete(ctx, other.ID, rentJan.ID), domain.ErrNotFound)
	mustNoErr(t, "delete", payments.Delete(ctx, u.ID, rentJan.ID))
	mustErrIs(t, "delete twice", payments.Delete(ctx, u.ID, rentJan.ID), domain.ErrNotFound)
	has, err = payments.HasRentForPeriod(ctx, u.ID, jan)
	mustNoErr(t, "has rent after delete", err)
	if has {
		t.Error("rent still reported after delete")
	}

	mustErrIs(t, "create for unknown user",
		payments.Create(ctx, &domain.Payment{UserID: 999999, Kind: domain.PaymentRent, Amount: 1, Currency: domain.CurrencyUAH, Period: jan}),
		domain.ErrNotFound)
}

func TestMeterReadings(t *testing.T) {
	db := newTestDB(t)
	ctx, meters := db.ctx, db.repos.MeterReadings
	u := db.newUser(t, 1)
	jan, feb := period(2026, time.January), period(2026, time.February)
	t1 := micro(time.Date(2026, 2, 27, 9, 0, 0, 0, time.UTC))

	mk := func(m domain.MeterType, value float64, p domain.Period, takenAt time.Time) *domain.MeterReading {
		t.Helper()
		r := &domain.MeterReading{UserID: u.ID, Meter: m, Value: value, Period: p, TakenAt: takenAt, PhotoFileID: "photo"}
		mustNoErr(t, "create reading", meters.Create(ctx, r))
		if r.ID == 0 || r.CreatedAt.IsZero() || r.TakenAt.IsZero() || r.Source != domain.SourceManual {
			t.Fatalf("defaults not applied: %+v", r)
		}
		return r
	}
	mk(domain.MeterElectricity, 12345.678, jan, time.Time{})
	mk(domain.MeterElectricity, 12400.5, feb, t1)
	latestFeb := mk(domain.MeterElectricity, 12401, feb, t1.Add(time.Hour))
	mk(domain.MeterGas, 100.25, feb, t1)

	// value is NUMERIC(14,3): 11 integer digits fit, a 12-digit number (a
	// pasted meter serial, say) must be rejected as a validation error rather
	// than surface as a generic storage failure.
	mustNoErr(t, "create max-size value",
		meters.Create(ctx, &domain.MeterReading{UserID: u.ID, Meter: domain.MeterHeating, Value: 99_999_999_999, Period: jan}))
	mustErrIs(t, "create overflowing value",
		meters.Create(ctx, &domain.MeterReading{UserID: u.ID, Meter: domain.MeterHeating, Value: 123_456_789_012, Period: jan}),
		domain.ErrValidation)
	if n := db.count(t, "meter_readings", "user_id = $1 AND meter_type = $2", u.ID, string(domain.MeterHeating)); n != 1 {
		t.Errorf("heating readings stored = %d, want 1", n)
	}

	byPeriod, err := meters.ListByPeriod(ctx, u.ID, feb)
	mustNoErr(t, "list by period", err)
	if len(byPeriod) != 3 {
		t.Fatalf("feb readings: %d", len(byPeriod))
	}
	if byPeriod[0].Value != 12400.5 || byPeriod[0].Period != feb || !byPeriod[0].TakenAt.Equal(t1) || byPeriod[0].PhotoFileID != "photo" || byPeriod[0].SubmittedAt != nil {
		t.Errorf("first feb reading = %+v", byPeriod[0])
	}

	latest, err := meters.Latest(ctx, u.ID, domain.MeterElectricity)
	mustNoErr(t, "latest", err)
	if latest.ID != latestFeb.ID || latest.Value != 12401 {
		t.Errorf("Latest = %+v", latest)
	}
	// Hot water has no readings (heating has the max-size one from above).
	_, err = meters.Latest(ctx, u.ID, domain.MeterHotWater)
	mustErrIs(t, "latest missing", err, domain.ErrNotFound)

	hist, err := meters.History(ctx, u.ID, domain.MeterElectricity, 10)
	mustNoErr(t, "history", err)
	if len(hist) != 2 || hist[0].Period != feb || hist[0].Value != 12401 || hist[1].Period != jan || hist[1].Value != 12345.678 {
		t.Errorf("History = %+v", hist)
	}
	hist, err = meters.History(ctx, u.ID, domain.MeterElectricity, 1)
	mustNoErr(t, "history limit 1", err)
	if len(hist) != 1 || hist[0].Period != feb {
		t.Errorf("History(1) = %+v", hist)
	}

	has, err := meters.HasSubmittedForPeriod(ctx, u.ID, feb)
	mustNoErr(t, "has submitted before", err)
	if has {
		t.Error("submitted before MarkSubmitted")
	}
	at := micro(time.Now())
	mustNoErr(t, "mark submitted", meters.MarkSubmitted(ctx, u.ID, feb, at, u.ID))
	has, err = meters.HasSubmittedForPeriod(ctx, u.ID, feb)
	mustNoErr(t, "has submitted after", err)
	if !has {
		t.Error("not submitted after MarkSubmitted")
	}
	has, err = meters.HasSubmittedForPeriod(ctx, u.ID, jan)
	mustNoErr(t, "has submitted jan", err)
	if has {
		t.Error("jan reported submitted")
	}
	byPeriod, err = meters.ListByPeriod(ctx, u.ID, feb)
	mustNoErr(t, "list after submit", err)
	for _, r := range byPeriod {
		if r.SubmittedAt == nil || !r.SubmittedAt.Equal(at) {
			t.Errorf("reading %d submitted_at = %v, want %v", r.ID, r.SubmittedAt, at)
		}
	}
	mustNoErr(t, "mark submitted empty period", meters.MarkSubmitted(ctx, u.ID, period(2020, time.May), at, 0))
}

func TestReminderLog(t *testing.T) {
	db := newTestDB(t)
	ctx, log := db.ctx, db.repos.ReminderLog
	u := db.newUser(t, 1)
	p := period(2026, time.April)
	stage := domain.OverdueStage(time.Date(2026, 4, 12, 0, 0, 0, 0, time.UTC))

	sent, err := log.WasSent(ctx, u.ID, domain.ReminderRent, p, stage)
	mustNoErr(t, "was sent before", err)
	if sent {
		t.Error("reported sent before MarkSent")
	}
	mustNoErr(t, "mark sent", log.MarkSent(ctx, u.ID, domain.ReminderRent, p, stage))
	mustNoErr(t, "mark sent again", log.MarkSent(ctx, u.ID, domain.ReminderRent, p, stage))
	sent, err = log.WasSent(ctx, u.ID, domain.ReminderRent, p, stage)
	mustNoErr(t, "was sent after", err)
	if !sent {
		t.Error("not reported sent after MarkSent")
	}
	sent, err = log.WasSent(ctx, u.ID, domain.ReminderMeter, p, domain.StageDue)
	mustNoErr(t, "was sent other kind", err)
	if sent {
		t.Error("other kind reported sent")
	}
	if n := db.count(t, "reminder_log", "user_id = $1", u.ID); n != 1 {
		t.Errorf("reminder_log rows = %d, want 1", n)
	}
	mustErrIs(t, "mark sent unknown user", log.MarkSent(ctx, 999999, domain.ReminderRent, p, stage), domain.ErrNotFound)
}

func TestInverters(t *testing.T) {
	db := newTestDB(t)
	ctx, invs := db.ctx, db.repos.Inverters
	u := db.newUser(t, 1)
	other := db.newUser(t, 2)

	inv := &domain.Inverter{
		UserID: u.ID, Host: "192.168.1.50", Protocol: domain.ProtocolSolarmanV5,
		LoggerSerial: 2712345678, // above int32 range: exercises uint32 <-> BIGINT
		Model:        "Deye SUN-6K-SG04LP1", Serial: "2306123456",
		RatedPowerW: 6000, RatedPowerSource: domain.RatedPowerFromRegister, Enabled: true,
	}
	mustNoErr(t, "create", invs.Create(ctx, inv))
	if inv.ID == 0 || inv.CreatedAt.IsZero() || inv.UpdatedAt.IsZero() {
		t.Fatalf("ids / timestamps not set: %+v", inv)
	}
	if inv.Port != 8899 || inv.Name != "Inverter" || inv.UnitID != 1 || inv.BatteryLowPct != 30 || inv.OverheatTempC != 65 || inv.Mode != domain.ModeAuto {
		t.Errorf("defaults not applied: %+v", inv)
	}

	got, err := invs.Get(ctx, inv.ID)
	mustNoErr(t, "get", err)
	got.CreatedAt, got.UpdatedAt = inv.CreatedAt, inv.UpdatedAt
	if !reflect.DeepEqual(got, inv) {
		t.Errorf("Get = %+v, want %+v", got, inv)
	}

	alerts, err := invs.GetAlerts(ctx, inv.ID)
	mustNoErr(t, "get alerts", err)
	if !reflect.DeepEqual(alerts, domain.DefaultAlertSettings()) {
		t.Errorf("alerts after create = %v", alerts)
	}
	if n := db.count(t, "inverter_alerts", "inverter_id = $1", inv.ID); n != int64(len(domain.AllEvents)) {
		t.Errorf("alert rows = %d, want %d", n, len(domain.AllEvents))
	}

	inv.Name, inv.BatteryLowPct, inv.UnitID, inv.OverheatTempC, inv.Enabled = "Garage", 25, 2, 70.5, false
	inv.Mode = domain.ModeSolar
	mustNoErr(t, "update", invs.Update(ctx, inv))
	got, err = invs.Get(ctx, inv.ID)
	mustNoErr(t, "get after update", err)
	if got.Name != "Garage" || got.BatteryLowPct != 25 || got.UnitID != 2 || got.OverheatTempC != 70.5 || got.Enabled || got.Mode != domain.ModeSolar {
		t.Errorf("update not persisted: %+v", got)
	}

	enabled, err := invs.ListEnabled(ctx)
	mustNoErr(t, "list enabled (none)", err)
	if len(enabled) != 0 {
		t.Errorf("ListEnabled = %+v, want none", enabled)
	}
	inv.Enabled = true
	mustNoErr(t, "re-enable", invs.Update(ctx, inv))
	enabled, err = invs.ListEnabled(ctx)
	mustNoErr(t, "list enabled", err)
	if len(enabled) != 1 || enabled[0].ID != inv.ID {
		t.Errorf("ListEnabled = %+v", enabled)
	}

	dup := &domain.Inverter{UserID: u.ID, Host: "192.168.1.50", Port: 8899, Protocol: domain.ProtocolSolarmanV5}
	mustErrIs(t, "duplicate host:port", invs.Create(ctx, dup), domain.ErrValidation)
	if dup.ID != 0 {
		t.Errorf("failed create set ID %d", dup.ID)
	}

	second := db.newInverter(t, u.ID, "192.168.1.51")
	if second.Port != 502 {
		t.Errorf("modbus default port = %d", second.Port)
	}
	list, err := invs.ListByUser(ctx, u.ID)
	mustNoErr(t, "list by user", err)
	if len(list) != 2 || list[0].ID != inv.ID || list[1].ID != second.ID {
		t.Errorf("ListByUser = %+v", list)
	}
	list, err = invs.ListByUser(ctx, other.ID)
	mustNoErr(t, "list other user", err)
	if len(list) != 0 {
		t.Errorf("other user sees %d inverters", len(list))
	}

	seen := micro(time.Now())
	mustNoErr(t, "touch", invs.TouchLastSeen(ctx, inv.ID, seen))
	got, err = invs.Get(ctx, inv.ID)
	mustNoErr(t, "get after touch", err)
	if got.LastSeenAt == nil || !got.LastSeenAt.Equal(seen) {
		t.Errorf("LastSeenAt = %v, want %v", got.LastSeenAt, seen)
	}
	mustErrIs(t, "touch unknown", invs.TouchLastSeen(ctx, 999999, seen), domain.ErrNotFound)

	mustNoErr(t, "set alert", invs.SetAlert(ctx, inv.ID, domain.EventOverheat, false))
	alerts, err = invs.GetAlerts(ctx, inv.ID)
	mustNoErr(t, "get alerts after set", err)
	if alerts[domain.EventOverheat] || !alerts[domain.EventGridLost] || len(alerts) != len(domain.AllEvents) {
		t.Errorf("alerts after SetAlert = %v", alerts)
	}
	mustNoErr(t, "set alerts", invs.SetAlerts(ctx, inv.ID, map[domain.EventType]bool{domain.EventOverheat: true, domain.EventGridLost: false}))
	mustNoErr(t, "set alerts empty", invs.SetAlerts(ctx, inv.ID, nil))
	alerts, err = invs.GetAlerts(ctx, inv.ID)
	mustNoErr(t, "get alerts after set many", err)
	if !alerts[domain.EventOverheat] || alerts[domain.EventGridLost] || !alerts[domain.EventPVStarted] {
		t.Errorf("alerts after SetAlerts = %v", alerts)
	}
	mustErrIs(t, "set alert unknown inverter", invs.SetAlert(ctx, 999999, domain.EventOverheat, true), domain.ErrNotFound)

	// Missing rows default to true.
	if _, err := db.pool.Exec(ctx, "DELETE FROM inverter_alerts WHERE inverter_id = $1", second.ID); err != nil {
		t.Fatalf("delete alerts: %v", err)
	}
	alerts, err = invs.GetAlerts(ctx, second.ID)
	mustNoErr(t, "get alerts without rows", err)
	if !reflect.DeepEqual(alerts, domain.DefaultAlertSettings()) {
		t.Errorf("alerts without rows = %v", alerts)
	}

	mustErrIs(t, "delete foreign", invs.Delete(ctx, other.ID, inv.ID), domain.ErrNotFound)
	mustNoErr(t, "delete", invs.Delete(ctx, u.ID, inv.ID))
	_, err = invs.Get(ctx, inv.ID)
	mustErrIs(t, "get deleted", err, domain.ErrNotFound)
	if n := db.count(t, "inverter_alerts", "inverter_id = $1", inv.ID); n != 0 {
		t.Errorf("alert rows after delete = %d", n)
	}
	_, err = invs.Get(ctx, 999999)
	mustErrIs(t, "get unknown", err, domain.ErrNotFound)
	mustErrIs(t, "update unknown", invs.Update(ctx, &domain.Inverter{ID: 999999, Host: "h", Protocol: domain.ProtocolModbusTCP}), domain.ErrNotFound)
	mustErrIs(t, "create for unknown user", invs.Create(ctx, &domain.Inverter{UserID: 999999, Host: "h", Protocol: domain.ProtocolModbusTCP}), domain.ErrNotFound)
}

func TestInverterState(t *testing.T) {
	db := newTestDB(t)
	ctx, states := db.ctx, db.repos.InverterStates
	u := db.newUser(t, 1)
	inv := db.newInverter(t, u.ID, "192.168.1.60")

	_, err := states.Get(ctx, inv.ID)
	mustErrIs(t, "get before save", err, domain.ErrNotFound)

	now := micro(time.Now())
	since := now.Add(-25 * time.Minute)
	s := &domain.InverterState{
		InverterID: inv.ID, Initialized: true, Online: true, GridPresent: true, ConsecutiveErrors: 1,
		OverheatSince: &since, PVProducing: true,
		Last: &domain.Telemetry{TakenAt: now, BatterySOC: 87, BatteryPowerW: -450, GridPresent: true, TempC: 41.5,
			Raw: map[string]float64{"pv1_power": 1234}},
		UpdatedAt: now, // microsecond-aligned so it round-trips through TIMESTAMPTZ exactly
	}
	mustNoErr(t, "save", states.Save(ctx, s))
	if !s.UpdatedAt.Equal(now) {
		t.Errorf("Save changed an explicit UpdatedAt: %v", s.UpdatedAt)
	}

	// A zero UpdatedAt is stamped by Save.
	stamped := &domain.InverterState{InverterID: inv.ID}
	mustNoErr(t, "save stamps", states.Save(ctx, stamped))
	if stamped.UpdatedAt.IsZero() {
		t.Error("Save did not stamp a zero UpdatedAt")
	}
	mustNoErr(t, "restore full state", states.Save(ctx, s))

	got, err := states.Get(ctx, inv.ID)
	mustNoErr(t, "get", err)
	if got.InverterID != inv.ID || !got.Initialized || !got.Online || !got.GridPresent || got.ConsecutiveErrors != 1 || !got.PVProducing {
		t.Errorf("flags = %+v", got)
	}
	if got.OverheatSince == nil || !got.OverheatSince.Equal(since) || got.FullLoadSince != nil {
		t.Errorf("timers = %v / %v", got.OverheatSince, got.FullLoadSince)
	}
	if got.Last == nil || got.Last.BatterySOC != 87 || got.Last.BatteryPowerW != -450 || got.Last.TempC != 41.5 || got.Last.Raw["pv1_power"] != 1234 || !got.Last.TakenAt.Equal(now) {
		t.Errorf("last sample = %+v", got.Last)
	}
	if !got.UpdatedAt.Equal(micro(s.UpdatedAt)) {
		t.Errorf("UpdatedAt = %v, want %v", got.UpdatedAt, s.UpdatedAt)
	}

	s.Online, s.OverheatSince = false, nil
	mustNoErr(t, "save again", states.Save(ctx, s))
	got, err = states.Get(ctx, inv.ID)
	mustNoErr(t, "get after update", err)
	if got.Online || got.OverheatSince != nil {
		t.Errorf("update not persisted: %+v", got)
	}
	if n := db.count(t, "inverter_state", "inverter_id = $1", inv.ID); n != 1 {
		t.Errorf("state rows = %d, want 1", n)
	}
	mustErrIs(t, "save for unknown inverter", states.Save(ctx, &domain.InverterState{InverterID: 999999}), domain.ErrNotFound)

	sample := &domain.Telemetry{TakenAt: now, BatterySOC: 87, BatteryPowerW: -450, GridPowerW: 0, LoadPowerW: 900,
		PVPowerW: 0, GenPowerW: 0, TempC: 41.5, GridPresent: false}
	mustNoErr(t, "save telemetry", states.SaveTelemetry(ctx, inv.ID, sample))
	mustNoErr(t, "save telemetry duplicate", states.SaveTelemetry(ctx, inv.ID, sample))
	mustNoErr(t, "save telemetry zero time", states.SaveTelemetry(ctx, inv.ID, &domain.Telemetry{BatterySOC: 88}))
	if n := db.count(t, "inverter_telemetry", "inverter_id = $1", inv.ID); n != 2 {
		t.Errorf("telemetry rows = %d, want 2", n)
	}
	var soc int
	var tempC float64
	var gridPresent bool
	err = db.pool.QueryRow(ctx, "SELECT battery_soc, temp_c::float8, grid_present FROM inverter_telemetry WHERE inverter_id = $1 AND taken_at = $2", inv.ID, now).Scan(&soc, &tempC, &gridPresent)
	mustNoErr(t, "read telemetry", err)
	if soc != 87 || tempC != 41.5 || gridPresent {
		t.Errorf("telemetry row = %d / %v / %v", soc, tempC, gridPresent)
	}
	mustErrIs(t, "telemetry for unknown inverter", states.SaveTelemetry(ctx, 999999, sample), domain.ErrNotFound)

	// The rows of the battery giving power, what the energy of its charge
	// is learnt from: with the lifetime counter when the inverter has one.
	mustNoErr(t, "save a counted discharge", states.SaveTelemetry(ctx, inv.ID, &domain.Telemetry{
		TakenAt: now.Add(time.Minute), BatterySOC: 86, BatteryPowerW: -500,
		Energy: map[domain.EnergyCounter]float64{domain.CounterBatteryDischarge: 1234.5},
	}))
	dis, err := states.Discharges(ctx, inv.ID, now.Add(-time.Hour), -50)
	mustNoErr(t, "discharges", err)
	if len(dis) != 2 || dis[0].SOC != 87 || dis[0].PowerW != -450 || dis[0].HasCounter ||
		dis[1].SOC != 86 || !dis[1].HasCounter || dis[1].DischargeKWh != 1234.5 || !dis[1].At.Equal(now.Add(time.Minute)) {
		t.Errorf("discharges = %+v", dis)
	}
	if dis, _ := states.Discharges(ctx, inv.ID, now.Add(-time.Hour), -460); len(dis) != 1 {
		t.Errorf("discharges below -460 W = %+v", dis)
	}
}

func TestInverterEvents(t *testing.T) {
	db := newTestDB(t)
	ctx, events := db.ctx, db.repos.InverterEvents
	u := db.newUser(t, 1)
	inv := db.newInverter(t, u.ID, "192.168.1.70")
	t0 := micro(time.Now().Add(-time.Hour))

	e1 := &domain.InverterEvent{InverterID: inv.ID, Type: domain.EventGridLost, OccurredAt: t0,
		Details: map[string]any{"soc": 55, "grid_voltage": 0.0}}
	e2 := &domain.InverterEvent{InverterID: inv.ID, Type: domain.EventOnBattery, OccurredAt: t0.Add(time.Second), Notified: true}
	e3 := &domain.InverterEvent{InverterID: inv.ID, Type: domain.EventBatteryLow}
	for _, e := range []*domain.InverterEvent{e1, e2, e3} {
		mustNoErr(t, "create event", events.Create(ctx, e))
		if e.ID == 0 || e.OccurredAt.IsZero() || e.Details == nil {
			t.Fatalf("event not initialised: %+v", e)
		}
	}

	recent, err := events.ListRecent(ctx, inv.ID, 2)
	mustNoErr(t, "list recent 2", err)
	if len(recent) != 2 || recent[0].ID != e3.ID || recent[1].ID != e2.ID {
		t.Errorf("ListRecent(2) = %+v", recent)
	}
	all, err := events.ListRecent(ctx, inv.ID, 0)
	mustNoErr(t, "list recent default", err)
	if len(all) != 3 {
		t.Fatalf("ListRecent(0) = %d rows", len(all))
	}
	oldest := all[2]
	if oldest.ID != e1.ID || oldest.Type != domain.EventGridLost || !oldest.OccurredAt.Equal(t0) || oldest.Notified {
		t.Errorf("oldest = %+v", oldest)
	}
	if want := (map[string]any{"soc": float64(55), "grid_voltage": float64(0)}); !reflect.DeepEqual(oldest.Details, want) {
		t.Errorf("details = %#v, want %#v", oldest.Details, want)
	}
	if !all[1].Notified || len(all[1].Details) != 0 {
		t.Errorf("second = %+v", all[1])
	}
	mustErrIs(t, "create for unknown inverter", events.Create(ctx, &domain.InverterEvent{InverterID: 999999, Type: domain.EventOnline}), domain.ErrNotFound)
}

func TestOutbox(t *testing.T) {
	db := newTestDB(t)
	ctx, outbox := db.ctx, db.repos.Outbox
	t0 := micro(time.Now().Add(-time.Hour))

	buttons := [][]domain.InlineButton{{{Text: "Paid", Data: domain.CBRentPaid + "2026-10"}}, {{Text: "Later", Data: domain.CBRentLater + "2026-10"}}}
	m1 := &domain.OutboxMessage{ChatID: 42, Text: "⚡ Зникла мережа", CreatedAt: t0}
	m2 := &domain.OutboxMessage{ChatID: 42, Text: "💰 Rent is due", Buttons: buttons}
	m3 := &domain.OutboxMessage{ChatID: 7, Text: "other chat", CreatedAt: t0.Add(time.Minute)}
	for _, m := range []*domain.OutboxMessage{m1, m2, m3} {
		mustNoErr(t, "add", outbox.Add(ctx, m))
		if m.ID == 0 || m.CreatedAt.IsZero() {
			t.Fatalf("message not initialised: %+v", m)
		}
	}

	all, err := outbox.List(ctx)
	mustNoErr(t, "list", err)
	if len(all) != 3 || all[0].ID != m1.ID || all[1].ID != m2.ID || all[2].ID != m3.ID {
		t.Fatalf("List = %+v", all)
	}
	if all[0].ChatID != 42 || all[0].Text != m1.Text || !all[0].CreatedAt.Equal(t0) || len(all[0].Buttons) != 0 {
		t.Errorf("first = %+v", all[0])
	}
	if !reflect.DeepEqual(all[1].Buttons, buttons) {
		t.Errorf("buttons = %+v, want %+v", all[1].Buttons, buttons)
	}

	mustNoErr(t, "delete", outbox.Delete(ctx, []int64{m1.ID, m3.ID, 999999}))
	mustNoErr(t, "delete none", outbox.Delete(ctx, nil))
	left, err := outbox.List(ctx)
	mustNoErr(t, "list after delete", err)
	if len(left) != 1 || left[0].ID != m2.ID {
		t.Errorf("after delete = %+v", left)
	}
}

func TestOutages(t *testing.T) {
	db := newTestDB(t)
	ctx, outages := db.ctx, db.repos.Outages
	t0 := micro(time.Now().Add(-3 * time.Hour))

	_, err := outages.LastHeartbeat(ctx)
	mustErrIs(t, "heartbeat before the first", err, domain.ErrNotFound)
	mustNoErr(t, "heartbeat", outages.Heartbeat(ctx, t0))
	mustNoErr(t, "heartbeat again", outages.Heartbeat(ctx, t0.Add(time.Minute)))
	if at, err := outages.LastHeartbeat(ctx); err != nil || !at.Equal(t0.Add(time.Minute)) {
		t.Errorf("LastHeartbeat = %v, %v", at, err)
	}

	_, err = outages.Open(ctx, domain.OutageOffline)
	mustErrIs(t, "no open outage", err, domain.ErrNotFound)
	end := t0.Add(2 * time.Hour)
	readings := []domain.OutageReading{{UserID: 3, Name: "Garage", At: t0.Add(-time.Minute), GridPresent: false, BatterySOC: 4}}
	down := &domain.Outage{Kind: domain.OutageDown, StartedAt: t0.Add(30 * time.Minute), EndedAt: &end, Readings: readings}
	offline := &domain.Outage{Kind: domain.OutageOffline, StartedAt: t0}
	mustNoErr(t, "create down", outages.Create(ctx, down))
	mustNoErr(t, "create offline", outages.Create(ctx, offline))

	open, err := outages.Open(ctx, domain.OutageOffline)
	mustNoErr(t, "open offline", err)
	if open.ID != offline.ID || open.EndedAt != nil || !open.StartedAt.Equal(t0) || len(open.Readings) != 0 {
		t.Errorf("open = %+v", open)
	}
	// Only ended outages wait to be reported, oldest start first.
	waiting, err := outages.Unreported(ctx)
	mustNoErr(t, "unreported", err)
	if len(waiting) != 1 || waiting[0].ID != down.ID {
		t.Fatalf("unreported before the end = %+v", waiting)
	}
	if got := waiting[0].Readings; len(got) != 1 || got[0].Name != "Garage" || got[0].BatterySOC != 4 || got[0].UserID != 3 ||
		got[0].GridPresent || !got[0].At.Equal(readings[0].At) {
		t.Errorf("readings = %+v", got)
	}

	mustNoErr(t, "end offline", outages.End(ctx, offline.ID, end.Add(time.Hour)))
	mustErrIs(t, "end unknown", outages.End(ctx, 999999, end), domain.ErrNotFound)
	_, err = outages.Open(ctx, domain.OutageOffline)
	mustErrIs(t, "open after end", err, domain.ErrNotFound)
	waiting, err = outages.Unreported(ctx)
	mustNoErr(t, "unreported after the end", err)
	if len(waiting) != 2 || waiting[0].ID != offline.ID || waiting[1].ID != down.ID || !waiting[0].EndedAt.Equal(end.Add(time.Hour)) {
		t.Fatalf("unreported = %+v", waiting)
	}

	mustNoErr(t, "mark reported", outages.MarkReported(ctx, []int64{offline.ID, down.ID}))
	mustNoErr(t, "mark none", outages.MarkReported(ctx, nil))
	if waiting, err := outages.Unreported(ctx); err != nil || len(waiting) != 0 {
		t.Errorf("unreported after marking = %+v, %v", waiting, err)
	}
	mustErrIs(t, "bad kind", outages.Create(ctx, &domain.Outage{Kind: "nap", StartedAt: t0}), domain.ErrValidation)
}

func TestJournal(t *testing.T) {
	db := newTestDB(t)
	ctx, journal := db.ctx, db.repos.Journal
	now := micro(time.Now())
	day := 24 * time.Hour
	short := db.newUser(t, 1) // keeps 1 month
	long := db.newUser(t, 2)  // keeps 3 months
	for _, keep := range []struct {
		userID int64
		months int
	}{{short.ID, 1}, {long.ID, 3}} {
		s := domain.DefaultHomeSettings(keep.userID)
		s.HistoryMonths = keep.months
		mustNoErr(t, "settings", db.repos.HomeSettings.Upsert(ctx, s))
	}
	inv := db.newInverter(t, short.ID, "192.168.1.90")
	add := func(userID, inverterID int64, typ string, age time.Duration) *domain.JournalEntry {
		t.Helper()
		e := &domain.JournalEntry{UserID: userID, InverterID: inverterID, Category: domain.JournalConnectivity,
			Type: typ, OccurredAt: now.Add(-age), Details: map[string]any{"n": 1}}
		mustNoErr(t, "add "+typ, journal.Add(ctx, e))
		if e.ID == 0 {
			t.Fatalf("id not set: %+v", e)
		}
		return e
	}
	recent := add(short.ID, inv.ID, "recent", 10*day)
	old := add(short.ID, 0, "old", 40*day)  // beyond the 1 month of short
	kept := add(long.ID, 0, "kept", 40*day) // within the 3 months of long
	_ = add(long.ID, 0, "gone", 100*day)    // beyond them
	botNew := add(0, 0, "bot_new", 80*day)  // bot-wide rows keep the longest retention
	botOld := add(0, 0, "bot_old", 100*day) // beyond it
	mustErrIs(t, "unknown user", journal.Add(ctx, &domain.JournalEntry{UserID: 999999, Category: "x", Type: "x"}), domain.ErrNotFound)

	ids := func(es []*domain.JournalEntry) []int64 {
		out := make([]int64, 0, len(es))
		for _, e := range es {
			out = append(out, e.ID)
		}
		return out
	}
	// A user sees their own entries and the bot-wide ones, oldest first.
	list, err := journal.List(ctx, short.ID, now.Add(-365*day), now.Add(time.Second))
	mustNoErr(t, "list", err)
	if got, want := ids(list), []int64{botOld.ID, botNew.ID, old.ID, recent.ID}; !reflect.DeepEqual(got, want) {
		t.Fatalf("List = %v, want %v", got, want)
	}
	if e := list[3]; e.UserID != short.ID || e.InverterID != inv.ID || e.Type != "recent" ||
		e.Category != domain.JournalConnectivity || !e.OccurredAt.Equal(recent.OccurredAt) || e.Details["n"] != float64(1) {
		t.Errorf("entry = %+v", e)
	}
	if list[0].UserID != 0 || list[0].InverterID != 0 {
		t.Errorf("bot-wide entry = %+v", list[0])
	}
	// Some types only.
	list, err = journal.List(ctx, short.ID, now.Add(-365*day), now.Add(time.Second), "recent", "bot_new", "kept")
	mustNoErr(t, "list types", err)
	if got, want := ids(list), []int64{botNew.ID, recent.ID}; !reflect.DeepEqual(got, want) {
		t.Fatalf("List of types = %v, want %v", got, want)
	}

	// Telemetry and reported outages follow the same retention; an outage
	// not reported yet is kept whatever its age.
	mustNoErr(t, "old telemetry", db.repos.InverterStates.SaveTelemetry(ctx, inv.ID, &domain.Telemetry{TakenAt: now.Add(-40 * day)}))
	mustNoErr(t, "new telemetry", db.repos.InverterStates.SaveTelemetry(ctx, inv.ID, &domain.Telemetry{TakenAt: now.Add(-10 * day)}))
	ended := now.Add(-100 * day)
	mustNoErr(t, "reported outage", db.repos.Outages.Create(ctx, &domain.Outage{Kind: domain.OutageOffline,
		StartedAt: ended.Add(-time.Hour), EndedAt: &ended, Reported: true}))
	mustNoErr(t, "unreported outage", db.repos.Outages.Create(ctx, &domain.Outage{Kind: domain.OutageOffline,
		StartedAt: ended.Add(-time.Hour), EndedAt: &ended}))

	// The copy of a photo goes with the retention of its home; the photo
	// stays (its file id).
	period := domain.Period{Year: 2026, Month: time.August}
	oldPhoto := &domain.Photo{UserID: short.ID, ChatID: 1, FileID: "old", Period: period, Image: []byte("jpeg")}
	newPhoto := &domain.Photo{UserID: short.ID, ChatID: 1, FileID: "new", Period: period, Image: []byte("jpeg")}
	mustNoErr(t, "old photo", db.repos.Photos.Create(ctx, oldPhoto))
	mustNoErr(t, "new photo", db.repos.Photos.Create(ctx, newPhoto))
	_, err = db.pool.Exec(ctx, "UPDATE photos SET created_at = $2 WHERE id = $1", oldPhoto.ID, now.Add(-40*day))
	mustNoErr(t, "age the old photo", err)

	// What a clock 17 months ahead dated goes, whatever the retention.
	ahead := now.Add(520 * day)
	_ = add(short.ID, inv.ID, "ahead", -520*day)
	mustNoErr(t, "telemetry ahead", db.repos.InverterStates.SaveTelemetry(ctx, inv.ID, &domain.Telemetry{TakenAt: ahead}))
	_, err = db.pool.Exec(ctx, "INSERT INTO inverter_days (inverter_id, day, samples) VALUES ($1, $2::date, 1), ($1, $3::date, 1)",
		inv.ID, ahead, now)
	mustNoErr(t, "days", err)
	mustNoErr(t, "outage ahead", db.repos.Outages.Create(ctx, &domain.Outage{Kind: domain.OutageOffline, StartedAt: ahead}))

	removed, err := journal.Prune(ctx, now)
	mustNoErr(t, "prune", err)
	if removed != 10 {
		t.Errorf("removed %d rows, want 10 (old, gone, bot_old, old telemetry, reported outage, the old photo's copy; "+
			"the entry, telemetry, day and outage ahead)", removed)
	}
	if n := db.count(t, "inverter_days", "TRUE"); n != 1 {
		t.Errorf("days = %d, want today's", n)
	}
	if n := db.count(t, "photos", "image IS NULL"); n != 1 {
		t.Errorf("photos without their copy = %d, want the old one", n)
	}
	if img, err := db.repos.Photos.Image(ctx, newPhoto.ID); err != nil || string(img) != "jpeg" {
		t.Errorf("the new photo's copy = %q, %v", img, err)
	}
	var left []int64
	rows, err := db.pool.Query(ctx, "SELECT id FROM event_log ORDER BY id")
	mustNoErr(t, "query left", err)
	left, err = pgx.CollectRows(rows, pgx.RowTo[int64])
	mustNoErr(t, "collect left", err)
	if want := []int64{recent.ID, kept.ID, botNew.ID}; !reflect.DeepEqual(left, want) {
		t.Errorf("event_log after prune = %v, want %v", left, want)
	}
	if n := db.count(t, "inverter_telemetry", "inverter_id = $1", inv.ID); n != 1 {
		t.Errorf("telemetry rows = %d, want 1", n)
	}
	if n := db.count(t, "bot_outages", "TRUE"); n != 1 {
		t.Errorf("outages = %d, want the unreported one", n)
	}

	// The journal outlives a deleted inverter.
	mustNoErr(t, "delete inverter", db.repos.Inverters.Delete(ctx, short.ID, inv.ID))
	list, err = journal.List(ctx, short.ID, now.Add(-30*day), now.Add(time.Second))
	mustNoErr(t, "list after delete", err)
	if len(list) != 1 || list[0].ID != recent.ID || list[0].InverterID != 0 {
		t.Errorf("after deleting the inverter = %+v", list)
	}
}

func TestJournalMigrationMovesInverterEvents(t *testing.T) {
	ctx, pool := newTestPool(t)
	provider, err := goose.NewProvider(goose.DialectPostgres, stdlib.OpenDBFromPool(pool), migrations.FS)
	mustNoErr(t, "provider", err)
	t.Cleanup(func() { _ = provider.Close() })
	_, err = provider.UpTo(ctx, 2)
	mustNoErr(t, "migrate to 2", err)

	var userID, invID int64
	mustNoErr(t, "user", pool.QueryRow(ctx, `INSERT INTO users (telegram_id, chat_id) VALUES (5, 5) RETURNING id`).Scan(&userID))
	mustNoErr(t, "inverter", pool.QueryRow(ctx,
		`INSERT INTO inverters (user_id, host, port, protocol) VALUES ($1, '10.0.0.9', 502, 'modbus_tcp') RETURNING id`, userID).Scan(&invID))
	at := micro(time.Date(2026, 10, 1, 15, 38, 49, 0, time.UTC))
	_, err = pool.Exec(ctx, `INSERT INTO inverter_events (inverter_id, event, occurred_at, details, notified)
		VALUES ($1, 'grid_lost', $2, '{"soc": 100}', TRUE)`, invID, at)
	mustNoErr(t, "event before the journal", err)

	_, err = provider.Up(ctx)
	mustNoErr(t, "migrate to the journal", err)
	events, err := NewRepositories(pool).InverterEvents.ListRecent(ctx, invID, 0)
	mustNoErr(t, "list", err)
	if len(events) != 1 || events[0].Type != domain.EventGridLost || !events[0].OccurredAt.Equal(at) ||
		!events[0].Notified || events[0].Details["soc"] != float64(100) {
		t.Errorf("moved events = %+v", events)
	}
	var owner int64
	mustNoErr(t, "owner", pool.QueryRow(ctx, `SELECT user_id FROM event_log WHERE inverter_id = $1`, invID).Scan(&owner))
	if owner != userID {
		t.Errorf("owner = %d, want %d", owner, userID)
	}
	var stillThere bool
	mustNoErr(t, "old table", pool.QueryRow(ctx, `SELECT to_regclass('inverter_events') IS NOT NULL`).Scan(&stillThere))
	if stillThere {
		t.Error("inverter_events still exists")
	}
}

func TestCascadeDelete(t *testing.T) {
	db := newTestDB(t)
	ctx, repos := db.ctx, db.repos
	u := db.newUser(t, 1)
	keep := db.newUser(t, 2)
	p := period(2026, time.May)

	mustNoErr(t, "location", repos.Locations.Upsert(ctx, &domain.Location{UserID: u.ID, City: "Kyiv", Address: "A"}))
	mustNoErr(t, "settings", repos.HomeSettings.Upsert(ctx, domain.DefaultHomeSettings(u.ID)))
	mustNoErr(t, "dialog", repos.DialogStates.Save(ctx, &domain.DialogState{UserID: u.ID, State: "onb_city"}))
	mustNoErr(t, "payment", repos.Payments.Create(ctx, &domain.Payment{UserID: u.ID, Kind: domain.PaymentRent, Amount: 1, Currency: domain.CurrencyUAH, Period: p}))
	mustNoErr(t, "reading", repos.MeterReadings.Create(ctx, &domain.MeterReading{UserID: u.ID, Meter: domain.MeterGas, Value: 1, Period: p}))
	mustNoErr(t, "reminder", repos.ReminderLog.MarkSent(ctx, u.ID, domain.ReminderRent, p, domain.StageDue))
	inv := db.newInverter(t, u.ID, "192.168.1.80")
	mustNoErr(t, "state", repos.InverterStates.Save(ctx, &domain.InverterState{InverterID: inv.ID}))
	mustNoErr(t, "telemetry", repos.InverterStates.SaveTelemetry(ctx, inv.ID, &domain.Telemetry{}))
	mustNoErr(t, "event", repos.InverterEvents.Create(ctx, &domain.InverterEvent{InverterID: inv.ID, Type: domain.EventOnline}))
	keepInv := db.newInverter(t, keep.ID, "192.168.1.81")

	mustNoErr(t, "delete all data", repos.Users.DeleteAllData(ctx, u.ID))

	_, err := repos.Users.GetByTelegramID(ctx, 1)
	mustErrIs(t, "user gone", err, domain.ErrNotFound)
	for _, table := range []string{"locations", "home_settings", "dialog_states", "payments", "meter_readings", "reminder_log", "inverters"} {
		if n := db.count(t, table, "user_id = $1", u.ID); n != 0 {
			t.Errorf("%s still has %d rows", table, n)
		}
	}
	if n := db.count(t, "event_log", "user_id = $1", u.ID); n != 0 {
		t.Errorf("event_log still has %d rows", n)
	}
	for _, table := range []string{"inverter_alerts", "inverter_state", "inverter_telemetry"} {
		if n := db.count(t, table, "inverter_id = $1", inv.ID); n != 0 {
			t.Errorf("%s still has %d rows", table, n)
		}
	}

	// The other user is untouched.
	if _, err := repos.Users.GetByID(ctx, keep.ID); err != nil {
		t.Errorf("other user lost: %v", err)
	}
	if n := db.count(t, "inverter_alerts", "inverter_id = $1", keepInv.ID); n != int64(len(domain.AllEvents)) {
		t.Errorf("other user's alerts = %d", n)
	}

	// The same Telegram account starts over as a brand-new, not onboarded user.
	again := &domain.User{TelegramID: 1, ChatID: 1}
	mustNoErr(t, "create after reset", repos.Users.Create(ctx, again))
	if again.ID == u.ID || again.Onboarded {
		t.Errorf("account did not start over: %+v", again)
	}
	if _, err := repos.HomeSettings.Get(ctx, again.ID); !errors.Is(err, domain.ErrNotFound) {
		t.Errorf("settings survived the reset: %v", err)
	}
}

// TestMembersAndInvites: a member belongs to a home, changes one field at a
// time, is listed with the superuser, and goes with the home; an
// invitation is redeemed once, in time, and can be withdrawn.
func TestMembersAndInvites(t *testing.T) {
	db := newTestDB(t)
	ctx, users, invites := db.ctx, db.repos.Users, db.repos.Invites
	home := db.newUser(t, 1)
	mustNoErr(t, "onboard", users.(*Users).MarkOnboarded(ctx, home.ID))
	other := db.newUser(t, 2)

	has, err := users.HasSuperuser(ctx)
	mustNoErr(t, "has superuser", err)
	if !has {
		t.Fatal("the bot has its superuser")
	}
	now := time.Now().UTC().Truncate(time.Microsecond)
	inv := &domain.Invite{HomeID: home.ID, Role: domain.RoleAdmin, CreatedBy: home.ID, ExpiresAt: now.Add(time.Hour)}
	mustNoErr(t, "create invite", invites.Create(ctx, inv, []byte("hash-1")))
	mustNoErr(t, "create expired", invites.Create(ctx, &domain.Invite{HomeID: home.ID, Role: domain.RoleObserver, ExpiresAt: now.Add(-time.Minute)}, []byte("hash-2")))
	gone := &domain.Invite{HomeID: home.ID, Role: domain.RoleObserver, ExpiresAt: now.Add(time.Hour)}
	mustNoErr(t, "create to revoke", invites.Create(ctx, gone, []byte("hash-3")))
	mustErrIs(t, "a superuser invitation", invites.Create(ctx, &domain.Invite{HomeID: home.ID, Role: domain.RoleSuperuser, ExpiresAt: now}, []byte("hash-4")), domain.ErrValidation)

	active, err := invites.Active(ctx, home.ID, now)
	mustNoErr(t, "active", err)
	if len(active) != 2 || active[0].ID != gone.ID || active[1].ID != inv.ID {
		t.Fatalf("active = %+v", active)
	}
	mustErrIs(t, "revoke someone else's", invites.Revoke(ctx, other.ID, gone.ID, now), domain.ErrNotFound)
	mustNoErr(t, "revoke", invites.Revoke(ctx, home.ID, gone.ID, now))
	_, err = invites.Redeem(ctx, []byte("hash-3"), now)
	mustErrIs(t, "a withdrawn invitation", err, domain.ErrNotFound)
	_, err = invites.Redeem(ctx, []byte("hash-2"), now)
	mustErrIs(t, "an expired invitation", err, domain.ErrNotFound)
	got, err := invites.Redeem(ctx, []byte("hash-1"), now)
	mustNoErr(t, "redeem", err)
	if got.ID != inv.ID || got.Role != domain.RoleAdmin || got.HomeID != home.ID || got.UsedAt.IsZero() || got.CreatedBy != home.ID {
		t.Fatalf("redeemed = %+v", got)
	}
	_, err = invites.Redeem(ctx, []byte("hash-1"), now)
	mustErrIs(t, "redeem twice", err, domain.ErrNotFound)

	m := &domain.User{TelegramID: 3, ChatID: 3, Language: domain.LangRU, Onboarded: true, Role: domain.RoleAdmin, HomeID: home.ID,
		Name: "Ivan", InvitedBy: home.ID}
	mustNoErr(t, "create member", users.Create(ctx, m))
	mustNoErr(t, "used by", invites.SetUsedBy(ctx, inv.ID, m.ID))
	people, err := users.Members(ctx, home.ID, false)
	mustNoErr(t, "members", err)
	if len(people) != 2 || people[0].ID != home.ID || people[1].ID != m.ID || people[1].HomeID != home.ID || people[1].InvitedBy != home.ID {
		t.Fatalf("members = %+v", people)
	}
	if mine, _ := users.Members(ctx, other.ID, false); len(mine) != 1 {
		t.Errorf("the other home = %+v", mine)
	}
	if homes, _ := users.ListHomes(ctx); len(homes) != 1 || homes[0].ID != home.ID {
		t.Errorf("homes = %+v", homes)
	}

	mustNoErr(t, "role", users.SetRole(ctx, m.ID, domain.RoleObserver))
	mustNoErr(t, "block", users.SetBlocked(ctx, m.ID, true))
	if list, _ := users.ListOnboarded(ctx); len(list) != 1 {
		t.Errorf("a blocked member is not active: %+v", list)
	}
	removedAt := now.Add(time.Minute)
	mustNoErr(t, "remove", users.Remove(ctx, m.ID, removedAt))
	if people, _ := users.Members(ctx, home.ID, false); len(people) != 1 {
		t.Errorf("a removed member is listed: %+v", people)
	}
	everybody, _ := users.Members(ctx, home.ID, true)
	if len(everybody) != 2 || !everybody[1].RemovedAt.Equal(removedAt) || everybody[1].Blocked || everybody[1].Role != domain.RoleObserver {
		t.Fatalf("with the removed = %+v", everybody)
	}
	back := &domain.User{ID: m.ID, ChatID: 33, Language: domain.LangUK, Role: domain.RoleAdmin, HomeID: home.ID, Name: "Ivan P.", InvitedBy: home.ID}
	mustNoErr(t, "rejoin", users.Rejoin(ctx, back))
	again, _ := users.GetByID(ctx, m.ID)
	if !again.RemovedAt.IsZero() || again.Role != domain.RoleAdmin || again.ChatID != 33 || again.Name != "Ivan P." || again.Language != domain.LangUK || !again.Onboarded {
		t.Errorf("rejoined = %+v", again)
	}

	// Who recorded a payment stays known; the home's reset takes its members
	// and invitations.
	pay := &domain.Payment{UserID: home.ID, Kind: domain.PaymentUtility, Category: "gas", Amount: 100, Currency: domain.CurrencyUAH,
		Period: period(2026, time.May), CreatedBy: m.ID}
	mustNoErr(t, "payment", db.repos.Payments.Create(ctx, pay))
	pays, _ := db.repos.Payments.List(ctx, domain.PaymentFilter{UserID: home.ID})
	if len(pays) != 1 || pays[0].CreatedBy != m.ID {
		t.Errorf("payments = %+v", pays)
	}
	mustNoErr(t, "reset", users.DeleteAllData(ctx, home.ID))
	if n := db.count(t, "users", "home_id = $1 OR id = $1", home.ID); n != 0 {
		t.Errorf("%d people left after the reset", n)
	}
	if n := db.count(t, "invites", "home_id = $1", home.ID); n != 0 {
		t.Errorf("%d invitations left after the reset", n)
	}
}

// TestRecordsKeepTheirAuthor: readings, their submission, photos and journal
// entries name who made them; a member's records outlive the member.
func TestRecordsKeepTheirAuthor(t *testing.T) {
	db := newTestDB(t)
	ctx, repos := db.ctx, db.repos
	home := db.newUser(t, 1)
	m := &domain.User{TelegramID: 2, ChatID: 2, Role: domain.RoleAdmin, HomeID: home.ID, Name: "Olga"}
	mustNoErr(t, "member", repos.Users.Create(ctx, m))
	p := period(2026, time.May)

	r := &domain.MeterReading{UserID: home.ID, Meter: domain.MeterGas, Value: 12, Period: p, CreatedBy: m.ID}
	mustNoErr(t, "reading", repos.MeterReadings.Create(ctx, r))
	mustNoErr(t, "submitted", repos.MeterReadings.MarkSubmitted(ctx, home.ID, p, time.Now(), m.ID))
	rs, err := repos.MeterReadings.ListByPeriod(ctx, home.ID, p)
	mustNoErr(t, "readings", err)
	if len(rs) != 1 || rs[0].CreatedBy != m.ID || rs[0].SubmittedBy != m.ID {
		t.Errorf("readings = %+v", rs)
	}
	if hist, _ := repos.MeterReadings.History(ctx, home.ID, domain.MeterGas, 5); len(hist) != 1 || hist[0].CreatedBy != m.ID {
		t.Errorf("history = %+v", hist)
	}
	ph := &domain.Photo{UserID: home.ID, ChatID: 2, FileID: "f", Period: p, SentBy: m.ID}
	mustNoErr(t, "photo", repos.Photos.Create(ctx, ph))
	if got, _ := repos.Photos.Get(ctx, home.ID, ph.ID); got.SentBy != m.ID {
		t.Errorf("photo = %+v", got)
	}
	e := &domain.JournalEntry{UserID: home.ID, ActorID: m.ID, Category: domain.JournalFinance, Type: domain.EntryBillAdded, OccurredAt: time.Now()}
	mustNoErr(t, "journal", repos.Journal.Add(ctx, e))
	entries, err := repos.Journal.List(ctx, home.ID, time.Now().Add(-time.Hour), time.Now().Add(time.Hour))
	mustNoErr(t, "journal list", err)
	if len(entries) != 1 || entries[0].ActorID != m.ID {
		t.Errorf("journal = %+v", entries)
	}
	mustNoErr(t, "remove", repos.Users.Remove(ctx, m.ID, time.Now()))
	if rs, _ := repos.MeterReadings.ListByPeriod(ctx, home.ID, p); len(rs) != 1 || rs[0].CreatedBy != m.ID {
		t.Errorf("readings after the member left = %+v", rs)
	}
}

// TestMembersMigration: everybody who used the bot before migration 7 keeps
// a home of their own, as its superuser, with what they recorded named
// theirs.
func TestMembersMigration(t *testing.T) {
	ctx, pool := newTestPool(t)
	provider, err := goose.NewProvider(goose.DialectPostgres, stdlib.OpenDBFromPool(pool), migrations.FS)
	mustNoErr(t, "provider", err)
	t.Cleanup(func() { _ = provider.Close() })
	_, err = provider.UpTo(ctx, 6)
	mustNoErr(t, "migrate to 6", err)

	var first, second int64
	mustNoErr(t, "user 1", pool.QueryRow(ctx, `INSERT INTO users (telegram_id, chat_id, onboarded) VALUES (7, 7, TRUE) RETURNING id`).Scan(&first))
	mustNoErr(t, "user 2", pool.QueryRow(ctx, `INSERT INTO users (telegram_id, chat_id) VALUES (8, 8) RETURNING id`).Scan(&second))
	_, err = pool.Exec(ctx, `INSERT INTO payments (user_id, kind, amount, currency, period) VALUES ($1, 'rent', 1, 'UAH', DATE '2026-09-01')`, first)
	mustNoErr(t, "payment before the migration", err)

	_, err = provider.Up(ctx)
	mustNoErr(t, "migrate up", err)
	repos := NewRepositories(pool)
	for _, id := range []int64{first, second} {
		u, err := repos.Users.GetByID(context.Background(), id)
		mustNoErr(t, "get", err)
		if u.Role != domain.RoleSuperuser || u.HomeID != 0 || u.Blocked || !u.RemovedAt.IsZero() {
			t.Errorf("migrated user %d = %+v", id, u)
		}
	}
	pays, err := repos.Payments.List(context.Background(), domain.PaymentFilter{UserID: first})
	mustNoErr(t, "payments", err)
	if len(pays) != 1 || pays[0].CreatedBy != first {
		t.Errorf("migrated payments = %+v", pays)
	}
	_, err = provider.DownTo(ctx, 6)
	mustNoErr(t, "migrate down to 6", err)
}

// TestInverterDays: the days of the home are rolled up from the minute
// history and the outages of the journal: the energy as the growth of the
// counters since the previous day, the counters at the end, the outages
// within the day (one going on counts until now), the extremes of the grid
// and the battery. Rolling up again changes nothing; the days go with the
// inverter.
func TestInverterDays(t *testing.T) {
	db := newTestDB(t)
	ctx, states := db.ctx, db.repos.InverterStates
	u := db.newUser(t, 1)
	inv := db.newInverter(t, u.ID, "10.0.0.7")
	kyiv, err := time.LoadLocation("Europe/Kyiv")
	mustNoErr(t, "zone", err)
	at := func(day, hour, minute int) time.Time { return time.Date(2026, 10, day, hour, minute, 0, 0, kyiv) }
	energy := func(imp, load, charge, discharge float64) map[domain.EnergyCounter]float64 {
		return map[domain.EnergyCounter]float64{domain.CounterGridImport: imp, domain.CounterLoad: load,
			domain.CounterBatteryCharge: charge, domain.CounterBatteryDischarge: discharge}
	}
	row := func(when time.Time, grid bool, gridV, freq, battV, battT float64, e map[domain.EnergyCounter]float64) {
		t.Helper()
		mustNoErr(t, "save telemetry", states.SaveTelemetry(ctx, inv.ID, &domain.Telemetry{
			TakenAt: when, GridPresent: grid, GridVoltage: gridV, GridFrequencyHz: freq,
			BatteryVoltage: battV, BatteryTempC: battT, BatterySOC: 90, Energy: e,
		}))
	}
	row(at(4, 23, 50), true, 228, 50.0, 53.5, 21, energy(1000.0, 900.0, 100.0, 80.0))
	row(at(5, 0, 10), true, 225, 50.0, 53.0, 20, energy(1001.0, 900.8, 100.0, 80.0))
	row(at(5, 12, 0), true, 215, 49.9, 55.0, 24, energy(1005.5, 904.0, 101.5, 80.0))
	row(at(5, 18, 30), false, 0, 0, 52.0, 26, energy(1005.5, 905.0, 101.5, 81.0))
	row(at(5, 23, 55), true, 230, 50.1, 54.0, 22, energy(1008.2, 907.0, 101.5, 81.0))
	row(at(6, 0, 30), true, 226, 50.0, 53.8, 22, energy(1008.9, 907.5, 101.5, 81.0))
	// A minute whose samples went from 198 to 246 V, the last one 224
	// (migration 00025).
	mustNoErr(t, "save telemetry", states.SaveTelemetry(ctx, inv.ID, &domain.Telemetry{
		TakenAt: at(6, 0, 40), GridPresent: true, GridVoltage: 224, GridVoltageMin: 198, GridVoltageMax: 246, BatterySOC: 90}))
	grid := func(typ domain.EventType, when time.Time) {
		t.Helper()
		mustNoErr(t, "grid event", db.repos.InverterEvents.Create(ctx, &domain.InverterEvent{InverterID: inv.ID, Type: typ, OccurredAt: when}))
	}
	grid(domain.EventGridLost, at(5, 18, 0))
	grid(domain.EventGridRestored, at(5, 20, 30)) // 150 min
	grid(domain.EventGridLost, at(5, 23, 0))
	grid(domain.EventGridRestored, at(6, 1, 0)) // 120 min: an hour on each day
	grid(domain.EventGridLost, at(6, 11, 0))    // going on at noon
	grid(domain.EventGridVoltage, at(6, 0, 40))
	grid(domain.EventGridVoltageNormal, at(6, 0, 45))
	grid(domain.EventGridVoltage, at(6, 9, 0))
	// Stamped by a clock that jumped ahead: no end for the outage going on.
	grid(domain.EventGridLost, time.Date(2028, 3, 10, 4, 8, 53, 0, time.UTC))

	now := at(6, 12, 0)
	for _, d := range []int{4, 5, 6} {
		mustNoErr(t, "roll up", states.RollUpDay(ctx, inv.ID, at(d, 0, 0), at(d+1, 0, 0), now))
	}
	days, err := states.Days(ctx, inv.ID, at(4, 0, 0), at(6, 0, 0))
	mustNoErr(t, "days", err)
	if len(days) != 3 {
		t.Fatalf("days = %+v", days)
	}
	d4, d5, d6 := days[0], days[1], days[2]
	if d4.Day.Format(time.DateOnly) != "2026-10-04" || d4.Samples != 1 || d4.Energy[domain.CounterGridImport] != 0 ||
		d4.Totals[domain.CounterGridImport] != 1000 || d4.Outages != 0 {
		t.Errorf("the 4th = %+v", d4)
	}
	// The 5th: the counters grew since the end of the 4th; no solar or
	// export counter in the history.
	want := map[domain.EnergyCounter]float64{domain.CounterGridImport: 8.2, domain.CounterLoad: 7,
		domain.CounterBatteryCharge: 1.5, domain.CounterBatteryDischarge: 1}
	if d5.Day.Format(time.DateOnly) != "2026-10-05" || !reflect.DeepEqual(d5.Energy, want) ||
		d5.Totals[domain.CounterLoad] != 907 || len(d5.Totals) != 4 {
		t.Errorf("the 5th: energy %v, totals %v", d5.Energy, d5.Totals)
	}
	if d5.Samples != 4 || d5.Outages != 2 || d5.OffGridMinutes != 210 || d5.LongestOutageMinutes != 150 {
		t.Errorf("the 5th: samples %d, outages %d, off %d min, longest %d min",
			d5.Samples, d5.Outages, d5.OffGridMinutes, d5.LongestOutageMinutes)
	}
	if *d5.GridVoltageMin != 215 || *d5.GridVoltageMax != 230 || math.Abs(*d5.GridVoltageAvg-223.333) > 0.01 ||
		*d5.GridFrequencyMin != 49.9 || *d5.GridFrequencyMax != 50.1 ||
		*d5.BatteryVoltageMin != 52 || *d5.BatteryVoltageMax != 55 || *d5.BatteryTempMin != 20 || *d5.BatteryTempMax != 26 {
		t.Errorf("the 5th: grid %v..%v (%v), %v..%v Hz; battery %v..%v V, %v..%v C",
			*d5.GridVoltageMin, *d5.GridVoltageMax, *d5.GridVoltageAvg, *d5.GridFrequencyMin, *d5.GridFrequencyMax,
			*d5.BatteryVoltageMin, *d5.BatteryVoltageMax, *d5.BatteryTempMin, *d5.BatteryTempMax)
	}
	// The 6th: the last hour of the night's outage and the one going on.
	if d6.Energy[domain.CounterGridImport] != 0.7 || d6.Outages != 1 || d6.OffGridMinutes != 120 || d6.LongestOutageMinutes != 60 {
		t.Errorf("the 6th = %+v", d6)
	}
	// The voltage: the extremes of the minute, two times out of the norm;
	// the mean of the last samples.
	if *d6.GridVoltageMin != 198 || *d6.GridVoltageMax != 246 || *d6.GridVoltageAvg != 225 || d6.VoltageEpisodes != 2 || d5.VoltageEpisodes != 0 {
		t.Errorf("the 6th: voltage %v..%v (%v), %d times out", *d6.GridVoltageMin, *d6.GridVoltageMax, *d6.GridVoltageAvg, d6.VoltageEpisodes)
	}

	mustNoErr(t, "roll up again", states.RollUpDay(ctx, inv.ID, at(5, 0, 0), at(6, 0, 0), now))
	again, err := states.Days(ctx, inv.ID, at(5, 0, 0), at(5, 0, 0))
	mustNoErr(t, "the 5th again", err)
	if len(again) != 1 || !reflect.DeepEqual(again[0], d5) {
		t.Errorf("rolled up again = %+v, want %+v", again, d5)
	}

	// A counter reset on the 7th (another inverter behind the logger; the
	// monitor takes its counters at once): the 7th counts the old counter up
	// to the reset and the new one from it, the 8th from the new one. The
	// -100 °C of a BMS not answering yet is no temperature.
	row(at(7, 0, 10), true, 226, 50.0, 53.8, 22, energy(1009.0, 908.0, 101.5, 81.0))
	row(at(7, 12, 0), true, 226, 50.0, 53.8, -100, energy(5.0, 2.0, 0.5, 0.2))
	row(at(7, 23, 0), true, 226, 50.0, 53.8, 23, energy(7.0, 4.0, 0.6, 0.3))
	row(at(8, 1, 0), true, 226, 50.0, 53.8, 22, energy(8.0, 4.5, 0.7, 0.4))
	for _, d := range []int{7, 8} {
		mustNoErr(t, "roll up", states.RollUpDay(ctx, inv.ID, at(d, 0, 0), at(d+1, 0, 0), at(8, 12, 0)))
	}
	reset, err := states.Days(ctx, inv.ID, at(7, 0, 0), at(8, 0, 0))
	mustNoErr(t, "the days around the reset", err)
	if len(reset) != 2 || reset[0].Energy[domain.CounterGridImport] != 2.1 || reset[0].Energy[domain.CounterLoad] != 2.5 ||
		reset[0].Totals[domain.CounterGridImport] != 7 || reset[1].Energy[domain.CounterGridImport] != 1 {
		t.Errorf("around the reset = %+v / %+v", reset[0], reset[1])
	}
	if reset[0].BatteryTempMin == nil || *reset[0].BatteryTempMin != 22 || *reset[0].BatteryTempMax != 23 {
		t.Errorf("battery temperature of the 7th = %v..%v", reset[0].BatteryTempMin, reset[0].BatteryTempMax)
	}

	testGridOutages(t, db, inv.ID, at)

	mustNoErr(t, "delete inverter", db.repos.Inverters.Delete(ctx, u.ID, inv.ID))
	if n := db.count(t, "inverter_days", "TRUE"); n != 0 {
		t.Errorf("days left after the inverter = %d", n)
	}
}

// testGridOutages checks GridOutages on the history of TestInverterDays
// (the 4th to the 8th) and three outages of the 10th and the 11th: one the
// grid's return ended, one followed by another grid_lost (a missed return)
// and the second one, going on.
func testGridOutages(t *testing.T, db *testDB, invID int64, at func(day, hour, minute int) time.Time) {
	t.Helper()
	ctx, states := db.ctx, db.repos.InverterStates
	grid := func(typ domain.EventType, when time.Time, soc int) {
		t.Helper()
		mustNoErr(t, "grid event", db.repos.InverterEvents.Create(ctx, &domain.InverterEvent{
			InverterID: invID, Type: typ, OccurredAt: when, Details: map[string]any{"soc": soc}}))
	}
	row := func(when time.Time, soc, load int) {
		t.Helper()
		mustNoErr(t, "save telemetry", states.SaveTelemetry(ctx, invID, &domain.Telemetry{
			TakenAt: when, BatterySOC: soc, LoadPowerW: load}))
	}
	// The voltage of the minutes around the first outage: the last one
	// before it within 5 minutes, the first one after the return.
	for _, r := range []struct {
		when time.Time
		v    float64
	}{{at(10, 17, 50), 230}, {at(10, 17, 57), 196}, {at(10, 20, 2), 241}, {at(10, 20, 3), 236}} {
		mustNoErr(t, "save telemetry", states.SaveTelemetry(ctx, invID, &domain.Telemetry{
			TakenAt: r.when, GridPresent: true, GridVoltage: r.v, BatterySOC: 100}))
	}
	grid(domain.EventGridLost, at(10, 18, 0), 100)
	row(at(10, 18, 30), 95, 500)
	row(at(10, 19, 30), 88, 701)
	grid(domain.EventGridRestored, at(10, 20, 0), 87)
	row(at(10, 21, 0), 90, 300) // the grid is back: not the outage's
	grid(domain.EventGridLost, at(10, 22, 0), 87)
	grid(domain.EventGridLost, at(10, 23, 0), 86)
	now := at(11, 12, 0)

	got, err := states.GridOutages(ctx, invID, at(10, 0, 0), at(12, 0, 0), now)
	mustNoErr(t, "grid outages", err)
	if len(got) != 3 {
		t.Fatalf("outages = %d, want 3", len(got))
	}
	ip := func(p *int) any {
		if p == nil {
			return nil
		}
		return *p
	}
	a, b, c := got[0], got[1], got[2]
	if !a.Began.Equal(at(10, 18, 0)) || a.Minutes() != 120 || a.Ongoing || !a.Restored ||
		ip(a.SOCStart) != 100 || ip(a.SOCEnd) != 87 || a.Samples != 2 || ip(a.SOCMin) != 88 ||
		ip(a.LoadAvgW) != 601 || ip(a.LoadMaxW) != 701 {
		t.Errorf("restored = %+v (soc %v→%v min %v, load %v/%v)", a, ip(a.SOCStart), ip(a.SOCEnd),
			ip(a.SOCMin), ip(a.LoadAvgW), ip(a.LoadMaxW))
	}
	if a.VoltageBefore == nil || *a.VoltageBefore != 196 || a.VoltageAfter == nil || *a.VoltageAfter != 241 {
		t.Errorf("voltage around the outage = %v / %v", a.VoltageBefore, a.VoltageAfter)
	}
	if b.Minutes() != 60 || b.Ongoing || b.Restored || ip(b.SOCStart) != 87 || b.SOCEnd != nil ||
		b.Samples != 0 || b.SOCMin != nil || b.LoadAvgW != nil {
		t.Errorf("missed return = %+v", b)
	}
	// The grid_lost stamped in 2028 (TestInverterDays) is after now: the
	// last outage goes on.
	if !c.Ongoing || c.Restored || !c.Ended.Equal(now) || c.Minutes() != 13*60 || ip(c.SOCStart) != 86 {
		t.Errorf("going on = %+v", c)
	}

	// The outages of TestInverterDays (no charge in their events) begin
	// within the range; the one of the 6th ends at the next grid event.
	early, err := states.GridOutages(ctx, invID, at(5, 0, 0), at(7, 0, 0), now)
	mustNoErr(t, "the outages of the 5th and the 6th", err)
	if len(early) != 3 || early[0].Minutes() != 150 || early[1].Minutes() != 120 || early[0].SOCStart != nil ||
		!early[2].Ended.Equal(at(10, 18, 0)) || early[2].Restored {
		t.Errorf("early outages = %+v", early)
	}
	// [from, to): an outage that began before from is not listed.
	if none, err := states.GridOutages(ctx, invID, at(10, 18, 1), at(10, 21, 0), now); err != nil || len(none) != 0 {
		t.Errorf("outages after 18:01 = %+v, %v", none, err)
	}
}

func TestAssistantLog(t *testing.T) {
	db := newTestDB(t)
	ctx, log := db.ctx, db.repos.AssistantLog
	home := db.newUser(t, 1)
	other := db.newUser(t, 2)
	now := time.Date(2026, 11, 13, 12, 0, 0, 0, time.UTC)
	q := &domain.AssistantRequest{
		UserID: home.ID, ActorID: home.ID, Role: domain.RoleSuperuser, Language: domain.LangRU, AskedAt: now.Add(-time.Hour),
		Question: "Сколько вчера было света?", Answer: "17,3 часа.", Status: "ok", Provider: "gemini", Model: "gemini-3.5-flash",
		PromptVersion: 1, Rounds: 2, PromptTokens: 3500, OutputTokens: 80, Duration: 9 * time.Second,
		Steps: []domain.AssistantStep{
			{N: 1, Round: 1, Tool: "energy_days", Args: map[string]any{"date_from": "2026-11-12", "group_by": "day"},
				Result: "| a |", Rows: 1, Duration: 15 * time.Millisecond},
			{N: 2, Round: 1, Tool: "outages", Result: "Error: x.", Error: "x"},
		},
	}
	mustNoErr(t, "add", log.Add(ctx, q))
	if q.ID == 0 {
		t.Fatal("no id")
	}
	failed := &domain.AssistantRequest{UserID: home.ID, Role: domain.RoleObserver, Language: domain.LangUK, AskedAt: now,
		Question: "?", Status: "timeout", Error: "deadline", Provider: "ollama", Model: "gemma4:12b", PromptVersion: 1,
		Rounds: 1, PromptTokens: 500, Duration: 3 * time.Second}
	mustNoErr(t, "add a failed one", log.Add(ctx, failed))

	list, err := log.List(ctx, home.ID, now.Add(-2*time.Hour), now.Add(time.Minute))
	mustNoErr(t, "list", err)
	if len(list) != 2 || list[0].ID != q.ID || len(list[0].Steps) != 2 || len(list[1].Steps) != 0 {
		t.Fatalf("list = %+v", list)
	}
	got := list[0]
	if got.Question != q.Question || got.Language != domain.LangRU || got.Role != domain.RoleSuperuser || got.ActorID != home.ID ||
		got.Duration != 9*time.Second || got.PromptTokens != 3500 || got.Steps[0].Args["group_by"] != "day" ||
		got.Steps[0].Duration != 15*time.Millisecond || got.Steps[1].Error != "x" || got.Steps[1].Args == nil {
		t.Errorf("logged = %+v / %+v", got, got.Steps)
	}
	if list[1].ActorID != 0 || list[1].Error != "deadline" {
		t.Errorf("failed = %+v", list[1])
	}

	mustNoErr(t, "feedback", log.SetFeedback(ctx, home.ID, q.ID, -1, now))
	if err := log.SetFeedback(ctx, other.ID, q.ID, 1, now); !errors.Is(err, domain.ErrNotFound) {
		t.Errorf("another home's feedback: %v", err)
	}
	st, err := log.Stats(ctx, home.ID, now.Add(-24*time.Hour))
	mustNoErr(t, "stats", err)
	if st.Questions != 2 || st.ByStatus["ok"] != 1 || st.ByStatus["timeout"] != 1 || st.Down != 1 || st.Up != 0 ||
		st.AvgDuration != 6*time.Second || st.AvgTokens != 2040 {
		t.Errorf("stats = %+v", st)
	}
	if st, err := log.Stats(ctx, other.ID, now.Add(-24*time.Hour)); err != nil || st.Questions != 0 {
		t.Errorf("another home's stats = %+v, %v", st, err)
	}

	// The lasting memory: the answered questions of one person, oldest
	// first; not another person's, not the failed ones, not older ones.
	later := &domain.AssistantRequest{UserID: home.ID, ActorID: home.ID, Role: domain.RoleSuperuser, Language: domain.LangEN,
		AskedAt: now.Add(-time.Minute), Question: "and the day before?", Answer: "No data.", Status: "no_data",
		Provider: "gemini", Model: "m", PromptVersion: 7}
	mustNoErr(t, "add a later one", log.Add(ctx, later))
	// What else is logged here for the person is no turn of a conversation.
	voice := &domain.AssistantRequest{UserID: home.ID, ActorID: home.ID, Role: domain.RoleSuperuser, Language: domain.LangEN,
		AskedAt: now.Add(-30 * time.Second), Question: "[voice] 4 s", Answer: "add milk", Status: "ok", Provider: "gemini", Model: "m"}
	mustNoErr(t, "add a voice message", log.Add(ctx, voice))
	recent, err := log.Recent(ctx, home.ID, home.ID, now.Add(-2*time.Hour), 5)
	mustNoErr(t, "recent", err)
	if len(recent) != 2 || recent[0].Question != q.Question || recent[0].Answer != q.Answer || recent[1].ID != later.ID {
		t.Errorf("recent = %+v", recent)
	}
	if last, err := log.Recent(ctx, home.ID, home.ID, now.Add(-2*time.Hour), 1); err != nil || len(last) != 1 || last[0].ID != later.ID {
		t.Errorf("the last one = %+v, %v", last, err)
	}
	if none, err := log.Recent(ctx, home.ID, other.ID, now.Add(-2*time.Hour), 5); err != nil || len(none) != 0 {
		t.Errorf("another person's = %+v, %v", none, err)
	}
	if none, err := log.Recent(ctx, home.ID, home.ID, now, 5); err != nil || len(none) != 0 {
		t.Errorf("since now = %+v, %v", none, err)
	}
	_, err = db.pool.Exec(ctx, "DELETE FROM assistant_requests WHERE id IN ($1, $2)", later.ID, voice.ID)
	mustNoErr(t, "forget the later one", err)

	// Pruned with the journal: the default 3 months.
	old := &domain.AssistantRequest{UserID: home.ID, Language: domain.LangEN, AskedAt: now.AddDate(0, -4, 0), Question: "old",
		Status: "ok", Provider: "gemini", Model: "m", Steps: []domain.AssistantStep{{N: 1, Tool: "home_now"}}}
	mustNoErr(t, "add an old one", log.Add(ctx, old))
	_, err = db.repos.Journal.Prune(ctx, now)
	mustNoErr(t, "prune", err)
	if n := db.count(t, "assistant_requests", "TRUE"); n != 2 {
		t.Errorf("questions after the prune = %d", n)
	}
	if n := db.count(t, "assistant_steps", "request_id = $1", old.ID); n != 0 {
		t.Errorf("steps of the pruned question = %d", n)
	}
}

func TestUserDigest(t *testing.T) {
	db := newTestDB(t)
	ctx, users := db.ctx, db.repos.Users
	u := db.newUser(t, 1)
	if u.DigestEnabled || u.DigestHour != domain.DefaultDigestHour || !reflect.DeepEqual(u.DigestParts, domain.DefaultDigestParts) {
		t.Fatalf("a new user's digest = %v %d %v", u.DigestEnabled, u.DigestHour, u.DigestParts)
	}
	parts := []domain.DigestPart{domain.DigestWeather, domain.DigestTip, domain.DigestHolidays}
	mustNoErr(t, "set digest", users.SetDigest(ctx, u.ID, true, 7, parts))
	got, err := users.GetByID(ctx, u.ID)
	mustNoErr(t, "get", err)
	if !got.DigestEnabled || got.DigestHour != 7 || !reflect.DeepEqual(got.DigestParts, parts) {
		t.Errorf("stored digest = %v %d %v", got.DigestEnabled, got.DigestHour, got.DigestParts)
	}
	mustNoErr(t, "no parts", users.SetDigest(ctx, u.ID, true, 7, nil))
	if got, _ := users.GetByID(ctx, u.ID); len(got.DigestParts) != 0 {
		t.Errorf("parts after clearing = %v", got.DigestParts)
	}
	mustErrIs(t, "hour 24", users.SetDigest(ctx, u.ID, true, 24, parts), domain.ErrValidation)
	if u.EveningEnabled || u.EveningHour != domain.DefaultEveningHour || !reflect.DeepEqual(u.EveningParts, domain.DefaultEveningParts) {
		t.Errorf("a new user's evening digest = %v %d %v", u.EveningEnabled, u.EveningHour, u.EveningParts)
	}
	evening := []domain.DigestPart{domain.DigestWeather, domain.DigestEvents}
	mustNoErr(t, "set evening", users.SetEvening(ctx, u.ID, true, 22, evening))
	if got, err := users.GetByID(ctx, u.ID); err != nil || !got.EveningEnabled || got.EveningHour != 22 || !reflect.DeepEqual(got.EveningParts, evening) {
		t.Errorf("stored evening = %+v, %v", got, err)
	}
	mustErrIs(t, "unknown user", users.SetDigest(ctx, 9999, true, 7, parts), domain.ErrNotFound)

	// The style: calm for a new person, lively once chosen, nothing else.
	if u.DigestStyle != domain.DigestCalm {
		t.Errorf("a new user's digest style = %q", u.DigestStyle)
	}
	mustNoErr(t, "set style", users.SetDigestStyle(ctx, u.ID, domain.DigestLively))
	if got, err := users.GetByID(ctx, u.ID); err != nil || got.DigestStyle != domain.DigestLively {
		t.Errorf("stored style = %+v, %v", got, err)
	}
	if err := users.SetDigestStyle(ctx, u.ID, "loud"); err == nil {
		t.Error("an unknown style stored")
	}
	mustErrIs(t, "style of an unknown user", users.SetDigestStyle(ctx, 9999, domain.DigestCalm), domain.ErrNotFound)
}

func TestItems(t *testing.T) {
	db := newTestDB(t)
	ctx, items := db.ctx, db.repos.Items
	home := db.newUser(t, 1)
	other := db.newUser(t, 2)
	day := func(d int) time.Time { return time.Date(2026, 12, d, 0, 0, 0, 0, time.UTC) }
	add := func(i *domain.HomeItem) *domain.HomeItem {
		t.Helper()
		i.HomeID, i.CreatedBy = home.ID, home.ID
		mustNoErr(t, "add "+i.Text, items.Add(ctx, i))
		return i
	}
	guests := add(&domain.HomeItem{Kind: domain.ItemPlan, Text: "Guests", Date: day(20), Time: 18 * 60})
	add(&domain.HomeItem{Kind: domain.ItemPlan, Text: "New Year", Date: day(31), Time: -1})
	add(&domain.HomeItem{Kind: domain.ItemPlan, Text: "Buy a tree", Time: -1})
	add(&domain.HomeItem{Kind: domain.ItemPlan, Text: "Past", Date: day(1), Time: -1})
	own := add(&domain.HomeItem{Kind: domain.ItemPlan, Text: "My doctor", Date: day(20), Time: 9 * 60, OwnerID: home.ID})
	milk := add(&domain.HomeItem{Kind: domain.ItemShopping, Text: "Milk", Time: -1})
	add(&domain.HomeItem{Kind: domain.ItemShopping, Text: "Bread", Time: -1})

	names := func(l []*domain.HomeItem) string {
		var s []string
		for _, i := range l {
			s = append(s, i.Text)
		}
		return strings.Join(s, ",")
	}
	plans, err := items.List(ctx, domain.ItemFilter{HomeID: home.ID, Viewer: home.ID, Kind: domain.ItemPlan, From: day(5), Undated: true})
	mustNoErr(t, "plans", err)
	if names(plans) != "My doctor,Guests,New Year,Buy a tree" {
		t.Errorf("plans from the 5th = %s", names(plans))
	}
	if plans[1].Time != 18*60 || !plans[1].Date.Equal(day(20)) || plans[3].HasDate() || plans[0].OwnerID != home.ID {
		t.Errorf("plan fields = %+v / %+v", plans[1], plans[3])
	}
	// Another person of the home does not see the owner's own plan.
	theirs, _ := items.List(ctx, domain.ItemFilter{HomeID: home.ID, Viewer: other.ID, Kind: domain.ItemPlan, From: day(20), To: day(20)})
	if names(theirs) != "Guests" {
		t.Errorf("the 20th for another person = %s", names(theirs))
	}

	guests.Text, guests.Date, guests.Time = "Guests and a movie", day(21), -1
	mustNoErr(t, "update", items.Update(ctx, guests))
	got, err := items.Get(ctx, home.ID, guests.ID)
	mustNoErr(t, "get", err)
	if got.Text != "Guests and a movie" || !got.Date.Equal(day(21)) || got.HasTime() {
		t.Errorf("updated = %+v", got)
	}

	milk.Done, milk.DoneAt = true, time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
	mustNoErr(t, "tick", items.Update(ctx, milk))
	open, _ := items.List(ctx, domain.ItemFilter{HomeID: home.ID, Viewer: home.ID, Kind: domain.ItemShopping})
	all, _ := items.List(ctx, domain.ItemFilter{HomeID: home.ID, Viewer: home.ID, Kind: domain.ItemShopping, WithDone: true})
	if names(open) != "Bread" || names(all) != "Milk,Bread" {
		t.Errorf("shopping open %s, all %s", names(open), names(all))
	}
	if n, err := items.ClearDone(ctx, home.ID, home.ID, domain.ItemShopping); err != nil || n != 1 {
		t.Errorf("cleared %d, %v", n, err)
	}
	mustNoErr(t, "delete", items.Delete(ctx, home.ID, own.ID))
	if _, err := items.Get(ctx, home.ID, own.ID); !errors.Is(err, domain.ErrNotFound) {
		t.Errorf("deleted item: %v", err)
	}
	if err := items.Delete(ctx, other.ID, guests.ID); !errors.Is(err, domain.ErrNotFound) {
		t.Errorf("another home deleted it: %v", err)
	}
	mustErrIs(t, "empty text", items.Add(ctx, &domain.HomeItem{HomeID: home.ID, Kind: domain.ItemPlan, Time: -1}), domain.ErrValidation)

	// Pruned: the past plan (3 months) and nothing else yet.
	_, err = db.repos.Journal.Prune(ctx, time.Date(2027, 3, 15, 0, 0, 0, 0, time.UTC))
	mustNoErr(t, "prune", err)
	if n := db.count(t, "home_items", "text = 'Past'"); n != 0 {
		t.Errorf("the past plan is kept")
	}
	if n := db.count(t, "home_items", "text = 'Bread'"); n != 1 {
		t.Errorf("an open entry was pruned")
	}
}
