package service

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/Octanium91/home-bot-go/internal/domain"
	"github.com/Octanium91/home-bot-go/internal/journal"
)

// Home manages users, their location, home settings and the factory reset.
type Home struct {
	repos     *domain.Repositories
	defaultTZ string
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
	return &Home{repos: repos, defaultTZ: defaultTZ}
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

// RegisterOrGet returns the user for the Telegram account, creating it on
// first contact. A brand-new user gets domain.DefaultLanguage, the default
// time zone and Onboarded=false; an existing user keeps the stored language,
// time zone and onboarded flag, only ChatID is refreshed.
func (h *Home) RegisterOrGet(ctx context.Context, telegramID, chatID int64) (*domain.User, error) {
	u := &domain.User{
		TelegramID: telegramID,
		ChatID:     chatID,
		Language:   domain.DefaultLanguage,
		Timezone:   h.defaultTZ,
		Onboarded:  false,
	}
	if err := h.repos.Users.Upsert(ctx, u); err != nil {
		return nil, fmt.Errorf("register user %d: %w", telegramID, err)
	}
	// Upsert only guarantees that ID is set; reload the row so that the
	// stored language / time zone / onboarded flag of an existing user are
	// returned instead of the defaults used for the insert.
	stored, err := h.repos.Users.GetByTelegramID(ctx, telegramID)
	if err != nil {
		return nil, fmt.Errorf("load user %d: %w", telegramID, err)
	}
	return stored, nil
}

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
// switched on dates RentSince and the first meters of a home without any
// date MetersSince (so that months before are not overdue); both changes,
// and switching the rent off or changing the meters, go to the journal.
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
				s.RentSince = now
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
	return ValidateOCR(s.OCR)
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

// Reset performs the factory reset: every row belonging to the user is
// deleted (settings, payments, readings, inverters, dialogue state) and the
// next message from the same Telegram account starts the wizard again.
func (h *Home) Reset(ctx context.Context, userID int64) error {
	if err := h.repos.Users.DeleteAllData(ctx, userID); err != nil {
		return fmt.Errorf("reset user %d: %w", userID, err)
	}
	slog.Info("service: user data reset", "user_id", userID)
	return nil
}
