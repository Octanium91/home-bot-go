package service

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/Octanium91/home-bot-go/internal/domain"
)

// TestHomeAdmitTheFirstUser: the first visitor claims the bot and is let in
// again later with their stored preferences, their chat and names
// refreshed; nobody else gets in.
func TestHomeAdmitTheFirstUser(t *testing.T) {
	ctx := context.Background()
	repos := newRepos()
	h := NewHome(repos, "Europe/Kyiv")

	u, joined, err := h.Admit(ctx, Visitor{TelegramID: 42, ChatID: 4242, Name: "Ann"}, "")
	if err != nil || joined {
		t.Fatalf("Admit = %+v, %v, %v", u, joined, err)
	}
	if u.ID == 0 || u.TelegramID != 42 || u.ChatID != 4242 || u.Role != domain.RoleSuperuser || u.HomeID != 0 || u.Name != "Ann" {
		t.Fatalf("superuser = %+v", u)
	}
	if u.Language != domain.DefaultLanguage || u.Timezone != "Europe/Kyiv" || u.Onboarded {
		t.Fatalf("new user defaults wrong: %+v", u)
	}

	// Change stored preferences, then "talk" again from another chat: the
	// stored preferences must win and only the chat and names are refreshed.
	if err := h.SetLanguage(ctx, u, domain.LangRU); err != nil {
		t.Fatalf("SetLanguage: %v", err)
	}
	if err := h.SetTimezone(ctx, u, "Europe/Warsaw"); err != nil {
		t.Fatalf("SetTimezone: %v", err)
	}
	if err := h.CompleteOnboarding(ctx, u); err != nil {
		t.Fatalf("CompleteOnboarding: %v", err)
	}
	again, _, err := h.Admit(ctx, Visitor{TelegramID: 42, ChatID: 9999, Name: "Anna", Username: "anna"}, "")
	if err != nil {
		t.Fatalf("Admit again: %v", err)
	}
	if again.ID != u.ID || again.ChatID != 9999 || again.Name != "Anna" || again.Username != "anna" {
		t.Fatalf("existing user not reused / profile not refreshed: %+v", again)
	}
	if again.Language != domain.LangRU || again.Timezone != "Europe/Warsaw" || !again.Onboarded {
		t.Fatalf("stored preferences lost: %+v", again)
	}

	// The bot has its superuser: no second one.
	if _, _, err := h.Admit(ctx, Visitor{TelegramID: 43, ChatID: 43}, ""); !errors.Is(err, ErrNoAccess) {
		t.Errorf("a second first user = %v", err)
	}
}

func TestHomeSetLanguageAndTimezoneValidation(t *testing.T) {
	ctx := context.Background()
	repos := newRepos()
	h := NewHome(repos, "Europe/Kyiv")
	u := seedUser(t, repos, "Europe/Kyiv")

	if err := h.SetLanguage(ctx, u, domain.Language("de")); ValidationReason(err) != ReasonLanguage {
		t.Fatalf("SetLanguage(de) = %v, want reason %q", err, ReasonLanguage)
	}
	// "Local" is accepted by time.LoadLocation but is the container's own
	// zone, not an IANA name: it must be refused like any unknown zone.
	for _, tz := range []string{"", "Mars/Olympus", "  ", "Local", " Local ", "LOCAL", "local"} {
		if err := h.SetTimezone(ctx, u, tz); ValidationReason(err) != ReasonTimezone {
			t.Errorf("SetTimezone(%q) = %v, want reason %q", tz, err, ReasonTimezone)
		}
	}
	if stored, _ := repos.Users.GetByID(ctx, u.ID); stored.Timezone != "Europe/Kyiv" {
		t.Fatalf("rejected zone was stored: %q", stored.Timezone)
	}
	for _, tz := range []string{" Europe/Kyiv ", "UTC", "America/New_York"} {
		if err := h.SetTimezone(ctx, u, tz); err != nil {
			t.Fatalf("SetTimezone(%q): %v", tz, err)
		}
	}
	if err := h.SetTimezone(ctx, u, " Europe/Kyiv "); err != nil {
		t.Fatalf("SetTimezone trims: %v", err)
	}
	if u.Timezone != "Europe/Kyiv" {
		t.Fatalf("time zone not trimmed: %q", u.Timezone)
	}
}

func TestNewHomeBadDefaultTZFallsBackToUTC(t *testing.T) {
	for _, tz := range []string{"Nowhere/Nope", "", "Local"} {
		h := NewHome(newRepos(), tz)
		if h.DefaultTimezone() != "UTC" {
			t.Errorf("NewHome(%q).DefaultTimezone() = %q, want UTC", tz, h.DefaultTimezone())
		}
	}
	if h := NewHome(newRepos(), "Europe/Warsaw"); h.DefaultTimezone() != "Europe/Warsaw" {
		t.Errorf("valid default zone replaced: %q", h.DefaultTimezone())
	}
}

func TestHomeSettingsDefaultsAndValidation(t *testing.T) {
	ctx := context.Background()
	repos := newRepos()
	h := NewHome(repos, "Europe/Kyiv")
	u := seedUser(t, repos, "Europe/Kyiv")

	s, err := h.Settings(ctx, u.ID)
	if err != nil {
		t.Fatalf("Settings: %v", err)
	}
	def := domain.DefaultHomeSettings(u.ID)
	if !reflect.DeepEqual(s, def) {
		t.Fatalf("Settings before wizard = %+v, want defaults %+v", s, def)
	}

	valid := func() *domain.HomeSettings {
		return &domain.HomeSettings{UserID: u.ID, RentAmount: 1500000, RentCurrency: domain.CurrencyUAH,
			RentDay: 5, RentRemindDays: 3, MeterDay: 31, MeterRemindDays: 3, NotifyHour: 9}
	}
	cases := []struct {
		name   string
		mutate func(*domain.HomeSettings)
		reason string
	}{
		{"ok", func(*domain.HomeSettings) {}, ""},
		{"no user", func(s *domain.HomeSettings) { s.UserID = 0 }, ReasonUser},
		{"negative amount", func(s *domain.HomeSettings) { s.RentAmount = -1 }, ReasonAmount},
		{"zero amount ok", func(s *domain.HomeSettings) { s.RentAmount = 0 }, ""},
		{"bad currency", func(s *domain.HomeSettings) { s.RentCurrency = "GBP" }, ReasonCurrency},
		{"rent day 0", func(s *domain.HomeSettings) { s.RentDay = 0 }, ReasonRentDay},
		{"rent day 32", func(s *domain.HomeSettings) { s.RentDay = 32 }, ReasonRentDay},
		{"remind 29", func(s *domain.HomeSettings) { s.RentRemindDays = 29 }, ReasonRentRemindDays},
		{"remind -1", func(s *domain.HomeSettings) { s.RentRemindDays = -1 }, ReasonRentRemindDays},
		{"meter day 0", func(s *domain.HomeSettings) { s.MeterDay = 0 }, ReasonMeterDay},
		{"meter remind 40", func(s *domain.HomeSettings) { s.MeterRemindDays = 40 }, ReasonMeterRemindDays},
		{"notify hour 24", func(s *domain.HomeSettings) { s.NotifyHour = 24 }, ReasonNotifyHour},
		{"notify hour -1", func(s *domain.HomeSettings) { s.NotifyHour = -1 }, ReasonNotifyHour},
		{"no meters ok", func(s *domain.HomeSettings) { s.Meters = nil }, ""},
		{"two meters ok", func(s *domain.HomeSettings) {
			s.Meters = []domain.MeterType{domain.MeterElectricity, domain.MeterColdWater}
		}, ""},
		{"unknown meter", func(s *domain.HomeSettings) { s.Meters = []domain.MeterType{"steam"} }, ReasonMeter},
		{"duplicate meter", func(s *domain.HomeSettings) {
			s.Meters = []domain.MeterType{domain.MeterGas, domain.MeterGas}
		}, ReasonMeter},
		{"ollama url ok", func(s *domain.HomeSettings) { s.OCR.OllamaURL = "http://192.168.1.5:11434" }, ""},
		{"ollama url without scheme", func(s *domain.HomeSettings) { s.OCR.OllamaURL = "192.168.1.5:11434" }, ReasonURL},
		{"ollama url ftp", func(s *domain.HomeSettings) { s.OCR.OllamaURL = "ftp://host" }, ReasonURL},
		{"model with a space", func(s *domain.HomeSettings) { s.OCR.OllamaModel = "qwen 2.5" }, ReasonModel},
		{"gemini on without key", func(s *domain.HomeSettings) { s.OCR.GeminiEnabled = true }, ReasonAPIKey},
		{"short key", func(s *domain.HomeSettings) { s.OCR.GeminiKey = "abc" }, ReasonAPIKey},
		{"key with a space", func(s *domain.HomeSettings) { s.OCR.GeminiKey = "AIzaSyA 1234567890abcdefgh" }, ReasonAPIKey},
		{"gemini ok", func(s *domain.HomeSettings) {
			s.OCR = domain.OCRSettings{GeminiEnabled: true, GeminiKey: "AIzaSyA1234567890abcdefghijklmnopqrstu", GeminiModel: "gemini-3.5-flash"}
		}, ""},
		{"voice local ok", func(s *domain.HomeSettings) {
			s.Voice = domain.VoiceSettings{Provider: domain.VoiceLocal, LocalURL: "http://192.168.1.5:8178", LocalModel: "Systran/faster-whisper-small", Language: "uk", Fallback: true}
		}, ""},
		{"voice ollama not set up yet", func(s *domain.HomeSettings) { s.Voice.Provider = domain.VoiceOllama }, ""},
		{"voice gemini, auto", func(s *domain.HomeSettings) {
			s.Voice = domain.VoiceSettings{Provider: domain.VoiceGemini, Language: domain.VoiceLangAuto}
		}, ""},
		{"voice unknown provider", func(s *domain.HomeSettings) { s.Voice.Provider = "vosk" }, ReasonVoiceProvider},
		{"voice unknown language", func(s *domain.HomeSettings) { s.Voice.Language = "pl" }, ReasonLanguage},
		{"voice url without scheme", func(s *domain.HomeSettings) { s.Voice.LocalURL = "whisper:8080" }, ReasonURL},
		{"voice model with a space", func(s *domain.HomeSettings) { s.Voice.OllamaModel = "gemma4 e4b" }, ReasonModel},
		{"voice local model with a space", func(s *domain.HomeSettings) { s.Voice.LocalModel = "large v3" }, ReasonModel},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := valid()
			tc.mutate(s)
			err := h.SaveSettings(ctx, s)
			if got := ValidationReason(err); got != tc.reason {
				t.Fatalf("SaveSettings = %v (reason %q), want reason %q", err, got, tc.reason)
			}
			if tc.reason == "" && err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
		})
	}

	stored, err := h.Settings(ctx, u.ID)
	if err != nil {
		t.Fatalf("Settings after save: %v", err)
	}
	if stored.RentDay != 5 || stored.RentCurrency != domain.CurrencyUAH {
		t.Fatalf("stored settings wrong: %+v", stored)
	}
}

func TestHomeLocation(t *testing.T) {
	ctx := context.Background()
	repos := newRepos()
	h := NewHome(repos, "Europe/Kyiv")
	u := seedUser(t, repos, "Europe/Kyiv")

	if _, err := h.Location(ctx, u.ID); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("Location before save = %v, want ErrNotFound", err)
	}
	if err := h.SaveLocation(ctx, u.ID, "  ", "Main st. 1"); ValidationReason(err) != ReasonCity {
		t.Fatalf("empty city: %v", err)
	}
	if err := h.SaveLocation(ctx, u.ID, "Kyiv", ""); ValidationReason(err) != ReasonAddress {
		t.Fatalf("empty address: %v", err)
	}
	if err := h.SaveLocation(ctx, u.ID, " Kyiv ", " Khreshchatyk 1 "); err != nil {
		t.Fatalf("SaveLocation: %v", err)
	}
	l, err := h.Location(ctx, u.ID)
	if err != nil {
		t.Fatalf("Location: %v", err)
	}
	if l.City != "Kyiv" || l.Address != "Khreshchatyk 1" {
		t.Fatalf("location not trimmed/stored: %+v", l)
	}

	// Limits count characters: 500 Cyrillic letters (1000 bytes) fit, 501
	// do not; the same for plain ASCII.
	long := strings.Repeat("д", MaxTextLen)
	if err := h.SaveLocation(ctx, u.ID, long, long); err != nil {
		t.Fatalf("SaveLocation with %d-character cyrillic fields: %v", MaxTextLen, err)
	}
	if err := h.SaveLocation(ctx, u.ID, long+"д", "Main st. 1"); ValidationReason(err) != ReasonCity {
		t.Errorf("%d-character city = %v, want reason %q", MaxTextLen+1, err, ReasonCity)
	}
	if err := h.SaveLocation(ctx, u.ID, "Kyiv", long+"д"); ValidationReason(err) != ReasonAddress {
		t.Errorf("%d-character address = %v, want reason %q", MaxTextLen+1, err, ReasonAddress)
	}
	if err := h.SaveLocation(ctx, u.ID, strings.Repeat("x", MaxTextLen+1), "Main st. 1"); ValidationReason(err) != ReasonCity {
		t.Errorf("%d-character ascii city = %v, want reason %q", MaxTextLen+1, err, ReasonCity)
	}
	if l, _ := h.Location(ctx, u.ID); l.City != long {
		t.Fatalf("rejected values must not overwrite the stored location")
	}
}

// TestHomeReset: the reset deletes the home (its members with it) and the
// same Telegram account is the bot's superuser again right away, the wizard
// ahead; nobody else can claim the bot in between.
func TestHomeReset(t *testing.T) {
	ctx := context.Background()
	repos := newRepos()
	h := NewHome(repos, "Europe/Kyiv")
	u := seedUser(t, repos, "Europe/Kyiv")
	member := &domain.User{TelegramID: 7, ChatID: 7, Role: domain.RoleAdmin, HomeID: u.ID, Onboarded: true}
	if err := repos.Users.Create(ctx, member); err != nil {
		t.Fatal(err)
	}

	fresh, err := h.Reset(ctx, u)
	if err != nil {
		t.Fatalf("Reset: %v", err)
	}
	if _, err := h.User(ctx, u.ID); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("user still present after reset: %v", err)
	}
	if _, err := h.User(ctx, member.ID); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("member still present after reset: %v", err)
	}
	fu := repos.Users.(*fakeUsers)
	if len(fu.deleted) != 1 || fu.deleted[0] != u.ID {
		t.Fatalf("DeleteAllData not called for user: %v", fu.deleted)
	}
	if fresh.ID == u.ID || fresh.TelegramID != u.TelegramID || fresh.Role != domain.RoleSuperuser || fresh.Onboarded {
		t.Fatalf("fresh = %+v", fresh)
	}
	// The ex-member writing right after the reset does not get the bot.
	if _, _, err := h.Admit(ctx, Visitor{TelegramID: 7, ChatID: 7}, ""); !errors.Is(err, ErrNoAccess) {
		t.Errorf("ex-member after the reset = %v", err)
	}
	if again, _, err := h.Admit(ctx, Visitor{TelegramID: u.TelegramID, ChatID: u.ChatID}, ""); err != nil || again.ID != fresh.ID {
		t.Errorf("the owner after the reset = %+v, %v", again, err)
	}
}
