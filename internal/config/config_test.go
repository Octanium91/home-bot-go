package config

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestEnvToken(t *testing.T) {
	t.Setenv(TokenEnv, "  ")
	if token := EnvToken(); token != "" {
		t.Errorf("a blank token = %q", token)
	}
	t.Setenv(TokenEnv, " 123:abc ")
	if token := EnvToken(); token != "123:abc" {
		t.Errorf("EnvToken = %q", token)
	}
}

func TestParseWebAddr(t *testing.T) {
	for in, want := range map[string]string{"9090": ":9090", " :8080 ": ":8080", "127.0.0.1:9000": "127.0.0.1:9000", "[::1]:80": "[::1]:80"} {
		if got, err := ParseWebAddr(in); err != nil || got != want {
			t.Errorf("ParseWebAddr(%q) = %q, %v", in, got, err)
		}
	}
	for _, bad := range []string{"", "web", ":0", ":70000", "host:port", "1.2.3.4"} {
		if got, err := ParseWebAddr(bad); err == nil {
			t.Errorf("ParseWebAddr(%q) = %q, want an error", bad, got)
		}
	}
}

// TestStoreWeb: the web panel is on by default, on port 8080; switched off
// and moved it stays so.
func TestStoreWeb(t *testing.T) {
	path := filepath.Join(t.TempDir(), "settings.json")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := s.Get(); got.WebDisabled || got.WebAddr != ":8080" {
		t.Fatalf("defaults = %v %q", got.WebDisabled, got.WebAddr)
	}
	if err := s.Update(func(c *Config) { c.WebAddr = "nonsense" }); err == nil {
		t.Error("a bad address is accepted")
	}
	if err := s.Update(func(c *Config) { c.WebDisabled, c.WebAddr = true, "127.0.0.1:9090" }); err != nil {
		t.Fatal(err)
	}
	again, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := again.Get(); !got.WebDisabled || got.WebAddr != "127.0.0.1:9090" {
		t.Errorf("reopened = %v %q", got.WebDisabled, got.WebAddr)
	}
}

// TestStoreMissingFile: a bot nobody has set up has the defaults and no
// database.
func TestStoreMissingFile(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "settings.json"))
	if err != nil {
		t.Fatal(err)
	}
	got := s.Get()
	if !reflect.DeepEqual(got, Defaults()) || got.DatabaseURL != "" {
		t.Errorf("Get = %+v, want the defaults", got)
	}
	if err := Defaults().Validate(); err != nil {
		t.Errorf("the defaults do not validate: %v", err)
	}
}

// TestStoreRoundTrip: what Update writes Open reads back; the file is not
// readable by others and never carries the token.
func TestStoreRoundTrip(t *testing.T) {
	path := filepath.Join(t.TempDir(), "data", "settings.json")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	err = s.Update(func(c *Config) {
		c.TelegramToken = "secret-token"
		c.DatabaseURL = "postgres://homebot:pw@127.0.0.1:5432/homebot?sslmode=disable"
		c.OwnerTelegramID = 42
		c.ScanSubnets = []string{"192.168.1.0/24"}
		c.ScanPorts = []int{8899}
		c.InverterProlongedDuration = 5 * time.Minute
		c.LogLevel = "debug"
	})
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), "secret-token") || !strings.Contains(string(data), `"inverter_prolonged_duration": "5m0s"`) {
		t.Errorf("file:\n%s", data)
	}
	if fi, err := os.Stat(path); err == nil && os.PathSeparator == '/' && fi.Mode().Perm() != 0o600 {
		t.Errorf("mode = %v, want 0600", fi.Mode().Perm())
	}
	again, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	want := s.Get()
	if got := again.Get(); !reflect.DeepEqual(got, want) {
		t.Errorf("read back %+v\nwant      %+v", got, want)
	}
	// The copy handed out is the caller's own.
	c := again.Get()
	c.ScanPorts[0] = 1
	if again.Get().ScanPorts[0] != 8899 {
		t.Error("Get shares its slices")
	}
}

// TestStoreRefusesBadValues: a wrong value is not stored, and a wrong file
// keeps the bot from starting.
func TestStoreRefusesBadValues(t *testing.T) {
	path := filepath.Join(t.TempDir(), "settings.json")
	s, _ := Open(path)
	for name, fn := range map[string]func(*Config){
		"duration":    func(c *Config) { c.ScanTimeout = 0 },
		"port":        func(c *Config) { c.ScanPorts = []int{70000} },
		"subnet":      func(c *Config) { c.ScanSubnets = []string{"192.168.1.0"} },
		"zone":        func(c *Config) { c.DefaultTimezone = "Local" },
		"log level":   func(c *Config) { c.LogLevel = "loud" },
		"concurrency": func(c *Config) { c.ScanConcurrency = -1 },
	} {
		if err := s.Update(fn); err == nil {
			t.Errorf("%s: stored", name)
		}
	}
	if _, err := os.Stat(path); err == nil {
		t.Error("a refused change wrote the file")
	}
	for name, body := range map[string]string{
		"not json":     "{",
		"bad duration": `{"scan_timeout": "500"}`,
		"bad zone":     `{"default_timezone": "Nowhere/Nope"}`,
	} {
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := Open(path); err == nil {
			t.Errorf("%s: opened", name)
		}
	}
}

func TestParsers(t *testing.T) {
	if d, err := ParseDuration(" 2m "); err != nil || d != 2*time.Minute {
		t.Errorf("ParseDuration = %v, %v", d, err)
	}
	for _, bad := range []string{"300", "-1s", "0s", "soon"} {
		if _, err := ParseDuration(bad); err == nil {
			t.Errorf("ParseDuration(%q) accepted", bad)
		}
	}
	if p, err := ParsePorts("502, 8899 502"); err != nil || !reflect.DeepEqual(p, []int{502, 8899}) {
		t.Errorf("ParsePorts = %v, %v", p, err)
	}
	for _, bad := range []string{"", "0", "65536", "http"} {
		if _, err := ParsePorts(bad); err == nil {
			t.Errorf("ParsePorts(%q) accepted", bad)
		}
	}
	if n, err := ParseSubnets("192.168.1.7/24, 10.0.0.0/16"); err != nil || !reflect.DeepEqual(n, []string{"192.168.1.0/24", "10.0.0.0/16"}) {
		t.Errorf("ParseSubnets = %v, %v", n, err)
	}
	if n, err := ParseSubnets("auto"); err != nil || n != nil {
		t.Errorf("ParseSubnets(auto) = %v, %v", n, err)
	}
	if _, err := ParseSubnets("192.168.1.1"); err == nil {
		t.Error("a subnet without a mask accepted")
	}
}

func TestDatabaseNames(t *testing.T) {
	raw := "postgres://homebot:s3cret@127.0.0.1:5432/homebot?sslmode=disable"
	if got := DatabaseName(raw); got != "homebot@127.0.0.1:5432/homebot" {
		t.Errorf("DatabaseName = %q", got)
	}
	if got := RedactURL(raw); strings.Contains(got, "s3cret") {
		t.Errorf("RedactURL = %q", got)
	}
	if got := DatabaseName("not a url"); got != "" {
		t.Errorf("DatabaseName of nonsense = %q", got)
	}
}
