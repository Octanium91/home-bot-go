package domain

import "time"

// User is a Telegram user known to the bot.
type User struct {
	// ID is the internal primary key.
	ID int64
	// TelegramID is the Telegram user id (stable across chats).
	TelegramID int64
	// ChatID is the private chat used for notifications.
	ChatID int64
	// Language is the UI language chosen in the wizard / settings.
	Language Language
	// Timezone is an IANA zone name used for reminders ("Europe/Kyiv").
	Timezone string
	// Onboarded is true once the cold-start wizard completed.
	Onboarded bool
	CreatedAt time.Time
	UpdatedAt time.Time
}

// Location returns the user's time zone, falling back to UTC when the stored
// name cannot be loaded.
func (u *User) Location() *time.Location {
	if u == nil || u.Timezone == "" {
		return time.UTC
	}
	loc, err := time.LoadLocation(u.Timezone)
	if err != nil {
		return time.UTC
	}
	return loc
}

// Lang returns the user's language or the default when unset/invalid.
func (u *User) Lang() Language {
	if u == nil || !u.Language.Valid() {
		return DefaultLanguage
	}
	return u.Language
}

// Location is the home address of a user.
type Location struct {
	UserID    int64
	City      string
	Address   string
	UpdatedAt time.Time
}

// HomeSettings holds the rent, meter and notification parameters.
type HomeSettings struct {
	UserID int64

	// RentAmount is the monthly rent in minor units of RentCurrency.
	RentAmount   int64
	RentCurrency Currency
	// RentDay is the day of month the rent is due (1..31, clamped per month).
	RentDay int
	// RentRemindDays is how many days before RentDay the first reminder goes out.
	RentRemindDays int

	// MeterDay is the day of month meter readings must be submitted
	// (1..31; 31 means "last day of the month").
	MeterDay int
	// MeterRemindDays is how many days before MeterDay to remind (default 3).
	MeterRemindDays int

	// NotifyHour is the local hour (0..23) at which scheduled reminders are sent.
	NotifyHour int

	// HistoryMonths is how long the event journal and the telemetry history
	// are kept (MinHistoryMonths..MaxHistoryMonths).
	HistoryMonths int

	UpdatedAt time.Time
}

// History retention bounds, in months.
const (
	DefaultHistoryMonths = 3
	MinHistoryMonths     = 1
	MaxHistoryMonths     = 24
)

// DefaultHomeSettings returns the settings used before the wizard completes.
func DefaultHomeSettings(userID int64) *HomeSettings {
	return &HomeSettings{
		UserID:          userID,
		RentCurrency:    CurrencyUAH,
		RentDay:         1,
		RentRemindDays:  3,
		MeterDay:        31,
		MeterRemindDays: 3,
		NotifyHour:      9,
		HistoryMonths:   DefaultHistoryMonths,
	}
}

// RentDueDate returns the rent due date for the period in loc.
func (s *HomeSettings) RentDueDate(p Period, loc *time.Location) time.Time {
	return p.DayInLocation(s.RentDay, loc)
}

// MeterDueDate returns the meter submission date for the period in loc.
func (s *HomeSettings) MeterDueDate(p Period, loc *time.Location) time.Time {
	return p.DayInLocation(s.MeterDay, loc)
}

// Rent returns the configured rent as Money.
func (s *HomeSettings) Rent() Money {
	return Money{Amount: s.RentAmount, Currency: s.RentCurrency}
}

// DialogState is the persisted state of the per-user dialogue FSM.
type DialogState struct {
	UserID int64
	// State is the FSM state name; "" means idle.
	State string
	// Data is arbitrary JSON-serialisable scratch data collected by the dialogue.
	Data      map[string]any
	UpdatedAt time.Time
}
