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
