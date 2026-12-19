package domain

import "time"

// The house event journal (table event_log) records every event the bot
// observes or causes, so the history can be analysed later: how stable the
// grid was, how often the connection dropped, when rent was paid. Entries
// are kept for the owner's HomeSettings.HistoryMonths. Every new kind of
// event must be recorded here and listed in docs/ARCHITECTURE.md §11.

// JournalCategory groups journal entries.
type JournalCategory string

const (
	// JournalInverter: the inverter monitor events; Type is an EventType.
	JournalInverter JournalCategory = "inverter"
	// JournalConnectivity: Telegram reachability and the bot's own downtime.
	JournalConnectivity JournalCategory = "connectivity"
	// JournalReminder: reminders delivered by the scheduler.
	JournalReminder JournalCategory = "reminder"
	// JournalFinance: payments, meter readings and the photos they were
	// read from.
	JournalFinance JournalCategory = "finance"
	// JournalDevice: inverters added, removed, paused and resumed; the
	// devices over MQTT (added, registered, online, actions, notifications).
	JournalDevice JournalCategory = "device"
	// JournalSettings: changes that decide what is tracked (the rent
	// switched on or off, the meters of the home).
	JournalSettings JournalCategory = "settings"
	// JournalPeople: the people of the home (invitations, members joining,
	// their roles, blocks and removals).
	JournalPeople JournalCategory = "people"
	// JournalBot: the bot itself (a newer release found, speech recognition
	// that failed or fell back).
	JournalBot JournalCategory = "bot"
)

// Journal entry types outside JournalInverter.
const (
	EntryTelegramOffline  = "telegram_offline"
	EntryTelegramOnline   = "telegram_online"
	EntryBotDown          = "bot_down"
	EntryReminderSent     = "reminder_sent"
	EntryPlanDone         = "plan_done"
	EntryPlanSnoozed      = "plan_snoozed"
	EntryUtilitiesSkipped = "utilities_skipped"
	EntryRentPaid         = "rent_paid"
	EntryBillAdded        = "bill_added"
	EntryPaymentChanged   = "payment_changed"
	EntryPaymentDeleted   = "payment_deleted"
	EntryMeterReading     = "meter_reading"
	EntryMetersSubmitted  = "meters_submitted"
	EntryPhotoRead        = "photo_read"
	EntryPhotoDeleted     = "photo_deleted"
	// The layouts of PDF receipts (internal/pdfreceipt): one learned from a
	// model, one used to read a file, a model's description thrown away, a
	// file that has a known layout and still could not be read, one
	// forgotten by the owner.
	EntryReceiptTemplateLearned   = "receipt_template_learned"
	EntryReceiptTemplateUsed      = "receipt_template_used"
	EntryReceiptTemplateDiscarded = "receipt_template_discarded"
	EntryReceiptTemplateMissed    = "receipt_template_missed"
	EntryReceiptTemplateDeleted   = "receipt_template_deleted"
	EntryRentEnabled              = "rent_enabled"
	EntryRentDisabled             = "rent_disabled"
	EntryMetersChanged            = "meters_changed"
	EntryInverterAdded            = "inverter_added"
	EntryInverterRemoved          = "inverter_removed"
	EntryInverterMoved            = "inverter_moved"
	EntryInverterEnabled          = "inverter_enabled"
	EntryInverterDisabled         = "inverter_disabled"
	EntryGridTraceOn              = "grid_trace_on"
	EntryGridTraceOff             = "grid_trace_off"
	EntryInviteCreated            = "invite_created"
	EntryInviteRevoked            = "invite_revoked"
	EntryMemberJoined             = "member_joined"
	EntryMemberRole               = "member_role"
	EntryMemberBlocked            = "member_blocked"
	EntryMemberUnblocked          = "member_unblocked"
	EntryMemberRemoved            = "member_removed"

	// The devices over MQTT (JournalDevice; internal/devices).
	EntryDeviceAdded      = "device_added"
	EntryDeviceRemoved    = "device_removed"
	EntryDeviceKeyRenewed = "device_key_renewed"
	EntryDeviceRegistered = "device_registered"
	EntryDeviceOnline     = "device_online"
	EntryDeviceOffline    = "device_offline"
	EntryDeviceAction     = "device_action"
	EntryDeviceChecked    = "device_checked"
	EntryScheduleAdded    = "device_schedule_added"
	EntryScheduleChanged  = "device_schedule_changed"
	EntryScheduleRemoved  = "device_schedule_removed"
	EntrySchedulePaused   = "device_schedule_paused"
	EntryScheduleResumed  = "device_schedule_resumed"
	EntryScheduleMissed   = "device_schedule_missed"
	EntryScheduleSkipped  = "device_schedule_skipped"
	EntryDeviceNotified   = "device_notified"
	EntryDeviceRejected   = "device_rejected"

	// A newer release of the bot with news, told to the owner (JournalBot;
	// internal/telegram/updates.go).
	EntryUpdateAvailable = "update_available"

	// Speech recognition (JournalBot; internal/telegram/voice.go): Google
	// took over from the home's server that failed (allowed by the owner),
	// and a voice message nobody could turn into text.
	EntryVoiceFallback = "voice_fallback"
	EntryVoiceFailed   = "voice_failed"

	// A limit on the requests to the paid models was reached for the first
	// time that day or month, and the owner was told (JournalBot;
	// internal/telegram/ai_limits.go).
	EntryAILimitReached = "ai_limit_reached"
)

// JournalEntry is one entry of the house event journal.
type JournalEntry struct {
	ID int64
	// UserID is the owner (the home); 0 for entries about the whole bot
	// (connectivity). ActorID is the user who caused the entry, 0 for the
	// bot itself (journal.Record takes it from the context).
	UserID  int64
	ActorID int64
	// InverterID is the inverter concerned, 0 when none. It becomes 0 when
	// the inverter is deleted; the entry stays.
	InverterID int64
	Category   JournalCategory
	Type       string
	OccurredAt time.Time
	// Details carries the values of the event (watts, SOC, period, ...).
	Details map[string]any
}
