package telegram

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/Octanium91/home-bot-go/internal/aiusage"
	"github.com/Octanium91/home-bot-go/internal/domain"
	"github.com/Octanium91/home-bot-go/internal/ocr"
	"github.com/Octanium91/home-bot-go/internal/pdfreceipt/pdftest"
)

// spend adds requests to a provider to the ledger of the test home, today,
// on the person actorID.
func (tb *testBot) spend(t *testing.T, actorID int64, provider string, requests, searches int) {
	t.Helper()
	home := tb.user(t)
	tb.db.mu.Lock()
	defer tb.db.mu.Unlock()
	tb.db.aiUsage = append(tb.db.aiUsage, domain.AIUsage{HomeID: home.ID, ActorID: actorID, Day: aiusage.Local(tb.now(), home.Location()),
		Feature: domain.AIAssistant, Provider: provider, Model: "model-test", Requests: requests, Searches: searches})
}

// limitNotices are the messages that told the owner about a limit.
func (tb *testBot) limitNotices() []sentMessage {
	var out []sentMessage
	for _, m := range tb.api.all() {
		if !m.edit && m.hasButton(cbSet+"aiu:l") && strings.Contains(m.text, "This message comes once") {
			out = append(out, m)
		}
	}
	return out
}

// journaledLimits are the details of the limits the journal keeps.
func journaledLimits(j *memJournal) []map[string]any {
	return journaledVoice(j, domain.EntryAILimitReached)
}

func TestAILimitsScreen(t *testing.T) {
	tb := newTestBot(t)
	onboardWithoutInverter(t, tb)
	home := tb.user(t)
	tb.spend(t, home.ID, ocr.ReaderGemini, 7, 2)
	tb.spend(t, home.ID+1, ocr.ReaderGemini, 30, 1)
	tb.spend(t, home.ID, ocr.ReaderOllama, 500, 0) // the home's server is not counted

	tb.text(t, "/settings")
	tb.press(t, tb.api.last().messageID, cbSet+"aiu")
	screen := tb.expectLast(t, "🚦 Limits: none.")
	if got := tb.buttonText(t, screen, cbSet+"aiu:l"); got != "🚦 Limits" {
		t.Fatalf("button = %q", got)
	}
	tb.press(t, screen.messageID, cbSet+"aiu:l")
	limits := tb.expectLast(t, "🚦 AI limits")
	for _, want := range []string{
		"• Home, today: 37 / no limit", "• Home, this month: 37 / no limit",
		"• One person a day: 30 / no limit", "• With web search, this month: 3 / no limit",
		"neither counted nor limited",
	} {
		if !strings.Contains(limits.text, want) {
			t.Errorf("limits lack %q:\n%s", want, limits.text)
		}
	}

	tb.press(t, limits.messageID, cbSet+"aiu:l:home_day")
	tb.expectLast(t, "🚦 Home, today: type the most requests to allow")
	tb.text(t, "a lot")
	tb.expectLast(t, "Type a whole number from 0 to 1000000")
	tb.text(t, "100")
	saved := tb.expectLast(t, "• Home, today: 37 / 100")
	if got := tb.buttonText(t, saved, cbSet+"aiu:l:home_day"); got != "Home, today: 100" {
		t.Errorf("limit button = %q", got)
	}
	tb.press(t, saved.messageID, cbSet+"aiu:l:searches_month")
	tb.text(t, "50")
	tb.press(t, tb.api.last().messageID, cbSet+"aiu:l:bogus")
	if tb.lastAnswer() == "" {
		t.Error("an unknown limit was accepted")
	}
	s, err := tb.deps.Home.Settings(context.Background(), home.ID)
	if err != nil || s.AILimits != (domain.AILimits{HomeDay: 100, SearchesMonth: 50}) {
		t.Fatalf("limits = %+v, %v", s.AILimits, err)
	}

	// The usage screen shows the limits that are set, next to the use.
	tb.press(t, tb.api.last().messageID, cbSet+"aiu")
	usage := tb.expectLast(t, "🚦 Limits (requests to paid models):\n• Home, today: 37 / 100\n• With web search, this month: 3 / 50")
	if strings.Contains(usage.text, "One person a day") {
		t.Errorf("a limit that is not set is shown:\n%s", usage.text)
	}

	// 0 takes a limit off.
	tb.press(t, usage.messageID, cbSet+"aiu:l")
	tb.press(t, tb.api.last().messageID, cbSet+"aiu:l:home_day")
	tb.text(t, "0")
	tb.expectLast(t, "• Home, today: 37 / no limit")
}

func TestParseLimit(t *testing.T) {
	for in, want := range map[string]int{"0": 0, " 100 ": 100, "2 000": 2000, "1000000": 1000000} {
		if got, ok := parseLimit(in); !ok || got != want {
			t.Errorf("%q = %d %v", in, got, ok)
		}
	}
	for _, bad := range []string{"", "-1", "1.5", "many", "1000001"} {
		if _, ok := parseLimit(bad); ok {
			t.Errorf("%q accepted", bad)
		}
	}
}

// TestAILimitStopsTheAssistant: a question over the limit is answered with
// the limit and when it starts anew, the owner is told once and the journal
// keeps it; the home's own server answers all the same, and the next day
// starts anew.
func TestAILimitStopsTheAssistant(t *testing.T) {
	tb := newTestBot(t)
	onboardWithoutInverter(t, tb)
	chats, _ := withAssistant(tb)
	j := &memJournal{}
	tb.deps.Repos.Journal = j
	home := tb.user(t)
	tb.setSettings(t, func(s *domain.HomeSettings) {
		s.Assistant = domain.AssistantSettings{Enabled: true, Provider: ocr.ReaderGemini}
		s.OCR.GeminiKey = "AIzaTestKey0123456789abcdefghijklmnop"
		s.AILimits.HomeDay = 2
	})

	// Under the limit: answered.
	tb.text(t, "how much power did we have yesterday?")
	tb.waitAnswer(t, tb.placeholder(t).messageID)
	if len(tb.limitNotices()) != 0 || len(journaledLimits(j)) != 0 {
		t.Fatalf("told before the limit: %v", tb.limitNotices())
	}
	// The two requests of a question (the tool call and the answer), dated
	// by the bot's clock (the assistant dates its own by the wall clock).
	tb.spend(t, home.ID, ocr.ReaderGemini, 2, 0)

	asked := len(chats.gemini.requests)
	for range 2 {
		tb.text(t, "and the day before?")
		tb.expectLast(t, "🚦 The home has reached its AI limit for today. It starts anew tomorrow.")
	}
	if len(chats.gemini.requests) != asked {
		t.Errorf("the model was asked over the limit: %d → %d", asked, len(chats.gemini.requests))
	}
	notices := tb.limitNotices()
	if len(notices) != 1 || !strings.HasPrefix(notices[0].text, "🚦 The home has reached its AI limit for today: 2 requests.") {
		t.Fatalf("notices = %+v", notices)
	}
	kept := journaledLimits(j)
	if len(kept) != 1 || kept[0]["limit"] != "home_day" || kept[0]["value"] != 2 || kept[0]["used"] != 2 || kept[0]["feature"] != "assistant" {
		t.Fatalf("journal = %+v", kept)
	}

	// The model of the home's server costs nothing: no limit stops it.
	tb.setSettings(t, func(s *domain.HomeSettings) { s.Assistant.Provider = ocr.ReaderOllama })
	tb.text(t, "and from the home server?")
	if answer := tb.waitAnswer(t, tb.placeholder(t).messageID); !strings.Contains(answer.text, "From the home server.") {
		t.Errorf("the home server: %q", answer.text)
	}

	// The limit of one person, with the month's still far.
	tb.setSettings(t, func(s *domain.HomeSettings) {
		s.Assistant.Provider = ocr.ReaderGemini
		s.AILimits = domain.AILimits{PersonDay: 2, HomeMonth: 1000}
	})
	tb.text(t, "and me?")
	tb.expectLast(t, "🚦 You have reached your AI limit for today. It starts anew tomorrow.")
	if notices = tb.limitNotices(); len(notices) != 2 || !strings.Contains(notices[1].text, "has reached the AI limit of one person for today: 2 requests.") {
		t.Fatalf("notices = %+v", notices)
	}
	// The month's limit.
	tb.setSettings(t, func(s *domain.HomeSettings) { s.AILimits = domain.AILimits{HomeMonth: 2} })
	tb.text(t, "and this month?")
	tb.expectLast(t, "🚦 The home has reached its AI limit for this month. It starts anew on the 1st.")

	// Tomorrow the day starts anew; the month's limit still holds.
	now := tb.now()
	tb.now = func() time.Time { return now.AddDate(0, 0, 1) }
	tb.text(t, "and today?")
	tb.expectLast(t, "its AI limit for this month")
	if got := len(tb.limitNotices()); got != 3 {
		t.Errorf("the month's limit is told once: %d notices", got)
	}
	tb.setSettings(t, func(s *domain.HomeSettings) { s.AILimits = domain.AILimits{HomeDay: 2} })
	tb.text(t, "and now?")
	tb.waitAnswer(t, tb.placeholder(t).messageID)
	if len(journaledLimits(j)) != 3 {
		t.Errorf("journal = %+v", journaledLimits(j))
	}
}

// TestAILimitLeavesTheDigestItsOwnParts: a home over its limit gets the
// lines of the day already written and no new ones; the events are not
// searched for once the searches of the month are used.
func TestAILimitLeavesTheDigestItsOwnParts(t *testing.T) {
	tb, chats, ask, other := adviseFixture(t)
	ctx := context.Background()
	tb.setSettings(t, func(s *domain.HomeSettings) { s.AILimits.HomeDay = 1 })
	ask.Parts = []domain.DigestPart{domain.DigestHolidays, domain.DigestFun}
	chats.gemini.answer = "HOLIDAYS: A day of tests\nFUN: Bees can recognise faces."
	if got := tb.Advise(ctx, ask); got[domain.DigestFun] == "" || len(chats.gemini.requests) != 1 {
		t.Fatalf("under the limit: %v, %d requests", got, len(chats.gemini.requests))
	}

	// The next person: the shared lines of the day stay, the tip is not asked.
	second := ask
	second.Person = other
	second.Parts = []domain.DigestPart{domain.DigestTip, domain.DigestHolidays, domain.DigestFun}
	chats.gemini.answer = "TIP: Take an umbrella."
	got := tb.Advise(ctx, second)
	if _, tip := got[domain.DigestTip]; tip || got[domain.DigestHolidays] != "A day of tests" || len(chats.gemini.requests) != 1 {
		t.Errorf("over the limit: %v, %d requests", got, len(chats.gemini.requests))
	}
	// Another day's lines are not written at all: the digest has its Go parts.
	next := second
	next.Day = ask.Day.AddDate(0, 0, 1)
	if got := tb.Advise(ctx, next); got != nil || len(chats.gemini.requests) != 1 {
		t.Errorf("another day over the limit: %v, %d requests", got, len(chats.gemini.requests))
	}
	if notices := tb.limitNotices(); len(notices) != 1 {
		t.Errorf("notices = %+v", notices)
	}

	// The searches of the month are used: the other parts are asked for
	// without the search, the events are left out.
	tb.setSettings(t, func(s *domain.HomeSettings) { s.AILimits = domain.AILimits{SearchesMonth: 3} })
	tb.spend(t, 0, ocr.ReaderGemini, 3, 3)
	events := ask
	events.Day = ask.Day.AddDate(0, 0, 2)
	events.Parts = []domain.DigestPart{domain.DigestHolidays, domain.DigestEvents}
	chats.gemini.answer = "HOLIDAYS: Another day of tests\nEVENTS: made up"
	got = tb.Advise(ctx, events)
	reqs := chats.gemini.requests
	if _, ok := got[domain.DigestEvents]; ok || got[domain.DigestHolidays] != "Another day of tests" || len(reqs) != 2 ||
		chats.gemini.opts.Search || strings.Contains(reqs[1], "EVENTS") {
		t.Errorf("searches used: %v, search %v, %d requests", got, chats.gemini.opts.Search, len(reqs))
	}
	if notices := tb.limitNotices(); len(notices) != 2 || !strings.Contains(notices[1].text, "requests with web search for this month: 3.") {
		t.Errorf("notices = %+v", notices)
	}
}

// TestAILimitSendsPhotosToTheHomeServer: over the limit Google's reader is
// not asked; the reader of the home's server reads, and a photo nobody read
// says why to whoever sent it.
func TestAILimitSendsPhotosToTheHomeServer(t *testing.T) {
	tb := newTestBot(t)
	onboardWithoutInverter(t, tb)
	home := tb.user(t)
	readers := setupReaders(t, tb, nil, errors.New("the server is down"), true)
	readers.gemini.set(meterExt(12345.6, domain.MeterElectricity), nil)
	tb.setSettings(t, func(s *domain.HomeSettings) { s.AILimits.HomeMonth = 5 })
	tb.spend(t, home.ID, ocr.ReaderGemini, 5, 0)

	card := tb.photoAndRead(t, "file-1", "")
	if readers.gemini.callCount() != 0 || readers.ollama.callCount() != 1 {
		t.Fatalf("asked: Google %d, the home server %d", readers.gemini.callCount(), readers.ollama.callCount())
	}
	if !strings.Contains(card.text, "🚦 The home has reached its AI limit for this month.") || strings.Contains(card.text, "Google") {
		t.Errorf("card =\n%s", card.text)
	}
	if p := tb.lastPhoto(t); len(p.Failures) != 2 || p.Failures[1] != "gemini:limit_home_month" {
		t.Errorf("failures = %v", p.Failures)
	}
	if len(tb.limitNotices()) != 1 {
		t.Errorf("notices = %+v", tb.limitNotices())
	}

	// The home's server reads: the limit is not in the way.
	readers.ollama.set(meterExt(12350, domain.MeterElectricity), nil)
	card = tb.photoAndRead(t, "file-2", "")
	if strings.Contains(card.text, "🚦") || readers.gemini.callCount() != 0 || tb.lastPhoto(t).ReadBy != ocr.ReaderOllama {
		t.Errorf("read by %s, card =\n%s", tb.lastPhoto(t).ReadBy, card.text)
	}
}

// TestAILimitLeavesAFileToBeTyped: a layout nobody knows is not described
// by a paid model over the limit; the card says so and how to record the
// bill by hand.
func TestAILimitLeavesAFileToBeTyped(t *testing.T) {
	d := newDocBot(t)
	chat := &docChat{layout: otherLayout("110")}
	d.withModel(t, chat)
	d.setSettings(t, func(s *domain.HomeSettings) { s.AILimits.HomeDay = 4 })
	d.spend(t, d.user(t).ID, ocr.ReaderGemini, 4, 0)

	card := d.pdfAndRead(t, "doc-1", pdftest.Build(pdftest.OtherPage(bankPay("ГАЗ", "110,00", "100,00", "10,00"))))
	want := "📄 Could not read a bill from this file.\nI do not know receipts of this kind yet.\n" +
		"🚦 The home has reached its AI limit for today. It starts anew tomorrow.\nRecord the bill with /pay."
	if card.text != want || chat.calls() != 0 {
		t.Errorf("card = %q, the model was asked %d times", card.text, chat.calls())
	}
	if kept := d.journaled(domain.EntryAILimitReached); len(kept) != 1 || kept[0]["feature"] != "learning" {
		t.Errorf("journal = %+v", kept)
	}
}

// TestAILimitStopsTheVoice: Google does not hear a voice message over the
// limit, as the first provider or after a server of the home that failed.
func TestAILimitStopsTheVoice(t *testing.T) {
	tb, j := voiceBot(t)
	chats, _ := withListener(t, tb, "How much power did we have yesterday?")
	tb.deps.Repos.Journal = j
	home := tb.user(t)
	tb.setSettings(t, func(s *domain.HomeSettings) {
		s.Voice.Provider = domain.VoiceGemini
		s.OCR.GeminiKey = "AIzaTestKey0123456789abcdefghijklmnop"
		s.AILimits.PersonDay = 3
	})
	tb.spend(t, home.ID, ocr.ReaderGemini, 3, 0)

	tb.voice(t, 5)
	tb.expectLast(t, "🚦 You have reached your AI limit for today. It starts anew tomorrow.")
	if chats.gemini.got != nil || len(journaledVoice(j, domain.EntryVoiceFailed)) != 0 || len(journaledLimits(j)) != 1 {
		t.Errorf("heard %q, failures %v, limits %v", chats.gemini.got, journaledVoice(j, domain.EntryVoiceFailed), journaledLimits(j))
	}

	// A server of the home that fails, with Google allowed to take over:
	// the limit keeps Google out, and nothing says it took over.
	speech := newSpeechHome(t, "")
	speech.answer(500, `{"error":"failed to load the model"}`)
	tb.setSettings(t, func(s *domain.HomeSettings) {
		s.Voice = domain.VoiceSettings{Provider: domain.VoiceLocal, LocalURL: speech.URL, Fallback: true}
	})
	tb.voice(t, 5)
	last := tb.expectLast(t, "I could not make out the voice message")
	if !strings.Contains(last.text, "🚦 You have reached your AI limit for today.") || chats.gemini.got != nil ||
		len(journaledVoice(j, domain.EntryVoiceFallback)) != 0 || len(tb.limitNotices()) != 1 {
		t.Errorf("fallback over the limit: %q, heard %q, notices %d", last.text, chats.gemini.got, len(tb.limitNotices()))
	}
}

func TestAILimitsReached(t *testing.T) {
	l := domain.AILimits{HomeDay: 10, HomeMonth: 100, PersonDay: 5, SearchesMonth: 3}
	for _, c := range []struct {
		used   domain.AIUsed
		person bool
		want   domain.AILimitKind
	}{
		{domain.AIUsed{HomeDay: 9, HomeMonth: 99, PersonDay: 4}, true, ""},
		{domain.AIUsed{HomeDay: 10, HomeMonth: 100, PersonDay: 5}, true, domain.AILimitHomeMonth},
		{domain.AIUsed{HomeDay: 10, HomeMonth: 50, PersonDay: 5}, true, domain.AILimitHomeDay},
		{domain.AIUsed{HomeDay: 6, HomeMonth: 50, PersonDay: 5}, true, domain.AILimitPersonDay},
		{domain.AIUsed{HomeDay: 6, HomeMonth: 50, PersonDay: 5}, false, ""}, // the home itself
		{domain.AIUsed{SearchesMonth: 3}, true, ""},                         // searches stop the search only
	} {
		if got := l.Reached(c.used, c.person); got != c.want {
			t.Errorf("%+v person %v = %q, want %q", c.used, c.person, got, c.want)
		}
	}
	if !l.SearchReached(domain.AIUsed{SearchesMonth: 3}) || l.SearchReached(domain.AIUsed{SearchesMonth: 2}) ||
		(domain.AILimits{}).SearchReached(domain.AIUsed{SearchesMonth: 99}) || (domain.AILimits{}).Reached(domain.AIUsed{HomeDay: 1 << 20}, true) != "" {
		t.Error("searches or no limits")
	}
	if (domain.AILimits{}).Any() || !l.Any() || !l.Valid() || (domain.AILimits{HomeDay: -1}).Valid() || (domain.AILimits{PersonDay: domain.MaxAILimit + 1}).Valid() {
		t.Error("Any / Valid")
	}
}
