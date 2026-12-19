// Package telegram is the Telegram front-end of the home management bot.
//
// It receives updates through long polling (github.com/go-telegram/bot),
// lets the sender in (the first user claims the bot, everybody else needs an
// invitation, users.go) and routes the input:
//
//   - commands are handled outside the dialogue FSM (commands.go);
//   - stateless "global" callbacks (reminder buttons, inverter status,
//     settings menus, language picker) are handled directly (update.go);
//   - everything else is fed to the per-user fsm.Machine whose handlers
//     implement the onboarding wizard (onboarding.go), the inverter
//     discovery / setup steps (discovery.go, shared with /rescan), the
//     settings dialogues (settings.go, inverters.go), meter input
//     (meters.go), bill entry (bills.go, payments.go), the photo cards
//     (photos.go) and the receipt confirmation (ocr.go); reports live in
//     reports.go and the reminder buttons in reminders.go.
//
// Photos are stored as they arrive and read by a background worker
// (photos.go) with the user's photo readers (Ollama, then Gemini).
//
// The Bot also implements domain.Notifier, which the scheduler and the
// inverter monitor use to deliver reminders and alerts. Every user-facing
// string comes from the i18n catalogues (bot.* keys, plus the shared core.*,
// notify.* and inverter.* ids).
package telegram

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"

	"github.com/Octanium91/home-bot-go/internal/assistant"
	"github.com/Octanium91/home-bot-go/internal/buildinfo"
	"github.com/Octanium91/home-bot-go/internal/changelog"
	"github.com/Octanium91/home-bot-go/internal/config"
	"github.com/Octanium91/home-bot-go/internal/domain"
	"github.com/Octanium91/home-bot-go/internal/fsm"
	"github.com/Octanium91/home-bot-go/internal/i18n"
	"github.com/Octanium91/home-bot-go/internal/llm"
	"github.com/Octanium91/home-bot-go/internal/ocr"
	"github.com/Octanium91/home-bot-go/internal/service"
	"github.com/Octanium91/home-bot-go/internal/stt"
)

const (
	// maxMessageLen is the largest text sent in one message. Telegram allows
	// 4096 characters; the margin keeps status blocks with emoji safe.
	maxMessageLen = 4000
	// handlerTimeout bounds the processing of one update. Photos are read in
	// the background, but refreshing several unresponsive inverters
	// (refreshTimeout each) or checking the photo readers takes a while.
	handlerTimeout = 3 * time.Minute
)

// Monitor is the part of the inverter monitor the Telegram layer uses.
// *monitor.Monitor satisfies it; tests substitute a fake.
type Monitor interface {
	// Reload reconciles the running pollers with the inverters table.
	Reload(ctx context.Context) error
	// State returns the current FSM state of an inverter (false when it is
	// not monitored).
	State(inverterID int64) (*domain.InverterState, bool)
	// Refresh forces an immediate read of the inverter.
	Refresh(ctx context.Context, inverterID int64) (*domain.Telemetry, error)
	// BatteryKWh is the usable energy of the battery, learnt from its
	// discharges (false while there are too few of them).
	BatteryKWh(ctx context.Context, inverterID int64) (float64, bool)
}

// ReaderFactory creates the photo readers of a user from the effective
// settings (the user's OCRSettings over the server defaults). Package app
// returns the Ollama and Gemini clients; tests substitute fakes.
type ReaderFactory interface {
	Ollama(url, model string) ocr.Reader
	Gemini(key, model string) ocr.Reader
}

// ChatFactory creates the models of the assistant from the effective
// settings (the photo reader's address or key). Package app returns the
// Ollama and Gemini clients.
type ChatFactory interface {
	OllamaChat(url, model string) llm.Chatter
	GeminiChat(key, model string) llm.Chatter
}

// Deps are the collaborators of the Bot, wired by package app.
type Deps struct {
	Repos      *domain.Repositories
	Translator *i18n.Translator
	Home       *service.Home
	Rent       *service.Rent
	Meters     *service.Meters
	Bills      *service.Bills
	Reports    *service.Reports
	Inverters  *service.Inverters
	Monitor    Monitor
	// Photos stores and reads the photos the user sends; nil turns photos
	// away.
	Photos *service.Photos
	// Readers creates the photo readers; nil means no photo is read
	// (values are typed).
	Readers ReaderFactory
	// Items keeps the lists of the home (lists.go); nil hides them.
	Items *service.Items
	// Assistant answers questions about the home (assistant.go); nil turns
	// the feature off. Chats creates the models it talks to.
	Assistant *assistant.Assistant
	Chats     ChatFactory
	// Changes is the changelog of the bot with the build numbers noted
	// (changes.go); nil hides it.
	Changes *changelog.Book
	// Updates finds the latest release of the bot (updates.go); nil never
	// looks.
	Updates UpdateChecker
	// ServerTime learns Telegram's time from its answers (the Date header),
	// for the pruner and the monitor to check the wall clock against; nil
	// learns nothing.
	ServerTime *domain.ServerTime
	// Settings are the settings of the whole bot (config.Store): changed in
	// /settings → 🛠 System → 🛠 For technicians, which then asks for a Restart; nil hides them.
	Settings Settings
	// CheckDatabase tries a connection string before it is stored
	// (postgres.Check).
	CheckDatabase func(ctx context.Context, dsn string) error
	// SaveToken checks a new Telegram token with Telegram and stores it
	// (/settings → 🛠 System → 🛠 For technicians); it returns the username of the bot, an error
	// wrapping web.ErrTokenUnknown when Telegram does not know the token.
	// nil: the token is not changed here.
	SaveToken func(ctx context.Context, token string) (string, error)
	// Restart starts the bot again with the settings changed; it is called
	// once the update that changed them is handled.
	Restart func()
	// Devices is the channel of the devices (devices.Hub); nil hides 📡
	// Devices.
	Devices DeviceHub
	// Broker sets the devices' MQTT broker: the bundled one or the
	// owner's; nil hides it. The bot restarts with a change.
	Broker BrokerAdmin
	// WiFi finds Wi-Fi devices of their maker's protocol on the home
	// network; nil leaves only the devices of the bot's own protocol.
	WiFi WiFiTools
	// Schedules keeps the schedules of the devices (devices.Schedules);
	// nil hides ⏰ Schedules.
	Schedules DeviceSchedules
	// LastUpdate is the last Telegram update a previous run (or the set-up)
	// handled: polling goes on after it, so none is handled twice.
	LastUpdate int64
	// ServerURL is the Bot API address; "" is Telegram's own. Only a build
	// with the loadtest tag sets it (internal/app).
	ServerURL string
	Logger    *slog.Logger
}

// Settings is the store of the settings of the bot (config.Store).
type Settings interface {
	Get() config.Config
	Update(fn func(*config.Config)) error
}

// validate reports the first missing mandatory dependency.
func (d Deps) validate() error {
	switch {
	case d.Repos == nil || d.Repos.DialogStates == nil:
		return errors.New("telegram: Deps.Repos (with DialogStates) is required")
	case d.Translator == nil:
		return errors.New("telegram: Deps.Translator is required")
	case d.Home == nil, d.Rent == nil, d.Meters == nil, d.Bills == nil, d.Reports == nil, d.Inverters == nil:
		return errors.New("telegram: every service in Deps is required")
	case d.Monitor == nil:
		return errors.New("telegram: Deps.Monitor is required")
	}
	return nil
}

// api is the subset of *bot.Bot this package talks to. Tests substitute an
// in-memory fake so that handlers can be exercised without the network.
type api interface {
	SendMessage(ctx context.Context, params *bot.SendMessageParams) (*models.Message, error)
	SendDocument(ctx context.Context, params *bot.SendDocumentParams) (*models.Message, error)
	EditMessageText(ctx context.Context, params *bot.EditMessageTextParams) (*models.Message, error)
	EditMessageReplyMarkup(ctx context.Context, params *bot.EditMessageReplyMarkupParams) (*models.Message, error)
	DeleteMessage(ctx context.Context, params *bot.DeleteMessageParams) (bool, error)
	AnswerCallbackQuery(ctx context.Context, params *bot.AnswerCallbackQueryParams) (bool, error)
	SendChatAction(ctx context.Context, params *bot.SendChatActionParams) (bool, error)
	SetMyCommands(ctx context.Context, params *bot.SetMyCommandsParams) (bool, error)
	DeleteMyCommands(ctx context.Context, params *bot.DeleteMyCommandsParams) (bool, error)
	GetFile(ctx context.Context, params *bot.GetFileParams) (*models.File, error)
	FileDownloadLink(f *models.File) string
	GetMe(ctx context.Context) (*models.BotFullInfo, error)
	Start(ctx context.Context)
}

// *bot.Bot must keep satisfying the api subset.
var _ api = (*bot.Bot)(nil)

// Bot is the Telegram handler layer. Create it with New; it is safe for
// concurrent use (the update library runs one goroutine per update and the
// FSM serialises work per user).
type Bot struct {
	cfg  *config.Config
	deps Deps
	api  api
	tr   *i18n.Translator
	log  *slog.Logger
	fsm  *fsm.Machine
	http *http.Client

	// scans keeps the latest discovery results per user so that the
	// "pick a device" buttons can refer to them by index.
	scans *scanRegistry
	// buildInfo tells the build that runs (buildinfo.Get; tests swap it).
	buildInfo func() buildinfo.Info
	// link tracks whether Telegram is reachable (link.go).
	link *link
	// pace spaces the notifications out to Telegram's limits (pace.go).
	pace *pacer
	// callbacks routes stateless callback queries by data prefix.
	callbacks *callbackRegistry
	// wizard implements the cold-start onboarding dialogue.
	wizard *wizard
	// inputs holds the prompt / apply pairs of the single-value dialogue
	// steps (settings), keyed by state, so startInput can send the prompt.
	inputs map[fsm.State]textInput
	// photoWake wakes the photo worker up when a photo was queued.
	photoWake chan struct{}
	// release is what the last look for a newer release found, updateNow
	// asks for a look at once (updates.go).
	release   releaseState
	updateNow chan struct{}
	// refused is set once Telegram refused the token; stopRun ends Run.
	refused atomic.Bool
	stopMu  sync.Mutex
	stopRun context.CancelFunc
	// waiting are the progress messages that show a photo in the queue, by
	// photo id (photo_wait.go).
	waitingMu sync.Mutex
	waiting   map[int64]waitingNote
	// userLocks (int64 -> *sync.Mutex) serialises the stateless callbacks
	// that check-then-write on behalf of one user (recordRentPaid, the
	// photo cards). Global
	// callbacks run outside the FSM's per-user lock and the update library
	// runs every update in its own goroutine, so a double tap would
	// otherwise race.
	userLocks sync.Map
	// username is the bot's Telegram username (for invitation links).
	username cachedName
	// lastUpdate is the last update handled; restartWanted asks for
	// Deps.Restart once the update being handled is done.
	lastUpdate    atomic.Int64
	restartWanted atomic.Bool
	// pending are the device actions being filled in (devices.go).
	pending pendingBox
	// wifi are the Wi-Fi devices each person's last search found
	// (wifidevices.go).
	wifi wifiBox
	// now is overridable in tests.
	now func() time.Time
	// runCtx is the context of Run, for the work an update starts and that
	// outlives it (an answer of the assistant); asking counts that work.
	runCtx context.Context
	asking sync.WaitGroup
	// askTurn lets one question to the assistant run at a time; askRate
	// bounds the questions of a person.
	askTurn chan struct{}
	askRate *rateLimit
	// undo keeps the list items deleted lately (lists.go); changes the
	// changes of the lists the assistant's answers made (assistant.go).
	undo    undoBox
	changes changesBox
	// talks is what each person's conversation with the assistant keeps
	// in memory (assistant_talk.go).
	talks talks
	// gpu is held while the home server's model works (a photo read, an
	// answer of the assistant): one at a time on one graphics chip.
	gpu sync.Mutex
	// voiceTurn lets a speech server of the home hear one voice message at
	// a time; voiceDecoder turns a voice message into WAV for the servers
	// that take nothing else (voice.go).
	voiceTurn    sync.Mutex
	voiceDecoder stt.Decoder
	// digests keeps the parts of the day's digests everybody of a home
	// shares (digest.go).
	digests digestCache
}

// lockUser takes the per-user mutex of the stateless handlers and returns
// the function that releases it.
func (b *Bot) lockUser(userID int64) func() {
	l, _ := b.userLocks.LoadOrStore(userID, &sync.Mutex{})
	mu := l.(*sync.Mutex)
	mu.Lock()
	return mu.Unlock
}

// Compile-time check: the bot is the notification channel of the scheduler
// and the inverter monitor.
var _ domain.Notifier = (*Bot)(nil)

// ErrTokenRefused ends Run: Telegram refuses the token (revoked in
// @BotFather), the bot cannot go on with it.
var ErrTokenRefused = errors.New("telegram: Telegram refuses the token")

// New creates the bot client and registers every dialogue handler. It does
// not talk to Telegram yet (see Run), so a network outage at start-up does
// not prevent the rest of the application from coming up.
func New(cfg *config.Config, deps Deps) (*Bot, error) {
	if cfg == nil {
		return nil, errors.New("telegram: nil config")
	}
	if strings.TrimSpace(cfg.TelegramToken) == "" {
		return nil, errors.New("telegram: TELEGRAM_BOT_TOKEN is empty")
	}
	if err := deps.validate(); err != nil {
		return nil, err
	}
	b := newBot(cfg, deps, nil)
	opts := []bot.Option{
		bot.WithInitialOffset(deps.LastUpdate),
		// The library's own client, but for the Date header of the answers.
		bot.WithHTTPClient(time.Minute, &http.Client{
			Timeout:   time.Minute,
			Transport: serverTimeTransport{next: http.DefaultTransport, server: deps.ServerTime},
		}),
		bot.WithSkipGetMe(),
		bot.WithDefaultHandler(b.onUpdate),
		bot.WithAllowedUpdates(bot.AllowedUpdates{"message", "callback_query"}),
		bot.WithErrorsHandler(func(err error) {
			if errors.Is(err, bot.ErrorUnauthorized) {
				b.refuseToken()
				return
			}
			// While Telegram is known to be unreachable every poll fails;
			// the outage itself is logged once by the link watcher.
			if isNetworkError(err) && b.link.offline() {
				b.log.Debug("telegram: update polling error while offline", "err", err)
				return
			}
			b.log.Warn("telegram: update polling error", "err", err)
		}),
	}
	if deps.ServerURL != "" {
		opts = append(opts, bot.WithServerURL(deps.ServerURL))
	}
	tg, err := bot.New(cfg.TelegramToken, opts...)
	if err != nil {
		return nil, fmt.Errorf("telegram: create client: %w", err)
	}
	b.api = tg
	return b, nil
}

// newBot builds the Bot around an api implementation (nil is allowed and
// filled in by New). Tests call it with a fake api.
func newBot(cfg *config.Config, deps Deps, a api) *Bot {
	logger := deps.Logger
	if logger == nil {
		logger = slog.Default()
	}
	b := &Bot{
		cfg:       cfg,
		deps:      deps,
		api:       a,
		tr:        deps.Translator,
		log:       logger.With("component", "telegram"),
		http:      &http.Client{Timeout: 60 * time.Second},
		scans:     newScanRegistry(),
		link:      &link{},
		photoWake: make(chan struct{}, 1),
		updateNow: make(chan struct{}, 1),
		now:       time.Now,
		askTurn:   make(chan struct{}, 1),
		askRate:   newRateLimit(askPerHour, time.Hour),

		voiceDecoder: stt.NewDecoder(),
	}
	if a == nil {
		// Telegram's limits; the tests' fake api has none.
		b.pace = newPacer()
	}
	b.fsm = fsm.New(&dialogStore{repo: deps.Repos.DialogStates})
	b.wizard = &wizard{Bot: b}
	b.buildInfo = buildinfo.Get
	b.callbacks = newCallbackRegistry()
	b.registerCallbacks()
	b.registerStates()
	return b
}

// Run publishes the localized command list, watches the connection to
// Telegram (link.go), reads the queued photos (photos.go) and polls for
// updates until ctx is cancelled. It returns nil on cancellation.
func (b *Bot) Run(ctx context.Context) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	b.stopMu.Lock()
	b.stopRun = cancel
	b.runCtx = ctx
	b.stopMu.Unlock()
	me, err := b.api.GetMe(ctx)
	switch {
	case errors.Is(err, bot.ErrorUnauthorized):
		b.log.Error("telegram: Telegram refuses the token (revoked in @BotFather?): the bot waits for another")
		return ErrTokenRefused
	case err != nil:
		b.log.Warn("telegram: getMe failed (token or network problem?)", "err", err)
	default:
		b.log.Info("telegram: bot identified", "username", me.Username, "id", me.ID)
		b.username.Lock()
		b.username.name = me.Username
		b.username.Unlock()
	}
	b.setCommands(ctx)
	b.refreshChatCommands(ctx)
	b.refreshMenus(ctx)
	b.announceChanges(ctx)
	if has, err := b.deps.Repos.Users.HasSuperuser(ctx); err != nil {
		b.log.Warn("telegram: look for the superuser", "err", err)
	} else if !has {
		b.log.Info("telegram: the bot has no superuser yet: the first Telegram user to write to it becomes the superuser")
	}
	var watcher sync.WaitGroup
	if b.delivery() {
		watcher.Add(1)
		go func() {
			defer watcher.Done()
			b.watchLink(ctx)
		}()
	}
	if b.deps.Photos != nil {
		watcher.Add(1)
		go func() {
			defer watcher.Done()
			b.runPhotos(ctx)
		}()
	}
	if b.lookingForUpdates() {
		watcher.Add(1)
		go func() {
			defer watcher.Done()
			b.runUpdates(ctx)
		}()
	}
	b.log.Info("telegram: polling started")
	b.api.Start(ctx)
	watcher.Wait()
	b.asking.Wait()
	b.log.Info("telegram: polling stopped")
	if b.refused.Load() {
		return ErrTokenRefused
	}
	return nil
}

// refuseToken stops the bot: Telegram refuses its token.
func (b *Bot) refuseToken() {
	if b.refused.Swap(true) {
		return
	}
	b.log.Error("telegram: Telegram refuses the token (revoked in @BotFather?): the bot stops until it gets another")
	b.stopMu.Lock()
	stop := b.stopRun
	b.stopMu.Unlock()
	if stop != nil {
		stop()
	}
}

// LinkState reports whether Telegram answers, and since when it does not
// (for the web panel).
func (b *Bot) LinkState() (online bool, offlineSince time.Time) {
	b.link.mu.Lock()
	defer b.link.mu.Unlock()
	return b.link.offlineID == 0, b.link.offlineSince
}

// Send implements domain.Notifier: plain text with an optional inline
// keyboard. When notifications go through the outbox, one that cannot reach
// Telegram, or that comes while older ones still wait, is kept and delivered
// with the digest once Telegram answers again (link.go); the caller then gets
// nil because the notification is not lost.
func (b *Bot) Send(ctx context.Context, chatID int64, text string, buttons [][]domain.InlineButton) error {
	if chatID == 0 {
		return errors.New("telegram: notifier: chat id is zero")
	}
	if b.delivery() && b.link.holding() {
		return b.keep(ctx, chatID, text, buttons)
	}
	err := b.sendPaced(ctx, chatID, text, buttons)
	if !b.delivery() || err == nil || !isNetworkError(err) {
		return err
	}
	b.linkFailed(ctx, err)
	return b.keep(ctx, chatID, text, buttons)
}

// sendPaced sends a notification when Telegram's limits let it go (pace.go)
// and sends it again after the wait Telegram asks for when it still answers
// 429. A burst may take longer than the caller's deadline, so the wait has
// its own: paceTimeout.
func (b *Bot) sendPaced(ctx context.Context, chatID int64, text string, buttons [][]domain.InlineButton) error {
	pctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), paceTimeout)
	defer cancel()
	pctx = context.WithValue(pctx, pacedKey{}, true)
	for try := 0; ; try++ {
		if b.pace != nil && !b.pace.wait(pctx, chatID) {
			return fmt.Errorf("telegram: no room to send within %v: %w", paceTimeout, pctx.Err())
		}
		err := b.sendText(pctx, chatID, text, keyboardFrom(buttons))
		wait, ok := retryAfter(err)
		if !ok || try >= 3 {
			return err
		}
		b.log.Info("telegram: Telegram asks to slow down, sending again", "chat", chatID, "after", wait)
		t := time.NewTimer(wait)
		select {
		case <-pctx.Done():
			t.Stop()
			return err
		case <-t.C:
		}
	}
}

// --- Telegram API helpers ---------------------------------------------------

// sendText sends text to a chat, splitting it into several messages when it
// exceeds Telegram's limit; the keyboard is attached to the last chunk.
func (b *Bot) sendText(ctx context.Context, chatID int64, text string, kb *models.InlineKeyboardMarkup) error {
	_, err := b.sendTextID(ctx, chatID, text, kb)
	return err
}

// sendTextID is sendText returning the id of the (last) message sent, for
// callers that need to refer to it later.
func (b *Bot) sendTextID(ctx context.Context, chatID int64, text string, kb *models.InlineKeyboardMarkup) (int, error) {
	var markup models.ReplyMarkup
	if kb != nil {
		// A typed nil must not reach the interface: it would serialise as
		// "reply_markup": null.
		markup = kb
	}
	msg, err := b.sendMarkup(ctx, chatID, text, markup)
	if err != nil || msg == nil {
		return 0, err
	}
	return msg.ID, nil
}

// sendMarkup sends text with any reply markup (inline keyboard, reply
// keyboard, keyboard removal) and returns the last message sent, so callers
// that edit the message later (the "scanning…" placeholder) know its id.
// Long texts are split like in sendText.
func (b *Bot) sendMarkup(ctx context.Context, chatID int64, text string, markup models.ReplyMarkup) (*models.Message, error) {
	chunks := splitMessage(text, maxMessageLen)
	var last *models.Message
	for i, chunk := range chunks {
		params := &bot.SendMessageParams{ChatID: chatID, Text: chunk, DisableNotification: domain.Quiet(ctx)}
		if markup != nil && i == len(chunks)-1 {
			params.ReplyMarkup = markup
		}
		b.paceReply(ctx, chatID)
		msg, err := slowDown(ctx, func() (*models.Message, error) { return b.api.SendMessage(ctx, params) })
		if err != nil {
			return nil, fmt.Errorf("telegram: send message to %d: %w", chatID, err)
		}
		last = msg
	}
	return last, nil
}

// sendDocument sends a file made in memory (a record for the installers).
func (b *Bot) sendDocument(ctx context.Context, chatID int64, filename string, data []byte, caption string) error {
	params := &bot.SendDocumentParams{
		ChatID:   chatID,
		Document: &models.InputFileUpload{Filename: filename, Data: bytes.NewReader(data)},
		Caption:  caption,
	}
	b.paceReply(ctx, chatID)
	if _, err := slowDown(ctx, func() (*models.Message, error) { return b.api.SendDocument(ctx, params) }); err != nil {
		return fmt.Errorf("telegram: send document to %d: %w", chatID, err)
	}
	return nil
}

// editText replaces the text (and keyboard) of an earlier bot message. When
// the edit is refused (message too old, unchanged, deleted) the text is sent
// as a new message instead so the user never misses the update. It returns
// the id of the message that now carries the text: messageID itself, or
// the id of the replacement message.
func (b *Bot) editText(ctx context.Context, chatID int64, messageID int, text string, kb *models.InlineKeyboardMarkup) (int, error) {
	if messageID == 0 || utf8.RuneCountInString(text) > maxMessageLen {
		return b.sendTextID(ctx, chatID, text, kb)
	}
	params := &bot.EditMessageTextParams{ChatID: chatID, MessageID: messageID, Text: text}
	if kb != nil {
		params.ReplyMarkup = kb
	}
	b.paceReply(ctx, chatID)
	if _, err := slowDown(ctx, func() (*models.Message, error) { return b.api.EditMessageText(ctx, params) }); err != nil {
		if notModified(err) {
			return messageID, nil
		}
		if _, ok := retryAfter(err); ok {
			// Sending instead would only be refused the same way.
			return messageID, fmt.Errorf("telegram: edit a message in %d: %w", chatID, err)
		}
		b.log.Debug("telegram: edit failed, sending instead", "chat", chatID, "message", messageID, "err", err)
		return b.sendTextID(ctx, chatID, text, kb)
	}
	return messageID, nil
}

// editOnly replaces the text (and keyboard) of an earlier bot message and
// sends nothing when that fails (for messages that only follow up on
// another, like the progress of an album).
func (b *Bot) editOnly(ctx context.Context, chatID int64, messageID int, text string, kb *models.InlineKeyboardMarkup) error {
	if messageID == 0 {
		return errors.New("telegram: no message to edit")
	}
	params := &bot.EditMessageTextParams{ChatID: chatID, MessageID: messageID, Text: text}
	if kb != nil {
		params.ReplyMarkup = kb
	}
	b.paceReply(ctx, chatID)
	if _, err := slowDown(ctx, func() (*models.Message, error) { return b.api.EditMessageText(ctx, params) }); err != nil && !notModified(err) {
		return err
	}
	return nil
}

// pacedKey marks a context whose message has its turn already (sendPaced).
type pacedKey struct{}

// paceReply waits for the turn of a message to chatID, so that replies and
// notifications to a chat share Telegram's limits; a message whose turn is
// not there by the end of ctx goes anyway.
func (b *Bot) paceReply(ctx context.Context, chatID int64) {
	if b.pace == nil || ctx.Value(pacedKey{}) != nil {
		return
	}
	b.pace.wait(ctx, chatID)
}

// maxReplyWait is the longest wait slowDown grants Telegram when it asks
// to slow down (429) a message sent or edited in answer to a person.
const maxReplyWait = 10 * time.Second

// slowDown makes a call to Telegram and, when Telegram answers 429 with a
// short wait, makes it again after that wait, up to twice: a reply is late
// rather than lost.
func slowDown[T any](ctx context.Context, call func() (T, error)) (T, error) {
	for try := 0; ; try++ {
		v, err := call()
		wait, ok := retryAfter(err)
		if !ok || wait > maxReplyWait || try >= 2 {
			return v, err
		}
		t := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			t.Stop()
			return v, err
		case <-t.C:
		}
	}
}

// notModified reports whether Telegram refused an edit because the message
// already reads that way: the edit is done.
func notModified(err error) bool {
	return strings.Contains(err.Error(), "message is not modified")
}

// setKeyboard replaces the inline keyboard of a message; nil removes it.
// Failures are logged only: the keyboard is cosmetic.
func (b *Bot) setKeyboard(ctx context.Context, chatID int64, messageID int, kb *models.InlineKeyboardMarkup) {
	if messageID == 0 {
		return
	}
	if kb == nil {
		kb = &models.InlineKeyboardMarkup{InlineKeyboard: [][]models.InlineKeyboardButton{}}
	}
	if _, err := b.api.EditMessageReplyMarkup(ctx, &bot.EditMessageReplyMarkupParams{
		ChatID: chatID, MessageID: messageID, ReplyMarkup: kb,
	}); err != nil {
		b.log.Debug("telegram: edit keyboard failed", "chat", chatID, "message", messageID, "err", err)
	}
}

// typing shows the "typing…" indicator while a slow operation runs.
func (b *Bot) typing(ctx context.Context, chatID int64) {
	_, _ = b.api.SendChatAction(ctx, &bot.SendChatActionParams{ChatID: chatID, Action: models.ChatActionTyping})
}

// --- i18n shortcuts ----------------------------------------------------------

// t translates id for lang with optional template data.
func (b *Bot) t(lang domain.Language, id string, data ...map[string]any) string {
	return b.tr.T(lang, id, data...)
}

// n translates a plural message.
func (b *Bot) n(lang domain.Language, id string, count int, data ...map[string]any) string {
	return b.tr.N(lang, id, count, data...)
}

// --- keyboards ---------------------------------------------------------------

// btn builds one callback button.
func btn(text, data string) models.InlineKeyboardButton {
	return models.InlineKeyboardButton{Text: text, CallbackData: data}
}

// keyboard builds an inline keyboard from rows of buttons; nil when empty.
func keyboard(rows ...[]models.InlineKeyboardButton) *models.InlineKeyboardMarkup {
	out := make([][]models.InlineKeyboardButton, 0, len(rows))
	for _, r := range rows {
		if len(r) > 0 {
			out = append(out, r)
		}
	}
	if len(out) == 0 {
		return nil
	}
	return &models.InlineKeyboardMarkup{InlineKeyboard: out}
}

// keyboardFrom converts the transport-agnostic buttons of domain.Notifier.
func keyboardFrom(buttons [][]domain.InlineButton) *models.InlineKeyboardMarkup {
	rows := make([][]models.InlineKeyboardButton, 0, len(buttons))
	for _, row := range buttons {
		r := make([]models.InlineKeyboardButton, 0, len(row))
		for _, bt := range row {
			r = append(r, btn(bt.Text, bt.Data))
		}
		rows = append(rows, r)
	}
	return keyboard(rows...)
}

// splitMessage cuts text into chunks of at most limit runes, preferring line
// boundaries so that tables stay readable.
func splitMessage(text string, limit int) []string {
	if utf8.RuneCountInString(text) <= limit {
		return []string{text}
	}
	var chunks []string
	var cur strings.Builder
	curLen := 0
	flush := func() {
		if curLen > 0 {
			chunks = append(chunks, strings.TrimRight(cur.String(), "\n"))
			cur.Reset()
			curLen = 0
		}
	}
	for _, line := range strings.SplitAfter(text, "\n") {
		n := utf8.RuneCountInString(line)
		// A single line longer than the limit is cut by runes.
		for n > limit {
			flush()
			runes := []rune(line)
			chunks = append(chunks, string(runes[:limit]))
			line = string(runes[limit:])
			n = utf8.RuneCountInString(line)
		}
		if curLen+n > limit {
			flush()
		}
		cur.WriteString(line)
		curLen += n
	}
	flush()
	return chunks
}

// --- scan registry -----------------------------------------------------------

// scanEntry is the latest network scan of one user.
type scanEntry struct {
	devices []domain.DiscoveredDevice
	// err is the failure of the last scan (nil when it succeeded).
	err     error
	running bool
	at      time.Time
}

// scanRegistry stores discovery results per user. Results live in memory
// only: after a restart the user is asked to rescan.
type scanRegistry struct {
	mu      sync.Mutex
	entries map[int64]*scanEntry
}

func newScanRegistry() *scanRegistry {
	return &scanRegistry{entries: make(map[int64]*scanEntry)}
}

// begin marks a scan as running; it reports false when one is already running.
func (r *scanRegistry) begin(userID int64) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if e, ok := r.entries[userID]; ok && e.running {
		return false
	}
	r.entries[userID] = &scanEntry{running: true, at: time.Now()}
	return true
}

// finish stores the results (or the failure) of a scan.
func (r *scanRegistry) finish(userID int64, devices []domain.DiscoveredDevice, err error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.entries[userID] = &scanEntry{devices: devices, err: err, at: time.Now()}
}

// get returns the results and whether a scan is still running.
func (r *scanRegistry) get(userID int64) (devices []domain.DiscoveredDevice, running bool) {
	devices, _, running = r.result(userID)
	return devices, running
}

// result returns the devices, the failure of the last scan and whether a
// scan is still running.
func (r *scanRegistry) result(userID int64) (devices []domain.DiscoveredDevice, err error, running bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	e, ok := r.entries[userID]
	if !ok {
		return nil, nil, false
	}
	return e.devices, e.err, e.running
}

// device returns the device at idx of the user's latest scan.
func (r *scanRegistry) device(userID int64, idx int) (domain.DiscoveredDevice, bool) {
	devs, _ := r.get(userID)
	if idx < 0 || idx >= len(devs) {
		return domain.DiscoveredDevice{}, false
	}
	return devs[idx], true
}

// clear forgets the user's results (after /reset).
func (r *scanRegistry) clear(userID int64) {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.entries, userID)
}
