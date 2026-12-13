package telegram

import (
	"context"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Octanium91/home-bot-go/internal/domain"
)

type fixedDays struct {
	domain.InverterStateRepository
	days []*domain.InverterDay
}

func (r fixedDays) Days(context.Context, int64, time.Time, time.Time) ([]*domain.InverterDay, error) {
	return r.days, nil
}

func TestVoltageReport(t *testing.T) {
	tb := newTestBot(t)
	onboardWithoutInverter(t, tb)
	ctx := context.Background()
	user := tb.user(t)
	inv, err := tb.deps.Inverters.AddDiscovered(ctx, user.ID, sampleDevice(), "Garage")
	if err != nil {
		t.Fatal(err)
	}
	f := func(v float64) *float64 { return &v }
	day := func(d int) time.Time { return time.Date(2026, 3, d, 0, 0, 0, 0, time.UTC) }
	tb.deps.Repos.InverterStates = fixedDays{days: []*domain.InverterDay{
		{Day: day(8), GridVoltageMin: f(212.4), GridVoltageAvg: f(224), GridVoltageMax: f(236)},
		{Day: day(9), GridVoltageMin: f(184.2), GridVoltageAvg: f(216.6), GridVoltageMax: f(233), VoltageEpisodes: 3},
		{Day: day(10)}, // no voltage yet
	}}
	journal := &memJournal{}
	tb.deps.Repos.Journal = journal
	at := time.Date(2026, 3, 9, 14, 40, 0, 0, time.UTC) // 16:40 in Kyiv
	_ = journal.Add(ctx, &domain.JournalEntry{UserID: user.ID, InverterID: inv.ID, Category: domain.JournalInverter,
		Type: string(domain.EventGridVoltage), OccurredAt: at,
		Details: map[string]any{"voltage_v": 187.4, "before_v": 221.0, "kind": "low", "quiet": false}})
	_ = journal.Add(ctx, &domain.JournalEntry{UserID: user.ID, InverterID: inv.ID, Category: domain.JournalInverter,
		Type: string(domain.EventGridVoltageNormal), OccurredAt: at.Add(14 * time.Minute),
		Details: map[string]any{"voltage_v": 219.0, "min_v": 184.2, "max_v": 205.0, "minutes": float64(12)}})
	_ = journal.Add(ctx, &domain.JournalEntry{UserID: user.ID, InverterID: inv.ID, Category: domain.JournalInverter,
		Type: string(domain.EventGridVoltage), OccurredAt: at.Add(3 * time.Hour),
		Details: map[string]any{"voltage_v": 256.0, "kind": "high", "quiet": true}})

	text := tb.voltageReport(ctx, domain.LangUK, user, inv, tb.now())
	for _, want := range []string{
		"⚡ Напруга мережі · Garage\nНорма: 207–253 В",
		"По днях, найнижча · середня · найвища:\n09.03 пн: 184 · 217 · 233 В ⚠️, поза нормою 3 рази\n08.03 нд: 212 · 224 · 236 В\n",
		"Останні виходи за норму:\n09.03 19:40 піднялася до 256 В\n09.03 16:40 впала до 187 В (було 221 В), тривало 12 хв, 184–205 В",
		"імпульси в частки секунди — ні",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("report lacks %q:\n%s", want, text)
		}
	}
	if kb := tb.statusKeyboard(domain.LangUK, inv.ID, false); len(kb.InlineKeyboard) != 2 ||
		kb.InlineKeyboard[1][0].CallbackData != cbVoltage+strconv.FormatInt(inv.ID, 10) {
		t.Errorf("status keyboard = %+v", kb.InlineKeyboard)
	}

	// Nothing yet: the report says so.
	tb.deps.Repos.InverterStates = fixedDays{}
	tb.deps.Repos.Journal = &memJournal{}
	text = tb.voltageReport(ctx, domain.LangEN, user, inv, tb.now())
	if !strings.Contains(text, "No days yet.") || !strings.Contains(text, "None recorded.") {
		t.Errorf("empty report:\n%s", text)
	}
}

// memTraces keeps the records of the grid of a test.
type memTraces struct{ list []*domain.GridTrace }

func (m *memTraces) Create(_ context.Context, t *domain.GridTrace) error {
	t.ID = int64(len(m.list) + 1)
	m.list = append(m.list, t)
	return nil
}

func (m *memTraces) Finish(context.Context, *domain.GridTrace) error { return nil }

func (m *memTraces) List(_ context.Context, inv int64, limit int) ([]*domain.GridTrace, error) {
	var out []*domain.GridTrace
	for i := len(m.list) - 1; i >= 0 && len(out) < limit; i-- {
		if m.list[i].InverterID == inv {
			out = append(out, m.list[i])
		}
	}
	return out, nil
}

func (m *memTraces) Get(_ context.Context, inv, id int64) (*domain.GridTrace, error) {
	for _, t := range m.list {
		if t.InverterID == inv && t.ID == id {
			return t, nil
		}
	}
	return nil, domain.ErrNotFound
}

func TestGridTraceScreens(t *testing.T) {
	tb := newTestBot(t)
	onboardWithoutInverter(t, tb)
	ctx := context.Background()
	user := tb.user(t)
	inv, err := tb.deps.Inverters.AddDiscovered(ctx, user.ID, sampleDevice(), "Garage")
	if err != nil {
		t.Fatal(err)
	}
	tb.deps.Repos.InverterStates = fixedDays{}
	tb.deps.Repos.Journal = &memJournal{}
	traces := &memTraces{}
	tb.deps.Repos.GridTraces = traces
	at := time.Date(2026, 3, 9, 15, 31, 7, 0, time.UTC) // 17:31:07 in Kyiv
	var samples []domain.TraceSample
	for sec := -120; sec <= 180; sec += 2 {
		s := domain.TraceSample{At: at.Add(time.Duration(sec) * time.Second), V: 226, Relay: 1, LoadW: 600, SOC: 90}
		switch {
		case sec >= -6 && sec < 0:
			s.V, s.Relay = 189.5, 0
		case sec >= 0 && sec < 60:
			s.V, s.Relay = 0, 0
		case sec >= 60 && sec < 90:
			s.Relay = 0
		}
		if sec%10 == 0 {
			s.Full, s.Hz, s.Status = true, 49.98, 2
		}
		samples = append(samples, s)
	}
	_ = traces.Create(ctx, &domain.GridTrace{InverterID: inv.ID, Kind: domain.EventGridLost, At: at, Samples: samples, Done: true})

	// Off: the report tells how to turn the records on; the made ones are
	// listed all the same.
	text := tb.voltageReport(ctx, domain.LangEN, user, inv, tb.now())
	if !strings.Contains(text, "📈 Grid records around outages") {
		t.Errorf("report without records:\n%s", text)
	}
	if rows := tb.traceRows(ctx, domain.LangEN, user, inv); len(rows) != 1 ||
		rows[0][0].Text != "📈 09.03 17:31 · the grid went" || rows[0][0].CallbackData != cbVoltage+"tr:"+strconv.FormatInt(inv.ID, 10)+":1" {
		t.Errorf("record buttons = %+v", rows)
	}

	msg := tb.api.last()
	id := strconv.FormatInt(inv.ID, 10)
	tb.press(t, msg.messageID, cbVoltage+"tr:"+id+":1")
	shown := tb.expectLast(t, "📈 Grid record · Garage\n09.03.2026 17:31:07: the grid went")
	for _, want := range []string{
		"Before: 190–226 V, mean 224 V; the last 190 V at −2 s",
		"The inverter let go of the grid at 190 V, −6 s",
		"The grid came back at +60 s: 226 V",
		"The inverter took the grid at +90 s",
		"151 samples, the longest gap 2 s.",
		"−120 s  226 V\n−110 s  226 V",
		"−6 s  189.5 V  🔌 inverter off the grid\n−4 s  189.5 V  🔌 inverter off the grid",
		"0 s  no grid  🔌 inverter off the grid",
	} {
		if !strings.Contains(shown.text, want) {
			t.Errorf("record lacks %q:\n%s", want, shown.text)
		}
	}
	if len(shown.text) > maxMessageLen {
		t.Errorf("record of %d characters", len(shown.text))
	}

	tb.press(t, shown.messageID, cbVoltage+"csv:"+id+":1")
	docs := tb.api.sentDocs()
	if len(docs) != 1 || docs[0].filename != "grid-grid_lost-2026-03-09-1731.csv" || docs[0].caption != "Garage · 09.03.2026 17:31:07 · the grid went" {
		t.Fatalf("documents = %+v", docs)
	}
	lines := strings.Split(strings.TrimSpace(docs[0].data), "\n")
	if len(lines) != 152 || lines[0] != "time,seconds_from_event,grid_voltage_v,grid_frequency_hz,inverter_on_grid,grid_power_w,load_power_w,battery_power_w,battery_soc,status,fault,read" ||
		lines[1] != "2026-03-09 17:29:07.000,-120.0,226.0,49.98,1,0,600,0,90,2,0,full" ||
		lines[2] != "2026-03-09 17:29:09.000,-118.0,226.0,,1,0,600,0,90,,,light" {
		t.Errorf("csv = %q", lines[:3])
	}

	// Another home's record is not found.
	tb.press(t, shown.messageID, cbVoltage+"tr:"+id+":7")
	if a := tb.api.answers; len(a) == 0 || a[len(a)-1] == "" {
		t.Errorf("a missing record answered %q", a)
	}
}
