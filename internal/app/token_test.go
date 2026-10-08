package app

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Octanium91/home-bot-go/internal/domain"
	"github.com/Octanium91/home-bot-go/internal/secret"
	"github.com/Octanium91/home-bot-go/internal/web"
)

const testToken = "123456789:AAEfakeTokenForTheTests_0123456789ab"

// memSecrets is bot_secrets in memory.
type memSecrets map[string]string

func (m memSecrets) Get(_ context.Context, name string) (string, error) {
	v, ok := m[name]
	if !ok {
		return "", domain.ErrNotFound
	}
	return v, nil
}

func (m memSecrets) Set(_ context.Context, name, value string) error {
	m[name] = value
	return nil
}

func newTokens(t *testing.T, env string) (*tokens, string) {
	t.Helper()
	dir := t.TempDir()
	box, err := secret.Open(filepath.Join(dir, secret.KeyFile))
	if err != nil {
		t.Fatal(err)
	}
	return &tokens{box: box, path: filepath.Join(dir, tokenFile), env: env}, dir
}

// TestTokens: the token of the database wins; a database without one takes
// it from the copy or the environment of an earlier version; everything is
// kept sealed.
func TestTokens(t *testing.T) {
	ctx := context.Background()

	// Nobody gave a token: the web panel asks.
	tk, _ := newTokens(t, "")
	if tok, err := tk.load(ctx, memSecrets{}); err != nil || tok != "" {
		t.Fatalf("no token = %q, %v", tok, err)
	}

	// The token of the environment goes into the database and the copy, sealed.
	tk, _ = newTokens(t, testToken)
	db := memSecrets{}
	if tok, err := tk.load(ctx, db); err != nil || tok != testToken {
		t.Fatalf("from the environment = %q, %v", tok, err)
	}
	copyData, err := os.ReadFile(tk.path)
	if err != nil || !secret.Sealed(db[tokenName]) || strings.Contains(db[tokenName], "AAE") || strings.Contains(string(copyData), "AAE") {
		t.Fatalf("stored %q, copy %q (%v)", db[tokenName], copyData, err)
	}
	// Without the environment the copy is enough, the database as well.
	tk.env = ""
	if tok := tk.cached(); tok != testToken {
		t.Errorf("the copy = %q", tok)
	}
	if err := os.Remove(tk.path); err != nil {
		t.Fatal(err)
	}
	if tok, err := tk.load(ctx, db); err != nil || tok != testToken {
		t.Errorf("from the database = %q, %v", tok, err)
	}
	if _, err := os.Stat(tk.path); err != nil {
		t.Errorf("the copy is not written again: %v", err)
	}
	// Another database (an empty one) gets the token of the copy.
	other := memSecrets{}
	if tok, err := tk.load(ctx, other); err != nil || tok != testToken || other[tokenName] == "" {
		t.Errorf("another database = %q, %v, stored %q", tok, err, other[tokenName])
	}
	// The database wins over the environment.
	tk.env = "999:another-token-of-the-env"
	if tok, _ := tk.load(ctx, db); tok != testToken {
		t.Errorf("the environment won: %q", tok)
	}

	// A token sealed with another key (the key file replaced) is asked for again.
	stranger, _ := newTokens(t, "")
	if tok, err := stranger.load(ctx, db); err != nil || tok != "" {
		t.Errorf("a token of another key = %q, %v", tok, err)
	}
}

// TestCheckToken: Telegram is asked about the token; the errors tell what
// to do and never carry the token.
func TestCheckToken(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/bot" + testToken + "/getMe":
			_, _ = w.Write([]byte(`{"ok":true,"result":{"id":123456789,"is_bot":true,"username":"home_test_bot"}}`))
		case "/bot500:busy/getMe":
			w.WriteHeader(http.StatusBadGateway)
		default:
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"ok":false,"error_code":401,"description":"Unauthorized"}`))
		}
	}))
	defer srv.Close()
	saved := telegramAPI
	telegramAPI = srv.URL
	defer func() { telegramAPI = saved }()
	ctx := context.Background()

	if name, err := checkToken(ctx, testToken); err != nil || name != "home_test_bot" {
		t.Errorf("a good token = %q, %v", name, err)
	}
	if _, err := checkToken(ctx, "123:revoked"); !errors.Is(err, web.ErrTokenUnknown) {
		t.Errorf("an unknown token: %v", err)
	}
	if _, err := checkToken(ctx, "500:busy"); !errors.Is(err, errTelegramUnreachable) {
		t.Errorf("Telegram busy: %v", err)
	}
	srv.Close()
	_, err := checkToken(ctx, testToken)
	if !errors.Is(err, errTelegramUnreachable) || strings.Contains(err.Error(), "AAE") {
		t.Errorf("Telegram unreachable: %v", err)
	}
}
