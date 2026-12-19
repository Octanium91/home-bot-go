package telegram

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-telegram/bot/models"

	"github.com/Octanium91/home-bot-go/internal/assistant"
	"github.com/Octanium91/home-bot-go/internal/domain"
	"github.com/Octanium91/home-bot-go/internal/llm"
	"github.com/Octanium91/home-bot-go/internal/ocr"
)

// fakeChat is a model that answers every question with one tool call and
// then a text, and records the questions.
type fakeChat struct {
	mu        sync.Mutex
	name      string
	answer    string
	err       error
	questions []string
	// calls, when set, are the tool calls of the first answer (home_now
	// otherwise).
	calls []llm.ToolCall
	// opts are the options of the last request.
	opts llm.Options
	// requests are the messages of every request, joined; gate, when set,
	// holds every request until it is closed.
	requests []string
	gate     chan struct{}
}

func (f *fakeChat) Name() string  { return f.name }
func (f *fakeChat) Model() string { return "fake-" + f.name }
func (f *fakeChat) Chat(_ context.Context, msgs []llm.Message, tools []llm.Tool, opts llm.Options) (*llm.Reply, error) {
	if f.gate != nil {
		<-f.gate
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.opts = opts
	var all []string
	for _, m := range msgs {
		all = append(all, m.Content)
	}
	f.requests = append(f.requests, strings.Join(all, "\n---\n"))
	if f.err != nil {
		return nil, f.err
	}
	last := msgs[len(msgs)-1]
	if last.Role == llm.RoleUser && len(tools) > 0 {
		f.questions = append(f.questions, last.Content)
		calls := f.calls
		if len(calls) == 0 {
			calls = []llm.ToolCall{{Name: "home_now"}}
		}
		return &llm.Reply{Message: llm.Message{Role: llm.RoleAssistant, ToolCalls: calls}}, nil
	}
	return &llm.Reply{Message: llm.Message{Role: llm.RoleAssistant, Content: f.answer}}, nil
}

// fakeChats hands out the fake models and remembers the key and model asked.
type fakeChats struct {
	gemini, ollama *fakeChat
	mu             sync.Mutex // digests at the same minute ask at once
	asked          []string
}

func (f *fakeChats) OllamaChat(url, model string) llm.Chatter {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.asked = append(f.asked, "ollama "+url+" "+model)
	return f.ollama
}

func (f *fakeChats) GeminiChat(key, model string) llm.Chatter {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.asked = append(f.asked, "gemini "+key+" "+model)
	return f.gemini
}

// memAssistantLog is the log of the assistant in memory.
type memAssistantLog struct {
	mu       sync.Mutex
	reqs     []*domain.AssistantRequest
	feedback map[int64]int
}

func (m *memAssistantLog) Add(_ context.Context, r *domain.AssistantRequest) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	r.ID = int64(len(m.reqs) + 1)
	m.reqs = append(m.reqs, r)
	return nil
}

func (m *memAssistantLog) SetFeedback(_ context.Context, homeID, id int64, fb int, _ time.Time) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, r := range m.reqs {
		if r.ID == id && r.UserID == homeID {
			if m.feedback == nil {
				m.feedback = map[int64]int{}
			}
			m.feedback[id] = fb
			return nil
		}
	}
	return domain.ErrNotFound
}

func (m *memAssistantLog) Stats(_ context.Context, homeID int64, _ time.Time) (*domain.AssistantStats, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	st := &domain.AssistantStats{ByStatus: map[string]int{}}
	for _, r := range m.reqs {
		if r.UserID == homeID {
			st.Questions++
			st.ByStatus[r.Status]++
		}
	}
	return st, nil
}

func (m *memAssistantLog) List(context.Context, int64, time.Time, time.Time) ([]*domain.AssistantRequest, error) {
	return nil, nil
}

func (m *memAssistantLog) Recent(_ context.Context, homeID, actorID int64, since time.Time, limit int) ([]*domain.AssistantRequest, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []*domain.AssistantRequest
	for _, r := range m.reqs {
		if r.UserID == homeID && r.ActorID == actorID && !r.AskedAt.Before(since) && r.Answer != "" && r.PromptVersion > 0 &&
			(r.Status == "ok" || r.Status == "no_data") {
			out = append(out, r)
		}
	}
	if len(out) > limit {
		out = out[len(out)-limit:]
	}
	return out, nil
}

// withAssistant gives the test bot an assistant with fake models and a log.
func withAssistant(tb *testBot) (*fakeChats, *memAssistantLog) {
	log := &memAssistantLog{}
	tb.deps.Repos.AssistantLog = log
	chats := &fakeChats{
		gemini: &fakeChat{name: ocr.ReaderGemini, answer: "**4** outages yesterday:\n\n| day | outages |\n|---|---|\n| 2026-03-09 | 4 |"},
		ollama: &fakeChat{name: ocr.ReaderOllama, answer: "From the home server."},
	}
	tb.deps.Assistant = assistant.New(tb.deps.Repos, tb.mon, nil)
	tb.deps.Chats = chats
	return chats, log
}

// placeholder returns the newest "thinking" message sent: the answer runs
// in the background and may have replaced it already, so it is not
// necessarily the last message.
func (tb *testBot) placeholder(t *testing.T) sentMessage {
	t.Helper()
	tb.api.mu.Lock()
	defer tb.api.mu.Unlock()
	for i := len(tb.api.msgs) - 1; i >= 0; i-- {
		if m := tb.api.msgs[i]; !m.edit && strings.Contains(m.text, "⏳ Thinking") {
			return m
		}
	}
	t.Fatal("no thinking message was sent")
	return sentMessage{}
}

// waitAnswer waits for the placeholder to be replaced and returns that edit.
func (tb *testBot) waitAnswer(t *testing.T, placeholder int) sentMessage {
	t.Helper()
	var got sentMessage
	waitFor(t, "the answer", func() bool {
		tb.api.mu.Lock()
		defer tb.api.mu.Unlock()
		for _, m := range tb.api.msgs {
			if m.edit && m.messageID == placeholder && !strings.Contains(m.text, "⏳") {
				got = m
				return true
			}
		}
		return false
	})
	tb.asking.Wait()
	return got
}

func TestAssistantAnswersFreeText(t *testing.T) {
	tb := newTestBot(t)
	onboardWithoutInverter(t, tb)
	chats, log := withAssistant(tb)

	// Off: the usual fallback.
	tb.text(t, "how much power did we have yesterday?")
	tb.expectLast(t, "I did not get that")

	tb.setSettings(t, func(s *domain.HomeSettings) {
		s.Assistant = domain.AssistantSettings{Enabled: true, Provider: ocr.ReaderGemini}
		s.OCR.GeminiKey = "AIzaTestKey0123456789abcdefghijklmnop"
	})
	tb.text(t, "how much power did we have yesterday?")
	placeholder := tb.placeholder(t)
	answer := tb.waitAnswer(t, placeholder.messageID)
	if answer.parseMode != models.ParseModeHTML || !strings.Contains(answer.text, "<b>4</b> outages yesterday:") ||
		!strings.Contains(answer.text, "<pre>day         outages\n2026-03-09  4</pre>") {
		t.Errorf("answer = %q (%s)", answer.text, answer.parseMode)
	}
	if !answer.hasButton(cbAsk+"fb:1:1") || !answer.hasButton(cbAsk+"fb:1:-1") {
		t.Errorf("buttons = %v", answer.inlineData())
	}
	if len(chats.gemini.questions) != 1 || chats.asked[0] != "gemini AIzaTestKey0123456789abcdefghijklmnop gemini-3.5-flash" {
		t.Errorf("asked %v, questions %v", chats.asked, chats.gemini.questions)
	}
	if len(log.reqs) != 1 || log.reqs[0].Status != "ok" || log.reqs[0].UserID != tb.user(t).ID {
		t.Fatalf("log = %+v", log.reqs)
	}

	tb.press(t, answer.messageID, cbAsk+"fb:1:-1")
	if log.feedback[1] != -1 || tb.lastAnswer() != "Thanks, noted: it will help to make the answers better." {
		t.Errorf("feedback %v, toast %q", log.feedback, tb.lastAnswer())
	}

	// A number is still a meter reading, not a question.
	tb.text(t, "12345")
	tb.expectLast(t, "Looks like a meter reading")
	if len(log.reqs) != 1 {
		t.Errorf("a number was asked: %d", len(log.reqs))
	}
}

func TestAssistantFailuresAndLimit(t *testing.T) {
	tb := newTestBot(t)
	onboardWithoutInverter(t, tb)
	chats, _ := withAssistant(tb)
	tb.setSettings(t, func(s *domain.HomeSettings) {
		s.Assistant = domain.AssistantSettings{Enabled: true, Provider: ocr.ReaderOllama, Model: "gemma4:12b"}
	})
	chats.ollama.err = fmt.Errorf("busy: %w", ocr.ErrModelNotFound)
	tb.text(t, "is the power on?")
	answer := tb.waitAnswer(t, tb.placeholder(t).messageID)
	if !strings.Contains(answer.text, "cannot be reached right now") || answer.parseMode != "" || len(answer.inlineData()) != 0 {
		t.Errorf("failure = %+v", answer)
	}
	if !strings.HasSuffix(chats.asked[0], " gemma4:12b") {
		t.Errorf("model asked = %v", chats.asked)
	}

	tb.askRate = newRateLimit(1, time.Hour)
	chats.ollama.err = nil
	tb.text(t, "and now?")
	tb.waitAnswer(t, tb.placeholder(t).messageID)
	tb.text(t, "and now again?")
	tb.expectLast(t, "a lot of questions for one hour")
}

func TestAssistantSettingsScreen(t *testing.T) {
	tb := newTestBot(t)
	onboardWithoutInverter(t, tb)
	withAssistant(tb)

	tb.text(t, "/settings")
	tb.press(t, tb.api.last().messageID, cbSet+"more")
	more := tb.api.last()
	if got := tb.buttonText(t, more, cbSet+"ast"); got != "🤖 Assistant: off" {
		t.Fatalf("more button = %q", got)
	}
	tb.press(t, more.messageID, cbSet+"ast")
	menu := tb.expectLast(t, "🤖 Assistant\n")
	if !strings.Contains(menu.text, "Google needs a key") {
		t.Errorf("menu without a key = %q", menu.text)
	}
	tb.press(t, menu.messageID, cbSet+"ast:toggle")
	tb.press(t, menu.messageID, cbSet+"ast:ollama")
	menu = tb.expectLast(t, "State: ✅ on")
	if !strings.Contains(menu.text, "🏠 Home server") || strings.Contains(menu.text, "Google needs a key") {
		t.Errorf("menu = %q", menu.text)
	}
	s, _ := tb.deps.Home.Settings(context.Background(), tb.user(t).ID)
	if !s.Assistant.Enabled || s.Assistant.Provider != ocr.ReaderOllama {
		t.Errorf("settings = %+v", s.Assistant)
	}

	tb.press(t, menu.messageID, cbSet+"ast:model")
	if tb.state(t) != string(stSettingsAssistantModel) {
		t.Fatalf("state = %q", tb.state(t))
	}
	tb.text(t, "qwen3.8:27b")
	tb.expectLast(t, "Model: 🏠 Home server · qwen3.8:27b")

	tb.press(t, tb.api.last().messageID, cbSet+"ast:check")
	tb.expectLast(t, "✅ The model answers: fake-ollama.")

	tb.text(t, "/help")
	tb.expectLast(t, "You can also just ask in your own words")
}

func TestAssistantHTML(t *testing.T) {
	for in, want := range map[string]string{
		"**Yes**, 5 < 6 & `x`":               "<b>Yes</b>, 5 &lt; 6 &amp; <code>x</code>",
		"## Week\n* one\n- two":              "<b>Week</b>\n• one\n• two",
		"| a | bb |\n|:--|--:|\n| ccc | d |": "<pre>a    bb\nccc  d</pre>",
		"| <x> |\n|---|":                     "<pre>&lt;x&gt;</pre>",
	} {
		if got := assistantHTML(in); got != want {
			t.Errorf("assistantHTML(%q) =\n%q\nwant\n%q", in, got, want)
		}
	}
	if got := stripHTML("<b>a</b> &lt; <pre>b</pre>"); got != "a < b" {
		t.Errorf("stripHTML = %q", got)
	}
	long := strings.Repeat("word ", 1200)
	if got := []rune(assistantHTML(long)); len(got) > maxMessageLen {
		t.Errorf("long answer = %d runes", len(got))
	}
}

func TestRateLimit(t *testing.T) {
	r := newRateLimit(2, time.Hour)
	at := time.Date(2026, 3, 10, 12, 0, 0, 0, time.UTC)
	if !r.allow(1, at) || !r.allow(1, at.Add(time.Minute)) || r.allow(1, at.Add(2*time.Minute)) || !r.allow(2, at) {
		t.Error("two an hour")
	}
	if !r.allow(1, at.Add(61*time.Minute)) {
		t.Error("the first one left the hour")
	}
}
