package telegram

import (
	"context"
	"errors"
	"fmt"
	"html"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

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
// reader (gpu). A question may bring the message it replies to, the earlier
// turns of the person's conversation and the links they sent
// (assistant_talk.go). The owner switches it on and picks the model in /settings →
// 🤖 AI → 🤖 Assistant ("set:ast:<arg>").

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
// the assistant; false leaves the text to the usual fallback. A message
// that is only a link, or one forwarded from another chat, is not a
// question yet: it is kept for the person (assistant_talk.go) and the bot
// asks, in Go, what to do with it.
func (b *Bot) askAssistant(ctx context.Context, c *call) bool {
	q := strings.TrimSpace(c.in.text)
	if q == "" || strings.HasPrefix(q, "/") || b.deps.Assistant == nil {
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
	now := b.now()
	first := b.talks.addLinks(c.actor.ID, c.in.urls, now)
	if link, ok := onlyLink(q, c.in.urls); ok {
		b.linkSaved(ctx, c, s, link, first)
		return true
	}
	if !strings.ContainsAny(q, " \t\n") && len(c.in.urls) == 0 && addressLike(q) {
		// An address of the home's network or of a device: never opened,
		// and not worth a question.
		b.reply(ctx, c, b.t(c.lang, "assistant.link_private"), nil)
		return true
	}
	if c.in.forwarded {
		b.talks.forward(c.actor.ID, q, now)
		b.reply(ctx, c, b.t(c.lang, "assistant.forward_saved"), keyboard(row(
			btn(b.t(c.lang, "assistant.btn_summarise"), cbAsk+"sumf"))))
		return true
	}
	if len([]rune(q)) < minQuestionRunes {
		return false
	}
	ask := question{text: q}
	if qm := c.in.quoted; qm != nil {
		b.talks.addLinks(c.actor.ID, qm.urls, now)
		if qm.text != "" {
			ask.quoted = &assistant.Quoted{Text: qm.text, Own: qm.own}
			ask.replyTo = qm.id
		}
		for _, u := range qm.urls {
			ask.links = append(ask.links, assistant.Link{URL: u, Where: assistant.LinkReplied})
		}
	}
	// The links of the message itself come before the ones it replies to.
	var here []assistant.Link
	for _, u := range c.in.urls {
		here = append(here, assistant.Link{URL: u, Where: assistant.LinkHere})
	}
	ask.links = append(here, ask.links...)
	if ask.quoted == nil {
		if text := b.talks.takeForwarded(c.actor.ID, now); text != "" {
			ask.quoted = &assistant.Quoted{Text: text, Forwarded: true}
		}
	}
	b.startQuestion(ctx, c, s, model, ask)
	return true
}

// linkSaved answers a message that is only a link: it is kept, and one
// button asks for its summary. No model is asked.
func (b *Bot) linkSaved(ctx context.Context, c *call, s *domain.HomeSettings, link string, id int) {
	if !b.opensLinks(s) {
		key := "assistant.link_off"
		if c.actor.Role.Configures() {
			key = "assistant.link_off_owner"
		}
		b.reply(ctx, c, b.t(c.lang, key), nil)
		return
	}
	b.reply(ctx, c, b.t(c.lang, "assistant.link_saved", map[string]any{"Host": linkHost(link)}), keyboard(row(
		btn(b.t(c.lang, "assistant.btn_summarise"), cbAsk+"sum:"+strconv.Itoa(id)))))
}

// opensLinks reports whether the assistant of the home may open links.
func (b *Bot) opensLinks(s *domain.HomeSettings) bool {
	return s.Assistant.Links && b.deps.Assistant != nil && b.deps.Assistant.OpensLinks()
}

// question is what a person asks the assistant: the words, the message
// they are about and the links that come with them.
type question struct {
	text   string
	quoted *assistant.Quoted
	// replyTo is the message the question replies to (0: none).
	replyTo int
	// links are the links of the question itself and of the message it
	// replies to; the ones the person sent earlier are added to them.
	links []assistant.Link
}

// startQuestion checks the limits of the person and the home and answers
// the question in the background.
func (b *Bot) startQuestion(ctx context.Context, c *call, s *domain.HomeSettings, model llm.Chatter, ask question) {
	if !b.askRate.allow(c.actor.ID, b.now()) {
		b.reply(ctx, c, b.t(c.lang, "assistant.too_many"), nil)
		return
	}
	if kind := b.aiBlocked(ctx, c.home, s, c.actor.ID, domain.AIAssistant, model.Name()); kind != "" {
		b.reply(ctx, c, b.aiLimitText(c.lang, kind), nil)
		return
	}
	placeholder, err := b.sendTextID(ctx, c.chatID, b.t(c.lang, "assistant.thinking"), nil)
	if err != nil {
		b.log.Warn("telegram: send the assistant placeholder", "chat", c.chatID, "err", err)
		return
	}
	seen := map[string]bool{}
	for _, l := range ask.links {
		seen[l.URL] = true
	}
	for _, u := range b.talks.links(c.actor.ID, b.now()) {
		if !seen[u] {
			ask.links = append(ask.links, assistant.Link{URL: u})
		}
	}
	job := askJob{home: c.home, actor: c.actor, lang: c.lang, chatID: c.chatID, placeholder: placeholder,
		ask: ask, model: model, memory: s.Assistant.MemoryMode(), openLinks: b.opensLinks(s),
		urlContext: s.Assistant.URLContext && model.Name() == ocr.ReaderGemini}
	b.asking.Add(1)
	go func() {
		defer b.asking.Done()
		b.answerQuestion(b.workContext(), job)
	}()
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
	ask         question
	model       llm.Chatter
	// memory is the memory of the home's assistant (domain.AssistantMemory*);
	// openLinks and urlContext what it may do with links.
	memory     string
	openLinks  bool
	urlContext bool
}

// localPageChars bounds the text of a page for a model of the home's
// server: its context is small (8k tokens by default) and holds the
// instructions and the tools too.
const localPageChars = 4000

// history returns what the assistant remembers of the person's
// conversation, and whether the message the question replies to is
// already part of it.
func (b *Bot) history(ctx context.Context, j askJob) ([]assistant.Turn, bool) {
	now := b.now()
	switch j.memory {
	case domain.AssistantMemoryShort:
		return b.talks.history(j.actor.ID, j.ask.replyTo, now)
	case domain.AssistantMemoryLog:
		if b.deps.Repos.AssistantLog == nil {
			return nil, false
		}
		since := now.Add(-logFor)
		if reset := b.talks.since(j.actor.ID, now); reset.After(since) {
			since = reset
		}
		rows, err := b.deps.Repos.AssistantLog.Recent(ctx, j.home.ID, j.actor.ID, since, logTurns)
		if err != nil {
			b.log.Warn("telegram: read the memory of the assistant", "home", j.home.ID, "err", err)
			return nil, false
		}
		turns := make([]assistant.Turn, 0, len(rows))
		for _, r := range rows {
			turns = append(turns, assistant.Turn{Question: r.Question, Answer: r.Answer})
		}
		return turns, false
	}
	return nil, false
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
	req := assistant.Request{Home: j.home, Actor: j.actor, Question: j.ask.text, Model: j.model, Options: askOptions,
		Quoted: j.ask.quoted, Links: j.ask.links, OpenLinks: j.openLinks, URLContext: j.urlContext}
	if j.model.Name() == ocr.ReaderOllama {
		b.gpu.Lock()
		defer b.gpu.Unlock()
		req.PageChars = localPageChars
	}
	// The memory is read when the question's turn comes, so it has the
	// answer of the question before it.
	var known bool
	if req.History, known = b.history(ctx, j); known && req.Quoted != nil && req.Quoted.Own {
		// The answer the person replies to is in the memory already.
		req.Quoted = nil
	}
	stop := b.keepTyping(ctx, j.chatID)
	res := b.deps.Assistant.Ask(ctx, req)
	stop()
	b.log.Info("telegram: assistant answered", "home", j.home.ID, "status", res.Status, "rounds", res.Rounds,
		"tools", len(res.Steps), "pages", len(res.Pages), "memory", len(req.History),
		"tokens", res.Usage.PromptTokens+res.Usage.OutputTokens, "elapsed", res.Duration.Round(time.Millisecond),
		"err", res.Err)
	answered := res.Status == assistant.StatusOK || res.Status == assistant.StatusNoData
	text, html := b.answerText(j, res), false
	if answered {
		text, html = assistantHTML(res.Answer), true
		if notes := b.pageNotes(j.lang, res.Pages); notes != "" && utf8.RuneCountInString(text+notes) < maxMessageLen {
			text += "\n\n" + notes
		}
		if j.memory == domain.AssistantMemoryShort {
			b.talks.remember(j.actor.ID, j.ask.text, res.Answer, j.placeholder, b.now())
		}
	}
	var rows [][]models.InlineKeyboardButton
	if len(res.Changes) > 0 {
		token := b.changes.put(j.home.ID, res.Changes, b.now())
		rows = append(rows, row(btn(b.t(j.lang, "assistant.btn_undo"), cbAsk+"undo:"+token)))
	}
	if answered {
		rows = append(rows, b.answerButtons(j.lang, res.ID, j.memory != domain.AssistantMemoryOff)...)
	}
	var kb *models.InlineKeyboardMarkup
	if len(rows) > 0 {
		kb = keyboard(rows...)
	}
	if err := b.editRich(ctx, j.chatID, j.placeholder, text, html, kb); err != nil {
		b.log.Warn("telegram: deliver the answer of the assistant", "chat", j.chatID, "err", err)
	}
}

// answerButtons are the buttons under an answer: 👍 / 👎 for a logged one
// (id), and "new topic" while the assistant remembers the conversation.
func (b *Bot) answerButtons(lang domain.Language, id int64, remembers bool) [][]models.InlineKeyboardButton {
	var out [][]models.InlineKeyboardButton
	sid := strconv.FormatInt(id, 10)
	if id != 0 {
		out = append(out, row(btn("👍", cbAsk+"fb:"+sid+":1"), btn("👎", cbAsk+"fb:"+sid+":-1")))
	}
	if remembers {
		out = append(out, row(btn(b.t(lang, "assistant.btn_new_topic"), cbAsk+"new:"+sid)))
	}
	return out
}

// pageNotes tells, in the bot's own words, which pages an answer could not
// read and why (Telegram HTML).
func (b *Bot) pageNotes(lang domain.Language, pages []assistant.PageRead) string {
	var lines []string
	for _, p := range pages {
		if p.Issue == "" {
			continue
		}
		key := "assistant.page." + p.Issue
		switch p.Issue {
		case "js", "blocked", "type", "status", "timeout":
		default:
			key = "assistant.page.failed"
		}
		lines = append(lines, html.EscapeString(b.t(lang, key, map[string]any{"Host": linkHost(p.URL)})))
	}
	return strings.Join(lines, "\n")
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

// cbAskButton handles the buttons under an answer: "fb:<id>:<1|-1>",
// "undo:<token>" and "new:<id>" (a new topic), and the ones under a link
// or a forwarded message the bot kept: "sum:<link>" and "sumf".
func (b *Bot) cbAskButton(ctx context.Context, c *call, arg string) {
	parts := strings.Split(arg, ":")
	switch {
	case len(parts) == 2 && parts[0] == "undo":
		b.undoChanges(ctx, c, parts[1])
		return
	case len(parts) == 2 && parts[0] == "new":
		b.newTopic(ctx, c, parts[1])
		return
	case parts[0] == "sum" || parts[0] == "sumf":
		b.summarise(ctx, c, parts)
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

// newTopic forgets the person's conversation so far: the next question
// stands alone. The button goes, the marks of the answer stay.
func (b *Bot) newTopic(ctx context.Context, c *call, sid string) {
	b.talks.reset(c.actor.ID, b.now())
	b.answer(ctx, c, b.t(c.lang, "assistant.new_topic"), false)
	id, _ := strconv.ParseInt(sid, 10, 64)
	var kb *models.InlineKeyboardMarkup
	if rows := b.answerButtons(c.lang, id, false); len(rows) > 0 {
		kb = keyboard(rows...)
	}
	b.setKeyboard(ctx, c.chatID, c.in.messageID, kb)
}

// summarise asks the assistant for the summary of a link the bot kept
// ("sum:<id>") or of the message the person forwarded ("sumf").
func (b *Bot) summarise(ctx context.Context, c *call, parts []string) {
	lang := c.lang
	gone := func() {
		b.answer(ctx, c, b.t(lang, "assistant.kept_gone"), false)
		b.setKeyboard(ctx, c.chatID, c.in.messageID, nil)
	}
	s, err := b.deps.Home.Settings(ctx, c.home.ID)
	if err != nil {
		b.answer(ctx, c, b.t(lang, "core.error_generic"), false)
		return
	}
	model, ok := b.assistantModel(s)
	if !ok || b.deps.Assistant == nil {
		gone()
		return
	}
	var ask question
	if parts[0] == "sumf" {
		text := b.talks.takeForwarded(c.actor.ID, b.now())
		if text == "" {
			gone()
			return
		}
		ask = question{text: b.t(lang, "assistant.ask_summarise_message"), quoted: &assistant.Quoted{Text: text, Forwarded: true}}
	} else {
		id := 0
		if len(parts) == 2 {
			id, _ = strconv.Atoi(parts[1])
		}
		link, ok := b.talks.link(c.actor.ID, id, b.now())
		if !ok || !b.opensLinks(s) {
			gone()
			return
		}
		ask = question{text: b.t(lang, "assistant.ask_summarise_link"), links: []assistant.Link{{URL: link, Where: assistant.LinkHere}}}
	}
	b.answer(ctx, c, "", false)
	b.setKeyboard(ctx, c.chatID, c.in.messageID, nil)
	b.startQuestion(ctx, c, s, model, ask)
}

// --- the settings ------------------------------------------------------------

// assistantSummary is the state of the assistant on its button of
// ⚙️ Settings → 🤖 AI.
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
	links := b.t(lang, "assistant.settings.state_off")
	if a.Links {
		links = b.t(lang, "assistant.settings.state_on")
	}
	sb.WriteString("\n" + b.t(lang, "assistant.settings.extras", map[string]any{
		"Memory": b.t(lang, "assistant.settings.memory."+a.MemoryMode()), "Links": links}))
	if a.Links {
		sb.WriteString("\n\n" + b.t(lang, "assistant.settings.links_note"))
		if a.URLContext && a.Provider != ocr.ReaderOllama {
			sb.WriteString("\n" + b.t(lang, "assistant.settings.url_context_note"))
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
	rows := [][]models.InlineKeyboardButton{
		row(toggleButton(a.Enabled, b.t(lang, "assistant.settings.btn_toggle"), cbSet+"ast:toggle")),
		row(btn(tick(ocr.ReaderGemini)+b.t(lang, "finance.reader.gemini"), cbSet+"ast:gemini"),
			btn(tick(ocr.ReaderOllama)+b.t(lang, "finance.reader.ollama"), cbSet+"ast:ollama")),
		row(btn(b.t(lang, "assistant.settings.btn_model"), cbSet+"ast:model"),
			btn(b.t(lang, "assistant.settings.btn_check"), cbSet+"ast:check")),
		row(btn(b.t(lang, "assistant.settings.btn_memory"), cbSet+"ast:mem"),
			toggleButton(a.Links, b.t(lang, "assistant.settings.btn_links"), cbSet+"ast:links")),
	}
	if a.Links && a.Provider != ocr.ReaderOllama {
		// Google fetching a page is Google's: not for the home server.
		rows = append(rows, row(toggleButton(a.URLContext, b.t(lang, "assistant.settings.btn_url_context"), cbSet+"ast:urlctx")))
	}
	rows = append(rows, b.backRow(lang, cbSet+"ai"))
	return sb.String(), keyboard(rows...)
}

// memoryMenu renders the choice of the assistant's memory.
func (b *Bot) memoryMenu(ctx context.Context, c *call) (string, *models.InlineKeyboardMarkup) {
	lang := c.lang
	s, err := b.deps.Home.Settings(ctx, c.home.ID)
	if err != nil {
		return b.t(lang, "core.error_generic"), nil
	}
	mode := s.Assistant.MemoryMode()
	text := b.t(lang, "assistant.settings.memory_title", map[string]any{
		"ShortTurns": shortTurns, "ShortMinutes": int(shortFor / time.Minute),
		"LogTurns": logTurns, "LogHours": int(logFor / time.Hour),
		"Memory": b.t(lang, "assistant.settings.memory."+mode)})
	var pick []models.InlineKeyboardButton
	for _, m := range domain.AssistantMemories {
		label := b.t(lang, "assistant.settings.btn_memory_"+m)
		if m == mode {
			label = "✓ " + label
		}
		pick = append(pick, btn(label, cbSet+"ast:mem:"+m))
	}
	return text, keyboard(pick, b.backRow(lang, cbSet+"ast"))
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
	case "links", "urlctx":
		if err := b.updateSettings(ctx, c, func(s *domain.HomeSettings) {
			if arg == "links" {
				s.Assistant.Links = !s.Assistant.Links
			} else {
				s.Assistant.URLContext = !s.Assistant.URLContext
			}
		}); err != nil {
			b.reportError(ctx, c, err)
			return
		}
		b.answer(ctx, c, b.t(lang, "bot.settings.saved"), false)
		show("")
	case "mem":
		b.answer(ctx, c, "", false)
		text, kb := b.memoryMenu(ctx, c)
		b.edit(ctx, c, text, kb)
	case "mem:" + domain.AssistantMemoryOff, "mem:" + domain.AssistantMemoryShort, "mem:" + domain.AssistantMemoryLog:
		if err := b.updateSettings(ctx, c, func(s *domain.HomeSettings) {
			s.Assistant.Memory = strings.TrimPrefix(arg, "mem:")
		}); err != nil {
			b.reportError(ctx, c, err)
			return
		}
		b.answer(ctx, c, b.t(lang, "bot.settings.saved"), false)
		text, kb := b.memoryMenu(ctx, c)
		b.edit(ctx, c, text, kb)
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
