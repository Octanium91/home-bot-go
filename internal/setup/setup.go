// Package setup asks for the database over Telegram while the bot has none
// that answers but knows its token (the sealed copy in its volume, or the
// environment of an earlier version; a new install is set up in the web
// panel, internal/web). With no connection string stored whoever writes
// first to the bot gives it (or takes the default of docker-compose), like
// the first visitor becomes its superuser afterwards. With a stored one that
// cannot be reached only the owner
// (config.Config.OwnerTelegramID) is asked: told at once, offered another
// connection string, and the stored one is tried again every Retry by
// itself. Nobody else gets an answer then: a database down must not open
// the bot to strangers.
//
// The bot proper (internal/telegram) needs the database for everything, its
// dialogues and the people of the home included, so this is a small
// dialogue of its own, with the same token and the update offset handed
// over in both directions.
package setup

import (
	"context"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"

	"github.com/Octanium91/home-bot-go/internal/config"
	"github.com/Octanium91/home-bot-go/internal/domain"
	"github.com/Octanium91/home-bot-go/internal/i18n"
)

// Callback data of the buttons.
const (
	cbDefault = "setup:default"
	cbRetry   = "setup:retry"
)

// maxErrorLen bounds an error shown in Telegram.
const maxErrorLen = 300

// Params configures one run of the dialogue.
type Params struct {
	Store      *config.Store
	Translator *i18n.Translator
	Logger     *slog.Logger
	// Check tries a connection string (postgres.Check).
	Check func(ctx context.Context, dsn string) error
	// Failure is why the stored database cannot be used; nil when none is
	// stored yet (the first set-up).
	Failure error
	// Retry is how often the stored database is tried again by itself
	// (0: never).
	Retry time.Duration
	// ServerURL is the Bot API address; "" is Telegram's own (only a build
	// with the loadtest tag sets it).
	ServerURL string
}

// api is the part of the Telegram client the dialogue uses.
type api interface {
	SendMessage(ctx context.Context, params *bot.SendMessageParams) (*models.Message, error)
	DeleteMessage(ctx context.Context, params *bot.DeleteMessageParams) (bool, error)
	AnswerCallbackQuery(ctx context.Context, params *bot.AnswerCallbackQueryParams) (bool, error)
}

// Run serves Telegram with token, after the update last (the last one a
// previous bot handled), until a database answers and is stored, or ctx
// ends. It returns the last update it handled, for the bot to go on after.
func Run(ctx context.Context, token string, last int64, p Params) (int64, error) {
	d := newDialog(p, last)
	opts := []bot.Option{
		bot.WithSkipGetMe(),
		bot.WithInitialOffset(last),
		bot.WithNotAsyncHandlers(),
		bot.WithAllowedUpdates(bot.AllowedUpdates{"message", "callback_query"}),
		bot.WithDefaultHandler(func(ctx context.Context, _ *bot.Bot, upd *models.Update) { d.handle(ctx, upd) }),
		bot.WithErrorsHandler(func(err error) { d.log.Debug("setup: update polling error", "err", err) }),
	}
	if p.ServerURL != "" {
		opts = append(opts, bot.WithServerURL(p.ServerURL))
	}
	tg, err := bot.New(token, opts...)
	if err != nil {
		return last, err
	}
	d.api = tg

	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	stopped := make(chan struct{})
	go func() {
		tg.Start(runCtx)
		close(stopped)
	}()
	if p.Failure != nil {
		d.log.Warn("setup: the database cannot be reached, asking the owner over Telegram", "err", p.Failure)
		d.tellOwner(runCtx)
		if p.Retry > 0 {
			go d.retry(runCtx)
		}
	} else {
		d.log.Info("setup: no database yet, waiting for its connection string over Telegram")
	}
	select {
	case <-ctx.Done():
	case <-d.done:
	}
	cancel()
	<-stopped
	return d.lastUpdate(), ctx.Err()
}

// dialog is the conversation. Telegram updates come one at a time
// (WithNotAsyncHandlers); mu guards what retry shares with them.
type dialog struct {
	p   Params
	log *slog.Logger
	api api

	done chan struct{}
	once sync.Once

	mu   sync.Mutex
	last int64
}

func newDialog(p Params, last int64) *dialog {
	logger := p.Logger
	if logger == nil {
		logger = slog.Default()
	}
	return &dialog{p: p, log: logger.With("component", "setup"), done: make(chan struct{}), last: last}
}

func (d *dialog) lastUpdate() int64 {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.last
}

func (d *dialog) finish() { d.once.Do(func() { close(d.done) }) }

func (d *dialog) finished() bool {
	select {
	case <-d.done:
		return true
	default:
		return false
	}
}

// owner is the Telegram user asked while a stored database is down (0: not
// known, or the first set-up: anybody).
func (d *dialog) owner() (int64, domain.Language) {
	if d.p.Failure == nil {
		return 0, ""
	}
	c := d.p.Store.Get()
	lang := domain.Language(c.OwnerLanguage)
	if !lang.Valid() {
		lang = domain.DefaultLanguage
	}
	return c.OwnerTelegramID, lang
}

// handle answers one update.
func (d *dialog) handle(ctx context.Context, upd *models.Update) {
	d.mu.Lock()
	if upd.ID > d.last {
		d.last = upd.ID
	}
	d.mu.Unlock()

	var (
		from          *models.User
		chat          models.Chat
		text          string
		msgID         int
		callID, data  string
		haveChat, cb  bool
		privateChat   bool
		ownerID, olng = d.owner()
	)
	switch {
	case upd.Message != nil:
		from, chat, haveChat = upd.Message.From, upd.Message.Chat, true
		text, msgID = upd.Message.Text, upd.Message.ID
	case upd.CallbackQuery != nil:
		q := upd.CallbackQuery
		from, callID, data, cb = &q.From, q.ID, q.Data, true
		if q.Message.Message != nil {
			chat, haveChat = q.Message.Message.Chat, true
		}
	default:
		return
	}
	privateChat = haveChat && chat.Type == models.ChatTypePrivate
	if from == nil || !privateChat || d.finished() {
		return
	}
	if d.p.Failure != nil && (ownerID == 0 || from.ID != ownerID) {
		d.log.Info("setup: not the owner, not answered while the database is down", "telegram_id", from.ID)
		return
	}
	lang := olng
	if l, ok := domain.ParseLanguage(from.LanguageCode); ok && lang == "" {
		lang = l
	}
	if lang == "" {
		lang = domain.DefaultLanguage
	}
	if cb {
		if _, err := d.api.AnswerCallbackQuery(ctx, &bot.AnswerCallbackQueryParams{CallbackQueryID: callID}); err != nil {
			d.log.Debug("setup: answer callback", "err", err)
		}
	}
	switch {
	case data == cbDefault:
		d.try(ctx, chat.ID, lang, config.DefaultDatabaseURL)
	case data == cbRetry && d.p.Failure != nil:
		d.try(ctx, chat.ID, lang, d.p.Store.Get().DatabaseURL)
	case !cb && looksLikeDSN(text):
		// It carries the password: gone from the chat at once.
		if _, err := d.api.DeleteMessage(ctx, &bot.DeleteMessageParams{ChatID: chat.ID, MessageID: msgID}); err != nil {
			d.log.Warn("setup: delete the message with the connection string", "err", err)
		}
		d.try(ctx, chat.ID, lang, strings.TrimSpace(text))
	default:
		d.prompt(ctx, chat.ID, lang)
	}
}

// looksLikeDSN tells a connection string from anything else typed: a URL
// (postgres://…) or libpq key=value pairs (host=… dbname=…).
func looksLikeDSN(text string) bool {
	text = strings.TrimSpace(text)
	return !strings.HasPrefix(text, "/") && (strings.Contains(text, "://") || strings.Contains(text, "="))
}

// try connects to dsn and, when it answers, stores it and ends the dialogue.
func (d *dialog) try(ctx context.Context, chatID int64, lang domain.Language, dsn string) {
	name := describe(dsn)
	if name == "" {
		d.send(ctx, chatID, d.t(lang, "bot.setup.bad_url"), nil)
		d.prompt(ctx, chatID, lang)
		return
	}
	d.send(ctx, chatID, d.t(lang, "bot.setup.checking", map[string]any{"Name": name}), nil)
	if err := d.p.Check(ctx, dsn); err != nil {
		d.log.Info("setup: the database does not answer", "database", name, "err", scrub(err, dsn))
		d.send(ctx, chatID, d.t(lang, "bot.setup.failed", map[string]any{"Name": name, "Error": scrub(err, dsn)}), nil)
		d.prompt(ctx, chatID, lang)
		return
	}
	if err := d.p.Store.Update(func(c *config.Config) { c.DatabaseURL = dsn }); err != nil {
		d.log.Error("setup: store the connection string", "err", err)
		d.send(ctx, chatID, d.t(lang, "bot.setup.save_failed", map[string]any{"Error": err.Error()}), nil)
		return
	}
	d.log.Info("setup: the database answers, stored", "database", name)
	if d.p.Failure == nil {
		// The bot proper takes over at the next message: /start.
		d.send(ctx, chatID, d.t(lang, "bot.setup.connected_first", map[string]any{"Name": name}), &models.ReplyKeyboardMarkup{
			Keyboard:        [][]models.KeyboardButton{{{Text: "/start"}}},
			ResizeKeyboard:  true,
			OneTimeKeyboard: true,
		})
	} else {
		d.send(ctx, chatID, d.t(lang, "bot.setup.connected", map[string]any{"Name": name}), nil)
	}
	d.finish()
}

// prompt asks for the connection string.
func (d *dialog) prompt(ctx context.Context, chatID int64, lang domain.Language) {
	var rows [][]models.InlineKeyboardButton
	text := d.t(lang, "bot.setup.db_prompt")
	if d.p.Failure != nil {
		stored := d.p.Store.Get().DatabaseURL
		text = d.t(lang, "bot.setup.db_unreachable", map[string]any{
			"Name": describe(stored), "Error": scrub(d.p.Failure, stored),
		})
		rows = append(rows, []models.InlineKeyboardButton{{Text: d.t(lang, "bot.setup.btn_retry"), CallbackData: cbRetry}})
	}
	rows = append(rows, []models.InlineKeyboardButton{{
		Text:         d.t(lang, "bot.setup.btn_default"),
		CallbackData: cbDefault,
	}})
	d.send(ctx, chatID, text, &models.InlineKeyboardMarkup{InlineKeyboard: rows})
}

// tellOwner tells the owner that the stored database cannot be reached.
func (d *dialog) tellOwner(ctx context.Context) {
	if id, lang := d.owner(); id != 0 {
		d.prompt(ctx, id, lang)
	}
}

// retry tries the stored database every Retry until it answers.
func (d *dialog) retry(ctx context.Context) {
	ticker := time.NewTicker(d.p.Retry)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-d.done:
			return
		case <-ticker.C:
		}
		dsn := d.p.Store.Get().DatabaseURL
		if err := d.p.Check(ctx, dsn); err != nil {
			d.log.Debug("setup: the database still does not answer", "err", scrub(err, dsn))
			continue
		}
		d.log.Info("setup: the database answers again", "database", describe(dsn))
		if id, lang := d.owner(); id != 0 {
			d.send(ctx, id, d.t(lang, "bot.setup.connected", map[string]any{"Name": describe(dsn)}), nil)
		}
		d.finish()
		return
	}
}

func (d *dialog) send(ctx context.Context, chatID int64, text string, markup models.ReplyMarkup) {
	params := &bot.SendMessageParams{ChatID: chatID, Text: text}
	if markup != nil {
		params.ReplyMarkup = markup
	}
	if _, err := d.api.SendMessage(ctx, params); err != nil {
		d.log.Warn("setup: send", "chat", chatID, "err", err)
	}
}

func (d *dialog) t(lang domain.Language, id string, data ...map[string]any) string {
	return d.p.Translator.T(lang, id, data...)
}

// describe names a connection string for people (user@host:port/db) or
// says nothing when it is not one.
func describe(dsn string) string {
	if name := config.DatabaseName(dsn); name != "" {
		return name
	}
	if strings.Contains(dsn, "=") && !strings.Contains(dsn, "://") {
		// key=value pairs: their host and database.
		var host, db string
		for _, kv := range strings.Fields(dsn) {
			k, v, _ := strings.Cut(kv, "=")
			switch k {
			case "host":
				host = v
			case "dbname":
				db = v
			}
		}
		if host != "" || db != "" {
			return host + "/" + db
		}
	}
	return ""
}

// scrub turns err into text for Telegram and the log: the password of dsn
// never shows, and it is cut to maxErrorLen.
func scrub(err error, dsn string) string {
	if err == nil {
		return ""
	}
	return config.HidePassword(err.Error(), dsn, maxErrorLen)
}
