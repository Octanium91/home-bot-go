package assistant

import (
	"context"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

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
		if i.Kind == f.Kind && i.VisibleTo(f.Viewer) && (f.WithDone || !i.Done) &&
			(f.From.IsZero() && f.To.IsZero() || i.InRange(f.From, f.To) || f.Undated && !i.HasDate()) {
			c := *i
			out = append(out, &c)
		}
	}
	sort.Slice(out, func(a, b int) bool { return out[a].ID < out[b].ID })
	return out, nil
}

func (m *memItems) Reminding(context.Context, time.Time) ([]*domain.HomeItem, error) { return nil, nil }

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

func TestListToolsReminder(t *testing.T) {
	f := newFixture()
	mem := &memItems{}
	f.a.repos.Items = mem
	f.a.SetLists(service.NewItems(f.a.repos))
	m := &scripted{replies: []llm.Message{
		call("add_plan", map[string]any{"text": "Neighbours' plants", "repeat": "daily", "time": "19:00", "until": "2026-11-30",
			"remind": true, "notes": "water\nair the rooms\nsend a photo", "personal": true}),
		{ToolCalls: []llm.ToolCall{
			{Name: "update_item", Args: map[string]any{"id": 1.0, "time": "20:00"}},
			{Name: "update_item", Args: map[string]any{"id": 1.0, "until": "2026-11-28", "skip_until": "2026-11-14"}},
			{Name: "update_item", Args: map[string]any{"id": 1.0, "done_today": true}},
		}},
		{ToolCalls: []llm.ToolCall{
			{Name: "add_plan", Args: map[string]any{"text": "Gym", "date": "2026-11-14", "remind": true}},
			{Name: "add_plan", Args: map[string]any{"text": "Gym", "date": "2026-11-14", "until": "2026-11-30"}},
			{Name: "add_plan", Args: map[string]any{"text": "Gym", "days": []any{"mon", "thu"}, "time": "08:00"}},
		}},
		{Content: "Done."},
	}}
	r := f.ask(m, f.home, "remind me every evening until 30 November to water the neighbours' plants: water, air the rooms, send a photo")
	if r.Status != StatusOK {
		t.Fatalf("status %s: %+v", r.Status, r.Err)
	}
	if !strings.Contains(m.sent[0][0].Content, "\"Remind me\" means a plan with remind") {
		t.Error("the prompt has no rule of the reminders")
	}
	if s := r.Steps[0].Result; !strings.Contains(s, "| 1 | Neighbours' plants | 2026-11-13 Fri 19:00 | personal |  | daily | 2026-11-30 | yes | water; air the rooms; send a photo |") {
		t.Errorf("add_plan = %s", s)
	}
	plants := mem.items[1]
	if plants.Time != 20*60 || !plants.Date.Equal(dayUTC(13)) || !plants.Until.Equal(dayUTC(28)) || !plants.Remind ||
		plants.Repeat != domain.EveryDay || !plants.SkipFrom.Equal(dayUTC(13)) || !plants.SkipUntil.Equal(dayUTC(14)) ||
		!plants.LastDone.Equal(dayUTC(13)) || len(plants.Steps()) != 3 || plants.Shared() {
		t.Errorf("plants = %+v", plants)
	}
	if s := r.Steps[4].Result; !strings.Contains(s, "remind needs a time") {
		t.Errorf("a reminder without a time = %s", s)
	}
	if s := r.Steps[5].Result; !strings.Contains(s, "until is for a repeating plan") {
		t.Errorf("a last day without a repeat = %s", s)
	}
	gym := mem.items[2]
	if len(mem.items) != 2 || gym.Repeat != 1<<time.Monday|1<<time.Thursday || !gym.Date.Equal(dayUTC(13)) || gym.Time != 8*60 {
		t.Errorf("items = %d, gym = %+v", len(mem.items), gym)
	}
	if n := len(r.Changes); n != 5 {
		t.Errorf("changes = %d", n)
	}
}
