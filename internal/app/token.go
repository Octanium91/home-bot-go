package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/Octanium91/home-bot-go/internal/domain"
	"github.com/Octanium91/home-bot-go/internal/secret"
	"github.com/Octanium91/home-bot-go/internal/web"
)

// The Telegram token of the bot lives in the database, sealed
// (internal/secret), with a sealed copy in the bot's volume next to the
// settings: with the copy the bot can still tell its owner over Telegram
// that the database does not answer. An earlier version read the token from
// the environment (TELEGRAM_BOT_TOKEN): it is taken over into the database
// once.

const (
	// tokenName is the use the token is sealed for, and its row in
	// bot_secrets.
	tokenName = "telegram_token"
	// tokenFile is the copy, next to the settings file.
	tokenFile = "telegram.token"
	// checkTimeout bounds asking Telegram about a token.
	checkTimeout = 15 * time.Second
)

// telegramAPI is the Bot API (the end-to-end test resolves the name to its
// stand-in); a variable for the tests.
var telegramAPI = "https://api.telegram.org"

// errTelegramUnreachable: Telegram could not be asked about a token.
var errTelegramUnreachable = errors.New("app: Telegram cannot be reached")

// secretStore keeps the secrets of the bot in the database
// (postgres.Secrets).
type secretStore interface {
	Get(ctx context.Context, name string) (string, error)
	Set(ctx context.Context, name, value string) error
}

// tokens keeps the Telegram token: in the database, its copy in the volume
// and the environment of an earlier version.
type tokens struct {
	box  *secret.Box
	path string // the copy
	env  string
}

// cached is the token known without the database: the copy, else the
// environment ("" when neither has one).
func (t *tokens) cached() string {
	data, err := os.ReadFile(t.path)
	switch {
	case err == nil:
		tok, err := t.box.Unseal(tokenName, strings.TrimSpace(string(data)))
		if err == nil && tok != "" {
			return tok
		}
		slog.Warn("app: the copy of the token cannot be decrypted (the key file of the bot changed?)")
	case !errors.Is(err, os.ErrNotExist):
		slog.Warn("app: read the copy of the token", "err", err)
	}
	return t.env
}

// load returns the token of the database. A database without one takes it
// from the copy (another database was chosen) or the environment (an
// earlier version); the copy follows the database. "" when nobody gave a
// token yet, or the one stored cannot be decrypted any more (the key file
// changed): the web panel then asks for it.
func (t *tokens) load(ctx context.Context, store secretStore) (string, error) {
	stored, err := store.Get(ctx, tokenName)
	if errors.Is(err, domain.ErrNotFound) {
		tok := t.cached()
		if tok == "" {
			return "", nil
		}
		if err := t.save(ctx, store, tok); err != nil {
			return "", err
		}
		slog.Info("app: the Telegram token is stored in the database now (sealed)")
		if tok == t.env {
			slog.Info("app: TELEGRAM_BOT_TOKEN can be removed from the environment")
		}
		return tok, nil
	}
	if err != nil {
		return "", fmt.Errorf("load the token: %w", err)
	}
	tok, err := t.box.Unseal(tokenName, stored)
	if err != nil || tok == "" {
		slog.Warn("app: the token in the database cannot be decrypted (the key file of the bot changed?): give it again in the web panel")
		return "", nil
	}
	switch t.env {
	case "":
	case tok:
		slog.Info("app: TELEGRAM_BOT_TOKEN can be removed from the environment: the token is in the database")
	default:
		slog.Warn("app: TELEGRAM_BOT_TOKEN is ignored: the database has the token of the bot")
	}
	if err := t.writeCopy(tok); err != nil {
		slog.Warn("app: keep the copy of the token", "err", err)
	}
	return tok, nil
}

// save stores token in the database and the copy.
func (t *tokens) save(ctx context.Context, store secretStore, token string) error {
	sealed, err := t.box.Seal(tokenName, token)
	if err != nil {
		return fmt.Errorf("seal the token: %w", err)
	}
	if err := store.Set(ctx, tokenName, sealed); err != nil {
		return fmt.Errorf("store the token: %w", err)
	}
	if err := t.writeCopy(token); err != nil {
		slog.Warn("app: keep the copy of the token", "err", err)
	}
	return nil
}

// writeCopy keeps the sealed copy of token in the volume (mode 0600),
// unless it holds that token already.
func (t *tokens) writeCopy(token string) error {
	if data, err := os.ReadFile(t.path); err == nil {
		if cur, err := t.box.Unseal(tokenName, strings.TrimSpace(string(data))); err == nil && cur == token {
			return nil
		}
	}
	sealed, err := t.box.Seal(tokenName, token)
	if err != nil {
		return err
	}
	dir := filepath.Dir(t.path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".token-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name()) // a no-op once renamed
	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()
		return err
	}
	if _, err := tmp.WriteString(sealed + "\n"); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), t.path)
}

// checkToken asks Telegram whose bot the token is: its username;
// web.ErrTokenUnknown when Telegram does not know the token,
// errTelegramUnreachable when it cannot be asked. The errors never carry the
// token (the URL does).
func checkToken(ctx context.Context, token string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, checkTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, telegramAPI+"/bot"+token+"/getMe", nil)
	if err != nil {
		return "", web.ErrTokenFormat
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return "", errTelegramUnreachable
	}
	defer resp.Body.Close()
	switch {
	case resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusNotFound:
		return "", web.ErrTokenUnknown
	case resp.StatusCode != http.StatusOK:
		return "", errTelegramUnreachable
	}
	var ans struct {
		OK     bool `json:"ok"`
		Result struct {
			Username string `json:"username"`
		} `json:"result"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<16)).Decode(&ans); err != nil || !ans.OK {
		return "", errTelegramUnreachable
	}
	return ans.Result.Username, nil
}
