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
}

// AIUsageMonths is how long the usage ledger is kept, whatever the history
// retention of the home: the sums of a year stay comparable.
const AIUsageMonths = 13
