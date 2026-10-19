package monitor

import (
	"context"
	"reflect"
	"testing"

	"github.com/Octanium91/home-bot-go/internal/domain"
)

// TestMonitor_InverterReplacedBehindTheLogger: another serial behind the
// same logger is another inverter: its model and rated power are taken
// over, its energy counters start anew, the owner is told once.
func TestMonitor_InverterReplacedBehindTheLogger(t *testing.T) {
	h := newHarness(t, fastConfig())
	h.addUser(7, 4242, domain.LangEN)
	inv := testInverter()
	inv.Serial, inv.Model, inv.RatedPowerSource = "2306012345", "Deye 6K", domain.RatedPowerFromRegister
	drv := &fakeDriver{info: &domain.DeviceInfo{Serial: "2601234567", Model: "Deye 8K", RatedPowerW: 8000}}
	drv.reset(readResult{t: sample(soc(100), battery(20))})
	h.addInverter(inv, drv)
	h.run(t)

	waitFor(t, waitTimeout, "the owner told", func() bool { return len(h.notifier.messages()) >= 1 })
	if got, want := h.texts(), []string{"🔁 Another inverter is behind the logger now: Deye 8K, s/n 2601234567, 8000 W (it was s/n 2306012345). Its data are updated, the energy counters start anew · Garage"}; !reflect.DeepEqual(got, want) {
		t.Errorf("messages = %q, want %q", got, want)
	}
	stored, err := h.invs.Get(context.Background(), inv.ID)
	if err != nil || stored.Serial != "2601234567" || stored.Model != "Deye 8K" || stored.RatedPowerW != 8000 || stored.RatedPowerSource != domain.RatedPowerFromRegister {
		t.Errorf("inverter after = %+v, %v", stored, err)
	}
	// The poller follows the new data: a Reload with them changes nothing.
	if err := h.mon.Reload(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := h.texts(); len(got) != 1 {
		t.Errorf("told again: %q", got)
	}
}

// TestCheckDevice: what changes without another inverter is taken quietly;
// the rated power the owner gave stays, unless the inverter was replaced.
func TestCheckDevice(t *testing.T) {
	cases := []struct {
		name      string
		stored    domain.Inverter
		info      domain.DeviceInfo
		wantRated int
		wantEvent bool
		updated   bool
	}{
		{name: "nothing new", stored: domain.Inverter{Serial: "A1", Model: "M", RatedPowerW: 6000},
			info: domain.DeviceInfo{Serial: "A1", Model: "M", RatedPowerW: 6000}, wantRated: 6000},
		{name: "a serial first read", stored: domain.Inverter{Model: "M", RatedPowerW: 6000},
			info: domain.DeviceInfo{Serial: "A1", Model: "M", RatedPowerW: 6000}, wantRated: 6000, updated: true},
		{name: "the rated power of the registers", stored: domain.Inverter{Serial: "A1", RatedPowerW: 6000, RatedPowerSource: domain.RatedPowerFromRegister},
			info: domain.DeviceInfo{Serial: "A1", RatedPowerW: 8000}, wantRated: 8000, updated: true},
		{name: "the owner's rated power", stored: domain.Inverter{Serial: "A1", RatedPowerW: 5000, RatedPowerSource: domain.RatedPowerFromUser},
			info: domain.DeviceInfo{Serial: "A1", RatedPowerW: 8000}, wantRated: 5000},
		{name: "replaced", stored: domain.Inverter{Serial: "A1", RatedPowerW: 5000, RatedPowerSource: domain.RatedPowerFromUser},
			info: domain.DeviceInfo{Serial: "B2", RatedPowerW: 8000}, wantRated: 8000, wantEvent: true, updated: true},
		{name: "a wild rated power", stored: domain.Inverter{Serial: "A1", RatedPowerW: 6000, RatedPowerSource: domain.RatedPowerFromRegister},
			info: domain.DeviceInfo{Serial: "A1", RatedPowerW: 900000}, wantRated: 6000},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			h := newHarness(t, fastConfig())
			inv := c.stored
			inv.ID, inv.UserID, inv.Enabled = 1, 7, true
			h.addInverter(&inv, &fakeDriver{})
			p := newPoller(h.mon, &inv)
			p.drv = &fakeDriver{info: &c.info}
			p.state.Counters = map[domain.EnergyCounter]domain.CounterBase{domain.CounterLoad: {KWh: 7000}}
			p.checkDevice(context.Background())
			if got := p.inverter().RatedPowerW; got != c.wantRated {
				t.Errorf("rated = %d, want %d", got, c.wantRated)
			}
			if (len(p.found) == 1) != c.wantEvent || (c.wantEvent && p.state.Counters != nil) || (!c.wantEvent && p.state.Counters == nil) {
				t.Errorf("events %v, counters %v", p.found, p.state.Counters)
			}
			stored, _ := h.invs.Get(context.Background(), 1)
			if changed := *stored != inv; changed != c.updated {
				t.Errorf("stored %+v (changed %v, want %v)", stored, changed, c.updated)
			}
		})
	}
}
