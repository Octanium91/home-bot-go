package domain

import "time"

// Photos sent to the bot are kept before anything else happens to them: the
// value on a meter photo (the bill on a receipt) is read in the background
// (OCRSettings: Ollama, then Gemini) and only recorded once the user
// confirmed or corrected it. The photos of an album (sent together as one
// message) share GroupID; when they are read as one receipt, the first of
// them carries it and the others follow it (LeadID).

// PhotoStatus is the stage of a photo.
type PhotoStatus string

const (
	// PhotoQueued: waiting for a reader.
	PhotoQueued PhotoStatus = "queued"
	// PhotoReading: a reader is working on it.
	PhotoReading PhotoStatus = "reading"
	// PhotoReview: the value (or the receipt, Kind "receipt") was read and
	// waits for the user's check.
	PhotoReview PhotoStatus = "review"
	// PhotoManual: no value was read (no reader configured, or none could
	// read the photo); the user types it.
	PhotoManual PhotoStatus = "manual"
	// PhotoDone: the reading or the bill was recorded, or the photo is part
	// of an album whose receipt another photo carries (LeadID).
	PhotoDone PhotoStatus = "done"
)

// PhotoPurpose tells the readers what the photo shows.
type PhotoPurpose string

const (
	// PhotoAuto: a meter or a receipt, the reader tells which.
	PhotoAuto PhotoPurpose = "auto"
	// PhotoMeter: a meter (sent from the meter readings dialogue).
	PhotoMeter PhotoPurpose = "meter"
	// PhotoDocument: a PDF file (Image is the file), read from its text: a
	// bank payment receipt or another bill, never a meter.
	PhotoDocument PhotoPurpose = "document"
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
	// (nil until downloaded, dropped once a receipt was saved). The
	// repository stores and loads the image on its own (PhotoRepository
	// Image / SetImage), not with the rest of the row.
	FileID       string
	FileUniqueID string
	Image        []byte
	Caption      string
	// GroupID is the album (Telegram media group) the photo was sent in, ""
	// for a photo sent on its own.
	GroupID string
	Purpose PhotoPurpose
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
	// Receipt is what was read from a receipt (from the whole album when the
	// photos of one were read together), kept until it is saved; nil for any
	// other photo.
	Receipt *Receipt
	// Attempts counts the downloads that failed for want of Telegram;
	// RetryAt is when the photo may be tried again (zero: now).
	Attempts int
	RetryAt  time.Time
	// CardPending tells that the card of the photo still has to reach the
	// user (Telegram was unreachable, or the bot stopped before it went out).
	CardPending bool
	// ReadingID is the meter reading recorded from the photo.
	ReadingID int64
	// LeadID is, for the other photos of an album read as one receipt, the
	// photo whose card carries the receipt (they are deleted with it); 0
	// otherwise.
	LeadID int64
	// SentBy is the user who sent the photo (its card is in their chat);
	// UserID is the home it belongs to.
	SentBy int64
	// AsReceipt tells that the sender said what the photo (the file) is
	// before sending it: the receipt of a utilities payment ("Upload
	// receipt" of the bill dialogue and of the utilities reminder). Nothing
	// then checks whether it is one, and it is never read as a meter.
	// BillPeriod is the month that payment is for when the sender had
	// chosen one (zero: the month before the payment date, as for any
	// receipt).
	AsReceipt  bool
	BillPeriod Period
	// NudgedAt is when the card, waiting for its check, was last brought
	// back to the person (zero: never); Nudges how many times.
	NudgedAt  time.Time
	Nudges    int
	CreatedAt time.Time
	UpdatedAt time.Time
}

// Receipt is a bill read from a photo, from the photos of an album read as
// one document, or from the pages of PDF files. Amounts are in minor units
// of Currency.
type Receipt struct {
	// Amount is the total to pay.
	Amount int64 `json:"amount"`
	// Currency is the currency of the bill: the one printed on it, else the
	// household one. Foreign is a printed currency the bot does not keep (the
	// amounts are then taken as Currency).
	Currency Currency `json:"currency"`
	Foreign  string   `json:"foreign,omitempty"`
	// Category is the utility the bill is for, CategoryUtilities for one
	// that covers several.
	Category UtilityCategory `json:"category"`
	// Date is the payment date ("2006-01-02"); Period the month the bill is
	// for ("2006-01").
	Date   string `json:"date"`
	Period string `json:"period"`
	// PrintedDate is the date printed on the receipt when it could not be
	// the payment date (in the future, or over 13 months back): Date is
	// then today and the card says so.
	PrintedDate string `json:"printed_date,omitempty"`
	// Items are the services of a bill that lists several with their own
	// amounts (two at least); after a save per service broke off, the ones
	// still to save.
	Items []ReceiptItem `json:"items,omitempty"`
	// Service is, for a receipt of one payment read from a file, the
	// service it names (as an item's Name).
	Service string `json:"service,omitempty"`
	// Photos is the number of photos (of files) the receipt was read from.
	Photos int `json:"photos,omitempty"`
	// Fee is the bank commission that Amount includes (a payment receipt
	// of a bank prints it), 0 for none.
	Fee int64 `json:"fee,omitempty"`
}

// ReceiptItem is one service of a bill.
type ReceiptItem struct {
	// Name is the service as printed ("Водопостачання").
	Name     string          `json:"name"`
	Category UtilityCategory `json:"category"`
	Amount   int64           `json:"amount"`
	// Fee is the bank commission that Amount includes, 0 for none.
	Fee int64 `json:"fee,omitempty"`
}

// MeterPhoto reports whether the photo is known to show a meter: sent from
// the meter dialogue, or its meter chosen by the user. A meter only a reader
// recognised does not count: a second reader may still find a receipt.
func (p *Photo) MeterPhoto() bool {
	return !p.AsReceipt && (p.Purpose == PhotoMeter || p.MeterChosen)
}
