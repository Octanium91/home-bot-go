package telegram

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"

	"github.com/Octanium91/home-bot-go/internal/assistant"
	"github.com/Octanium91/home-bot-go/internal/domain"
	"github.com/Octanium91/home-bot-go/internal/fsm"
	"github.com/Octanium91/home-bot-go/internal/llm"
	"github.com/Octanium91/home-bot-go/internal/ocr"
)

// assistant.go puts the assistant (internal/assistant) into the chat: text
// the bot does not understand, from a home whose owner switched the
// assistant on, is a question. The answer runs in the background: a
// "thinking" message comes at once and is replaced by the answer (Telegram
// HTML, tables in monospace) with 👍 / 👎 under it. One question runs at a
// time (askTurn), and the home server's model is shared with the photo
// reader (gpu). The owner switches it on and picks the model in /settings →
// 🧰 More → 🤖 Assistant ("set:ast:<arg>").

const (
	// cbAsk prefixes the buttons under an answer: "ask:fb:<id>:<1|-1>".
	cbAsk = "ask:"
	// askPerHour bounds the questions of one person an hour.
	askPerHour = 30
	// minQuestionRunes: shorter text is not a question ("ok", "?").
	minQuestionRunes = 3
	// typingEvery renews the "typing…" indicator (Telegram shows it 5 s).
	typingEvery = 4 * time.Second
	// statsDays is the span of the numbers of the settings screen.
	statsDays = 30
)

// askOptions are the options of the assistant's requests: little
// randomness, and a thinking model thinks little (the tools reason).
var askOptions = llm.Options{Temperature: 0.2, Thinking: "low"}

// --- the model -----------------------------------------------------------------

// assistantModel returns the model of the home's assistant, false when it
// is off or not set up (no Google key).
func (b *Bot) assistantModel(s *domain.HomeSettings) (llm.Chatter, bool) {
	if b.deps.Assistant == nil || b.deps.Chats == nil || !s.Assistant.Enabled {
		return nil, false
	}
	return b.assistantChatter(s)
}

// assistantChatter builds the model the settings pick, on or off.
func (b *Bot) assistantChatter(s *domain.HomeSettings) (llm.Chatter, bool) {
	if b.deps.Chats == nil {
		return nil, false
	}
	cfgs := b.readerConfigs(s.OCR)
	ol, gm := cfgs[0], cfgs[1]
	model := b.assistantModelName(s)
	if s.Assistant.Provider == ocr.ReaderOllama {
		return b.deps.Chats.OllamaChat(ol.url, model), true
	}
	if gm.key == "" {
		return nil, false
	}
	return b.deps.Chats.GeminiChat(gm.key, model), true
}

// assistantModelName is the model the settings pick: the assistant's own,
// or the photo reader's of the provider.
func (b *Bot) assistantModelName(s *domain.HomeSettings) string {
	if m := strings.TrimSpace(s.Assistant.Model); m != "" {
		return m
	}
	cfgs := b.readerConfigs(s.OCR)
	if s.Assistant.Provider == ocr.ReaderOllama {
		return cfgs[0].model
	}
	return cfgs[1].model
}

// --- a question ----------------------------------------------------------------

// askAssistant answers text the bot does not understand when the home has
// the assistant; false leaves the text to the usual fallback.
func (b *Bot) askAssistant(ctx context.Context, c *call) bool {
	q := strings.TrimSpace(c.in.text)
	if len([]rune(q)) < minQuestionRunes || strings.HasPrefix(q, "/") || b.deps.Assistant == nil {
		return false
	}
	s, err := b.deps.Home.Settings(ctx, c.home.ID)
	if err != nil {
		return false
	}
	model, ok := b.assistantModel(s)
	if !ok {
		return false
	}
	if !b.askRate.allow(c.actor.ID, b.now()) {
		b.reply(ctx, c, b.t(c.lang, "assistant.too_many"), nil)
		return true
	}
	if kind := b.aiBlocked(ctx, c.home, s, c.actor.ID, domain.AIAssistant, model.Name()); kind != "" {
		b.reply(ctx, c, b.aiLimitText(c.lang, kind), nil)
		return true
	}
	placeholder, err := b.sendTextID(ctx, c.chatID, b.t(c.lang, "assistant.thinking"), nil)
	if err != nil {
		b.log.Warn("telegram: send the assistant placeholder", "chat", c.chatID, "err", err)
		return true
	}
	job := askJob{home: c.home, actor: c.actor, lang: c.lang, chatID: c.chatID, placeholder: placeholder,
		question: q, model: model}
	b.asking.Add(1)
	go func() {
		defer b.asking.Done()
		b.answerQuestion(b.workContext(), job)
	}()
	return true
}

// workContext is the context for work that outlives an update: Run's, or
// a background one before Run (tests).
func (b *Bot) workContext() context.Context {
	b.stopMu.Lock()
	defer b.stopMu.Unlock()
	if b.runCtx != nil {
		return b.runCtx
	}
	return context.Background()
}

// askJob is one question in the background.
type askJob struct {
	home, actor *domain.User
	lang        domain.Language
	chatID      int64
	placeholder int
	question    string
	model       llm.Chatter
}

// answerQuestion waits its turn, asks the assistant while the chat shows
// "typing…", and puts the answer in place of the placeholder.
func (b *Bot) answerQuestion(ctx context.Context, j askJob) {
	select {
	case b.askTurn <- struct{}{}:
	default:
		_ = b.editOnly(ctx, j.chatID, j.placeholder, b.t(j.lang, "assistant.queued"), nil)
		select {
		case b.askTurn <- struct{}{}:
		case <-ctx.Done():
			return
		}
	}
	defer func() { <-b.askTurn }()
	if j.model.Name() == ocr.ReaderOllama {
		b.gpu.Lock()
		defer b.gpu.Unlock()
	}
	stop := b.keepTyping(ctx, j.chatID)
	res := b.deps.Assistant.Ask(ctx, assistant.Request{Home: j.home, Actor: j.actor, Question: j.question,
		Model: j.model, Options: askOptions})
	stop()
	b.log.Info("telegram: assistant answered", "home", j.home.ID, "status", res.Status, "rounds", res.Rounds,
		"tools", len(res.Steps), "tokens", res.Usage.PromptTokens+res.Usage.OutputTokens, "elapsed", res.Duration.Round(time.Millisecond),
		"err", res.Err)
	text, html := b.answerText(j, res), false
	if res.Status == assistant.StatusOK || res.Status == assistant.StatusNoData {
		text, html = assistantHTML(res.Answer), true
	}
	var rows [][]models.InlineKeyboardButton
	if len(res.Changes) > 0 {
		token := b.changes.put(j.home.ID, res.Changes, b.now())
		rows = append(rows, row(btn(b.t(j.lang, "assistant.btn_undo"), cbAsk+"undo:"+token)))
	}
	if res.ID != 0 && (res.Status == assistant.StatusOK || res.Status == assistant.StatusNoData) {
		id := strconv.FormatInt(res.ID, 10)
		rows = append(rows, row(btn("👍", cbAsk+"fb:"+id+":1"), btn("👎", cbAsk+"fb:"+id+":-1")))
	}
	var kb *models.InlineKeyboardMarkup
	if len(rows) > 0 {
		kb = keyboard(rows...)
	}
	if err := b.editRich(ctx, j.chatID, j.placeholder, text, html, kb); err != nil {
		b.log.Warn("telegram: deliver the answer of the assistant", "chat", j.chatID, "err", err)
	}
}

// answerText says why there is no answer.
func (b *Bot) answerText(j askJob, res *assistant.Result) string {
	switch {
	case res.Status == assistant.StatusTimeout:
		return b.t(j.lang, "assistant.fail.timeout")
	case res.Status == assistant.StatusNoAnswer:
		return b.t(j.lang, "assistant.fail.no_answer")
	case errors.Is(res.Err, ocr.ErrQuota):
		return b.t(j.lang, "assistant.fail.quota")
	case errors.Is(res.Err, ocr.ErrAuth) && j.actor.Role.Configures():
		return b.t(j.lang, "assistant.fail.auth")
	case errors.Is(res.Err, ocr.ErrUnavailable), errors.Is(res.Err, ocr.ErrModelNotFound):
		return b.t(j.lang, "assistant.fail.unavailable")
	}
	return b.t(j.lang, "assistant.fail.other")
}

// keepTyping shows "typing…" until the returned function is called.
func (b *Bot) keepTyping(ctx context.Context, chatID int64) (stop func()) {
	ctx, cancel := context.WithCancel(ctx)
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		t := time.NewTicker(typingEvery)
		defer t.Stop()
		for {
			b.typing(ctx, chatID)
			select {
			case <-ctx.Done():
				return
			case <-t.C:
			}
		}
	}()
	return func() { cancel(); wg.Wait() }
}

// editRich puts text in place of an earlier message, as Telegram HTML when
// html is set; HTML Telegram refuses goes as plain text, and a message that
// cannot be edited is sent anew.
func (b *Bot) editRich(ctx context.Context, chatID int64, messageID int, text string, html bool, kb *models.InlineKeyboardMarkup) error {
	if !html {
		_, err := b.editText(ctx, chatID, messageID, text, kb)
		return err
	}
	params := &bot.EditMessageTextParams{ChatID: chatID, MessageID: messageID, Text: text, ParseMode: models.ParseModeHTML}
	if kb != nil {
		params.ReplyMarkup = kb
	}
	if _, err := b.api.EditMessageText(ctx, params); err == nil || notModified(err) {
		return nil
	} else {
		b.log.Debug("telegram: the answer as HTML was refused, sending it plain", "err", err)
	}
	_, err := b.editText(ctx, chatID, messageID, stripHTML(text), kb)
	return err
}

// cbAskButton handles the buttons under an answer: "fb:<id>:<1|-1>" and
// "undo:<token>".
func (b *Bot) cbAskButton(ctx context.Context, c *call, arg string) {
	parts := strings.Split(arg, ":")
	if len(parts) == 2 && parts[0] == "undo" {
		b.undoChanges(ctx, c, parts[1])
		return
	}
	if len(parts) != 3 || parts[0] != "fb" || b.deps.Assistant == nil {
		b.answer(ctx, c, b.t(c.lang, "core.invalid_choice"), false)
		return
	}
	id, err1 := strconv.ParseInt(parts[1], 10, 64)
	mark, err2 := strconv.Atoi(parts[2])
	if err1 != nil || err2 != nil || (mark != 1 && mark != -1) {
		b.answer(ctx, c, b.t(c.lang, "core.invalid_choice"), false)
		return
	}
	if err := b.deps.Assistant.Feedback(ctx, c.home.ID, id, mark); err != nil {
		b.log.Warn("telegram: mark an answer", "home", c.home.ID, "id", id, "err", err)
		b.answer(ctx, c, b.t(c.lang, "core.error_generic"), false)
		return
	}
	key := "assistant.thanks_up"
	if mark < 0 {
		key = "assistant.thanks_down"
	}
	b.answer(ctx, c, b.t(c.lang, key), false)
	b.setKeyboard(ctx, c.chatID, c.in.messageID, nil)
}

// --- the settings ------------------------------------------------------------

// assistantSummary is the state of the assistant on the button of the More
// menu.
func (b *Bot) assistantSummary(lang domain.Language, s *domain.HomeSettings) string {
	if !s.Assistant.Enabled {
		return b.t(lang, "assistant.settings.off")
	}
	return b.providerName(lang, s.Assistant.Provider)
}

// providerName names a provider the way people understand.
func (b *Bot) providerName(lang domain.Language, provider string) string {
	if provider == ocr.ReaderOllama {
		return b.t(lang, "finance.reader.ollama")
	}
	return b.t(lang, "finance.reader.gemini")
}

// assistantMenu renders the assistant's settings: on or off, the model, a
// note for Google, the numbers of the last 30 days.
func (b *Bot) assistantMenu(ctx context.Context, c *call, note string) (string, *models.InlineKeyboardMarkup) {
	lang := c.lang
	s, err := b.deps.Home.Settings(ctx, c.home.ID)
	if err != nil {
		return b.t(lang, "core.error_generic"), nil
	}
	a := s.Assistant
	state := b.t(lang, "assistant.settings.state_off")
	if a.Enabled {
		state = b.t(lang, "assistant.settings.state_on")
	}
	model := b.assistantModelName(s)
	var sb strings.Builder
	sb.WriteString(b.t(lang, "assistant.settings.title", map[string]any{
		"State": state, "Provider": b.providerName(lang, a.Provider), "Model": model}))
	if a.Provider != ocr.ReaderOllama {
		sb.WriteString("\n\n")
		if _, ok := b.assistantChatter(s); ok {
			sb.WriteString(b.t(lang, "assistant.settings.google_note"))
		} else {
			sb.WriteString(b.t(lang, "assistant.settings.no_key"))
		}
	}
	if st := b.assistantStats(ctx, c.home.ID); st != nil && st.Questions > 0 {
		failed := st.Questions - st.ByStatus[string(assistant.StatusOK)] - st.ByStatus[string(assistant.StatusNoData)]
		sb.WriteString("\n\n")
		sb.WriteString(b.t(lang, "assistant.settings.stats", map[string]any{
			"Days": statsDays, "Questions": st.Questions, "NoData": st.ByStatus[string(assistant.StatusNoData)],
			"Failed": failed, "Up": st.Up, "Down": st.Down,
			"Seconds": int(st.AvgDuration.Round(time.Second) / time.Second), "Tokens": st.AvgTokens,
		}))
	}
	if note != "" {
		sb.WriteString("\n\n" + note)
	}
	tick := func(p string) string {
		if a.Provider == p {
			return "✓ "
		}
		return ""
	}
	return sb.String(), keyboard(
		row(toggleButton(a.Enabled, b.t(lang, "assistant.settings.btn_toggle"), cbSet+"ast:toggle")),
		row(btn(tick(ocr.ReaderGemini)+b.t(lang, "finance.reader.gemini"), cbSet+"ast:gemini"),
			btn(tick(ocr.ReaderOllama)+b.t(lang, "finance.reader.ollama"), cbSet+"ast:ollama")),
		row(btn(b.t(lang, "assistant.settings.btn_model"), cbSet+"ast:model"),
			btn(b.t(lang, "assistant.settings.btn_check"), cbSet+"ast:check")),
		b.backRow(lang, cbSet+"more"),
	)
}

// assistantStats sums up the home's questions of the last statsDays (nil
// without a log).
func (b *Bot) assistantStats(ctx context.Context, homeID int64) *domain.AssistantStats {
	if b.deps.Repos.AssistantLog == nil {
		return nil
	}
	st, err := b.deps.Repos.AssistantLog.Stats(ctx, homeID, b.now().AddDate(0, 0, -statsDays))
	if err != nil {
		b.log.Warn("telegram: sum up the assistant log", "home", homeID, "err", err)
		return nil
	}
	return st
}

// cbAssistantSettings handles "set:ast[:<arg>]".
func (b *Bot) cbAssistantSettings(ctx context.Context, c *call, arg string) {
	lang := c.lang
	show := func(note string) {
		text, kb := b.assistantMenu(ctx, c, note)
		b.edit(ctx, c, text, kb)
	}
	switch arg {
	case "":
		b.answer(ctx, c, "", false)
		show("")
	case "toggle", "gemini", "ollama":
		if err := b.updateSettings(ctx, c, func(s *domain.HomeSettings) {
			if arg == "toggle" {
				s.Assistant.Enabled = !s.Assistant.Enabled
			} else {
				s.Assistant.Provider, s.Assistant.Model = arg, ""
			}
		}); err != nil {
			b.reportError(ctx, c, err)
			return
		}
		b.answer(ctx, c, b.t(lang, "bot.settings.saved"), false)
		show("")
	case "model":
		b.startInput(ctx, c, stSettingsAssistantModel, nil)
	case "check":
		b.answer(ctx, c, b.t(lang, "bot.settings.ocr.checking"), false)
		b.typing(ctx, c.chatID)
		show(b.checkAssistant(ctx, c))
	default:
		b.answer(ctx, c, b.t(lang, "core.invalid_choice"), false)
	}
}

// checkAssistant asks the model of the assistant one short question.
func (b *Bot) checkAssistant(ctx context.Context, c *call) string {
	lang := c.lang
	s, err := b.deps.Home.Settings(ctx, c.home.ID)
	if err != nil {
		return b.t(lang, "core.error_generic")
	}
	m, ok := b.assistantChatter(s)
	if !ok {
		return b.t(lang, "assistant.settings.no_key")
	}
	cctx, cancel := context.WithTimeout(ctx, readerCheckTimeout*3)
	defer cancel()
	_, err = m.Chat(cctx, []llm.Message{{Role: llm.RoleUser, Content: "Reply with one word: OK"}}, nil, askOptions)
	if err != nil {
		b.log.Info("telegram: assistant check failed", "home", c.home.ID, "provider", m.Name(), "err", err)
		return b.t(lang, "assistant.settings.check_failed", map[string]any{"Reason": b.t(lang, "finance.photo_fail."+ocr.Reason(err))})
	}
	return b.t(lang, "assistant.settings.check_ok", map[string]any{"Model": m.Model()})
}

// registerAssistantStates registers the model input of the settings.
func (b *Bot) registerAssistantStates() {
	b.registerTextInput(stSettingsAssistantModel, textInput{
		prompt: func(_ context.Context, c *call, _ *fsm.Session) (string, *models.InlineKeyboardMarkup) {
			return b.t(c.lang, "assistant.settings.prompt_model"), keyboard(b.cancelRow(c.lang, cbSet+"cancel"))
		},
		apply: func(ctx context.Context, c *call, _ *fsm.Session, text string) error {
			return b.updateSettings(ctx, c, func(s *domain.HomeSettings) { s.Assistant.Model = modelInput(text) })
		},
		done: func(ctx context.Context, c *call, _ *fsm.Session) {
			text, kb := b.assistantMenu(ctx, c, "")
			b.reply(ctx, c, b.t(c.lang, "bot.settings.saved")+"\n\n"+text, kb)
		},
	})
}

// --- a limit per person --------------------------------------------------------

// rateLimit allows n events per span to each key.
type rateLimit struct {
	mu   sync.Mutex
	n    int
	span time.Duration
	seen map[int64][]time.Time
}

func newRateLimit(n int, span time.Duration) *rateLimit {
	return &rateLimit{n: n, span: span, seen: map[int64][]time.Time{}}
}

// allow records an event of key at now unless key had n within the span.
func (r *rateLimit) allow(key int64, now time.Time) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	kept := r.seen[key][:0]
	for _, t := range r.seen[key] {
		if now.Sub(t) < r.span {
			kept = append(kept, t)
		}
	}
	if len(kept) >= r.n {
		r.seen[key] = kept
		return false
	}
	r.seen[key] = append(kept, now)
	return true
}

// String renders the limit for logs.
func (r *rateLimit) String() string { return fmt.Sprintf("%d per %s", r.n, r.span) }

// changesBox keeps the changes of the lists the answers made lately, to
// undo them from the button under an answer.
type changesBox struct {
	mu   sync.Mutex
	sets map[string]changeSet
	next int
}

type changeSet struct {
	home    int64
	changes []assistant.Change
	at      time.Time
}

// put keeps the changes of an answer and returns their token.
func (cb *changesBox) put(home int64, changes []assistant.Change, now time.Time) string {
	cb.mu.Lock()
	defer cb.mu.Unlock()
	if cb.sets == nil {
		cb.sets = map[string]changeSet{}
	}
	for k, s := range cb.sets {
		if now.Sub(s.at) > undoFor {
			delete(cb.sets, k)
		}
	}
	cb.next++
	token := strconv.Itoa(cb.next)
	cb.sets[token] = changeSet{home: home, changes: changes, at: now}
	return token
}

// take returns and forgets the changes of a token of the home.
func (cb *changesBox) take(token string, home int64, now time.Time) ([]assistant.Change, bool) {
	cb.mu.Lock()
	defer cb.mu.Unlock()
	s, ok := cb.sets[token]
	if !ok || s.home != home || now.Sub(s.at) > undoFor {
		return nil, false
	}
	delete(cb.sets, token)
	return s.changes, true
}

// undoChanges takes back what an answer changed in the lists, the last
// change first.
func (b *Bot) undoChanges(ctx context.Context, c *call, token string) {
	lang := c.lang
	changes, ok := b.changes.take(token, c.home.ID, b.now())
	if !ok || b.deps.Items == nil {
		b.answer(ctx, c, b.t(lang, "lists.undo_late"), false)
		b.setKeyboard(ctx, c.chatID, c.in.messageID, nil)
		return
	}
	failed := 0
	for n := len(changes) - 1; n >= 0; n-- {
		ch := changes[n]
		var err error
		switch ch.Kind {
		case assistant.ChangeAdded:
			_, err = b.deps.Items.Delete(ctx, c.home, c.actor, ch.After.ID)
		case assistant.ChangeDeleted:
			err = b.deps.Items.Restore(ctx, ch.Before)
		case assistant.ChangeUpdated:
			err = b.deps.Items.Put(ctx, c.home, c.actor, ch.Before)
		}
		if err != nil {
			failed++
			b.log.Warn("telegram: undo a change of the lists", "home", c.home.ID, "kind", ch.Kind, "err", err)
		}
	}
	b.log.Info("telegram: changes of the lists undone", "home", c.home.ID, "changes", len(changes), "failed", failed)
	key := "assistant.undone"
	if failed > 0 {
		key = "assistant.undone_partly"
	}
	b.answer(ctx, c, b.t(lang, key), false)
	b.setKeyboard(ctx, c.chatID, c.in.messageID, nil)
}
