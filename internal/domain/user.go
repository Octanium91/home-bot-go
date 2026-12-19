package domain

import (
	"strconv"
	"time"
)

// User is a Telegram user known to the bot: the superuser, whose id is the
// home's (the data of the home is stored under it), or a member of the home
// (see member.go).
type User struct {
	// ID is the internal primary key.
	ID int64
	// TelegramID is the Telegram user id (stable across chats).
	TelegramID int64
	// ChatID is the private chat used for notifications.
	ChatID int64
	// Language is the UI language chosen in the wizard / settings.
	Language Language
	// Timezone is an IANA zone name used for reminders ("Europe/Kyiv"); the
	// home's is the superuser's.
	Timezone string
	// Onboarded is true once the cold-start wizard completed (members join
	// a home that is set up already).
	Onboarded bool
	// Role is what the user may do; HomeID is the superuser whose home a
	// member belongs to (0 for the superuser: the home is theirs).
	Role   Role
	HomeID int64
	// Name and Username are the user's Telegram names, shown to the others
	// of the home (and kept once the user left it).
	Name     string
	Username string
	// Blocked keeps a member out until the superuser lets them in again;
	// RemovedAt is when the superuser removed them (zero: a member). The
	// row of a removed member stays so that their records still name them.
	Blocked   bool
	RemovedAt time.Time
	// InvitedBy is the user whose invitation the member came with.
	InvitedBy int64
	// Alerts is which inverter alerts reach the user (AlertsAll when
	// unset); QuietNight makes them soundless at night (Night).
	Alerts     AlertLevel
	QuietNight bool
	// DigestEnabled sends the person a morning digest at DigestHour (local
	// to the home, 0..23) with the parts they chose (DigestParts).
	DigestEnabled bool
	DigestHour    int
	DigestParts   []DigestPart
	// EveningEnabled sends the person an evening digest about tomorrow at
	// EveningHour with the parts they chose (EveningParts).
	EveningEnabled bool
	EveningHour    int
	EveningParts   []DigestPart
	// DigestStyle is how both digests talk: calm (the default; "" is
	// calm) or lively.
	DigestStyle DigestStyle
	// NewsOff: the person is not told what a new build brought.
	NewsOff   bool
	CreatedAt time.Time
	UpdatedAt time.Time
}

// Home is the id of the home the user belongs to: the superuser's own id.
func (u *User) Home() int64 {
	if u.HomeID != 0 {
		return u.HomeID
	}
	return u.ID
}

// Active reports whether the user may use the bot: neither removed nor
// blocked.
func (u *User) Active() bool { return u.RemovedAt.IsZero() && !u.Blocked }

// DisplayName is how the others of the home see the user: the Telegram
// name, else the username, else the internal id.
func (u *User) DisplayName() string {
	switch {
	case u == nil:
		return ""
	case u.Name != "":
		return u.Name
	case u.Username != "":
		return "@" + u.Username
	}
	return "#" + strconv.FormatInt(u.ID, 10)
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
	// RentEnabled tells that the home is rented. An owned home has no rent:
	// no rent reminders, no rent in the home status or in /pay
	// (RentCurrency stays the currency of the household). See TracksRent.
	RentEnabled bool
	// UtilitiesEnabled shows the utility payments of the month in the home
	// status.
	UtilitiesEnabled bool
	// UtilitiesDay is the day of the month the utilities of the month before
	// are usually paid (1..31, clamped per month), 0 for no reminder; while
	// they are not recorded the reminder comes again every
	// UtilitiesRepeatDays days (DefaultUtilitiesRepeat).
	UtilitiesDay        int
	UtilitiesRepeatDays int
	// RentSince and MetersSince are when the rent was switched on and when
	// the home got its first meter after having none (zero: since the user
	// registered): months due before that are never overdue.
	RentSince   time.Time
	MetersSince time.Time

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

	// Meters are the meters of the home, in AllMeterTypes order: readings
	// are asked for, reminded about and read from photos for these only.
	// Empty means the home submits no meter readings at all. A two-zone
	// electricity meter is its day and night registers (TwoZone).
	Meters []MeterType

	// OCR selects who reads the photos of meters and receipts.
	OCR OCRSettings

	// Assistant is the assistant that answers questions about the home.
	Assistant AssistantSettings

	// Voice selects who turns voice messages into text.
	Voice VoiceSettings

	// AILimits cap the requests to the paid models (none by default).
	AILimits AILimits

	UpdatedAt time.Time
}

// OCRSettings selects the photo readers: the local Ollama server first, then
// the Gemini API as the fallback. Either may be switched off; with both off
// the values on the photos are typed by hand. Empty URL and model names
// mean the defaults of the clients (ollama.DefaultURL, the Docker host, and
// the default models).
type OCRSettings struct {
	OllamaEnabled bool
	OllamaURL     string
	OllamaModel   string
	GeminiEnabled bool
	// GeminiKey is the Gemini API key: a secret, never logged and only
	// shown masked.
	GeminiKey   string
	GeminiModel string
}

// AssistantSettings switch the assistant on and pick its model: the home
// server (ocr.ReaderOllama, at the photo reader's address) or Google
// (ocr.ReaderGemini, with the photo reader's key). An empty Model is the
// photo reader's model of that provider.
type AssistantSettings struct {
	Enabled  bool
	Provider string
	Model    string
	// Memory is what the assistant remembers of a person's conversation
	// (AssistantMemoryOff, AssistantMemoryShort, AssistantMemoryLog); ""
	// is off.
	Memory string
	// Links lets the assistant open the links a person sent it, to read
	// the page (internal/linkread).
	Links bool
	// URLContext lets Google's model fetch a page the bot itself could not
	// read (Gemini's URL context); only with the Google provider.
	URLContext bool
}

// What the assistant remembers of a conversation (AssistantSettings.Memory).
// The memory is a person's own: nobody sees another's turns.
const (
	// AssistantMemoryOff: every question stands alone.
	AssistantMemoryOff = "off"
	// AssistantMemoryShort: the last few turns of the last minutes, kept in
	// the bot's memory and gone with a restart.
	AssistantMemoryShort = "short"
	// AssistantMemoryLog: the last turns of the last hours, read from the
	// log of the assistant (assistant_requests), so they outlive a restart.
	AssistantMemoryLog = "log"
)

// AssistantMemories lists the kinds of memory in the order of the settings.
var AssistantMemories = []string{AssistantMemoryOff, AssistantMemoryShort, AssistantMemoryLog}

// MemoryMode is the kind of memory the settings pick ("" and anything
// unknown: off).
func (a AssistantSettings) MemoryMode() string {
	switch a.Memory {
	case AssistantMemoryShort, AssistantMemoryLog:
		return a.Memory
	}
	return AssistantMemoryOff
}

// The providers of speech recognition (VoiceSettings.Provider).
const (
	// VoiceOff: voice messages are not listened to.
	VoiceOff = ""
	// VoiceLocal: a speech server of the home with the OpenAI-style
	// transcription API (whisper.cpp server, speaches).
	VoiceLocal = "local"
	// VoiceOllama: an audio model of the home's Ollama.
	VoiceOllama = "ollama"
	// VoiceGemini: Google's model, with the photo reader's key.
	VoiceGemini = "gemini"
)

// VoiceProviders lists the providers in the order they are offered.
var VoiceProviders = []string{VoiceOff, VoiceLocal, VoiceOllama, VoiceGemini}

// The language hints of speech recognition (VoiceSettings.Language) besides
// a language code: the language of the person who speaks, and no hint.
const (
	VoiceLangPerson = ""
	VoiceLangAuto   = "auto"
)

// VoiceLanguages lists the hints in the order they are offered.
var VoiceLanguages = []string{VoiceLangPerson, VoiceLangAuto, string(LangUK), string(LangRU), string(LangEN)}

// VoiceSettings select who turns voice messages into text (off until the
// owner picks a provider) and how. The local server needs its address
// (LocalURL; LocalModel only when the server asks for one), Ollama a model
// that takes sound (OllamaModel; the address is the photo reader's), Google
// the photo reader's key. Language is the hint given to the model: the
// person's language (VoiceLangPerson), none (VoiceLangAuto) or a language
// code. Fallback lets Google's model take over when the chosen one fails;
// it is off unless asked for, so that no tokens are spent silently.
type VoiceSettings struct {
	Provider    string
	LocalURL    string
	LocalModel  string
	OllamaModel string
	Language    string
	Fallback    bool
}

// On reports whether a provider is picked.
func (v VoiceSettings) On() bool { return v.Provider != VoiceOff }

// DefaultDigestHour and DefaultEveningHour are the hours of the digests
// until the person picks others.
const (
	DefaultDigestHour  = 10
	DefaultEveningHour = 21
)

// DigestStyle is how a person's digests talk.
type DigestStyle string

const (
	// DigestCalm: the plain lines.
	DigestCalm DigestStyle = "calm"
	// DigestLively: a greeting that changes every day, a remark on the
	// weather, a wish at the end, and a warmer tip and joke; the facts stay
	// as they are.
	DigestLively DigestStyle = "lively"
)

// Valid reports whether s is a known style.
func (s DigestStyle) Valid() bool { return s == DigestCalm || s == DigestLively }

// Lively reports whether the digests are lively ("" is calm).
func (s DigestStyle) Lively() bool { return s == DigestLively }

// DigestPart is a part of the morning digest.
type DigestPart string

// The parts of the morning digest, in the order they are told.
const (
	DigestWeather   DigestPart = "weather"
	DigestYesterday DigestPart = "yesterday"
	DigestNow       DigestPart = "now"
	DigestToday     DigestPart = "today"
	// DigestTip, DigestHolidays and DigestFun are written by the
	// assistant's model (when the home has it): a tip for the day from the
	// digest's facts, today's holidays (the city's too), a fact or a joke.
	DigestTip      DigestPart = "tip"
	DigestHolidays DigestPart = "holidays"
	DigestFun      DigestPart = "fun"
	// DigestEvents are the public events of the city of the home that day
	// (concerts, fairs, celebrations), found by the model on the web.
	DigestEvents DigestPart = "events"
	// DigestPlans and DigestShopping tell the home's lists: the plans of
	// the day (the person's own too) and what is still to buy.
	DigestPlans    DigestPart = "plans"
	DigestShopping DigestPart = "shopping"
)

// AI tells the parts a language model writes.
func (p DigestPart) AI() bool {
	return p == DigestTip || p == DigestHolidays || p == DigestFun || p == DigestEvents
}

// Shared tells the AI parts that are the same for everybody of the home:
// they speak of the day and the city, never of a person, so one answer of
// the model serves the whole home that day. The tip is not one: it is
// written from the person's plans and the power of the moment.
func (p DigestPart) Shared() bool {
	return p == DigestHolidays || p == DigestFun || p == DigestEvents
}

// DigestParts lists every part; DefaultDigestParts those of a new digest.
var (
	DigestParts        = []DigestPart{DigestWeather, DigestPlans, DigestShopping, DigestYesterday, DigestNow, DigestToday, DigestTip, DigestHolidays, DigestEvents, DigestFun}
	DefaultDigestParts = []DigestPart{DigestWeather, DigestPlans, DigestShopping, DigestYesterday, DigestNow, DigestToday}
	// EveningParts are the parts of the evening digest, about tomorrow.
	EveningParts        = []DigestPart{DigestWeather, DigestPlans, DigestShopping, DigestToday, DigestTip, DigestHolidays, DigestEvents, DigestFun}
	DefaultEveningParts = []DigestPart{DigestWeather, DigestPlans, DigestShopping, DigestToday}
)

// Valid reports whether p is a known part.
func (p DigestPart) Valid() bool {
	for _, x := range DigestParts {
		if x == p {
			return true
		}
	}
	return false
}

// EveningHas reports whether the person's evening digest has the part.
func (u *User) EveningHas(p DigestPart) bool {
	for _, x := range u.EveningParts {
		if x == p {
			return true
		}
	}
	return false
}

// DigestHas reports whether the person's digest has the part.
func (u *User) DigestHas(p DigestPart) bool {
	for _, x := range u.DigestParts {
		if x == p {
			return true
		}
	}
	return false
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
		UserID:              userID,
		RentCurrency:        CurrencyUAH,
		RentDay:             1,
		RentRemindDays:      3,
		RentEnabled:         true,
		UtilitiesEnabled:    true,
		MeterDay:            31,
		MeterRemindDays:     3,
		NotifyHour:          9,
		UtilitiesRepeatDays: DefaultUtilitiesRepeat,
		HistoryMonths:       DefaultHistoryMonths,
		Meters:              append([]MeterType(nil), MeterTypes...),
		OCR:                 OCRSettings{OllamaEnabled: true},
		Assistant:           AssistantSettings{Provider: "gemini", Memory: AssistantMemoryShort, Links: true},
	}
}

// TracksRent reports whether the rent is followed: the home is rented and
// the rent is known.
func (s *HomeSettings) TracksRent() bool {
	return s.RentEnabled && s.RentAmount > 0
}

// RentTrackedSince is when the rent began to be followed: the later of the
// registration and the moment the rent was switched on.
func (s *HomeSettings) RentTrackedSince(registered time.Time) time.Time {
	return later(registered, s.RentSince)
}

// MetersTrackedSince is when the meter readings began to be followed: the
// later of the registration and the moment the home got its meters.
func (s *HomeSettings) MetersTrackedSince(registered time.Time) time.Time {
	return later(registered, s.MetersSince)
}

// later returns the later of two times (a zero time counts as the earliest).
func later(a, b time.Time) time.Time {
	if b.After(a) {
		return b
	}
	return a
}

// HasMeter reports whether m is one of the meters of the home.
func (s *HomeSettings) HasMeter(m MeterType) bool {
	for _, x := range s.Meters {
		if x == m {
			return true
		}
	}
	return false
}

// SetMeter adds the meter m of MeterTypes to the home or removes it, keeping
// the AllMeterTypes order. The electricity comes in the mode it was in: one
// meter, or the two zones of a day/night meter.
func (s *HomeSettings) SetMeter(m MeterType, on bool) {
	want := make(map[MeterType]bool, len(AllMeterTypes))
	for _, x := range s.Meters {
		want[x] = true
	}
	if m.Electricity() {
		two := s.TwoZone()
		delete(want, MeterElectricity)
		delete(want, MeterElectricityDay)
		delete(want, MeterElectricityNight)
		switch {
		case on && two:
			want[MeterElectricityDay], want[MeterElectricityNight] = true, true
		case on:
			want[MeterElectricity] = true
		}
	} else {
		want[m] = on
	}
	s.setMeters(want)
}

// setMeters keeps the meters of want in the AllMeterTypes order.
func (s *HomeSettings) setMeters(want map[MeterType]bool) {
	out := make([]MeterType, 0, len(AllMeterTypes))
	for _, x := range AllMeterTypes {
		if want[x] {
			out = append(out, x)
		}
	}
	s.Meters = out
}

// TwoZone reports whether the electricity of the home is a two-zone (day
// and night) meter.
func (s *HomeSettings) TwoZone() bool {
	return s.HasMeter(MeterElectricityDay) || s.HasMeter(MeterElectricityNight)
}

// HasKind reports whether the home has the meter m of MeterTypes: the
// electricity in either mode.
func (s *HomeSettings) HasKind(m MeterType) bool {
	if m.Electricity() {
		return s.HasMeter(MeterElectricity) || s.TwoZone()
	}
	return s.HasMeter(m)
}

// SetTwoZone switches the electricity of the home between one meter and the
// day and night registers of a two-zone one; a home without electricity is
// left as it is.
func (s *HomeSettings) SetTwoZone(on bool) {
	if !s.HasKind(MeterElectricity) {
		return
	}
	want := make(map[MeterType]bool, len(AllMeterTypes))
	for _, x := range s.Meters {
		if !x.Electricity() {
			want[x] = true
		}
	}
	if on {
		want[MeterElectricityDay], want[MeterElectricityNight] = true, true
	} else {
		want[MeterElectricity] = true
	}
	s.setMeters(want)
}

// RentDueDate returns the rent due date for the period in loc.
func (s *HomeSettings) RentDueDate(p Period, loc *time.Location) time.Time {
	return p.DayInLocation(s.RentDay, loc)
}

// DefaultUtilitiesRepeat is how often the utilities reminder comes again;
// UtilitiesRepeatChoices are the choices of the settings.
const DefaultUtilitiesRepeat = 3

var UtilitiesRepeatChoices = []int{2, 3, 5, 7}

// UtilitiesDueDate returns the day the utilities of period p are due in loc:
// UtilitiesDay of the month after it. Zero without a reminder.
func (s *HomeSettings) UtilitiesDueDate(p Period, loc *time.Location) time.Time {
	if s.UtilitiesDay <= 0 {
		return time.Time{}
	}
	return p.Next().DayInLocation(s.UtilitiesDay, loc)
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
