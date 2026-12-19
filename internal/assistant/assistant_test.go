package assistant

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Octanium91/home-bot-go/internal/domain"
	"github.com/Octanium91/home-bot-go/internal/llm"
	"github.com/Octanium91/home-bot-go/internal/ocr"
)

// scripted is a model that answers with the replies given, in turn, and
// records what it was sent.
type scripted struct {
	replies []llm.Message
	err     error
	// errs fail the first calls, one each.
	errs  []error
	sent  [][]llm.Message
	tools [][]string
	// provider is the provider it says it is ("": the home server); opts
	// the options of every request; urlFailed what its replies tell of a
	// page they were to fetch.
	provider  string
	opts      []llm.Options
	urlFailed bool
}

func (s *scripted) Name() string {
	if s.provider != "" {
		return s.provider
	}
	return "ollama"
}
func (s *scripted) Model() string { return "test-model" }
func (s *scripted) Chat(_ context.Context, msgs []llm.Message, tools []llm.Tool, opts llm.Options) (*llm.Reply, error) {
	s.sent = append(s.sent, slices.Clone(msgs))
	s.opts = append(s.opts, opts)
	names := make([]string, len(tools))
	for i, t := range tools {
		names[i] = t.Name
	}
	s.tools = append(s.tools, names)
	if len(s.errs) > 0 {
		err := s.errs[0]
		s.errs = s.errs[1:]
		return nil, err
	}
	if s.err != nil {
		return nil, s.err
	}
	if len(s.replies) == 0 {
		return &llm.Reply{Message: llm.Message{Role: llm.RoleAssistant}}, nil
	}
	r := s.replies[0]
	s.replies = s.replies[1:]
	r.Role = llm.RoleAssistant
	return &llm.Reply{Message: r, Usage: llm.Usage{PromptTokens: 1000, OutputTokens: 20}, URLFailed: s.urlFailed && opts.URLContext}, nil
}

func call(name string, args map[string]any) llm.Message {
	return llm.Message{ToolCalls: []llm.ToolCall{{Name: name, Args: args}}}
}

// --- fakes of the repositories ---------------------------------------------

type fakeInverters struct {
	domain.InverterRepository
	list []*domain.Inverter
}

func (f *fakeInverters) ListByUser(context.Context, int64) ([]*domain.Inverter, error) {
	return f.list, nil
}

type fakeStates struct {
	domain.InverterStateRepository
	states  map[int64]*domain.InverterState
	days    []*domain.InverterDay
	outages []*domain.GridOutage
	// buckets answer VoltageBuckets by grouping; voltageQ are the asks.
	buckets  map[string][]*domain.VoltageBucket
	voltageQ []domain.VoltageQuery
}

func (f *fakeStates) Get(_ context.Context, id int64) (*domain.InverterState, error) {
	if st, ok := f.states[id]; ok {
		return st, nil
	}
	return nil, domain.ErrNotFound
}

func (f *fakeStates) Days(_ context.Context, _ int64, since, until time.Time) ([]*domain.InverterDay, error) {
	var out []*domain.InverterDay
	for _, d := range f.days {
		day := d.Day.Format(time.DateOnly)
		if day >= since.Format(time.DateOnly) && day <= until.Format(time.DateOnly) {
			out = append(out, d)
		}
	}
	return out, nil
}

func (f *fakeStates) GridOutages(_ context.Context, _ int64, from, to, _ time.Time) ([]*domain.GridOutage, error) {
	var out []*domain.GridOutage
	for _, o := range f.outages {
		if !o.Began.Before(from) && o.Began.Before(to) {
			out = append(out, o)
		}
	}
	return out, nil
}

func (f *fakeStates) VoltageBuckets(_ context.Context, _ int64, q domain.VoltageQuery) ([]*domain.VoltageBucket, error) {
	f.voltageQ = append(f.voltageQ, q)
	return f.buckets[q.By], nil
}

type fakeSettings struct{ domain.HomeSettingsRepository }

func (fakeSettings) Get(_ context.Context, id int64) (*domain.HomeSettings, error) {
	s := domain.DefaultHomeSettings(id)
	s.Meters = []domain.MeterType{domain.MeterGas}
	return s, nil
}

type fakeJournal struct {
	domain.JournalRepository
	entries []*domain.JournalEntry
	added   []*domain.JournalEntry
}

func (f *fakeJournal) Add(_ context.Context, e *domain.JournalEntry) error {
	f.added = append(f.added, e)
	return nil
}

func (f *fakeJournal) List(_ context.Context, _ int64, from, to time.Time, _ ...string) ([]*domain.JournalEntry, error) {
	var out []*domain.JournalEntry
	for _, e := range f.entries {
		if !e.OccurredAt.Before(from) && e.OccurredAt.Before(to) {
			out = append(out, e)
		}
	}
	return out, nil
}

type fakePayments struct {
	domain.PaymentRepository
	list []*domain.Payment
}

func (f *fakePayments) List(context.Context, domain.PaymentFilter) ([]*domain.Payment, error) {
	return f.list, nil
}

type fakeMeters struct {
	domain.MeterReadingRepository
	hist []*domain.MeterReading // newest first
}

func (f *fakeMeters) History(context.Context, int64, domain.MeterType, int) ([]*domain.MeterReading, error) {
	return f.hist, nil
}

type fakeBattery struct{}

func (fakeBattery) BatteryKWh(context.Context, int64) (float64, bool) { return 15, true }

// --- the fixture -------------------------------------------------------------

var kyiv = func() *time.Location {
	loc, err := time.LoadLocation("Europe/Kyiv")
	if err != nil {
		panic(err)
	}
	return loc
}()

// at is a moment of November 2026 in Kyiv.
func at(day, hour, minute int) time.Time { return time.Date(2026, 11, day, hour, minute, 0, 0, kyiv) }

func ip(v int) *int          { return &v }
func fp(v float64) *float64  { return &v }
func dayUTC(d int) time.Time { return time.Date(2026, 11, d, 0, 0, 0, 0, time.UTC) }
func energy(load, grid, out, in float64) map[domain.EnergyCounter]float64 {
	return map[domain.EnergyCounter]float64{domain.CounterLoad: load, domain.CounterGridImport: grid,
		domain.CounterBatteryDischarge: out, domain.CounterBatteryCharge: in}
}

type fixture struct {
	a        *Assistant
	home     *domain.User
	observer *domain.User
	states   *fakeStates
}

// newFixture: Friday 2026-11-13 12:00 in Kyiv, one inverter, three day
// summaries (the 11th, the 12th and today), three outages.
func newFixture() *fixture {
	inv := &domain.Inverter{ID: 7, UserID: 1, Name: "Deye", Model: "AI-W5.1", RatedPowerW: 8000, Enabled: true}
	states := &fakeStates{
		states: map[int64]*domain.InverterState{7: {InverterID: 7, GridPresent: true,
			Last: &domain.Telemetry{TakenAt: at(13, 11, 59), BatterySOC: 80, LoadPowerW: 600, GridPresent: true, GridVoltage: 229.6, TempC: 51}}},
		days: []*domain.InverterDay{
			{Day: dayUTC(11), Outages: 3, OffGridMinutes: 396, LongestOutageMinutes: 200, Energy: energy(16.7, 20.8, 4.2, 6.7),
				GridVoltageMin: fp(210), GridVoltageAvg: fp(224), GridVoltageMax: fp(240), VoltageEpisodes: 2},
			{Day: dayUTC(12), Outages: 4, OffGridMinutes: 400, LongestOutageMinutes: 145, Energy: energy(12.1, 15, 4.3, 5.7),
				GridVoltageMin: fp(215), GridVoltageAvg: fp(227), GridVoltageMax: fp(238)},
			{Day: dayUTC(13), Outages: 1, OffGridMinutes: 60, LongestOutageMinutes: 60, Energy: energy(5, 6, 1, 1.5)},
		},
		outages: []*domain.GridOutage{
			{Began: at(12, 7, 12), Ended: at(12, 9, 2), Restored: true, SOCStart: ip(100), SOCEnd: ip(96), SOCMin: ip(96), LoadAvgW: ip(300), Samples: 110},
			{Began: at(12, 12, 37), Ended: at(12, 15, 2), Restored: true, SOCStart: ip(100), SOCEnd: ip(93), SOCMin: ip(92), LoadAvgW: ip(500), Samples: 145},
			{Began: at(13, 9, 0), Ended: at(13, 10, 0), Restored: true, SOCStart: ip(100), SOCEnd: ip(97), Samples: 0},
		},
	}
	repos := &domain.Repositories{
		Inverters:      &fakeInverters{list: []*domain.Inverter{inv}},
		InverterStates: states,
		HomeSettings:   fakeSettings{},
		Journal: &fakeJournal{entries: []*domain.JournalEntry{
			{Category: domain.JournalConnectivity, Type: domain.EntryTelegramOffline, OccurredAt: at(11, 22, 12), Details: map[string]any{"minutes": 3}},
			{Category: domain.JournalFinance, Type: domain.EntryBillAdded, OccurredAt: at(12, 10, 0), Details: map[string]any{"amount": "4560.03 UAH"}},
		}},
		Payments: &fakePayments{list: []*domain.Payment{
			{Kind: domain.PaymentRent, Category: "rent", Amount: 5000000, Currency: domain.CurrencyUAH, Period: domain.Period{Year: 2026, Month: 10}, PaidAt: at(1, 12, 0).AddDate(0, -1, 0)},
			{Kind: domain.PaymentUtility, Category: "utilities", Amount: 456003, Currency: domain.CurrencyUAH, Period: domain.Period{Year: 2026, Month: 9}, PaidAt: at(1, 12, 0).AddDate(0, 0, -5)},
		}},
		MeterReadings: &fakeMeters{hist: []*domain.MeterReading{
			{Meter: domain.MeterGas, Value: 1150.5, Period: domain.Period{Year: 2026, Month: 10}},
			{Meter: domain.MeterGas, Value: 1000, Period: domain.Period{Year: 2026, Month: 9}},
		}},
	}
	a := New(repos, fakeBattery{}, nil)
	a.now = func() time.Time { return at(13, 12, 0) }
	home := &domain.User{ID: 1, Role: domain.RoleSuperuser, Language: domain.LangRU, Timezone: "Europe/Kyiv"}
	observer := &domain.User{ID: 2, HomeID: 1, Role: domain.RoleObserver, Language: domain.LangUK, Timezone: "Europe/Kyiv"}
	return &fixture{a: a, home: home, observer: observer, states: states}
}

func (f *fixture) ask(model *scripted, actor *domain.User, q string) *Result {
	return f.a.Ask(context.Background(), Request{Home: f.home, Actor: actor, Question: q, Model: model})
}

// --- the tests ---------------------------------------------------------------

func TestAskWithTools(t *testing.T) {
	f := newFixture()
	m := &scripted{replies: []llm.Message{
		call("outages", map[string]any{"date_from": "2026-11-12", "date_to": "2026-11-12"}),
		{Content: "Вчера было 2 отключения."},
	}}
	r := f.ask(m, f.home, "  Сколько раз вчера выключали свет?  ")
	if r.Status != StatusOK || r.Answer != "Вчера было 2 отключения." || r.Rounds != 2 || len(r.Steps) != 1 {
		t.Fatalf("result = %+v", r)
	}
	if r.Usage != (llm.Usage{PromptTokens: 2000, OutputTokens: 40}) || r.Provider != "ollama" || r.Model != "test-model" || r.PromptVersion != PromptVersion {
		t.Errorf("usage %+v, provider %s/%s, version %d", r.Usage, r.Provider, r.Model, r.PromptVersion)
	}
	s := r.Steps[0]
	if s.Tool != "outages" || s.Err != "" || s.Rows != 2 || s.Truncated || s.Round != 1 {
		t.Errorf("step = %+v", s)
	}
	for _, want := range []string{"Outages that began 2026-11-12 to 2026-11-12: 2, without grid 4.3 h in total, 128 min on average, the longest 145 min",
		"The lowest battery charge during them: 92%.", "| 2026-11-12 12:37 Thu | 2026-11-12 15:02 Thu | 145 | 100 | 93 | 92 | 500 |"} {
		if !strings.Contains(s.Result, want) {
			t.Errorf("the result lacks %q:\n%s", want, s.Result)
		}
	}
	// The second request carries the call and its result; the question is trimmed.
	second := m.sent[1]
	if len(second) != 4 || second[1].Content != "Сколько раз вчера выключали свет?" || second[3].Role != llm.RoleTool ||
		second[3].ToolName != "outages" || second[3].Content != s.Result {
		t.Errorf("second request = %+v", second)
	}
	sys := second[0].Content
	for _, want := range []string{"Now: Friday 2026-11-13 12:00", "Yesterday: 2026-11-12.", "This week: 2026-11-09 to 2026-11-15.",
		"Last week: 2026-11-02 to 2026-11-08.", "Last month: 2026-10-01 to 2026-10-31.", "Answer in Russian", `inverter "Deye" (AI-W5.1, 8000 W, no solar panels`} {
		if !strings.Contains(sys, want) {
			t.Errorf("the system prompt lacks %q:\n%s", want, sys)
		}
	}
}

func TestAskNoDataAndArgErrors(t *testing.T) {
	f := newFixture()
	m := &scripted{replies: []llm.Message{
		call("energy_days", map[string]any{"date_from": "13.11.2026", "date_to": "2026-11-13"}),
		{Content: "Таких данных нет. " + noDataMarker},
	}}
	r := f.ask(m, f.home, "Какая будет погода?")
	if r.Status != StatusNoData || r.Answer != "Таких данных нет." {
		t.Errorf("result = %+v", r)
	}
	if s := r.Steps[0]; s.Err != `date_from must be YYYY-MM-DD, got "13.11.2026"` || !strings.HasPrefix(s.Result, "Error: date_from") {
		t.Errorf("step = %+v", s)
	}
}

func TestAskObserverHasNoMoney(t *testing.T) {
	f := newFixture()
	m := &scripted{replies: []llm.Message{
		call("payments", map[string]any{"month_from": "2026-10", "month_to": "2026-10"}),
		call("journal", map[string]any{"date_from": "2026-11-11", "date_to": "2026-11-13", "category": "finance"}),
		call("journal", map[string]any{"date_from": "2026-11-11", "date_to": "2026-11-13"}),
		{Content: "Нет доступа."},
	}}
	r := f.ask(m, f.observer, "Скільки заплатили?")
	if slices.Contains(m.tools[0], "payments") || slices.Contains(m.tools[0], "meter_readings") || !slices.Contains(m.tools[0], "outages") {
		t.Errorf("tools of an observer = %v", m.tools[0])
	}
	if len(r.Steps) != 3 || r.Steps[0].Err != "unknown tool" || r.Steps[1].Err != "the finance entries are not available to this person" {
		t.Fatalf("steps = %+v", r.Steps)
	}
	if res := r.Steps[2].Result; strings.Contains(res, "bill_added") || !strings.Contains(res, "telegram_offline") {
		t.Errorf("the journal of an observer:\n%s", res)
	}
	if !strings.Contains(m.sent[0][0].Content, "Answer in Ukrainian") || !strings.Contains(m.sent[0][0].Content, "does not see the money") {
		t.Errorf("system prompt of an observer:\n%s", m.sent[0][0].Content)
	}
}

func TestAskRoundsAndErrors(t *testing.T) {
	f := newFixture()
	busy := &scripted{}
	for range maxRounds {
		busy.replies = append(busy.replies, call("home_now", nil))
	}
	r := f.ask(busy, f.home, "?")
	if r.Status != StatusNoAnswer || r.Rounds != maxRounds || len(r.Steps) != maxRounds-1 {
		t.Errorf("a model that never answers: %+v", r)
	}
	last := busy.sent[maxRounds-1]
	if !strings.HasPrefix(last[len(last)-1].Content, "Answer now") {
		t.Errorf("the last round = %+v", last[len(last)-1])
	}

	r = f.ask(&scripted{err: errors.New("boom")}, f.home, "?")
	if r.Status != StatusError || r.Err == nil {
		t.Errorf("model error: %+v", r)
	}
	r = f.ask(&scripted{err: context.DeadlineExceeded}, f.home, "?")
	if r.Status != StatusTimeout {
		t.Errorf("deadline: %+v", r)
	}
}

func TestEnergyDays(t *testing.T) {
	f := newFixture()
	e, err := f.a.newEnv(context.Background(), Request{Home: f.home, Actor: f.home})
	if err != nil {
		t.Fatal(err)
	}
	tbl, err := toolEnergyDays(context.Background(), e, map[string]any{"date_from": "2026-11-11", "date_to": "2026-11-13"})
	if err != nil {
		t.Fatal(err)
	}
	out := tbl.String()
	// Today counts its 12 hours so far: 11 h with grid, 1 h without.
	for _, want := range []string{
		"2026-11-11 to 2026-11-13: 3 of 3 days have data. Totals: with grid 45.7 h, without grid 14.3 h, 8 outages, longest 200 min, house 33.8 kWh, from grid 41.8 kWh, battery gave 9.5 kWh, battery took 13.9 kWh.",
		"| period | weekday | days | grid_h | no_grid_h |",
		"| 2026-11-11 (the day before yesterday) | Wed | 1 | 17.4 | 6.6 | 3 | 200 | 16.7 | 20.8 | 4.2 | 6.7 | 210 | 224 | 240 | 2 |",
		"| 2026-11-13 (today) | Fri | 1 | 11 | 1 | 1 | 60 | 5 | 6 | 1 | 1.5 | — | — | — | 0 |",
		"Grid voltage 210 to 240 V (average 225.5), left the norm 207-253 V 2 times",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("lacks %q:\n%s", want, out)
		}
	}
	week, err := toolEnergyDays(context.Background(), e, map[string]any{"date_from": "2026-11-11", "date_to": "2026-11-13", "group_by": "week"})
	if err != nil || len(week.rows) != 1 || week.rows[0][0] != "2026-11-09 to 2026-11-15 (this week)" || week.rows[0][1] != "3" {
		t.Errorf("by week = %+v, %v", week, err)
	}
	if _, err := toolEnergyDays(context.Background(), e, map[string]any{"date_from": "2026-11-11", "date_to": "2026-11-13", "group_by": "year"}); err == nil {
		t.Error("group_by year accepted")
	}
}

func TestBatteryPaymentsMeters(t *testing.T) {
	f := newFixture()
	e, err := f.a.newEnv(context.Background(), Request{Home: f.home, Actor: f.home})
	if err != nil {
		t.Fatal(err)
	}
	bat, err := toolBattery(context.Background(), e, map[string]any{"load_w": 1000.0})
	if err != nil {
		t.Fatal(err)
	}
	out := bat.String()
	// 15 kWh at 80% = 12 kWh: 20 h at 600 W, 12 h at 1000 W; the outages
	// of the last 14 days averaged (300·110 + 500·145) / 255 = 414 W.
	for _, want := range []string{"usable energy 15 kWh, charge 80% (about 12 kWh left)", "| Deye | now | 600 | 20 |",
		"| Deye | average during outages of the last 14 days | 414 | 29 |", "| Deye | asked | 1000 | 12 |"} {
		if !strings.Contains(out, want) {
			t.Errorf("battery lacks %q:\n%s", want, out)
		}
	}
	pay, err := toolPayments(context.Background(), e, map[string]any{"month_from": "2026-09", "month_to": "2026-10"})
	if err != nil || !strings.Contains(pay.String(), "Totals: UAH 54560.03; rent UAH 50000.00; utility UAH 4560.03.") {
		t.Errorf("payments = %v\n%s", err, pay)
	}
	// October: the rent for October and the September bill paid on 27 October.
	oct, err := toolPayments(context.Background(), e, map[string]any{"month_from": "2026-10", "month_to": "2026-10"})
	if err != nil || len(oct.rows) != 2 {
		t.Errorf("October = %v\n%s", err, oct)
	}
	if nov, err := toolPayments(context.Background(), e, map[string]any{"month_from": "2026-11", "month_to": "2026-11"}); err != nil || len(nov.rows) != 0 {
		t.Errorf("November = %v\n%s", err, nov)
	}
	met, err := toolMeters(context.Background(), e, map[string]any{})
	if err != nil || !strings.Contains(met.String(), "| gas | 2026-10 | 1150.5 | m3 | 150.5 | no |") {
		t.Errorf("meters = %v\n%s", err, met)
	}
}

func TestTable(t *testing.T) {
	tb := &table{headers: []string{"a", "b"}}
	tb.note("Sum: %d.", 6)
	for i := range 5 {
		tb.add(string(rune('0'+i)), "x|y")
	}
	tb.keepFirst(2)
	want := "Sum: 6.\nShown 2 of 5 rows; the summary above covers all of them.\n\n| a | b |\n|---|---|\n| 0 | x/y |\n| 1 | x/y |"
	if got := tb.String(); got != want || tb.rowCount() != 5 {
		t.Errorf("table =\n%s\nwant\n%s", got, want)
	}
}

func TestQuestionLanguage(t *testing.T) {
	for q, want := range map[string]domain.Language{
		"Сколько вчера было света?":                domain.LangRU,
		"Скільки годин не було світла?":            domain.LangUK,
		"How long was the power out?":              domain.LangEN,
		"Сейчас есть свет? Сколько заряд батареи?": domain.LangRU,
		"Як справи вдома?":                         domain.LangUK,
		"Свет?":                                    domain.LangUK, // too short: the person's language
		"12345":                                    domain.LangUK,
		"Що з батареєю? Ты где?":                   domain.LangUK, // both: the person's language
	} {
		if got := questionLanguage(q, domain.LangUK); got != want {
			t.Errorf("questionLanguage(%q) = %s, want %s", q, got, want)
		}
	}
}

type fakeLog struct {
	domain.AssistantLogRepository
	added    []*domain.AssistantRequest
	feedback []int
}

func (f *fakeLog) Add(_ context.Context, r *domain.AssistantRequest) error {
	r.ID = int64(len(f.added) + 100)
	f.added = append(f.added, r)
	return nil
}

func (f *fakeLog) SetFeedback(_ context.Context, _, _ int64, fb int, _ time.Time) error {
	f.feedback = append(f.feedback, fb)
	return nil
}

func TestAskIsLogged(t *testing.T) {
	f := newFixture()
	log := &fakeLog{}
	f.a.repos.AssistantLog = log
	m := &scripted{replies: []llm.Message{
		call("home_now", nil),
		{Content: "Свет есть."},
	}}
	r := f.ask(m, f.observer, " Сейчас есть свет? Сколько заряд батареи? ")
	if r.ID != 100 || len(log.added) != 1 {
		t.Fatalf("result %+v, logged %d", r, len(log.added))
	}
	q := log.added[0]
	if q.UserID != f.home.ID || q.ActorID != f.observer.ID || q.Role != domain.RoleObserver || q.Language != domain.LangRU ||
		q.Question != "Сейчас есть свет? Сколько заряд батареи?" || q.Answer != "Свет есть." || q.Status != "ok" ||
		q.Provider != "ollama" || q.Model != "test-model" || q.PromptVersion != PromptVersion || q.Rounds != 2 ||
		q.PromptTokens != 2000 || !q.AskedAt.Equal(at(13, 12, 0)) {
		t.Errorf("logged = %+v", q)
	}
	if len(q.Steps) != 1 || q.Steps[0].N != 1 || q.Steps[0].Tool != "home_now" || q.Steps[0].Rows == 0 || q.Steps[0].Result == "" {
		t.Errorf("steps = %+v", q.Steps)
	}
	f.ask(&scripted{err: errors.New("boom")}, f.home, "?")
	if len(log.added) != 2 || log.added[1].Status != "error" || log.added[1].Error != "boom" {
		t.Errorf("failure logged = %+v", log.added[1])
	}
	if err := f.a.Feedback(context.Background(), f.home.ID, r.ID, -1); err != nil || len(log.feedback) != 1 || log.feedback[0] != -1 {
		t.Errorf("feedback = %v, %v", err, log.feedback)
	}
}

// quotaErr is a 429 that says how long to wait.
type quotaErr struct{ d time.Duration }

func (e quotaErr) Error() string             { return "quota" }
func (e quotaErr) Unwrap() error             { return ocr.ErrQuota }
func (e quotaErr) RetryAfter() time.Duration { return e.d }

func TestAskRetries(t *testing.T) {
	f := newFixture()
	var slept []time.Duration
	f.a.sleep = func(_ context.Context, d time.Duration) error { slept = append(slept, d); return nil }

	m := &scripted{errs: []error{quotaErr{16 * time.Second}}, replies: []llm.Message{{Content: "Да."}}}
	r := f.ask(m, f.home, "?")
	if r.Status != StatusOK || r.Retries != 1 || len(slept) != 1 || slept[0] != 17*time.Second {
		t.Errorf("after a quota: %+v, slept %v", r, slept)
	}

	slept = nil
	r = f.ask(&scripted{errs: []error{quotaErr{time.Minute}}}, f.home, "?")
	if r.Status != StatusError || r.Retries != 0 || len(slept) != 0 {
		t.Errorf("a quota for a minute: %+v, slept %v", r, slept)
	}

	slept = nil
	busy := fmt.Errorf("503: %w", ocr.ErrUnavailable)
	r = f.ask(&scripted{errs: []error{busy, busy, busy}}, f.home, "?")
	if r.Status != StatusError || r.Retries != 2 || len(slept) != 2 || slept[0] != 2*time.Second || slept[1] != 5*time.Second {
		t.Errorf("a busy model: %+v, slept %v", r, slept)
	}

	slept = nil
	r = f.ask(&scripted{errs: []error{errors.New("bad request")}}, f.home, "?")
	if r.Status != StatusError || len(slept) != 0 {
		t.Errorf("another error is not retried: %+v", r)
	}
}
