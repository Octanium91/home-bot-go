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
	if !strings.Contains(digestPrompt(domain.LangRU, parts), "Write in Russian") || strings.Contains(digestPrompt(domain.LangRU, parts), "FUN:") {
		t.Errorf("prompt = %s", digestPrompt(domain.LangRU, parts))
	}
}
