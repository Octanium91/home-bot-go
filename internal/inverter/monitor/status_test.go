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
	want := "🔌 Garage (192.168.1.50:502)\nNo telemetry yet."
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
		"🔌 Garage (192.168.1.50:502)",
		"🟢 Online",
		"⚡ Grid: on, importing 200 W",
		"🔋 Battery: 25%, discharging 800 W",
		"☀️ Solar: 1500 W",
		"🏠 Load: 2300 W",
		"🌡 Temperature: 68.5 °C",
		"⚙️ Rated power: 6000 W",
		"⚠️ Battery low (below 30%)",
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
		"🔴 Не відповідає",
		"❗ Остання помилка: dial tcp: i/o timeout",
		"Останній зв'язок 2 год 15 хв тому.",
		"Телеметрії ще немає.",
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
		"⚡ Сеть: есть, отдача 1200 Вт",
		"🔋 Батарея: 90%, заряжается 600 Вт",
		"⛽ Генератор: 2500 Вт",
		"🌡 Температура: 41 °C",
		"⚙️ Номинальная мощность: 5000 Вт",
		"❗ Код неисправности: 17",
		"🔋 Работает от батареи",
		"📈 Высокая нагрузка уже 40 мин",
		"🌥 Низкая солнечная генерация уже 3 мин",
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
	if !strings.Contains(got, "Never seen online.") || !strings.Contains(got, "No telemetry yet.") {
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
		{"no state", nil, "🔌 Garage\nNo telemetry yet."},
		{"not polled yet", &domain.InverterState{}, "🔌 Garage\nNo telemetry yet."},
		{"live", &domain.InverterState{Online: true, LastSeenAt: &now, Last: &domain.Telemetry{
			GridPresent: true, GridPowerW: -1200, PVPowerW: 4000, BatterySOC: 90, BatteryPowerW: -600, LoadPowerW: 2200, TempC: 47.5}},
			"🔌 Garage\n⚡ Grid: on, exporting 1200 W\n☀️ Solar: 4000 W\n🔋 Battery: 90%, discharging 600 W\n🏠 Load: 2200 W\n🌡 Temperature: 47.5 °C"},
		// Offline: the old sample is not shown as if it were current.
		{"offline", &domain.InverterState{Online: false, ConsecutiveErrors: 3, LastSeenAt: &seen, Last: &domain.Telemetry{BatterySOC: 50}},
			"🔌 Garage\n🔴 Offline\nLast seen 5 min ago."},
	}
	for _, tc := range cases {
		if got := FormatBrief(tr, domain.LangEN, testInverter(), tc.st, now); got != tc.want {
			t.Errorf("%s:\n%s\nwant\n%s", tc.name, got, tc.want)
		}
	}
}
