package domain

import (
	"context"
	"time"
)

// AIFeature is what a model was asked for, in the usage ledger.
type AIFeature string

// The features that ask models.
const (
	AIAssistant AIFeature = "assistant" // questions to the assistant
	AIDigest    AIFeature = "digest"    // the AI parts of the digests
	AIOCR       AIFeature = "ocr"       // photos of meters and bills
	AIVoice     AIFeature = "voice"     // voice messages to text
	AILearning  AIFeature = "learning"  // PDF receipt layouts and service names
)

// AIFeatures lists the features in the order they are shown.
var AIFeatures = []AIFeature{AIAssistant, AIDigest, AIOCR, AIVoice, AILearning}

// Valid reports whether f is a known feature.
func (f AIFeature) Valid() bool {
	for _, x := range AIFeatures {
		if x == f {
			return true
		}
	}
	return false
}

// AIUsage is what one or more requests to a model cost a home on a day: by
// whom (ActorID 0 is the home itself: digests, the scheduler), for what
// and with which provider and model. Day is the home's local date (its
// time of day is ignored).
type AIUsage struct {
	HomeID       int64
	ActorID      int64
	Day          time.Time
	Feature      AIFeature
	Provider     string
	Model        string
	Requests     int
	Failed       int
	PromptTokens int64
	OutputTokens int64
	Searches     int
}

// Tokens is all the tokens of the usage.
func (u AIUsage) Tokens() int64 { return u.PromptTokens + u.OutputTokens }

// AIPrice is the price a home's owner set for a model, in US dollars: per
// million prompt and output tokens, per thousand searches.
type AIPrice struct {
	Model                 string
	Input, Output, Search float64
}

// Cost is what u costs at the price p.
func (p AIPrice) Cost(u AIUsage) float64 {
	return float64(u.PromptTokens)/1e6*p.Input + float64(u.OutputTokens)/1e6*p.Output + float64(u.Searches)/1e3*p.Search
}

// AILocalProviders are the providers that run on the home's own machine
// (Ollama, the local speech server): their requests cost nothing and no
// limit counts or stops them.
var AILocalProviders = []string{"ollama", "local"}

// AILimits are the limits the owner of a home set for the requests to the
// paid providers (those not in AILocalProviders), counted from the usage
// ledger: requests of the home a day and a month, of one person a day, and
// requests with Google Search a month. 0 is no limit, the default. The
// days and months are the home's local ones.
type AILimits struct {
	HomeDay, HomeMonth, PersonDay, SearchesMonth int
}

// MaxAILimit is the largest limit that can be set.
const MaxAILimit = 1_000_000

// AILimitKind names one limit.
type AILimitKind string

// The limits.
const (
	AILimitHomeDay   AILimitKind = "home_day"
	AILimitHomeMonth AILimitKind = "home_month"
	AILimitPersonDay AILimitKind = "person_day"
	AILimitSearches  AILimitKind = "searches_month"
)

// AILimitKinds lists the limits in the order they are shown.
var AILimitKinds = []AILimitKind{AILimitHomeDay, AILimitHomeMonth, AILimitPersonDay, AILimitSearches}

// Monthly reports whether the limit counts a month (else a day).
func (k AILimitKind) Monthly() bool { return k == AILimitHomeMonth || k == AILimitSearches }

// Any reports whether a limit is set.
func (l AILimits) Any() bool { return l != AILimits{} }

// Valid reports whether every limit is within 0..MaxAILimit.
func (l AILimits) Valid() bool {
	for _, k := range AILimitKinds {
		if v := l.Of(k); v < 0 || v > MaxAILimit {
			return false
		}
	}
	return true
}

// Of returns the limit of the kind (0: none).
func (l AILimits) Of(k AILimitKind) int {
	switch k {
	case AILimitHomeDay:
		return l.HomeDay
	case AILimitHomeMonth:
		return l.HomeMonth
	case AILimitPersonDay:
		return l.PersonDay
	case AILimitSearches:
		return l.SearchesMonth
	}
	return 0
}

// Set sets the limit of the kind.
func (l *AILimits) Set(k AILimitKind, v int) {
	switch k {
	case AILimitHomeDay:
		l.HomeDay = v
	case AILimitHomeMonth:
		l.HomeMonth = v
	case AILimitPersonDay:
		l.PersonDay = v
	case AILimitSearches:
		l.SearchesMonth = v
	}
}

// AIUsed is what a home has used of its limits: the requests to the paid
// providers of the home today and this month, of one person today, and the
// requests with a search this month.
type AIUsed struct {
	HomeDay, HomeMonth, PersonDay, SearchesMonth int
}

// Of returns the use counted against the limit of the kind.
func (u AIUsed) Of(k AILimitKind) int { return AILimits(u).Of(k) }

// Reached returns the limit on requests that u has reached: the month's
// first, then the day's, then the person's (person tells whether the
// request is a person's: the home's own requests have no such limit); ""
// when another request may go. The search limit is asked with
// SearchReached.
func (l AILimits) Reached(u AIUsed, person bool) AILimitKind {
	switch {
	case l.HomeMonth > 0 && u.HomeMonth >= l.HomeMonth:
		return AILimitHomeMonth
	case l.HomeDay > 0 && u.HomeDay >= l.HomeDay:
		return AILimitHomeDay
	case person && l.PersonDay > 0 && u.PersonDay >= l.PersonDay:
		return AILimitPersonDay
	}
	return ""
}

// SearchReached reports whether no more requests with a search may go
// this month.
func (l AILimits) SearchReached(u AIUsed) bool {
	return l.SearchesMonth > 0 && u.SearchesMonth >= l.SearchesMonth
}

// AIUsageRepository is the usage ledger of the models (ai_usage.go). Its
// rows are pruned after AIUsageMonths with the journal.
type AIUsageRepository interface {
	// Add adds u to the row of its day, person, feature, provider and model.
	Add(ctx context.Context, u AIUsage) error
	// List returns the rows of the home for the days from..to (dates,
	// inclusive).
	List(ctx context.Context, homeID int64, from, to time.Time) ([]AIUsage, error)
	// Prices returns the prices the home set, by model.
	Prices(ctx context.Context, homeID int64) (map[string]AIPrice, error)
	// SetPrice stores the price of p.Model for the home.
	SetPrice(ctx context.Context, homeID int64, p AIPrice) error
	// DeletePrice forgets the price of the model; no error when unknown.
	DeletePrice(ctx context.Context, homeID int64, model string) error
	// Used sums what counts against the limits of the home (AILimits) on
	// day and in its month so far: the requests to the paid providers, of
	// the home and of the person actorID, and those with a search.
	Used(ctx context.Context, homeID, actorID int64, day time.Time) (AIUsed, error)
	// LimitNotice notes that the home was told about the limit reached in
	// the period (the day, or the first day of the month); it reports true
	// the first time only, so the home is told once.
	LimitNotice(ctx context.Context, homeID int64, kind AILimitKind, period time.Time) (bool, error)
}

// AIUsageMonths is how long the usage ledger is kept, whatever the history
// retention of the home: the sums of a year stay comparable.
const AIUsageMonths = 13
