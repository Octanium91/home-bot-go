package telegram

import (
	"context"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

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
			inRange := i.HasDate() && (f.From.IsZero() || !i.Date.Before(f.From)) && (f.To.IsZero() || !i.Date.After(f.To))
			if !inRange && !(f.Undated && !i.HasDate()) {
				continue
			}
		}
		c := *i
		out = append(out, &c)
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
