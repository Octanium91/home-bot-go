package telegram

import (
	"context"
	"errors"
	"runtime/debug"
	"strings"

	"github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"

	"github.com/Octanium91/home-bot-go/internal/config"
	"github.com/Octanium91/home-bot-go/internal/domain"
	"github.com/Octanium91/home-bot-go/internal/fsm"
	"github.com/Octanium91/home-bot-go/internal/i18n"
	"github.com/Octanium91/home-bot-go/internal/service"
)

// inputKind classifies one incoming update.
type inputKind int

const (
	inputText inputKind = iota
	inputCommand
	inputCallback
	inputPhoto
	// inputVoice is a voice message: it becomes text (voice.go) before it
	// is routed.
	inputVoice
	// inputDocument is a file that is not an image (a devices.json of
	// tinytuya); fileID is its file, docName its name.
	inputDocument
)

// input is the transport-independent view of one update.
type input struct {
	kind      inputKind
	from      *models.User
	chatID    int64
	messageID int
	// text is the message text (or photo caption).
	text string
	// command and args are set for inputCommand ("start", "3").
	command string
	args    string
	// data and callbackID are set for inputCallback.
	data       string
	callbackID string
	// cbText is the text of the message the pressed button belongs to
	// (empty when Telegram reports it as inaccessible).
	cbText string
	// fileID and fileUniqueID identify the largest size of a photo
	// (inputPhoto); groupID is the album it was sent in ("" for none).
	fileID       string
	fileUniqueID string
	groupID      string
	// badImage marks an image file the readers cannot take (HEIC, GIF, ...).
	badImage bool
	// pdf marks a PDF file (inputPhoto: it is stored and read like a photo,
	// documents.go); docSize is its size.
	pdf bool
	// voiceSeconds and voiceMime describe a voice message (inputVoice; its
	// file is fileID).
	voiceSeconds int
	voiceMime    string
	// docName and docSize describe a document (inputDocument).
	docName string
	docSize int64
	// urls are the links of the message itself; forwarded tells that the
	// person forwarded it from another chat; quoted is the message it
	// replies to (nil: none). The assistant takes them (assistant_talk.go).
	urls      []string
	forwarded bool
	quoted    *quotedMessage
}

// quotedMessage is the message another one replies to: the part the person
// picked, or its whole text.
type quotedMessage struct {
	text string
	// own: it is a message of the bot itself; id its id (0 for a message
	// of another chat).
	own  bool
	id   int
	urls []string
}

// readableImages are the image files the readers take besides photos.
var readableImages = map[string]bool{"image/jpeg": true, "image/jpg": true, "image/png": true, "image/webp": true}

// parseUpdate extracts the input from an update; ok is false for update
// types the bot ignores (edits, reactions, non-text messages, ...).
func parseUpdate(upd *models.Update) (in input, ok bool) {
	switch {
	case upd == nil:
		return input{}, false
	case upd.CallbackQuery != nil:
		cq := upd.CallbackQuery
		from := cq.From
		in = input{kind: inputCallback, from: &from, data: cq.Data, callbackID: cq.ID}
		switch cq.Message.Type {
		case models.MaybeInaccessibleMessageTypeMessage:
			if m := cq.Message.Message; m != nil {
				in.chatID = m.Chat.ID
				in.messageID = m.ID
				in.cbText = m.Text
			}
		case models.MaybeInaccessibleMessageTypeInaccessibleMessage:
			if m := cq.Message.InaccessibleMessage; m != nil {
				in.chatID = m.Chat.ID
				in.messageID = m.MessageID
			}
		}
		if in.chatID == 0 {
			// Private chats share the id with the user.
			in.chatID = cq.From.ID
		}
		return in, in.data != ""
	case upd.Message != nil:
		m := upd.Message
		if m.From == nil || m.From.IsBot {
			return input{}, false
		}
		in = input{from: m.From, chatID: m.Chat.ID, messageID: m.ID}
		in.urls, in.forwarded, in.quoted = messageContext(m)
		if len(m.Photo) > 0 {
			in.kind = inputPhoto
			best := largestPhoto(m.Photo)
			in.fileID, in.fileUniqueID = best.FileID, best.FileUniqueID
			in.text, in.groupID = strings.TrimSpace(m.Caption), m.MediaGroupID
			return in, true
		}
		// A screenshot sent as a file is a photo too.
		if d := m.Document; d != nil && strings.HasPrefix(d.MimeType, "image/") {
			in.kind = inputPhoto
			in.fileID, in.fileUniqueID = d.FileID, d.FileUniqueID
			in.text, in.groupID = strings.TrimSpace(m.Caption), m.MediaGroupID
			in.badImage = !readableImages[strings.ToLower(d.MimeType)]
			return in, true
		}
		// A PDF is read as a bill (a bank payment receipt).
		if d := m.Document; d != nil && isPDFDocument(d) {
			in.kind, in.pdf = inputPhoto, true
			in.fileID, in.fileUniqueID = d.FileID, d.FileUniqueID
			in.docName, in.docSize = d.FileName, d.FileSize
			in.text, in.groupID = strings.TrimSpace(m.Caption), m.MediaGroupID
			return in, true
		}
		if d := m.Document; d != nil {
			in.kind = inputDocument
			in.fileID, in.fileUniqueID = d.FileID, d.FileUniqueID
			in.docName, in.docSize = d.FileName, d.FileSize
			in.text = strings.TrimSpace(m.Caption)
			return in, true
		}
		if v := m.Voice; v != nil {
			in.kind = inputVoice
			in.fileID, in.fileUniqueID = v.FileID, v.FileUniqueID
			in.voiceSeconds, in.voiceMime = v.Duration, v.MimeType
			return in, true
		}
		text := strings.TrimSpace(m.Text)
		if text == "" {
			return input{}, false
		}
		if cmd, args, isCmd := parseCommand(text); isCmd {
			in.kind = inputCommand
			in.command = cmd
			in.args = args
			in.text = text
			return in, true
		}
		in.kind = inputText
		in.text = text
		return in, true
	}
	return input{}, false
}

// isPDFDocument reports whether the file is a PDF: by its type, or by its
// name when the sender's app gave it no type of its own.
func isPDFDocument(d *models.Document) bool {
	switch strings.ToLower(d.MimeType) {
	case "application/pdf", "application/x-pdf":
		return true
	case "", "application/octet-stream":
		return strings.HasSuffix(strings.ToLower(d.FileName), ".pdf")
	}
	return false
}

// parseCommand splits "/report@HomeBot 6" into ("report", "6", true).
func parseCommand(text string) (cmd, args string, ok bool) {
	if !strings.HasPrefix(text, "/") || len(text) < 2 {
		return "", "", false
	}
	head, rest, _ := strings.Cut(text[1:], " ")
	head, _, _ = strings.Cut(head, "@")
	head = strings.ToLower(strings.TrimSpace(head))
	if head == "" {
		return "", "", false
	}
	return head, strings.TrimSpace(rest), true
}

// largestPhoto picks the biggest photo size.
func largestPhoto(sizes []models.PhotoSize) models.PhotoSize {
	best := sizes[0]
	for _, s := range sizes[1:] {
		if s.Width*s.Height > best.Width*best.Height {
			best = s
		}
	}
	return best
}

// call is the per-update context handed to command, callback and FSM
// handlers: who acts, whose home it is, the language and the input.
// Handlers reach the Telegram API through the Bot helpers (reply, edit,
// answer, ...) and translate with c.t / c.n or b.t(c.lang, ...).
type call struct {
	// actor is the user the update comes from: their dialogue, chat,
	// language and role. home is the superuser whose home the data belongs
	// to (the actor themselves for the superuser): its id keys the data,
	// its time zone dates it.
	actor  *domain.User
	home   *domain.User
	lang   domain.Language
	chatID int64
	in     input
	// tr backs the t / n shortcuts.
	tr *i18n.Translator
	// answered is set once the callback query was answered.
	answered bool
	// scanDelivered is set by the onb_discovery handler when it consumed the
	// synthetic scan-done event (discovery.go); runScan uses it to detect
	// that the dialogue moved on and the placeholder must be edited directly.
	scanDelivered bool
}

// newCall builds the call for an input of actor in home.
func (b *Bot) newCall(actor, home *domain.User, in input) *call {
	return &call{actor: actor, home: home, lang: actor.Lang(), chatID: in.chatID, in: in, tr: b.tr}
}

// t translates id in the language of the call (nil-safe: returns id when
// the call has no translator, as in unit tests that build a bare call).
func (c *call) t(id string, data ...map[string]any) string {
	if c == nil || c.tr == nil {
		return id
	}
	return c.tr.T(c.lang, id, data...)
}

// n translates a plural message in the language of the call.
func (c *call) n(id string, count int, data ...map[string]any) string {
	if c == nil || c.tr == nil {
		return id
	}
	return c.tr.N(c.lang, id, count, data...)
}

// event converts the input into an fsm.Event (the call itself travels in Raw).
func (c *call) event() fsm.Event {
	ev := fsm.Event{
		ChatID:     c.chatID,
		MessageID:  c.in.messageID,
		CallbackID: c.in.callbackID,
		Text:       c.in.text,
		Raw:        c,
	}
	switch c.in.kind {
	case inputCallback:
		ev.Kind = fsm.EventCallback
		ev.Data = c.in.data
	case inputPhoto:
		ev.Kind = fsm.EventPhoto
		ev.FileID = c.in.fileID
	case inputCommand:
		ev.Kind = fsm.EventCommand
		ev.Text = "/" + c.in.command
	case inputDocument:
		ev.Kind = fsm.EventDocument
		ev.FileID, ev.Text = c.in.fileID, c.in.docName
	default:
		ev.Kind = fsm.EventText
	}
	return ev
}

// callOf extracts the call from an fsm.Event.
func callOf(ev fsm.Event) *call {
	c, _ := ev.Raw.(*call)
	return c
}

// onUpdate is the go-telegram/bot default handler.
func (b *Bot) onUpdate(ctx context.Context, _ *bot.Bot, upd *models.Update) {
	for {
		// Updates are handled concurrently: keep the highest id.
		last := b.lastUpdate.Load()
		if upd.ID <= last || b.lastUpdate.CompareAndSwap(last, upd.ID) {
			break
		}
	}
	b.handleUpdate(ctx, upd)
	if b.restartWanted.Load() && b.deps.Restart != nil {
		b.deps.Restart()
	}
}

// LastUpdate is the last Telegram update the bot handled (Deps.LastUpdate of
// the next run).
func (b *Bot) LastUpdate() int64 {
	if last := b.lastUpdate.Load(); last > b.deps.LastUpdate {
		return last
	}
	return b.deps.LastUpdate
}

// noteOwner keeps the superuser's Telegram id and language with the
// settings of the bot: while the database cannot be reached only they are
// asked for another one (internal/setup).
func (b *Bot) noteOwner(u *domain.User) {
	if b.deps.Settings == nil || u.Role != domain.RoleSuperuser {
		return
	}
	if s := b.deps.Settings.Get(); s.OwnerTelegramID == u.TelegramID && s.OwnerLanguage == string(u.Language) {
		return
	}
	if err := b.deps.Settings.Update(func(c *config.Config) {
		c.OwnerTelegramID, c.OwnerLanguage = u.TelegramID, string(u.Language)
	}); err != nil {
		b.log.Warn("telegram: note the owner in the settings", "err", err)
	}
}

// handleUpdate lets the sender in (Home.Admit: one of the home, the first
// user of the bot, or a newcomer with an invitation link) and routes the
// update; everybody else is told, in English, that the bot is private.
// Panics in handlers are recovered and logged so one bad update cannot kill
// the poller.
func (b *Bot) handleUpdate(ctx context.Context, upd *models.Update) {
	in, ok := parseUpdate(upd)
	if !ok {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, handlerTimeout)
	defer cancel()
	defer func() {
		if r := recover(); r != nil {
			b.log.Error("telegram: handler panicked", "panic", r, "stack", string(debug.Stack()))
		}
	}()

	actor, joined, err := b.deps.Home.Admit(ctx, visitorOf(in), inviteToken(in))
	if err != nil {
		b.refuse(ctx, in, err)
		return
	}
	b.noteOwner(actor)
	home := actor
	if actor.HomeID != 0 {
		if home, err = b.deps.Home.User(ctx, actor.HomeID); err != nil {
			b.refuse(ctx, in, err)
			return
		}
	}
	// What the handlers record is the actor's.
	ctx = domain.WithActor(ctx, actor.ID)
	c := b.newCall(actor, home, in)
	// Every callback query must be answered or the client keeps spinning;
	// handlers answer early (with a toast) and this fallback covers the rest.
	defer b.finishCallback(ctx, c)

	if joined {
		b.welcomeMember(ctx, c)
		return
	}
	b.route(ctx, c)
}

// visitorOf describes the sender of an input for Home.Admit.
func visitorOf(in input) service.Visitor {
	v := service.Visitor{TelegramID: in.from.ID, ChatID: in.chatID, Name: fullName(in.from), Username: in.from.Username}
	if lang, ok := domain.ParseLanguage(in.from.LanguageCode); ok {
		v.Language = lang
	}
	return v
}

// inviteToken is the token of an invitation link ("/start <token>").
func inviteToken(in input) string {
	if in.kind == inputCommand && in.command == cmdStart {
		return strings.TrimSpace(in.args)
	}
	return ""
}

// refuse answers somebody who is not let in. The bot does not know them,
// so it is always in English: the bot is private, or the invitation link
// is not valid.
func (b *Bot) refuse(ctx context.Context, in input, err error) {
	id := "core.not_allowed"
	switch {
	case errors.Is(err, service.ErrInviteInvalid):
		id = "bot.members.invite_invalid"
		b.log.Warn("telegram: invalid invitation link", "telegram_id", in.from.ID)
	case errors.Is(err, service.ErrNoAccess):
		b.log.Warn("telegram: refused a user who is not of the home", "telegram_id", in.from.ID)
	default:
		id = "core.error_generic"
		b.log.Error("telegram: let a user in", "telegram_id", in.from.ID, "err", err)
	}
	// The bot does not know them: their Telegram language, English else.
	lang := domain.LangEN
	if l, ok := domain.ParseLanguage(in.from.LanguageCode); ok {
		lang = l
	}
	text := b.t(lang, id)
	if in.kind == inputCallback {
		// Answer the query or the client keeps the button's spinner running.
		b.answerCallback(ctx, in.callbackID, text, true)
		return
	}
	_ = b.sendText(ctx, in.chatID, text, nil)
}

// route decides who handles the input: commands, global callbacks, the
// onboarding wizard or the dialogue FSM; idle input falls through to the
// idle handlers.
func (b *Bot) route(ctx context.Context, c *call) {
	// A voice message is its words from here on, or nothing.
	if c.in.kind == inputVoice && !b.voiceToText(ctx, c) {
		return
	}
	// The reply-keyboard main menu sends plain text; its labels are
	// commands in disguise and must reach the same handlers.
	if c.in.kind == inputText {
		if cmd, ok := b.menuCommand(c.in.text); ok {
			c.in.kind = inputCommand
			c.in.command = cmd
			c.in.args = ""
		}
	}
	if c.in.kind == inputCommand {
		b.handleCommand(ctx, c)
		return
	}
	if c.in.kind == inputCallback && b.handleGlobalCallback(ctx, c) {
		return
	}
	if c.in.kind == inputPhoto && c.in.badImage {
		b.replyT(ctx, c, "finance.photo_format")
		return
	}
	if c.in.pdf && c.in.docSize > maxOCRPhotoBytes {
		b.replyT(ctx, c, "finance.pdf_too_large")
		return
	}
	if !c.actor.Onboarded {
		sess, err := b.fsm.Current(ctx, c.actor.ID)
		if err != nil {
			b.reportError(ctx, c, err)
			return
		}
		if sess == nil {
			b.startOnboarding(ctx, c)
			return
		}
	}

	handled, err := b.fsm.Dispatch(ctx, c.actor.ID, c.event())
	if err != nil {
		if errors.Is(err, fsm.ErrUnknownState) {
			// Stale state after a deploy: the session was cleared already.
			b.log.Warn("telegram: cleared unknown dialogue state", "user", c.home.ID, "err", err)
			b.reply(ctx, c, b.t(c.lang, "core.cancelled"), nil)
			if c.in.kind == inputPhoto && c.actor.Onboarded {
				b.handlePhoto(ctx, c)
			}
			return
		}
		b.reportError(ctx, c, err)
		return
	}
	if handled {
		return
	}
	if !c.actor.Onboarded {
		b.startOnboarding(ctx, c)
		return
	}
	switch c.in.kind {
	case inputCallback:
		b.answer(ctx, c, b.t(c.lang, "bot.callback_expired"), false)
	case inputPhoto:
		b.handlePhoto(ctx, c)
	case inputDocument:
		// A file outside a dialogue that takes one is not a request.
	default:
		b.fallback(ctx, c)
	}
}

// reply sends text with an optional keyboard to the chat of the call.
func (b *Bot) reply(ctx context.Context, c *call, text string, kb *models.InlineKeyboardMarkup) {
	if err := b.sendText(ctx, c.chatID, text, kb); err != nil {
		b.log.Warn("telegram: reply failed", "chat", c.chatID, "err", err)
	}
}

// replyT sends the translated message id with optional template data.
func (b *Bot) replyT(ctx context.Context, c *call, id string, data ...map[string]any) {
	b.reply(ctx, c, b.t(c.lang, id, data...), nil)
}

// edit replaces the message the callback came from (or sends when the
// input is not a callback).
func (b *Bot) edit(ctx context.Context, c *call, text string, kb *models.InlineKeyboardMarkup) {
	var err error
	if c.in.kind == inputCallback {
		_, err = b.editText(ctx, c.chatID, c.in.messageID, text, kb)
	} else {
		err = b.sendText(ctx, c.chatID, text, kb)
	}
	if err != nil {
		b.log.Warn("telegram: edit failed", "chat", c.chatID, "err", err)
	}
}

// dropKeyboard removes the inline keyboard from the callback's message.
func (b *Bot) dropKeyboard(ctx context.Context, c *call) {
	if c.in.kind == inputCallback {
		b.setKeyboard(ctx, c.chatID, c.in.messageID, nil)
	}
}

// answer answers the callback query of the call once (later calls are no-ops).
func (b *Bot) answer(ctx context.Context, c *call, text string, alert bool) {
	if c.in.kind != inputCallback || c.answered {
		return
	}
	c.answered = true
	b.answerCallback(ctx, c.in.callbackID, text, alert)
}

// finishCallback answers a callback query that no handler answered.
func (b *Bot) finishCallback(ctx context.Context, c *call) {
	b.answer(ctx, c, "", false)
}

// answerCallback answers a callback query by id.
func (b *Bot) answerCallback(ctx context.Context, id, text string, alert bool) {
	if id == "" {
		return
	}
	if _, err := b.api.AnswerCallbackQuery(ctx, &bot.AnswerCallbackQueryParams{
		CallbackQueryID: id, Text: text, ShowAlert: alert,
	}); err != nil {
		b.log.Debug("telegram: answer callback", "err", err)
	}
}

// reportError logs err and tells the user in their language. Validation
// errors from the services are mapped to specific messages.
func (b *Bot) reportError(ctx context.Context, c *call, err error) {
	if err == nil {
		return
	}
	msg := b.errorMessage(c.lang, err)
	if errors.Is(err, domain.ErrValidation) {
		b.log.Debug("telegram: validation error", "user", c.home.ID, "err", err)
	} else {
		b.log.Error("telegram: handler error", "user", c.home.ID, "err", err)
	}
	// One channel: a pop-up for a button, a message for typed input.
	if c.in.kind == inputCallback {
		b.answer(ctx, c, msg, true)
		return
	}
	b.reply(ctx, c, msg, nil)
}

// handleGlobalCallback processes callbacks that do not depend on a dialogue
// state (reminder buttons, alerts, settings menus). It reports whether the
// data was recognised.
func (b *Bot) handleGlobalCallback(ctx context.Context, c *call) bool {
	entry, arg, ok := b.callbacks.lookup(c.in.data)
	if !ok {
		return false
	}
	if !entry.public && !c.actor.Onboarded {
		b.answer(ctx, c, b.t(c.lang, "bot.onb.finish_first"), true)
		return true
	}
	if !c.may(entry.perm) {
		b.deny(ctx, c)
		return true
	}
	entry.fn(ctx, c, arg)
	return true
}

// sendMenu answers free text outside a dialogue with the command overview
