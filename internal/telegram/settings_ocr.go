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

// settings_ocr.go is the "Photo recognition" submenu of /settings
// ("set:ocr:<arg>"): who reads the photos of meters and receipts. Ollama
// (the local server, the primary reader) and Gemini (the fallback) are
// switched on and off independently; the Ollama address and model default
// to OLLAMA_URL / OLLAMA_MODEL of the server, Gemini needs an API key. The
// key is a secret: the message that carries it is deleted as soon as it is
// read, and it is only ever shown masked.

// readerCheckTimeout bounds the check of one reader.
const readerCheckTimeout = 20 * time.Second

// resetValue typed into an address, model or key prompt restores the
// default (removes the key).
const resetValue = "-"

// ocrSummary names the readers that will read the photos, in order
// ("Ollama → Gemini"), or says that photos are not read.
func (b *Bot) ocrSummary(lang domain.Language, s *domain.HomeSettings) string {
	var names []string
	for _, rc := range b.readerConfigs(s.OCR) {
		if rc.on && rc.ready {
			names = append(names, readerTitle(rc.name))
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

// ocrMenu renders the photo recognition submenu; note (check results, may
// be empty) goes below the description.
func (b *Bot) ocrMenu(ctx context.Context, c *call, note string) (string, *models.InlineKeyboardMarkup) {
	lang := c.lang
	st, err := b.deps.Home.Settings(ctx, c.user.ID)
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
	text := b.t(lang, "bot.settings.ocr.title", map[string]any{
		"OllamaState": b.readerState(lang, ol), "URL": url, "OllamaModel": ol.model,
		"GeminiState": b.readerState(lang, gm), "Key": key, "GeminiModel": gm.model,
	})
	if note != "" {
		text += "\n\n" + note
	}
	kb := keyboard(
		row(toggleButton(ol.on, "Ollama", cbSet+"ocr:ollama"), toggleButton(gm.on, "Gemini", cbSet+"ocr:gemini")),
		row(btn(b.t(lang, "bot.settings.ocr.btn_url"), cbSet+"ocr:url"), btn(b.t(lang, "bot.settings.ocr.btn_ollama_model"), cbSet+"ocr:omodel")),
		row(btn(b.t(lang, "bot.settings.ocr.btn_key"), cbSet+"ocr:key"), btn(b.t(lang, "bot.settings.ocr.btn_gemini_model"), cbSet+"ocr:gmodel")),
		row(btn(b.t(lang, "bot.settings.ocr.btn_check"), cbSet+"ocr:check")),
		b.backRow(lang, cbSet+"menu"),
	)
	return text, kb
}

// cbOCRSettings handles "set:ocr[:<arg>]".
func (b *Bot) cbOCRSettings(ctx context.Context, c *call, arg string) {
	lang := c.lang
	show := func(note string) {
		text, kb := b.ocrMenu(ctx, c, note)
		b.edit(ctx, c, text, kb)
	}
	switch arg {
	case "":
		b.answer(ctx, c, "", false)
		show("")
	case "ollama":
		if err := b.updateSettings(ctx, c, func(s *domain.HomeSettings) { s.OCR.OllamaEnabled = !s.OCR.OllamaEnabled }); err != nil {
			b.reportError(ctx, c, err)
			return
		}
		b.answer(ctx, c, b.t(lang, "bot.settings.saved"), false)
		show("")
	case "gemini":
		st, err := b.deps.Home.Settings(ctx, c.user.ID)
		if err != nil {
			b.reportError(ctx, c, err)
			return
		}
		if !st.OCR.GeminiEnabled && st.OCR.GeminiKey == "" {
			// Switching Gemini on starts with its key.
			b.startInput(ctx, c, stSettingsGeminiKey, nil)
			return
		}
		if err := b.updateSettings(ctx, c, func(s *domain.HomeSettings) { s.OCR.GeminiEnabled = !s.OCR.GeminiEnabled }); err != nil {
			b.reportError(ctx, c, err)
			return
		}
		b.answer(ctx, c, b.t(lang, "bot.settings.saved"), false)
		show("")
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
		b.answer(ctx, c, b.t(lang, "core.invalid_choice"), false)
	}
}

// checkReaders asks every reader that is on whether it can work and
// renders one line per reader.
func (b *Bot) checkReaders(ctx context.Context, c *call) string {
	lang := c.lang
	st, err := b.deps.Home.Settings(ctx, c.user.ID)
	if err != nil {
		return b.t(lang, "core.error_generic")
	}
	var lines []string
	for _, rc := range b.readerConfigs(st.OCR) {
		if !rc.on {
			continue
		}
		name := readerTitle(rc.name)
		readers := b.photoReaders(st, []string{rc.name})
		if len(readers) == 0 {
			lines = append(lines, b.t(lang, "bot.settings.ocr.check_unready", map[string]any{"Reader": name}))
			continue
		}
		cctx, cancel := context.WithTimeout(ctx, readerCheckTimeout)
		err := readers[0].Check(cctx)
		cancel()
		if err != nil {
			b.log.Info("telegram: photo reader check failed", "user", c.user.ID, "reader", rc.name, "err", err)
			lines = append(lines, b.t(lang, "bot.settings.ocr.check_failed", map[string]any{
				"Reader": name, "Reason": b.t(lang, "finance.photo_fail."+ocr.Reason(err)),
			}))
			continue
		}
		lines = append(lines, b.t(lang, "bot.settings.ocr.check_ok", map[string]any{"Reader": name, "Model": readers[0].Model()}))
	}
	if len(lines) == 0 {
		return b.t(lang, "bot.settings.ocr.check_none")
	}
	return strings.Join(lines, "\n")
}

// ocrSaved confirms a change and shows the photo recognition menu again.
func (b *Bot) ocrSaved(ctx context.Context, c *call, _ *fsm.Session) {
	text, kb := b.ocrMenu(ctx, c, "")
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
		done: b.ocrSaved,
	})
	b.registerTextInput(stSettingsOllamaModel, textInput{
		prompt: b.ocrPrompt("bot.settings.prompt.ollama_model"),
		apply: func(ctx context.Context, c *call, _ *fsm.Session, text string) error {
			return b.updateSettings(ctx, c, func(s *domain.HomeSettings) { s.OCR.OllamaModel = modelInput(text) })
		},
		done: b.ocrSaved,
	})
	b.registerTextInput(stSettingsGeminiModel, textInput{
		prompt: b.ocrPrompt("bot.settings.prompt.gemini_model"),
		apply: func(ctx context.Context, c *call, _ *fsm.Session, text string) error {
			return b.updateSettings(ctx, c, func(s *domain.HomeSettings) { s.OCR.GeminiModel = modelInput(text) })
		},
		done: b.ocrSaved,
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
