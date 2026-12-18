package telegram

import (
	"context"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-telegram/bot/models"

	"github.com/Octanium91/home-bot-go/internal/llm"
	"github.com/Octanium91/home-bot-go/internal/ocr"

	"github.com/Octanium91/home-bot-go/internal/domain"
	"github.com/Octanium91/home-bot-go/internal/service"
)

// memItems is the lists of the homes in memory.
type memItems struct {
	mu    sync.Mutex
	items map[int64]*domain.HomeItem
	next  int64
}

func (m *memItems) Add(_ context.Context, i *domain.HomeItem) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.items == nil {
		m.items = map[int64]*domain.HomeItem{}
	}
	m.next++
	i.ID = m.next
	c := *i
	m.items[i.ID] = &c
	return nil
}

func (m *memItems) Get(_ context.Context, homeID, id int64) (*domain.HomeItem, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	i, ok := m.items[id]
	if !ok || i.HomeID != homeID {
		return nil, domain.ErrNotFound
	}
	c := *i
	return &c, nil
}

func (m *memItems) Update(_ context.Context, i *domain.HomeItem) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.items[i.ID]; !ok {
		return domain.ErrNotFound
	}
	c := *i
	m.items[i.ID] = &c
	return nil
}

func (m *memItems) Delete(_ context.Context, homeID, id int64) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if i, ok := m.items[id]; !ok || i.HomeID != homeID {
		return domain.ErrNotFound
	}
	delete(m.items, id)
	return nil
}

func (m *memItems) List(_ context.Context, f domain.ItemFilter) ([]*domain.HomeItem, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []*domain.HomeItem
	for _, i := range m.items {
		if i.HomeID != f.HomeID || i.Kind != f.Kind || !i.VisibleTo(f.Viewer) || (i.Done && !f.WithDone) {
			continue
		}
		if !f.From.IsZero() || !f.To.IsZero() {
			if !i.InRange(f.From, f.To) && !(f.Undated && !i.HasDate()) {
				continue
			}
		}
		c := *i
		out = append(out, &c)
	}
	sort.Slice(out, func(a, b int) bool { return out[a].ID < out[b].ID })
	return out, nil
}

func (m *memItems) Reminding(context.Context, time.Time) ([]*domain.HomeItem, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []*domain.HomeItem
	for _, i := range m.items {
		if i.Remind {
			c := *i
			out = append(out, &c)
		}
	}
	sort.Slice(out, func(a, b int) bool { return out[a].ID < out[b].ID })
	return out, nil
}

func (m *memItems) ClearDone(_ context.Context, homeID, viewer int64, kind domain.ItemKind) (int, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	n := 0
	for id, i := range m.items {
		if i.HomeID == homeID && i.Kind == kind && i.Done && i.VisibleTo(viewer) {
			delete(m.items, id)
			n++
		}
	}
	return n, nil
}

// withLists gives the test bot the lists.
func withLists(tb *testBot) *memItems {
	m := &memItems{}
	tb.deps.Repos.Items = m
	tb.deps.Items = service.NewItems(tb.deps.Repos)
	return m
}

func TestListsPlansAndShopping(t *testing.T) {
	tb := newTestBot(t)
	onboardWithoutInverter(t, tb)
	mem := withLists(tb)

	tb.text(t, "/lists")
	home := tb.expectLast(t, "📝 Lists of the home")
	if !home.hasButton(cbLists+"plans") || !home.hasButton(cbLists+"shop") {
		t.Fatalf("buttons = %v", home.inlineData())
	}

	// A plan with its day and time in the text.
	tb.press(t, home.messageID, cbLists+"plans")
	tb.press(t, tb.api.last().messageID, cbLists+"add:plan:home")
	tb.expectLast(t, "What is planned?")
	tb.text(t, "Guests tomorrow 18:00")
	card := tb.expectLast(t, "✅ Added.")
	if !strings.Contains(card.text, "📌 Guests\n📅 tomorrow 18:00\n👥 everybody's") {
		t.Errorf("card = %q", card.text)
	}
	var id string
	for _, d := range card.inlineData() {
		if strings.HasPrefix(d, cbLists+"d:") {
			id = strings.TrimPrefix(d, cbLists+"d:")
		}
	}
	// Mine only, then deleted and brought back.
	tb.press(t, card.messageID, cbLists+"s:"+id)
	tb.expectLast(t, "👤 only yours")
	tb.press(t, card.messageID, cbLists+"d:"+id)
	deleted := tb.expectLast(t, "🗑 Deleted: Guests")
	tb.press(t, deleted.messageID, deleted.inlineData()[0])
	back := tb.expectLast(t, "📌 Guests")
	if !strings.Contains(back.text, "👤 only yours") || len(mem.items) != 1 {
		t.Errorf("brought back = %q, %d items", back.text, len(mem.items))
	}

	// Shopping: several at once, one ticked, the bought removed.
	tb.text(t, "/lists")
	tb.press(t, tb.api.last().messageID, cbLists+"shop")
	tb.press(t, tb.api.last().messageID, cbLists+"add:shop:home")
	tb.text(t, "Milk, bread\n- cheese")
	shop := tb.expectLast(t, "🛒 Shopping list")
	if got := strings.Join(shop.inlineButtons(), "|"); !strings.Contains(got, "⬜ Milk|⬜ bread|⬜ cheese") {
		t.Fatalf("shopping = %s", got)
	}
	tb.press(t, shop.messageID, shop.inlineData()[0])
	shop = tb.expectLast(t, "🛒 Shopping list")
	if !strings.Contains(strings.Join(shop.inlineButtons(), "|"), "✅ Milk") || !shop.hasButton(cbLists+"clear") {
		t.Fatalf("after the tick = %v", shop.inlineButtons())
	}
	tb.press(t, shop.messageID, cbLists+"clear")
	if got := strings.Join(tb.api.last().inlineButtons(), "|"); strings.Contains(got, "Milk") || !strings.Contains(got, "⬜ bread") {
		t.Errorf("after clearing = %s", got)
	}
	if tb.lastAnswer() != "Removed: 1" {
		t.Errorf("toast = %q", tb.lastAnswer())
	}
}

func TestListsMenuButton(t *testing.T) {
	tb := newTestBot(t)
	onboardWithoutInverter(t, tb)
	withLists(tb)
	tb.text(t, "📝 Lists")
	tb.expectLast(t, "📝 Lists of the home")
}

func TestAssistantChangesTheListsWithUndo(t *testing.T) {
	tb := newTestBot(t)
	onboardWithoutInverter(t, tb)
	mem := withLists(tb)
	chats, _ := withAssistant(tb)
	tb.deps.Assistant.SetLists(tb.deps.Items)
	tb.setSettings(t, func(s *domain.HomeSettings) {
		s.Assistant = domain.AssistantSettings{Enabled: true, Provider: ocr.ReaderOllama}
	})
	chats.ollama.calls = []llm.ToolCall{
		{Name: "add_shopping", Args: map[string]any{"items": []any{"milk", "bread"}}},
		{Name: "add_plan", Args: map[string]any{"text": "Guests", "date": "2026-12-20", "time": "18:00"}},
	}
	chats.ollama.answer = "Added milk and bread, and the guests on the 20th at 18:00."

	tb.text(t, "add milk and bread, and guests on the 20th at six")
	answer := tb.waitAnswer(t, tb.placeholder(t).messageID)
	if !answer.hasButton(cbAsk + "undo:1") {
		t.Fatalf("no undo: %v", answer.inlineData())
	}
	if len(mem.items) != 3 {
		t.Fatalf("items = %d, want 3", len(mem.items))
	}
	for _, i := range mem.items {
		if i.Kind == domain.ItemPlan && (i.Text != "Guests" || i.Date.Format(time.DateOnly) != "2026-12-20" || i.Time != 18*60 || !i.Shared()) {
			t.Errorf("plan = %+v", i)
		}
	}
	tb.press(t, answer.messageID, cbAsk+"undo:1")
	if len(mem.items) != 0 || tb.lastAnswer() != "Undone." {
		t.Errorf("after the undo: %d items, toast %q", len(mem.items), tb.lastAnswer())
	}
	// A second press is late.
	tb.press(t, answer.messageID, cbAsk+"undo:1")
	if tb.lastAnswer() != "It can no longer be brought back." {
		t.Errorf("second undo toast = %q", tb.lastAnswer())
	}
}

// buttonStarting tells whether a button of m begins with prefix.
func buttonStarting(m sentMessage, prefix string) bool {
	kb, _ := m.markup.(*models.InlineKeyboardMarkup)
	if kb == nil {
		return false
	}
	for _, r := range kb.InlineKeyboard {
		for _, b := range r {
			if strings.HasPrefix(b.Text, prefix) {
				return true
			}
		}
	}
	return false
}

func TestListsPlanReminder(t *testing.T) {
	tb := newTestBot(t)
	onboardWithoutInverter(t, tb)
	mem := withLists(tb)

	tb.text(t, "/lists")
	tb.press(t, tb.api.last().messageID, cbLists+"add:plan:own")
	tb.text(t, "the neighbours' plants tomorrow 19:00")
	card := tb.expectLast(t, "✅ Added.")
	var id string
	for _, d := range card.inlineData() {
		if strings.HasPrefix(d, cbLists+"r:") {
			id = strings.TrimPrefix(d, cbLists+"r:")
		}
	}
	if id == "" || card.hasButton(cbLists+"sk:"+id) {
		t.Fatalf("buttons of a plan once = %v", card.inlineData())
	}
	tb.press(t, card.messageID, cbLists+"r:"+id)
	tb.expectLast(t, "🔔 A reminder comes at its time.")
	tb.press(t, card.messageID, cbLists+"rp:"+id)
	card = tb.expectLast(t, "📅 🔁 every day 19:00 from ")
	if !card.hasButton(cbLists+"ut:"+id) || !card.hasButton(cbLists+"sk:"+id) {
		t.Fatalf("buttons of a repeating plan = %v", card.inlineData())
	}

	tb.press(t, card.messageID, cbLists+"ut:"+id)
	tb.expectLast(t, "Until which day")
	tb.text(t, "31.12.2099")
	tb.expectLast(t, " until 31.12")
	tb.press(t, tb.api.last().messageID, cbLists+"n:"+id)
	tb.text(t, "feed\nclean up\nwrite her a report")
	card = tb.expectLast(t, "📝 Steps:\n• feed\n• clean up\n• write her a report")

	tb.press(t, card.messageID, cbLists+"sk:"+id)
	tb.expectLast(t, "⏸ Paused")
	tb.press(t, card.messageID, cbLists+"sk:"+id)
	if strings.Contains(tb.api.last().text, "⏸ Paused") {
		t.Errorf("still paused: %q", tb.api.last().text)
	}
	tb.press(t, card.messageID, cbLists+"plans")
	if list := tb.api.last(); !buttonStarting(list, "👤 🔔 🔁 every day 19:00 from ") {
		t.Errorf("plans = %v", list.markup)
	}

	// The buttons of the reminder.
	n, _ := strconv.ParseInt(id, 10, 64)
	tb.press(t, 500, domain.CBPlanSnooze+id+":30")
	tb.expectLast(t, "⏰ I'll remind you again at ")
	if mem.items[n].SnoozeUntil.IsZero() {
		t.Error("not put off")
	}
	tb.press(t, 501, domain.CBPlanDone+id+":2026-12-20")
	tb.expectLast(t, "✅ Done at ")
	if got := mem.items[n].LastDone; !got.Equal(time.Date(2026, 12, 20, 0, 0, 0, 0, time.UTC)) {
		t.Errorf("done on %v", got)
	}
	tb.press(t, 502, domain.CBPlanDone+"999:2026-12-20")
	if a := tb.api.answers; a[len(a)-1] != "That is no longer there." {
		t.Errorf("a gone plan answered %q", a[len(a)-1])
	}

	// A reminder needs a time.
	tb.press(t, card.messageID, cbLists+"w:"+id)
	tb.text(t, "-")
	tb.press(t, card.messageID, cbLists+"r:"+id)
	if a := tb.api.answers; !strings.Contains(a[len(a)-1], "A reminder needs a time") {
		t.Errorf("a reminder without a time answered %q", a[len(a)-1])
	}
}
