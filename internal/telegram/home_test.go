package telegram

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/Octanium91/home-bot-go/internal/domain"
)

// TestHomeStatus renders /status for a user whose rent and meter readings of
// February are overdue (the wizard sets rent day 5 and the last day for the
// meters; the bot clock is 2026-03-10 14:00 in Kyiv), with two inverters, one
// of them not answering, and a connection outage yesterday in the journal
// (a blip of 40 s since is no news).
func TestHomeStatus(t *testing.T) {
	tb := newTestBot(t)
	onboardWithoutInverter(t, tb)
	ctx := context.Background()
	user := tb.user(t)
	now := tb.now()

	garage, err := tb.deps.Inverters.AddDiscovered(ctx, user.ID, sampleDevice(), "Garage")
	if err != nil {
		t.Fatal(err)
	}
	roof, err := tb.deps.Inverters.AddDiscovered(ctx, user.ID,
		domain.DiscoveredDevice{Host: "192.168.1.11", Port: 502, Protocol: domain.ProtocolModbusTCP}, "Roof")
	if err != nil {
		t.Fatal(err)
	}
	tb.mon.states[garage.ID] = &domain.InverterState{InverterID: garage.ID, Initialized: true, Online: true, LastSeenAt: &now,
		Last: &domain.Telemetry{TakenAt: now, GridPresent: true, BatterySOC: 78, BatteryPowerW: 1500, PVPowerW: 3200, LoadPowerW: 1600, TempC: 41}}
	seen := now.Add(-5 * time.Minute)
	tb.mon.states[roof.ID] = &domain.InverterState{InverterID: roof.ID, Initialized: true, Online: false, ConsecutiveErrors: 3,
		LastSeenAt: &seen, Last: &domain.Telemetry{TakenAt: seen, GridPresent: true, BatterySOC: 50}}
	journal := &memJournal{}
	tb.deps.Repos.Journal = journal
	_ = journal.Add(ctx, &domain.JournalEntry{Category: domain.JournalConnectivity, Type: domain.EntryTelegramOnline,
		OccurredAt: now.Add(-23 * time.Hour),
		Details:    map[string]any{"since": now.Add(-24 * time.Hour).UTC().Format(time.RFC3339), "minutes": float64(60)}})
	_ = journal.Add(ctx, &domain.JournalEntry{Category: domain.JournalConnectivity, Type: domain.EntryTelegramOnline,
		OccurredAt: now.Add(-2 * time.Hour),
		Details:    map[string]any{"since": now.Add(-2*time.Hour - 40*time.Second).UTC().Format(time.RFC3339), "minutes": float64(0)}})

	tb.text(t, "/status")
	want := "🏠 Home status\n" +
		"\n" +
		"🌐 Internet: online, last outage Mar 9, 2026 14:00 (1 h)\n" +
		"💰 Rent for February 2026: ❗ 33 days overdue (₴12,000.50)\n" +
		"🧾 Utilities for February 2026: ⏳ nothing recorded yet\n" +
		"🔢 Meter readings for February 2026: ❗ not submitted, 10 days overdue\n" +
		"\n" +
		"🔌 Garage\n" +
		"⚡ Grid: on\n" +
		"☀️ Solar: 3200 W\n" +
		"🔋 Battery: 78%, charging 1500 W\n" +
		"🏠 Load: 1600 W\n" +
		"🌡 Temperature: 41 °C\n" +
		"\n" +
		"🔌 Roof\n" +
		"🔴 Offline\n" +
		"Last seen 5 min ago.\n" +
		"\n" +
		"🕒 Updated 14:00:00"
	if got := tb.api.last().text; got != want {
		t.Errorf("home status =\n%s\nwant\n%s", got, want)
	}

	// February and March paid, February's readings submitted: the status
	// shows March as paid (not April as the next rent to pay, like /pay
	// does) and March's readings due at the end of the month.
	settings, _ := tb.deps.Home.Settings(ctx, user.ID)
	for _, m := range []time.Month{time.February, time.March} {
		if _, err := tb.deps.Rent.MarkPaid(ctx, user, settings, domain.Period{Year: 2026, Month: m}, 0, ""); err != nil {
			t.Fatal(err)
		}
	}
	feb := domain.Period{Year: 2026, Month: time.February}
	if _, err := tb.deps.Meters.Record(ctx, user.ID, feb, domain.MeterElectricity, 1234, "", ""); err != nil {
		t.Fatal(err)
	}
	if err := tb.deps.Meters.ConfirmSubmitted(ctx, user.ID, feb, now); err != nil {
		t.Fatal(err)
	}
	tb.text(t, "/status")
	got := tb.api.last().text
	for _, line := range []string{
		"💰 Rent for March 2026: ✅ paid",
		"🔢 Meter readings for March 2026: ⏳ due Mar 31, 2026, in 21 days",
	} {
		if !strings.Contains(got, line) {
			t.Errorf("home status lacks %q:\n%s", line, got)
		}
	}
}

// TestRunRefreshesChatCommands checks that the chat-scoped command menu of an
// onboarded user is published again at start-up, so changed descriptions
// (/status is the home status now) reach existing chats.
func TestRunRefreshesChatCommands(t *testing.T) {
	tb := newTestBot(t)
	onboardWithoutInverter(t, tb)
	tb.api.mu.Lock()
	tb.api.commands = nil
	tb.api.mu.Unlock()

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- tb.Run(ctx) }()
	waitFor(t, "chat commands", func() bool {
		tb.api.mu.Lock()
		defer tb.api.mu.Unlock()
		for _, p := range tb.api.commands {
			if p.Scope != nil {
				return true
			}
		}
		return false
	})
	cancel()
	if err := <-done; err != nil {
		t.Fatalf("Run = %v", err)
	}
	tb.api.mu.Lock()
	defer tb.api.mu.Unlock()
	found := false
	for _, p := range tb.api.commands {
		if p.Scope == nil {
			continue
		}
		for _, c := range p.Commands {
			if c.Command == cmdStatus && c.Description == "Power, battery and payments now" {
				found = true
			}
		}
	}
	if !found {
		t.Errorf("chat command list without the new /status description: %+v", tb.api.commands)
	}
}

// TestHomeStatusUkrainianPlurals checks the day counts of the Ukrainian
// status lines (33 is a "few" form, 10 a "many" one).
func TestHomeStatusUkrainianPlurals(t *testing.T) {
	tb := newTestBot(t)
	onboardWithoutInverter(t, tb)
	ctx := context.Background()
	user := tb.user(t)
	if err := tb.deps.Home.SetLanguage(ctx, user, domain.LangUK); err != nil {
		t.Fatal(err)
	}
	tb.text(t, "/status")
	got := tb.api.last().text
	for _, line := range []string{
		"🏠 Стан дому",
		"🌐 Інтернет: є",
		"💰 Оренда за лютий 2026: ❗ прострочено на 33 дні (12\u00a0000,50\u00a0₴)",
		"🔢 Показники за лютий 2026: ❗ не передано, прострочено на 10 днів",
		"Інверторів ще не налаштовано.",
	} {
		if !strings.Contains(got, line) {
			t.Errorf("status lacks %q:\n%s", line, got)
		}
	}
	if !tb.api.last().hasButton(cbInv + "rescan") {
		t.Errorf("no inverters: rescan button missing: %v", tb.api.last().inlineData())
	}
}

// TestHomeStatusWithoutMeters: a home without meters has no meter line.
func TestHomeStatusWithoutMeters(t *testing.T) {
	tb := newTestBot(t)
	onboardWithoutInverter(t, tb)
	tb.setSettings(t, func(s *domain.HomeSettings) { s.Meters = nil })
	tb.text(t, "/status")
	if got := tb.api.last().text; strings.Contains(got, "Meter readings") || !strings.Contains(got, "💰 Rent for February 2026") {
		t.Errorf("home status without meters:\n%s", got)
	}
}
