package domain

import (
	"context"
	"time"
)

// UserRepository persists users.
type UserRepository interface {
	// GetByTelegramID returns ErrNotFound when the user never talked to the bot.
	GetByTelegramID(ctx context.Context, telegramID int64) (*User, error)
	// GetByID returns ErrNotFound for unknown ids.
	GetByID(ctx context.Context, id int64) (*User, error)
	// Upsert inserts the user by TelegramID or updates ChatID; it sets u.ID
	// and keeps the stored language / timezone / onboarded flag when the row
	// already exists (those are changed through Update).
	Upsert(ctx context.Context, u *User) error
	// Update saves Language, Timezone, Onboarded and ChatID.
	Update(ctx context.Context, u *User) error
	// ListOnboarded returns every user that finished the wizard.
	ListOnboarded(ctx context.Context) ([]*User, error)
	// DeleteAllData performs the factory reset: it deletes the user row and,
	// through ON DELETE CASCADE, every dependent row. The next message from
	// the same Telegram account starts the cold-start wizard again.
	DeleteAllData(ctx context.Context, userID int64) error
}

// LocationRepository persists the home address.
type LocationRepository interface {
	Get(ctx context.Context, userID int64) (*Location, error)
	Upsert(ctx context.Context, l *Location) error
}

// HomeSettingsRepository persists rent / meter parameters.
type HomeSettingsRepository interface {
	// Get returns ErrNotFound when the wizard has not stored settings yet.
	Get(ctx context.Context, userID int64) (*HomeSettings, error)
	Upsert(ctx context.Context, s *HomeSettings) error
}

// DialogStateRepository persists the dialogue FSM.
type DialogStateRepository interface {
	// Get returns ErrNotFound when the user is idle.
	Get(ctx context.Context, userID int64) (*DialogState, error)
	Save(ctx context.Context, s *DialogState) error
	Delete(ctx context.Context, userID int64) error
}

// PaymentRepository persists rent payments and utility bills.
type PaymentRepository interface {
	// Create inserts p and sets p.ID.
	Create(ctx context.Context, p *Payment) error
	// List returns payments matching the filter ordered by paid_at.
	List(ctx context.Context, f PaymentFilter) ([]*Payment, error)
	// HasRentForPeriod reports whether rent for the period was recorded.
	HasRentForPeriod(ctx context.Context, userID int64, p Period) (bool, error)
	// Totals aggregates payments per month for the inclusive range.
	Totals(ctx context.Context, userID int64, from, to Period) ([]MonthTotals, error)
	// Delete removes one payment owned by the user.
	Delete(ctx context.Context, userID, paymentID int64) error
}

// MeterReadingRepository persists meter readings.
type MeterReadingRepository interface {
	// Create inserts r and sets r.ID.
	Create(ctx context.Context, r *MeterReading) error
	// ListByPeriod returns the readings recorded for the period.
	ListByPeriod(ctx context.Context, userID int64, p Period) ([]*MeterReading, error)
	// Latest returns the most recent reading of the meter (ErrNotFound if none).
	Latest(ctx context.Context, userID int64, m MeterType) (*MeterReading, error)
	// MarkSubmitted stamps submitted_at on every reading of the period.
	MarkSubmitted(ctx context.Context, userID int64, p Period, at time.Time) error
	// HasSubmittedForPeriod reports whether the period was confirmed as submitted.
	HasSubmittedForPeriod(ctx context.Context, userID int64, p Period) (bool, error)
	// History returns readings of a meter for the last n periods, newest first.
	History(ctx context.Context, userID int64, m MeterType, limit int) ([]*MeterReading, error)
}

// ReminderLogRepository is the idempotency ledger of the scheduler.
type ReminderLogRepository interface {
	WasSent(ctx context.Context, userID int64, kind ReminderKind, p Period, stage ReminderStage) (bool, error)
	MarkSent(ctx context.Context, userID int64, kind ReminderKind, p Period, stage ReminderStage) error
}

// InverterRepository persists inverters and their alert toggles.
type InverterRepository interface {
	// Create inserts inv (setting inv.ID) together with alert rows from
	// DefaultAlertSettings.
	Create(ctx context.Context, inv *Inverter) error
	Update(ctx context.Context, inv *Inverter) error
	Get(ctx context.Context, id int64) (*Inverter, error)
	ListByUser(ctx context.Context, userID int64) ([]*Inverter, error)
	// ListEnabled returns every enabled inverter of every user (for the monitor).
	ListEnabled(ctx context.Context) ([]*Inverter, error)
	Delete(ctx context.Context, userID, inverterID int64) error
	// TouchLastSeen updates last_seen_at.
	TouchLastSeen(ctx context.Context, inverterID int64, at time.Time) error

	// GetAlerts returns the toggle map; missing events default to true.
	GetAlerts(ctx context.Context, inverterID int64) (map[EventType]bool, error)
	SetAlert(ctx context.Context, inverterID int64, e EventType, enabled bool) error
	SetAlerts(ctx context.Context, inverterID int64, m map[EventType]bool) error
}

// InverterStateRepository persists the telemetry FSM state.
type InverterStateRepository interface {
	// Get returns ErrNotFound when no state was stored yet.
	Get(ctx context.Context, inverterID int64) (*InverterState, error)
	Save(ctx context.Context, s *InverterState) error
	// SaveTelemetry appends one down-sampled history row.
	SaveTelemetry(ctx context.Context, inverterID int64, t *Telemetry) error
}

// InverterEventRepository persists detected events.
type InverterEventRepository interface {
	// Create inserts e and sets e.ID.
	Create(ctx context.Context, e *InverterEvent) error
	ListRecent(ctx context.Context, inverterID int64, limit int) ([]*InverterEvent, error)
}

// Repositories aggregates every repository so services receive one dependency.
type Repositories struct {
	Users          UserRepository
	Locations      LocationRepository
	HomeSettings   HomeSettingsRepository
	DialogStates   DialogStateRepository
	Payments       PaymentRepository
	MeterReadings  MeterReadingRepository
	ReminderLog    ReminderLogRepository
	Inverters      InverterRepository
	InverterStates InverterStateRepository
	InverterEvents InverterEventRepository
}

// InlineButton is a Telegram-agnostic description of an inline keyboard button.
type InlineButton struct {
	Text string
	// Data is the callback payload (max 64 bytes in Telegram).
	Data string
}

// Notifier delivers messages to a chat. The Telegram layer implements it; the
// scheduler and the inverter monitor consume it.
type Notifier interface {
	// Send sends text (plain, no markup) with an optional inline keyboard.
	Send(ctx context.Context, chatID int64, text string, buttons [][]InlineButton) error
}

// Callback data prefixes shared between the scheduler / monitor (which build
// keyboards) and the Telegram layer (which handles the presses). The Telegram
// layer owns any other callback formats.
const (
	// CBRentPaid + "YYYY-MM": the user confirms the rent for the period was paid.
	CBRentPaid = "rent:paid:"
	// CBRentLater + "YYYY-MM": dismiss the reminder for today.
	CBRentLater = "rent:later:"
	// CBMeterEnter + "YYYY-MM": start the meter reading input dialogue.
	CBMeterEnter = "meter:enter:"
	// CBMeterSubmit + "YYYY-MM": confirm readings were submitted to the provider.
	CBMeterSubmit = "meter:submit:"
	// CBInverterStatus + id: show a live status of the inverter.
	CBInverterStatus = "inv:status:"
)
