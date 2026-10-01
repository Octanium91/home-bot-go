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
	if want := "🔋 Garage switched to battery power. Battery 55%, discharging 800 W."; got != want {
		t.Errorf("alert = %q, want %q", got, want)
	}
}

func TestAlertText_StaysOneLine(t *testing.T) {
	tr := newTestTranslator(t)
	st := &domain.InverterState{Initialized: true, LastError: "read failed"}
	ev := &domain.InverterEvent{Type: domain.EventOffline, Details: map[string]any{detailError: "first line\nsecond line"}}
	got := alertText(tr, domain.LangEN, testInverter(), st, ev)
	if want := "🔴 Garage is not responding: first line second line"; got != want {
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
	want := "⏳ Garage: від батареї в середньому 2500 Вт протягом 30 хв (понад 1000 Вт). Залишилось 60%. З таким споживанням батарея розрядиться приблизно за 4 год 10 хв."
	if got := alertText(tr, domain.LangUK, testInverter(), st, ev); got != want {
		t.Errorf("alert = %q, want %q", got, want)
	}
	delete(ev.Details, detailLeft)
	want = "⏳ Garage: от батареи в среднем 2500 Вт на протяжении 30 мин (больше 1000 Вт). Осталось 60%."
	if got := alertText(tr, domain.LangRU, testInverter(), st, ev); got != want {
		t.Errorf("alert without a forecast = %q, want %q", got, want)
	}

	// The repeat below DrainLowSOC carries "below_soc" instead of the limit.
	low := &domain.InverterEvent{Type: domain.EventBatteryDrain, Details: map[string]any{
		detailPowerW: 1800, detailSOC: 49, detailMinutes: 30, detailBelow: 50, detailLeft: 100,
	}}
	want = "⏳ Garage: the battery is below 50%, 49% left. It gave 1800 W on average over the last 30 min. At this rate it will be empty in about 1 h 40 min."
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
			want: "⛽ Generator started at Garage: 2500 W. Battery 80%.",
		},
		{
			ev:   domain.InverterEvent{Type: domain.EventFullLoad, Details: map[string]any{detailPowerW: 6100, detailRatedW: 6000, detailMinutes: 31}},
			lang: domain.LangUK,
			want: "📈 Garage працює на 101% потужності вже 31 хв: 6100 Вт із номінальних 6000 Вт.",
		},
		{
			ev:   domain.InverterEvent{Type: domain.EventOverheat, Details: map[string]any{detailTempC: 70.0, detailThreshold: 65.0, detailMinutes: 31}},
			lang: domain.LangRU,
			want: "🔥 Garage перегревается: 70 °C уже 31 мин (предел 65 °C).",
		},
		{
			ev:   domain.InverterEvent{Type: domain.EventOffline, Details: map[string]any{detailError: "dial tcp: timeout"}},
			lang: domain.LangEN,
			want: "🔴 Garage is not responding: dial tcp: timeout",
		},
		{
			ev:   domain.InverterEvent{Type: domain.EventChargingStarted, Details: map[string]any{detailSOC: 80, detailPowerW: 900, detailPVW: 1200, detailGrid: false}},
			lang: domain.LangEN,
			want: "🔌 Battery charging started at Garage: 80%, 900 W (grid off, solar 1200 W).",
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

func TestNotifyEvent_Outcomes(t *testing.T) {
	inv := testInverter()
	ev := &domain.InverterEvent{InverterID: inv.ID, Type: domain.EventGridLost, Details: map[string]any{detailSOC: 80}}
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
			got := h.mon.notifyEvent(context.Background(), inv, st, ev)
			if got != tc.want {
				t.Errorf("delivered = %v, want %v", got, tc.want)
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
			if !strings.HasPrefix(m.text, "⚡ Зникла мережа на Garage. Батарея 80%, навантаження 800 Вт.") {
				t.Errorf("text = %q", m.text)
			}
			if len(m.buttons) != 1 || len(m.buttons[0]) != 1 {
				t.Fatalf("buttons = %v", m.buttons)
			}
			if b := m.buttons[0][0]; b.Data != domain.CBInverterStatus+"1" || b.Text != "📊 Стан" {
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

	if !h.mon.notifyEvent(context.Background(), inv, st, ev) {
		t.Fatal("the alert was not delivered")
	}
	msgs := h.notifier.messages()
	if len(msgs) != 2 || msgs[0].chatID != 4242 || msgs[1].chatID != 800 {
		t.Fatalf("sent = %+v", msgs)
	}
	if !strings.HasPrefix(msgs[0].text, "⚡ Зникла мережа") || !strings.HasPrefix(msgs[1].text, "⚡ Grid lost") {
		t.Errorf("texts = %q / %q", msgs[0].text, msgs[1].text)
	}
}
