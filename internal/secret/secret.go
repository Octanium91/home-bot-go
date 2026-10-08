// Package secret keeps the secrets of the bot (the Telegram token, the
// Gemini key) encrypted at rest: AES-256-GCM with a key of the bot's own,
// kept in a file next to the settings (the bot's volume), never in the
// database. A dump of the database alone gives none of them away.
package secret

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

const (
	// KeyFile is the name of the key file, next to the settings file.
	KeyFile = "secret.key"
	// Prefix marks a sealed value; a value without it was kept as it is by
	// an earlier version.
	Prefix  = "enc1:"
	keySize = 32
)

// ErrUnreadable is a sealed value this key does not open: sealed with
// another key (the key file was lost or replaced), or damaged.
var ErrUnreadable = errors.New("secret: the value cannot be decrypted with this key")

// Box seals and opens values with one key. Safe for concurrent use.
type Box struct {
	aead cipher.AEAD
}

// Open reads the key file at path, creating it (random, mode 0600, its
// directory 0700) when there is none.
func Open(path string) (*Box, error) {
	key, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		key, err = create(path)
	}
	if err != nil {
		return nil, fmt.Errorf("secret: the key file: %w", err)
	}
	if len(key) != keySize {
		return nil, fmt.Errorf("secret: the key file %s is damaged (%d bytes, not %d)", path, len(key), keySize)
	}
	return New(key)
}

// create writes a new random key at path; a key another process wrote
// meanwhile wins.
func create(path string) ([]byte, error) {
	key := make([]byte, keySize)
	if _, err := rand.Read(key); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if errors.Is(err, os.ErrExist) {
		return os.ReadFile(path)
	}
	if err != nil {
		return nil, err
	}
	if _, err := f.Write(key); err != nil {
		f.Close()
		os.Remove(path)
		return nil, err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		os.Remove(path)
		return nil, err
	}
	return key, f.Close()
}

// New makes a box of a 32-byte key.
func New(key []byte) (*Box, error) {
	if len(key) != keySize {
		return nil, fmt.Errorf("secret: a key has %d bytes, not %d", len(key), keySize)
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	return &Box{aead: aead}, nil
}

// Seal encrypts plain for the use name, which is bound into the result (a
// value sealed for one use does not open for another); "" stays "".
func (b *Box) Seal(name, plain string) (string, error) {
	if plain == "" {
		return "", nil
	}
	nonce := make([]byte, b.aead.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return "", err
	}
	sealed := b.aead.Seal(nonce, nonce, []byte(plain), []byte(name))
	return Prefix + base64.RawStdEncoding.EncodeToString(sealed), nil
}

// Unseal decrypts a value sealed for name. A value that was never sealed
// comes back as it is: an earlier version kept it so.
func (b *Box) Unseal(name, v string) (string, error) {
	if !Sealed(v) {
		return v, nil
	}
	raw, err := base64.RawStdEncoding.DecodeString(strings.TrimPrefix(v, Prefix))
	n := b.aead.NonceSize()
	if err != nil || len(raw) < n {
		return "", ErrUnreadable
	}
	plain, err := b.aead.Open(nil, raw[:n], raw[n:], []byte(name))
	if err != nil {
		return "", ErrUnreadable
	}
	return string(plain), nil
}

// Sealed reports whether v is a sealed value.
func Sealed(v string) bool { return strings.HasPrefix(v, Prefix) }
