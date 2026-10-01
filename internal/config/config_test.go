package config

import (
	"bytes"
	"log/slog"
	"reflect"
	"strings"
	"testing"
	"time"
)

// envKeys are all variables Load reads; setEnv clears every one of them so
// the host's environment cannot leak into a test.
var envKeys = []string{
	"TELEGRAM_BOT_TOKEN", "ALLOWED_TELEGRAM_IDS", "DATABASE_URL",
	"OLLAMA_URL", "OLLAMA_MODEL", "OLLAMA_TIMEOUT",
	"SCAN_SUBNETS", "SCAN_PORTS", "SCAN_TIMEOUT", "SCAN_CONCURRENCY",
	"INVERTER_POLL_INTERVAL", "INVERTER_PROLONGED_DURATION",
	"DEFAULT_TIMEZONE", "LOG_LEVEL",
}

// setEnv installs a minimal valid environment (token, database, allow-list)
// and applies overrides on top. Everything else is empty so defaults apply.
func setEnv(t *testing.T, overrides map[string]string) {
	t.Helper()
	for _, k := range envKeys {
		t.Setenv(k, "")
	}
	t.Setenv("TELEGRAM_BOT_TOKEN", "123:abc")
	t.Setenv("DATABASE_URL", "postgres://u:p@localhost/db")
	t.Setenv("ALLOWED_TELEGRAM_IDS", "42")
	for k, v := range overrides {
		t.Setenv(k, v)
	}
}

// captureLog routes slog.Default into a buffer for the test's duration so
// the startup warnings Load emits can be asserted on.
func captureLog(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })
	return &buf
}

func TestLoadDefaults(t *testing.T) {
	setEnv(t, nil)
	logs := captureLog(t)

	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	want := &Config{
		TelegramToken:             "123:abc",
		AllowedTelegramIDs:        []int64{42},
		DatabaseURL:               "postgres://u:p@localhost/db",
		OllamaModel:               "qwen2.5vl",
		OllamaTimeout:             120 * time.Second,
		ScanPorts:                 []int{502, 8899},
		ScanTimeout:               500 * time.Millisecond,
		ScanConcurrency:           64,
		InverterPollInterval:      10 * time.Second,
		InverterProlongedDuration: 30 * time.Minute,
		DefaultTimezone:           "Europe/Kyiv",
		LogLevel:                  "info",
	}
	if !reflect.DeepEqual(cfg, want) {
		t.Errorf("Load() = %+v\nwant     %+v", cfg, want)
	}
	if cfg.OCREnabled() {
		t.Error("OCR must be disabled when OLLAMA_URL is empty")
	}
	if logs.Len() != 0 {
		t.Errorf("no warning expected with an allow-list set, got:\n%s", logs)
	}
}

func TestLoadParsesValues(t *testing.T) {
	setEnv(t, map[string]string{
		"ALLOWED_TELEGRAM_IDS":        " 1, 2 ",
		"OLLAMA_URL":                  " http://ollama:11434/ ",
		"OLLAMA_MODEL":                "llama3.2-vision",
		"OLLAMA_TIMEOUT":              "5m",
		"SCAN_SUBNETS":                "10.0.0.0/24, 192.168.1.0/24",
		"SCAN_PORTS":                  " 502 , 1502",
		"SCAN_TIMEOUT":                "1s",
		"SCAN_CONCURRENCY":            " 8 ",
		"INVERTER_POLL_INTERVAL":      "30s",
		"INVERTER_PROLONGED_DURATION": "1h30m",
		"DEFAULT_TIMEZONE":            "UTC",
		"LOG_LEVEL":                   "DEBUG",
	})

	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	want := &Config{
		TelegramToken:             "123:abc",
		AllowedTelegramIDs:        []int64{1, 2},
		DatabaseURL:               "postgres://u:p@localhost/db",
		OllamaURL:                 "http://ollama:11434",
		OllamaModel:               "llama3.2-vision",
		OllamaTimeout:             5 * time.Minute,
		ScanSubnets:               []string{"10.0.0.0/24", "192.168.1.0/24"},
		ScanPorts:                 []int{502, 1502},
		ScanTimeout:               time.Second,
		ScanConcurrency:           8,
		InverterPollInterval:      30 * time.Second,
		InverterProlongedDuration: 90 * time.Minute,
		DefaultTimezone:           "UTC",
		LogLevel:                  "debug",
	}
	if !reflect.DeepEqual(cfg, want) {
		t.Errorf("Load() = %+v\nwant     %+v", cfg, want)
	}
	if !cfg.OCREnabled() {
		t.Error("OCR must be enabled when OLLAMA_URL is set")
	}
}

// Malformed or non-positive numbers and durations must fail Load instead
// of silently falling back to the default (the operator would otherwise
// only notice through wrong runtime behaviour).
func TestLoadRejectsMalformedNumbers(t *testing.T) {
	cases := []struct{ key, value, wantMsg string }{
		{"INVERTER_PROLONGED_DURATION", "45", "missing unit"},
		{"OLLAMA_TIMEOUT", "300", "missing unit"},
		{"SCAN_TIMEOUT", "1000", "missing unit"},
		{"INVERTER_POLL_INTERVAL", "soon", "invalid duration"},
		{"SCAN_CONCURRENCY", "abc", "invalid syntax"},
		{"SCAN_CONCURRENCY", "1.5", "invalid syntax"},
		{"SCAN_CONCURRENCY", "0", "must be positive"},
		{"SCAN_CONCURRENCY", "-3", "must be positive"},
		{"INVERTER_POLL_INTERVAL", "-5s", "must be positive"},
		{"OLLAMA_TIMEOUT", "0s", "must be positive"},
		{"SCAN_TIMEOUT", "0", "must be positive"},
		// Not a number, but the same class of silent misconfiguration:
		// LoadLocation accepts the pseudo-zone, the Home service does not.
		{"DEFAULT_TIMEZONE", "Local", "not an IANA zone name"},
	}
	for _, tc := range cases {
		t.Run(tc.key+"="+tc.value, func(t *testing.T) {
			setEnv(t, map[string]string{tc.key: tc.value})
			cfg, err := Load()
			if err == nil {
				t.Fatalf("Load accepted %s=%q and returned %+v", tc.key, tc.value, cfg)
			}
			msg := err.Error()
			if !strings.Contains(msg, tc.key) || !strings.Contains(msg, tc.value) || !strings.Contains(msg, tc.wantMsg) {
				t.Errorf("error %q should name %s, quote %q and say %q", msg, tc.key, tc.value, tc.wantMsg)
			}
		})
	}
}

// Every problem is collected and reported in one error so the operator
// can fix the whole .env in a single round trip.
func TestLoadReportsAllErrorsTogether(t *testing.T) {
	setEnv(t, map[string]string{
		"TELEGRAM_BOT_TOKEN":   "",
		"DATABASE_URL":         "",
		"ALLOWED_TELEGRAM_IDS": "7,x",
		"SCAN_PORTS":           "502,70000",
		"SCAN_CONCURRENCY":     "many",
		"OLLAMA_TIMEOUT":       "300",
		"DEFAULT_TIMEZONE":     "Mars/Olympus_Mons",
	})

	cfg, err := Load()
	if err == nil {
		t.Fatalf("Load accepted an invalid environment: %+v", cfg)
	}
	msg := err.Error()
	for _, want := range []string{
		"TELEGRAM_BOT_TOKEN is required",
		"DATABASE_URL is required",
		`ALLOWED_TELEGRAM_IDS: bad id "x"`,
		`SCAN_PORTS: bad port "70000"`,
		`SCAN_CONCURRENCY: invalid value "many"`,
		`OLLAMA_TIMEOUT: invalid value "300"`,
		"DEFAULT_TIMEZONE",
	} {
		if !strings.Contains(msg, want) {
			t.Errorf("joined error is missing %q:\n%s", want, msg)
		}
	}
}

// An empty allow-list is deliberately not fatal (the owner usually learns
// their numeric Telegram id only after first contact) but it must be loud.
func TestLoadWarnsOnEmptyAllowList(t *testing.T) {
	setEnv(t, map[string]string{"ALLOWED_TELEGRAM_IDS": ""})
	logs := captureLog(t)

	cfg, err := Load()
	if err != nil {
		t.Fatalf("an empty allow-list must not be fatal: %v", err)
	}
	if ws := cfg.Warnings(); len(ws) != 1 || !strings.Contains(ws[0], "ALLOWED_TELEGRAM_IDS") {
		t.Errorf("Warnings() = %q, want one entry about ALLOWED_TELEGRAM_IDS", ws)
	}
	out := logs.String()
	if !strings.Contains(out, "level=WARN") || !strings.Contains(out, "ALLOWED_TELEGRAM_IDS") {
		t.Errorf("Load must log the empty allow-list at WARN level, got:\n%s", out)
	}
	if !cfg.Allowed(12345) {
		t.Error("an empty allow-list admits everyone")
	}
}

func TestAllowed(t *testing.T) {
	cfg := &Config{AllowedTelegramIDs: []int64{1, 2}}
	for id, want := range map[int64]bool{1: true, 2: true, 3: false, 0: false} {
		if got := cfg.Allowed(id); got != want {
			t.Errorf("Allowed(%d) = %v, want %v", id, got, want)
		}
	}
	if ws := cfg.Warnings(); len(ws) != 0 {
		t.Errorf("no warnings expected with an allow-list, got %q", ws)
	}
	if !(&Config{}).Allowed(3) {
		t.Error("an empty allow-list must admit everyone")
	}
}
