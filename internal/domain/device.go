package domain

import (
	"context"
	"time"
)

// Device is a device of the home talking to the bot over MQTT (an ESP
// board, a Raspberry Pi; internal/devices, docs/DEVICES.md). Manifest and
// State are its last messages as it sent them (JSON), nil until it sent
// them.
type Device struct {
	ID     int64
	HomeID int64
	// DeviceID is the id in the topics ("gate-1"), or the one the bot made
	// for a Wi-Fi device ("tuya-bf12...").
	DeviceID string
	// Kind is "mqtt" for the bot's own protocol, else the brand of a Wi-Fi
	// device ("tuya").
	Kind string
	// Key signs the messages: the plain base64 key; of a Wi-Fi device it is
	// its secret (a local key, a token, a password, ""). The repository
	// seals it.
	Key string
	// Config is what the driver keeps of a Wi-Fi device (JSON; nil for
	// MQTT devices).
	Config     []byte
	Manifest   []byte
	ManifestAt time.Time
	State      []byte
	StateAt    time.Time
	Online     bool
	StatusAt   time.Time
	// Helpers are the actions helpers may use (the owner may use all).
	Helpers   []string
	CreatedBy int64
	CreatedAt time.Time
}

// DeviceRepository keeps the devices.
type DeviceRepository interface {
	// Create inserts d and sets its ID and CreatedAt; a device id taken
	// already is ErrValidation.
	Create(ctx context.Context, d *Device) error
	// ListAll returns every device of every home.
	ListAll(ctx context.Context) ([]*Device, error)
	// SetKey stores another key.
	SetKey(ctx context.Context, id int64, key string) error
	SetManifest(ctx context.Context, id int64, manifest []byte, at time.Time) error
	SetState(ctx context.Context, id int64, state []byte, at time.Time) error
	SetOnline(ctx context.Context, id int64, online bool, at time.Time) error
	SetHelpers(ctx context.Context, id int64, actions []string) error
	// SetConfig stores what the driver keeps of a Wi-Fi device.
	SetConfig(ctx context.Context, id int64, config []byte) error
	// Delete removes the device of the home (ErrNotFound when none).
	Delete(ctx context.Context, homeID, id int64) error
}
