package domain

import "time"

// Photos sent to the bot are kept before anything else happens to them: the
// value on a meter photo is read in the background (OCRSettings: Ollama,
// then Gemini) and only recorded once the user confirmed or corrected it.

// PhotoStatus is the stage of a photo.
type PhotoStatus string

const (
	// PhotoQueued: waiting for a reader.
	PhotoQueued PhotoStatus = "queued"
	// PhotoReading: a reader is working on it.
	PhotoReading PhotoStatus = "reading"
	// PhotoReview: the value was read and waits for the user's check.
	PhotoReview PhotoStatus = "review"
	// PhotoManual: no value was read (no reader configured, or none could
	// read the photo); the user types it.
	PhotoManual PhotoStatus = "manual"
	// PhotoDone: the reading was recorded, or the receipt handed over to
	// the bill confirmation.
	PhotoDone PhotoStatus = "done"
)

// PhotoPurpose tells the readers what the photo shows.
type PhotoPurpose string

const (
	// PhotoAuto: a meter or a receipt, the reader tells which.
	PhotoAuto PhotoPurpose = "auto"
	// PhotoMeter: a meter (sent from the meter readings dialogue).
	PhotoMeter PhotoPurpose = "meter"
)

// Photo is a photo sent to the bot together with what was read from it.
type Photo struct {
	ID     int64
	UserID int64
	ChatID int64
	// MessageID is the user's photo message; ReplyID the bot's message that
	// shows the progress and the result (0 until sent).
	MessageID int
	ReplyID   int
	// FileID refers to the photo on Telegram; Image is the downloaded copy
	// (nil until downloaded, dropped once a receipt was handed over).
	FileID       string
	FileUniqueID string
	Image        []byte
	Caption      string
	Purpose      PhotoPurpose
	// Period is the month a meter reading from the photo belongs to.
	Period Period
	Status PhotoStatus
	// Meter is the meter on the photo: chosen by the user (MeterChosen; a
	// later read keeps it), or recognised ("" while unknown). Value is the
	// reading (nil while unknown).
	Meter       MeterType
	MeterChosen bool
	Value       *float64
	// Kind is what the reader saw: "meter", "receipt" or "unknown" (the
	// ocr.Kind* values), "" before reading.
	Kind string
	// ReadBy and Model name the reader that read Value ("ollama",
	// "gemini"); Confidence is the model's own estimate (0..1).
	ReadBy     string
	Model      string
	Confidence float64
	// Readers, when set, restricts the next read to these readers (the
	// user asked for Gemini); Tried lists every reader that read the photo.
	Readers []string
	Tried   []string
	// Failures records why the readers failed, as "reader:reason" entries
	// (ocr.Reason), the latest attempt only.
	Failures []string
	// ReadingID is the meter reading recorded from the photo.
	ReadingID int64
	CreatedAt time.Time
	UpdatedAt time.Time
}

// MeterPhoto reports whether the photo is known to show a meter.
func (p *Photo) MeterPhoto() bool {
	return p.Purpose == PhotoMeter || p.Meter != ""
}
