package domain

import "time"

// OutboxMessage is a notification kept for later delivery because Telegram
// could not be reached when it was due.
type OutboxMessage struct {
	ID      int64
	ChatID  int64
	Text    string
	Buttons [][]InlineButton
	// CreatedAt is when the notification was meant to go out.
	CreatedAt time.Time
}

// OutageKind tells why notifications could not be delivered.
type OutageKind string

const (
	// OutageOffline: the bot ran but could not reach Telegram.
	OutageOffline OutageKind = "offline"
	// OutageDown: the bot did not run at all (server off, container stopped).
	OutageDown OutageKind = "down"
)

// Outage is a period in which the bot could not deliver notifications.
type Outage struct {
	ID        int64
	Kind      OutageKind
	StartedAt time.Time
	// EndedAt is nil while the outage lasts.
	EndedAt *time.Time
	// Readings are the last inverter samples taken before an OutageDown.
	Readings []OutageReading
	// Reported is set once the users were told about the outage.
	Reported bool
}

// OutageReading is the last sample of one inverter before the bot stopped.
type OutageReading struct {
	// UserID is the owner of the inverter: only they see the reading.
	UserID      int64     `json:"user_id"`
	Name        string    `json:"name"`
	At          time.Time `json:"at"`
	GridPresent bool      `json:"grid_present"`
	BatterySOC  int       `json:"battery_soc"`
}
