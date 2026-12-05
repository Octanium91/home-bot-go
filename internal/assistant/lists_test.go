package assistant

import (
	"context"
	"sort"
	"strings"
	"sync"
	"testing"

	"github.com/Octanium91/home-bot-go/internal/domain"
	"github.com/Octanium91/home-bot-go/internal/llm"
	"github.com/Octanium91/home-bot-go/internal/service"
)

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
	c := *i
	m.items[i.ID] = &c
	return nil
}

func (m *memItems) Delete(_ context.Context, homeID, id int64) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.items[id]; !ok {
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
		if i.Kind == f.Kind && i.VisibleTo(f.Viewer) && (f.WithDone || !i.Done) {
			c := *i
			out = append(out, &c)
		}
	}
	sort.Slice(out, func(a, b int) bool { return out[a].ID < out[b].ID })
	return out, nil
}

func (m *memItems) ClearDone(context.Context, int64, int64, domain.ItemKind) (int, error) {
	return 0, nil
}

func TestListTools(t *testing.T) {
	f := newFixture()
	mem := &memItems{}
	f.a.repos.Items = mem
	f.a.SetLists(service.NewItems(f.a.repos))
	m := &scripted{replies: []llm.Message{
		call("add_shopping", map[string]any{"items": []any{"milk", "bread"}, "personal": true}),
		call("list_items", map[string]any{"list": "shopping"}),
		call("mark_bought", map[string]any{"id": 1.0}),
		{ToolCalls: []llm.ToolCall{
			{Name: "delete_item", Args: map[string]any{"id": 2.0}},
			{Name: "add_plan", Args: map[string]any{"text": "Doctor", "date": "2026-12-09", "time": "15:30"}},
		}},
		{Content: "Done."},
	}}
	r := f.ask(m, f.home, "milk and bread for me, milk bought, no bread, doctor on Wednesday at 15:30")
	if r.Status != StatusOK || r.Answer != "Done." {
		t.Fatalf("status %s: %+v", r.Status, r.Err)
	}
	if !slicesHas(m.tools[0], "add_plan") || !strings.Contains(m.sent[0][0].Content, "The family keeps lists") {
		t.Errorf("tools %v / prompt without the lists", m.tools[0])
	}
	kinds := ""
	for _, c := range r.Changes {
		kinds += string(c.Kind) + ","
	}
	if kinds != "added,added,updated,deleted,added," {
		t.Errorf("changes = %s", kinds)
	}
	milk := mem.items[1]
	if milk == nil || !milk.Done || milk.OwnerID != f.home.ID {
		t.Errorf("milk = %+v", milk)
	}
	if _, ok := mem.items[2]; ok {
		t.Error("bread was not deleted")
	}
	doctor := mem.items[3]
	if doctor == nil || doctor.Text != "Doctor" || doctor.Date.Format("2006-01-02") != "2026-12-09" || doctor.Time != 15*60+30 || !doctor.Shared() {
		t.Errorf("doctor = %+v", doctor)
	}
	if s := r.Steps[1]; !strings.Contains(s.Result, "| 1 | milk |  | personal |  |") {
		t.Errorf("list_items = %s", s.Result)
	}

	// Without the lists, no list tools and no rule about them.
	g := newFixture()
	m2 := &scripted{replies: []llm.Message{{Content: "ok"}}}
	g.ask(m2, g.home, "?")
	if slicesHas(m2.tools[0], "add_plan") || strings.Contains(m2.sent[0][0].Content, "The family keeps lists") {
		t.Error("list tools without the lists")
	}
}

func slicesHas(s []string, v string) bool {
	for _, x := range s {
		if x == v {
			return true
		}
	}
	return false
}
