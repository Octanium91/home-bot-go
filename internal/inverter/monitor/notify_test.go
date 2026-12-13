package monitor

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/Octanium91/home-bot-go/internal/domain"
)

func TestAlertText_OnBattery(t *testing.T) {
	tr := newTestTranslator(t)
	st := &domain.InverterState{
		Initialized: true,
		Online:      true,
		OnBattery:   true,
		Last:        &domain.Telemetry{GridPresent: false, BatterySOC: 55, BatteryPowerW: -800, LoadPowerW: 2300, TempC: 40},
	}
	ev := &domain.InverterEvent{Type: domain.EventOnBattery, Details: map[string]any{
		detailSOC: 55, detailPowerW: 800, detailLoadW: 2300,
	}}
	got := alertText(tr, domain.LangEN, testInverter(), st, ev)
	// Only the trigger line: the status is behind the Status button.
	if want := "🔋 The house runs on the battery: 55%, using 800 W · Garage"; got != want {
		t.Errorf("alert = %q, want %q", got, want)
	}
}

func TestAlertText_StaysOneLine(t *testing.T) {
	tr := newTestTranslator(t)
	st := &domain.InverterState{Initialized: true, LastError: "read failed"}
	inv := testInverter()
	inv.Name = "Gar\nage"
	ev := &domain.InverterEvent{Type: domain.EventOffline, Details: map[string]any{detailMinutes: 7}}
	got := alertText(tr, domain.LangEN, inv, st, ev)
	if want := "🟠 The inverter has not answered for 7 min: the power and the battery are unknown for now · Gar age"; got != want {
		t.Errorf("alert = %q, want %q", got, want)
	}
}

func TestAlertText_BatteryDrain(t *testing.T) {
	tr := newTestTranslator(t)
	st := &domain.InverterState{Initialized: true, Online: true, Last: sample(gridOff, battery(-2500), soc(60))}
	// Details as they come back from the inverter_events JSONB: numbers are
	// float64 there.
	ev := &domain.InverterEvent{Type: domain.EventBatteryDrain, Details: map[string]any{
		detailPowerW: 2500.0, detailSOC: 60.0, detailMinutes: 30.0, detailThreshold: 1000.0, detailLeft: 250.0,
	}}
	want := "⏳ Батарея сідає швидко: 2500 Вт у середньому за 30 хв, залишилось 60%, вистачить приблизно на 4 год 10 хв. Вимкніть потужні прилади, щоб подовжити · Garage"
	if got := alertText(tr, domain.LangUK, testInverter(), st, ev); got != want {
		t.Errorf("alert = %q, want %q", got, want)
	}
	delete(ev.Details, detailLeft)
	want = "⏳ Батарея садится быстро: 2500 Вт в среднем за 30 мин, осталось 60%. Выключите мощные приборы, чтобы продлить · Garage"
	if got := alertText(tr, domain.LangRU, testInverter(), st, ev); got != want {
		t.Errorf("alert without a forecast = %q, want %q", got, want)
	}

	// The repeat below DrainLowSOC carries "below_soc" instead of the limit.
	low := &domain.InverterEvent{Type: domain.EventBatteryDrain, Details: map[string]any{
		detailPowerW: 1800, detailSOC: 49, detailMinutes: 30, detailBelow: 50, detailLeft: 100,
	}}
	want = "⏳ The battery is below 50%: 49% left, enough for about 1 h 40 min. The house takes 1800 W on average · Garage"
	if got := alertText(tr, domain.LangEN, testInverter(), st, low); got != want {
		t.Errorf("repeat = %q, want %q", got, want)
	}
}

func TestAlertText_DetailsOverrideTelemetry(t *testing.T) {
	tr := newTestTranslator(t)
	inv := testInverter()
	st := &domain.InverterState{
		Initialized: true,
		Online:      true,
		Last:        &domain.Telemetry{GridPresent: true, BatterySOC: 80, GenPowerW: 2500, InverterPowerW: 6100, TempC: 70},
	}
	cases := []struct {
		ev   domain.InverterEvent
		lang domain.Language
		want string
	}{
		{
			ev:   domain.InverterEvent{Type: domain.EventGeneratorStarted, Details: map[string]any{detailPowerW: 2500, detailSOC: 80}},
			lang: domain.LangEN,
			want: "⛽ The generator started: 2500 W, battery 80% · Garage",
		},
		{
			ev:   domain.InverterEvent{Type: domain.EventFullLoad, Details: map[string]any{detailPowerW: 6100, detailRatedW: 6000, detailMinutes: 31}},
			lang: domain.LangUK,
			want: "📈 Інвертор на межі: 6100 з 6000 Вт уже 31 хв. Вимкніть бойлер, чайник чи духовку, щоб він не вимкнувся · Garage",
		},
		{
			ev:   domain.InverterEvent{Type: domain.EventOverheat, Details: map[string]any{detailTempC: 70.0, detailThreshold: 65.0, detailMinutes: 31}},
			lang: domain.LangRU,
			want: "🔥 Инвертор перегрелся: 70 °C уже 31 мин (норма до 65 °C). Уменьшите нагрузку и проверьте вентиляцию · Garage",
		},
		{
			ev:   domain.InverterEvent{Type: domain.EventOffline, Details: map[string]any{detailError: "dial tcp: timeout", detailMinutes: 6}},
			lang: domain.LangEN,
			want: "🟠 The inverter has not answered for 6 min: the power and the battery are unknown for now · Garage",
		},
		{
			ev:   domain.InverterEvent{Type: domain.EventChargingStarted, Details: map[string]any{detailSOC: 80, detailPowerW: 900, detailPVW: 1200, detailGrid: false}},
			lang: domain.LangEN,
			want: "🔌 The battery is charging: 80%, +900 W · Garage",
		},
	}
	for _, tc := range cases {
		if got := alertText(tr, tc.lang, inv, st, &tc.ev); got != tc.want {
			t.Errorf("%s/%s alert = %q, want %q", tc.ev.Type, tc.lang, got, tc.want)
		}
	}
}

// TestAlertText_EveryEventEveryLanguage guarantees each event type has a
// translation that renders without leftover template placeholders.
func TestAlertText_EveryEventEveryLanguage(t *testing.T) {
	tr := newTestTranslator(t)
	st := &domain.InverterState{Initialized: true, Online: true, Last: sample()}
	for _, e := range domain.AllEvents {
		for _, lang := range domain.Languages {
			id := "inverter.alert." + string(e)
			if e == domain.EventGridVoltage {
				id += "_low" // and _high, by the details
			}
			if !tr.Has(lang, id) {
				t.Errorf("%s: missing %s", lang, id)
				continue
			}
			got := alertText(tr, lang, testInverter(), st, &domain.InverterEvent{Type: e, Details: map[string]any{}})
			if strings.Contains(got, "{{") || strings.Contains(got, "<no value>") || strings.HasPrefix(got, id) {
				t.Errorf("%s/%s rendered badly:\n%s", lang, e, got)
			}
			// The Telegram Status button recognises an alert by its single line.
			if strings.Contains(got, "\n") {
				t.Errorf("%s/%s alert spans several lines:\n%s", lang, e, got)
			}
		}
	}
}

func TestDetailString(t *testing.T) {
	cases := []struct {
		v    any
		want string
	}{
		{nil, ""},
		{"x", "x"},
		{7, "7"},
		{int64(8), "8"},
		{45.0, "45"},
		{45.5, "45.5"},
		{float32(2.5), "2.5"},
		{true, "true"},
		{[]int{1}, "[1]"},
	}
	for _, tc := range cases {
		if got := detailString(tc.v); got != tc.want {
			t.Errorf("detailString(%v) = %q, want %q", tc.v, got, tc.want)
		}
	}
}

func TestTell_Outcomes(t *testing.T) {
	inv := testInverter()
	st := &domain.InverterState{Initialized: true, Online: true, Last: sample(gridOff)}

	cases := []struct {
		name  string
		setup func(h *harness)
		want  bool
		sent  int
	}{
		{
			name:  "delivered with status button",
			setup: func(h *harness) { h.addUser(7, 4242, domain.LangUK) },
			want:  true,
			sent:  1,
		},
		{
			name: "no notifier set",
			setup: func(h *harness) {
				h.addUser(7, 4242, domain.LangUK)
				h.mon.SetNotifier(nil)
			},
		},
		{
			name: "toggle off",
			setup: func(h *harness) {
				h.addUser(7, 4242, domain.LangUK)
				_ = h.invs.SetAlert(context.Background(), inv.ID, domain.EventGridLost, false)
			},
		},
		{
			name:  "owner unknown",
			setup: func(h *harness) {},
		},
		{
			name:  "owner without chat",
			setup: func(h *harness) { h.addUser(7, 0, domain.LangEN) },
		},
		{
			name: "notifier error",
			setup: func(h *harness) {
				h.addUser(7, 4242, domain.LangEN)
				h.notifier.err = errors.New("telegram down")
			},
		},
		{
			name: "notifier panic is recovered",
			setup: func(h *harness) {
				h.addUser(7, 4242, domain.LangEN)
				h.notifier.doPanic = true
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t, fastConfig())
			h.addInverter(inv, &fakeDriver{})
			tc.setup(h)
			ev := &domain.InverterEvent{InverterID: inv.ID, Type: domain.EventGridLost, Details: map[string]any{detailSOC: 80}}
			h.mon.tell(context.Background(), inv, st, ev)
			if ev.Notified != tc.want {
				t.Errorf("delivered = %v, want %v", ev.Notified, tc.want)
			}
			msgs := h.notifier.messages()
			if len(msgs) != tc.sent {
				t.Fatalf("sent %d messages, want %d", len(msgs), tc.sent)
			}
			if tc.sent == 0 {
				return
			}
			m := msgs[0]
			if m.chatID != 4242 {
				t.Errorf("chat = %d, want 4242", m.chatID)
			}
			if !strings.HasPrefix(m.text, "🔴 Зникло світло. Батарея 80%, дім споживає 800 Вт · Garage") {
				t.Errorf("text = %q", m.text)
			}
			if len(m.buttons) != 1 || len(m.buttons[0]) != 1 {
				t.Fatalf("buttons = %v", m.buttons)
			}
			if b := m.buttons[0][0]; b.Data != domain.CBInverterStatus+"1" || b.Text != "📊 Що зараз" {
				t.Errorf("button = %+v", b)
			}
		})
	}
}

// TestNotifyEvent_EveryoneOfTheHome: an alert goes to the owner and to every
// active member of the home, observers included, each in their language;
// blocked and removed members get nothing.
func TestNotifyEvent_EveryoneOfTheHome(t *testing.T) {
	inv := testInverter()
	ev := &domain.InverterEvent{InverterID: inv.ID, Type: domain.EventGridLost, Details: map[string]any{detailSOC: 80}}
	st := &domain.InverterState{Initialized: true, Online: true, Last: sample(gridOff)}
	h := newHarness(t, fastConfig())
	h.addInverter(inv, &fakeDriver{})
	h.addUser(7, 4242, domain.LangUK)
	h.users.mu.Lock()
	h.users.byID[8] = &domain.User{ID: 8, ChatID: 800, Language: domain.LangEN, Onboarded: true, Role: domain.RoleObserver, HomeID: 7}
	h.users.byID[9] = &domain.User{ID: 9, ChatID: 900, Language: domain.LangEN, Onboarded: true, Role: domain.RoleAdmin, HomeID: 7, Blocked: true}
	h.users.byID[10] = &domain.User{ID: 10, ChatID: 1000, Language: domain.LangEN, Onboarded: true, Role: domain.RoleAdmin, HomeID: 7,
		RemovedAt: time.Date(2026, 8, 1, 0, 0, 0, 0, time.UTC)}
	h.users.mu.Unlock()

	h.mon.tell(context.Background(), inv, st, ev)
	if !ev.Notified {
		t.Fatal("the alert was not delivered")
	}
	msgs := h.notifier.messages()
	if len(msgs) != 2 || msgs[0].chatID != 4242 || msgs[1].chatID != 800 {
		t.Fatalf("sent = %+v", msgs)
	}
	if !strings.HasPrefix(msgs[0].text, "🔴 Зникло світло") || !strings.HasPrefix(msgs[1].text, "🔴 Power is out") {
		t.Errorf("texts = %q / %q", msgs[0].text, msgs[1].text)
	}
}

// TestTell_PersonalLevels: each person gets the alerts of their level
// (all, the important ones, none); routine news makes no sound, nor does
// anything in the quiet night of whoever asked for it; the panels found are
// the owner's news only.
func TestTell_PersonalLevels(t *testing.T) {
	inv := testInverter()
	st := &domain.InverterState{Initialized: true, Online: true, Last: sample(gridOff)}
	h := newHarness(t, fastConfig())
	h.addInverter(inv, &fakeDriver{})
	h.addUser(7, 4242, domain.LangEN)
	h.users.mu.Lock()
	h.users.byID[8] = &domain.User{ID: 8, ChatID: 800, Language: domain.LangEN, Onboarded: true, Role: domain.RoleObserver, HomeID: 7, Alerts: domain.AlertsImportant}
	h.users.byID[9] = &domain.User{ID: 9, ChatID: 900, Language: domain.LangEN, Onboarded: true, Role: domain.RoleAdmin, HomeID: 7, Alerts: domain.AlertsNone}
	// Quiet at night: the test runs at any hour, so what it expects
	// depends on it (the zone is UTC).
	h.users.byID[10] = &domain.User{ID: 10, ChatID: 1000, Language: domain.LangEN, Onboarded: true, Role: domain.RoleAdmin, HomeID: 7, QuietNight: true}
	h.users.mu.Unlock()
	night := domain.Night(time.Now().In(time.UTC))

	sent := func(ev *domain.InverterEvent) map[int64]bool {
		t.Helper()
		before := len(h.notifier.messages())
		h.mon.tell(context.Background(), inv, st, ev)
		out := map[int64]bool{}
		for _, m := range h.notifier.messages()[before:] {
			out[m.chatID] = m.quiet
		}
		return out
	}
	lost := sent(&domain.InverterEvent{InverterID: inv.ID, Type: domain.EventGridLost, Details: map[string]any{detailSOC: 80}})
	if len(lost) != 3 || lost[4242] || lost[800] || lost[1000] != night {
		t.Errorf("the power lost reached %v (quiet), want the owner, the important and the night with a sound", lost)
	}
	full := sent(&domain.InverterEvent{InverterID: inv.ID, Type: domain.EventBatteryFull, Details: map[string]any{detailSOC: 100}})
	if _, ok := full[800]; ok || len(full) != 2 || !full[4242] || !full[1000] {
		t.Errorf("the battery full reached %v, want the owner and the night person, quietly", full)
	}
	solar := sent(&domain.InverterEvent{InverterID: inv.ID, Type: domain.EventSolarFound, Details: map[string]any{detailPVW: 900}})
	if len(solar) != 1 || !solar[4242] {
		t.Errorf("the panels found reached %v, want the owner only, quietly", solar)
	}
	// Nobody wanting it: not notified.
	h.users.mu.Lock()
	for _, u := range h.users.byID {
		u.Alerts = domain.AlertsNone
	}
	h.users.mu.Unlock()
	ev := &domain.InverterEvent{InverterID: inv.ID, Type: domain.EventGridLost}
	if got := sent(ev); len(got) != 0 || ev.Notified {
		t.Errorf("nobody wants it: sent %v, notified %v", got, ev.Notified)
	}
}

// TestMessageText_GridLostOnBattery: the grid lost and the battery taking
// over in one sample make one line in every language, with the battery's
// figures; one event alone keeps its own line.
func TestMessageText_GridLostOnBattery(t *testing.T) {
	tr := newTestTranslator(t)
	st := &domain.InverterState{Initialized: true, Online: true, Last: sample(gridOff, battery(-846), soc(100), load(805))}
	lost := &domain.InverterEvent{Type: domain.EventGridLost, Details: map[string]any{detailSOC: 100, detailLoadW: 805, detailPowerW: -846}}
	onBattery := &domain.InverterEvent{Type: domain.EventOnBattery, Details: map[string]any{detailSOC: 100, detailPowerW: 846, detailLoadW: 805}}
	want := map[domain.Language]string{
		domain.LangEN: "🔴 Power is out, the house runs on the battery: 100%, using 805 W · Garage",
		domain.LangUK: "🔴 Зникло світло, дім працює від батареї: 100%, споживання 805 Вт · Garage",
		domain.LangRU: "🔴 Пропал свет, дом работает от батареи: 100%, потребление 805 Вт · Garage",
	}
	for _, lang := range domain.Languages {
		if got := messageText(tr, lang, testInverter(), st, []*domain.InverterEvent{lost, onBattery}); got != want[lang] {
			t.Errorf("%s: %q, want %q", lang, got, want[lang])
		}
	}
	if got := messageText(tr, domain.LangEN, testInverter(), st, []*domain.InverterEvent{lost}); got != "🔴 Power is out. Battery 100%, the house uses 805 W · Garage" {
		t.Errorf("alone = %q", got)
	}
}

// TestTell_TogetherWithAToggleOff: of the grid lost and the battery taking
// over, an alert switched off is left out and the other keeps its own line.
func TestTell_TogetherWithAToggleOff(t *testing.T) {
	inv := testInverter()
	st := &domain.InverterState{Initialized: true, Online: true, Last: sample(gridOff, battery(-800))}
	h := newHarness(t, fastConfig())
	h.addInverter(inv, &fakeDriver{})
	h.addUser(7, 4242, domain.LangEN)
	_ = h.invs.SetAlert(context.Background(), inv.ID, domain.EventOnBattery, false)
	lost := &domain.InverterEvent{InverterID: inv.ID, Type: domain.EventGridLost, Details: map[string]any{detailSOC: 80, detailLoadW: 800}}
	onBattery := &domain.InverterEvent{InverterID: inv.ID, Type: domain.EventOnBattery, Details: map[string]any{detailSOC: 80, detailPowerW: 800}}
	h.mon.tell(context.Background(), inv, st, lost, onBattery)
	if !lost.Notified || onBattery.Notified {
		t.Errorf("notified = %v / %v, want true / false", lost.Notified, onBattery.Notified)
	}
	if msgs := h.notifier.messages(); len(msgs) != 1 || msgs[0].text != "🔴 Power is out. Battery 80%, the house uses 800 W · Garage" {
		t.Errorf("messages = %+v", msgs)
	}
}

// TestAlertText_GridRestoredTellsTheOutage: the grid's return says how long
// the grid was gone when the event knows it.
func TestAlertText_GridRestoredTellsTheOutage(t *testing.T) {
	tr := newTestTranslator(t)
	st := &domain.InverterState{Initialized: true, Online: true, Last: sample(soc(98))}
	cases := []struct {
		lang    domain.Language
		details map[string]any
		want    string
	}{
		{domain.LangUK, map[string]any{detailSOC: 98, detailOffMinutes: 27}, "🟢 Світло повернулося (не було 27 хв). Батарея 98% · Garage"},
		// From the journal: numbers come back as float64.
		{domain.LangRU, map[string]any{detailSOC: 98.0, detailOffMinutes: 65.0}, "🟢 Свет вернулся (не было 1 ч 5 мин). Батарея 98% · Garage"},
		{domain.LangEN, map[string]any{detailSOC: 98, detailOffMinutes: 0}, "🟢 Power is back (out for less than a minute). Battery 98% · Garage"},
		{domain.LangEN, map[string]any{detailSOC: 98}, "🟢 Power is back. Battery 98% · Garage"},
	}
	for _, tc := range cases {
		ev := &domain.InverterEvent{Type: domain.EventGridRestored, Details: tc.details}
		if got := alertText(tr, tc.lang, testInverter(), st, ev); got != tc.want {
			t.Errorf("%s %v: %q, want %q", tc.lang, tc.details, got, tc.want)
		}
	}
}

// TestAlertText_SolarFound: the panels found say that the auto mode counts
// the inverter as a solar station now.
func TestAlertText_SolarFound(t *testing.T) {
	tr := newTestTranslator(t)
	st := &domain.InverterState{Initialized: true, Online: true, Solar: true, Last: sample(pv(950))}
	ev := &domain.InverterEvent{Type: domain.EventSolarFound, Details: map[string]any{detailPVW: 950, detailMinutes: 10}}
	if got := alertText(tr, domain.LangUK, testInverter(), st, ev); !strings.HasPrefix(got, "☀️ В інвертора є сонячні панелі (950 Вт)") {
		t.Errorf("alert = %q", got)
	}
}

func TestSolarRoutine(t *testing.T) {
	onGrid := &domain.InverterState{GridPresent: true}
	offGrid := &domain.InverterState{}
	cases := []struct {
		name string
		typ  domain.EventType
		st   *domain.InverterState
		want bool
	}{
		{"charging", domain.EventChargingStarted, onGrid, true},
		{"full", domain.EventBatteryFull, onGrid, true},
		{"the sun starts", domain.EventPVStarted, onGrid, true},
		{"the sun stops", domain.EventPVStopped, onGrid, true},
		{"battery low with the grid", domain.EventBatteryLow, onGrid, true},
		{"battery low in an outage", domain.EventBatteryLow, offGrid, false},
		{"panels found", domain.EventSolarFound, onGrid, false},
		{"grid lost", domain.EventGridLost, offGrid, false},
		{"the drain forecast", domain.EventBatteryDrain, offGrid, false},
		{"overheat", domain.EventOverheat, onGrid, false},
	}
	for _, tc := range cases {
		if got := solarRoutine(&domain.InverterEvent{Type: tc.typ}, tc.st); got != tc.want {
			t.Errorf("%s: %v, want %v", tc.name, got, tc.want)
		}
	}
}

// TestSanitizeState: the times of a stored state that lie ahead of now (a
// clock that ran ahead) are forgotten, the others kept.
func TestSanitizeState(t *testing.T) {
	future := base.Add(17 * 30 * 24 * time.Hour)
	past := base.Add(-time.Hour)
	st := &domain.InverterState{
		LastSeenAt: &future, LastHistoryAt: &future, OverheatSince: &past, OffGridSince: &future,
		DrainWindow: []domain.DrainSample{{At: past}, {At: future}},
		Counters: map[domain.EnergyCounter]domain.CounterBase{
			domain.CounterLoad: {KWh: 1, At: future}, domain.CounterGridImport: {KWh: 2, At: past},
		},
	}
	sanitizeState(st, base)
	if st.LastSeenAt != nil || st.LastHistoryAt != nil || st.OffGridSince != nil || st.OverheatSince == nil ||
		len(st.DrainWindow) != 1 || len(st.Counters) != 1 || st.Counters[domain.CounterGridImport].KWh != 2 {
		t.Errorf("sanitized = %+v", st)
	}
}
