package monitor

import (
	"math"
	"strings"
	"testing"
	"time"

	"github.com/Octanium91/home-bot-go/internal/domain"
)

func TestFormatStatus_NoState(t *testing.T) {
	tr := newTestTranslator(t)
	got := FormatStatus(tr, domain.LangEN, testInverter(), nil)
	want := "☀️ Garage\nNo data yet: waiting for the inverter's first answer."
	if got != want {
		t.Errorf("FormatStatus(nil) =\n%q\nwant\n%q", got, want)
	}
}

func TestFormatStatus_OnlineEnglish(t *testing.T) {
	tr := newTestTranslator(t)
	now := base
	since := now.Add(-12 * time.Minute)
	st := &domain.InverterState{
		Initialized:   true,
		Online:        true,
		LastSeenAt:    &now,
		GridPresent:   true,
		OverheatSince: &since,
		BatteryLow:    true,
		Last: &domain.Telemetry{
			GridPresent:   true,
			GridPowerW:    200,
			BatterySOC:    25,
			BatteryPowerW: -800,
			PVPowerW:      1500,
			LoadPowerW:    2300,
			TempC:         68.5,
		},
	}
	got := formatStatusAt(tr, domain.LangEN, testInverter(), st, now)
	wantLines := []string{
		"☀️ Garage",
		"🟢 Online",
		"🟢 Power is on, 200 W from the grid",
		"🔋 Battery 25%, giving 800 W",
		"☀️ The sun gives 1500 W",
		"🏠 The house uses 2300 W",
		"🌡 Temperature: 68.5 °C",
		"⚙️ Inverter power: 6000 W",
		"🪫 The battery is almost flat (below 30%)",
		"🔥 Above 65 °C for 12 min",
	}
	if got != strings.Join(wantLines, "\n") {
		t.Errorf("status =\n%s\nwant\n%s", got, strings.Join(wantLines, "\n"))
	}
	if strings.Contains(got, "Generator") || strings.Contains(got, "Last seen") {
		t.Errorf("unexpected optional lines in:\n%s", got)
	}
}

func TestFormatStatus_OfflineUkrainian(t *testing.T) {
	tr := newTestTranslator(t)
	now := base
	seen := now.Add(-(2*time.Hour + 15*time.Minute))
	st := &domain.InverterState{
		Initialized:       true,
		Online:            false,
		LastSeenAt:        &seen,
		LastError:         "dial tcp: i/o timeout",
		ConsecutiveErrors: 5,
	}
	got := formatStatusAt(tr, domain.LangUK, testInverter(), st, now)
	for _, want := range []string{
		"🟠 Інвертор не відповідає",
		"❗ Остання помилка: dial tcp: i/o timeout",
		"Востаннє на зв'язку 2 год 15 хв тому.",
		"Даних поки немає: чекаю першої відповіді інвертора.",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("status missing %q:\n%s", want, got)
		}
	}
}

func TestFormatStatus_ExportGeneratorFaultAndConditions(t *testing.T) {
	tr := newTestTranslator(t)
	now := base
	fl := now.Add(-40 * time.Minute)
	pvs := now.Add(-3 * time.Minute)
	inv := testInverter()
	inv.RatedPowerW = 0
	st := &domain.InverterState{
		Initialized:    true,
		Online:         true,
		OnBattery:      true,
		FullLoadSince:  &fl,
		PVStoppedSince: &pvs,
		Last: &domain.Telemetry{
			GridPresent:   true,
			GridPowerW:    -1200,
			BatterySOC:    90,
			BatteryPowerW: 600,
			GenPowerW:     2500,
			TempC:         41,
			RatedPowerW:   5000,
			FaultCode:     17,
		},
	}
	got := formatStatusAt(tr, domain.LangRU, inv, st, now)
	for _, want := range []string{
		"🟢 Свет есть, отдаём в сеть 1200 Вт",
		"🔋 Батарея 90%, заряжается +600 Вт",
		"⛽ Генератор: 2500 Вт",
		"🌡 Температура: 41 °C",
		"⚙️ Мощность инвертора: 5000 Вт",
		"❗ Инвертор сообщает об ошибке (код 17)",
		"🔋 Дом работает от батареи",
		"📈 Инвертор на пределе уже 40 мин",
		"🌥 Солнца мало уже 3 мин",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("status missing %q:\n%s", want, got)
		}
	}
}

func TestFormatStatus_NeverSeen(t *testing.T) {
	tr := newTestTranslator(t)
	st := &domain.InverterState{Online: false, LastError: "boom"}
	got := formatStatusAt(tr, domain.LangEN, testInverter(), st, base)
	if !strings.Contains(got, "Never seen online.") || !strings.Contains(got, "No data yet") {
		t.Errorf("status =\n%s", got)
	}
}

func TestHumanDuration(t *testing.T) {
	tr := newTestTranslator(t)
	cases := []struct {
		d    time.Duration
		want string
	}{
		{0, "0 min"},
		{-time.Minute, "0 min"},
		{5 * time.Minute, "5 min"},
		{3 * time.Hour, "3 h"},
		{2*time.Hour + 15*time.Minute, "2 h 15 min"},
		{26 * time.Hour, "1 d 2 h"},
		{3*24*time.Hour + 4*time.Hour + 30*time.Minute, "3 d 4 h"},
		{72 * time.Hour, "3 d"},
	}
	for _, tc := range cases {
		if got := HumanDuration(tr, domain.LangEN, tc.d); got != tc.want {
			t.Errorf("HumanDuration(%v) = %q, want %q", tc.d, got, tc.want)
		}
	}
}

func TestFormatFloat(t *testing.T) {
	cases := []struct {
		v    float64
		want string
	}{
		{45, "45"},
		{45.5, "45.5"},
		{45.26, "45.3"},
		{-3.25, "-3.2"},
		{0, "0"},
		{math.NaN(), "?"},
		{math.Inf(1), "?"},
	}
	for _, tc := range cases {
		if got := formatFloat(tc.v); got != tc.want {
			t.Errorf("formatFloat(%v) = %q, want %q", tc.v, got, tc.want)
		}
	}
}

func TestDisplayName(t *testing.T) {
	inv := testInverter()
	if got := displayName(inv); got != "Garage" {
		t.Errorf("name = %q", got)
	}
	inv.Name = "  "
	inv.Model = "Deye SUN-6K"
	if got := displayName(inv); got != "Deye SUN-6K" {
		t.Errorf("model fallback = %q", got)
	}
	inv.Model = ""
	if got := displayName(inv); got != "192.168.1.50:502" {
		t.Errorf("address fallback = %q", got)
	}
	if got := displayName(nil); got != "" {
		t.Errorf("nil = %q", got)
	}
}

func TestFormatBrief(t *testing.T) {
	tr := newTestTranslator(t)
	now := time.Date(2026, 3, 10, 12, 0, 0, 0, time.UTC)
	seen := now.Add(-5 * time.Minute)
	cases := []struct {
		name string
		st   *domain.InverterState
		want string
	}{
		{"no state", nil, "☀️ Garage\nNo data yet: waiting for the inverter's first answer."},
		{"not polled yet", &domain.InverterState{}, "☀️ Garage\nNo data yet: waiting for the inverter's first answer."},
		// No temperature unless overheating; the sun only when it gives power.
		{"live", &domain.InverterState{Online: true, LastSeenAt: &now, Last: &domain.Telemetry{
			GridPresent: true, GridPowerW: -1200, PVPowerW: 4000, BatterySOC: 90, BatteryPowerW: -600, LoadPowerW: 2200, TempC: 47.5}},
			"☀️ Garage\n🟢 Power is on, 1200 W to the grid\n🔋 Battery 90%, giving 600 W\n🏠 The house uses 2200 W\n☀️ The sun gives 4000 W"},
		{"night", &domain.InverterState{Online: true, LastSeenAt: &now, Last: &domain.Telemetry{
			GridPresent: true, BatterySOC: 100, LoadPowerW: 300, TempC: 30}},
			"☀️ Garage\n🟢 Power is on\n🔋 Battery 100%\n🏠 The house uses 300 W"},
		// Offline: the old sample is not shown as if it were current.
		{"offline", &domain.InverterState{Online: false, ConsecutiveErrors: 3, LastSeenAt: &seen, Last: &domain.Telemetry{BatterySOC: 50}},
			"☀️ Garage\n🟠 The inverter does not answer\nLast answered 5 min ago."},
	}
	for _, tc := range cases {
		if got := FormatBrief(tr, domain.LangEN, testInverter(), tc.st, now, true); got != tc.want {
			t.Errorf("%s:\n%s\nwant\n%s", tc.name, got, tc.want)
		}
	}
	// One inverter: no name.
	if got := FormatBrief(tr, domain.LangEN, testInverter(), cases[3].st, now, false); got != "🟢 Power is on\n🔋 Battery 100%\n🏠 The house uses 300 W" {
		t.Errorf("unnamed = %q", got)
	}
	// The power out for a while, the battery lasting.
	out := now.Add(-125 * time.Minute)
	st := &domain.InverterState{Online: true, LastSeenAt: &now, OffGridSince: &out,
		DrainWindow: []domain.DrainSample{{At: now.Add(-60 * time.Minute), SOC: 80}, {At: now, SOC: 60}},
		Last:        &domain.Telemetry{BatterySOC: 60, BatteryPowerW: -900, LoadPowerW: 900}}
	if got := FormatBrief(tr, domain.LangUK, testInverter(), st, now, false); got != "🔴 Світла немає вже 2 год 5 хв\n🔋 Батарея 60%, розряджається 900 Вт · вистачить ≈ 3 год\n🏠 Дім споживає 900 Вт" {
		t.Errorf("power out = %q", got)
	}
	if left, ok := BatteryLeft(st, now); !ok || left != 3*time.Hour {
		t.Errorf("BatteryLeft = %v %v", left, ok)
	}
	st.Last.GridPresent = true
	if _, ok := BatteryLeft(st, now); ok {
		t.Error("with the grid there is no forecast")
	}
}
