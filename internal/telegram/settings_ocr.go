package telegram

import (
	"context"
	"strings"
	"time"

	"github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"

	"github.com/Octanium91/home-bot-go/internal/domain"
	"github.com/Octanium91/home-bot-go/internal/fsm"
	"github.com/Octanium91/home-bot-go/internal/ocr"
	"github.com/Octanium91/home-bot-go/internal/service"
)

// settings_ocr.go is the "📷 Photos" submenu of /settings → 🤖 AI
// ("set:ocr:<arg>"): who reads the photos of meters and receipts. Ollama
// (the local server, the primary reader) and Gemini (the fallback) are
// switched on and off independently; the Ollama address and model default
// to ollama.DefaultURL / DefaultModel, Gemini needs an API key. The key and
// the address are asked for in 🔑 Keys and servers ("set:prov:key",
// "set:prov:url"; settings.go), which the assistant, the voice and the
// digests share; "set:ocr:key" and "set:ocr:url", their buttons of earlier
// builds, still ask. The key is a secret: the message that carries it is
// deleted as soon as it is read, and it is only ever shown masked.

// readerCheckTimeout bounds the check of one reader.
const readerCheckTimeout = 20 * time.Second

// resetValue typed into an address, model or key prompt restores the
// default (removes the key).
const resetValue = "-"

// ocrSummary names the readers that will read the photos, in order
// ("🏠 Home server → ☁️ Google"), or says that photos are not read.
func (b *Bot) ocrSummary(lang domain.Language, s *domain.HomeSettings) string {
	var names []string
	for _, rc := range b.readerConfigs(s.OCR) {
		if rc.on && rc.ready {
			names = append(names, b.readerName(lang, rc.name))
		}
	}
	if len(names) == 0 {
		return b.t(lang, "bot.settings.ocr.off")
	}
	return strings.Join(names, " → ")
}

// readerState renders whether a reader is on, on but not set up, or off.
func (b *Bot) readerState(lang domain.Language, rc readerConfig) string {
	switch {
	case rc.on && rc.ready:
		return b.t(lang, "bot.settings.ocr.state_on")
	case rc.on:
		return b.t(lang, "bot.settings.ocr.state_unready")
	default:
		return b.t(lang, "bot.settings.ocr.state_off")
	}
}

// maskKey shows the first and the last characters of a key.
func maskKey(key string) string {
	if len(key) <= 8 {
		return "…"
	}
	return key[:4] + "…" + key[len(key)-4:]
}

// ocrMenu renders the photo recognition submenu in words for whoever owns
// the home: the two ways to read photos switched on and off, the Google key
// and the check; the addresses and models are in the advanced menu
// (ocrAdvanced). note (check results, may be empty) goes below the text.
func (b *Bot) ocrMenu(ctx context.Context, c *call, note string) (string, *models.InlineKeyboardMarkup) {
	lang := c.lang
	st, err := b.deps.Home.Settings(ctx, c.home.ID)
	if err != nil {
		return b.t(lang, "core.error_generic"), nil
	}
	cfgs := b.readerConfigs(st.OCR)
	ol, gm := cfgs[0], cfgs[1]
	text := b.t(lang, "bot.settings.ocr.title", map[string]any{
		"OllamaState": b.readerState(lang, ol), "GeminiState": b.readerState(lang, gm),
	})
	if note != "" {
		text += "\n\n" + note
	}
	rows := [][]models.InlineKeyboardButton{
		row(toggleButton(ol.on, b.t(lang, "bot.settings.ocr.btn_home"), cbSet+"ocr:ollama"),
			toggleButton(gm.on, b.t(lang, "bot.settings.ocr.btn_google"), cbSet+"ocr:gemini")),
		row(btn(b.t(lang, "bot.settings.ocr.btn_check"), cbSet+"ocr:check")),
	}
	if n := len(b.receiptTemplates(ctx, c.home.ID)); n > 0 {
		// The PDF receipt layouts the home has learned (settings_receipts.go).
		rows = append(rows, row(btn(b.t(lang, "bot.settings.ocr.btn_templates", map[string]any{"Count": n}), cbSet+"ocr:tpl")))
	}
	rows = append(rows, row(btn(b.t(lang, "bot.settings.ocr.btn_advanced"), cbSet+"ocr:adv")), b.backRow(lang, cbSet+"ai"))
	return text, keyboard(rows...)
}

// ocrAdvanced is the menu for those who set the readers up: the address and
// the model of the home server, the Google model, the key masked.
func (b *Bot) ocrAdvanced(ctx context.Context, c *call) (string, *models.InlineKeyboardMarkup) {
	lang := c.lang
	st, err := b.deps.Home.Settings(ctx, c.home.ID)
	if err != nil {
		return b.t(lang, "core.error_generic"), nil
	}
	cfgs := b.readerConfigs(st.OCR)
	ol, gm := cfgs[0], cfgs[1]
	url := ol.url
	if url == "" {
		url = b.t(lang, "bot.settings.ocr.no_url")
	}
	key := b.t(lang, "bot.settings.ocr.no_key")
	if gm.key != "" {
		key = maskKey(gm.key)
	}
	text := b.t(lang, "bot.settings.ocr.adv_title", map[string]any{
		"URL": url, "OllamaModel": ol.model, "Key": key, "GeminiModel": gm.model,
	})
	return text, keyboard(
		row(btn(b.t(lang, "bot.settings.ocr.btn_ollama_model"), cbSet+"ocr:omodel"),
			btn(b.t(lang, "bot.settings.ocr.btn_gemini_model"), cbSet+"ocr:gmodel")),
		b.backRow(lang, cbSet+"ocr"),
	)
}

// cbOCRSettings handles "set:ocr[:<arg>]". A reader switched on is checked
// right away.
func (b *Bot) cbOCRSettings(ctx context.Context, c *call, arg string) {
	lang := c.lang
	show := func(note string) {
		text, kb := b.ocrMenu(ctx, c, note)
		b.edit(ctx, c, text, kb)
	}
	toggled := func(on bool) {
		if !on {
			b.answer(ctx, c, b.t(lang, "bot.settings.saved"), false)
			show("")
			return
		}
		b.answer(ctx, c, b.t(lang, "bot.settings.ocr.checking"), false)
		b.typing(ctx, c.chatID)
		show(b.checkReaders(ctx, c))
	}
	switch arg {
	case "":
		b.answer(ctx, c, "", false)
		show("")
	case "adv":
		b.answer(ctx, c, "", false)
		text, kb := b.ocrAdvanced(ctx, c)
		b.edit(ctx, c, text, kb)
	case "ollama":
		var on bool
		if err := b.updateSettings(ctx, c, func(s *domain.HomeSettings) {
			s.OCR.OllamaEnabled = !s.OCR.OllamaEnabled
			on = s.OCR.OllamaEnabled
		}); err != nil {
			b.reportError(ctx, c, err)
			return
		}
		toggled(on)
	case "gemini":
		st, err := b.deps.Home.Settings(ctx, c.home.ID)
		if err != nil {
			b.reportError(ctx, c, err)
			return
		}
		if !st.OCR.GeminiEnabled && st.OCR.GeminiKey == "" {
			// Switching Gemini on starts with its key.
			b.startInput(ctx, c, stSettingsGeminiKey, nil)
			return
		}
		var on bool
		if err := b.updateSettings(ctx, c, func(s *domain.HomeSettings) {
			s.OCR.GeminiEnabled = !s.OCR.GeminiEnabled
			on = s.OCR.GeminiEnabled
		}); err != nil {
			b.reportError(ctx, c, err)
			return
		}
		toggled(on)
	case "url":
		b.startInput(ctx, c, stSettingsOllamaURL, nil)
	case "omodel":
		b.startInput(ctx, c, stSettingsOllamaModel, nil)
	case "key":
		b.startInput(ctx, c, stSettingsGeminiKey, nil)
	case "gmodel":
		b.startInput(ctx, c, stSettingsGeminiModel, nil)
	case "check":
		b.answer(ctx, c, b.t(lang, "bot.settings.ocr.checking"), false)
		b.typing(ctx, c.chatID)
		show(b.checkReaders(ctx, c))
	default:
		if !b.cbReceiptTemplates(ctx, c, arg) {
			b.answer(ctx, c, b.t(lang, "core.invalid_choice"), false)
		}
	}
}

// checkReaders asks every reader that is on whether it can work and
// renders one line per reader.
func (b *Bot) checkReaders(ctx context.Context, c *call) string {
	lang := c.lang
	st, err := b.deps.Home.Settings(ctx, c.home.ID)
	if err != nil {
		return b.t(lang, "core.error_generic")
	}
	var lines []string
	for _, rc := range b.readerConfigs(st.OCR) {
		if !rc.on {
			continue
		}
		name := b.readerName(lang, rc.name)
		readers := b.photoReaders(st, []string{rc.name})
		if len(readers) == 0 {
			lines = append(lines, b.t(lang, "bot.settings.ocr.check_unready", map[string]any{"Reader": name}))
			continue
		}
		cctx, cancel := context.WithTimeout(ctx, readerCheckTimeout)
		err := readers[0].Check(cctx)
		cancel()
		if err != nil {
			b.log.Info("telegram: photo reader check failed", "user", c.home.ID, "reader", rc.name, "err", err)
			reason := ocr.Reason(err)
			lines = append(lines, b.t(lang, "bot.settings.ocr.check_failed", map[string]any{
				"Reader": name, "Reason": b.t(lang, "finance.photo_fail."+reason),
			}))
			// What to do about it.
			switch {
			case reason == "auth":
				lines = append(lines, b.t(lang, "bot.settings.ocr.hint_auth"))
			case rc.name == ocr.ReaderOllama && (reason == "unavailable" || reason == "model" || reason == "timeout"):
				lines = append(lines, b.t(lang, "bot.settings.ocr.hint_unavailable"))
			}
			continue
		}
		lines = append(lines, b.t(lang, "bot.settings.ocr.check_ok", map[string]any{"Reader": name, "Model": readers[0].Model()}))
	}
	if len(lines) == 0 {
		return b.t(lang, "bot.settings.ocr.check_none")
	}
	return strings.Join(lines, "\n")
}

// ocrSaved confirms a change and shows the photo recognition menu again,
// with the check of the readers (a key entered is tried at once).
func (b *Bot) ocrSaved(ctx context.Context, c *call, s *fsm.Session) {
	b.typing(ctx, c.chatID)
	if s != nil && s.Bool(keyFromProviders) {
		text, kb := b.provMenu(ctx, c, b.checkReaders(ctx, c))
		b.reply(ctx, c, b.t(c.lang, "bot.settings.saved")+"\n\n"+text, kb)
		return
	}
	text, kb := b.ocrMenu(ctx, c, b.checkReaders(ctx, c))
	b.reply(ctx, c, b.t(c.lang, "bot.settings.saved")+"\n\n"+text, kb)
}

// ocrAdvancedSaved confirms a change of the advanced menu and shows it
// again.
func (b *Bot) ocrAdvancedSaved(ctx context.Context, c *call, s *fsm.Session) {
	if s != nil && s.Bool(keyFromProviders) {
		text, kb := b.provMenu(ctx, c, "")
		b.reply(ctx, c, b.t(c.lang, "bot.settings.saved")+"\n\n"+text, kb)
		return
	}
	text, kb := b.ocrAdvanced(ctx, c)
	b.reply(ctx, c, b.t(c.lang, "bot.settings.saved")+"\n\n"+text, kb)
}

// ocrPrompt builds the prompt of an OCR text input with a Cancel button
// that returns to the menu.
func (b *Bot) ocrPrompt(id string) func(ctx context.Context, c *call, s *fsm.Session) (string, *models.InlineKeyboardMarkup) {
	return func(_ context.Context, c *call, _ *fsm.Session) (string, *models.InlineKeyboardMarkup) {
		return b.t(c.lang, id), keyboard(b.cancelRow(c.lang, cbSet+"cancel"))
	}
}

// deleteMessage removes a message (the one carrying the API key); failures
// are logged only.
func (b *Bot) deleteMessage(ctx context.Context, chatID int64, messageID int) {
	if messageID == 0 {
		return
	}
	if _, err := b.api.DeleteMessage(ctx, &bot.DeleteMessageParams{ChatID: chatID, MessageID: messageID}); err != nil {
		b.log.Warn("telegram: delete message", "chat", chatID, "err", err)
	}
}

// registerOCRStates registers the text inputs of the photo recognition
// menu.
func (b *Bot) registerOCRStates() {
	b.registerTextInput(stSettingsOllamaURL, textInput{
		prompt: b.ocrPrompt("bot.settings.prompt.ollama_url"),
		apply: func(ctx context.Context, c *call, _ *fsm.Session, text string) error {
			url := strings.TrimRight(strings.TrimSpace(text), "/")
			if url == resetValue {
				url = ""
			}
			return b.updateSettings(ctx, c, func(s *domain.HomeSettings) { s.OCR.OllamaURL = url })
		},
		done: b.ocrAdvancedSaved,
	})
	b.registerTextInput(stSettingsOllamaModel, textInput{
		prompt: b.ocrPrompt("bot.settings.prompt.ollama_model"),
		apply: func(ctx context.Context, c *call, _ *fsm.Session, text string) error {
			return b.updateSettings(ctx, c, func(s *domain.HomeSettings) { s.OCR.OllamaModel = modelInput(text) })
		},
		done: b.ocrAdvancedSaved,
	})
	b.registerTextInput(stSettingsGeminiModel, textInput{
		prompt: b.ocrPrompt("bot.settings.prompt.gemini_model"),
		apply: func(ctx context.Context, c *call, _ *fsm.Session, text string) error {
			return b.updateSettings(ctx, c, func(s *domain.HomeSettings) { s.OCR.GeminiModel = modelInput(text) })
		},
		done: b.ocrAdvancedSaved,
	})
	b.registerTextInput(stSettingsGeminiKey, textInput{
		prompt: b.ocrPrompt("bot.settings.prompt.gemini_key"),
		apply: func(ctx context.Context, c *call, _ *fsm.Session, text string) error {
			// The key must not stay in the chat, whether it is valid or not.
			b.deleteMessage(ctx, c.chatID, c.in.messageID)
			key := strings.TrimSpace(text)
			if key == resetValue {
				return b.updateSettings(ctx, c, func(s *domain.HomeSettings) { s.OCR.GeminiKey, s.OCR.GeminiEnabled = "", false })
			}
			if err := service.ValidateOCR(domain.OCRSettings{GeminiKey: key}); err != nil {
				return err
			}
			// Entering a key switches Gemini on.
			return b.updateSettings(ctx, c, func(s *domain.HomeSettings) { s.OCR.GeminiKey, s.OCR.GeminiEnabled = key, true })
		},
		done: b.ocrSaved,
	})
}

// modelInput is a typed model name: trimmed, "-" for the default.
func modelInput(text string) string {
	m := strings.TrimSpace(text)
	if m == resetValue {
		return ""
	}
	return m
}
