// Package service implements the business rules of the home management bot.
//
// Each service (Home, Rent, Meters, Bills, Reports, Inverters) is a thin,
// transport-agnostic layer between the handlers (Telegram, scheduler,
// inverter monitor) and the repositories declared in package domain. Services
// validate input, apply the rules described in docs/ARCHITECTURE.md and
// return plain data; they never format user-facing text, which is the job of
// the Telegram layer together with package i18n.
//
// Error conventions:
//
//   - Invalid user input is reported as a *ValidationError, which unwraps to
//     domain.ErrValidation. Its Reason is a short, stable, lowercase
//     identifier (see the Reason* constants) that the Telegram layer maps to
//     a localised message.
//   - Repository and driver errors are wrapped with context and %w so that
//     callers can still test them with errors.Is against the domain
//     sentinels (domain.ErrNotFound, domain.ErrDeviceUnreachable, ...).
//
// All methods take a context.Context and are safe for concurrent use.
package service

import (
	"errors"
	"math"
	"time"

	"github.com/Octanium91/home-bot-go/internal/domain"
)

// ValidationError describes user input that failed a business rule.
//
// It unwraps to domain.ErrValidation, so errors.Is(err, domain.ErrValidation)
// holds for every ValidationError. Reason is one of the Reason* constants.
type ValidationError struct {
	// Reason is a short lowercase identifier of the failed rule ("amount",
	// "already_paid"). It is stable and safe to use as a message key suffix.
	Reason string
}

// Error implements error.
func (e *ValidationError) Error() string {
	return domain.ErrValidation.Error() + ": " + e.Reason
}

// Unwrap makes errors.Is(err, domain.ErrValidation) true.
func (e *ValidationError) Unwrap() error { return domain.ErrValidation }

// invalid returns a ValidationError with the given reason.
func invalid(reason string) error { return &ValidationError{Reason: reason} }

// ValidationReason extracts the reason of a validation error. It returns ""
// when err is nil or not a *ValidationError (including plain
// domain.ErrValidation values produced by the domain parsers).
func ValidationReason(err error) string {
	var ve *ValidationError
	if errors.As(err, &ve) {
		return ve.Reason
	}
	return ""
}

// Validation reasons returned by the services. The Telegram layer maps them
// to localised messages; keep them stable.
const (
	// ReasonAmount: a money amount is negative (or zero where a positive
	// amount is required).
	ReasonAmount = "amount"
	// ReasonCurrency: unknown currency code.
	ReasonCurrency = "currency"
	// ReasonCategory: unknown utility category.
	ReasonCategory = "category"
	// ReasonPeriod: the period (month) is missing or invalid.
	ReasonPeriod = "period"
	// ReasonDate: a date is missing or invalid.
	ReasonDate = "date"
	// ReasonNote: the free-text note is too long.
	ReasonNote = "note"
	// ReasonSource: unknown payment / reading source.
	ReasonSource = "source"
	// ReasonAlreadyPaid: rent for the period was already recorded.
	ReasonAlreadyPaid = "already_paid"
	// ReasonMonths: report length is not 3, 6 or 12 months.
	ReasonMonths = "months"

	// ReasonLanguage: unsupported UI language.
	ReasonLanguage = "language"
	// ReasonTimezone: unknown IANA time zone name.
	ReasonTimezone = "timezone"
	// ReasonCity: empty or too long city name.
	ReasonCity = "city"
	// ReasonAddress: empty or too long address.
	ReasonAddress = "address"
	// ReasonRentDay: rent day outside 1..31.
	ReasonRentDay = "rent_day"
	// ReasonRentRemindDays: rent reminder offset outside 0..28.
	ReasonRentRemindDays = "rent_remind_days"
	// ReasonMeterDay: meter day outside 1..31.
	ReasonMeterDay = "meter_day"
	// ReasonMeterRemindDays: meter reminder offset outside 0..28.
	ReasonMeterRemindDays = "meter_remind_days"
	// ReasonNotifyHour: notification hour outside 0..23.
	ReasonNotifyHour = "notify_hour"
	// ReasonHistoryMonths: history retention outside
	// domain.MinHistoryMonths..domain.MaxHistoryMonths.
	ReasonHistoryMonths = "history_months"

	// ReasonMeter: unknown meter type.
	ReasonMeter = "meter"
	// ReasonValue: meter value is negative, above MaxMeterValue or not a
	// finite number.
	ReasonValue = "value"
	// ReasonNoReadings: the period has no readings to confirm.
	ReasonNoReadings = "no_readings"

	// ReasonName: inverter name is empty or too long.
	ReasonName = "name"
	// ReasonHost: inverter host is empty or malformed.
	ReasonHost = "host"
	// ReasonPort: TCP port outside 1..65535.
	ReasonPort = "port"
	// ReasonProtocol: unsupported inverter protocol.
	ReasonProtocol = "protocol"
	// ReasonLoggerSerial: Solarman V5 requires a non-zero logger serial.
	ReasonLoggerSerial = "logger_serial"
	// ReasonRatedPower: rated power outside 1..1 000 000 W.
	ReasonRatedPower = "rated_power"
	// ReasonBatteryThreshold: battery-low threshold outside 1..99 %.
	ReasonBatteryThreshold = "battery_threshold"
	// ReasonOverheatTemp: overheat temperature outside the sane range.
	ReasonOverheatTemp = "overheat_temp"
	// ReasonInverterMode: not one of domain.InverterModes.
	ReasonInverterMode = "inverter_mode"
	// ReasonEvent: unknown inverter event type.
	ReasonEvent = "event"
	// ReasonAlerts: an unknown level of the personal alerts.
	ReasonAlerts = "alerts"
	// ReasonDigestPart: an unknown part of the morning digest.
	ReasonDigestPart = "digest_part"
	// ReasonAlreadyExists: an inverter with the same host:port is configured.
	ReasonAlreadyExists = "already_exists"
	// ReasonUser: the user id is missing (programming error surfaced safely).
	ReasonUser = "user"

	// ReasonURL: the Ollama address is not an http(s) URL.
	ReasonURL = "url"
	// ReasonModel: a model name is empty, too long or contains spaces.
	ReasonModel = "model"
	// ReasonVoiceProvider: the speech recognition provider is not known.
	ReasonVoiceProvider = "voice_provider"
	// ReasonAILimit: a limit on the requests to the models is not a number
	// within 0..domain.MaxAILimit.
	ReasonAILimit = "ai_limit"
	// ReasonAPIKey: the Gemini API key is malformed, or Gemini is switched
	// on without one.
	ReasonAPIKey = "api_key"
	// ReasonPhoto: the photo has no Telegram file id or is not waiting for
	// the action (already recorded, still being read).
	ReasonPhoto = "photo"
	// ReasonRentOff: the home is not rented, there is no rent to record.
	ReasonRentOff = "rent_off"
	// ReasonPhotoBusy: the photo is being read again (its bill waits).
	ReasonPhotoBusy = "photo_busy"
	// ReasonRole: not a role a member can have.
	ReasonRole = "role"
	// ReasonMember: not a member of the home (or the superuser).
	ReasonMember = "member"
	// ReasonTTL: not a lifetime an invitation can have.
	ReasonTTL = "ttl"
	// ReasonInvite: no such unused invitation.
	ReasonInvite = "invite"
)

// Input limits shared by the services. Text limits count characters
// (Unicode code points), not bytes, as the user-facing messages promise.
const (
	// MaxNameLen bounds inverter names.
	MaxNameLen = 64
	// MaxTextLen bounds city / address / note fields.
	MaxTextLen = 500
	// MaxMeterValue is the largest meter reading that fits the NUMERIC(14, 3)
	// column of meter_readings (eleven integer digits), so that a typo is
	// reported as a validation error instead of a storage failure.
	MaxMeterValue = 99_999_999_999.999
	// MaxRatedPowerW is the largest accepted nominal power (1 MW).
	MaxRatedPowerW = 1_000_000
	// MinOverheatTempC and MaxOverheatTempC bound the overheat threshold.
	MinOverheatTempC = 20
	MaxOverheatTempC = 150
)

// validSource reports whether s is a known PaymentSource. The empty string is
// accepted by the services and replaced by domain.SourceManual.
func validSource(s domain.PaymentSource) bool {
	switch s {
	case domain.SourceManual, domain.SourceOCR, domain.SourceReminder:
		return true
	}
	return false
}

// defaultSource replaces an empty source with domain.SourceManual.
func defaultSource(s domain.PaymentSource) domain.PaymentSource {
	if s == "" {
		return domain.SourceManual
	}
	return s
}

// startOfDay returns midnight of t's calendar day in loc.
func startOfDay(t time.Time, loc *time.Location) time.Time {
	if loc == nil {
		loc = time.UTC
	}
	t = t.In(loc)
	return time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, loc)
}

// daysBetween returns the number of calendar days from a to b (b - a). Both
// values are expected to be local midnights in the same location; the
// difference is rounded so that a DST transition (a 23 or 25 hour day) does
// not shift the result.
func daysBetween(a, b time.Time) int {
	return int(math.Round(b.Sub(a).Hours() / 24))
}

// finite reports whether v is a usable float (not NaN, not ±Inf).
func finite(v float64) bool {
	return !math.IsNaN(v) && !math.IsInf(v, 0)
}
