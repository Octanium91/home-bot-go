// Package aiusage keeps the usage ledger of the models (domain.AIUsage):
// every request to Gemini, Ollama or the local speech server, by the feature that sent it, the
// person and the day, and sums it up for the owner's screen.
package aiusage

import (
	"context"
	"log/slog"
	"sort"
	"time"

	"github.com/Octanium91/home-bot-go/internal/domain"
)

// storeTimeout bounds the write of one usage row: the request is done,
// the ledger must not hold the caller up.
const storeTimeout = 10 * time.Second

// Record adds u to the ledger (one request unless u says otherwise); a nil
// repository records nothing. Failures are logged, never returned: the
// ledger must not break what the model was asked for.
func Record(ctx context.Context, repo domain.AIUsageRepository, log *slog.Logger, u domain.AIUsage) {
	if repo == nil || u.HomeID <= 0 {
		return
	}
	if u.Requests == 0 {
		u.Requests = 1
	}
	if u.Day.IsZero() {
		u.Day = time.Now()
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), storeTimeout)
	defer cancel()
	if err := repo.Add(ctx, u); err != nil && log != nil {
		log.Warn("aiusage: record", "home", u.HomeID, "feature", u.Feature, "err", err)
	}
}

// Local is the home's local date of t, for AIUsage.Day.
func Local(t time.Time, loc *time.Location) time.Time {
	if loc == nil {
		loc = time.UTC
	}
	y, m, d := t.In(loc).Date()
	return time.Date(y, m, d, 0, 0, 0, 0, time.UTC)
}

// Billed reports whether requests to the provider cost money: Ollama and
// the local speech server ("local", stt.ProviderLocal) run on the home's
// own machine.
func Billed(provider string) bool { return provider != "ollama" && provider != "local" }

// Totals is a sum of usage rows.
type Totals struct {
	Requests, Failed, Searches int
	PromptTokens, OutputTokens int64
	// Cost is the estimate in US dollars of the rows with a price; Priced
	// tells whether any row had one.
	Cost   float64
	Priced bool
}

// Tokens is all the tokens of the totals.
func (t Totals) Tokens() int64 { return t.PromptTokens + t.OutputTokens }

func (t *Totals) add(u domain.AIUsage, prices map[string]domain.AIPrice) {
	t.Requests += u.Requests
	t.Failed += u.Failed
	t.Searches += u.Searches
	t.PromptTokens += u.PromptTokens
	t.OutputTokens += u.OutputTokens
	if p, ok := prices[u.Model]; ok && Billed(u.Provider) {
		t.Cost += p.Cost(u)
		t.Priced = true
	}
}

// Person is the usage of one person (ActorID 0: the home itself).
type Person struct {
	ActorID int64
	Totals
}

// ModelUse is the usage of one model.
type ModelUse struct {
	Provider, Model string
	Totals
	// HasPrice tells whether the home set a price for the model.
	HasPrice bool
}

// Summary sums up the usage of a period.
type Summary struct {
	All       Totals
	ByFeature map[domain.AIFeature]Totals
	// People are sorted by tokens, the most first.
	People []Person
	// Models are sorted by tokens, the most first.
	Models []ModelUse
}

// Summarize sums up rows with the prices of the home.
func Summarize(rows []domain.AIUsage, prices map[string]domain.AIPrice) Summary {
	s := Summary{ByFeature: map[domain.AIFeature]Totals{}}
	people := map[int64]*Person{}
	models := map[[2]string]*ModelUse{}
	for _, u := range rows {
		s.All.add(u, prices)
		f := s.ByFeature[u.Feature]
		f.add(u, prices)
		s.ByFeature[u.Feature] = f
		p := people[u.ActorID]
		if p == nil {
			p = &Person{ActorID: u.ActorID}
			people[u.ActorID] = p
		}
		p.add(u, prices)
		k := [2]string{u.Provider, u.Model}
		m := models[k]
		if m == nil {
			_, priced := prices[u.Model]
			m = &ModelUse{Provider: u.Provider, Model: u.Model, HasPrice: priced}
			models[k] = m
		}
		m.add(u, prices)
	}
	for _, p := range people {
		s.People = append(s.People, *p)
	}
	sort.Slice(s.People, func(i, j int) bool {
		if s.People[i].Tokens() != s.People[j].Tokens() {
			return s.People[i].Tokens() > s.People[j].Tokens()
		}
		return s.People[i].ActorID < s.People[j].ActorID
	})
	for _, m := range models {
		s.Models = append(s.Models, *m)
	}
	sort.Slice(s.Models, func(i, j int) bool {
		if s.Models[i].Tokens() != s.Models[j].Tokens() {
			return s.Models[i].Tokens() > s.Models[j].Tokens()
		}
		return s.Models[i].Model < s.Models[j].Model
	})
	return s
}
