package telegram

import (
	"context"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Octanium91/home-bot-go/internal/domain"
	"github.com/Octanium91/home-bot-go/internal/ocr"
	"github.com/Octanium91/home-bot-go/internal/scheduler"
)

func TestDigestSettings(t *testing.T) {
	tb := newTestBot(t)
	onboardWithoutInverter(t, tb)

	tb.text(t, "/settings")
	tb.press(t, tb.api.last().messageID, cbMe+"menu")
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
	tb.press(t, tb.api.last().messageID, cbMe+"menu")
	if got := tb.buttonText(t, tb.api.last(), cbMe+"digest"); got != "🌅 Morning digest: 8:00" {
		t.Errorf("settings button after = %q", got)
	}
}

func TestParseDigestAnswer(t *testing.T) {
	parts := []domain.DigestPart{domain.DigestTip, domain.DigestHolidays, domain.DigestFun}
	got, none := parseDigestAnswer("Sure!\n**TIP:** Rain from 12 to 15.\nholidays: -\nFUN: Bees can recognise faces.\nextra", parts)
	if got[domain.DigestTip] != "Rain from 12 to 15." || got[domain.DigestFun] != "Bees can recognise faces." {
		t.Errorf("parsed = %v", got)
	}
	if _, ok := got[domain.DigestHolidays]; ok {
		t.Errorf("a dash is no holiday: %v", got)
	}
	// The dash is told apart from a part the answer does not have.
	if !slices.Equal(none, []domain.DigestPart{domain.DigestHolidays}) {
		t.Errorf("parts with nothing that day = %v", none)
	}
	if got, none := parseDigestAnswer("FUN: a joke", []domain.DigestPart{domain.DigestTip}); len(got) != 0 || len(none) != 0 {
		t.Errorf("a part not asked for = %v %v", got, none)
	}
}

func TestAdvise(t *testing.T) {
	tb := newTestBot(t)
	onboardWithoutInverter(t, tb)
	chats, log := withAssistant(tb)
	home := tb.user(t)
	parts := []domain.DigestPart{domain.DigestTip, domain.DigestHolidays}

	// The assistant off: nothing, nothing asked.
	ask := scheduler.Advice{Home: home, Person: home, Lang: domain.LangRU, Day: time.Date(2026, 12, 5, 0, 0, 0, 0, time.UTC),
		Shared: "The digest is about TODAY", Personal: "Now: Saturday", Parts: parts}
	if got := tb.Advise(context.Background(), ask); got != nil {
		t.Errorf("advice without the assistant = %v", got)
	}

	tb.setSettings(t, func(s *domain.HomeSettings) {
		s.Assistant = domain.AssistantSettings{Enabled: true, Provider: ocr.ReaderOllama}
	})
	chats.ollama.answer = "TIP: Дождь с 12 до 15, возьмите зонт.\nHOLIDAYS: День святого Николая"
	got := tb.Advise(context.Background(), ask)
	if got[domain.DigestTip] != "Дождь с 12 до 15, возьмите зонт." || got[domain.DigestHolidays] != "День святого Николая" {
		t.Errorf("advice = %v", got)
	}
	// Two requests: the holidays of the home with the shared facts, the
	// tip of the person with theirs.
	if len(log.reqs) != 2 || log.reqs[0].Question != "[digest] holidays" || log.reqs[1].Question != "[digest] tip" ||
		log.reqs[0].Status != "ok" || log.reqs[0].Provider != ocr.ReaderOllama {
		t.Errorf("log = %+v", log.reqs)
	}
	reqs := chats.ollama.requests
	if len(reqs) != 2 || !strings.HasSuffix(reqs[0], "The digest is about TODAY") || strings.Contains(reqs[0], "TIP:") ||
		!strings.HasSuffix(reqs[1], "Now: Saturday") || strings.Contains(reqs[1], "HOLIDAYS:") {
		t.Errorf("requests = %q", reqs)
	}
	if !strings.Contains(digestPrompt(domain.LangRU, parts, false), "Write in Russian") || strings.Contains(digestPrompt(domain.LangRU, parts, false), "FUN:") {
		t.Errorf("prompt = %s", digestPrompt(domain.LangRU, parts, false))
	}
}

func TestEveningSettings(t *testing.T) {
	tb := newTestBot(t)
	onboardWithoutInverter(t, tb)

	tb.text(t, "/settings")
	tb.press(t, tb.api.last().messageID, cbMe+"menu")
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
	ask := scheduler.Advice{Home: home, Person: home, Lang: domain.LangEN, Day: time.Date(2026, 12, 5, 0, 0, 0, 0, time.UTC),
		Shared: "facts", Parts: parts}
	got := tb.Advise(context.Background(), ask)
	if got[domain.DigestEvents] != "Concert in the park at 18:00" || !chats.gemini.opts.Search {
		t.Errorf("Gemini: %v, search %v", got, chats.gemini.opts.Search)
	}

	// The home server cannot search: the events are not asked for.
	tb.setSettings(t, func(s *domain.HomeSettings) { s.Assistant.Provider = ocr.ReaderOllama })
	chats.ollama.answer = "HOLIDAYS: St. Nicholas Day\nEVENTS: made up"
	got = tb.Advise(context.Background(), ask)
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

// adviseFixture is a home with Gemini as its assistant and two people of
// it who get the same digest.
func adviseFixture(t *testing.T) (*testBot, *fakeChats, scheduler.Advice, *domain.User) {
	t.Helper()
	tb := newTestBot(t)
	onboardWithoutInverter(t, tb)
	chats, _ := withAssistant(tb)
	tb.setSettings(t, func(s *domain.HomeSettings) {
		s.Assistant = domain.AssistantSettings{Enabled: true, Provider: ocr.ReaderGemini}
		s.OCR.GeminiKey = "AIzaTestKey0123456789abcdefghijklmnop"
	})
	home := tb.user(t)
	other := &domain.User{ID: home.ID + 100, HomeID: home.ID, Role: domain.RoleObserver, Language: domain.LangEN}
	ask := scheduler.Advice{Home: home, Person: home, Lang: domain.LangEN, Day: time.Date(2026, 12, 5, 0, 0, 0, 0, time.UTC),
		Shared: "The digest is about TODAY, Saturday 2026-12-05.", Personal: "Now: Saturday. The family's plans that day: 18:00 Guests.",
		Parts: []domain.DigestPart{domain.DigestHolidays, domain.DigestEvents, domain.DigestFun}}
	return tb, chats, ask, other
}

func TestAdviseAsksTheSharedPartsOnceADay(t *testing.T) {
	tb, chats, ask, other := adviseFixture(t)
	ctx := context.Background()
	chats.gemini.answer = "HOLIDAYS: St. Nicholas Day\nEVENTS: -\nFUN: Bees can recognise faces."
	first := tb.Advise(ctx, ask)

	// The second person of the home gets the same lines without a request,
	// the events that are not there included.
	second := ask
	second.Person = other
	chats.gemini.answer = "HOLIDAYS: another\nEVENTS: another\nFUN: another"
	got := tb.Advise(ctx, second)
	if len(chats.gemini.requests) != 1 || got[domain.DigestHolidays] != "St. Nicholas Day" || got[domain.DigestFun] != first[domain.DigestFun] {
		t.Errorf("requests %d, second = %v", len(chats.gemini.requests), got)
	}
	if _, ok := got[domain.DigestEvents]; ok {
		t.Errorf("events the model had none of = %v", got)
	}
	// One request, one search in the ledger, on the person who asked first.
	if rows := tb.aiRows(); len(rows) != 1 || rows[0].Searches != 1 || rows[0].ActorID != ask.Home.ID {
		t.Errorf("ledger = %+v", rows)
	}

	// A tip is the person's own: asked each time, with their facts, and the
	// shared request never saw them.
	second.Parts = []domain.DigestPart{domain.DigestTip, domain.DigestFun}
	chats.gemini.answer = "TIP: Rain from 12 to 15."
	got = tb.Advise(ctx, second)
	reqs := chats.gemini.requests
	if len(reqs) != 2 || got[domain.DigestTip] != "Rain from 12 to 15." || got[domain.DigestFun] != "Bees can recognise faces." ||
		!strings.Contains(reqs[1], "18:00 Guests") || strings.Contains(reqs[0], "Guests") || chats.gemini.opts.Search {
		t.Errorf("tip: requests %q, got %v", reqs, got)
	}

	// Another language, style, side or day is another answer.
	for name, change := range map[string]func(a *scheduler.Advice){
		"language": func(a *scheduler.Advice) { a.Lang = domain.LangUK },
		"style": func(a *scheduler.Advice) {
			p := *other
			p.DigestStyle = domain.DigestLively
			a.Person = &p
		},
		"side": func(a *scheduler.Advice) { a.Evening = true },
		"day":  func(a *scheduler.Advice) { a.Day = a.Day.AddDate(0, 0, 1) },
	} {
		before := len(chats.gemini.requests)
		a := ask
		a.Parts = []domain.DigestPart{domain.DigestFun}
		change(&a)
		chats.gemini.answer = "FUN: " + name
		if got := tb.Advise(ctx, a); got[domain.DigestFun] != name || len(chats.gemini.requests) != before+1 {
			t.Errorf("%s: got %v, requests %d → %d", name, got, before, len(chats.gemini.requests))
		}
	}
	// Another model too.
	before := len(chats.ollama.requests)
	tb.setSettings(t, func(s *domain.HomeSettings) { s.Assistant.Provider = ocr.ReaderOllama })
	chats.ollama.answer = "FUN: from the home server"
	if got := tb.Advise(ctx, ask); got[domain.DigestFun] != "from the home server" || len(chats.ollama.requests) != before+1 {
		t.Errorf("another provider: %v", got)
	}
}

func TestAdviseAsksOnlyForTheMissingParts(t *testing.T) {
	tb, chats, ask, other := adviseFixture(t)
	ctx := context.Background()
	ask.Parts = []domain.DigestPart{domain.DigestHolidays}
	chats.gemini.answer = "HOLIDAYS: St. Nicholas Day"
	tb.Advise(ctx, ask)
	if chats.gemini.opts.Search {
		t.Error("the holidays alone were searched for")
	}

	// The second person also wants the events: only they are asked for.
	second := ask
	second.Person = other
	second.Parts = []domain.DigestPart{domain.DigestHolidays, domain.DigestEvents}
	chats.gemini.answer = "HOLIDAYS: another\nEVENTS: Fair on the square at 12:00"
	got := tb.Advise(ctx, second)
	reqs := chats.gemini.requests
	if len(reqs) != 2 || strings.Contains(reqs[1], "HOLIDAYS:") || !strings.Contains(reqs[1], "EVENTS:") || !chats.gemini.opts.Search ||
		got[domain.DigestHolidays] != "St. Nicholas Day" || got[domain.DigestEvents] != "Fair on the square at 12:00" {
		t.Errorf("requests %q, got %v", reqs, got)
	}
	if rows := tb.aiRows(); len(rows) != 2 || rows[0].Searches != 0 || rows[1].Searches != 1 || rows[1].ActorID != other.ID {
		t.Errorf("ledger = %+v", rows)
	}
}

func TestAdviseKeepsNoFailedAnswer(t *testing.T) {
	tb, chats, ask, other := adviseFixture(t)
	ctx := context.Background()
	ask.Parts = []domain.DigestPart{domain.DigestHolidays, domain.DigestFun}

	// A failure, then an answer without one of the lines: neither is kept.
	chats.gemini.err = context.DeadlineExceeded
	if got := tb.Advise(ctx, ask); got != nil {
		t.Errorf("advice of a failed request = %v", got)
	}
	chats.gemini.err = nil
	chats.gemini.answer = "FUN: Bees can recognise faces."
	second := ask
	second.Person = other
	if got := tb.Advise(ctx, second); got[domain.DigestFun] == "" || len(chats.gemini.requests) != 2 {
		t.Errorf("after the failure: %v, requests %d", got, len(chats.gemini.requests))
	}
	// The holidays are asked again, alone; the fun is there already.
	chats.gemini.answer = "HOLIDAYS: St. Nicholas Day"
	got := tb.Advise(ctx, ask)
	reqs := chats.gemini.requests
	if len(reqs) != 3 || strings.Contains(reqs[2], "FUN:") || got[domain.DigestHolidays] != "St. Nicholas Day" ||
		got[domain.DigestFun] != "Bees can recognise faces." {
		t.Errorf("requests %q, got %v", reqs, got)
	}
	if rows := tb.aiRows(); len(rows) != 3 || rows[0].Failed != 1 {
		t.Errorf("ledger = %+v", rows)
	}
}

func TestAdviseAtTheSameMinuteAsksOnce(t *testing.T) {
	tb, chats, ask, _ := adviseFixture(t)
	ask.Parts = []domain.DigestPart{domain.DigestHolidays, domain.DigestFun}
	chats.gemini.answer = "HOLIDAYS: St. Nicholas Day\nFUN: Bees can recognise faces."
	chats.gemini.gate = make(chan struct{})
	const people = 8
	var wg sync.WaitGroup
	got := make([]map[domain.DigestPart]string, people)
	for i := range people {
		wg.Add(1)
		go func() {
			defer wg.Done()
			a := ask
			a.Person = &domain.User{ID: ask.Home.ID + int64(i) + 1, HomeID: ask.Home.ID, Role: domain.RoleObserver}
			got[i] = tb.Advise(context.Background(), a)
		}()
	}
	close(chats.gemini.gate)
	wg.Wait()
	if n := len(chats.gemini.requests); n != 1 {
		t.Errorf("requests = %d for %d digests at once", n, people)
	}
	for i, g := range got {
		if g[domain.DigestHolidays] != "St. Nicholas Day" || g[domain.DigestFun] != "Bees can recognise faces." {
			t.Errorf("digest %d = %v", i, g)
		}
	}
}

func TestDigestCacheDropsTheDaysGone(t *testing.T) {
	var c digestCache
	day := time.Date(2026, 12, 5, 0, 0, 0, 0, time.UTC)
	old := c.entry(digestKey{home: 1, day: "2026-12-05"}, day)
	if c.entry(digestKey{home: 1, day: "2026-12-05"}, day) != old {
		t.Error("the same key gave another entry")
	}
	c.entry(digestKey{home: 1, day: "2026-12-07"}, day.AddDate(0, 0, 2))
	if len(c.entries) != 2 {
		t.Errorf("entries = %d, want 2 (two days back stays)", len(c.entries))
	}
	c.entry(digestKey{home: 1, day: "2026-12-08"}, day.AddDate(0, 0, 3))
	if _, ok := c.entries[digestKey{home: 1, day: "2026-12-05"}]; ok || len(c.entries) != 2 {
		t.Errorf("the entry of three days back stayed: %d entries", len(c.entries))
	}
}
