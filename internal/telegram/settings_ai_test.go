package telegram

import (
	"strings"
	"testing"

	"github.com/Octanium91/home-bot-go/internal/aiusage"
	"github.com/Octanium91/home-bot-go/internal/domain"
	"github.com/Octanium91/home-bot-go/internal/ocr"
)

func TestAIUsageScreen(t *testing.T) {
	tb := newTestBot(t)
	onboardWithoutInverter(t, tb)
	home := tb.user(t)

	// A photo read by the home server goes to the ledger, on whoever sent
	// it, with what the reader reported.
	ext := meterExt(12345.6, domain.MeterElectricity)
	ext.PromptTokens, ext.OutputTokens = 800, 30
	setupOCR(t, tb, ext, nil)
	tb.photoAndRead(t, "file-u", "")
	rows := tb.aiRows()
	if len(rows) != 1 || rows[0].Feature != domain.AIOCR || rows[0].Provider != ocr.ReaderOllama || rows[0].HomeID != home.ID ||
		rows[0].ActorID != home.ID || rows[0].PromptTokens != 800 || rows[0].OutputTokens != 30 || rows[0].Failed != 0 {
		t.Fatalf("ledger = %+v", rows)
	}
	today := aiusage.Local(tb.now(), home.Location())
	if !rows[0].Day.Equal(today) {
		t.Errorf("day = %v, want %v", rows[0].Day, today)
	}
	// The assistant of the day, by Gemini.
	tb.db.mu.Lock()
	tb.db.aiUsage = append(tb.db.aiUsage, domain.AIUsage{HomeID: home.ID, ActorID: home.ID, Day: today, Feature: domain.AIAssistant,
		Provider: ocr.ReaderGemini, Model: "gemini-test", Requests: 3, PromptTokens: 2_000_000, OutputTokens: 100_000})
	tb.db.mu.Unlock()

	tb.text(t, "/settings")
	tb.press(t, tb.api.last().messageID, cbSet+"more")
	more := tb.api.last()
	if got := tb.buttonText(t, more, cbSet+"aiu"); got != "📊 AI usage" {
		t.Fatalf("button = %q", got)
	}
	tb.press(t, more.messageID, cbSet+"aiu")
	screen := tb.expectLast(t, "📊 AI usage")
	for _, want := range []string{
		"Today: 4 req. · 2.1M tokens (2.0M in / 100k out)",
		"🤖 Assistant: 3 req. · 2.1M tokens",
		"📷 Photos: 1 req. · 830 tokens (800 in / 30 out)",
		"• gemini-test (gemini): 2.1M",
		"(ollama): 830 · on your server, free",
	} {
		if !strings.Contains(screen.text, want) {
			t.Errorf("screen lacks %q:\n%s", want, screen.text)
		}
	}
	if strings.Contains(screen.text, "≈") || !screen.hasButton(cbSet+"aiu:p:0") || screen.hasButton(cbSet+"aiu:p:1") {
		t.Fatalf("no price yet, one billed model: %q %v", screen.text, screen.inlineData())
	}

	// The price of the Gemini model, typed.
	tb.press(t, screen.messageID, cbSet+"aiu:p:0")
	tb.expectLast(t, "💲 Type the price of gemini-test")
	tb.text(t, "cheap")
	tb.expectLast(t, "Type two or three prices")
	tb.text(t, "0,30 2.50 35")
	priced := tb.expectLast(t, "≈ $0.85")
	if !strings.Contains(priced.text, "• gemini-test (gemini): 2.1M · ≈ $0.85") || !strings.Contains(priced.text, "$ is an estimate") {
		t.Errorf("priced screen:\n%s", priced.text)
	}
	if p := tb.db.aiPrices["gemini-test"]; p.Input != 0.30 || p.Output != 2.50 || p.Search != 35 {
		t.Errorf("price = %+v", p)
	}
	if got := tb.buttonText(t, priced, cbSet+"aiu:p:0"); got != "💲 Price of gemini-test ✅" {
		t.Errorf("price button = %q", got)
	}
	// 0 forgets it.
	tb.press(t, priced.messageID, cbSet+"aiu:p:0")
	tb.text(t, "0")
	if forgot := tb.api.last(); strings.Contains(forgot.text, "≈") {
		t.Errorf("after forgetting:\n%s", forgot.text)
	}
}

func TestParsePrice(t *testing.T) {
	for in, want := range map[string]*domain.AIPrice{
		"0.3 2.5":        {Input: 0.3, Output: 2.5},
		"$0,30 $2,50 35": {Input: 0.3, Output: 2.5, Search: 35},
	} {
		got, ok := parsePrice(in)
		if !ok || got == nil || *got != *want {
			t.Errorf("%q = %+v %v", in, got, ok)
		}
	}
	if p, ok := parsePrice("0"); !ok || p != nil {
		t.Errorf("0 = %+v %v", p, ok)
	}
	for _, bad := range []string{"", "1", "1 2 3 4", "-1 2", "a b"} {
		if _, ok := parsePrice(bad); ok {
			t.Errorf("%q accepted", bad)
		}
	}
}
