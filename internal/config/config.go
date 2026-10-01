// Package config loads the application configuration from environment
// variables (see .env.example for the full list).
package config

import (
	"errors"
	"fmt"
	"log/slog"
	"os"
	"strconv"
	"strings"
	"time"
)

// Config is the fully resolved application configuration.
type Config struct {
	// TelegramToken is the bot token from @BotFather.
	TelegramToken string
	// AllowedTelegramIDs are the Telegram users who may claim the bot as its
	// superuser (the first user); everybody else comes in with an
	// invitation of the superuser. Empty = whoever reaches the bot first
	// may use the bot; Load reports that as a startup warning because any
	// Telegram user can then trigger LAN scans, inverter probes and OCR jobs.
	AllowedTelegramIDs []int64

	// DatabaseURL is a pgx/libpq connection string.
	DatabaseURL string

	// OllamaURL is the base URL of the local Ollama instance; empty disables OCR.
	OllamaURL string
	// OllamaModel is the vision model name (qwen2.5vl, llama3.2-vision, ...).
	OllamaModel string
	// OllamaTimeout bounds one OCR request.
	OllamaTimeout time.Duration

	// ScanSubnets lists CIDRs to scan; empty = auto-detect local interfaces.
	ScanSubnets []string
	// ScanPorts are the TCP ports probed on each host.
	ScanPorts []int
	// ScanTimeout is the per-connection timeout.
	ScanTimeout time.Duration
	// ScanConcurrency bounds parallel probes.
	ScanConcurrency int

	// InverterPollInterval is how often inverters are read.
	InverterPollInterval time.Duration
	// InverterProlongedDuration is how long overheat / full load must last
	// before the alert fires.
	InverterProlongedDuration time.Duration

	// DefaultTimezone is assigned to new users.
	DefaultTimezone string
	// LogLevel is debug|info|warn|error.
	LogLevel string
}

// Load reads the configuration from the environment and validates it.
//
// Every variable is checked and all problems are reported together in one
// joined error: missing required values, unparsable or non-positive numbers
// and durations (OLLAMA_TIMEOUT=300 without a unit is an error, not the
// default), bad ids or ports in the comma-separated lists, an unknown time
// zone. Empty optional variables fall back to their defaults.
//
// Non-fatal misconfigurations (see Config.Warnings) are logged through
// slog.Default so they are visible in the startup log even though the
// application logger is not configured yet.
func Load() (*Config, error) {
	var errs []error
	duration := func(key string, def time.Duration) time.Duration {
		d, err := getDuration(key, def)
		if err != nil {
			errs = append(errs, err)
		}
		return d
	}
	integer := func(key string, def int) int {
		n, err := getInt(key, def)
		if err != nil {
			errs = append(errs, err)
		}
		return n
	}

	cfg := &Config{
		TelegramToken:             strings.TrimSpace(os.Getenv("TELEGRAM_BOT_TOKEN")),
		DatabaseURL:               strings.TrimSpace(os.Getenv("DATABASE_URL")),
		OllamaURL:                 strings.TrimRight(strings.TrimSpace(os.Getenv("OLLAMA_URL")), "/"),
		OllamaModel:               getenv("OLLAMA_MODEL", "qwen2.5vl"),
		OllamaTimeout:             duration("OLLAMA_TIMEOUT", 120*time.Second),
		ScanSubnets:               splitList(os.Getenv("SCAN_SUBNETS")),
		ScanTimeout:               duration("SCAN_TIMEOUT", 500*time.Millisecond),
		ScanConcurrency:           integer("SCAN_CONCURRENCY", 64),
		InverterPollInterval:      duration("INVERTER_POLL_INTERVAL", 10*time.Second),
		InverterProlongedDuration: duration("INVERTER_PROLONGED_DURATION", 2*time.Minute),
		DefaultTimezone:           getenv("DEFAULT_TIMEZONE", "Europe/Kyiv"),
		LogLevel:                  strings.ToLower(getenv("LOG_LEVEL", "info")),
	}

	for _, s := range splitList(os.Getenv("ALLOWED_TELEGRAM_IDS")) {
		id, err := strconv.ParseInt(s, 10, 64)
		if err != nil {
			errs = append(errs, fmt.Errorf("ALLOWED_TELEGRAM_IDS: bad id %q", s))
			continue
		}
		cfg.AllowedTelegramIDs = append(cfg.AllowedTelegramIDs, id)
	}

	for _, s := range splitList(getenv("SCAN_PORTS", "502,8899")) {
		p, err := strconv.Atoi(s)
		if err != nil || p <= 0 || p > 65535 {
			errs = append(errs, fmt.Errorf("SCAN_PORTS: bad port %q", s))
			continue
		}
		cfg.ScanPorts = append(cfg.ScanPorts, p)
	}

	if cfg.TelegramToken == "" {
		errs = append(errs, errors.New("TELEGRAM_BOT_TOKEN is required"))
	}
	if cfg.DatabaseURL == "" {
		errs = append(errs, errors.New("DATABASE_URL is required"))
	}
	if tz := cfg.DefaultTimezone; strings.EqualFold(tz, "Local") {
		// time.LoadLocation accepts "Local", but it names the container's
		// own zone, not an IANA zone that can be stored per user; the Home
		// service would silently fall back to UTC for every new user.
		errs = append(errs, fmt.Errorf("DEFAULT_TIMEZONE: %q is not an IANA zone name", tz))
	} else if _, err := time.LoadLocation(tz); err != nil {
		errs = append(errs, fmt.Errorf("DEFAULT_TIMEZONE: %w", err))
	}
	if len(errs) > 0 {
		return nil, errors.Join(errs...)
	}

	for _, w := range cfg.Warnings() {
		slog.Warn("config: " + w)
	}
	return cfg, nil
}

// Warnings lists non-fatal misconfigurations: settings that are valid but
// almost certainly not what an operator wants in production. Load logs them
// at startup; callers may surface them elsewhere as well.
func (c *Config) Warnings() []string {
	var out []string
	if len(c.AllowedTelegramIDs) == 0 {
		out = append(out, "ALLOWED_TELEGRAM_IDS is empty: whoever reaches the bot first becomes its superuser, "+
			"with network scans, inverter probes and OCR jobs on your hardware; "+
			"set it to your own Telegram user id")
	}
	return out
}

// OCREnabled reports whether the Ollama integration is configured.
func (c *Config) OCREnabled() bool { return c.OllamaURL != "" }

// Allowed reports whether the Telegram user may claim the bot as its
// superuser. An empty allow-list lets anyone (Load warns about that at
// startup); members come in with invitations whatever the list.
func (c *Config) Allowed(telegramID int64) bool {
	if len(c.AllowedTelegramIDs) == 0 {
		return true
	}
	for _, id := range c.AllowedTelegramIDs {
		if id == telegramID {
			return true
		}
	}
	return false
}

func getenv(key, def string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return def
}

// getInt reads key as a positive integer. An empty value yields def; a
// malformed or non-positive one is an error so that a typo cannot silently
// fall back to the default.
func getInt(key string, def int) (int, error) {
	v := strings.TrimSpace(os.Getenv(key))
	if v == "" {
		return def, nil
	}
	n, err := strconv.Atoi(v)
	if err != nil {
		return 0, fmt.Errorf("%s: invalid value %q: %w", key, v, err)
	}
	if n <= 0 {
		return 0, fmt.Errorf("%s: must be positive, got %q", key, v)
	}
	return n, nil
}

// getDuration reads key as a positive Go duration ("500ms", "45m", "1h30m").
// An empty value yields def; a malformed one (including a bare number with
// no unit) or a non-positive one is an error so that a typo cannot silently
// fall back to the default.
func getDuration(key string, def time.Duration) (time.Duration, error) {
	v := strings.TrimSpace(os.Getenv(key))
	if v == "" {
		return def, nil
	}
	d, err := time.ParseDuration(v)
	if err != nil {
		return 0, fmt.Errorf("%s: invalid value %q: %w", key, v, err)
	}
	if d <= 0 {
		return 0, fmt.Errorf("%s: must be positive, got %q", key, v)
	}
	return d, nil
}

func splitList(s string) []string {
	var out []string
	for _, p := range strings.Split(s, ",") {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}
