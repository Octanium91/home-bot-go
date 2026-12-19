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
	// Update saves Language, Timezone, Onboarded and ChatID.
	Update(ctx context.Context, u *User) error
	// ListOnboarded returns every active user (neither removed nor blocked)
	// that finished the wizard or joined a home.
	ListOnboarded(ctx context.Context) ([]*User, error)
	// ListHomes returns the superusers whose homes are set up.
	ListHomes(ctx context.Context) ([]*User, error)
	// HasSuperuser reports whether the bot has its superuser.
	HasSuperuser(ctx context.Context) (bool, error)
	// Create inserts a new user with every field (role, home, names, ...;
	// a superuser when Role is empty) and sets ID, CreatedAt and UpdatedAt;
	// ErrValidation when the Telegram id is known.
	Create(ctx context.Context, u *User) error
	// Members returns the people of a home: the superuser first, then the
	// members by the time they joined; removed ones only when withRemoved.
	Members(ctx context.Context, homeID int64, withRemoved bool) ([]*User, error)
	// SetProfile refreshes the chat and the Telegram names of a user.
	SetProfile(ctx context.Context, id, chatID int64, name, username string) error
	// SetRole, SetBlocked and Remove change one member (ErrNotFound for an
	// unknown id).
	SetRole(ctx context.Context, id int64, role Role) error
	SetBlocked(ctx context.Context, id int64, blocked bool) error
	Remove(ctx context.Context, id int64, at time.Time) error
	// SetAlerts stores which inverter alerts reach the user and whether
	// they are soundless at night (ErrNotFound for an unknown id).
	SetAlerts(ctx context.Context, id int64, level AlertLevel, quietNight bool) error
	// SetDigest switches the user's morning digest and sets its hour and
	// parts (ErrNotFound for an unknown id).
	SetDigest(ctx context.Context, id int64, enabled bool, hour int, parts []DigestPart) error
	// SetEvening does the same for the evening digest.
	SetEvening(ctx context.Context, id int64, enabled bool, hour int, parts []DigestPart) error
	// SetNewsOff stops (or starts again) telling the user what a new build
	// brought (ErrNotFound for an unknown id).
	SetNewsOff(ctx context.Context, id int64, off bool) error
	// SetDigestStyle sets how the user's digests talk.
	SetDigestStyle(ctx context.Context, id int64, style DigestStyle) error
	// Rejoin makes a removed user a member again with u's role, home,
	// inviter, names, chat and language (not blocked, onboarded).
	Rejoin(ctx context.Context, u *User) error
	// DeleteAllData performs the factory reset: it deletes the user row and,
	// through ON DELETE CASCADE, every dependent row. The next message from
	// the same Telegram account starts the cold-start wizard again.
	DeleteAllData(ctx context.Context, userID int64) error
}

// InviteRepository keeps the invitations to a home.
type InviteRepository interface {
	// Create stores inv with the hash of its token and sets ID and
	// CreatedAt.
	Create(ctx context.Context, inv *Invite, tokenHash []byte) error
	// Redeem marks the invitation with that token hash used at now and
	// returns it, when it is neither used, revoked nor expired; ErrNotFound
	// otherwise. Two redeems of one token: one wins.
	Redeem(ctx context.Context, tokenHash []byte, now time.Time) (*Invite, error)
	// SetUsedBy records who joined with the invitation.
	SetUsedBy(ctx context.Context, id, userID int64) error
	// Active lists the invitations of the home still usable at now, newest
	// first.
	Active(ctx context.Context, homeID int64, now time.Time) ([]*Invite, error)
	// Revoke withdraws an unused invitation of the home (ErrNotFound when
	// there is none such).
	Revoke(ctx context.Context, homeID, id int64, now time.Time) error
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
	// Get returns one payment owned by the user (ErrNotFound otherwise).
	Get(ctx context.Context, userID, paymentID int64) (*Payment, error)
	// Update stores the period, the payment date and the note of p (the
	// fields a person corrects after recording it).
	Update(ctx context.Context, p *Payment) error
}

// MeterReadingRepository persists meter readings.
type MeterReadingRepository interface {
	// Create inserts r and sets r.ID.
	Create(ctx context.Context, r *MeterReading) error
	// ListByPeriod returns the readings recorded for the period.
	ListByPeriod(ctx context.Context, userID int64, p Period) ([]*MeterReading, error)
	// Latest returns the most recent reading of the meter (ErrNotFound if none).
	Latest(ctx context.Context, userID int64, m MeterType) (*MeterReading, error)
	// MarkSubmitted stamps submitted_at (and who confirmed it) on every
	// reading of the period.
	MarkSubmitted(ctx context.Context, userID int64, p Period, at time.Time, by int64) error
	// HasSubmittedForPeriod reports whether the period was confirmed as submitted.
	HasSubmittedForPeriod(ctx context.Context, userID int64, p Period) (bool, error)
	// History returns readings of a meter for the last n periods, newest first.
	History(ctx context.Context, userID int64, m MeterType, limit int) ([]*MeterReading, error)
}

// PhotoRepository keeps the photos sent to the bot: stored first, read in
// the background (a queue served oldest first), then confirmed by the user.
type PhotoRepository interface {
	// Create stores p (its image too) and sets p.ID, CreatedAt and
	// UpdatedAt.
	Create(ctx context.Context, p *Photo) error
	// Get returns a photo of the user without its image (ErrNotFound for
	// anyone else's).
	Get(ctx context.Context, userID, id int64) (*Photo, error)
	// Update saves every mutable field of p but the image (its chat and
	// sender too: a photo can be handed over to the superuser) and refreshes
	// UpdatedAt (ErrNotFound when the photo was deleted).
	Update(ctx context.Context, p *Photo) error
	// Image returns the downloaded copy of a photo (nil when there is none).
	Image(ctx context.Context, id int64) ([]byte, error)
	// SetImage stores the downloaded copy (nil drops it).
	SetImage(ctx context.Context, id int64, image []byte) error
	// SetCard records which message carries the card of the photo and
	// whether the card still has to reach the user, without touching
	// anything else (ErrNotFound when the photo was deleted).
	SetCard(ctx context.Context, id int64, replyID int, pending bool) error
	// Transition moves the photo to status to when its status is one of
	// from, and reports whether it did (false: the photo was already
	// elsewhere, or is gone).
	Transition(ctx context.Context, id int64, to PhotoStatus, from ...PhotoStatus) (bool, error)
	// Claim moves the oldest queued photo that is due (RetryAt passed) to
	// PhotoReading and returns it without its image; ErrNotFound when none
	// is due.
	Claim(ctx context.Context) (*Photo, error)
	// Requeue moves the photos in PhotoReading last updated before the
	// given time (the bot stopped while reading them, a write failed) back
	// to the queue and returns how many there were.
	Requeue(ctx context.Context, before time.Time) (int64, error)
	// PendingCards returns up to limit photos whose card still has to reach
	// the user, oldest first.
	PendingCards(ctx context.Context, limit int) ([]*Photo, error)
	// Album returns the photos of an album of the user (GroupID), oldest
	// first, without their images.
	Album(ctx context.Context, userID int64, groupID string) ([]*Photo, error)
	// Hold keeps the queued photos of an album from being claimed before
	// until (RetryAt): more photos of it may still be on their way.
	Hold(ctx context.Context, userID int64, groupID string, until time.Time) error
	// Delete removes a photo of the user, and the photos of its album that
	// follow it (LeadID).
	Delete(ctx context.Context, userID, id int64) error
	// Ahead counts the photos queued or being read before the photo with
	// id beforeID (every one when it is 0), the album groupID of the user
	// apart.
	Ahead(ctx context.Context, userID int64, groupID string, beforeID int64) (int, error)
	// Waiting returns up to limit photos whose card waits for the person
	// (PhotoReview or PhotoManual, the card delivered, not a page that
	// follows another), last touched between from and to and brought back
	// fewer than maxNudges times, oldest first.
	Waiting(ctx context.Context, from, to time.Time, maxNudges, limit int) ([]*Photo, error)
	// Nudged records that the card of the photo was brought back at at
	// (Nudges one more), without touching anything else.
	Nudged(ctx context.Context, id int64, at time.Time) error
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

// GridTraceRepository keeps the records of the grid around its events
// (InverterRepository's inverters own them; pruned with the history).
type GridTraceRepository interface {
	// Create stores a record with the samples it has so far and fills ID.
	Create(ctx context.Context, t *GridTrace) error
	// Finish stores the samples of a record and marks it done.
	Finish(ctx context.Context, t *GridTrace) error
	// List returns the records of an inverter, newest first, without their
	// samples.
	List(ctx context.Context, inverterID int64, limit int) ([]*GridTrace, error)
	// Get returns one record of the inverter with its samples
	// (ErrNotFound when there is none).
	Get(ctx context.Context, inverterID, id int64) (*GridTrace, error)
}

// InverterStateRepository persists the telemetry FSM state.
type InverterStateRepository interface {
	// Get returns ErrNotFound when no state was stored yet.
	Get(ctx context.Context, inverterID int64) (*InverterState, error)
	Save(ctx context.Context, s *InverterState) error
	// SaveTelemetry appends one down-sampled history row.
	SaveTelemetry(ctx context.Context, inverterID int64, t *Telemetry) error
	// RollUpDay folds the history rows of one day of the home [from, to)
	// (its local midnights; the date is that of from) and the outages of the
	// journal into the summary of the day, replacing what was there; now
	// ends an outage still going on. A day without history rows gets no
	// summary.
	RollUpDay(ctx context.Context, inverterID int64, from, to, now time.Time) error
	// Days returns the summaries from since to until (dates, inclusive),
	// oldest first.
	Days(ctx context.Context, inverterID int64, since, until time.Time) ([]*InverterDay, error)
	// GridOutages returns the outages that began in [from, to), oldest
	// first; now ends one still going on, and grid events stamped after it
	// (a clock that jumped ahead) are left out, as in RollUpDay.
	GridOutages(ctx context.Context, inverterID int64, from, to, now time.Time) ([]*GridOutage, error)
	// VoltageBuckets groups the grid's voltage of the minute history as q
	// asks, oldest first (hours in order); groups without rows are left out.
	VoltageBuckets(ctx context.Context, inverterID int64, q VoltageQuery) ([]*VoltageBucket, error)
	// Discharges returns the history rows since the given time in which the
	// battery power was below belowW (a negative number: the battery giving
	// power), oldest first.
	Discharges(ctx context.Context, inverterID int64, since time.Time, belowW int) ([]BatterySample, error)
}

// BatterySample is a history row of the battery giving power: what the
// energy of one percent of its charge is learnt from.
type BatterySample struct {
	At     time.Time
	SOC    int
	PowerW int // negative: the battery gives power
	// DischargeKWh is the lifetime discharge counter, when the inverter
	// reports it (HasCounter).
	DischargeKWh float64
	HasCounter   bool
}

// InverterEventRepository persists detected events.
type InverterEventRepository interface {
	// Create inserts e and sets e.ID.
	Create(ctx context.Context, e *InverterEvent) error
	ListRecent(ctx context.Context, inverterID int64, limit int) ([]*InverterEvent, error)
}

// OutboxRepository keeps notifications that could not be delivered yet.
type OutboxRepository interface {
	// Add stores m and sets m.ID; a zero CreatedAt is stamped with now.
	Add(ctx context.Context, m *OutboxMessage) error
	// List returns every kept message, oldest first.
	List(ctx context.Context) ([]*OutboxMessage, error)
	// Delete removes the messages with the given ids.
	Delete(ctx context.Context, ids []int64) error
}

// OutageRepository records the periods without notifications and the
// heartbeat that reveals the bot's own downtime.
type OutageRepository interface {
	// Create stores o and sets o.ID.
	Create(ctx context.Context, o *Outage) error
	// End sets the end of an outage.
	End(ctx context.Context, id int64, at time.Time) error
	// Open returns the newest outage of the kind that has not ended, or
	// ErrNotFound.
	Open(ctx context.Context, kind OutageKind) (*Outage, error)
	// Unreported returns the ended outages not reported yet, oldest first.
	Unreported(ctx context.Context) ([]*Outage, error)
	// MarkReported flags the outages as reported.
	MarkReported(ctx context.Context, ids []int64) error
	// Heartbeat stores at as the moment the bot was last known to run.
	Heartbeat(ctx context.Context, at time.Time) error
	// LastHeartbeat returns the stored heartbeat, or ErrNotFound before the
	// first one.
	LastHeartbeat(ctx context.Context) (time.Time, error)
}

// JournalRepository is the house event journal (journal.go).
type JournalRepository interface {
	// Add stores e and sets e.ID; a zero OccurredAt is stamped with now.
	Add(ctx context.Context, e *JournalEntry) error
	// List returns the entries of the user and the bot-wide ones with
	// from <= OccurredAt < to, oldest first; with types, only those of
	// these types (the journal of a home with many devices is large).
	List(ctx context.Context, userID int64, from, to time.Time, types ...string) ([]*JournalEntry, error)
	// Prune deletes the history older than its owner's HistoryMonths as of
	// now: journal entries, telemetry samples, reported outages (bot-wide
	// rows keep the longest retention of any user) and the copies of the
	// photos; and what is dated more than a day after now, the days of the
	// inverters too (a wall clock that ran ahead). now must be checked
	// (journal.Pruner). It returns the number of rows removed.
	Prune(ctx context.Context, now time.Time) (int64, error)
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
	// GridTraces are the records of the grid around its events; nil keeps
	// none (tests).
	GridTraces GridTraceRepository
	// Outbox and Outages back the delivery of notifications while Telegram
	// is unreachable; without them notifications are sent directly.
	Outbox  OutboxRepository
	Outages OutageRepository
	// Journal is the house event journal; nil disables recording (tests).
	// The inverter events of InverterEvents are part of it.
	Journal JournalRepository
	// Photos is the queue of photos to read and confirm.
	Photos PhotoRepository
	// Receipts is what the homes learned about their PDF receipts; nil
	// learns nothing (tests).
	Receipts ReceiptRepository
	// Invites are the invitations to the home.
	Invites InviteRepository
	// AssistantLog keeps the questions to the assistant; nil records
	// nothing (tests).
	AssistantLog AssistantLogRepository
	// AIUsage is the usage ledger of the models; nil records nothing
	// (tests).
	AIUsage AIUsageRepository
	// Items are the lists of the homes (plans, notes, shopping).
	Items ItemRepository
	// Devices are the devices talking over MQTT (internal/devices).
	Devices DeviceRepository
	// DeviceSchedules run actions of the devices at set times.
	DeviceSchedules DeviceScheduleRepository
}

// AssistantLogRepository is the log of the assistant (assistant_log.go).
// Its rows are pruned with the journal (JournalRepository.Prune).
type AssistantLogRepository interface {
	// Add stores r with its steps and sets r.ID.
	Add(ctx context.Context, r *AssistantRequest) error
	// SetFeedback marks a question of the home (1, -1, or 0 to clear);
	// ErrNotFound when the home has no such question.
	SetFeedback(ctx context.Context, homeID, id int64, feedback int, at time.Time) error
	// Stats sums up the questions of the home asked since then.
	Stats(ctx context.Context, homeID int64, since time.Time) (*AssistantStats, error)
	// List returns the questions of the home asked in [from, to), oldest
	// first, with their steps.
	List(ctx context.Context, homeID int64, from, to time.Time) ([]*AssistantRequest, error)
	// Recent returns the last limit questions of one person of the home
	// that got an answer (ok, no_data) since then, oldest first, without
	// their steps: the lasting memory of the assistant. Only questions to
	// the assistant itself (a prompt version), not what else is logged
	// here (a voice message, a digest, a receipt).
	Recent(ctx context.Context, homeID, actorID int64, since time.Time, limit int) ([]*AssistantRequest, error)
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
	// CBRentAmount + "YYYY-MM": record the rent of the period with another
	// amount than the configured one (the bot's "pay:" dialogue).
	CBRentAmount = "pay:rent:amount:"
	// CBMeterEnter + "YYYY-MM": start the meter reading input dialogue.
	CBMeterEnter = "meter:enter:"
	// CBMeterSubmit + "YYYY-MM": confirm readings were submitted to the provider.
	CBMeterSubmit = "meter:submit:"
	// CBUtilPaid + "YYYY-MM": record the utilities of the period from their
	// reminder; CBUtilLater: the reminder comes again in a few days;
	// CBUtilSkip: no more reminders for the period; CBUtilReceipt: the
	// receipts of the payment of the period are sent next (PDF files of the
	// bank, photos).
	CBUtilPaid    = "util:paid:"
	CBUtilLater   = "util:later:"
	CBUtilSkip    = "util:skip:"
	CBUtilReceipt = "util:receipt:"
	// CBPlanDone + "<id>:<YYYY-MM-DD>": a plan's reminder is done for that day.
	CBPlanDone = "plan:done:"
	// CBPlanSnooze + "<id>:<minutes>": remind of the plan again later.
	CBPlanSnooze = "plan:snooze:"
	// CBPlanCard + id: open the card of a plan (the lists' "lst:p:").
	CBPlanCard = "lst:p:"
	// CBInverterStatus + id: show a live status of the inverter.
	CBInverterStatus = "inv:status:"
	// CBDevice + id: open the card of a device (internal/devices).
	CBDevice = "dev:c:"
	// CBSchedule + id: open the card of a schedule of a device.
	CBSchedule = "sch:c:"
)
