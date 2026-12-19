package telegram

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/Octanium91/home-bot-go/internal/aiusage"
	"github.com/Octanium91/home-bot-go/internal/domain"
	"github.com/Octanium91/home-bot-go/internal/ocr"
	"github.com/Octanium91/home-bot-go/internal/stt"
)

// speechHome is a fake server of the home: an OpenAI-style transcription
// path (whisper.cpp, Ollama) and Ollama's /api/show. It keeps the requests
// and answers with status and body.
type speechHome struct {
	*httptest.Server
	mu     sync.Mutex
	status int
	body   string
	fields []map[string]string
	files  [][]byte
	names  []string
	// caps answers /api/show ("" for a model that is not pulled).
	caps string
}

func newSpeechHome(t *testing.T, body string) *speechHome {
	t.Helper()
	h := &speechHome{status: http.StatusOK, body: body, caps: `["completion","audio"]`}
	h.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h.mu.Lock()
		defer h.mu.Unlock()
		if r.URL.Path == "/api/show" {
			if h.caps == "" {
				w.WriteHeader(http.StatusNotFound)
				_, _ = w.Write([]byte(`{"error":"model not found"}`))
				return
			}
			_, _ = w.Write([]byte(`{"capabilities":` + h.caps + `}`))
			return
		}
		if r.URL.Path != stt.TranscriptionsPath {
			http.NotFound(w, r)
			return
		}
		if err := r.ParseMultipartForm(8 << 20); err != nil {
			t.Errorf("not a multipart request: %v", err)
			return
		}
		fields := map[string]string{}
		for k, v := range r.MultipartForm.Value {
			fields[k] = v[0]
		}
		f := r.MultipartForm.File["file"][0]
		fh, _ := f.Open()
		data, _ := io.ReadAll(fh)
		fh.Close()
		h.fields, h.files, h.names = append(h.fields, fields), append(h.files, data), append(h.names, f.Filename)
		w.WriteHeader(h.status)
		_, _ = w.Write([]byte(h.body))
	}))
	t.Cleanup(h.Close)
	return h
}

// answer sets what the server answers from now on.
func (h *speechHome) answer(status int, body string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.status, h.body = status, body
}

func (h *speechHome) requests() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.fields)
}

// wavDecoder "decodes" anything into the clip of the check.
type wavDecoder struct{ err error }

func (d wavDecoder) WAV(context.Context, []byte) ([]byte, error) { return stt.TestClip(), d.err }

// voiceBot is a test bot that serves "OggS" for every file, with a journal.
func voiceBot(t *testing.T) (*testBot, *memJournal) {
	t.Helper()
	tb := newTestBot(t)
	onboardWithoutInverter(t, tb)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("OggS")) }))
	t.Cleanup(srv.Close)
	tb.Bot.api = &fileAPI{fakeAPI: tb.api, link: srv.URL + "/voice.ogg"}
	j := &memJournal{}
	tb.deps.Repos.Journal = j
	tb.voiceDecoder = wavDecoder{}
	return tb, j
}

// journaledVoice returns the details of the journal entries of a kind.
func journaledVoice(j *memJournal, kind string) []map[string]any {
	j.mu.Lock()
	defer j.mu.Unlock()
	var out []map[string]any
	for _, e := range j.entries {
		if e.Type == kind && e.Category == domain.JournalBot {
			out = append(out, e.Details)
		}
	}
	return out
}

// voiceRows are the rows of the usage ledger for voice messages.
func (tb *testBot) voiceRows() []domain.AIUsage {
	var out []domain.AIUsage
	for _, u := range tb.aiRows() {
		if u.Feature == domain.AIVoice {
			out = append(out, u)
		}
	}
	return out
}

// TestVoiceLocalServer: the speech server of the home hears voice messages
// with the assistant off: the voice as it is, the person's language, the
// words of the home as a hint; nothing is billed.
func TestVoiceLocalServer(t *testing.T) {
	tb, j := voiceBot(t)
	withLists(tb)
	home := newSpeechHome(t, `{"text":" /lists "}`)
	log := &memAssistantLog{}
	tb.deps.Repos.AssistantLog = log
	tb.setSettings(t, func(s *domain.HomeSettings) {
		s.Voice = domain.VoiceSettings{Provider: domain.VoiceLocal, LocalURL: home.URL}
		s.Meters = []domain.MeterType{domain.MeterGas}
	})
	u := tb.user(t)
	if _, err := tb.deps.Items.Shop(context.Background(), u, u, "rye bread", false); err != nil || tb.deps.Assistant != nil {
		t.Fatalf("precondition: an entry and no assistant: %v", err)
	}

	// A command said aloud is a command, with no assistant at all.
	tb.voice(t, 4)
	var quoted bool
	for _, m := range tb.api.all() {
		quoted = quoted || (m.text == "🎤 «/lists»" && m.replyTo == tb.nextMsg)
	}
	if last := tb.api.last(); !quoted || !strings.Contains(last.text, "Lists of the home") {
		t.Fatalf("quoted %v, last %q", quoted, last.text)
	}
	f := home.fields[0]
	if string(home.files[0]) != "OggS" || home.names[0] != "voice.ogg" || f["language"] != "en" || f["response_format"] != "json" || f["temperature"] != "0" ||
		f["prompt"] != "Shopping list, Plans and notes, Gas, rye bread." {
		t.Errorf("request = %v, file %q %q", f, home.names[0], home.files[0])
	}
	if _, has := f["model"]; has {
		t.Errorf("a model nobody named is sent: %v", f)
	}
	rows := tb.voiceRows()
	if len(rows) != 1 || rows[0].Provider != "local" || rows[0].Model != "whisper" || rows[0].Tokens() != 0 || rows[0].Failed != 0 ||
		aiusage.Billed(rows[0].Provider) || rows[0].ActorID != tb.user(t).ID {
		t.Errorf("ledger = %+v", rows)
	}
	if len(log.reqs) != 1 || log.reqs[0].Provider != "local" || log.reqs[0].Model != "whisper" || log.reqs[0].Question != "[voice] 4 s" || log.reqs[0].Answer != "/lists" {
		t.Errorf("log = %+v", log.reqs)
	}

	// The language of the settings wins over the person's; "auto" sends none.
	tb.setSettings(t, func(s *domain.HomeSettings) {
		s.Voice.Language, s.Voice.LocalModel = "uk", "Systran/faster-whisper-small"
	})
	tb.voice(t, 4)
	tb.setSettings(t, func(s *domain.HomeSettings) { s.Voice.Language = domain.VoiceLangAuto })
	tb.voice(t, 4)
	if home.fields[1]["language"] != "uk" || home.fields[1]["model"] != "Systran/faster-whisper-small" {
		t.Errorf("uk: %v", home.fields[1])
	}
	if _, has := home.fields[2]["language"]; has {
		t.Errorf("auto: %v", home.fields[2])
	}

	// What such models make up on silence is not what was said.
	for _, made := range []string{"Thanks for watching!", "Дякую за перегляд!", "Субтитры сделал Nickname", "[BLANK_AUDIO]", ""} {
		body, _ := json.Marshal(map[string]string{"text": made})
		home.answer(http.StatusOK, string(body))
		tb.voice(t, 2)
		tb.expectLast(t, "I heard no words")
	}
	if len(journaledVoice(j, domain.EntryVoiceFailed)) != 0 || len(tb.voiceRows()) != 8 {
		t.Errorf("failures %v, ledger rows %d", journaledVoice(j, domain.EntryVoiceFailed), len(tb.voiceRows()))
	}
}

// TestVoiceFallsBackOnlyWhenAllowed: a server of the home that fails is the
// end of it, journaled and explained to the owner, unless the owner let
// Google take over; then both requests are in the ledger and the journal
// says who took over.
func TestVoiceFallsBackOnlyWhenAllowed(t *testing.T) {
	tb, j := voiceBot(t)
	chats, log := withListener(t, tb, "How much power did we have yesterday?")
	tb.deps.Repos.Journal = j
	home := newSpeechHome(t, "")
	home.answer(http.StatusInternalServerError, `{"error":"failed to load the model"}`)
	tb.setSettings(t, func(s *domain.HomeSettings) {
		s.Voice = domain.VoiceSettings{Provider: domain.VoiceLocal, LocalURL: home.URL}
		s.OCR.GeminiKey = "AIzaTestKey0123456789abcdefghijklmnop"
	})

	tb.voice(t, 7)
	last := tb.expectLast(t, "I could not make out the voice message")
	if !strings.Contains(last.text, "Why: 🖥 Speech server: does not answer.") || chats.gemini.got != nil {
		t.Fatalf("failure = %q, Google heard %q", last.text, chats.gemini.got)
	}
	failed := journaledVoice(j, domain.EntryVoiceFailed)
	if len(failed) != 1 || failed[0]["provider"] != "local" || failed[0]["reason"] != "unavailable" || failed[0]["seconds"] != 7 || failed[0]["model"] != "whisper" {
		t.Errorf("voice_failed = %+v", failed)
	}
	if rows := tb.voiceRows(); len(rows) != 1 || rows[0].Provider != "local" || rows[0].Failed != 1 {
		t.Errorf("ledger = %+v", rows)
	}
	if len(journaledVoice(j, domain.EntryVoiceFallback)) != 0 || len(log.reqs) != 1 || log.reqs[0].Status != "error" || log.reqs[0].Provider != "local" {
		t.Errorf("fallback %v, log %+v", journaledVoice(j, domain.EntryVoiceFallback), log.reqs)
	}

	// Allowed: Google hears it (with the languages named, not a code).
	tb.setSettings(t, func(s *domain.HomeSettings) { s.Voice.Fallback = true })
	tb.voice(t, 7)
	var quoted bool
	for _, m := range tb.api.all() {
		quoted = quoted || strings.HasPrefix(m.text, "🎤 «How much power")
	}
	fell := journaledVoice(j, domain.EntryVoiceFallback)
	if !quoted || string(chats.gemini.got) != "OggS" || chats.gemini.languages != "English, Ukrainian or Russian" ||
		len(fell) != 1 || fell[0]["from"] != "local" || fell[0]["to"] != "gemini" || fell[0]["reason"] != "unavailable" {
		t.Fatalf("quoted %v, Google heard %q (%q), voice_fallback = %+v", quoted, chats.gemini.got, chats.gemini.languages, fell)
	}
	rows := tb.voiceRows()
	if len(rows) != 3 || rows[1].Provider != "local" || rows[1].Failed != 1 || rows[2].Provider != ocr.ReaderGemini || rows[2].PromptTokens != 90 || rows[2].Failed != 0 ||
		!aiusage.Billed(rows[2].Provider) {
		t.Errorf("ledger = %+v", rows)
	}
	if len(journaledVoice(j, domain.EntryVoiceFailed)) != 1 {
		t.Errorf("a voice Google heard is not a failure: %+v", journaledVoice(j, domain.EntryVoiceFailed))
	}

	// A home whose assistant is off still gets its voice heard: the words
	// are no question then, the bot answers as to any text it does not know.
	tb.setSettings(t, func(s *domain.HomeSettings) { s.Assistant.Enabled = false })
	asked := len(chats.gemini.questions)
	home.answer(http.StatusOK, `{"text":"How much power did we have yesterday?"}`)
	tb.voice(t, 7)
	if len(chats.gemini.questions) != asked || home.requests() != 3 {
		t.Errorf("questions %d → %d, requests %d", asked, len(chats.gemini.questions), home.requests())
	}
}

// TestVoiceOllama: an audio model of the home's Ollama gets the voice as
// WAV with its model; what it cannot do is said clearly.
func TestVoiceOllama(t *testing.T) {
	tb, j := voiceBot(t)
	withLists(tb)
	home := newSpeechHome(t, `{"text":"/lists"}`)
	tb.setSettings(t, func(s *domain.HomeSettings) {
		s.Voice = domain.VoiceSettings{Provider: domain.VoiceOllama, OllamaModel: "gemma4:e4b", Language: "uk"}
		s.OCR.OllamaURL = home.URL
	})
	tb.voice(t, 3)
	f := home.fields[0]
	if !strings.Contains(tb.api.last().text, "Lists of the home") || home.names[0] != "voice.wav" || string(home.files[0][:4]) != "RIFF" ||
		f["model"] != "gemma4:e4b" || f["language"] != "uk" || !strings.HasPrefix(f["prompt"], "Shopping list, ") {
		t.Fatalf("last %q, request %v %q", tb.api.last().text, f, home.names[0])
	}
	if rows := tb.voiceRows(); len(rows) != 1 || rows[0].Provider != ocr.ReaderOllama || rows[0].Model != "gemma4:e4b" || aiusage.Billed(rows[0].Provider) {
		t.Errorf("ledger = %+v", rows)
	}

	// A model that reads no sound, an Ollama from before the API, a bot
	// without a decoder: each is told to the owner, none crashes.
	home.answer(http.StatusBadRequest, `{"error":{"message":"\"gemma4:e4b\" does not support audio input"}}`)
	tb.voice(t, 3)
	tb.expectLast(t, "Why: 🏠 Ollama: the model cannot take sound.")
	home.answer(http.StatusNotFound, "404 page not found")
	tb.voice(t, 3)
	tb.expectLast(t, "Why: 🏠 Ollama: this Ollama is too old for speech: update it.")
	n := home.requests()
	tb.voiceDecoder = stt.NewDecoder()
	if _, ok := stt.NewDecoder().Tool(); !ok {
		// Only where this machine has no decoder at all.
		tb.voice(t, 3)
		tb.expectLast(t, "this build of the bot has no audio decoder")
	}
	tb.voiceDecoder = nil
	tb.voice(t, 3)
	tb.expectLast(t, "Why: 🏠 Ollama: this build of the bot has no audio decoder (opusdec or ffmpeg)")
	if home.requests() != n {
		t.Errorf("a voice that was not decoded was sent")
	}
	var reasons []any
	for _, d := range journaledVoice(j, domain.EntryVoiceFailed) {
		reasons = append(reasons, d["reason"])
	}
	if len(reasons) < 3 || reasons[0] != "no_audio" || reasons[1] != "no_endpoint" || reasons[len(reasons)-1] != "no_decoder" {
		t.Errorf("voice_failed reasons = %v", reasons)
	}

	// A member is not told the reasons.
	if got := tb.t(domain.LangEN, "voice.failed"); strings.Contains(got, "Why") {
		t.Errorf("voice.failed = %q", got)
	}
}

// TestVoiceSettingsScreen walks the screen: off by default, a server of the
// home asks for its address or model, the language and the fallback, the
// checks of every provider.
func TestVoiceSettingsScreen(t *testing.T) {
	tb, _ := voiceBot(t)
	readers := setupReaders(t, tb, nil, nil, false)
	home := newSpeechHome(t, `{"text":""}`)
	voice := func() domain.VoiceSettings {
		s, err := tb.deps.Home.Settings(context.Background(), tb.user(t).ID)
		if err != nil {
			t.Fatal(err)
		}
		return s.Voice
	}

	tb.text(t, "/settings")
	tb.press(t, tb.api.last().messageID, cbSet+"more")
	more := tb.api.last()
	if got := tb.buttonText(t, more, cbSet+"stt"); got != "🎙 Speech recognition: Off" {
		t.Fatalf("button = %q (%v)", got, more.inlineData())
	}
	tb.press(t, more.messageID, cbSet+"stt")
	screen := tb.expectLast(t, "Who listens: Off")
	if got := tb.buttonText(t, screen, cbSet+"stt:p:off"); got != "✓ Off" {
		t.Errorf("off button = %q", got)
	}
	if data := screen.inlineData(); strings.Contains(strings.Join(data, " "), "stt:check") || strings.Contains(strings.Join(data, " "), "stt:fb") {
		t.Errorf("nothing to check while off: %v", data)
	}

	// The speech server: its address first.
	tb.press(t, screen.messageID, cbSet+"stt:p:local")
	tb.expectLast(t, "Send the address of the speech server")
	if voice().On() || tb.state(t) != string(stSettingsVoiceURL) {
		t.Fatalf("voice %+v, state %q", voice(), tb.state(t))
	}
	tb.text(t, "whisper:8080")
	tb.expectLast(t, "That is not an http:// or https:// address")
	tb.text(t, home.URL+"/")
	screen = tb.expectLast(t, "Who listens: 🖥 Speech server")
	if v := voice(); v.Provider != domain.VoiceLocal || v.LocalURL != home.URL || v.Fallback {
		t.Fatalf("voice = %+v", v)
	}
	for _, want := range []string{"Address: " + home.URL + "/v1/audio/transcriptions", "Model: the server's own", "Language: of who speaks", "no tokens are spent"} {
		if !strings.Contains(screen.text, want) {
			t.Errorf("screen lacks %q:\n%s", want, screen.text)
		}
	}
	// The language goes round; the fallback is a switch that warns of the key.
	want := []string{domain.VoiceLangAuto, "uk", "ru", "en", domain.VoiceLangPerson}
	for _, w := range want {
		tb.press(t, screen.messageID, cbSet+"stt:lang")
		if voice().Language != w {
			t.Fatalf("language = %q, want %q", voice().Language, w)
		}
	}
	tb.press(t, screen.messageID, cbSet+"stt:fb")
	screen = tb.expectLast(t, "Google takes over (this spends tokens)")
	if !voice().Fallback || !strings.Contains(screen.text, "Google cannot take over without a key") {
		t.Errorf("fallback %v:\n%s", voice().Fallback, screen.text)
	}
	tb.press(t, screen.messageID, cbSet+"stt:fb")
	// The check sends a second of a tone, never a voice.
	tb.press(t, screen.messageID, cbSet+"stt:check")
	tb.expectLast(t, "✅ 🖥 Speech server hears (whisper): ")
	if home.names[0] != "voice.wav" || len(home.files[0]) != len(stt.TestClip()) || len(tb.voiceRows()) != 0 {
		t.Errorf("check sent %q, %d bytes; ledger %+v", home.names[0], len(home.files[0]), tb.voiceRows())
	}
	home.answer(http.StatusNotFound, "File Not Found")
	tb.press(t, screen.messageID, cbSet+"stt:check")
	tb.expectLast(t, "⚠️ 🖥 Speech server: there is no speech recognition at this address.\nStart whisper-server with --inference-path")
	tb.press(t, screen.messageID, cbSet+"stt:model")
	tb.text(t, "Systran/faster-whisper-small")
	screen = tb.expectLast(t, "Model: Systran/faster-whisper-small")

	// Ollama: its model first, at the photo reader's address.
	tb.setOCR(t, func(o *domain.OCRSettings) { o.OllamaURL = home.URL })
	tb.press(t, screen.messageID, cbSet+"stt:p:ollama")
	tb.expectLast(t, "Send the Ollama model that takes sound, e.g. gemma4:e4b")
	tb.text(t, "qwen2.5vl")
	screen = tb.expectLast(t, "Who listens: 🏠 Ollama")
	if v := voice(); v.Provider != domain.VoiceOllama || v.OllamaModel != "qwen2.5vl" || !strings.Contains(screen.text, "Address: "+home.URL) {
		t.Fatalf("voice = %+v\n%s", v, screen.text)
	}
	home.caps = ""
	tb.press(t, screen.messageID, cbSet+"stt:check")
	tb.expectLast(t, "⚠️ 🏠 Ollama: lacks the model.\nOn the server run: ollama pull qwen2.5vl")
	home.caps = `["completion","vision"]`
	n := home.requests()
	tb.press(t, screen.messageID, cbSet+"stt:check")
	tb.expectLast(t, "⚠️ 🏠 Ollama: the model cannot take sound.\nqwen2.5vl only reads text or pictures. A model that takes sound: gemma4:e4b")
	if home.requests() != n {
		t.Errorf("a model without sound was asked to listen")
	}
	home.caps = `["completion","audio"]`
	tb.press(t, screen.messageID, cbSet+"stt:check")
	tb.expectLast(t, "⚠️ 🏠 Ollama: this Ollama is too old for speech: update it.")
	home.answer(http.StatusOK, `{"text":""}`)
	tb.press(t, screen.messageID, cbSet+"stt:check")
	if last := tb.expectLast(t, "✅ 🏠 Ollama hears (qwen2.5vl): "); strings.Contains(last.text, "decoder") {
		t.Errorf("a decoder is there: %q", last.text)
	}
	tb.voiceDecoder = nil
	tb.press(t, screen.messageID, cbSet+"stt:check")
	tb.expectLast(t, "⚠️ This build of the bot has no audio decoder")

	// Google: needs the key of the photo reader; then it is asked for its model.
	tb.press(t, screen.messageID, cbSet+"stt:p:gemini")
	screen = tb.expectLast(t, "⚠️ Google needs a key")
	if voice().Provider != domain.VoiceGemini {
		t.Fatalf("voice = %+v", voice())
	}
	tb.press(t, screen.messageID, cbSet+"more")
	if got := tb.buttonText(t, tb.api.last(), cbSet+"stt"); got != "🎙 Speech recognition: ☁️ Google (not set up)" {
		t.Errorf("button = %q", got)
	}
	tb.press(t, screen.messageID, cbSet+"stt:check")
	tb.expectLast(t, "⚠️ Google needs a key")
	withListener(t, tb, "")
	tb.setOCR(t, func(o *domain.OCRSettings) { o.GeminiKey = "AIzaTestKey0123456789abcdefghijklmnop" })
	tb.press(t, screen.messageID, cbSet+"stt:check")
	screen = tb.expectLast(t, "✅ ☁️ Google is ready (fake-gemini).")
	if data := strings.Join(screen.inlineData(), " "); strings.Contains(data, "stt:fb") || strings.Contains(data, "stt:url") {
		t.Errorf("Google has no fallback and no address: %v", data)
	}
	readers.gemini.checkErr = ocr.ErrAuth
	tb.press(t, screen.messageID, cbSet+"stt:check")
	tb.expectLast(t, "⚠️ ☁️ Google: refused the key.")

	// Off again; a provider nobody knows is refused.
	tb.press(t, screen.messageID, cbSet+"stt:p:off")
	tb.expectLast(t, "Who listens: Off")
	tb.press(t, screen.messageID, cbSet+"stt:p:alexa")
	if voice().On() {
		t.Errorf("voice = %+v", voice())
	}
	tb.voice(t, 3)
	tb.expectLast(t, "Voice messages need speech recognition")
}

func TestVoiceLanguageHints(t *testing.T) {
	for _, c := range []struct {
		hint       string
		lang       domain.Language
		code, name string
	}{
		{domain.VoiceLangPerson, domain.LangUK, "uk", "Ukrainian or Russian"},
		{domain.VoiceLangPerson, domain.LangRU, "ru", "Russian or Ukrainian"},
		{domain.VoiceLangAuto, domain.LangRU, "", ""},
		{"en", domain.LangUK, "en", "English"},
		{"ru", domain.LangEN, "ru", "Russian"},
		{"uk", domain.LangEN, "uk", "Ukrainian"},
	} {
		if got := voiceLanguageCode(c.hint, c.lang); got != c.code {
			t.Errorf("code(%q, %s) = %q, want %q", c.hint, c.lang, got, c.code)
		}
		if got := voiceLanguages(c.hint, c.lang); got != c.name {
			t.Errorf("languages(%q, %s) = %q, want %q", c.hint, c.lang, got, c.name)
		}
	}
}
