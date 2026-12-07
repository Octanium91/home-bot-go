package shelly

import (
	"context"
	"strconv"

	"github.com/Octanium91/home-bot-go/internal/devices"
	"github.com/Octanium91/home-bot-go/internal/devices/wifi"
)

// runFunc sends an action with its checked params.
type runFunc func(ctx context.Context, params map[string]any) (devices.Result, error)

// built is a device read: its manifest, its state and how to run each
// action.
type built struct {
	m      *devices.Manifest
	values map[string]any
	run    map[string]runFunc
}

// item is a state or an action of one channel before it gets its id: a
// key of the vocabulary and the channel (component id + 1; 0 for the
// device as a whole).
type item struct {
	key string
	ch  int
	// A state.
	typ, unit string
	values    []string
	value     any
	// An action.
	action  bool
	confirm bool
	params  []devices.Param
	run     runFunc
}

// collector gathers the items of a device in the order they are shown.
type collector struct{ items []item }

func (c *collector) state(key string, ch int, typ, unit string, value any) {
	c.items = append(c.items, item{key: key, ch: ch, typ: typ, unit: unit, value: value})
}

func (c *collector) enum(key string, ch int, values []string, value any) {
	c.items = append(c.items, item{key: key, ch: ch, typ: devices.TypeEnum, values: values, value: value})
}

func (c *collector) action(key string, ch int, confirm bool, run runFunc, params ...devices.Param) {
	c.items = append(c.items, item{key: key, ch: ch, action: true, confirm: confirm, params: params, run: run})
}

// build names the items: a key used once is the id as it is ("on"); a
// key of several channels gets the channel ("on_1", "on_2"), or, when two
// components share a channel number, the count of its uses.
func (c *collector) build(m *devices.Manifest) *built {
	type group struct {
		count    int
		chUnique bool
		seen     map[int]bool
	}
	groups := map[string]*group{}
	for _, it := range c.items {
		k := kindKey(it)
		g := groups[k]
		if g == nil {
			g = &group{chUnique: true, seen: map[int]bool{}}
			groups[k] = g
		}
		g.count++
		if g.seen[it.ch] {
			g.chUnique = false
		}
		g.seen[it.ch] = true
	}
	b := &built{m: m, values: map[string]any{}, run: map[string]runFunc{}}
	used := map[string]int{}
	for _, it := range c.items {
		g := groups[kindKey(it)]
		id, n := it.key, 0
		if g.count > 1 {
			used[kindKey(it)]++
			n = used[kindKey(it)]
			if g.chUnique && it.ch > 0 {
				n = it.ch
			}
			id = it.key + "_" + strconv.Itoa(n)
		}
		if it.action {
			m.Actions = append(m.Actions, wifi.Action(id, it.key, n, it.confirm, it.params...))
			b.run[id] = it.run
			continue
		}
		var s devices.StateDef
		if it.typ == devices.TypeEnum {
			s = wifi.Enum(id, it.key, it.values, n)
		} else {
			s = wifi.State(id, it.key, it.typ, it.unit, n)
		}
		m.States = append(m.States, s)
		if it.value != nil {
			b.values[id] = it.value
		}
	}
	wifi.Limit(m)
	keep := map[string]bool{}
	for _, a := range m.Actions {
		keep[a.ID] = true
	}
	for id := range b.run {
		if !keep[id] {
			delete(b.run, id)
		}
	}
	clear(keep)
	for _, s := range m.States {
		keep[s.ID] = true
	}
	for id := range b.values {
		if !keep[id] {
			delete(b.values, id)
		}
	}
	return b
}

func kindKey(it item) string {
	if it.action {
		return "a:" + it.key
	}
	return "s:" + it.key
}
