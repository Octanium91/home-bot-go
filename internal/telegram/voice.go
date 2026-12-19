package telegram

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"time"

	"github.com/Octanium91/home-bot-go/internal/aiusage"
	"github.com/Octanium91/home-bot-go/internal/domain"
	"github.com/Octanium91/home-bot-go/internal/llm"
	"github.com/Octanium91/home-bot-go/internal/ocr"
)

// voice.go turns a voice message into text before it is routed, so that
// whatever takes text takes the voice too: a question to the assistant, the
// amount a dialogue asks for, a list to change. Google's model (Gemini)
// listens, with the key of the photo reader, while the home's assistant is
// on; the bot quotes what it heard ("🎤 …") as a reply to the voice.

const (
	// maxVoiceSeconds bounds a voice message listened to.
	maxVoiceSeconds = 90
	// voiceTimeout bounds the download and the transcription.
	voiceTimeout = time.Minute
)

// voiceToText replaces the voice of the call with its words; false when the
// voice is not understood (the person was told why).
func (b *Bot) voiceToText(ctx context.Context, c *call) bool {
	lang := c.lang
	s, err := b.deps.Home.Settings(ctx, c.home.ID)
	if err != nil {
		b.reportError(ctx, c, err)
		return false
	}
	listener, ok := b.voiceListener(s)
	if !ok {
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
	vctx, cancel := context.WithTimeout(ctx, voiceTimeout)
	defer cancel()
	start := b.now()
	audio, err := b.downloadPhoto(vctx, c.in.fileID)
	var (
		text  string
		usage llm.Usage
	)
	if err == nil {
		text, usage, err = listener.Transcribe(vctx, audio, c.in.voiceMime, voiceLanguages(c.lang))
	}
	b.logVoice(ctx, c, listener, start, text, usage, err)
	switch {
	case err != nil:
		b.log.Warn("telegram: transcribe a voice message", "user", c.actor.ID, "err", err)
		key := "voice.failed"
		if errors.Is(err, ocr.ErrQuota) {
			key = "assistant.fail.quota"
		}
		b.reply(ctx, c, b.t(lang, key), nil)
		return false
	case strings.TrimSpace(text) == "":
		b.reply(ctx, c, b.t(lang, "voice.empty"), nil)
		return false
	}
	text = strings.TrimSpace(text)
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

// voiceLanguages names the languages a person of the home most likely
// speaks: theirs first, then the other one of the home's region.
func voiceLanguages(lang domain.Language) string {
	switch lang {
	case domain.LangRU:
		return "Russian or Ukrainian"
	case domain.LangEN:
		return "English, Ukrainian or Russian"
	}
	return "Ukrainian or Russian"
}

// voiceListener is Google's model of the home, while its assistant is on
// and it has a key.
func (b *Bot) voiceListener(s *domain.HomeSettings) (llm.Transcriber, bool) {
	if b.deps.Assistant == nil || b.deps.Chats == nil || !s.Assistant.Enabled {
		return nil, false
	}
	gm := b.readerConfigs(s.OCR)[1]
	if gm.key == "" {
		return nil, false
	}
	model := gm.model
	if s.Assistant.Provider == ocr.ReaderGemini && strings.TrimSpace(s.Assistant.Model) != "" {
		model = strings.TrimSpace(s.Assistant.Model)
	}
	t, ok := b.deps.Chats.GeminiChat(gm.key, model).(llm.Transcriber)
	return t, ok
}

// logVoice writes the transcription to the assistant's log.
func (b *Bot) logVoice(ctx context.Context, c *call, listener llm.Transcriber, start time.Time, text string, usage llm.Usage, err error) {
	ledger := domain.AIUsage{HomeID: c.home.ID, ActorID: c.actor.ID, Day: aiusage.Local(start, c.home.Location()), Feature: domain.AIVoice,
		Provider: ocr.ReaderGemini, PromptTokens: int64(usage.PromptTokens), OutputTokens: int64(usage.OutputTokens)}
	if m, ok := listener.(interface{ Model() string }); ok {
		ledger.Model = m.Model()
	}
	if err != nil {
		ledger.Failed = 1
	}
	aiusage.Record(ctx, b.deps.Repos.AIUsage, b.log, ledger)
	if b.deps.Repos.AssistantLog == nil {
		return
	}
	q := &domain.AssistantRequest{
		UserID: c.home.ID, ActorID: c.actor.ID, Role: c.actor.Role, Language: c.lang, AskedAt: start,
		Question: "[voice] " + strconv.Itoa(c.in.voiceSeconds) + " s", Answer: text, Status: "ok", Provider: ocr.ReaderGemini,
		Rounds: 1, PromptTokens: usage.PromptTokens, OutputTokens: usage.OutputTokens, Duration: b.now().Sub(start),
	}
	if m, ok := listener.(interface{ Model() string }); ok {
		q.Model = m.Model()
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
