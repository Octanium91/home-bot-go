package telegram

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-telegram/bot/models"

	"github.com/Octanium91/home-bot-go/internal/domain"
	"github.com/Octanium91/home-bot-go/internal/llm"
	"github.com/Octanium91/home-bot-go/internal/ocr"
)

// listeningChat is a fake Gemini that also hears voice messages.
type listeningChat struct {
	*fakeChat
	heard     string
	got       []byte
	languages string
}

func (l *listeningChat) Transcribe(_ context.Context, audio []byte, mime, languages string) (string, llm.Usage, error) {
	l.got, l.languages = audio, languages
	if mime != "audio/ogg" {
		return "", llm.Usage{}, nil
	}
	return l.heard, llm.Usage{PromptTokens: 90, OutputTokens: 9}, nil
}

// listeningChats hands out the listening Gemini.
type listeningChats struct {
	*fakeChats
	gemini *listeningChat
}

func (f *listeningChats) GeminiChat(key, model string) llm.Chatter {
	f.asked = append(f.asked, "gemini "+key+" "+model)
	return f.gemini
}

// voice delivers a voice message from the test user.
func (tb *testBot) voice(t *testing.T, seconds int) sentMessage {
	t.Helper()
	tb.nextMsg++
	tb.handleUpdate(context.Background(), &models.Update{Message: &models.Message{
		ID: tb.nextMsg, From: &models.User{ID: tgUser, LanguageCode: "en"}, Chat: models.Chat{ID: tgChat},
		Voice: &models.Voice{FileID: "voice-1", Duration: seconds, MimeType: "audio/ogg"},
	}})
	return tb.api.last()
}

// withListener gives the test bot an assistant whose Gemini hears heard;
// the files served are "OggS" bytes.
func withListener(t *testing.T, tb *testBot, heard string) (*listeningChats, *memAssistantLog) {
	t.Helper()
	chats, log := withAssistant(tb)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("OggS")) }))
	t.Cleanup(srv.Close)
	tb.Bot.api = &fileAPI{fakeAPI: tb.api, link: srv.URL + "/voice.ogg"}
	l := &listeningChats{fakeChats: chats, gemini: &listeningChat{fakeChat: chats.gemini, heard: heard}}
	tb.deps.Chats = l
	return l, log
}

func TestVoiceBecomesAQuestion(t *testing.T) {
	tb := newTestBot(t)
	onboardWithoutInverter(t, tb)
	chats, log := withListener(t, tb, "How much power did we have yesterday?")

	// Nobody listens until the owner picks who: the owner is told where.
	tb.setSettings(t, func(s *domain.HomeSettings) {
		s.Assistant = domain.AssistantSettings{Enabled: true, Provider: ocr.ReaderGemini}
		s.OCR.GeminiKey = "AIzaTestKey0123456789abcdefghijklmnop"
	})
	tb.voice(t, 5)
	tb.expectLast(t, "Voice messages need speech recognition: ⚙️ Settings → 🧰 More → 🎙 Speech recognition")

	tb.setSettings(t, func(s *domain.HomeSettings) { s.Voice.Provider = domain.VoiceGemini })
	tb.voice(t, 5)
	var quoted, placeholder sentMessage
	for _, m := range tb.api.msgs {
		switch {
		case strings.HasPrefix(m.text, "🎤 «How much power"):
			quoted = m
		case strings.HasPrefix(m.text, "⏳ Thinking"):
			placeholder = m
		}
	}
	if quoted.replyTo != tb.nextMsg || placeholder.messageID == 0 {
		t.Fatalf("quote %+v, placeholder %+v", quoted, placeholder)
	}
	answer := tb.waitAnswer(t, placeholder.messageID)
	if !strings.Contains(answer.text, "outages yesterday") || string(chats.gemini.got) != "OggS" ||
		chats.gemini.languages != "English, Ukrainian or Russian" {
		t.Errorf("answer %q, audio %q", answer.text, chats.gemini.got)
	}
	if len(chats.gemini.questions) != 1 || chats.gemini.questions[0] != "How much power did we have yesterday?" {
		t.Errorf("questions = %v", chats.gemini.questions)
	}
	// The transcription and the question are both in the log.
	if len(log.reqs) != 2 || log.reqs[0].Question != "[voice] 5 s" || log.reqs[0].Answer != "How much power did we have yesterday?" ||
		log.reqs[0].PromptTokens != 90 {
		t.Errorf("log = %+v", log.reqs)
	}

	// And in the usage ledger: the voice and the question.
	features := map[domain.AIFeature]domain.AIUsage{}
	for _, u := range tb.aiRows() {
		features[u.Feature] = u
	}
	if v := features[domain.AIVoice]; v.PromptTokens != 90 || v.Provider != ocr.ReaderGemini || v.Model == "" || len(features) != 2 || features[domain.AIAssistant].Requests < 1 {
		t.Errorf("ledger = %+v", tb.aiRows())
	}

	tb.voice(t, 300)
	tb.expectLast(t, "I listen to voice messages up to 90 s")
}

func TestVoiceAnswersADialogue(t *testing.T) {
	tb := newTestBot(t)
	onboardWithoutInverter(t, tb)
	withListener(t, tb, "qwen3.8:27b")
	tb.setSettings(t, func(s *domain.HomeSettings) {
		s.Assistant = domain.AssistantSettings{Enabled: true, Provider: ocr.ReaderGemini}
		s.OCR.GeminiKey = "AIzaTestKey0123456789abcdefghijklmnop"
		s.Voice.Provider = domain.VoiceGemini
	})
	// A dialogue that waits for text takes the words of a voice message.
	tb.text(t, "/settings")
	tb.press(t, tb.api.last().messageID, cbSet+"more")
	tb.press(t, tb.api.last().messageID, cbSet+"ast")
	tb.press(t, tb.api.last().messageID, cbSet+"ast:model")
	tb.voice(t, 3)
	tb.expectLast(t, "Model: ☁️ Google · qwen3.8:27b")
}
