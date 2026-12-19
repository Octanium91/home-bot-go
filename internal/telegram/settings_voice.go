package telegram

import (
	"context"
	"errors"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/go-telegram/bot/models"

	"github.com/Octanium91/home-bot-go/internal/domain"
	"github.com/Octanium91/home-bot-go/internal/fsm"
	"github.com/Octanium91/home-bot-go/internal/ocr"
	"github.com/Octanium91/home-bot-go/internal/stt"
)

// settings_voice.go is the "🎙 Speech recognition" screen of /settings →
// 🤖 AI ("set:stt[:<arg>]"): who turns voice messages into text
// (domain.VoiceSettings; voice.go listens). Callbacks:
//
//   - set:stt             the screen;
//   - set:stt:p:<name>    the provider: off, local, ollama, gemini (a server
//     of the home that is not set up yet asks for its address or model);
//   - set:stt:url, :model, :omodel   the address and the model of the local
//     server, the model of Ollama (typed; "-" forgets);
//   - set:stt:lang        the next language hint;
//   - set:stt:fb          whether Google takes over when the server fails;
//   - set:stt:check       asks the provider (stt.TestClip: no voice is kept
//     with the bot).

// voiceCheckTimeout bounds the check of a provider: a model that was not
// loaded yet takes its time to start.
const voiceCheckTimeout = time.Minute

// voiceSummary is the state of speech recognition on its button of
// ⚙️ Settings → 🤖 AI: off, the provider, or the provider that is not set up yet.
func (b *Bot) voiceSummary(lang domain.Language, s *domain.HomeSettings) string {
	if !s.Voice.On() {
		return b.t(lang, "voice.provider.off")
	}
	name := b.voiceProviderName(lang, s.Voice.Provider)
	if len(b.voiceListeners(s)) == 0 {
		return b.t(lang, "voice.settings.unready", map[string]any{"Provider": name})
	}
	return name
}

// voiceLanguageName names a language hint.
func (b *Bot) voiceLanguageName(lang domain.Language, hint string) string {
	switch hint {
	case domain.VoiceLangPerson:
		return b.t(lang, "voice.settings.lang_person")
	case domain.VoiceLangAuto:
		return b.t(lang, "voice.settings.lang_auto")
	}
	if l, ok := domain.ParseLanguage(hint); ok {
		return languageName(l)
	}
	return hint
}

// voiceMenu renders the screen; note (the result of a check, may be empty)
// goes below the text.
func (b *Bot) voiceMenu(ctx context.Context, c *call, note string) (string, *models.InlineKeyboardMarkup) {
	lang := c.lang
	s, err := b.deps.Home.Settings(ctx, c.home.ID)
	if err != nil {
		return b.t(lang, "core.error_generic"), nil
	}
	v := s.Voice
	lines := []string{
		b.t(lang, "voice.settings.title", map[string]any{"Seconds": maxVoiceSeconds}), "",
		b.t(lang, "voice.settings.now", map[string]any{"Provider": b.voiceProviderName(lang, v.Provider)}),
	}
	orNone := func(value, none string) string {
		if value == "" {
			return b.t(lang, none)
		}
		return value
	}
	home := v.Provider == domain.VoiceLocal || v.Provider == domain.VoiceOllama
	switch v.Provider {
	case domain.VoiceLocal:
		lines = append(lines,
			b.t(lang, "voice.settings.address", map[string]any{"URL": orNone(stt.Endpoint(v.LocalURL), "voice.settings.not_set")}),
			b.t(lang, "voice.settings.model", map[string]any{"Model": orNone(v.LocalModel, "voice.settings.model_server")}))
	case domain.VoiceOllama:
		lines = append(lines,
			b.t(lang, "voice.settings.address", map[string]any{"URL": b.readerConfigs(s.OCR)[0].url}),
			b.t(lang, "voice.settings.model", map[string]any{"Model": orNone(v.OllamaModel, "voice.settings.not_set")}))
	}
	if v.On() {
		lines = append(lines, b.t(lang, "voice.settings.language", map[string]any{"Language": b.voiceLanguageName(lang, v.Language)}))
	}
	if home {
		key := "voice.settings.fallback_off"
		if v.Fallback {
			key = "voice.settings.fallback_on"
		}
		lines = append(lines, b.t(lang, key))
	}
	lines = append(lines, "")
	switch v.Provider {
	case domain.VoiceLocal:
		lines = append(lines, b.t(lang, "voice.settings.note_local"))
	case domain.VoiceOllama:
		lines = append(lines, b.t(lang, "voice.settings.note_ollama", map[string]any{"Example": stt.ExampleAudioModel}))
	case domain.VoiceGemini:
		if _, ok := b.geminiListener(s); ok {
			lines = append(lines, b.t(lang, "voice.settings.note_gemini"))
		} else {
			lines = append(lines, b.t(lang, "voice.settings.no_key"))
		}
	default:
		lines = append(lines, b.t(lang, "voice.settings.note_off"))
	}
	if home && v.Fallback {
		if _, ok := b.geminiListener(s); !ok {
			lines = append(lines, b.t(lang, "voice.settings.fallback_no_key"))
		}
	}
	if note != "" {
		lines = append(lines, "", note)
	}
	pick := func(p string) models.InlineKeyboardButton {
		label := b.voiceProviderName(lang, p)
		if v.Provider == p {
			label = "✓ " + label
		}
		name := p
		if p == domain.VoiceOff {
			name = "off"
		}
		return btn(label, cbSet+"stt:p:"+name)
	}
	rows := [][]models.InlineKeyboardButton{
		row(pick(domain.VoiceOff), pick(domain.VoiceLocal)),
		row(pick(domain.VoiceOllama), pick(domain.VoiceGemini)),
	}
	switch v.Provider {
	case domain.VoiceLocal:
		rows = append(rows, row(btn(b.t(lang, "voice.settings.btn_url"), cbSet+"stt:url"), btn(b.t(lang, "voice.settings.btn_model"), cbSet+"stt:model")))
	case domain.VoiceOllama:
		rows = append(rows, row(btn(b.t(lang, "voice.settings.btn_model"), cbSet+"stt:omodel")))
	}
	if v.On() {
		rows = append(rows, row(btn(b.t(lang, "voice.settings.btn_language", map[string]any{"Language": b.voiceLanguageName(lang, v.Language)}), cbSet+"stt:lang")))
	}
	if home {
		rows = append(rows, row(toggleButton(v.Fallback, b.t(lang, "voice.settings.btn_fallback"), cbSet+"stt:fb")))
	}
	if v.On() {
		rows = append(rows, row(btn(b.t(lang, "voice.settings.btn_check"), cbSet+"stt:check")))
	}
	rows = append(rows, b.backRow(lang, cbSet+"ai"))
	return strings.Join(lines, "\n"), keyboard(rows...)
}

// cbVoiceSettings handles "set:stt[:<arg>]".
func (b *Bot) cbVoiceSettings(ctx context.Context, c *call, arg string) {
	lang := c.lang
	show := func(note string) {
		text, kb := b.voiceMenu(ctx, c, note)
		b.edit(ctx, c, text, kb)
	}
	save := func(fn func(*domain.VoiceSettings)) {
		if err := b.updateSettings(ctx, c, func(s *domain.HomeSettings) { fn(&s.Voice) }); err != nil {
			b.reportError(ctx, c, err)
			return
		}
		b.answer(ctx, c, b.t(lang, "bot.settings.saved"), false)
		show("")
	}
	parts := splitArg(arg)
	switch part(parts, 0) {
	case "":
		b.answer(ctx, c, "", false)
		show("")
	case "p":
		p := part(parts, 1)
		if p == "off" {
			p = domain.VoiceOff
		} else if p == "" || !slices.Contains(domain.VoiceProviders, p) {
			b.answer(ctx, c, b.t(lang, "core.invalid_choice"), false)
			return
		}
		s, err := b.deps.Home.Settings(ctx, c.home.ID)
		if err != nil {
			b.reportError(ctx, c, err)
			return
		}
		switch {
		case p == domain.VoiceLocal && s.Voice.LocalURL == "":
			// A server of the home starts with its address, or its model.
			b.startInput(ctx, c, stSettingsVoiceURL, nil)
		case p == domain.VoiceOllama && s.Voice.OllamaModel == "":
			b.startInput(ctx, c, stSettingsVoiceOllamaModel, nil)
		default:
			save(func(v *domain.VoiceSettings) { v.Provider = p })
		}
	case "url":
		b.startInput(ctx, c, stSettingsVoiceURL, nil)
	case "model":
		b.startInput(ctx, c, stSettingsVoiceModel, nil)
	case "omodel":
		b.startInput(ctx, c, stSettingsVoiceOllamaModel, nil)
	case "lang":
		save(func(v *domain.VoiceSettings) {
			i := slices.Index(domain.VoiceLanguages, v.Language)
			v.Language = domain.VoiceLanguages[(i+1)%len(domain.VoiceLanguages)]
		})
	case "fb":
		save(func(v *domain.VoiceSettings) { v.Fallback = !v.Fallback })
	case "check":
		b.answer(ctx, c, b.t(lang, "bot.settings.ocr.checking"), false)
		b.typing(ctx, c.chatID)
		show(b.checkVoice(ctx, c))
	default:
		b.answer(ctx, c, b.t(lang, "core.invalid_choice"), false)
	}
}

// checkVoice asks the provider of the settings whether it can hear: the
// local server and Ollama get a second of a tone made here (how long they
// take is told), Ollama is first asked whether its model takes sound,
// Google is asked for its model (no tokens).
func (b *Bot) checkVoice(ctx context.Context, c *call) string {
	lang := c.lang
	s, err := b.deps.Home.Settings(ctx, c.home.ID)
	if err != nil {
		return b.t(lang, "core.error_generic")
	}
	provider := s.Voice.Provider
	name := b.voiceProviderName(lang, provider)
	listeners := b.voiceListeners(s)
	if len(listeners) == 0 {
		if provider == domain.VoiceGemini {
			return b.t(lang, "voice.settings.no_key")
		}
		return b.t(lang, "voice.settings.check_unready", map[string]any{"Provider": name})
	}
	l := listeners[0]
	cctx, cancel := context.WithTimeout(ctx, voiceCheckTimeout)
	defer cancel()
	failed := func(err error) string {
		b.log.Info("telegram: speech recognition check failed", "home", c.home.ID, "provider", provider, "model", l.model, "err", err)
		reason := stt.Reason(err)
		lines := []string{b.t(lang, "voice.settings.check_failed", map[string]any{"Provider": name, "Reason": b.voiceReason(lang, provider, reason)})}
		switch {
		case reason == "model":
			lines = append(lines, b.t(lang, "voice.settings.hint_pull", map[string]any{"Model": l.model}))
		case reason == "no_audio":
			lines = append(lines, b.t(lang, "voice.settings.hint_audio", map[string]any{"Model": l.model, "Example": stt.ExampleAudioModel}))
		case reason == "no_endpoint" && provider == domain.VoiceLocal:
			lines = append(lines, b.t(lang, "voice.settings.hint_endpoint"))
		case provider == domain.VoiceLocal && (reason == "unavailable" || reason == "timeout"):
			lines = append(lines, b.t(lang, "voice.settings.hint_local"))
		case provider == domain.VoiceOllama && (reason == "unavailable" || reason == "timeout"):
			lines = append(lines, b.t(lang, "bot.settings.ocr.hint_unavailable"))
		case reason == "auth":
			lines = append(lines, b.t(lang, "bot.settings.ocr.hint_auth"))
		}
		return strings.Join(lines, "\n")
	}
	var lines []string
	switch provider {
	case domain.VoiceGemini:
		if b.deps.Readers != nil {
			gm := b.readerConfigs(s.OCR)[1]
			if err := b.deps.Readers.Gemini(gm.key, l.model).Check(cctx); err != nil {
				return failed(err)
			}
		}
		return b.t(lang, "voice.settings.check_ok_gemini", map[string]any{"Provider": name, "Model": l.model})
	case domain.VoiceOllama:
		o, _ := l.t.(*stt.Ollama)
		if o == nil {
			return b.t(lang, "core.error_generic")
		}
		caps, err := o.Capabilities(cctx)
		switch {
		case err != nil:
			return failed(err)
		case len(caps) > 0 && !stt.HearsAudio(caps):
			// An Ollama that lists what its models can do and no sound.
			return failed(stt.ErrNoAudio)
		}
		if d, ok := b.voiceDecoder.(interface{ Tool() (string, bool) }); b.voiceDecoder == nil || (ok && !hasTool(d)) {
			// The model would hear, the bot cannot hand it a voice message.
			lines = append(lines, b.t(lang, "voice.settings.check_no_decoder"))
		}
	}
	start := time.Now()
	_, _, err = l.t.Transcribe(cctx, stt.TestClip(), "audio/wav", voiceLanguageCode(s.Voice.Language, c.lang))
	if err != nil {
		if errors.Is(err, ocr.ErrModelNotFound) || errors.Is(err, stt.ErrNoAudio) || len(lines) == 0 {
			return failed(err)
		}
		return strings.Join(append([]string{failed(err)}, lines...), "\n")
	}
	took := strconv.FormatFloat(time.Since(start).Seconds(), 'f', 1, 64)
	ok := b.t(lang, "voice.settings.check_ok", map[string]any{"Provider": name, "Model": l.model, "Seconds": took})
	return strings.Join(append([]string{ok}, lines...), "\n")
}

// hasTool reports whether a decoder has a program to decode with.
func hasTool(d interface{ Tool() (string, bool) }) bool {
	_, ok := d.Tool()
	return ok
}

// voiceSaved confirms a typed value and shows the screen again.
func (b *Bot) voiceSaved(ctx context.Context, c *call, _ *fsm.Session) {
	text, kb := b.voiceMenu(ctx, c, "")
	b.reply(ctx, c, b.t(c.lang, "bot.settings.saved")+"\n\n"+text, kb)
}

// registerVoiceStates registers the text inputs of the screen. An address
// or a model typed for a server of the home picks that server.
func (b *Bot) registerVoiceStates() {
	prompt := func(id string) func(context.Context, *call, *fsm.Session) (string, *models.InlineKeyboardMarkup) {
		return func(_ context.Context, c *call, _ *fsm.Session) (string, *models.InlineKeyboardMarkup) {
			return b.t(c.lang, id, map[string]any{"Example": stt.ExampleAudioModel}), keyboard(b.cancelRow(c.lang, cbSet+"cancel"))
		}
	}
	b.registerTextInput(stSettingsVoiceURL, textInput{
		prompt: prompt("voice.settings.prompt_url"),
		apply: func(ctx context.Context, c *call, _ *fsm.Session, text string) error {
			url := strings.TrimRight(strings.TrimSpace(text), "/")
			if url == resetValue {
				url = ""
			}
			return b.updateSettings(ctx, c, func(s *domain.HomeSettings) {
				s.Voice.LocalURL = url
				if url != "" {
					s.Voice.Provider = domain.VoiceLocal
				}
			})
		},
		done: b.voiceSaved,
	})
	b.registerTextInput(stSettingsVoiceModel, textInput{
		prompt: prompt("voice.settings.prompt_model"),
		apply: func(ctx context.Context, c *call, _ *fsm.Session, text string) error {
			return b.updateSettings(ctx, c, func(s *domain.HomeSettings) { s.Voice.LocalModel = modelInput(text) })
		},
		done: b.voiceSaved,
	})
	b.registerTextInput(stSettingsVoiceOllamaModel, textInput{
		prompt: prompt("voice.settings.prompt_ollama_model"),
		apply: func(ctx context.Context, c *call, _ *fsm.Session, text string) error {
			model := modelInput(text)
			return b.updateSettings(ctx, c, func(s *domain.HomeSettings) {
				s.Voice.OllamaModel = model
				if model != "" {
					s.Voice.Provider = domain.VoiceOllama
				}
			})
		},
		done: b.voiceSaved,
	})
}
