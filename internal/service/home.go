package service

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/Octanium91/home-bot-go/internal/domain"
	"github.com/Octanium91/home-bot-go/internal/journal"
)

// Home manages the people of the home (members.go), its location, its
// settings and the factory reset.
type Home struct {
	repos     *domain.Repositories
	defaultTZ string
	// claimMu serialises the claims of the first visitors (members.go).
	claimMu sync.Mutex
	// now is overridable in tests.
	now func() time.Time
}

// NewHome creates the Home service. defaultTZ is the IANA zone assigned to
// brand-new users (config.DefaultTimezone); when it is not a usable zone
// name (see validTimezone) UTC is used instead so that a misconfiguration
// never breaks registration.
func NewHome(repos *domain.Repositories, defaultTZ string) *Home {
	if err := validTimezone(defaultTZ); err != nil {
		slog.Warn("service: invalid default time zone, falling back to UTC", "tz", defaultTZ, "err", err)
		defaultTZ = "UTC"
	}
	return &Home{repos: repos, defaultTZ: defaultTZ, now: time.Now}
}

// validTimezone reports whether tz is a time zone name that can be stored:
// one that time.LoadLocation resolves through the zone database. The empty
// string and the pseudo-zone "Local" are refused: LoadLocation special-cases
// "Local" to the process' own zone without consulting tzdata, so storing it
// would silently bind the user to the container's clock.
func validTimezone(tz string) error {
	if tz == "" {
		return errors.New("empty time zone")
	}
	if strings.EqualFold(tz, "Local") {
		return errors.New(`"Local" is not an IANA zone name`)
	}
	_, err := time.LoadLocation(tz)
	return err
}

// DefaultTimezone returns the zone assigned to new users.
func (h *Home) DefaultTimezone() string { return h.defaultTZ }

// User loads a user by internal id.
func (h *Home) User(ctx context.Context, userID int64) (*domain.User, error) {
	u, err := h.repos.Users.GetByID(ctx, userID)
	if err != nil {
		return nil, fmt.Errorf("load user %d: %w", userID, err)
	}
	return u, nil
}

// SetLanguage changes the UI language and persists the user.
func (h *Home) SetLanguage(ctx context.Context, user *domain.User, lang domain.Language) error {
	if !lang.Valid() {
		return invalid(ReasonLanguage)
	}
	user.Language = lang
	if err := h.repos.Users.Update(ctx, user); err != nil {
		return fmt.Errorf("update language of user %d: %w", user.ID, err)
	}
	return nil
}

// SetAlerts stores which inverter alerts reach user and whether they come
// without a sound at night: each person of the home chooses their own.
func (h *Home) SetAlerts(ctx context.Context, user *domain.User, level domain.AlertLevel, quietNight bool) error {
	if !level.Valid() {
		return invalid(ReasonAlerts)
	}
	if err := h.repos.Users.SetAlerts(ctx, user.ID, level, quietNight); err != nil {
		return fmt.Errorf("set the alerts of user %d: %w", user.ID, err)
	}
	user.Alerts, user.QuietNight = level, quietNight
	return nil
}

// SetNewsOff stops (or starts again) telling user what a new build of the
// bot brought.
func (h *Home) SetNewsOff(ctx context.Context, user *domain.User, off bool) error {
	if err := h.repos.Users.SetNewsOff(ctx, user.ID, off); err != nil {
		return fmt.Errorf("set the update news of user %d: %w", user.ID, err)
	}
	user.NewsOff = off
	return nil
}

// SetDigestStyle sets how the digests of user talk, the morning one and
// the evening one.
func (h *Home) SetDigestStyle(ctx context.Context, user *domain.User, style domain.DigestStyle) error {
	if !style.Valid() {
		return invalid(ReasonDigestPart)
	}
	if err := h.repos.Users.SetDigestStyle(ctx, user.ID, style); err != nil {
		return fmt.Errorf("set the digest style of user %d: %w", user.ID, err)
	}
	user.DigestStyle = style
	return nil
}

// SetDigest switches the morning digest of user and sets its hour (0..23)
// and parts: each person of the home chooses their own.
func (h *Home) SetDigest(ctx context.Context, user *domain.User, enabled bool, hour int, parts []domain.DigestPart) error {
	if hour < 0 || hour > 23 {
		return invalid(ReasonNotifyHour)
	}
	for _, p := range parts {
		if !p.Valid() {
			return invalid(ReasonDigestPart)
		}
	}
	if err := h.repos.Users.SetDigest(ctx, user.ID, enabled, hour, parts); err != nil {
		return fmt.Errorf("set the digest of user %d: %w", user.ID, err)
	}
	user.DigestEnabled, user.DigestHour, user.DigestParts = enabled, hour, parts
	return nil
}

// SetEvening switches the evening digest of user and sets its hour and
// parts (domain.EveningParts).
func (h *Home) SetEvening(ctx context.Context, user *domain.User, enabled bool, hour int, parts []domain.DigestPart) error {
	if hour < 0 || hour > 23 {
		return invalid(ReasonNotifyHour)
	}
	for _, p := range parts {
		if !slices.Contains(domain.EveningParts, p) {
			return invalid(ReasonDigestPart)
		}
	}
	if err := h.repos.Users.SetEvening(ctx, user.ID, enabled, hour, parts); err != nil {
		return fmt.Errorf("set the evening digest of user %d: %w", user.ID, err)
	}
	user.EveningEnabled, user.EveningHour, user.EveningParts = enabled, hour, parts
	return nil
}

// SetTimezone changes the user's IANA time zone ("Europe/Kyiv") after
// checking that it can be loaded from the zone database; the pseudo-zone
// "Local" is rejected like any unknown name.
func (h *Home) SetTimezone(ctx context.Context, user *domain.User, tz string) error {
	tz = strings.TrimSpace(tz)
	if err := validTimezone(tz); err != nil {
		return invalid(ReasonTimezone)
	}
	user.Timezone = tz
	if err := h.repos.Users.Update(ctx, user); err != nil {
		return fmt.Errorf("update time zone of user %d: %w", user.ID, err)
	}
	return nil
}

// SaveLocation stores the home city and address (each 1..MaxTextLen
// characters).
func (h *Home) SaveLocation(ctx context.Context, userID int64, city, address string) error {
	if userID <= 0 {
		return invalid(ReasonUser)
	}
	city = strings.TrimSpace(city)
	address = strings.TrimSpace(address)
	if city == "" || utf8.RuneCountInString(city) > MaxTextLen {
		return invalid(ReasonCity)
	}
	if address == "" || utf8.RuneCountInString(address) > MaxTextLen {
		return invalid(ReasonAddress)
	}
	l := &domain.Location{UserID: userID, City: city, Address: address, UpdatedAt: time.Now()}
	if err := h.repos.Locations.Upsert(ctx, l); err != nil {
		return fmt.Errorf("save location of user %d: %w", userID, err)
	}
	return nil
}

// Location returns the stored home address (domain.ErrNotFound when the
// wizard has not asked for it yet).
func (h *Home) Location(ctx context.Context, userID int64) (*domain.Location, error) {
	l, err := h.repos.Locations.Get(ctx, userID)
	if err != nil {
		return nil, fmt.Errorf("load location of user %d: %w", userID, err)
	}
	return l, nil
}

// Settings returns the home settings, or domain.DefaultHomeSettings when
// nothing was stored yet (before the wizard completes).
func (h *Home) Settings(ctx context.Context, userID int64) (*domain.HomeSettings, error) {
	s, err := h.repos.HomeSettings.Get(ctx, userID)
	if errors.Is(err, domain.ErrNotFound) {
		return domain.DefaultHomeSettings(userID), nil
	}
	if err != nil {
		return nil, fmt.Errorf("load settings of user %d: %w", userID, err)
	}
	return s, nil
}

// SaveSettings validates and persists the home settings. A zero history
// retention means the default. Compared with the stored settings, the rent
// switched on dates RentSince (rentSince) and the first meters of a home
// without any date MetersSince (so that months before are not overdue);
// both changes, and switching the rent off or changing the meters, go to the
// journal.
func (h *Home) SaveSettings(ctx context.Context, s *domain.HomeSettings) error {
	if s != nil && s.HistoryMonths == 0 {
		s.HistoryMonths = domain.DefaultHistoryMonths
	}
	if err := ValidateSettings(s); err != nil {
		return err
	}
	now := time.Now()
	old, err := h.repos.HomeSettings.Get(ctx, s.UserID)
	if err != nil && !errors.Is(err, domain.ErrNotFound) {
		return fmt.Errorf("load settings of user %d: %w", s.UserID, err)
	}
	var entries []domain.JournalEntry
	if old != nil {
		if s.RentEnabled != old.RentEnabled {
			typ := domain.EntryRentDisabled
			if s.RentEnabled {
				typ = domain.EntryRentEnabled
				s.RentSince = h.rentSince(ctx, old, now)
			}
			entries = append(entries, domain.JournalEntry{
				UserID: s.UserID, Category: domain.JournalSettings, Type: typ, OccurredAt: now,
				Details: map[string]any{"amount": s.RentAmount, "currency": string(s.RentCurrency), "day": s.RentDay},
			})
		}
		if !sameMeters(old.Meters, s.Meters) {
			if len(old.Meters) == 0 && len(s.Meters) > 0 {
				s.MetersSince = now
			}
			names := make([]string, 0, len(s.Meters))
			for _, m := range s.Meters {
				names = append(names, string(m))
			}
			entries = append(entries, domain.JournalEntry{
				UserID: s.UserID, Category: domain.JournalSettings, Type: domain.EntryMetersChanged, OccurredAt: now,
				Details: map[string]any{"meters": names},
			})
		}
	}
	s.UpdatedAt = now
	if err := h.repos.HomeSettings.Upsert(ctx, s); err != nil {
		return fmt.Errorf("save settings of user %d: %w", s.UserID, err)
	}
	for _, e := range entries {
		journal.Record(ctx, h.repos.Journal, e)
	}
	return nil
}

// sameMeters reports whether two meter lists hold the same meters.
func sameMeters(a, b []domain.MeterType) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// ValidateSettings checks every field of s against the ranges enforced by
// the database schema and returns the first violation as a ValidationError.
func ValidateSettings(s *domain.HomeSettings) error {
	switch {
	case s == nil || s.UserID <= 0:
		return invalid(ReasonUser)
	case s.RentAmount < 0:
		return invalid(ReasonAmount)
	case !s.RentCurrency.Valid():
		return invalid(ReasonCurrency)
	case s.RentDay < 1 || s.RentDay > 31:
		return invalid(ReasonRentDay)
	case s.RentRemindDays < 0 || s.RentRemindDays > 28:
		return invalid(ReasonRentRemindDays)
	case s.MeterDay < 1 || s.MeterDay > 31:
		return invalid(ReasonMeterDay)
	case s.MeterRemindDays < 0 || s.MeterRemindDays > 28:
		return invalid(ReasonMeterRemindDays)
	case s.NotifyHour < 0 || s.NotifyHour > 23:
		return invalid(ReasonNotifyHour)
	case s.HistoryMonths < domain.MinHistoryMonths || s.HistoryMonths > domain.MaxHistoryMonths:
		return invalid(ReasonHistoryMonths)
	}
	seen := make(map[domain.MeterType]bool, len(s.Meters))
	for _, m := range s.Meters {
		if !m.Valid() || seen[m] {
			return invalid(ReasonMeter)
		}
		seen[m] = true
	}
	if err := ValidateVoice(s.Voice); err != nil {
		return err
	}
	if !s.AILimits.Valid() {
		return invalid(ReasonAILimit)
	}
	return ValidateOCR(s.OCR)
}

// ValidateVoice checks the speech recognition settings: a known provider
// and language hint, an http(s) address of the local server, model names
// without spaces. A provider that is picked and not set up yet (no address,
// no model) is valid: it only does not listen.
func ValidateVoice(v domain.VoiceSettings) error {
	if !slices.Contains(domain.VoiceProviders, v.Provider) {
		return invalid(ReasonVoiceProvider)
	}
	if !slices.Contains(domain.VoiceLanguages, v.Language) {
		return invalid(ReasonLanguage)
	}
	if v.LocalURL != "" {
		u, err := url.Parse(v.LocalURL)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || len(v.LocalURL) > maxURLLen {
			return invalid(ReasonURL)
		}
	}
	for _, m := range []string{v.LocalModel, v.OllamaModel} {
		if len(m) > maxModelLen || strings.ContainsFunc(m, unicode.IsSpace) {
			return invalid(ReasonModel)
		}
	}
	return nil
}

// Limits of the photo reader settings.
const (
	maxURLLen   = 200
	maxModelLen = 100
	minKeyLen   = 16
	maxKeyLen   = 256
)

// ValidateOCR checks the photo reader settings: an http(s) Ollama address,
// model names without spaces, a plausible Gemini API key (required when
// Gemini is on). Empty address and model names mean the defaults.
func ValidateOCR(o domain.OCRSettings) error {
	if o.OllamaURL != "" {
		u, err := url.Parse(o.OllamaURL)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || len(o.OllamaURL) > maxURLLen {
			return invalid(ReasonURL)
		}
	}
	for _, m := range []string{o.OllamaModel, o.GeminiModel} {
		if len(m) > maxModelLen || strings.ContainsFunc(m, unicode.IsSpace) {
			return invalid(ReasonModel)
		}
	}
	key := o.GeminiKey
	if (key == "" && o.GeminiEnabled) || (key != "" && (len(key) < minKeyLen || len(key) > maxKeyLen || strings.ContainsFunc(key, unicode.IsSpace))) {
		return invalid(ReasonAPIKey)
	}
	return nil
}

// CompleteOnboarding marks the wizard as finished.
func (h *Home) CompleteOnboarding(ctx context.Context, user *domain.User) error {
	user.Onboarded = true
	if err := h.repos.Users.Update(ctx, user); err != nil {
		return fmt.Errorf("complete onboarding of user %d: %w", user.ID, err)
	}
	return nil
}

// Reset performs the factory reset of the superuser's home: every row of
// it is deleted (settings, payments, readings, inverters, dialogue state,
// the members and the invitations) and the same Telegram account comes
// back as a fresh superuser, the wizard ahead. Both happen with the claims
// held off (claimMu), so the bot stays theirs.
func (h *Home) Reset(ctx context.Context, user *domain.User) (*domain.User, error) {
	h.claimMu.Lock()
	defer h.claimMu.Unlock()
	if err := h.repos.Users.DeleteAllData(ctx, user.ID); err != nil {
		return nil, fmt.Errorf("reset user %d: %w", user.ID, err)
	}
	fresh, err := h.newSuperuser(ctx, Visitor{TelegramID: user.TelegramID, ChatID: user.ChatID, Name: user.Name, Username: user.Username})
	if err != nil {
		return nil, err
	}
	slog.Info("service: user data reset", "user_id", user.ID, "fresh_id", fresh.ID)
	return fresh, nil
}

// rentToggleGrace is how soon after switching the rent off switching it on
// again counts as a mistake put right, not as a new rent.
const rentToggleGrace = 24 * time.Hour

// rentSince is when the rent switched on now counts from: now, unless it was
// switched off less than rentToggleGrace ago (the journal says when) — then
// it goes on from where it was, and a month already due stays due.
func (h *Home) rentSince(ctx context.Context, old *domain.HomeSettings, now time.Time) time.Time {
	if old.RentSince.IsZero() || h.repos.Journal == nil {
		return now
	}
	entries, err := h.repos.Journal.List(ctx, old.UserID, now.Add(-rentToggleGrace), now.Add(time.Second))
	if err != nil {
		slog.Warn("service: read the journal for the rent", "user_id", old.UserID, "err", err)
		return now
	}
	for _, e := range entries {
		if e.Type == domain.EntryRentDisabled {
			return old.RentSince
		}
	}
	return now
}
