package telegram

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/Octanium91/home-bot-go/internal/domain"
	"github.com/Octanium91/home-bot-go/internal/ocr"
)

func TestDigestSettings(t *testing.T) {
	tb := newTestBot(t)
	onboardWithoutInverter(t, tb)

	tb.text(t, "/settings")
	menu := tb.api.last()
	if got := tb.buttonText(t, menu, cbMe+"digest"); got != "🌅 Morning digest: off" {
		t.Fatalf("settings button = %q", got)
	}
	tb.press(t, menu.messageID, cbMe+"digest")
	screen := tb.expectLast(t, "🌅 Morning digest\n")
	if !strings.Contains(screen.text, "State: ⏸ off") || !strings.Contains(screen.text, "Hour: 10:00") ||
		!strings.Contains(screen.text, "The weather needs the city") {
		t.Errorf("screen = %q", screen.text)
	}
	if got := tb.buttonText(t, screen, cbMe+"dg:p:weather"); !strings.HasPrefix(got, markOn) {
		t.Errorf("weather is not ticked by default: %q", got)
	}

	tb.press(t, screen.messageID, cbMe+"dg:on")
	tb.press(t, screen.messageID, cbMe+"dg:hours")
	tb.expectLast(t, "At what hour")
	tb.press(t, screen.messageID, cbMe+"dg:h:8")
	tb.press(t, screen.messageID, cbMe+"dg:p:tip")
	tb.press(t, screen.messageID, cbMe+"dg:p:yesterday")
	last := tb.expectLast(t, "State: ✅ on")
	if !strings.Contains(last.text, "Hour: 8:00") || !strings.Contains(last.text, "The AI parts are written by the home's assistant") {
		t.Errorf("screen = %q", last.text)
	}
	u := tb.user(t)
	want := []domain.DigestPart{domain.DigestWeather, domain.DigestPlans, domain.DigestShopping, domain.DigestNow, domain.DigestToday, domain.DigestTip}
	if !u.DigestEnabled || u.DigestHour != 8 || !slices.Equal(u.DigestParts, want) {
		t.Errorf("stored = %v %d %v", u.DigestEnabled, u.DigestHour, u.DigestParts)
	}
	tb.text(t, "/settings")
	if got := tb.buttonText(t, tb.api.last(), cbMe+"digest"); got != "🌅 Morning digest: 8:00" {
		t.Errorf("settings button after = %q", got)
	}
}

func TestParseDigestAnswer(t *testing.T) {
	parts := []domain.DigestPart{domain.DigestTip, domain.DigestHolidays, domain.DigestFun}
	got := parseDigestAnswer("Sure!\n**TIP:** Rain from 12 to 15.\nholidays: -\nFUN: Bees can recognise faces.\nextra", parts)
	if got[domain.DigestTip] != "Rain from 12 to 15." || got[domain.DigestFun] != "Bees can recognise faces." {
		t.Errorf("parsed = %v", got)
	}
	if _, ok := got[domain.DigestHolidays]; ok {
		t.Errorf("a dash is no holiday: %v", got)
	}
	if got := parseDigestAnswer("FUN: a joke", []domain.DigestPart{domain.DigestTip}); len(got) != 0 {
		t.Errorf("a part not asked for = %v", got)
	}
}

func TestAdvise(t *testing.T) {
	tb := newTestBot(t)
	onboardWithoutInverter(t, tb)
	chats, log := withAssistant(tb)
	home := tb.user(t)
	parts := []domain.DigestPart{domain.DigestTip, domain.DigestHolidays}

	// The assistant off: nothing, nothing asked.
	if got := tb.Advise(context.Background(), home, home, domain.LangRU, "facts", parts); got != nil {
		t.Errorf("advice without the assistant = %v", got)
	}

	tb.setSettings(t, func(s *domain.HomeSettings) {
		s.Assistant = domain.AssistantSettings{Enabled: true, Provider: ocr.ReaderOllama}
	})
	chats.ollama.answer = "TIP: Дождь с 12 до 15, возьмите зонт.\nHOLIDAYS: День святого Николая"
	got := tb.Advise(context.Background(), home, home, domain.LangRU, "Now: Saturday", parts)
	if got[domain.DigestTip] != "Дождь с 12 до 15, возьмите зонт." || got[domain.DigestHolidays] != "День святого Николая" {
		t.Errorf("advice = %v", got)
	}
	if len(log.reqs) != 1 || log.reqs[0].Question != "[digest] tip,holidays" || log.reqs[0].Status != "ok" ||
		log.reqs[0].Provider != ocr.ReaderOllama {
		t.Errorf("log = %+v", log.reqs)
	}
	if !strings.Contains(digestPrompt(domain.LangRU, parts, false), "Write in Russian") || strings.Contains(digestPrompt(domain.LangRU, parts, false), "FUN:") {
		t.Errorf("prompt = %s", digestPrompt(domain.LangRU, parts, false))
	}
}

func TestEveningSettings(t *testing.T) {
	tb := newTestBot(t)
	onboardWithoutInverter(t, tb)

	tb.text(t, "/settings")
	menu := tb.api.last()
	if got := tb.buttonText(t, menu, cbMe+"evening"); got != "🌙 Evening digest: off" {
		t.Fatalf("settings button = %q", got)
	}
	tb.press(t, menu.messageID, cbMe+"evening")
	screen := tb.expectLast(t, "🌙 Evening digest\n")
	if !strings.Contains(screen.text, "Hour: 21:00") || screen.hasButton(cbMe+"eg:p:yesterday") || !screen.hasButton(cbMe+"eg:p:events") {
		t.Errorf("screen = %q %v", screen.text, screen.inlineData())
	}
	tb.press(t, screen.messageID, cbMe+"eg:on")
	tb.press(t, screen.messageID, cbMe+"eg:hours")
	tb.expectLast(t, "At what hour")
	tb.press(t, screen.messageID, cbMe+"eg:h:22")
	tb.press(t, screen.messageID, cbMe+"eg:p:events")
	u := tb.user(t)
	want := []domain.DigestPart{domain.DigestWeather, domain.DigestPlans, domain.DigestShopping, domain.DigestToday, domain.DigestEvents}
	if !u.EveningEnabled || u.EveningHour != 22 || !slices.Equal(u.EveningParts, want) || u.DigestEnabled {
		t.Errorf("stored = %v %d %v (morning %v)", u.EveningEnabled, u.EveningHour, u.EveningParts, u.DigestEnabled)
	}
	tb.expectLast(t, "The AI parts are written by the home's assistant")
}

func TestAdviseSearchesForEvents(t *testing.T) {
	tb := newTestBot(t)
	onboardWithoutInverter(t, tb)
	chats, _ := withAssistant(tb)
	home := tb.user(t)
	parts := []domain.DigestPart{domain.DigestHolidays, domain.DigestEvents}

	tb.setSettings(t, func(s *domain.HomeSettings) {
		s.Assistant = domain.AssistantSettings{Enabled: true, Provider: ocr.ReaderGemini}
		s.OCR.GeminiKey = "AIzaTestKey0123456789abcdefghijklmnop"
	})
	chats.gemini.answer = "HOLIDAYS: -\nEVENTS: Concert in the park at 18:00"
	got := tb.Advise(context.Background(), home, home, domain.LangEN, "facts", parts)
	if got[domain.DigestEvents] != "Concert in the park at 18:00" || !chats.gemini.opts.Search {
		t.Errorf("Gemini: %v, search %v", got, chats.gemini.opts.Search)
	}

	// The home server cannot search: the events are not asked for.
	tb.setSettings(t, func(s *domain.HomeSettings) { s.Assistant.Provider = ocr.ReaderOllama })
	chats.ollama.answer = "HOLIDAYS: St. Nicholas Day\nEVENTS: made up"
	got = tb.Advise(context.Background(), home, home, domain.LangEN, "facts", parts)
	if _, ok := got[domain.DigestEvents]; ok || chats.ollama.opts.Search || got[domain.DigestHolidays] != "St. Nicholas Day" {
		t.Errorf("Ollama: %v, search %v", got, chats.ollama.opts.Search)
	}
	// Both in the ledger, on the person of the digest; the search counted
	// for Gemini only.
	rows := tb.aiRows()
	if len(rows) != 2 || rows[0].Feature != domain.AIDigest || rows[0].Provider != ocr.ReaderGemini || rows[0].Searches != 1 ||
		rows[0].ActorID != home.ID || rows[1].Provider != ocr.ReaderOllama || rows[1].Searches != 0 {
		t.Errorf("ledger = %+v", rows)
	}
	if strings.Contains(digestPrompt(domain.LangEN, []domain.DigestPart{domain.DigestHolidays}, false), "EVENTS") {
		t.Error("the prompt asks for events not chosen")
	}
}

func TestDigestStyle(t *testing.T) {
	tb := newTestBot(t)
	onboardWithoutInverter(t, tb)

	tb.text(t, "/settings")
	tb.press(t, tb.api.last().messageID, cbMe+"digest")
	screen := tb.expectLast(t, "🌅 Morning digest\n")
	if !strings.Contains(screen.text, "Style: 📋 calm") || tb.buttonText(t, screen, cbMe+"dg:style") != "🎭 Style: 📋 calm" {
		t.Fatalf("screen = %q %v", screen.text, screen.inlineData())
	}
	tb.press(t, screen.messageID, cbMe+"dg:style")
	screen = tb.expectLast(t, "Style: 😄 lively")
	if got := tb.buttonText(t, screen, cbMe+"dg:style"); got != "🎭 Style: 😄 lively" {
		t.Errorf("style button = %q", got)
	}
	if u := tb.user(t); u.DigestStyle != domain.DigestLively || u.DigestEnabled {
		t.Errorf("stored style %q, digest on %v", u.DigestStyle, u.DigestEnabled)
	}

	// One style for both digests: the evening screen shows it and turns it back.
	tb.text(t, "/settings")
	tb.press(t, tb.api.last().messageID, cbMe+"evening")
	screen = tb.expectLast(t, "Style: 😄 lively")
	tb.press(t, screen.messageID, cbMe+"eg:style")
	tb.expectLast(t, "Style: 📋 calm")
	if u := tb.user(t); u.DigestStyle != domain.DigestCalm {
		t.Errorf("stored style %q after the evening screen", u.DigestStyle)
	}
}

func TestDigestPromptTone(t *testing.T) {
	parts := []domain.DigestPart{domain.DigestTip, domain.DigestFun}
	if strings.Contains(digestPrompt(domain.LangUK, parts, false), "Tone:") {
		t.Error("a calm digest asks for a tone")
	}
	lively := digestPrompt(domain.LangUK, parts, true)
	if !strings.Contains(lively, "Tone: warm") || !strings.Contains(lively, "every time and number stays exact") ||
		!strings.Contains(lively, "Write in Ukrainian") {
		t.Errorf("lively prompt = %s", lively)
	}
}
