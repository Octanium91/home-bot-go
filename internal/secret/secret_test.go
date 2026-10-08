package secret

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestSealAndUnseal(t *testing.T) {
	path := filepath.Join(t.TempDir(), "data", KeyFile)
	box, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(path)
	if err != nil || info.Size() != keySize {
		t.Fatalf("key file = %v, %v", info, err)
	}
	if runtime.GOOS != "windows" && info.Mode().Perm() != 0o600 {
		t.Errorf("key file mode = %v", info.Mode().Perm())
	}

	const token = "123456:ABC-DEF1234ghIkl-zyx57W2v1u123ew11"
	sealed, err := box.Seal("telegram_token", token)
	if err != nil {
		t.Fatal(err)
	}
	if !Sealed(sealed) || strings.Contains(sealed, "ABC-DEF") {
		t.Fatalf("sealed = %q", sealed)
	}
	again, _ := box.Seal("telegram_token", token)
	if again == sealed {
		t.Error("two seals of one value are equal: the nonce repeats")
	}
	if got, err := box.Unseal("telegram_token", sealed); err != nil || got != token {
		t.Errorf("unseal = %q, %v", got, err)
	}
	// The use is bound into the value.
	if _, err := box.Unseal("gemini_key", sealed); !errors.Is(err, ErrUnreadable) {
		t.Errorf("unsealed for another use: %v", err)
	}
	// A value of an earlier version, kept as it is, comes back unchanged.
	if got, err := box.Unseal("gemini_key", "AIzaPlain"); err != nil || got != "AIzaPlain" {
		t.Errorf("plain value = %q, %v", got, err)
	}
	if s, _ := box.Seal("x", ""); s != "" {
		t.Errorf("an empty value is sealed: %q", s)
	}

	// The key file is read again on the next start; another key opens nothing.
	same, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := same.Unseal("telegram_token", sealed); err != nil || got != token {
		t.Errorf("after reopening = %q, %v", got, err)
	}
	other, err := Open(filepath.Join(t.TempDir(), KeyFile))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := other.Unseal("telegram_token", sealed); !errors.Is(err, ErrUnreadable) {
		t.Errorf("another key: %v", err)
	}
	if _, err := box.Unseal("telegram_token", Prefix+"!!!"); !errors.Is(err, ErrUnreadable) {
		t.Errorf("damaged value: %v", err)
	}

	// A damaged key file stops the bot rather than make new secrets.
	if err := os.WriteFile(path, []byte("short"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(path); err == nil {
		t.Error("a damaged key file is accepted")
	}
}
