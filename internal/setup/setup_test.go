package setup

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"

	"github.com/Octanium91/home-bot-go/internal/config"
	"github.com/Octanium91/home-bot-go/internal/domain"
	"github.com/Octanium91/home-bot-go/internal/i18n"
)

type sent struct {
	chat   int64
	text   string
	markup models.ReplyMarkup
}

type fakeAPI struct {
	mu      sync.Mutex
	sent    []sent
	deleted []int
	answers int
}

func (f *fakeAPI) SendMessage(_ context.Context, p *bot.SendMessageParams) (*models.Message, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.sent = append(f.sent, sent{chat: p.ChatID.(int64), text: p.Text, markup: p.ReplyMarkup})
	return &models.Message{ID: len(f.sent)}, nil
}

func (f *fakeAPI) DeleteMessage(_ context.Context, p *bot.DeleteMessageParams) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.deleted = append(f.deleted, p.MessageID)
	return true, nil
}

func (f *fakeAPI) AnswerCallbackQuery(context.Context, *bot.AnswerCallbackQueryParams) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.answers++
	return true, nil
}

func (f *fakeAPI) last(t *testing.T) sent {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.sent) == 0 {
		t.Fatal("nothing sent")
	}
	return f.sent[len(f.sent)-1]
}

func (f *fakeAPI) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.sent)
}

// checker answers for the connection strings it knows.
type checker struct {
	mu    sync.Mutex
	ok    map[string]bool
	tried []string
}

func (c *checker) check(_ context.Context, dsn string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.tried = append(c.tried, dsn)
	if c.ok[dsn] {
		return nil
	}
	return errors.New(`failed to connect to "user=homebot": password authentication failed (pw was s3cret)`)
}

func newTestDialog(t *testing.T, failure error, owner int64) (*dialog, *fakeAPI, *checker, *config.Store) {
	t.Helper()
	tr, err := i18n.New()
	if err != nil {
		t.Fatal(err)
	}
	store, err := config.Open(filepath.Join(t.TempDir(), "settings.json"))
	if err != nil {
		t.Fatal(err)
	}
	if failure != nil {
		if err := store.Update(func(c *config.Config) {
			c.DatabaseURL = "postgres://homebot:s3cret@10.0.0.9:5432/homebot"
			c.OwnerTelegramID, c.OwnerLanguage = owner, "ru"
		}); err != nil {
			t.Fatal(err)
		}
	}
	chk := &checker{ok: map[string]bool{}}
	d := newDialog(Params{Store: store, Translator: tr, Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
		Check: chk.check, Failure: failure}, 7)
	api := &fakeAPI{}
	d.api = api
	return d, api, chk, store
}

var nextUpdate int64 = 100

func message(from int64, chatType models.ChatType, text string) *models.Update {
	nextUpdate++
	return &models.Update{ID: nextUpdate, Message: &models.Message{
		ID: int(nextUpdate), From: &models.User{ID: from, LanguageCode: "en"},
		Chat: models.Chat{ID: from, Type: chatType}, Text: text,
	}}
}

func press(from int64, data string) *models.Update {
	nextUpdate++
	return &models.Update{ID: nextUpdate, CallbackQuery: &models.CallbackQuery{
		ID: "cb", From: models.User{ID: from, LanguageCode: "en"}, Data: data,
		Message: models.MaybeInaccessibleMessage{Type: models.MaybeInaccessibleMessageTypeMessage,
			Message: &models.Message{ID: 1, Chat: models.Chat{ID: from, Type: models.ChatTypePrivate}}},
	}}
}

func buttons(m models.ReplyMarkup) []string {
	kb, ok := m.(*models.InlineKeyboardMarkup)
	if !ok {
		return nil
	}
	var out []string
	for _, row := range kb.InlineKeyboard {
		for _, b := range row {
			out = append(out, b.CallbackData)
		}
	}
	return out
}

// TestFirstSetUp: whoever writes first is asked for the database; a string
// that does not connect asks again, the default of docker-compose that does
// is stored, and the bot proper takes over with /start.
func TestFirstSetUp(t *testing.T) {
	d, api, chk, store := newTestDialog(t, nil, 0)
	ctx := context.Background()

	d.handle(ctx, message(5, models.ChatTypeGroup, "/start"))
	if api.count() != 0 {
		t.Fatal("a group is answered")
	}
	d.handle(ctx, message(5, models.ChatTypePrivate, "/start"))
	prompt := api.last(t)
	if !strings.Contains(prompt.text, "Before we start: where to keep the data") || strings.Contains(prompt.text, ":homebot@") {
		t.Fatalf("prompt = %q", prompt.text)
	}
	if got := buttons(prompt.markup); len(got) != 1 || got[0] != cbDefault {
		t.Fatalf("prompt buttons = %v", got)
	}

	typed := message(5, models.ChatTypePrivate, " postgres://homebot:s3cret@nowhere:5432/homebot ")
	d.handle(ctx, typed)
	if len(api.deleted) != 1 || api.deleted[0] != typed.Message.ID {
		t.Errorf("the message with the password is kept: %v", api.deleted)
	}
	failed := api.sent[len(api.sent)-2]
	if !strings.Contains(failed.text, "homebot@nowhere:5432/homebot does not answer") || strings.Contains(failed.text, "s3cret") {
		t.Errorf("failure = %q", failed.text)
	}
	if store.Get().DatabaseURL != "" || d.finished() {
		t.Fatal("a string that does not connect is stored")
	}

	chk.ok[config.DefaultDatabaseURL] = true
	d.handle(ctx, press(5, cbDefault))
	if store.Get().DatabaseURL != config.DefaultDatabaseURL || !d.finished() {
		t.Fatalf("stored %q, finished %v", store.Get().DatabaseURL, d.finished())
	}
	done := api.last(t)
	if _, ok := done.markup.(*models.ReplyKeyboardMarkup); !ok || !strings.Contains(done.text, "Tap /start") {
		t.Errorf("done = %q %T", done.text, done.markup)
	}
	before := api.count()
	last := message(6, models.ChatTypePrivate, "hello")
	d.handle(ctx, last)
	if api.count() != before {
		t.Error("answered after the database was set up")
	}
	if d.lastUpdate() != last.ID {
		t.Errorf("last update = %d, want %d", d.lastUpdate(), last.ID)
	}
	if got := chk.tried; len(got) != 2 || got[0] != "postgres://homebot:s3cret@nowhere:5432/homebot" {
		t.Errorf("tried %v", got)
	}
}

// TestDatabaseDown: with a stored database that does not answer only the
// owner is answered, in their language, and may try again.
func TestDatabaseDown(t *testing.T) {
	d, api, chk, store := newTestDialog(t, errors.New("dial tcp 10.0.0.9:5432: connection refused"), 42)
	ctx := context.Background()

	d.tellOwner(ctx)
	told := api.last(t)
	if told.chat != 42 || !strings.Contains(told.text, "недоступна") || strings.Contains(told.text, "s3cret") {
		t.Fatalf("owner told %+v", told)
	}
	if got := buttons(told.markup); len(got) != 2 || got[0] != cbRetry {
		t.Fatalf("buttons = %v", got)
	}
	before := api.count()
	d.handle(ctx, message(5, models.ChatTypePrivate, "postgres://evil:x@evil:5432/db"))
	d.handle(ctx, press(5, cbDefault))
	if api.count() != before || store.Get().DatabaseURL != "postgres://homebot:s3cret@10.0.0.9:5432/homebot" {
		t.Fatal("a stranger is answered while the database is down")
	}
	chk.ok["postgres://homebot:s3cret@10.0.0.9:5432/homebot"] = true
	d.handle(ctx, press(42, cbRetry))
	if !d.finished() || !strings.Contains(api.last(t).text, "Бот запускается") {
		t.Fatalf("retry: finished %v, %q", d.finished(), api.last(t).text)
	}
}

// TestRetryBringsTheBotBack: the stored database is tried again by itself.
func TestRetryBringsTheBotBack(t *testing.T) {
	d, api, chk, _ := newTestDialog(t, errors.New("refused"), 42)
	d.p.Retry = 5 * time.Millisecond
	chk.mu.Lock()
	chk.ok["postgres://homebot:s3cret@10.0.0.9:5432/homebot"] = true
	chk.mu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	go d.retry(ctx)
	select {
	case <-d.done:
	case <-ctx.Done():
		t.Fatal("no retry")
	}
	if m := api.last(t); m.chat != 42 || !strings.Contains(m.text, "отвечает") {
		t.Errorf("owner told %+v", m)
	}
}

func TestScrubAndDescribe(t *testing.T) {
	err := errors.New("password authentication failed for s3cret")
	if got := scrub(err, "postgres://u:s3cret@h:5432/db"); strings.Contains(got, "s3cret") {
		t.Errorf("scrub = %q", got)
	}
	if got := scrub(err, "host=h dbname=db password=s3cret"); strings.Contains(got, "s3cret") {
		t.Errorf("scrub of key=value = %q", got)
	}
	if got := describe("host=db.local dbname=homebot user=x"); got != "db.local/homebot" {
		t.Errorf("describe = %q", got)
	}
	if !looksLikeDSN("postgres://a") || !looksLikeDSN("host=x") || looksLikeDSN("/start") || looksLikeDSN("hello") {
		t.Error("looksLikeDSN")
	}
}

// TestTextsRender: every text of the dialogue exists in every language.
func TestTextsRender(t *testing.T) {
	tr, err := i18n.New()
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"db_prompt", "db_unreachable", "btn_default", "btn_retry", "checking", "failed",
		"bad_url", "save_failed", "connected_first", "connected"} {
		for _, lang := range []string{"en", "uk", "ru"} {
			text := tr.T(domain.Language(lang), "bot.setup."+id, map[string]any{"Name": "n", "Error": "e", "Default": "d"})
			if text == "" || strings.Contains(text, "<no value>") || strings.HasPrefix(text, "bot.setup.") {
				t.Errorf("%s %s = %q", lang, id, text)
			}
		}
	}
}
