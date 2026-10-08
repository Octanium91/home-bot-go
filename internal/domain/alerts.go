package domain

import (
	"context"
	"time"
)

// AlertLevel is which inverter alerts reach a person of the home
// (User.Alerts); every person chooses their own.
type AlertLevel string

const (
	// AlertsAll: every alert the home has switched on (the default).
	AlertsAll AlertLevel = "all"
	// AlertsImportant: the power, the battery and faults only
	// (EventType.Important).
	AlertsImportant AlertLevel = "important"
	// AlertsNone: no inverter alerts at all.
	AlertsNone AlertLevel = "none"
)

// AlertLevels lists the levels in the order a person picks them.
var AlertLevels = []AlertLevel{AlertsAll, AlertsImportant, AlertsNone}

// Valid reports whether l is a known level.
func (l AlertLevel) Valid() bool {
	for _, x := range AlertLevels {
		if x == l {
			return true
		}
	}
	return false
}

// OrAll returns l, or AlertsAll for an unset or unknown level.
func (l AlertLevel) OrAll() AlertLevel {
	if l.Valid() {
		return l
	}
	return AlertsAll
}

// importantEvents are the alerts that matter now: the power, the battery
// running out, faults and an inverter that stopped answering. They come
// with a sound; the rest (a full battery, the sun) come quietly.
var importantEvents = map[EventType]bool{
	EventGridLost:     true,
	EventGridRestored: true,
	EventOnBattery:    true,
	EventBatteryLow:   true,
	EventBatteryDrain: true,
	EventOverheat:     true,
	EventFullLoad:     true,
	EventOffline:      true,
}

// Important reports whether e is one of the alerts that matter now.
func (e EventType) Important() bool { return importantEvents[e] }

// Wants reports whether a person at level l gets an alert about e.
func (l AlertLevel) Wants(e EventType) bool {
	switch l.OrAll() {
	case AlertsNone:
		return false
	case AlertsImportant:
		return e.Important()
	}
	return true
}

// QuietNightFrom and QuietNightTo bound the night (local hours) in which a
// person who asked for it gets every alert without a sound.
const (
	QuietNightFrom = 22
	QuietNightTo   = 8
)

// Night reports whether t (in the person's zone) falls in the quiet night.
func Night(t time.Time) bool {
	h := t.Hour()
	return h >= QuietNightFrom || h < QuietNightTo
}

// quietKey marks a context whose messages make no sound.
type quietKey struct{}

// WithQuiet returns ctx asking that a message sent with it makes no sound
// (Notifier: routine news, the quiet night).
func WithQuiet(ctx context.Context) context.Context {
	return context.WithValue(ctx, quietKey{}, true)
}

// Quiet reports whether ctx asks for a message without a sound.
func Quiet(ctx context.Context) bool {
	q, _ := ctx.Value(quietKey{}).(bool)
	return q
}
