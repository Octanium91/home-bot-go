package telegram

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"time"

	"github.com/Octanium91/home-bot-go/internal/aiusage"
	"github.com/Octanium91/home-bot-go/internal/domain"
	"github.com/Octanium91/home-bot-go/internal/journal"
	"github.com/Octanium91/home-bot-go/internal/llm"
	"github.com/Octanium91/home-bot-go/internal/ocr"
	"github.com/Octanium91/home-bot-go/internal/stt"
)

// voice.go turns a voice message into text before it is routed, so that
// whatever takes text takes the voice too: a question to the assistant, the
// amount a dialogue asks for, a list to change. Who listens is a setting of
// the home (domain.VoiceSettings, settings_voice.go): a speech server of
// the home (stt.Local), an audio model of its Ollama (stt.Ollama) or
// Google's model (Gemini, with the key of the photo reader); nobody until
// the owner picks one. Google may take over from a server of the home that
// fails only when the owner allowed it. The bot quotes what it heard
// ("🎤 …") as a reply to the voice.
//
// A server of the home hears one message at a time (voiceTurn; Ollama also
// holds the graphics chip, gpu), gets the language as a code and the words
// of the home as a hint (voiceVocabulary), and what such models make up on
// silence is dropped (stt.Clean). Every transcription goes to the usage
// ledger and to the assistant's log under its provider.

const (
	// maxVoiceSeconds bounds a voice message listened to.
	maxVoiceSeconds = 90
	// voiceTimeout bounds a transcription by Google's model;
	// voiceHomeTimeout one by a server of the home, where a large model on
	// a CPU takes its time.
	voiceTimeout     = time.Minute
	voiceHomeTimeout = stt.DefaultTimeout
	// maxVoiceWords bounds the shopping entries of the vocabulary hint.
	maxVoiceWords = 30
)

// voiceListener is one provider that can hear a voice message.
type voiceListener struct {
	// provider is its name in the settings, the ledger and the logs
	// (domain.VoiceLocal, VoiceOllama, VoiceGemini).
	provider string
	model    string
	t        llm.Transcriber
	timeout  time.Duration
	// home: a server of the home (one message at a time, a language code,
	// the vocabulary, the filter of made-up words); gpu: it works on the
	// graphics chip the photo reader and the assistant share.
	home, gpu bool
}

// voiceToText replaces the voice of the call with its words; false when the
// voice is not understood (the person was told why).
func (b *Bot) voiceToText(ctx context.Context, c *call) bool {
	lang := c.lang
	s, err := b.deps.Home.Settings(ctx, c.home.ID)
	if err != nil {
		b.reportError(ctx, c, err)
		return false
	}
	listeners := b.voiceListeners(s)
	if len(listeners) == 0 {
		key := "voice.unavailable"
		if c.actor.Role.Configures() {
			key = "voice.unavailable_owner"
		}
		b.reply(ctx, c, b.t(lang, key), nil)
		return false
	}
	if c.in.voiceSeconds > maxVoiceSeconds {
		b.reply(ctx, c, b.t(lang, "voice.too_long", map[string]any{"Seconds": maxVoiceSeconds}), nil)
		return false
	}
	if !b.askRate.allow(c.actor.ID, b.now()) {
		b.reply(ctx, c, b.t(lang, "assistant.too_many"), nil)
		return false
	}
	b.typing(ctx, c.chatID)
	audio, err := b.downloadPhoto(ctx, c.in.fileID)
	if err != nil {
		b.log.Warn("telegram: download a voice message", "user", c.actor.ID, "err", err)
		b.reply(ctx, c, b.t(lang, "voice.failed"), nil)
		return false
	}
	var (
		text   string
		failed voiceListener
		asked  bool
		limit  domain.AILimitKind
	)
	for _, l := range listeners {
		if kind := b.aiBlocked(ctx, c.home, s, c.actor.ID, domain.AIVoice, l.provider); kind != "" {
			// The limit of the home: this provider is not asked.
			limit = kind
			continue
		}
		if asked {
			// Google takes over from the server of the home: allowed by the
			// owner, and never silent.
			b.log.Info("telegram: voice falls back", "home", c.home.ID, "from", failed.provider, "to", l.provider, "err", err)
			b.journalVoice(ctx, c, domain.EntryVoiceFallback, map[string]any{
				"from": failed.provider, "to": l.provider, "reason": stt.Reason(err), "seconds": c.in.voiceSeconds,
			})
		}
		text, err = b.listen(ctx, c, s, l, audio)
		asked = true
		if err == nil {
			break
		}
		failed = l
		b.log.Warn("telegram: transcribe a voice message", "user", c.actor.ID, "provider", l.provider, "model", l.model, "err", err)
	}
	switch {
	case !asked:
		b.reply(ctx, c, b.aiLimitText(lang, limit), nil)
		return false
	case err != nil:
		reason := stt.Reason(err)
		b.journalVoice(ctx, c, domain.EntryVoiceFailed, map[string]any{
			"provider": failed.provider, "model": failed.model, "reason": reason, "seconds": c.in.voiceSeconds,
		})
		msg := b.t(lang, "voice.failed")
		switch {
		case errors.Is(err, ocr.ErrQuota):
			msg = b.t(lang, "assistant.fail.quota")
		case limit != "":
			// Google would have taken over, but for the limit.
			msg += "\n" + b.aiLimitText(lang, limit)
		case c.actor.Role.Configures():
			// Whoever sets the home up reads why.
			msg += "\n" + b.t(lang, "voice.fail_line", map[string]any{
				"Provider": b.voiceProviderName(lang, failed.provider), "Reason": b.voiceReason(lang, failed.provider, reason),
			})
		}
		b.reply(ctx, c, msg, nil)
		return false
	case text == "":
		b.reply(ctx, c, b.t(lang, "voice.empty"), nil)
		return false
	}
	if _, err := b.sendReply(ctx, c.chatID, c.in.messageID, b.t(lang, "voice.heard", map[string]any{"Text": text}), nil); err != nil {
		b.log.Debug("telegram: quote the voice message", "err", err)
	}
	b.log.Info("telegram: voice message heard", "user", c.actor.ID, "seconds", c.in.voiceSeconds, "chars", len([]rune(text)))
	c.in.kind, c.in.text, c.in.fileID = inputText, text, ""
	if cmd, args, isCmd := parseCommand(text); isCmd {
		c.in.kind, c.in.command, c.in.args = inputCommand, cmd, args
	}
	return true
}

// listen asks one provider for the words of the audio ("" when nobody
// speaks) and records the request.
func (b *Bot) listen(ctx context.Context, c *call, s *domain.HomeSettings, l voiceListener, audio []byte) (string, error) {
	hint := voiceLanguages(s.Voice.Language, c.lang)
	t := l.t
	if l.home {
		hint = voiceLanguageCode(s.Voice.Language, c.lang)
		prompt := b.voiceVocabulary(ctx, c, s)
		switch x := t.(type) {
		case *stt.Local:
			t = x.WithPrompt(prompt)
		case *stt.Ollama:
			t = x.WithPrompt(prompt)
		}
		// A server of the home hears one message at a time: two large
		// models at once would take the machine from everything else.
		b.voiceTurn.Lock()
		defer b.voiceTurn.Unlock()
		if l.gpu {
			b.gpu.Lock()
			defer b.gpu.Unlock()
		}
		b.typing(ctx, c.chatID)
	}
	vctx, cancel := context.WithTimeout(ctx, l.timeout)
	defer cancel()
	start := b.now()
	text, usage, err := t.Transcribe(vctx, audio, c.in.voiceMime, hint)
	text = strings.TrimSpace(text)
	if err == nil && l.home {
		// A long message comes in segments, one per line.
		text = stt.Clean(strings.Join(strings.Fields(text), " "))
	}
	b.logVoice(ctx, c, l, start, text, usage, err)
	return text, err
}

// voiceLanguages names the languages a person of the home most likely
// speaks, for Google's model: by the hint of the settings, theirs first and
// then the other one of the home's region when the hint is the person's
// language, "" for no hint.
func voiceLanguages(hint string, lang domain.Language) string {
	switch hint {
	case domain.VoiceLangAuto:
		return ""
	case string(domain.LangUK):
		return "Ukrainian"
	case string(domain.LangRU):
		return "Russian"
	case string(domain.LangEN):
		return "English"
	}
	switch lang {
	case domain.LangRU:
		return "Russian or Ukrainian"
	case domain.LangEN:
		return "English, Ukrainian or Russian"
	}
	return "Ukrainian or Russian"
}

// voiceLanguageCode is the language code given to a server of the home:
// the hint of the settings, the person's language by default (a Whisper
// model that detects the language picks one for every 30 s and mixes
// Ukrainian with Russian), "" to let the model detect it.
func voiceLanguageCode(hint string, lang domain.Language) string {
	switch hint {
	case domain.VoiceLangAuto:
		return ""
	case domain.VoiceLangPerson:
		return string(lang)
	}
	return hint
}

// voiceVocabulary is the hint of words the people of the home say to the
// bot: what is on the shopping list, the meters, the lists themselves. It
// is built here and goes only to a server of the home.
func (b *Bot) voiceVocabulary(ctx context.Context, c *call, s *domain.HomeSettings) string {
	lang := c.lang
	words := []string{b.t(lang, "voice.word_shopping"), b.t(lang, "voice.word_plans")}
	for _, m := range s.Meters {
		words = append(words, b.meterName(lang, m))
	}
	if b.deps.Items != nil {
		items, err := b.deps.Items.Shopping(ctx, c.home, c.actor, true)
		if err != nil {
			b.log.Debug("telegram: the shopping list for the voice hint", "err", err)
		}
		// The newest entries: what is bought again and again.
		for i := len(items) - 1; i >= 0 && len(items)-i <= maxVoiceWords; i-- {
			words = append(words, items[i].Text)
		}
	}
	return stt.Prompt(words)
}

// voiceListeners returns who hears the voice messages of the home, in
// order: the provider of the settings and, when the owner allowed it,
// Google after a server of the home. Empty: nobody (off or not set up).
func (b *Bot) voiceListeners(s *domain.HomeSettings) []voiceListener {
	var first voiceListener
	var ok bool
	switch s.Voice.Provider {
	case domain.VoiceLocal:
		first, ok = b.localListener(s)
	case domain.VoiceOllama:
		first, ok = b.ollamaListener(s)
	case domain.VoiceGemini:
		first, ok = b.geminiListener(s)
	}
	if !ok {
		return nil
	}
	out := []voiceListener{first}
	if first.home && s.Voice.Fallback {
		if g, ok := b.geminiListener(s); ok {
			out = append(out, g)
		}
	}
	return out
}

// localListener is the speech server of the home, once it has an address.
func (b *Bot) localListener(s *domain.HomeSettings) (voiceListener, bool) {
	if strings.TrimSpace(s.Voice.LocalURL) == "" {
		return voiceListener{}, false
	}
	l := stt.NewLocal(s.Voice.LocalURL, s.Voice.LocalModel, voiceHomeTimeout)
	return voiceListener{provider: domain.VoiceLocal, model: l.Model(), t: l, timeout: voiceHomeTimeout, home: true}, true
}

// ollamaListener is the audio model of the home's Ollama (at the photo
// reader's address), once a model is named.
func (b *Bot) ollamaListener(s *domain.HomeSettings) (voiceListener, bool) {
	model := strings.TrimSpace(s.Voice.OllamaModel)
	if model == "" {
		return voiceListener{}, false
	}
	o := stt.NewOllama(b.readerConfigs(s.OCR)[0].url, model, b.voiceDecoder, voiceHomeTimeout)
	return voiceListener{provider: domain.VoiceOllama, model: model, t: o, timeout: voiceHomeTimeout, home: true, gpu: true}, true
}

// geminiListener is Google's model with the photo reader's key: the
// assistant's model when it is Google's, else the photo reader's.
func (b *Bot) geminiListener(s *domain.HomeSettings) (voiceListener, bool) {
	if b.deps.Chats == nil {
		return voiceListener{}, false
	}
	gm := b.readerConfigs(s.OCR)[1]
	if gm.key == "" {
		return voiceListener{}, false
	}
	model := gm.model
	if s.Assistant.Provider == ocr.ReaderGemini && strings.TrimSpace(s.Assistant.Model) != "" {
		model = strings.TrimSpace(s.Assistant.Model)
	}
	chat := b.deps.Chats.GeminiChat(gm.key, model)
	t, ok := chat.(llm.Transcriber)
	if !ok {
		return voiceListener{}, false
	}
	if m := chat.Model(); m != "" {
		model = m
	}
	return voiceListener{provider: domain.VoiceGemini, model: model, t: t, timeout: voiceTimeout}, true
}

// voiceProviderName names a provider of speech recognition the way people
// understand.
func (b *Bot) voiceProviderName(lang domain.Language, provider string) string {
	switch provider {
	case domain.VoiceLocal, domain.VoiceOllama, domain.VoiceGemini:
		return b.t(lang, "voice.provider."+provider)
	}
	return b.t(lang, "voice.provider.off")
}

// voiceReason words why a provider could not hear: the reasons of speech
// recognition (voice.fail.*), else those of the photo readers.
func (b *Bot) voiceReason(lang domain.Language, provider, reason string) string {
	switch reason {
	case "no_audio", "no_decoder":
		return b.t(lang, "voice.fail."+reason)
	case "no_endpoint":
		if provider == domain.VoiceOllama {
			return b.t(lang, "voice.fail.too_old")
		}
		return b.t(lang, "voice.fail.no_endpoint")
	}
	return b.t(lang, "finance.photo_fail."+reason)
}

// journalVoice records an event of speech recognition in the journal.
func (b *Bot) journalVoice(ctx context.Context, c *call, kind string, details map[string]any) {
	journal.Record(context.WithoutCancel(ctx), b.deps.Repos.Journal, domain.JournalEntry{
		UserID: c.home.ID, ActorID: c.actor.ID, Category: domain.JournalBot, Type: kind, Details: details,
	})
}

// logVoice writes the transcription to the usage ledger and to the
// assistant's log, under the provider that was asked.
func (b *Bot) logVoice(ctx context.Context, c *call, l voiceListener, start time.Time, text string, usage llm.Usage, err error) {
	ledger := domain.AIUsage{HomeID: c.home.ID, ActorID: c.actor.ID, Day: aiusage.Local(start, c.home.Location()), Feature: domain.AIVoice,
		Provider: l.provider, Model: l.model, PromptTokens: int64(usage.PromptTokens), OutputTokens: int64(usage.OutputTokens)}
	if err != nil {
		ledger.Failed = 1
	}
	aiusage.Record(ctx, b.deps.Repos.AIUsage, b.log, ledger)
	if b.deps.Repos.AssistantLog == nil {
		return
	}
	q := &domain.AssistantRequest{
		UserID: c.home.ID, ActorID: c.actor.ID, Role: c.actor.Role, Language: c.lang, AskedAt: start,
		Question: "[voice] " + strconv.Itoa(c.in.voiceSeconds) + " s", Answer: text, Status: "ok", Provider: l.provider, Model: l.model,
		Rounds: 1, PromptTokens: usage.PromptTokens, OutputTokens: usage.OutputTokens, Duration: b.now().Sub(start),
	}
	if err != nil {
		q.Status, q.Error = "error", err.Error()
	}
	lctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	if err := b.deps.Repos.AssistantLog.Add(lctx, q); err != nil {
		b.log.Warn("telegram: log the voice message", "err", err)
	}
}
