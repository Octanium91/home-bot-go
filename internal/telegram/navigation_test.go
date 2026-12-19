package telegram

import (
	"context"
	"strings"
	"testing"

	"github.com/Octanium91/home-bot-go/internal/domain"
	"github.com/Octanium91/home-bot-go/internal/ocr"
)

// navigation_test.go checks how a person moves between the screens: every
// screen below the first one has a Back to where it was opened from, the
// first ones close, and the buttons of older messages still open something.

// lastButton is the callback data of the last button of the message.
func lastButton(m sentMessage) string {
	data := m.inlineData()
	if len(data) == 0 {
		return ""
	}
	return data[len(data)-1]
}

// keyboardNow is the callback data of the keyboard the message has now: the
// one set last, or the one it was sent with.
func (tb *testBot) keyboardNow(m sentMessage) []string {
	tb.api.mu.Lock()
	defer tb.api.mu.Unlock()
	for i := len(tb.api.markups) - 1; i >= 0; i-- {
		if tb.api.markups[i].messageID == m.messageID {
			return tb.api.markups[i].inlineData()
		}
	}
	return m.inlineData()
}

// TestPickersGoBack: the pickers of the settings have a Back.
func TestPickersGoBack(t *testing.T) {
	tb := newTestBot(t)
	onboardWithoutInverter(t, tb)
	tb.text(t, "/settings")
	menu := tb.api.last()

	tb.press(t, menu.messageID, cbSet+"lang")
	if got := lastButton(tb.api.last()); got != cbSet+"menu" {
		t.Errorf("the language picker ends with %q, want the Back to the settings", got)
	}
	tb.press(t, menu.messageID, cbSet+"rent:currency")
	if got := lastButton(tb.api.last()); got != cbSet+"rent" {
		t.Errorf("the currency picker ends with %q, want the Back to the rent", got)
	}
}

// TestListsClose: the first screen of the lists closes.
func TestListsClose(t *testing.T) {
	tb := newTestBot(t)
	withLists(tb)
	onboardWithoutInverter(t, tb)
	tb.text(t, "/lists")
	lists := tb.api.last()
	if got := lastButton(lists); got != cbLists+"close" {
		t.Fatalf("the lists end with %q, want Close", got)
	}
	tb.press(t, lists.messageID, cbLists+"close")
	if kb := tb.keyboardNow(lists); len(kb) != 0 {
		t.Errorf("after Close the buttons stay: %v", kb)
	}
}

// TestSettingsAreas: every area of the settings opens from the first
// screen and goes back to it, and what an area holds goes back to the area.
func TestSettingsAreas(t *testing.T) {
	tb := newTestBot(t)
	onboardWithoutInverter(t, tb)
	withAssistant(tb)
	withBotSettings(t, tb)
	tb.text(t, "/settings")
	menu := tb.api.last()

	for area, leaves := range map[string][]string{
		cbSet + "money": {cbSet + "rent", cbSet + "meters", cbSet + "hour", cbSet + "util"},
		cbSet + "ai":    {cbSet + "prov", cbSet + "ast", cbSet + "ocr", cbSet + "stt"},
		cbSet + "home":  {cbSet + "tz"},
		cbSet + "sys":   {cbSet + "bot"},
		cbMe + "menu":   {cbMe + "alerts", cbMe + "digest", cbMe + "evening"},
		cbSet + "inv":   nil,
	} {
		tb.press(t, menu.messageID, area)
		screen := tb.api.last()
		if !screen.edit || lastButton(screen) != cbSet+"menu" {
			t.Errorf("%s: edit=%v, ends with %q, want the Back to the settings", area, screen.edit, lastButton(screen))
		}
		for _, leaf := range leaves {
			tb.press(t, menu.messageID, leaf)
			if got := lastButton(tb.api.last()); got != area {
				t.Errorf("%s ends with %q, want the Back to %s", leaf, got, area)
			}
		}
	}
	// The people are a section of their own: a new message.
	tb.press(t, menu.messageID, cbUsers+"open")
	if people := tb.expectLast(t, "👥 People of the home"); people.edit {
		t.Error("the people replaced the settings")
	}
}

// TestKeysAndServers: the Google key and the address of the home server
// are asked for in one place, and the answer comes back there.
func TestKeysAndServers(t *testing.T) {
	tb := newTestBot(t)
	onboardWithoutInverter(t, tb)
	setupOCR(t, tb, meterExt(1, domain.MeterGas), nil)
	tb.text(t, "/settings")
	menu := tb.api.last()
	tb.press(t, menu.messageID, cbSet+"prov")
	prov := tb.expectLast(t, "🔑 Keys and servers")
	if !strings.Contains(prov.text, "☁️ Google (Gemini): key not set") || !strings.Contains(prov.text, "🏠 Home server (Ollama): http://ollama.test:11434") {
		t.Errorf("screen = %q", prov.text)
	}

	tb.press(t, prov.messageID, cbSet+"prov:key")
	tb.expectLast(t, "🔑 The Google key is free")
	tb.text(t, "AIzaSyTest0123456789abcdefghijklmnopq")
	saved := tb.expectLast(t, "✅ Saved.")
	if !strings.Contains(saved.text, "🔑 Keys and servers") || !strings.Contains(saved.text, "key AIza…nopq") || lastButton(saved) != cbSet+"ai" {
		t.Errorf("after the key = %q %v", saved.text, saved.inlineData())
	}

	tb.press(t, prov.messageID, cbSet+"prov:url")
	tb.text(t, "http://192.168.1.5:11434/")
	saved = tb.expectLast(t, "🏠 Home server (Ollama): http://192.168.1.5:11434")
	if !strings.Contains(saved.text, "🔑 Keys and servers") {
		t.Errorf("after the address = %q", saved.text)
	}
	s, _ := tb.deps.Home.Settings(context.Background(), tb.user(t).ID)
	if s.OCR.GeminiKey == "" || s.OCR.OllamaURL != "http://192.168.1.5:11434" {
		t.Errorf("stored = %+v", s.OCR)
	}

	// The key button 📷 Photos had in earlier builds still asks, and
	// comes back to the photos.
	tb.press(t, menu.messageID, cbSet+"ocr:key")
	tb.expectLast(t, "🔑 The Google key is free")
	tb.text(t, "AIzaSyTest0123456789abcdefghijklmnopq")
	tb.expectLast(t, "📷 Photo recognition")
}

// TestBillsHub: 💸 Bills says what is due and opens what the section
// holds; the first screens of /pay and /report go back to it.
func TestBillsHub(t *testing.T) {
	tb := newTestBot(t)
	onboardWithoutInverter(t, tb)
	tb.text(t, "💸 Bills")
	hub := tb.expectLast(t, "💸 Bills")
	if !strings.Contains(hub.text, "Rent") || !strings.Contains(hub.text, "📷 Or just send a photo") {
		t.Errorf("hub = %q", hub.text)
	}
	for _, d := range []string{cbPay + "menu", cbMtr + "start:2026-03", cbReport + "menu", cbBills + "close"} {
		if !hub.hasButton(d) {
			t.Errorf("hub lacks %s: %v", d, hub.inlineData())
		}
	}
	for _, d := range []string{cbPay + "menu", cbReport + "menu"} {
		tb.press(t, hub.messageID, d)
		if screen := tb.api.last(); !screen.edit || lastButton(screen) != cbBills+"menu" {
			t.Errorf("%s: edit=%v, ends with %q, want the Back to the bills", d, screen.edit, lastButton(screen))
		}
		tb.press(t, hub.messageID, cbBills+"menu")
		tb.expectLast(t, "💸 Bills")
	}
	// The commands open the same screens, with the same Back.
	tb.text(t, "/pay")
	if got := lastButton(tb.api.last()); got != cbBills+"menu" {
		t.Errorf("/pay ends with %q", got)
	}
	tb.press(t, hub.messageID, cbBills+"close")
	if kb := tb.keyboardNow(hub); len(kb) != 0 {
		t.Errorf("after Close the buttons stay: %v", kb)
	}
}

// TestBillsHubRoles: a viewer has neither the section nor its button.
func TestBillsHubRoles(t *testing.T) {
	tb := newTestBot(t)
	onboardWithoutInverter(t, tb)
	if _, ok := tb.menuCommand("💸 Рахунки"); !ok {
		t.Error("the Ukrainian label is not a menu button")
	}
	if allows(domain.RoleObserver, commandPerms[cmdBills]) {
		t.Error("a viewer may open the bills")
	}
	if e, _, ok := tb.callbacks.lookup(cbBills + "menu"); !ok || e.perm != permRecord {
		t.Errorf("bills: callbacks = %+v %v", e, ok)
	}
}

// TestAskPlaceholder: with the assistant on the input field says that a
// question may just be asked.
func TestAskPlaceholder(t *testing.T) {
	tb := newTestBot(t)
	onboardWithoutInverter(t, tb)
	home := tb.user(t).ID
	ctx := context.Background()
	if got := tb.mainMenu(ctx, home, domain.LangEN, domain.RoleSuperuser).InputFieldPlaceholder; got != "Pick an action or send a photo 📷" {
		t.Errorf("without the assistant = %q", got)
	}
	withAssistant(tb)
	tb.setSettings(t, func(s *domain.HomeSettings) {
		s.OCR.GeminiKey = "AIzaSyTest0123456789abcdefghijklmnopq"
		s.Assistant = domain.AssistantSettings{Enabled: true, Provider: ocr.ReaderGemini}
	})
	if got := tb.mainMenu(ctx, home, domain.LangEN, domain.RoleSuperuser).InputFieldPlaceholder; got != "Ask a question or send a photo 📷" {
		t.Errorf("with the assistant = %q", got)
	}
	if got := tb.mainMenu(ctx, home, domain.LangEN, domain.RoleObserver).InputFieldPlaceholder; got != "Ask a question or tap «🏠 Home»" {
		t.Errorf("a viewer with the assistant = %q", got)
	}
}
