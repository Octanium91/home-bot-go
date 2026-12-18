package domain

import "time"

// PaymentKind distinguishes rent from utility bills.
type PaymentKind string

const (
	PaymentRent    PaymentKind = "rent"
	PaymentUtility PaymentKind = "utility"
)

// UtilityCategory classifies utility bills.
type UtilityCategory string

const (
	// CategoryUtilities is one bill (or the sum) for several utilities at
	// once, e.g. what the landlord asks for the month.
	CategoryUtilities   UtilityCategory = "utilities"
	CategoryElectricity UtilityCategory = "electricity"
	CategoryGas         UtilityCategory = "gas"
	CategoryWater       UtilityCategory = "water"
	CategoryHeating     UtilityCategory = "heating"
	CategoryInternet    UtilityCategory = "internet"
	CategoryOther       UtilityCategory = "other"
)

// UtilityCategories lists categories in menu order.
var UtilityCategories = []UtilityCategory{
	CategoryUtilities, CategoryElectricity, CategoryGas, CategoryWater, CategoryHeating, CategoryInternet, CategoryOther,
}

// Valid reports whether c is a known category.
func (c UtilityCategory) Valid() bool {
	for _, x := range UtilityCategories {
		if x == c {
			return true
		}
	}
	return false
}

// PaymentSource records how a payment entered the system.
type PaymentSource string

const (
	SourceManual   PaymentSource = "manual"
	SourceOCR      PaymentSource = "ocr"
	SourceReminder PaymentSource = "reminder"
)

// Payment is a rent payment or a utility bill.
type Payment struct {
	ID     int64
	UserID int64
	Kind   PaymentKind
	// Category is a UtilityCategory for utility payments, "rent" for rent.
	Category string
	// Amount in minor units of Currency.
	Amount   int64
	Currency Currency
	// Period is the month the payment covers.
	Period Period
	PaidAt time.Time
	Note   string
	Source PaymentSource
	// CreatedBy is the user who recorded the payment (0: unknown).
	CreatedBy int64
	CreatedAt time.Time
}

// Money returns the payment amount as Money.
func (p *Payment) Money() Money { return Money{Amount: p.Amount, Currency: p.Currency} }

// PaymentFilter selects payments for reports. From/To are inclusive months.
type PaymentFilter struct {
	UserID int64
	From   Period
	To     Period
	// Kind limits the result to one kind when non-empty.
	Kind PaymentKind
}

// MeterType identifies a utility meter.
type MeterType string

const (
	MeterElectricity MeterType = "electricity"
	// MeterElectricityDay and MeterElectricityNight are the two registers of
	// a two-zone electricity meter (day T1, night T2): a home with one has
	// them instead of MeterElectricity (HomeSettings.TwoZone).
	MeterElectricityDay   MeterType = "electricity_day"
	MeterElectricityNight MeterType = "electricity_night"
	MeterGas              MeterType = "gas"
	MeterColdWater        MeterType = "water_cold"
	MeterHotWater         MeterType = "water_hot"
	MeterHeating          MeterType = "heating"
)

// MeterTypes lists the meters a home picks from, in menu order; the
// electricity of a two-zone meter is MeterElectricity there.
var MeterTypes = []MeterType{MeterElectricity, MeterGas, MeterColdWater, MeterHotWater, MeterHeating}

// AllMeterTypes lists every meter in display order: the two zones of the
// electricity after the one-zone meter.
var AllMeterTypes = []MeterType{MeterElectricity, MeterElectricityDay, MeterElectricityNight, MeterGas, MeterColdWater, MeterHotWater, MeterHeating}

// Valid reports whether m is a known meter type.
func (m MeterType) Valid() bool {
	for _, x := range AllMeterTypes {
		if x == m {
			return true
		}
	}
	return false
}

// Electricity reports whether m is an electricity meter: one zone or one of
// the two of a day/night meter.
func (m MeterType) Electricity() bool {
	return m == MeterElectricity || m == MeterElectricityDay || m == MeterElectricityNight
}

// MeterReading is one meter value for a period.
type MeterReading struct {
	ID      int64
	UserID  int64
	Meter   MeterType
	Value   float64
	Period  Period
	TakenAt time.Time
	// SubmittedAt is set once the user confirmed submission to the provider;
	// SubmittedBy is who confirmed it.
	SubmittedAt *time.Time
	SubmittedBy int64
	Source      PaymentSource
	PhotoFileID string
	// CreatedBy is the user who recorded the reading (0: unknown).
	CreatedBy int64
	CreatedAt time.Time
}

// ReminderKind is the scheduler job family.
type ReminderKind string

const (
	ReminderRent  ReminderKind = "rent"
	ReminderMeter ReminderKind = "meter"
	// ReminderPlan: a plan of the lists at its time (stage i<id>:<date>:<HH:MM>).
	ReminderPlan ReminderKind = "plan"
	// ReminderUtility: the utilities of a month, due around a day of the
	// next one (stages due, repeat:<date>; skip marks "not this month").
	ReminderUtility ReminderKind = "utility"
	// ReminderDigest is the morning digest, ReminderEvening the evening
	// one; their stage is the local date.
	ReminderDigest  ReminderKind = "digest"
	ReminderEvening ReminderKind = "evening"
)

// ReminderStage is the phase of a reminder within a period.
//
// Overdue reminders are sent daily; their reminder_log stage key is
// OverdueStage(date) so each day is recorded separately.
type ReminderStage string

const (
	StageBefore  ReminderStage = "before"
	StageDue     ReminderStage = "due"
	StageOverdue ReminderStage = "overdue"
	StageRepeat  ReminderStage = "repeat"
	StageSkip    ReminderStage = "skip"
)

// UtilityRepeatStage returns the stage of the utilities reminder repeated
// on day.
func UtilityRepeatStage(day time.Time) ReminderStage {
	return ReminderStage(string(StageRepeat) + ":" + day.Format("2006-01-02"))
}

// OverdueStage returns the per-day stage key for overdue reminders.
func OverdueStage(day time.Time) ReminderStage {
	return ReminderStage(string(StageOverdue) + ":" + day.Format("2006-01-02"))
}

// MonthTotals is an aggregate of payments for a single month.
type MonthTotals struct {
	Period Period
	// Rent and Utilities are minor units; Total = Rent + Utilities.
	Rent      int64
	Utilities int64
	Total     int64
	// ByCategory maps utility category -> minor units.
	ByCategory map[string]int64
	Currency   Currency
}
