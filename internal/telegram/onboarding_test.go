package telegram

import (
	"context"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/go-telegram/bot/models"

	"github.com/Octanium91/home-bot-go/internal/domain"
	"github.com/Octanium91/home-bot-go/internal/fsm"
	"github.com/Octanium91/home-bot-go/internal/inverter/discovery"
	"github.com/Octanium91/home-bot-go/internal/inverter/monitor"
)

// runWizardToDiscovery drives a fresh user through the wizard up to the
// point where the network scan starts and returns the id of the message
// that lists the scan result.
func runWizardToDiscovery(t *testing.T, tb *testBot) sentMessage {
	t.Helper()
	runWizardToScan(t, tb)
	var result sentMessage
	waitFor(t, "scan result", func() bool {
		var ok bool
		result, ok = tb.api.find("Tap your inverter")
		if !ok {
			result, ok = tb.api.find("No inverter found")
		}
		return ok
	})
	return result
}

// runWizardToScan drives a fresh user through the wizard to the inverter
// question and answers that there is one: the network scan starts (state
// onb_discovery with the "looking…" placeholder sent); it does not wait for
// the scan result.
func runWizardToScan(t *testing.T, tb *testBot) {
	t.Helper()
	ask := runWizardToInverter(t, tb)
	tb.press(t, ask.messageID, cbOnbInv+"yes")
	if tb.state(t) != string(stOnbDiscovery) {
		t.Fatalf("state = %q, want onb_discovery", tb.state(t))
	}
	if _, ok := tb.api.find("Looking for the inverter in the home network"); !ok {
		t.Fatal("scanning placeholder not sent")
	}
}

// runWizardToInverter drives a fresh user through the language, the home
// (a rent of 12 000,50 UAH due on the 5th, a reminder 3 days before) and the
// meters (all, the last day of the month) to the inverter question, which
// it returns.
func runWizardToInverter(t *testing.T, tb *testBot) sentMessage {
	t.Helper()
	tb.text(t, "/start")
	welcome := tb.expectLast(t, "Choose your language")
	if !welcome.hasButton(cbOnbLang+"uk") || !strings.Contains(welcome.text, "Step 1 of 4 · Language") {
		t.Fatalf("language picker = %q %v", welcome.text, welcome.inlineData())
	}
	if tb.state(t) != string(stOnbLanguage) {
		t.Fatalf("state = %q, want onb_language", tb.state(t))
	}

	tb.press(t, welcome.messageID, cbOnbLang+"en")
	cur := tb.expectLast(t, "Step 2 of 4 · Home\n💱 In which currency do you pay for the home and the utilities?")
	if u := tb.user(t); u.Language != domain.LangEN {
		t.Fatalf("language not saved: %q", u.Language)
	}
	tb.press(t, cur.messageID, cbOnbCur+"UAH")
	ask := tb.expectLast(t, "Do you rent this home?")
	if !ask.hasButton(cbOnbRent+"yes") || !ask.hasButton(cbOnbRent+"no") || !ask.hasButton(cbOnbBack+string(stOnbRentAsk)) {
		t.Fatalf("rent question buttons = %v", ask.inlineData())
	}
	tb.press(t, ask.messageID, cbOnbRent+"yes")
	tb.expectLast(t, "How much is the rent a month, in UAH?")

	// Validation error keeps the state and reports the reason.
	tb.text(t, "abc")
	tb.expectLast(t, "valid number")
	if tb.state(t) != string(stOnbRentAmount) {
		t.Fatalf("state after bad amount = %q", tb.state(t))
	}

	tb.text(t, "12 000,50")
	day := tb.expectLast(t, "Rent ₴12,000.50. On which day of the month is it due?")
	for _, d := range []string{"1", "5", "25", "31"} {
		if !day.hasButton(cbOnbRentDay + d) {
			t.Fatalf("rent day buttons = %v", day.inlineData())
		}
	}
	tb.text(t, "40")
	tb.expectLast(t, "from 1 to 31")
	tb.press(t, day.messageID, cbOnbRentDay+"5")
	if all := tb.api.all(); !all[len(all)-2].edit || all[len(all)-2].text != "📅 Due on day 5 ✅" {
		t.Errorf("rent day receipt = %+v", all[len(all)-2])
	}
	remind := tb.expectLast(t, "When should I remind you to pay?")
	if got := tb.buttonText(t, remind, cbOnbRentRemind+"0"); got != "On the day" {
		t.Errorf("same-day button = %q", got)
	}
	if got := tb.buttonText(t, remind, cbOnbRentRemind+"3"); got != "3 days before" {
		t.Errorf("3-day button = %q", got)
	}
	tb.text(t, "3")

	meters := tb.expectLast(t, "Step 3 of 4 · Meters\n🔢 Which readings do you submit?")
	for _, m := range domain.MeterTypes {
		if !meters.hasButton(cbOnbMtr + string(m)) {
			t.Fatalf("meter toggles = %v", meters.inlineData())
		}
	}
	tb.press(t, meters.messageID, cbOnbMtr+"done")
	meter := tb.expectLast(t, "On which day of the month do you submit the readings?")
	if !meter.hasButton(cbOnbMeterDay + "31") {
		t.Fatalf("last-day button missing: %v", meter.inlineData())
	}
	tb.press(t, meter.messageID, cbOnbMeterDay+"31")

	st, err := tb.db.repos().HomeSettings.Get(context.Background(), tb.user(t).ID)
	if err != nil {
		t.Fatalf("settings not saved: %v", err)
	}
	if st.RentAmount != 1200050 || st.RentCurrency != domain.CurrencyUAH || st.RentDay != 5 || st.RentRemindDays != 3 ||
		st.MeterDay != 31 || st.NotifyHour != 9 || !st.RentEnabled || len(st.Meters) != len(domain.MeterTypes) {
		t.Fatalf("settings = %+v", st)
	}
	if summary, ok := tb.api.find("✅ Noted:"); !ok || !strings.Contains(summary.text, "• 💰 Rent ₴12,000.50: due on day 5, a reminder 3 days before") ||
		!strings.Contains(summary.text, "due on the last day of the month") {
		t.Errorf("summary = %q", summary.text)
	}
	inv := tb.expectLast(t, "Step 4 of 4 · Inverter\n☀️ Do you have an inverter")
	if tb.state(t) != string(stOnbInvAsk) || !inv.hasButton(cbOnbInv+"yes") || !inv.hasButton(cbOnbInv+"no") {
		t.Fatalf("inverter question = %q %v", tb.state(t), inv.inlineData())
	}
	if tb.scanner.scans.Load() != 0 {
		t.Error("the network is searched before the question")
	}
	return inv
}

// TestScanErrorPromptFollowsLanguage checks that the failure of the last
// scan is stored as a kind, not as rendered text: after /language the
// repeated prompt comes in the new language.
func TestScanErrorPromptFollowsLanguage(t *testing.T) {
	tb := newTestBot(t)
	tb.scanner.err = discovery.ErrNoTargets
	runWizardToScan(t, tb)
	var failed sentMessage
	waitFor(t, "scan failure", func() bool {
		var ok bool
		failed, ok = tb.api.find("could not determine which network")
		return ok
	})
	if !failed.hasButton(cbOnbDev + "manual") {
		t.Fatalf("failure buttons = %v", failed.inlineData())
	}

	tb.text(t, "/language")
	tb.press(t, tb.api.last().messageID, cbLang+"uk")
	prompt := tb.expectLast(t, "Не вдалося визначити, яку мережу сканувати")
	if !prompt.hasButton(cbOnbDev + "rescan") {
		t.Errorf("re-rendered failure lost its buttons: %v", prompt.inlineData())
	}
	if tb.state(t) != string(stOnbDiscovery) {
		t.Fatalf("state = %q, want onb_discovery", tb.state(t))
	}
	// Unrelated text repeats the prompt in the current language as well.
	tb.text(t, "hello")
	tb.expectLast(t, "Не вдалося визначити")
}

// TestStatusButtonKeepsAlertTrigger presses the Status button the monitor
// attaches to its alerts: the alert line must survive the in-place refresh,
// while a /status card and the inverter submenu refresh into a plain status.
func TestStatusButtonKeepsAlertTrigger(t *testing.T) {
	tb := newTestBot(t)
	onboardWithoutInverter(t, tb)
	ctx := context.Background()
	inv, err := tb.deps.Inverters.AddDiscovered(ctx, tb.user(t).ID, sampleDevice(), "")
	if err != nil {
		t.Fatal(err)
	}
	now := tb.now()
	tb.mon.states[inv.ID] = &domain.InverterState{
		InverterID: inv.ID, Initialized: true, Online: true, LastSeenAt: &now,
		Last: &domain.Telemetry{TakenAt: now, GridPresent: false, BatterySOC: 64, LoadPowerW: 900, TempC: 40},
	}
	id := strconv.FormatInt(inv.ID, 10)
	status := monitor.FormatStatus(tb.tr, domain.LangEN, inv, tb.mon.states[inv.ID])
	title, _, _ := strings.Cut(status, "\n")
	button := [][]domain.InlineButton{{{Text: "Status", Data: domain.CBInverterStatus + id}}}

	// An alert as the monitor sends it: just the trigger line.
	head := "⚡ Grid lost at " + inv.Name + ". Battery 64%, load 900 W."
	if err := tb.Send(ctx, tgChat, head, button); err != nil {
		t.Fatal(err)
	}
	alert := tb.api.last()
	tb.pressOn(t, alert, domain.CBInverterStatus+id)
	edited := tb.api.last()
	if !edited.edit || edited.messageID != alert.messageID {
		t.Fatalf("status button should edit the alert in place: %+v", edited)
	}
	if !strings.HasPrefix(edited.text, head+"\n\n"+title) || !strings.Contains(edited.text, "Updated") {
		t.Errorf("refreshed alert lost its trigger line: %q", edited.text)
	}
	// Refreshing the refreshed alert keeps exactly one trigger line.
	tb.pressOn(t, edited, domain.CBInverterStatus+id)
	if again := tb.api.last(); !strings.HasPrefix(again.text, head+"\n\n"+title) || strings.Count(again.text, head) != 1 {
		t.Errorf("second refresh = %q", again.text)
	}

	// Alerts of earlier versions carried the status from the start.
	if err := tb.Send(ctx, tgChat, head+"\n\n"+status, button); err != nil {
		t.Fatal(err)
	}
	tb.pressOn(t, tb.api.last(), domain.CBInverterStatus+id)
	if got := tb.api.last(); !strings.HasPrefix(got.text, head+"\n\n"+title) || strings.Count(got.text, head) != 1 {
		t.Errorf("refreshed old-style alert = %q", got.text)
	}

	// A /status card refreshes into a plain status.
	tb.text(t, "/status")
	card := tb.api.last()
	tb.pressOn(t, card, domain.CBInverterStatus+id)
	if got := tb.api.last(); !strings.HasPrefix(got.text, title) {
		t.Errorf("refreshed card = %q", got.text)
	}
	// So does the inverter submenu, whose text has no blank line.
	c := tb.newCall(tb.user(t), tb.user(t), input{chatID: tgChat})
	menuText, _ := tb.inverterMenu(ctx, c, inv)
	if err := tb.Send(ctx, tgChat, menuText, button); err != nil {
		t.Fatal(err)
	}
	tb.pressOn(t, tb.api.last(), domain.CBInverterStatus+id)
	if got := tb.api.last(); !strings.HasPrefix(got.text, title) || strings.Contains(got.text, "Model:") {
		t.Errorf("refreshed submenu = %q", got.text)
	}
}

// TestDeviceErrorTranslated checks that the diagnostics of unidentified
// devices never reach a uk/ru user in English.
func TestDeviceErrorTranslated(t *testing.T) {
	tb := newTestBot(t)
	cases := map[string]string{
		discovery.ReasonLoggerSerialRequired:             "потрібен серійний номер логера",
		discovery.ReasonPortClosed:                       "логер відповів, але його порт закритий",
		scanReasonCancelled:                              "сканування скасовано",
		scanReasonTimeout:                                "немає відповіді (тайм-аут)",
		"connection failed: connect: connection refused": "не вдалося підключитися",
		"modbus exception 0x02 (function 0x03)":          "помилка Modbus 0x02",
		"device unreachable: read timeout":               "не вдалося розпізнати",
		"":                                               "не вдалося розпізнати",
	}
	for reason, want := range cases {
		if got := tb.deviceError(domain.LangUK, reason); got != want {
			t.Errorf("deviceError(uk, %q) = %q, want %q", reason, got, want)
		}
	}
	if got := tb.deviceError(domain.LangEN, scanReasonTimeout); got != "no response (timeout)" {
		t.Errorf("deviceError(en, timeout) = %q", got)
	}
	line := tb.deviceLine(domain.LangRU, 1, domain.DiscoveredDevice{
		Host: "192.168.1.50", Port: 502, Protocol: domain.ProtocolModbusTCP, Error: "connection failed: dial tcp: i/o timeout",
	})
	if strings.Contains(line, "connection failed") || !strings.Contains(line, "не удалось подключиться") {
		t.Errorf("device line = %q", line)
	}
}

// TestInverterMenuLocalised checks the unit and the date layout of the
// inverter settings card in every language.
func TestInverterMenuLocalised(t *testing.T) {
	tb := newTestBot(t)
	seen := time.Date(2026, 10, 1, 6, 15, 0, 0, time.UTC) // 09:15 in Kyiv (UTC+3)
	inv := &domain.Inverter{
		ID: 1, Name: "Deye", Host: "192.168.1.10", Port: 502, Protocol: domain.ProtocolModbusTCP,
		RatedPowerW: 6000, RatedPowerSource: domain.RatedPowerFromRegister,
		BatteryLowPct: 30, OverheatTempC: 65, Enabled: true, LastSeenAt: &seen,
	}
	user := &domain.User{Timezone: "Europe/Kyiv"}
	// The battery as its discharges showed it: four modules of 5.12 kWh.
	tb.mon.batteryKWh = map[int64]float64{1: 20.48}
	wants := map[domain.Language][]string{
		domain.LangEN: {"Power: 6000 W (from the inverter)", "Battery: ≈ 20.5 kWh (from the discharges of 30 days)", "Last answer: Oct 1, 2026 09:15"},
		domain.LangUK: {"Потужність: 6000 Вт (з інвертора)", "Батарея: ≈ 20,5 кВт·год (за розрядами за 30 днів)", "Останній зв'язок: 01.10.2026 09:15"},
		domain.LangRU: {"Мощность: 6000 Вт (с инвертора)", "Батарея: ≈ 20,5 кВт·ч (по разрядам за 30 дней)", "Последняя связь: 01.10.2026 09:15"},
	}
	for lang, want := range wants {
		c := &call{actor: user, home: user, lang: lang, tr: tb.tr}
		text, _ := tb.inverterTech(context.Background(), c, inv)
		for _, w := range want {
			if !strings.Contains(text, w) {
				t.Errorf("%s card missing %q:\n%s", lang, w, text)
			}
		}
		if lang != domain.LangEN && strings.Contains(text, " W (") {
			t.Errorf("%s card uses the Latin unit:\n%s", lang, text)
		}
		// Not known yet: said so.
		if lang == domain.LangEN {
			tb.mon.mu.Lock()
			tb.mon.batteryKWh = nil
			tb.mon.mu.Unlock()
			if text, _ := tb.inverterTech(context.Background(), c, inv); !strings.Contains(text, "Battery: not estimated yet: too few discharges") {
				t.Errorf("an unknown battery:\n%s", text)
			}
			tb.mon.mu.Lock()
			tb.mon.batteryKWh = map[int64]float64{1: 20.48}
			tb.mon.mu.Unlock()
		}
	}
}

func TestOnboardingFullFlow(t *testing.T) {
	tb := newTestBot(t)
	tb.scanner.devices = []domain.DiscoveredDevice{sampleDevice()}

	result := runWizardToDiscovery(t, tb)
	if !result.edit {
		t.Error("scan result should edit the placeholder message")
	}
	if !result.hasButton(cbOnbDev+"0") || !result.hasButton(cbOnbDev+"rescan") || !result.hasButton(cbOnbDev+"manual") || !result.hasButton(cbOnbDev+"none") {
		t.Fatalf("device buttons = %v", result.inlineData())
	}
	if !strings.Contains(result.text, "Deye SUN-6K-SG04LP1") || !strings.Contains(result.text, "6000 W") {
		t.Errorf("result text = %q", result.text)
	}

	// The devices are persisted in the session (JSON string) so the pick
	// survives a restart.
	uid := tb.user(t).ID
	tb.db.mu.Lock()
	raw := tb.db.dialogs[uid].Data[keyDevices]
	tb.db.mu.Unlock()
	if s, _ := raw.(string); !strings.Contains(s, "192.168.1.10") {
		t.Errorf("devices not stored in session: %v", raw)
	}

	tb.press(t, result.messageID, cbOnbDev+"0")
	if _, ok := tb.api.find("Inverter \"Deye SUN-6K-SG04LP1\" at 192.168.1.10:502 added"); !ok {
		t.Fatalf("added confirmation missing; last = %q", tb.api.last().text)
	}
	if _, ok := tb.api.find("The power of the inverter: 6000 W"); !ok {
		t.Error("rated power detection message missing")
	}
	thr := tb.expectLast(t, "Step 4 of 4 · Inverter\n🔋 At which charge should I warn you")
	if tb.state(t) != string(stOnbInvThreshold) {
		t.Fatalf("state = %q, want onb_inv_threshold", tb.state(t))
	}
	if got := thr.inlineData(); len(got) != 4 || got[0] != cbOnbThr+"20" || got[3] != cbOnbThr+"50" {
		t.Fatalf("threshold buttons = %v", got)
	}
	tb.press(t, thr.messageID, cbOnbThr+"40")
	if got := tb.api.all(); got[len(got)-2].text != "🔋 I will warn you when the charge falls to 40% ✅" {
		t.Errorf("threshold receipt = %q", got[len(got)-2].text)
	}
	// The usual alerts are on: kept with a tap, or picked in groups.
	alerts := tb.expectLast(t, "The usual alerts are on")
	if got := alerts.inlineData(); len(got) != 2 || got[0] != cbOnbAlert+"done" || got[1] != cbOnbAlert+"pick" {
		t.Fatalf("alert question buttons = %v", got)
	}
	invs, _ := tb.db.repos().Inverters.ListByUser(context.Background(), tb.user(t).ID)
	if len(invs) != 1 || invs[0].BatteryLowPct != 40 || invs[0].RatedPowerW != 6000 || invs[0].RatedPowerSource != domain.RatedPowerFromRegister || !invs[0].Enabled {
		t.Fatalf("inverter row = %+v", invs)
	}

	tb.press(t, alerts.messageID, cbOnbAlert+"pick")
	groups := tb.api.last()
	if !groups.edit || len(groups.inlineData()) != len(alertGroups)+1 || !strings.Contains(groups.text, "tap a group") {
		t.Fatalf("alert groups = %q %v", groups.text, groups.inlineData())
	}
	// A group switches together: persisted and the keyboard re-rendered.
	tb.press(t, alerts.messageID, cbOnbAlertGroup+"power")
	al, _ := tb.db.repos().Inverters.GetAlerts(context.Background(), invs[0].ID)
	if al[domain.EventGridLost] || al[domain.EventGridRestored] || al[domain.EventOnBattery] || !al[domain.EventBatteryLow] {
		t.Errorf("alerts after the power group = %v", al)
	}
	if got := tb.buttonText(t, tb.api.last(), cbOnbAlertGroup+"power"); got != "⬜ Power: out and back" {
		t.Errorf("power group = %q", got)
	}
	// The one-alert toggle of an earlier version still works.
	tb.press(t, alerts.messageID, cbOnbAlert+string(domain.EventBatteryLow))
	if got := tb.buttonText(t, tb.api.last(), cbOnbAlertGroup+"battery"); !strings.HasPrefix(got, markPart+" ") {
		t.Errorf("battery group after one toggle = %q", got)
	}

	tb.press(t, alerts.messageID, cbOnbAlert+"done")
	if _, ok := tb.api.find("everybody of the home picks"); !ok {
		t.Error("alerts receipt missing")
	}
	done := tb.expectLast(t, "Setup complete")
	if _, ok := done.markup.(*models.ReplyKeyboardMarkup); !ok {
		t.Errorf("done message should carry the main menu, got %T", done.markup)
	}
	if !tb.user(t).Onboarded {
		t.Error("user should be onboarded")
	}
	if tb.state(t) != "" {
		t.Errorf("session should be idle, got %q", tb.state(t))
	}
	if tb.mon.reloads.Load() == 0 {
		t.Error("monitor should have been reloaded")
	}

	// Onboarded user: main-menu label routes to /settings.
	tb.api.reset()
	tb.text(t, tb.t(domain.LangEN, "bot.menu.settings"))
	tb.expectLast(t, "⚙️ Settings\n\nThe first two are your own")
}

func TestOnboardingResumeAndRefusedCommands(t *testing.T) {
	tb := newTestBot(t)
	tb.text(t, "hello there")
	tb.expectLast(t, "Choose your language")
	// Any input while the wizard waits for a callback repeats the prompt.
	tb.text(t, "en")
	tb.expectLast(t, "Choose your language")
	welcome := tb.api.last()
	tb.press(t, welcome.messageID, cbOnbLang+"uk")
	tb.expectLast(t, "Крок 2 з 4 · Житло\n💱 У якій валюті")
	if tb.user(t).Language != domain.LangUK {
		t.Fatal("language should be Ukrainian")
	}

	// Commands other than start/cancel/reset/language are refused and the
	// current prompt is repeated (in the new language).
	tb.text(t, "/status")
	msgs := tb.api.all()
	if len(msgs) < 2 || !strings.Contains(msgs[len(msgs)-2].text, "завершимо налаштування") || !strings.Contains(msgs[len(msgs)-1].text, "У якій валюті") {
		t.Fatalf("refused command should repeat the prompt, got %q / %q", msgs[len(msgs)-2].text, msgs[len(msgs)-1].text)
	}
	// Global callbacks are refused before onboarding.
	tb.press(t, 1, cbSet+"menu")
	if got := tb.api.answers[len(tb.api.answers)-1]; !strings.Contains(got, "завершимо") {
		t.Errorf("callback before onboarding answered %q", got)
	}

	// /cancel keeps the wizard state; /start resumes it.
	tb.text(t, "/cancel")
	tb.expectLast(t, "/start")
	if tb.state(t) != string(stOnbRentCurrency) {
		t.Fatalf("cancel must keep the wizard state, got %q", tb.state(t))
	}
	tb.text(t, "/start")
	tb.expectLast(t, "У якій валюті")
	// Text where a button is the answer: said so, and asked again.
	tb.text(t, "Львів")
	if msgs := tb.api.all(); !strings.Contains(msgs[len(msgs)-2].text, "кнопкою під повідомленням") || !strings.Contains(msgs[len(msgs)-1].text, "У якій валюті") {
		t.Errorf("text on a button step = %q / %q", msgs[len(msgs)-2].text, msgs[len(msgs)-1].text)
	}
}

// TestOnboardingEarlierSessions: a wizard left by an earlier version at the
// city or the address (no longer asked) goes on at the currency, and one
// that asked for the currency after the rent goes on where it was.
func TestOnboardingEarlierSessions(t *testing.T) {
	tb := newTestBot(t)
	ctx := context.Background()
	tb.text(t, "/start")
	tb.press(t, tb.api.last().messageID, cbOnbLang+"en")
	uid := tb.user(t).ID

	for _, st := range []fsm.State{stOnbCity, stOnbAddress} {
		if err := tb.fsm.Start(ctx, uid, st, map[string]any{keyFlow: flowOnboarding, keyCity: "Kyiv"}); err != nil {
			t.Fatal(err)
		}
		tb.text(t, "Main street 1")
		tb.expectLast(t, "In which currency do you pay")
		if tb.state(t) != string(stOnbRentCurrency) {
			t.Fatalf("%s: state = %q", st, tb.state(t))
		}
	}
	if err := tb.fsm.Start(ctx, uid, stOnbAddress, map[string]any{keyFlow: flowOnboarding}); err != nil {
		t.Fatal(err)
	}
	tb.text(t, "/start")
	if tb.expectLast(t, "In which currency do you pay"); tb.state(t) != string(stOnbRentCurrency) {
		t.Fatalf("/start: state = %q", tb.state(t))
	}

	// Rented, the rent typed, the currency asked last: on to the rent day.
	if err := tb.fsm.Start(ctx, uid, stOnbRentCurrency, map[string]any{keyFlow: flowOnboarding, keyRented: true, keyRentAmount: 500000}); err != nil {
		t.Fatal(err)
	}
	tb.press(t, tb.api.last().messageID, cbOnbCur+"EUR")
	tb.expectLast(t, "Rent €5,000. On which day")
	// The rent question answered with no currency yet: the currency first.
	if err := tb.fsm.Start(ctx, uid, stOnbRentAsk, map[string]any{keyFlow: flowOnboarding}); err != nil {
		t.Fatal(err)
	}
	tb.press(t, tb.api.last().messageID, cbOnbRent+"no")
	tb.expectLast(t, "In which currency do you pay")
	tb.press(t, tb.api.last().messageID, cbOnbCur+"UAH")
	tb.expectLast(t, "Which readings do you submit?")
}

func TestOnboardingManualSolarmanAndSkip(t *testing.T) {
	tb := newTestBot(t)
	tb.scanner.devices = nil
	tb.scanner.probeInfo = &domain.DeviceInfo{Serial: "ABC", Model: "Deye 5K", RatedPowerW: 0}

	result := runWizardToDiscovery(t, tb)
	if !strings.Contains(result.text, "No inverter found") {
		t.Fatalf("expected empty result, got %q", result.text)
	}
	tb.press(t, result.messageID, cbOnbDev+"manual")
	tb.expectLast(t, "Step 4 of 4 · Inverter\n✏️ Type the address of the inverter in the network")
	tb.text(t, "not a host at all")
	tb.expectLast(t, "does not look like an address")
	tb.text(t, "192.168.1.77")
	proto := tb.expectLast(t, "How is 192.168.1.77 connected to the network?")
	if got := tb.buttonText(t, proto, cbOnbProto+string(domain.ProtocolSolarmanV5)); got != "📶 Wi-Fi module (Solarman)" {
		t.Errorf("Wi-Fi button = %q", got)
	}
	tb.press(t, proto.messageID, cbOnbProto+string(domain.ProtocolSolarmanV5))
	tb.expectLast(t, "Type its serial number")
	if tb.state(t) != string(stOnbInvSerial) {
		t.Fatalf("state = %q", tb.state(t))
	}
	tb.text(t, "12ab")
	tb.expectLast(t, "digits only")
	tb.text(t, "2712345678")
	// Rated power unknown -> asked.
	power := tb.expectLast(t, "I could not learn the power")
	if tb.state(t) != string(stOnbInvPower) {
		t.Fatalf("state = %q, want onb_inv_power", tb.state(t))
	}
	invs, _ := tb.db.repos().Inverters.ListByUser(context.Background(), tb.user(t).ID)
	if len(invs) != 1 || invs[0].Protocol != domain.ProtocolSolarmanV5 || invs[0].LoggerSerial != 2712345678 || invs[0].Port != 8899 {
		t.Fatalf("inverter = %+v", invs)
	}
	tb.text(t, "100")
	tb.expectLast(t, "500 to 200000")
	tb.text(t, "6 kW")
	tb.expectLast(t, "At which charge")
	inv, _ := tb.db.repos().Inverters.Get(context.Background(), invs[0].ID)
	if inv.RatedPowerW != 6000 || inv.RatedPowerSource != domain.RatedPowerFromUser {
		t.Errorf("rated power = %d/%s", inv.RatedPowerW, inv.RatedPowerSource)
	}
	_ = power
	tb.text(t, "150")
	tb.expectLast(t, "from 1 to 99")
	tb.text(t, "25%")
	if _, ok := tb.api.find("falls to 25% ✅"); !ok {
		t.Error("typed threshold not acknowledged")
	}
	alerts := tb.expectLast(t, "The usual alerts are on")
	tb.press(t, alerts.messageID, cbOnbAlert+"done")
	tb.expectLast(t, "Setup complete")
	if !tb.user(t).Onboarded {
		t.Error("user should be onboarded")
	}
}

func TestOnboardingSkipInverterAndStillScanning(t *testing.T) {
	tb := newTestBot(t)
	tb.scanner.delay = 300 * time.Millisecond
	tb.scanner.devices = []domain.DiscoveredDevice{sampleDevice()}

	tb.text(t, "/start")
	welcome := tb.api.last()
	tb.press(t, welcome.messageID, cbOnbLang+"en")
	tb.press(t, tb.api.last().messageID, cbOnbCur+"EUR")
	tb.press(t, tb.api.last().messageID, cbOnbRent+"yes")
	tb.text(t, "100")
	tb.text(t, "1")
	tb.text(t, "0")
	tb.press(t, tb.api.last().messageID, cbOnbMtr+"done")
	tb.text(t, "28")
	tb.press(t, tb.api.last().messageID, cbOnbInv+"yes")
	tb.expectLast(t, "Looking for the inverter")
	// Input during the scan.
	tb.text(t, "hurry up")
	tb.expectLast(t, "still running")

	var result sentMessage
	waitFor(t, "scan result", func() bool {
		var ok bool
		result, ok = tb.api.find("Tap your inverter")
		return ok
	})
	tb.press(t, result.messageID, cbOnbDev+"none")
	if _, ok := tb.api.find("No inverter. It can be added later"); !ok {
		t.Error("skip message missing")
	}
	tb.expectLast(t, "Setup complete")
	if !tb.user(t).Onboarded {
		t.Error("user should be onboarded without an inverter")
	}
	if tb.scanner.scans.Load() != 1 {
		t.Errorf("scans = %d, want 1", tb.scanner.scans.Load())
	}
	st, _ := tb.db.repos().HomeSettings.Get(context.Background(), tb.user(t).ID)
	if st.RentAmount != 10000 || st.RentDay != 1 || st.RentRemindDays != 0 || st.MeterDay != 28 || st.RentCurrency != domain.CurrencyEUR {
		t.Errorf("typed answers = %+v", st)
	}
}

// TestOnboardingBackAndNoInverter goes back and forth through the wizard
// with its buttons, and says there is no inverter: no scan.
func TestOnboardingBackAndNoInverter(t *testing.T) {
	tb := newTestBot(t)
	tb.text(t, "/start")
	tb.press(t, tb.api.last().messageID, cbOnbLang+"en")
	cur := tb.expectLast(t, "In which currency")
	// Back from the currency is the language.
	tb.press(t, cur.messageID, cbOnbBack+string(stOnbRentCurrency))
	lang := tb.expectLast(t, "Choose your language")
	if tb.state(t) != string(stOnbLanguage) {
		t.Fatalf("state = %q", tb.state(t))
	}
	tb.press(t, lang.messageID, cbOnbLang+"en")
	tb.press(t, tb.api.last().messageID, cbOnbCur+"UAH")
	ask := tb.expectLast(t, "Do you rent this home?")
	tb.press(t, ask.messageID, cbOnbBack+string(stOnbRentAsk))
	tb.expectLast(t, "In which currency")
	tb.press(t, tb.api.last().messageID, cbOnbCur+"UAH")
	tb.press(t, tb.api.last().messageID, cbOnbRent+"yes")
	amount := tb.expectLast(t, "How much is the rent")
	tb.text(t, "12000")
	day := tb.expectLast(t, "On which day of the month is it due?")
	tb.press(t, day.messageID, cbOnbRentDay+"5")
	remind := tb.expectLast(t, "When should I remind you")
	// The Back of a question answered already does nothing.
	n := len(tb.api.all())
	tb.press(t, amount.messageID, cbOnbBack+string(stOnbRentAmount))
	if got := tb.lastAnswer(); !strings.Contains(got, "pick one") || len(tb.api.all()) != n || tb.state(t) != string(stOnbRentRemind) {
		t.Errorf("an old Back = %q, state %q", got, tb.state(t))
	}
	tb.press(t, remind.messageID, cbOnbBack+string(stOnbRentRemind))
	day = tb.expectLast(t, "On which day of the month is it due?")
	tb.press(t, day.messageID, cbOnbRentDay+"31")
	if got := tb.api.all(); got[len(got)-2].text != "📅 Due on the last day of the month ✅" {
		t.Errorf("last-day receipt = %q", got[len(got)-2].text)
	}
	tb.press(t, tb.api.last().messageID, cbOnbRentRemind+"0")
	if got := tb.api.all(); got[len(got)-2].text != "⏰ A reminder on the day ✅" {
		t.Errorf("same-day receipt = %q", got[len(got)-2].text)
	}
	meters := tb.expectLast(t, "Which readings do you submit?")
	tb.press(t, meters.messageID, cbOnbBack+string(stOnbMeters))
	tb.press(t, tb.expectLast(t, "When should I remind you").messageID, cbOnbRentRemind+"7")
	tb.press(t, tb.expectLast(t, "Which readings").messageID, cbOnbMtr+"done")
	tb.press(t, tb.expectLast(t, "submit the readings?").messageID, cbOnbMeterDay+"25")
	if got := tb.api.all(); !strings.Contains(got[len(got)-2].text, "due on the last day of the month, a reminder 7 days before") ||
		!strings.Contains(got[len(got)-2].text, "due on day 25, a reminder 3 days before") {
		t.Errorf("summary = %q", got[len(got)-2].text)
	}
	inv := tb.expectLast(t, "Do you have an inverter")
	// Back from the inverter is the day of the readings, the home kept.
	tb.press(t, inv.messageID, cbOnbBack+string(stOnbInvAsk))
	tb.press(t, tb.expectLast(t, "submit the readings?").messageID, cbOnbMeterDay+"25")
	inv = tb.expectLast(t, "Do you have an inverter")
	tb.press(t, inv.messageID, cbOnbInv+"no")
	if got := tb.api.all(); got[len(got)-2].text != "☀️ No inverter. It can be added later: ⚙️ Settings → ☀️ Inverters." || !got[len(got)-2].edit {
		t.Errorf("no inverter = %+v", got[len(got)-2])
	}
	tb.expectLast(t, "Setup complete")
	if !tb.user(t).Onboarded || tb.state(t) != "" || tb.scanner.scans.Load() != 0 {
		t.Errorf("onboarded %v, state %q, scans %d", tb.user(t).Onboarded, tb.state(t), tb.scanner.scans.Load())
	}
	st, _ := tb.db.repos().HomeSettings.Get(context.Background(), tb.user(t).ID)
	if st.RentAmount != 1200000 || st.RentDay != 31 || st.RentRemindDays != 7 || st.MeterDay != 25 {
		t.Errorf("settings = %+v", st)
	}
}

func TestResetRestartsWizard(t *testing.T) {
	tb := newTestBot(t)
	tb.scanner.devices = []domain.DiscoveredDevice{sampleDevice()}
	result := runWizardToDiscovery(t, tb)
	tb.press(t, result.messageID, cbOnbDev+"none")
	if !tb.user(t).Onboarded {
		t.Fatal("precondition: onboarded")
	}
	oldID := tb.user(t).ID

	tb.text(t, "/reset")
	confirm := tb.expectLast(t, "Delete everything and start over")
	if !confirm.hasButton(cbReset+"yes") || !confirm.hasButton(cbReset+"no") {
		t.Fatalf("confirm buttons = %v", confirm.inlineData())
	}
	tb.press(t, confirm.messageID, cbReset+"no")
	tb.expectLast(t, "Nothing was deleted")
	if !tb.user(t).Onboarded || tb.state(t) != "" {
		t.Fatal("declining must keep the account")
	}

	tb.text(t, "/reset")
	confirm = tb.api.last()
	tb.press(t, confirm.messageID, cbReset+"yes")
	tb.press(t, confirm.messageID, cbReset+"sure")
	if _, ok := tb.api.find("All your data has been deleted"); !ok {
		t.Error("reset confirmation missing")
	}
	tb.expectLast(t, "Choose your language")
	u := tb.user(t)
	if u.Onboarded || u.ID == oldID {
		t.Errorf("user after reset = %+v (old id %d)", u, oldID)
	}
	if tb.state(t) != string(stOnbLanguage) {
		t.Errorf("state after reset = %q", tb.state(t))
	}
	if tb.mon.reloads.Load() == 0 {
		t.Error("monitor should reload after reset")
	}
}

func TestStatusAndRescan(t *testing.T) {
	tb := newTestBot(t)
	tb.scanner.devices = []domain.DiscoveredDevice{sampleDevice()}
	result := runWizardToDiscovery(t, tb)
	tb.press(t, result.messageID, cbOnbDev+"none")
	tb.api.reset()

	// No inverters yet: /status offers a rescan.
	tb.text(t, "/status")
	none := tb.expectLast(t, "No inverters configured")
	if !none.hasButton(cbInv + "rescan") {
		t.Fatalf("rescan button missing: %v", none.inlineData())
	}

	// /rescan adds an inverter through the shared steps.
	tb.text(t, "/rescan")
	var list sentMessage
	waitFor(t, "rescan result", func() bool {
		var ok bool
		list, ok = tb.api.find("Tap your inverter")
		return ok
	})
	if tb.state(t) != string(stOnbDiscovery) {
		t.Fatalf("state = %q", tb.state(t))
	}
	// Other commands are refused while the dialogue runs.
	tb.text(t, "/status")
	tb.expectLast(t, "finish the current step")
	tb.press(t, list.messageID, cbOnbDev+"0")
	// Outside the wizard its steps are not counted.
	thr := tb.expectLast(t, "At which charge")
	if strings.Contains(thr.text, "Step 4 of 4") {
		t.Errorf("rescan threshold = %q", thr.text)
	}
	tb.press(t, thr.messageID, cbOnbThrDefault)
	alerts := tb.expectLast(t, "The usual alerts are on")
	tb.press(t, alerts.messageID, cbOnbAlert+"done")
	tb.expectLast(t, "is now monitored")
	if tb.state(t) != "" {
		t.Errorf("state after rescan = %q", tb.state(t))
	}
	invs, _ := tb.db.repos().Inverters.ListByUser(context.Background(), tb.user(t).ID)
	if len(invs) != 1 {
		t.Fatalf("inverters = %d", len(invs))
	}

	// Adding the same device again is refused as a duplicate.
	tb.text(t, "/rescan")
	waitFor(t, "second rescan", func() bool {
		msgs := tb.api.all()
		n := 0
		for _, m := range msgs {
			if strings.Contains(m.text, "Tap your inverter") {
				n++
			}
		}
		return n >= 2
	})
	tb.press(t, tb.api.last().messageID, cbOnbDev+"0")
	if _, ok := tb.api.find("already configured"); !ok {
		t.Errorf("duplicate should be reported, last = %q", tb.api.last().text)
	}
	tb.text(t, "/cancel")
	tb.expectLast(t, "Cancelled")

	// /status shows the home status with the inverter block and Refresh.
	now := tb.now()
	tb.mon.states[invs[0].ID] = &domain.InverterState{
		InverterID: invs[0].ID, Initialized: true, Online: true, LastSeenAt: &now,
		Last: &domain.Telemetry{TakenAt: now, GridPresent: true, BatterySOC: 78, BatteryPowerW: 1500, PVPowerW: 3200, LoadPowerW: 1600, TempC: 41},
	}
	tb.api.reset()
	tb.text(t, "/status")
	status := tb.expectLast(t, "🏠 Home · 14:00:00") // 12:00 UTC in Europe/Kyiv (UTC+2 in March)
	if got := status.inlineData(); len(got) != 2 || got[0] != cbHomePrefix+"refresh" || got[1] != cbHomePrefix+"power" {
		t.Fatalf("status buttons = %v", got)
	}
	if !strings.Contains(status.text, "🔋 Battery 78%, charging +1500 W") {
		t.Errorf("status text should include the battery: %q", status.text)
	}
	// Refresh reads the inverters again and edits the message.
	tb.press(t, status.messageID, cbHomePrefix+"refresh")
	refreshed := tb.api.last()
	if !refreshed.edit || !strings.HasPrefix(refreshed.text, "🏠 Home · ") {
		t.Errorf("refresh should edit the status message: %+v", refreshed)
	}
	// A failed read is noted under the inverter.
	tb.mon.refreshErr = domain.ErrDeviceUnreachable
	tb.press(t, status.messageID, cbHomePrefix+"refresh")
	tb.expectLast(t, "⚠️ The inverter did not answer just now")
	// ⚡ Power of a home with one inverter is its card, read afresh, with
	// the Back to the home; its Refresh keeps the Back.
	tb.mon.refreshErr = nil
	tb.press(t, status.messageID, cbHomePrefix+"power")
	card := tb.api.last()
	own := cbHomePrefix + "inv:" + strconv.FormatInt(invs[0].ID, 10)
	if !card.edit || strings.HasPrefix(card.text, "🏠 Home") || card.inlineData()[0] != own || lastButton(card) != cbHomePrefix+"menu" {
		t.Errorf("power card = %q %v", card.text, card.inlineData())
	}
	tb.press(t, status.messageID, own)
	if again := tb.api.last(); lastButton(again) != cbHomePrefix+"menu" {
		t.Errorf("refreshed card = %v", again.inlineData())
	}
	tb.press(t, status.messageID, cbHomePrefix+"menu")
	tb.expectLast(t, "🏠 Home · ")
	// The Status button of the alerts and of older messages still opens
	// the card.
	tb.press(t, status.messageID, domain.CBInverterStatus+strconv.FormatInt(invs[0].ID, 10))
	if old := tb.api.last(); strings.HasPrefix(old.text, "🏠 Home") || old.hasButton(cbHomePrefix+"menu") {
		t.Errorf("alert card = %q %v", old.text, old.inlineData())
	}
	// The per-inverter Status button of the alerts still refuses unknown ids.
	tb.press(t, status.messageID, domain.CBInverterStatus+"999")
	if got := tb.api.answers[len(tb.api.answers)-1]; !strings.Contains(got, "Not found") {
		t.Errorf("unknown inverter answered %q", got)
	}
}

func TestSettingsMenus(t *testing.T) {
	tb := newTestBot(t)
	tb.scanner.devices = []domain.DiscoveredDevice{sampleDevice()}
	result := runWizardToDiscovery(t, tb)
	tb.press(t, result.messageID, cbOnbDev+"0")
	tb.press(t, tb.api.last().messageID, cbOnbThrDefault)
	tb.press(t, tb.api.last().messageID, cbOnbAlert+"done")
	tb.api.reset()

	tb.text(t, "/settings")
	menu := tb.expectLast(t, "Settings")
	// What is the person's own, then the areas of the home.
	if got, want := menu.inlineData(), []string{cbMe + "menu", cbSet + "lang", cbSet + "money", cbSet + "inv", cbSet + "ai",
		cbUsers + "open", cbSet + "home", cbSet + "sys", cbSet + "close"}; !slices.Equal(got, want) {
		t.Errorf("settings menu = %v, want %v", got, want)
	}
	// The buttons say what things are set to, each in its area, which
	// goes back to the settings.
	for _, area := range []struct {
		data string
		want map[string]string
	}{
		{cbSet + "menu", map[string]string{cbSet + "inv": "☀️ Inverters: 1"}},
		{cbSet + "money", map[string]string{cbSet + "rent": "💰 Rent: ₴12,000.50, day 5", cbSet + "meters": "🔢 Meters: by day 31",
			cbSet + "hour": "⏰ Reminders at 9:00", cbSet + "utilities": "✅ Utilities on «Home»"}},
		{cbMe + "menu", map[string]string{cbMe + "alerts": "🔔 My alerts: all"}},
		{cbSet + "home", map[string]string{cbSet + "tz": "🕒 Europe/Kyiv", cbSet + "history": "🗂 Event history: 3 months"}},
	} {
		tb.press(t, menu.messageID, area.data)
		screen := tb.api.last()
		for data, want := range area.want {
			if got := tb.buttonText(t, screen, data); got != want {
				t.Errorf("%s: button %s = %q, want %q", area.data, data, got, want)
			}
		}
		if area.data != cbSet+"menu" && lastButton(screen) != cbSet+"menu" {
			t.Errorf("%s ends with %q, want the Back to the settings", area.data, lastButton(screen))
		}
	}

	// Rent submenu -> amount input -> saved.
	tb.press(t, menu.messageID, cbSet+"rent")
	rent := tb.expectLast(t, "₴12,000.50")
	tb.press(t, rent.messageID, cbSet+"rent:amount")
	tb.expectLast(t, "new monthly rent")
	if tb.state(t) != string(stSettingsRentAmount) {
		t.Fatalf("state = %q", tb.state(t))
	}
	tb.text(t, "-5")
	tb.expectLast(t, "valid amount")
	tb.text(t, "9000")
	// Back in the rent menu it was changed from.
	saved := tb.expectLast(t, "Saved")
	if !strings.Contains(saved.text, "💰 Rent: ₴9,000") || !saved.hasButton(cbSet+"rent:amount") {
		t.Errorf("rent menu after save = %q %v", saved.text, saved.inlineData())
	}
	if tb.state(t) != "" {
		t.Errorf("state after save = %q", tb.state(t))
	}

	// Currency picker (stateless).
	tb.press(t, menu.messageID, cbSet+"rent:currency")
	pick := tb.expectLast(t, "currency of your payments")
	tb.press(t, pick.messageID, cbSet+"cur:EUR")
	tb.expectLast(t, "€9,000")

	// The hour: a button, or typed with validation.
	tb.press(t, menu.messageID, cbSet+"hour")
	hours := tb.expectLast(t, "When should the reminders come?")
	if got := tb.buttonText(t, hours, cbSet+"hour:9"); got != "✅ 9:00" {
		t.Errorf("current hour = %q", got)
	}
	tb.press(t, hours.messageID, cbSet+"hour:other")
	tb.expectLast(t, "which hour")
	tb.text(t, "25")
	tb.expectLast(t, "from 0 to 23")
	tb.text(t, "20")
	st, _ := tb.db.repos().HomeSettings.Get(context.Background(), tb.user(t).ID)
	if st.NotifyHour != 20 || st.RentCurrency != domain.CurrencyEUR || st.RentAmount != 900000 {
		t.Errorf("settings = %+v", st)
	}
	tb.press(t, menu.messageID, cbSet+"hour:18")
	if got := tb.buttonText(t, tb.api.last(), cbSet+"hour"); got != "⏰ Reminders at 18:00" {
		t.Errorf("after the hour button = %q", got)
	}
	tb.press(t, menu.messageID, cbSet+"hour:24")
	if got := tb.lastAnswer(); !strings.Contains(got, "pick one") {
		t.Errorf("hour 24 = %q", got)
	}
	// The time zone: a button, or typed.
	tb.press(t, menu.messageID, cbSet+"tz")
	zones := tb.expectLast(t, "🕒 The time zone of the home: Europe/Kyiv")
	if got := tb.buttonText(t, zones, cbSet+"tz:Europe/Kyiv"); got != "✅ Europe/Kyiv" {
		t.Errorf("current zone = %q", got)
	}
	tb.press(t, zones.messageID, cbSet+"tz:Europe/Berlin")
	if tb.user(t).Timezone != "Europe/Berlin" {
		t.Errorf("timezone = %q", tb.user(t).Timezone)
	}
	tb.press(t, menu.messageID, cbSet+"tz:other")
	prompt := tb.expectLast(t, "IANA")
	if !prompt.hasButton(cbSet + "cancel") {
		t.Fatalf("prompt lacks cancel: %v", prompt.inlineData())
	}
	tb.press(t, prompt.messageID, cbSet+"cancel")
	tb.expectLast(t, "Cancelled")
	if tb.state(t) != "" {
		t.Errorf("state after cancel = %q", tb.state(t))
	}
	tb.press(t, menu.messageID, cbSet+"tz:other")
	tb.text(t, "Mars/Olympus")
	tb.expectLast(t, "Unknown time zone")
	tb.text(t, "Europe/Warsaw")
	if tb.user(t).Timezone != "Europe/Warsaw" {
		t.Errorf("timezone = %q", tb.user(t).Timezone)
	}

	// Location, in 📍 Home: two-step input, back to it.
	tb.press(t, menu.messageID, cbSet+"home")
	// The wizard does not ask for it.
	place := tb.expectLast(t, "📍 The home\n\n🏠 Address: not set")
	for _, d := range []string{cbSet + "location", cbSet + "tz", cbSet + "history", cbSet + "menu"} {
		if !place.hasButton(d) {
			t.Errorf("📍 Home lacks %s: %v", d, place.inlineData())
		}
	}
	tb.press(t, place.messageID, cbSet+"location")
	tb.expectLast(t, "Enter your city")
	tb.text(t, "Springfield")
	tb.expectLast(t, "Enter your address")
	tb.text(t, "Seaside 5")
	tb.expectLast(t, "📍 The home\n\n🏠 Address: Springfield, Seaside 5")
	// 🧰 More of earlier builds: its button opens the settings.
	tb.press(t, menu.messageID, cbSet+"more")
	if got := tb.api.last(); !got.hasButton(cbSet+"sys") || !got.hasButton(cbSet+"ai") {
		t.Errorf("set:more opens %q %v, want the settings", got.text, got.inlineData())
	}

	// Inverter submenu: what it is for, the threshold, the alerts, the name;
	// the technical data, pausing and deleting a button away.
	tb.press(t, menu.messageID, cbSet+"inv")
	list := tb.expectLast(t, "Your inverters")
	if !list.hasButton(cbInv+"menu:1") || !list.hasButton(cbInv+"rescan") {
		t.Fatalf("inverter list buttons = %v", list.inlineData())
	}
	tb.press(t, list.messageID, cbInv+"menu:1")
	sub := tb.expectLast(t, "🔀 What for: 🔄 Find out by itself (now: backup)\n🪫 Battery threshold: 30%\n🔔 Alerts on: 14 of 18")
	if got := strings.Join(sub.inlineData(), " "); got != "inv:status:1 inv:alerts:1 inv:mode:1 inv:edit:threshold:1 inv:trace:1 inv:edit:name:1 inv:tech:1 inv:list" {
		t.Fatalf("submenu buttons = %s", got)
	}
	// The records of the grid: off by default, a toggle explains itself.
	for _, want := range []bool{true, false} {
		tb.press(t, sub.messageID, cbInv+"trace:1")
		inv, err := tb.deps.Inverters.Get(context.Background(), 1, 1)
		if err != nil || inv.GridTrace != want {
			t.Fatalf("records on = %v, %v; want %v", inv.GridTrace, err, want)
		}
	}
	if answers := tb.api.answers; len(answers) < 2 || !strings.Contains(answers[len(answers)-2], "2 min before and 3 min after") {
		t.Errorf("answers = %q", answers)
	}
	tb.press(t, sub.messageID, cbInv+"edit:name:1")
	tb.expectLast(t, "new name")
	tb.text(t, "Garage")
	tb.expectLast(t, "☀️ Garage · ")
	tb.press(t, sub.messageID, cbInv+"edit:threshold:1")
	tb.text(t, "0")
	tb.expectLast(t, "from 1 to 99")
	tb.text(t, "45")
	if got := tb.buttonText(t, tb.api.last(), cbInv+"edit:threshold:1"); got != "🪫 Threshold: 45%" {
		t.Errorf("threshold button = %q", got)
	}
	tb.press(t, sub.messageID, cbInv+"tech:1")
	tech := tb.expectLast(t, "🧰 Garage: technical data")
	if !strings.Contains(tech.text, "Power: 6000 W") || !tech.hasButton(cbInv+"del:1") || !tech.hasButton(cbInv+"toggle:1") {
		t.Fatalf("technical data = %q %v", tech.text, tech.inlineData())
	}
	tb.press(t, tech.messageID, cbInv+"edit:overheat:1")
	tb.text(t, "70.5")
	tb.expectLast(t, "Overheating: above 70.5 °C")

	// The alerts in groups: a group switches its alerts together.
	tb.press(t, sub.messageID, cbInv+"alerts:1")
	al := tb.expectLast(t, "What to tell everyone of the home (Garage)")
	if got := tb.buttonText(t, al, cbInv+"ag:1:sun"); got != "✅ The sun" {
		t.Fatalf("sun group = %q (%v)", got, al.inlineData())
	}
	tb.press(t, al.messageID, cbInv+"ag:1:sun")
	alerts, _ := tb.db.repos().Inverters.GetAlerts(context.Background(), 1)
	if alerts[domain.EventPVStopped] || alerts[domain.EventPVStarted] {
		t.Error("the sun should be off")
	}
	if got := tb.buttonText(t, tb.api.last(), cbInv+"ag:1:sun"); got != "⬜ The sun" {
		t.Errorf("sun group after = %q", got)
	}
	tb.press(t, al.messageID, cbInv+"ag:1:weather")
	if got := tb.lastAnswer(); got == "" {
		t.Error("an unknown group is refused")
	}
	// One by one: press the toggle exactly as the keyboard renders it
	// ("inv:alert:<id>:<event>"); one of a group on makes it partly on.
	tb.press(t, al.messageID, cbInv+"alertsall:1")
	one := tb.api.last()
	toggle := ""
	for _, d := range one.inlineData() {
		if strings.HasSuffix(d, ":"+string(domain.EventPVStopped)) {
			toggle = d
		}
	}
	if toggle != cbInv+"alert:1:"+string(domain.EventPVStopped) || !one.hasButton(cbInv+"alerts:1") {
		t.Fatalf("toggle button data = %q, keyboard = %v", toggle, one.inlineData())
	}
	tb.press(t, one.messageID, toggle)
	if alerts, _ := tb.db.repos().Inverters.GetAlerts(context.Background(), 1); !alerts[domain.EventPVStopped] {
		t.Error("pv_stopped should be on")
	}
	tb.press(t, one.messageID, cbInv+"alerts:1")
	if got := tb.buttonText(t, tb.api.last(), cbInv+"ag:1:sun"); got != "🔸 The sun" {
		t.Errorf("a group partly on = %q", got)
	}

	// What it is for: the menu explains, the choice is stored and the
	// monitor reloaded.
	tb.press(t, sub.messageID, cbInv+"mode:1")
	modes := tb.expectLast(t, "What is Garage for? Now: 🔄 Find out by itself (now: backup).")
	if !modes.hasButton(cbInv+"mode:solar:1") || !modes.hasButton(cbInv+"mode:backup:1") || !modes.hasButton(cbInv+"menu:1") {
		t.Fatalf("mode buttons = %v", modes.inlineData())
	}
	before := tb.mon.reloads.Load()
	tb.press(t, modes.messageID, cbInv+"mode:solar:1")
	if inv, _ := tb.db.repos().Inverters.Get(context.Background(), 1); inv.Mode != domain.ModeSolar || tb.mon.reloads.Load() != before+1 {
		t.Errorf("mode = %q, reloads = %d", inv.Mode, tb.mon.reloads.Load())
	}
	tb.expectLast(t, "🔀 What for: ☀️ Solar station")
	// A solar station's alerts marks what it does not send.
	tb.press(t, sub.messageID, cbInv+"alertsall:1")
	tb.expectLast(t, "📓 — normal for a solar station")
	tb.press(t, modes.messageID, cbInv+"mode:sometimes:1")
	if got := tb.lastAnswer(); !strings.Contains(got, "Unknown operating mode") {
		t.Errorf("an unknown mode = %q", got)
	}
	reloads := tb.mon.reloads.Load()
	tb.press(t, tech.messageID, cbInv+"toggle:1")
	inv, _ := tb.db.repos().Inverters.Get(context.Background(), 1)
	if inv.Enabled || tb.mon.reloads.Load() != reloads+1 {
		t.Errorf("toggle: enabled=%v reloads=%d", inv.Enabled, tb.mon.reloads.Load())
	}
	if got := tb.buttonText(t, tb.api.last(), cbInv+"toggle:1"); got != "▶️ Follow it again" {
		t.Errorf("paused = %q", got)
	}
	// Deleting asks with the way back first and the pause named.
	tb.press(t, tech.messageID, cbInv+"del:1")
	confirm := tb.expectLast(t, "🗑 Delete «Garage»? All of its history goes.")
	if got := strings.Join(confirm.inlineData(), " "); got != "inv:tech:1 inv:del:yes:1" {
		t.Fatalf("delete confirm buttons = %s", got)
	}
	tb.press(t, confirm.messageID, cbInv+"del:yes:1")
	if _, err := tb.db.repos().Inverters.Get(context.Background(), 1); err == nil {
		t.Error("inverter should be deleted")
	}
	tb.expectLast(t, "No inverters configured yet")

	// Language change from the menu re-sends the reply keyboard.
	tb.press(t, menu.messageID, cbSet+"lang")
	pick = tb.expectLast(t, "Choose your language")
	tb.press(t, pick.messageID, cbLang+"ru")
	changed := tb.expectLast(t, "Язык изменён")
	if _, ok := changed.markup.(*models.ReplyKeyboardMarkup); !ok {
		t.Errorf("language change should re-send the main menu, got %T", changed.markup)
	}
	if tb.user(t).Language != domain.LangRU {
		t.Error("language not persisted")
	}
	// Closing the menu answers without error.
	tb.press(t, menu.messageID, cbSet+"close")
}

// TestPanicRecovery: a panicking handler is recovered and does not leak.
func TestPanicRecovery(t *testing.T) {
	tb := newTestBot(t)
	tb.callbacks.add("boom:", func(context.Context, *call, string) { panic("kaboom") }, permAll, true)
	tb.press(t, 1, "boom:1")
}

func TestNotifierSend(t *testing.T) {
	tb := newTestBot(t)
	if err := tb.Send(context.Background(), 0, "x", nil); err == nil {
		t.Error("zero chat id should be rejected")
	}
	long := strings.Repeat("0123456789\n", 500) // 5500 runes
	err := tb.Send(context.Background(), 77, long, [][]domain.InlineButton{{{Text: "Status", Data: domain.CBInverterStatus + "1"}}})
	if err != nil {
		t.Fatalf("Send: %v", err)
	}
	msgs := tb.api.all()
	if len(msgs) != 2 {
		t.Fatalf("long text should be split into 2 messages, got %d", len(msgs))
	}
	if msgs[0].markup != nil || !msgs[1].hasButton(domain.CBInverterStatus+"1") {
		t.Error("keyboard must be attached to the last chunk only")
	}
	if msgs[1].chatID != 77 {
		t.Errorf("chat id = %d", msgs[1].chatID)
	}
}
