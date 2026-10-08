package telegram

import (
	"context"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/go-telegram/bot/models"

	"github.com/Octanium91/home-bot-go/internal/domain"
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
		result, ok = tb.api.find("Pick the device")
		if !ok {
			result, ok = tb.api.find("No inverters found")
		}
		return ok
	})
	return result
}

// runWizardToScan drives a fresh user through the wizard steps up to the
// meter day, after which the network scan starts (state onb_discovery with
// the "scanning…" placeholder sent); it does not wait for the scan result.
func runWizardToScan(t *testing.T, tb *testBot) {
	t.Helper()
	tb.text(t, "/start")
	welcome := tb.expectLast(t, "choose your language")
	if !welcome.hasButton(cbOnbLang + "uk") {
		t.Fatalf("language picker missing: %v", welcome.inlineData())
	}
	if tb.state(t) != string(stOnbLanguage) {
		t.Fatalf("state = %q, want onb_language", tb.state(t))
	}

	tb.press(t, welcome.messageID, cbOnbLang+"en")
	tb.expectLast(t, "Which city")
	if u := tb.user(t); u.Language != domain.LangEN {
		t.Fatalf("language not saved: %q", u.Language)
	}

	tb.text(t, "Kyiv")
	tb.expectLast(t, "address in Kyiv")

	tb.text(t, "Main street 1, apt 2")
	ask := tb.expectLast(t, "Do you rent this home?")
	if loc, err := tb.db.repos().Locations.Get(context.Background(), tb.user(t).ID); err != nil || loc.City != "Kyiv" {
		t.Fatalf("location not saved: %v %v", loc, err)
	}
	if !ask.hasButton(cbOnbRent+"yes") || !ask.hasButton(cbOnbRent+"no") {
		t.Fatalf("rent question buttons = %v", ask.inlineData())
	}
	tb.press(t, ask.messageID, cbOnbRent+"yes")
	tb.expectLast(t, "monthly rent")

	// Validation error keeps the state and reports the reason.
	tb.text(t, "abc")
	tb.expectLast(t, "valid number")
	if tb.state(t) != string(stOnbRentAmount) {
		t.Fatalf("state after bad amount = %q", tb.state(t))
	}

	tb.text(t, "12 000,50")
	cur := tb.expectLast(t, "which currency")
	tb.press(t, cur.messageID, cbOnbCur+"UAH")
	tb.expectLast(t, "day of the month is the rent due")

	tb.text(t, "40")
	tb.expectLast(t, "from 1 to 31")
	tb.text(t, "5")
	tb.expectLast(t, "How many days before")

	tb.text(t, "3")
	meters := tb.expectLast(t, "Which meters does your home have?")
	for _, m := range domain.MeterTypes {
		if !meters.hasButton(cbOnbMtr + string(m)) {
			t.Fatalf("meter toggles = %v", meters.inlineData())
		}
	}
	tb.press(t, meters.messageID, cbOnbMtr+"done")
	meter := tb.expectLast(t, "meter readings")
	if !meter.hasButton(cbOnbMeterLast) {
		t.Fatalf("last-day button missing: %v", meter.inlineData())
	}
	tb.press(t, meter.messageID, cbOnbMeterLast)

	st, err := tb.db.repos().HomeSettings.Get(context.Background(), tb.user(t).ID)
	if err != nil {
		t.Fatalf("settings not saved: %v", err)
	}
	if st.RentAmount != 1200050 || st.RentCurrency != domain.CurrencyUAH || st.RentDay != 5 || st.RentRemindDays != 3 ||
		st.MeterDay != 31 || st.NotifyHour != 9 || !st.RentEnabled || len(st.Meters) != len(domain.MeterTypes) {
		t.Fatalf("settings = %+v", st)
	}
	if tb.state(t) != string(stOnbDiscovery) {
		t.Fatalf("state = %q, want onb_discovery", tb.state(t))
	}
	if _, ok := tb.api.find("Scanning the local network"); !ok {
		t.Fatal("scanning placeholder not sent")
	}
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
	menuText, _ := tb.inverterMenu(c, inv)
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
	wants := map[domain.Language][]string{
		domain.LangEN: {"Rated power: 6000 W (read from the device)", "Last seen: Oct 1, 2026 09:15"},
		domain.LangUK: {"Номінальна потужність: 6000 Вт (зчитано з пристрою)", "Останній зв'язок: 01.10.2026 09:15"},
		domain.LangRU: {"Номинальная мощность: 6000 Вт (", "Последняя связь: 01.10.2026 09:15"},
	}
	for lang, want := range wants {
		c := &call{actor: user, home: user, lang: lang, tr: tb.tr}
		text, _ := tb.inverterMenu(c, inv)
		for _, w := range want {
			if !strings.Contains(text, w) {
				t.Errorf("%s card missing %q:\n%s", lang, w, text)
			}
		}
		if lang != domain.LangEN && strings.Contains(text, " W (") {
			t.Errorf("%s card uses the Latin unit:\n%s", lang, text)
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
	if _, ok := tb.api.find("Rated power read from the device: 6000 W"); !ok {
		t.Error("rated power detection message missing")
	}
	thr := tb.expectLast(t, "battery level")
	if tb.state(t) != string(stOnbInvThreshold) {
		t.Fatalf("state = %q, want onb_inv_threshold", tb.state(t))
	}
	tb.press(t, thr.messageID, cbOnbThrDefault)
	alerts := tb.expectLast(t, "Which alerts")
	if len(alerts.inlineData()) != len(domain.AllEvents)+1 {
		t.Fatalf("alert keyboard has %d buttons", len(alerts.inlineData()))
	}
	invs, _ := tb.db.repos().Inverters.ListByUser(context.Background(), tb.user(t).ID)
	if len(invs) != 1 || invs[0].BatteryLowPct != 30 || invs[0].RatedPowerW != 6000 || invs[0].RatedPowerSource != domain.RatedPowerFromRegister || !invs[0].Enabled {
		t.Fatalf("inverter row = %+v", invs)
	}

	// Toggle one alert: persisted and keyboard re-rendered.
	tb.press(t, alerts.messageID, cbOnbAlert+string(domain.EventGridLost))
	al, _ := tb.db.repos().Inverters.GetAlerts(context.Background(), invs[0].ID)
	if al[domain.EventGridLost] {
		t.Error("grid_lost should be toggled off")
	}
	if len(tb.api.markups) == 0 {
		t.Error("keyboard should have been re-rendered")
	}

	tb.press(t, alerts.messageID, cbOnbAlert+"done")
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
	tb.expectLast(t, "Kyiv, Main street 1")
}

func TestOnboardingResumeAndRefusedCommands(t *testing.T) {
	tb := newTestBot(t)
	tb.text(t, "hello there")
	tb.expectLast(t, "choose your language")
	// Any input while the wizard waits for a callback repeats the prompt.
	tb.text(t, "en")
	tb.expectLast(t, "choose your language")
	welcome := tb.api.last()
	tb.press(t, welcome.messageID, cbOnbLang+"uk")
	tb.expectLast(t, "місті")
	if tb.user(t).Language != domain.LangUK {
		t.Fatal("language should be Ukrainian")
	}

	// Commands other than start/cancel/reset/language are refused and the
	// current prompt is repeated (in the new language).
	tb.text(t, "/status")
	msgs := tb.api.all()
	if len(msgs) < 2 || !strings.Contains(msgs[len(msgs)-2].text, "завершіть налаштування") || !strings.Contains(msgs[len(msgs)-1].text, "місті") {
		t.Fatalf("refused command should repeat the prompt, got %q / %q", msgs[len(msgs)-2].text, msgs[len(msgs)-1].text)
	}
	// Global callbacks are refused before onboarding.
	tb.press(t, 1, cbSet+"menu")
	if got := tb.api.answers[len(tb.api.answers)-1]; !strings.Contains(got, "завершіть") {
		t.Errorf("callback before onboarding answered %q", got)
	}

	// /cancel keeps the wizard state; /start resumes it.
	tb.text(t, "/cancel")
	tb.expectLast(t, "/start")
	if tb.state(t) != string(stOnbCity) {
		t.Fatalf("cancel must keep the wizard state, got %q", tb.state(t))
	}
	tb.text(t, "/start")
	tb.expectLast(t, "місті")
	tb.text(t, "Львів")
	tb.expectLast(t, "Львів")
}

func TestOnboardingManualSolarmanAndSkip(t *testing.T) {
	tb := newTestBot(t)
	tb.scanner.devices = nil
	tb.scanner.probeInfo = &domain.DeviceInfo{Serial: "ABC", Model: "Deye 5K", RatedPowerW: 0}

	result := runWizardToDiscovery(t, tb)
	if !strings.Contains(result.text, "No inverters found") {
		t.Fatalf("expected empty result, got %q", result.text)
	}
	tb.press(t, result.messageID, cbOnbDev+"manual")
	host := tb.expectLast(t, "IP address")
	tb.text(t, "not a host at all")
	tb.expectLast(t, "valid address")
	tb.text(t, "192.168.1.77")
	proto := tb.expectLast(t, "Which protocol does 192.168.1.77")
	_ = host
	tb.press(t, proto.messageID, cbOnbProto+string(domain.ProtocolSolarmanV5))
	tb.expectLast(t, "serial number of its Wi-Fi data logger")
	if tb.state(t) != string(stOnbInvSerial) {
		t.Fatalf("state = %q", tb.state(t))
	}
	tb.text(t, "12ab")
	tb.expectLast(t, "must be a number")
	tb.text(t, "2712345678")
	// Rated power unknown -> asked.
	power := tb.expectLast(t, "rated (nominal) power")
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
	tb.expectLast(t, "battery level")
	inv, _ := tb.db.repos().Inverters.Get(context.Background(), invs[0].ID)
	if inv.RatedPowerW != 6000 || inv.RatedPowerSource != domain.RatedPowerFromUser {
		t.Errorf("rated power = %d/%s", inv.RatedPowerW, inv.RatedPowerSource)
	}
	_ = power
	tb.text(t, "150")
	tb.expectLast(t, "from 1 to 99")
	tb.text(t, "25%")
	alerts := tb.expectLast(t, "Which alerts")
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
	tb.text(t, "Kyiv")
	tb.text(t, "Street")
	tb.press(t, tb.api.last().messageID, cbOnbRent+"yes")
	tb.text(t, "100")
	tb.press(t, tb.api.last().messageID, cbOnbCur+"EUR")
	tb.text(t, "1")
	tb.text(t, "0")
	tb.press(t, tb.api.last().messageID, cbOnbMtr+"done")
	tb.text(t, "28")
	tb.expectLast(t, "Scanning")
	// Input during the scan.
	tb.text(t, "hurry up")
	tb.expectLast(t, "still running")

	var result sentMessage
	waitFor(t, "scan result", func() bool {
		var ok bool
		result, ok = tb.api.find("Pick the device")
		return ok
	})
	tb.press(t, result.messageID, cbOnbDev+"none")
	if _, ok := tb.api.find("No inverter configured"); !ok {
		t.Error("skip message missing")
	}
	tb.expectLast(t, "Setup complete")
	if !tb.user(t).Onboarded {
		t.Error("user should be onboarded without an inverter")
	}
	if tb.scanner.scans.Load() != 1 {
		t.Errorf("scans = %d, want 1", tb.scanner.scans.Load())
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
	tb.expectLast(t, "choose your language")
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
		list, ok = tb.api.find("Pick the device")
		return ok
	})
	if tb.state(t) != string(stOnbDiscovery) {
		t.Fatalf("state = %q", tb.state(t))
	}
	// Other commands are refused while the dialogue runs.
	tb.text(t, "/status")
	tb.expectLast(t, "finish the current step")
	tb.press(t, list.messageID, cbOnbDev+"0")
	thr := tb.expectLast(t, "battery level")
	tb.press(t, thr.messageID, cbOnbThrDefault)
	alerts := tb.expectLast(t, "Which alerts")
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
			if strings.Contains(m.text, "Pick the device") {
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
	status := tb.expectLast(t, "Updated 14:00:00") // 12:00 UTC in Europe/Kyiv (UTC+2 in March)
	if got := status.inlineData(); len(got) != 1 || got[0] != cbHomePrefix+"refresh" {
		t.Fatalf("status buttons = %v", got)
	}
	if !strings.Contains(status.text, "🔋 Battery: 78%, charging 1500 W") {
		t.Errorf("status text should include the battery: %q", status.text)
	}
	// Refresh reads the inverters again and edits the message.
	tb.press(t, status.messageID, cbHomePrefix+"refresh")
	refreshed := tb.api.last()
	if !refreshed.edit || !strings.Contains(refreshed.text, "Updated") {
		t.Errorf("refresh should edit the status message: %+v", refreshed)
	}
	// A failed read is noted under the inverter.
	tb.mon.refreshErr = domain.ErrDeviceUnreachable
	tb.press(t, status.messageID, cbHomePrefix+"refresh")
	tb.expectLast(t, "Could not read the device")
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
	for _, want := range []string{cbSet + "lang", cbSet + "tz", cbSet + "rent", cbSet + "meters", cbSet + "inv", cbSet + "hour", cbSet + "location", cbSet + "close"} {
		if !menu.hasButton(want) {
			t.Errorf("settings menu lacks %q: %v", want, menu.inlineData())
		}
	}

	// Rent submenu -> amount input -> saved.
	tb.press(t, menu.messageID, cbSet+"rent")
	rent := tb.expectLast(t, "12000.50 UAH")
	tb.press(t, rent.messageID, cbSet+"rent:amount")
	tb.expectLast(t, "new monthly rent")
	if tb.state(t) != string(stSettingsRentAmount) {
		t.Fatalf("state = %q", tb.state(t))
	}
	tb.text(t, "-5")
	tb.expectLast(t, "valid amount")
	tb.text(t, "9000")
	saved := tb.expectLast(t, "Saved")
	if !strings.Contains(saved.text, "9000.00 UAH") {
		t.Errorf("summary after save = %q", saved.text)
	}
	if tb.state(t) != "" {
		t.Errorf("state after save = %q", tb.state(t))
	}

	// Currency picker (stateless).
	tb.press(t, menu.messageID, cbSet+"rent:currency")
	pick := tb.expectLast(t, "currency of your payments")
	tb.press(t, pick.messageID, cbSet+"cur:EUR")
	tb.expectLast(t, "9000.00 EUR")

	// Notify hour with validation, then cancel button on a prompt.
	tb.press(t, menu.messageID, cbSet+"hour")
	tb.expectLast(t, "which hour")
	tb.text(t, "25")
	tb.expectLast(t, "from 0 to 23")
	tb.text(t, "20")
	st, _ := tb.db.repos().HomeSettings.Get(context.Background(), tb.user(t).ID)
	if st.NotifyHour != 20 || st.RentCurrency != domain.CurrencyEUR || st.RentAmount != 900000 {
		t.Errorf("settings = %+v", st)
	}
	tb.press(t, menu.messageID, cbSet+"tz")
	prompt := tb.expectLast(t, "IANA")
	if !prompt.hasButton(cbSet + "cancel") {
		t.Fatalf("prompt lacks cancel: %v", prompt.inlineData())
	}
	tb.press(t, prompt.messageID, cbSet+"cancel")
	tb.expectLast(t, "Cancelled")
	if tb.state(t) != "" {
		t.Errorf("state after cancel = %q", tb.state(t))
	}
	tb.press(t, menu.messageID, cbSet+"tz")
	tb.text(t, "Mars/Olympus")
	tb.expectLast(t, "Unknown time zone")
	tb.text(t, "Europe/Warsaw")
	if tb.user(t).Timezone != "Europe/Warsaw" {
		t.Errorf("timezone = %q", tb.user(t).Timezone)
	}

	// Location: two-step input.
	tb.press(t, menu.messageID, cbSet+"location")
	tb.expectLast(t, "Enter your city")
	tb.text(t, "Odesa")
	tb.expectLast(t, "Enter your address")
	tb.text(t, "Seaside 5")
	tb.expectLast(t, "Odesa, Seaside 5")

	// Inverter submenu: rename, threshold, alerts, disable, delete.
	tb.press(t, menu.messageID, cbSet+"inv")
	list := tb.expectLast(t, "Your inverters")
	if !list.hasButton(cbInv+"menu:1") || !list.hasButton(cbInv+"rescan") {
		t.Fatalf("inverter list buttons = %v", list.inlineData())
	}
	tb.press(t, list.messageID, cbInv+"menu:1")
	sub := tb.expectLast(t, "Rated power: 6000 W")
	if !sub.hasButton(cbInv+"alerts:1") || !sub.hasButton(domain.CBInverterStatus+"1") || !sub.hasButton(cbInv+"del:1") {
		t.Fatalf("submenu buttons = %v", sub.inlineData())
	}
	tb.press(t, sub.messageID, cbInv+"edit:name:1")
	tb.expectLast(t, "new name")
	tb.text(t, "Garage")
	tb.expectLast(t, "Garage")
	tb.press(t, sub.messageID, cbInv+"edit:threshold:1")
	tb.text(t, "0")
	tb.expectLast(t, "from 1 to 99")
	tb.text(t, "45")
	tb.expectLast(t, "45%")
	tb.press(t, sub.messageID, cbInv+"edit:overheat:1")
	tb.text(t, "70.5")
	tb.expectLast(t, "70.5°C")
	tb.press(t, sub.messageID, cbInv+"alerts:1")
	al := tb.expectLast(t, "Alerts for Garage")
	// Press the toggle exactly as the keyboard renders it ("inv:alert:<id>:<event>").
	toggle := ""
	for _, d := range al.inlineData() {
		if strings.HasSuffix(d, ":"+string(domain.EventPVStopped)) {
			toggle = d
		}
	}
	if toggle != cbInv+"alert:1:"+string(domain.EventPVStopped) {
		t.Fatalf("toggle button data = %q, keyboard = %v", toggle, al.inlineData())
	}
	tb.press(t, al.messageID, toggle)
	alerts, _ := tb.db.repos().Inverters.GetAlerts(context.Background(), 1)
	if alerts[domain.EventPVStopped] {
		t.Error("pv_stopped should be off")
	}
	if re := tb.api.last(); !re.edit || !strings.Contains(re.text, "Alerts for Garage") {
		t.Errorf("toggle should re-render the alert keyboard, got %+v", re)
	}

	// The operating mode: the menu explains the modes, the choice is stored
	// and the monitor reloaded.
	tb.press(t, sub.messageID, cbInv+"mode:1")
	modes := tb.expectLast(t, "Operating mode of Garage: 🔄 Auto (now: backup supply).")
	if !modes.hasButton(cbInv+"mode:solar:1") || !modes.hasButton(cbInv+"mode:backup:1") || !modes.hasButton(cbInv+"menu:1") {
		t.Fatalf("mode buttons = %v", modes.inlineData())
	}
	before := tb.mon.reloads.Load()
	tb.press(t, modes.messageID, cbInv+"mode:solar:1")
	if inv, _ := tb.db.repos().Inverters.Get(context.Background(), 1); inv.Mode != domain.ModeSolar || tb.mon.reloads.Load() != before+1 {
		t.Errorf("mode = %q, reloads = %d", inv.Mode, tb.mon.reloads.Load())
	}
	tb.expectLast(t, "Operating mode: ☀️ Solar station")
	// A solar station's alerts screen marks what it journals only.
	tb.press(t, sub.messageID, cbInv+"alerts:1")
	tb.expectLast(t, "📓 A solar station keeps these in the journal only")
	tb.press(t, modes.messageID, cbInv+"mode:sometimes:1")
	if got := tb.lastAnswer(); !strings.Contains(got, "Unknown operating mode") {
		t.Errorf("an unknown mode = %q", got)
	}
	reloads := tb.mon.reloads.Load()
	tb.press(t, sub.messageID, cbInv+"toggle:1")
	inv, _ := tb.db.repos().Inverters.Get(context.Background(), 1)
	if inv.Enabled || tb.mon.reloads.Load() != reloads+1 {
		t.Errorf("toggle: enabled=%v reloads=%d", inv.Enabled, tb.mon.reloads.Load())
	}
	tb.press(t, sub.messageID, cbInv+"del:1")
	confirm := tb.expectLast(t, "Delete \"Garage\"")
	if !confirm.hasButton(cbInv+"del:yes:1") || !confirm.hasButton(cbInv+"menu:1") {
		t.Fatalf("delete confirm buttons = %v", confirm.inlineData())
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
