// Package config holds the settings of the bot: a file the bot keeps itself
// (Store) with the connection to the database, the web panel and the
// settings of the whole bot, changed in /settings → 🛠 System → 🛠 For technicians. The Telegram
// token is not among them: it is given in the web panel (internal/web) and
// kept in the database, sealed (internal/secret); TELEGRAM_BOT_TOKEN in the
// environment is taken over into the database once.
package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	// TokenEnv is the environment variable of the Telegram bot token.
	TokenEnv = "TELEGRAM_BOT_TOKEN"
	// DefaultPath is where the container keeps the settings file (the bot's
	// volume).
	DefaultPath = "/data/settings.json"
	// DefaultDatabaseURL is the database the set-up offers: the one of
	// docker-compose.yml.
	DefaultDatabaseURL = "postgres://homebot:homebot@db:5432/homebot?sslmode=disable"
	// DefaultWebAddr is where the web panel listens.
	DefaultWebAddr = ":8080"
)

// Log levels.
var LogLevels = []string{"debug", "info", "warn", "error"}

// Config is the resolved configuration of the bot.
type Config struct {
	// TelegramToken is the bot token from @BotFather (from the database;
	// it is never written to the file).
	TelegramToken string

	// DatabaseURL is a pgx/libpq connection string; empty until the set-up
	// asked for it.
	DatabaseURL string
	// OwnerTelegramID is the superuser's Telegram id, noted so that only
	// they are asked for another database while the one stored cannot be
	// reached (0: not known yet).
	OwnerTelegramID int64
	// OwnerLanguage is the owner's language then ("" until known).
	OwnerLanguage string

	// WebDisabled switches the web panel off (the set-up opens it anyway
	// while the bot cannot work without it); WebAddr is where it listens.
	WebDisabled bool
	WebAddr     string

	// OllamaTimeout bounds one read of a photo by Ollama.
	OllamaTimeout time.Duration

	// ScanSubnets lists CIDRs to scan; empty = the container's own networks.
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

	// MenuSent is the main menu the people were sent last, the keys of its
	// buttons by role, and MenuLabels a digest of its labels in every
	// language: a build whose menu differs sends everybody the new one
	// (Telegram keeps a reply keyboard until the bot sends another).
	MenuSent   map[string][]string
	MenuLabels string

	// ChangesSeen is the newest changelog entry the people were told about
	// (internal/telegram/changes.go; 0: none yet), and ChangeBuilds the
	// release build each new entry first ran in, by entry id
	// (changelog.Stamp).
	ChangesSeen  int
	ChangeBuilds map[int]string

	// UpdateCheckOff stops the bot looking for a newer release on GitHub
	// (internal/update; ℹ️ About): it looks once a day by default and tells
	// the owner what a new build brings. UpdateToldEntry is the newest
	// changelog entry of a release the owner was told about, so each is
	// told once.
	UpdateCheckOff  bool
	UpdateToldEntry int
}

// Defaults returns the configuration of a bot nobody has set up yet (no
// database).
func Defaults() Config {
	return Config{
		OllamaTimeout:             120 * time.Second,
		ScanPorts:                 []int{502, 8899},
		ScanTimeout:               500 * time.Millisecond,
		ScanConcurrency:           64,
		InverterPollInterval:      10 * time.Second,
		InverterProlongedDuration: 2 * time.Minute,
		DefaultTimezone:           "Europe/Kyiv",
		LogLevel:                  "info",
		WebAddr:                   DefaultWebAddr,
	}
}

// ParseWebAddr reads where the web panel listens: "host:port", ":port" or a
// bare port ("9090" is ":9090").
func ParseWebAddr(s string) (string, error) {
	s = strings.TrimSpace(s)
	if _, err := strconv.Atoi(s); err == nil {
		s = ":" + s
	}
	_, port, err := net.SplitHostPort(s)
	if err != nil {
		return "", fmt.Errorf("%q is not host:port", s)
	}
	if n, err := strconv.Atoi(port); err != nil || n < 1 || n > 65535 {
		return "", fmt.Errorf("bad port %q", port)
	}
	return s, nil
}

// EnvToken is the Telegram bot token of the environment ("" without one):
// an earlier version read it from there, the bot takes it over into the
// database once.
func EnvToken() string {
	return strings.TrimSpace(os.Getenv(TokenEnv))
}

// Validate checks every setting and reports all problems in one joined
// error. An empty DatabaseURL is valid: the set-up asks for it.
func (c Config) Validate() error {
	var errs []error
	positive := func(name string, d time.Duration) {
		if d <= 0 {
			errs = append(errs, fmt.Errorf("%s must be positive, got %s", name, d))
		}
	}
	positive("ollama_timeout", c.OllamaTimeout)
	positive("scan_timeout", c.ScanTimeout)
	positive("inverter_poll_interval", c.InverterPollInterval)
	positive("inverter_prolonged_duration", c.InverterProlongedDuration)
	if c.ScanConcurrency <= 0 {
		errs = append(errs, fmt.Errorf("scan_concurrency must be positive, got %d", c.ScanConcurrency))
	}
	if len(c.ScanPorts) == 0 {
		errs = append(errs, errors.New("scan_ports: at least one port"))
	}
	for _, p := range c.ScanPorts {
		if p <= 0 || p > 65535 {
			errs = append(errs, fmt.Errorf("scan_ports: bad port %d", p))
		}
	}
	for _, s := range c.ScanSubnets {
		if _, _, err := net.ParseCIDR(s); err != nil {
			errs = append(errs, fmt.Errorf("scan_subnets: %w", err))
		}
	}
	if err := ValidTimezone(c.DefaultTimezone); err != nil {
		errs = append(errs, fmt.Errorf("default_timezone: %w", err))
	}
	if !slices.Contains(LogLevels, c.LogLevel) {
		errs = append(errs, fmt.Errorf("log_level: %q is not one of %s", c.LogLevel, strings.Join(LogLevels, ", ")))
	}
	if c.DatabaseURL != "" {
		if _, err := url.Parse(c.DatabaseURL); err != nil {
			errs = append(errs, errors.New("database_url does not parse"))
		}
	}
	if _, _, err := net.SplitHostPort(c.WebAddr); err != nil {
		errs = append(errs, fmt.Errorf("web_addr: %w", err))
	}
	return errors.Join(errs...)
}

// clone copies the slices of c.
func (c Config) clone() Config {
	c.ScanSubnets = slices.Clone(c.ScanSubnets)
	c.ScanPorts = slices.Clone(c.ScanPorts)
	if c.MenuSent != nil {
		menu := make(map[string][]string, len(c.MenuSent))
		for role, keys := range c.MenuSent {
			menu[role] = slices.Clone(keys)
		}
		c.MenuSent = menu
	}
	c.ChangeBuilds = maps.Clone(c.ChangeBuilds)
	return c
}

// ValidTimezone accepts an IANA zone name. "Local" is refused: it names the
// container's own zone, not one that can be stored per user.
func ValidTimezone(tz string) error {
	if tz == "" || strings.EqualFold(tz, "Local") {
		return fmt.Errorf("%q is not an IANA zone name", tz)
	}
	_, err := time.LoadLocation(tz)
	return err
}

// ParseDuration reads a positive Go duration ("500ms", "2m", "1h30m"); a
// bare number without a unit is an error.
func ParseDuration(s string) (time.Duration, error) {
	d, err := time.ParseDuration(strings.TrimSpace(s))
	if err != nil {
		return 0, err
	}
	if d <= 0 {
		return 0, fmt.Errorf("must be positive, got %s", d)
	}
	return d, nil
}

// ParsePorts reads a list of TCP ports ("502, 8899").
func ParsePorts(s string) ([]int, error) {
	var out []int
	for _, p := range splitList(s) {
		n, err := strconv.Atoi(p)
		if err != nil || n <= 0 || n > 65535 {
			return nil, fmt.Errorf("bad port %q", p)
		}
		if !slices.Contains(out, n) {
			out = append(out, n)
		}
	}
	if len(out) == 0 {
		return nil, errors.New("no port")
	}
	return out, nil
}

// ParseSubnets reads a list of CIDRs ("192.168.1.0/24, 10.0.0.0/24");
// "auto" (or nothing) is the container's own networks, an empty list.
func ParseSubnets(s string) ([]string, error) {
	if strings.EqualFold(strings.TrimSpace(s), "auto") {
		return nil, nil
	}
	var out []string
	for _, p := range splitList(s) {
		_, n, err := net.ParseCIDR(p)
		if err != nil {
			return nil, err
		}
		if c := n.String(); !slices.Contains(out, c) {
			out = append(out, c)
		}
	}
	return out, nil
}

func splitList(s string) []string {
	var out []string
	for _, p := range strings.FieldsFunc(s, func(r rune) bool { return r == ',' || r == ';' || r == ' ' || r == '\n' }) {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

// RedactURL hides the password of a connection string ("<invalid URL>" when
// it does not parse).
func RedactURL(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme == "" {
		return "<invalid URL>"
	}
	return u.Redacted()
}

// DatabaseName describes a connection string for people: user@host:port/db,
// no password ("" when it does not parse).
func DatabaseName(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return ""
	}
	name := u.Host + u.Path
	if user := u.User.Username(); user != "" {
		name = user + "@" + name
	}
	return name
}

// HidePassword removes the password of dsn from text (an error quoting the
// connection string) and cuts it to max characters (0: no limit).
func HidePassword(text, dsn string, max int) string {
	var pw string
	if u, err := url.Parse(dsn); err == nil && u.User != nil {
		pw, _ = u.User.Password()
	}
	for _, kv := range strings.Fields(dsn) {
		if v, ok := strings.CutPrefix(kv, "password="); ok {
			pw = v
		}
	}
	if pw != "" {
		text = strings.ReplaceAll(text, pw, "•••")
	}
	if r := []rune(text); max > 0 && len(r) > max {
		text = string(r[:max]) + "…"
	}
	return text
}

// file is the settings file: durations as text, a value left out (or zero)
// is the default.
type file struct {
	DatabaseURL               string   `json:"database_url,omitempty"`
	OwnerTelegramID           int64    `json:"owner_telegram_id,omitempty"`
	OwnerLanguage             string   `json:"owner_language,omitempty"`
	WebDisabled               bool     `json:"web_disabled,omitempty"`
	WebAddr                   string   `json:"web_addr,omitempty"`
	OllamaTimeout             string   `json:"ollama_timeout,omitempty"`
	ScanSubnets               []string `json:"scan_subnets,omitempty"`
	ScanPorts                 []int    `json:"scan_ports,omitempty"`
	ScanTimeout               string   `json:"scan_timeout,omitempty"`
	ScanConcurrency           int      `json:"scan_concurrency,omitempty"`
	InverterPollInterval      string   `json:"inverter_poll_interval,omitempty"`
	InverterProlongedDuration string   `json:"inverter_prolonged_duration,omitempty"`
	DefaultTimezone           string   `json:"default_timezone,omitempty"`
	LogLevel                  string   `json:"log_level,omitempty"`

	MenuSent   map[string][]string `json:"menu_sent,omitempty"`
	MenuLabels string              `json:"menu_labels,omitempty"`

	ChangesSeen  int            `json:"changes_seen,omitempty"`
	ChangeBuilds map[int]string `json:"change_builds,omitempty"`

	UpdateCheckOff  bool `json:"update_check_off,omitempty"`
	UpdateToldEntry int  `json:"update_told_entry,omitempty"`
}

func toFile(c Config) file {
	return file{
		DatabaseURL: c.DatabaseURL, OwnerTelegramID: c.OwnerTelegramID, OwnerLanguage: c.OwnerLanguage,
		WebDisabled: c.WebDisabled, WebAddr: c.WebAddr,
		OllamaTimeout: c.OllamaTimeout.String(), ScanSubnets: c.ScanSubnets, ScanPorts: c.ScanPorts,
		ScanTimeout: c.ScanTimeout.String(), ScanConcurrency: c.ScanConcurrency,
		InverterPollInterval: c.InverterPollInterval.String(), InverterProlongedDuration: c.InverterProlongedDuration.String(),
		DefaultTimezone: c.DefaultTimezone, LogLevel: c.LogLevel,
		MenuSent: c.MenuSent, MenuLabels: c.MenuLabels,
		ChangesSeen: c.ChangesSeen, ChangeBuilds: c.ChangeBuilds,
		UpdateCheckOff: c.UpdateCheckOff, UpdateToldEntry: c.UpdateToldEntry,
	}
}

func fromFile(f file) (Config, error) {
	c := Defaults()
	var errs []error
	duration := func(name, v string, into *time.Duration) {
		if v == "" {
			return
		}
		d, err := ParseDuration(v)
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", name, err))
			return
		}
		*into = d
	}
	c.DatabaseURL, c.OwnerTelegramID, c.OwnerLanguage = strings.TrimSpace(f.DatabaseURL), f.OwnerTelegramID, f.OwnerLanguage
	c.WebDisabled = f.WebDisabled
	if f.WebAddr != "" {
		c.WebAddr = f.WebAddr
	}
	duration("ollama_timeout", f.OllamaTimeout, &c.OllamaTimeout)
	duration("scan_timeout", f.ScanTimeout, &c.ScanTimeout)
	duration("inverter_poll_interval", f.InverterPollInterval, &c.InverterPollInterval)
	duration("inverter_prolonged_duration", f.InverterProlongedDuration, &c.InverterProlongedDuration)
	c.ScanSubnets = f.ScanSubnets
	if len(f.ScanPorts) > 0 {
		c.ScanPorts = f.ScanPorts
	}
	if f.ScanConcurrency != 0 {
		c.ScanConcurrency = f.ScanConcurrency
	}
	if f.DefaultTimezone != "" {
		c.DefaultTimezone = f.DefaultTimezone
	}
	if f.LogLevel != "" {
		c.LogLevel = strings.ToLower(f.LogLevel)
	}
	c.MenuSent, c.MenuLabels = f.MenuSent, f.MenuLabels
	c.ChangesSeen, c.ChangeBuilds = f.ChangesSeen, f.ChangeBuilds
	c.UpdateCheckOff, c.UpdateToldEntry = f.UpdateCheckOff, f.UpdateToldEntry
	if err := errors.Join(errs...); err != nil {
		return c, err
	}
	return c, c.Validate()
}

// Store keeps the settings in a JSON file (mode 0600: it holds the database
// password). Safe for concurrent use.
type Store struct {
	path string
	mu   sync.Mutex
	cur  Config
}

// Open reads the settings file at path. A missing file is a bot nobody has
// set up: the defaults, without a database. A file that does not parse or
// whose values are wrong is an error: the bot refuses to start rather than
// guess.
func Open(path string) (*Store, error) {
	s := &Store{path: path, cur: Defaults()}
	data, err := os.ReadFile(path)
	switch {
	case errors.Is(err, os.ErrNotExist):
		return s, nil
	case err != nil:
		return nil, fmt.Errorf("read settings: %w", err)
	}
	var f file
	if err := json.Unmarshal(data, &f); err != nil {
		return nil, fmt.Errorf("settings file %s: %w", path, err)
	}
	if s.cur, err = fromFile(f); err != nil {
		return nil, fmt.Errorf("settings file %s: %w", path, err)
	}
	return s, nil
}

// Path is the file of the settings.
func (s *Store) Path() string { return s.path }

// Get returns a copy of the settings.
func (s *Store) Get() Config {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.cur.clone()
}

// Update applies fn to a copy of the settings, validates the result and
// writes the file (a temporary file renamed over it, so a crash never
// leaves half of one); the settings change only when that worked.
func (s *Store) Update(fn func(*Config)) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	next := s.cur.clone()
	fn(&next)
	next.TelegramToken = ""
	if err := next.Validate(); err != nil {
		return err
	}
	data, err := json.MarshalIndent(toFile(next), "", "  ")
	if err != nil {
		return err
	}
	if err := writeFile(s.path, append(data, '\n')); err != nil {
		return fmt.Errorf("write settings: %w", err)
	}
	s.cur = next
	return nil
}

func writeFile(path string, data []byte) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".settings-*.json")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name()) // a no-op once renamed
	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}
