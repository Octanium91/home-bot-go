package monitor

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Octanium91/home-bot-go/internal/domain"
)

const waitTimeout = 3 * time.Second

func TestMonitor_RunPollsPersistsAndNotifies(t *testing.T) {
	h := newHarness(t, fastConfig())
	h.addUser(7, 4242, domain.LangUK)
	drv := &fakeDriver{}
	drv.script(
		readResult{t: sample()},                       // first sample initialises, no events
		readResult{t: sample(gridOff, battery(-800))}, // then grid drops (repeats)
	)
	h.addInverter(testInverter(), drv)

	stop := h.run(t)

	waitFor(t, waitTimeout, "events stored", func() bool { return len(h.events.list()) >= 2 })
	msgs := h.notifier.messages()
	if len(msgs) != 1 {
		t.Fatalf("sent %+v, want one alert for the grid lost and the battery taking over", msgs)
	}
	if msgs[0].chatID != 4242 {
		t.Errorf("chat = %d, want 4242", msgs[0].chatID)
	}
	// Alerts carry only the trigger line; the status is behind the button.
	if msgs[0].text != "⚡ Зникла мережа, Garage перейшов на батарею. Батарея 80%, навантаження 800 Вт." {
		t.Errorf("alert = %q", msgs[0].text)
	}
	if b := msgs[0].buttons; len(b) != 1 || len(b[0]) != 1 || b[0][0].Data != "inv:status:1" || b[0][0].Text != "📊 Стан" {
		t.Errorf("buttons = %v", b)
	}

	evs := h.events.list()
	if got := eventTypes(evs); !reflect.DeepEqual(got, []domain.EventType{domain.EventGridLost, domain.EventOnBattery}) {
		t.Errorf("stored events = %v", got)
	}
	for _, ev := range evs {
		if !ev.Notified || ev.ID == 0 || ev.InverterID != 1 {
			t.Errorf("stored event %+v: want Notified, ID and InverterID set", ev)
		}
	}

	st, ok := h.mon.State(1)
	if !ok || !st.Initialized || st.GridPresent || !st.OnBattery || !st.Online {
		t.Errorf("State(1) = %+v, %v", st, ok)
	}
	if _, ok := h.mon.State(99); ok {
		t.Error("State(99) reported a poller for an unknown inverter")
	}

	waitFor(t, waitTimeout, "state persisted", func() bool {
		p, err := h.states.Get(context.Background(), 1)
		return err == nil && p.Initialized && !p.GridPresent
	})
	waitFor(t, waitTimeout, "last seen touched", func() bool { return h.invs.touches(1) >= 2 })
	waitFor(t, waitTimeout, "history written", func() bool { return h.states.historyLen(1) >= 1 })

	stop()
	if _, closes := drv.stats(); closes < 1 {
		t.Error("driver not closed on shutdown")
	}
}

func TestMonitor_StateReturnsCopy(t *testing.T) {
	h := newHarness(t, fastConfig())
	h.addUser(7, 1, domain.LangEN)
	drv := &fakeDriver{}
	drv.reset(readResult{t: sample()})
	h.addInverter(testInverter(), drv)
	h.run(t)

	waitFor(t, waitTimeout, "initialised", func() bool { s, ok := h.mon.State(1); return ok && s.Initialized })
	st, _ := h.mon.State(1)
	st.Last.BatterySOC = 1
	st.GridPresent = false
	again, _ := h.mon.State(1)
	if again.Last.BatterySOC != 80 || !again.GridPresent {
		t.Error("State() exposes internal state instead of a copy")
	}
}

func TestMonitor_NoNotifierStoresEventsUnsent(t *testing.T) {
	h := newHarness(t, fastConfig())
	h.mon.SetNotifier(nil)
	h.addUser(7, 4242, domain.LangEN)
	drv := &fakeDriver{}
	drv.script(readResult{t: sample()}, readResult{t: sample(gridOff, battery(-800))})
	h.addInverter(testInverter(), drv)
	h.run(t)

	waitFor(t, waitTimeout, "events stored", func() bool { return len(h.events.list()) >= 2 })
	for _, ev := range h.events.list() {
		if ev.Notified {
			t.Errorf("event %s marked notified without a notifier", ev.Type)
		}
	}
	if n := len(h.notifier.messages()); n != 0 {
		t.Errorf("%d messages sent without a notifier", n)
	}
}

func TestMonitor_AlertToggleOff(t *testing.T) {
	h := newHarness(t, fastConfig())
	h.addUser(7, 4242, domain.LangEN)
	inv := testInverter()
	drv := &fakeDriver{}
	drv.script(readResult{t: sample()}, readResult{t: sample(gridOff, battery(-800))})
	h.addInverter(inv, drv)
	_ = h.invs.SetAlert(context.Background(), inv.ID, domain.EventGridLost, false)
	h.run(t)

	waitFor(t, waitTimeout, "events stored", func() bool { return len(h.events.list()) >= 2 })
	for _, ev := range h.events.list() {
		wantNotified := ev.Type != domain.EventGridLost
		if ev.Notified != wantNotified {
			t.Errorf("event %s Notified = %v, want %v", ev.Type, ev.Notified, wantNotified)
		}
	}
	msgs := h.notifier.messages()
	if len(msgs) != 1 || !strings.HasPrefix(msgs[0].text, "🔋 Garage switched to battery power.") {
		t.Errorf("messages = %+v", msgs)
	}
}

func TestMonitor_NotifierErrorDoesNotStopPoller(t *testing.T) {
	h := newHarness(t, fastConfig())
	h.addUser(7, 4242, domain.LangEN)
	h.notifier.setErr(errors.New("telegram down"))
	drv := &fakeDriver{}
	drv.script(readResult{t: sample()}, readResult{t: sample(gridOff, battery(-800))})
	h.addInverter(testInverter(), drv)
	h.run(t)

	waitFor(t, waitTimeout, "events stored despite send failure", func() bool { return len(h.events.list()) >= 2 })
	for _, ev := range h.events.list() {
		if ev.Notified {
			t.Errorf("event %s marked notified although Send failed", ev.Type)
		}
	}

	// The poller must still be alive: once the channel recovers the next
	// events are delivered.
	h.notifier.setErr(nil)
	drv.reset(readResult{t: sample(battery(300))})
	waitFor(t, waitTimeout, "recovery events stored", func() bool { return len(h.events.list()) >= 4 })
	// The charging that comes with the grid's return is journaled only.
	if msgs := h.notifier.messages(); len(msgs) != 1 || !strings.HasPrefix(msgs[0].text, "✅ Grid restored at Garage after") {
		t.Errorf("recovery messages = %+v", msgs)
	}
	if ev := h.events.list()[3]; ev.Type != domain.EventChargingStarted || ev.Notified {
		t.Errorf("charging = %+v", ev)
	}
}

func TestMonitor_OfflineBackoffAndReconnect(t *testing.T) {
	h := newHarness(t, fastConfig())
	h.addUser(7, 4242, domain.LangEN)
	drv := &fakeDriver{}
	drv.reset(readResult{err: errors.New("dial tcp: i/o timeout")})
	h.addInverter(testInverter(), drv)
	h.run(t)

	waitFor(t, waitTimeout, "offline event", func() bool { return countType(h.events.list(), domain.EventOffline) == 1 })
	waitFor(t, waitTimeout, "offline alert", func() bool { return len(h.notifier.messages()) >= 1 })
	if msg := h.notifier.messages()[0].text; !strings.HasPrefix(msg, "🔴 Garage is not responding: read telemetry: dial tcp: i/o timeout") {
		t.Errorf("offline alert = %q", msg)
	}
	st, _ := h.mon.State(1)
	if st.Online || st.ConsecutiveErrors < 3 || st.Initialized {
		t.Errorf("state while offline = %+v", st)
	}
	// Every failed read drops the connection, so the factory was asked to
	// reopen for each attempt.
	if opens := h.factory.openCount(1); opens < 3 {
		t.Errorf("driver reopened %d times, want >= 3", opens)
	}
	if _, closes := drv.stats(); closes < 3 {
		t.Errorf("driver closed %d times, want >= 3", closes)
	}

	drv.reset(readResult{t: sample()})
	waitFor(t, waitTimeout, "online event", func() bool { return countType(h.events.list(), domain.EventOnline) == 1 })
	st, _ = h.mon.State(1)
	if !st.Online || st.ConsecutiveErrors != 0 || !st.Initialized {
		t.Errorf("state after reconnect = %+v", st)
	}
	if got := countType(h.events.list(), domain.EventOffline); got != 1 {
		t.Errorf("offline fired %d times, want exactly once", got)
	}
	if len(h.notifier.messages()) < 2 || !strings.HasPrefix(h.notifier.messages()[1].text, "🟢 Garage is online again.") {
		t.Errorf("online alert missing: %+v", h.notifier.messages())
	}
}

func TestMonitor_OpenFailureCountsAsError(t *testing.T) {
	h := newHarness(t, fastConfig())
	h.addUser(7, 4242, domain.LangEN)
	h.factory.setOpenErr(errors.New("no route to host"))
	drv := &fakeDriver{}
	drv.reset(readResult{t: sample()})
	h.addInverter(testInverter(), drv)
	h.run(t)

	waitFor(t, waitTimeout, "offline after open failures", func() bool { return countType(h.events.list(), domain.EventOffline) == 1 })
	if st, _ := h.mon.State(1); !strings.Contains(st.LastError, "open driver: no route to host") {
		t.Errorf("LastError = %q", st.LastError)
	}
	if reads, _ := drv.stats(); reads != 0 {
		t.Errorf("driver read %d times although open failed", reads)
	}

	h.factory.setOpenErr(nil)
	waitFor(t, waitTimeout, "online after open recovers", func() bool { return countType(h.events.list(), domain.EventOnline) == 1 })
}

func TestPoller_NextDelayBackoff(t *testing.T) {
	cases := []struct {
		name string
		poll time.Duration
		errs int
		want time.Duration
	}{
		{"healthy", 10 * time.Second, 0, 10 * time.Second},
		{"below threshold keeps cadence", 10 * time.Second, 2, 10 * time.Second},
		{"at threshold doubles", 10 * time.Second, 3, 20 * time.Second},
		{"grows", 10 * time.Second, 4, 40 * time.Second},
		{"capped at a minute", 10 * time.Second, 5, time.Minute},
		{"stays capped", 10 * time.Second, 50, time.Minute},
		{"poll interval above cap wins", 2 * time.Minute, 9, 2 * time.Minute},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t, domain.MonitorConfig{PollInterval: tc.poll, OfflineAfterErrors: 3})
			p := newPoller(h.mon, testInverter())
			p.state.ConsecutiveErrors = tc.errs
			if got := p.nextDelay(); got != tc.want {
				t.Errorf("nextDelay(errs=%d) = %v, want %v", tc.errs, got, tc.want)
			}
		})
	}
}

func TestMonitor_ReloadAddsRemovesRestarts(t *testing.T) {
	ctx := context.Background()
	h := newHarness(t, fastConfig())
	h.addUser(7, 4242, domain.LangEN)
	drv1 := &fakeDriver{}
	drv1.reset(readResult{t: sample()})
	h.addInverter(testInverter(), drv1)
	h.run(t)
	waitFor(t, waitTimeout, "inverter 1 initialised", func() bool { s, ok := h.mon.State(1); return ok && s.Initialized })

	// A new inverter appears.
	inv2 := testInverter()
	inv2.ID, inv2.Name, inv2.Host = 2, "Roof", "192.168.1.51"
	drv2 := &fakeDriver{}
	drv2.reset(readResult{t: sample()})
	h.addInverter(inv2, drv2)
	if err := h.mon.Reload(ctx); err != nil {
		t.Fatalf("Reload: %v", err)
	}
	waitFor(t, waitTimeout, "inverter 2 initialised", func() bool { s, ok := h.mon.State(2); return ok && s.Initialized })

	// Reload without changes must not restart anything.
	opens := h.factory.openCount(1)
	if err := h.mon.Reload(ctx); err != nil {
		t.Fatalf("Reload: %v", err)
	}
	time.Sleep(30 * time.Millisecond)
	if got := h.factory.openCount(1); got != opens {
		t.Errorf("unchanged inverter was reopened (%d -> %d)", opens, got)
	}

	// Changing the host restarts the poller (new connection) while the
	// persisted state is carried over.
	row, _ := h.invs.Get(ctx, 1)
	row.Host = "10.0.0.5"
	_ = h.invs.Update(ctx, row)
	if err := h.mon.Reload(ctx); err != nil {
		t.Fatalf("Reload: %v", err)
	}
	waitFor(t, waitTimeout, "inverter 1 reopened", func() bool { return h.factory.openCount(1) > opens })
	if _, closes := drv1.stats(); closes < 1 {
		t.Error("old poller did not close its driver")
	}
	if s, ok := h.mon.State(1); !ok || !s.Initialized {
		t.Errorf("state not restored after restart: %+v %v", s, ok)
	}

	// Disabling / deleting stops the pollers.
	row2, _ := h.invs.Get(ctx, 2)
	row2.Enabled = false
	_ = h.invs.Update(ctx, row2)
	_ = h.invs.Delete(ctx, 7, 1)
	if err := h.mon.Reload(ctx); err != nil {
		t.Fatalf("Reload: %v", err)
	}
	if _, ok := h.mon.State(2); ok {
		t.Error("disabled inverter still has a poller")
	}
	if _, ok := h.mon.State(1); ok {
		t.Error("deleted inverter still has a poller")
	}

	// Repository failures surface to the caller.
	h.invs.setListErr(errors.New("db down"))
	if err := h.mon.Reload(ctx); err == nil || !strings.Contains(err.Error(), "db down") {
		t.Errorf("Reload error = %v", err)
	}
}

func TestMonitor_ConcurrentReloadStateRefresh(t *testing.T) {
	h := newHarness(t, fastConfig())
	h.addUser(7, 4242, domain.LangEN)
	drv := &fakeDriver{}
	drv.reset(readResult{t: sample()})
	h.addInverter(testInverter(), drv)
	h.run(t)
	waitFor(t, waitTimeout, "initialised", func() bool { s, ok := h.mon.State(1); return ok && s.Initialized })

	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ctx, cancel := context.WithTimeout(context.Background(), waitTimeout)
			defer cancel()
			for j := 0; j < 5; j++ {
				if err := h.mon.Reload(ctx); err != nil {
					t.Errorf("Reload: %v", err)
				}
				h.mon.State(1)
				if _, err := h.mon.Refresh(ctx, 1); err != nil {
					t.Errorf("Refresh: %v", err)
				}
			}
		}()
	}
	wg.Wait()
}

func TestMonitor_Refresh(t *testing.T) {
	ctx := context.Background()
	h := newHarness(t, fastConfig())
	h.addUser(7, 4242, domain.LangEN)
	drv := &fakeDriver{}
	drv.reset(readResult{t: sample()})
	h.addInverter(testInverter(), drv)
	h.run(t)
	waitFor(t, waitTimeout, "initialised", func() bool { s, ok := h.mon.State(1); return ok && s.Initialized })

	drv.reset(readResult{t: sample(gridOff, battery(-800))})
	tele, err := h.mon.Refresh(ctx, 1)
	if err != nil || tele == nil || tele.GridPresent {
		t.Fatalf("Refresh = %+v, %v", tele, err)
	}
	// Events of a forced sample are handled before Refresh returns.
	if got := countType(h.events.list(), domain.EventGridLost); got != 1 {
		t.Errorf("grid_lost stored %d times after Refresh, want 1", got)
	}
	if st, _ := h.mon.State(1); st.GridPresent {
		t.Error("State not updated by Refresh")
	}

	if _, err := h.mon.Refresh(ctx, 99); !errors.Is(err, domain.ErrNotFound) {
		t.Errorf("Refresh(unknown) error = %v, want ErrNotFound", err)
	}

	drv.reset(readResult{err: errors.New("boom")})
	if tele, err := h.mon.Refresh(ctx, 1); err == nil || tele != nil {
		t.Errorf("Refresh with failing driver = %+v, %v", tele, err)
	}
	if st, _ := h.mon.State(1); st.ConsecutiveErrors < 1 || st.LastError == "" {
		t.Errorf("failure not recorded by Refresh: %+v", st)
	}

	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := h.mon.Refresh(cancelled, 1); !errors.Is(err, context.Canceled) {
		t.Errorf("Refresh with cancelled ctx = %v", err)
	}
}

func TestMonitor_PersistedStateRestored(t *testing.T) {
	ctx := context.Background()
	h := newHarness(t, fastConfig())
	h.addUser(7, 4242, domain.LangEN)
	// A state persisted by a previous run: initialised and on grid.
	_ = h.states.Save(ctx, &domain.InverterState{InverterID: 1, Initialized: true, Online: true, GridPresent: true})
	drv := &fakeDriver{}
	drv.reset(readResult{t: sample(gridOff, battery(-800))})
	h.addInverter(testInverter(), drv)
	h.run(t)

	// Because Initialized was restored, the very first sample reports the
	// change that happened while the bot was down.
	waitFor(t, waitTimeout, "grid_lost after restart", func() bool { return countType(h.events.list(), domain.EventGridLost) == 1 })
}

func TestMonitor_StateLoadFailureStartsFresh(t *testing.T) {
	h := newHarness(t, fastConfig())
	h.addUser(7, 4242, domain.LangEN)
	h.states.setGetErr(errors.New("db hiccup"))
	drv := &fakeDriver{}
	drv.reset(readResult{t: sample(gridOff, battery(-800))})
	h.addInverter(testInverter(), drv)
	h.run(t)

	waitFor(t, waitTimeout, "initialised", func() bool { s, ok := h.mon.State(1); return ok && s.Initialized })
	time.Sleep(50 * time.Millisecond)
	if evs := h.events.list(); len(evs) != 0 {
		t.Errorf("fresh state must suppress first-sample edges, got %v", eventTypes(evs))
	}
}

func TestMonitor_HistoryIsDownsampled(t *testing.T) {
	cfg := fastConfig()
	cfg.HistoryInterval = time.Hour
	h := newHarness(t, cfg)
	h.addUser(7, 4242, domain.LangEN)
	drv := &fakeDriver{}
	drv.reset(readResult{t: sample()})
	h.addInverter(testInverter(), drv)
	h.run(t)

	waitFor(t, waitTimeout, "several samples", func() bool { return h.states.saveCount() >= 5 })
	if got := h.states.historyLen(1); got != 1 {
		t.Errorf("history rows = %d, want 1 (one per HistoryInterval)", got)
	}
	st, _ := h.mon.State(1)
	if st.LastHistoryAt == nil {
		t.Error("LastHistoryAt not tracked")
	}
}

func TestMonitor_StopsCleanlyAndReloadAfterStopIsNoop(t *testing.T) {
	ctx := context.Background()
	h := newHarness(t, fastConfig())
	h.addUser(7, 4242, domain.LangEN)
	drv := &fakeDriver{}
	drv.reset(readResult{t: sample()})
	h.addInverter(testInverter(), drv)
	stop := h.run(t)
	waitFor(t, waitTimeout, "initialised", func() bool { s, ok := h.mon.State(1); return ok && s.Initialized })

	stop() // asserts Run returned nil
	if _, ok := h.mon.State(1); ok {
		t.Error("poller still registered after Run returned")
	}
	if err := h.mon.Reload(ctx); err != nil {
		t.Errorf("Reload after stop: %v", err)
	}
	if _, ok := h.mon.State(1); ok {
		t.Error("Reload after stop started a poller")
	}
	if _, err := h.mon.Refresh(ctx, 1); !errors.Is(err, domain.ErrNotFound) {
		t.Errorf("Refresh after stop = %v", err)
	}
}

func TestMonitor_InitialReloadFailureKeepsRunning(t *testing.T) {
	h := newHarness(t, fastConfig())
	h.invs.setListErr(errors.New("db down"))
	stop := h.run(t)
	time.Sleep(20 * time.Millisecond)
	stop() // Run must still return nil on cancellation
}

func TestMonitor_NewAppliesDefaults(t *testing.T) {
	h := newHarness(t, domain.MonitorConfig{})
	if got, want := h.mon.Config(), domain.DefaultMonitorConfig(); got != want {
		t.Errorf("Config() = %+v, want defaults %+v", got, want)
	}
	if m := New(nil, nil, nil, domain.MonitorConfig{}, nil); m.logger == nil {
		t.Error("nil logger not replaced")
	}
}

func TestInverterChanged(t *testing.T) {
	now := base
	same := func() *domain.Inverter { inv := testInverter(); inv.UpdatedAt = now; return inv }
	cases := []struct {
		name string
		mod  func(*domain.Inverter)
		want bool
	}{
		{"identical", func(*domain.Inverter) {}, false},
		{"only UpdatedAt", func(i *domain.Inverter) { i.UpdatedAt = now.Add(time.Hour) }, false},
		{"only LastSeenAt", func(i *domain.Inverter) { t := now; i.LastSeenAt = &t }, false},
		{"host", func(i *domain.Inverter) { i.Host = "10.0.0.1" }, true},
		{"port", func(i *domain.Inverter) { i.Port = 8899 }, true},
		{"protocol", func(i *domain.Inverter) { i.Protocol = domain.ProtocolSolarmanV5 }, true},
		{"logger serial", func(i *domain.Inverter) { i.LoggerSerial = 123 }, true},
		{"unit id", func(i *domain.Inverter) { i.UnitID = 2 }, true},
		{"rated power", func(i *domain.Inverter) { i.RatedPowerW = 5000 }, true},
		{"battery threshold", func(i *domain.Inverter) { i.BatteryLowPct = 20 }, true},
		{"overheat threshold", func(i *domain.Inverter) { i.OverheatTempC = 70 }, true},
		{"name", func(i *domain.Inverter) { i.Name = "Roof" }, true},
	}
	for _, tc := range cases {
		a, b := same(), same()
		tc.mod(b)
		if got := inverterChanged(a, b); got != tc.want {
			t.Errorf("%s: inverterChanged = %v, want %v", tc.name, got, tc.want)
		}
	}
}

// TestMonitor_OutageMessages: an outage makes three messages: the grid lost
// with the battery taking over in one line, the grid's return and the full
// battery; the charging that starts once the inverter takes the grid again
// is journaled only (the figures of an outage on 3 October 2026).
func TestMonitor_OutageMessages(t *testing.T) {
	h := newHarness(t, fastConfig())
	h.addUser(7, 4242, domain.LangEN)
	drv := &fakeDriver{}
	drv.script(
		readResult{t: sample(soc(100), battery(20))},
		readResult{t: sample(gridOff, soc(100), battery(-846), load(805))},
		readResult{t: sample(soc(98), battery(-900))}, // the grid is back, the inverter waits
		readResult{t: sample(soc(98), battery(175))},  // and takes it
		readResult{t: sample(soc(100), battery(25))},
	)
	h.addInverter(testInverter(), drv)
	h.run(t)

	waitFor(t, waitTimeout, "events stored", func() bool { return len(h.events.list()) >= 5 })
	evs := h.events.list()
	want := []domain.EventType{domain.EventGridLost, domain.EventOnBattery, domain.EventGridRestored, domain.EventChargingStarted, domain.EventBatteryFull}
	if got := eventTypes(evs); !reflect.DeepEqual(got, want) {
		t.Fatalf("journal = %v, want %v", got, want)
	}
	for i, notified := range []bool{true, true, true, false, true} {
		if evs[i].Notified != notified {
			t.Errorf("%s notified = %v, want %v", evs[i].Type, evs[i].Notified, notified)
		}
	}
	var texts []string
	for _, m := range h.notifier.messages() {
		texts = append(texts, m.text)
	}
	wantTexts := []string{
		"⚡ Grid lost, Garage switched to the battery. Battery 100%, load 805 W.",
		"✅ Grid restored at Garage after less than a minute without power. Battery 98%.",
		"✅ Battery fully charged at Garage (100%).",
	}
	if !reflect.DeepEqual(texts, wantTexts) {
		t.Errorf("messages = %q, want %q", texts, wantTexts)
	}
}

// TestMonitor_ChargingWithoutTheGridIsTold: the charging that does not come
// with the grid's return (a generator during the outage) goes out.
func TestMonitor_ChargingWithoutTheGridIsTold(t *testing.T) {
	h := newHarness(t, fastConfig())
	h.addUser(7, 4242, domain.LangEN)
	drv := &fakeDriver{}
	drv.script(
		readResult{t: sample()},
		readResult{t: sample(gridOff, battery(-800))},
		readResult{t: sample(gridOff, gen(3000), battery(1200))},
	)
	h.addInverter(testInverter(), drv)
	h.run(t)

	waitFor(t, waitTimeout, "events stored", func() bool { return len(h.events.list()) >= 4 })
	msgs := h.notifier.messages()
	if len(msgs) != 3 || !strings.HasPrefix(msgs[1].text, "🔌 Battery charging started at Garage: 80%, 1200 W (grid off") ||
		!strings.HasPrefix(msgs[2].text, "⛽ Generator started at Garage") {
		t.Errorf("messages = %+v", msgs)
	}
}

// texts lists the texts of the messages sent so far.
func (h *harness) texts() []string {
	var out []string
	for _, m := range h.notifier.messages() {
		out = append(out, m.text)
	}
	return out
}

// TestMonitor_SolarStationKeepsTheDayQuiet: a solar station's battery and
// sun are journaled only; its outages, and the battery low during one, are
// told as ever.
func TestMonitor_SolarStationKeepsTheDayQuiet(t *testing.T) {
	h := newHarness(t, fastConfig())
	h.addUser(7, 4242, domain.LangEN)
	inv := testInverter()
	inv.Mode = domain.ModeSolar
	drv := &fakeDriver{}
	drv.script(
		readResult{t: sample(soc(100), battery(20))},
		readResult{t: sample(soc(25), battery(-400))},           // night: low, with the grid
		readResult{t: sample(soc(30), battery(1200), pv(1800))}, // morning: the sun charges
		readResult{t: sample(soc(100), battery(30), pv(2500))},  // full
		readResult{t: sample(gridOff, soc(100), battery(-800))}, // an outage
		readResult{t: sample(gridOff, soc(20), battery(-800))},  // low during it
		readResult{t: sample(soc(20), battery(1500))},           // the grid is back
	)
	h.addInverter(inv, drv)
	h.run(t)

	waitFor(t, waitTimeout, "events stored", func() bool { return len(h.events.list()) >= 9 })
	want := []string{
		"⚡ Grid lost, Garage switched to the battery. Battery 100%, load 800 W.",
		"🪫 Battery low at Garage: 20% (threshold 30%).",
		"✅ Grid restored at Garage after less than a minute without power. Battery 20%.",
	}
	if got := h.texts(); !reflect.DeepEqual(got, want) {
		t.Errorf("messages = %q, want %q", got, want)
	}
}

// TestMonitor_AutoModeTurnsSolar: in ModeAuto the inverter is a backup supply
// until the sun has given power for SolarConfirm; then it is told once that
// it counts as a solar station, and from then on its battery and sun are
// journaled only.
func TestMonitor_AutoModeTurnsSolar(t *testing.T) {
	h := newHarness(t, fastConfig())
	h.addUser(7, 4242, domain.LangEN)
	drv := &fakeDriver{}
	drv.script(
		readResult{t: sample(soc(100), battery(20))},
		readResult{t: sample(soc(60), battery(-400))},
		readResult{t: sample(soc(55), battery(1200), pv(1800))},
		readResult{t: sample(soc(100), battery(30), pv(2500))},
	)
	h.addInverter(testInverter(), drv)
	h.run(t)

	waitFor(t, waitTimeout, "events stored", func() bool { return len(h.events.list()) >= 4 })
	got := h.texts()
	if len(got) != 3 || !strings.HasPrefix(got[0], "🔌 Battery charging started at Garage") ||
		got[1] != "☀️ Solar generation started at Garage: 1800 W." ||
		!strings.HasPrefix(got[2], "☀️ Garage: solar generation appeared, 2500 W. Auto mode counts the inverter as a solar station now") {
		t.Errorf("messages = %q", got)
	}
	if st, _ := h.mon.State(1); st == nil || !st.Solar {
		t.Errorf("state = %+v", st)
	}
}

// TestMonitor_BackupModeTellsTheSun: an inverter set as a backup supply
// tells its battery and sun even with panels.
func TestMonitor_BackupModeTellsTheSun(t *testing.T) {
	h := newHarness(t, fastConfig())
	h.addUser(7, 4242, domain.LangEN)
	inv := testInverter()
	inv.Mode = domain.ModeBackup
	drv := &fakeDriver{}
	drv.script(
		readResult{t: sample(soc(100), battery(20))},
		readResult{t: sample(soc(60), battery(-400))},
		readResult{t: sample(soc(55), battery(1200), pv(1800))},
	)
	h.addInverter(inv, drv)
	h.run(t)

	waitFor(t, waitTimeout, "events stored", func() bool { return len(h.events.list()) >= 2 })
	want := []string{
		"🔌 Battery charging started at Garage: 55%, 1200 W (grid on, solar 1800 W).",
		"☀️ Solar generation started at Garage: 1800 W.",
	}
	if got := h.texts(); !reflect.DeepEqual(got, want) {
		t.Errorf("messages = %q, want %q", got, want)
	}
}

// TestMonitor_HistoryAndDays: the history row carries the grid's frequency
// and the checked energy counters; the home's yesterday and today are rolled
// up at the first sample and then every rollupInterval.
func TestMonitor_HistoryAndDays(t *testing.T) {
	h := newHarness(t, fastConfig())
	h.addUser(7, 4242, domain.LangEN)
	h.users.mu.Lock()
	h.users.byID[7].Timezone = "Europe/Kyiv"
	h.users.mu.Unlock()
	drv := &fakeDriver{}
	drv.reset(readResult{t: sample(func(t *domain.Telemetry) {
		t.GridFrequencyHz = 50.01
		t.Energy = map[domain.EnergyCounter]float64{domain.CounterGridImport: 7271.7}
	})})
	h.addInverter(testInverter(), drv)
	h.run(t)

	waitFor(t, waitTimeout, "history written", func() bool { return h.states.historyLen(1) >= 2 })
	if last := h.states.lastHistory(1); last.GridFrequencyHz != 50.01 || last.Energy[domain.CounterGridImport] != 7271.7 {
		t.Errorf("history row = %+v", last)
	}
	ups := h.states.rolledUp()
	if len(ups) != 2 {
		t.Fatalf("roll-ups = %+v, want yesterday and today once", ups)
	}
	kyiv, err := time.LoadLocation("Europe/Kyiv")
	if err != nil {
		t.Fatal(err)
	}
	today := midnight(ups[1].when, kyiv)
	if !ups[0].from.Equal(today.AddDate(0, 0, -1)) || !ups[0].to.Equal(today) ||
		!ups[1].from.Equal(today) || !ups[1].to.Equal(today.AddDate(0, 0, 1)) {
		t.Errorf("roll-ups = %+v, today %v", ups, today)
	}
}
