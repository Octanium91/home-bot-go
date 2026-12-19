package aiusage

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/Octanium91/home-bot-go/internal/domain"
)

type memRepo struct {
	domain.AIUsageRepository
	added []domain.AIUsage
	err   error
}

func (m *memRepo) Add(_ context.Context, u domain.AIUsage) error {
	m.added = append(m.added, u)
	return m.err
}

func TestRecord(t *testing.T) {
	Record(context.Background(), nil, nil, domain.AIUsage{HomeID: 1, Feature: domain.AIOCR}) // no ledger: nothing, no panic
	m := &memRepo{}
	Record(context.Background(), m, nil, domain.AIUsage{HomeID: 0, Feature: domain.AIOCR})
	Record(context.Background(), m, nil, domain.AIUsage{HomeID: 1, Feature: domain.AIOCR, PromptTokens: 10})
	m.err = errors.New("down")
	Record(context.Background(), m, nil, domain.AIUsage{HomeID: 1, Feature: domain.AIVoice, Requests: 3})
	if len(m.added) != 2 || m.added[0].Requests != 1 || m.added[0].Day.IsZero() || m.added[1].Requests != 3 {
		t.Errorf("added = %+v", m.added)
	}
}

func TestLocal(t *testing.T) {
	kyiv, err := time.LoadLocation("Europe/Kyiv")
	if err != nil {
		t.Skip(err)
	}
	// 23:30 UTC on the 18th is already the 19th in Kyiv.
	got := Local(time.Date(2026, 12, 18, 23, 30, 0, 0, time.UTC), kyiv)
	if !got.Equal(time.Date(2026, 12, 19, 0, 0, 0, 0, time.UTC)) {
		t.Errorf("local day = %v", got)
	}
}

func TestSummarize(t *testing.T) {
	day := time.Date(2026, 12, 19, 0, 0, 0, 0, time.UTC)
	rows := []domain.AIUsage{
		{ActorID: 1, Day: day, Feature: domain.AIAssistant, Provider: "gemini", Model: "flash", Requests: 3, PromptTokens: 2_000_000, OutputTokens: 100_000},
		{ActorID: 2, Day: day, Feature: domain.AIOCR, Provider: "gemini", Model: "flash", Requests: 1, Failed: 1},
		{ActorID: 0, Day: day, Feature: domain.AIDigest, Provider: "gemini", Model: "pro", Requests: 2, PromptTokens: 1000, OutputTokens: 200, Searches: 2},
		{ActorID: 2, Day: day, Feature: domain.AIOCR, Provider: "ollama", Model: "flash", Requests: 4, PromptTokens: 5_000_000},
	}
	prices := map[string]domain.AIPrice{"flash": {Model: "flash", Input: 0.30, Output: 2.50}}
	s := Summarize(rows, prices)
	if s.All.Requests != 10 || s.All.Failed != 1 || s.All.Searches != 2 || s.All.Tokens() != 7_101_200 {
		t.Errorf("all = %+v", s.All)
	}
	// Only the billed flash rows cost: 2M × 0.30 + 0.1M × 2.50 = 0.85; the
	// local Ollama rows and the model without a price do not.
	if !s.All.Priced || s.All.Cost < 0.8499 || s.All.Cost > 0.8501 {
		t.Errorf("cost = %v", s.All.Cost)
	}
	if ocr := s.ByFeature[domain.AIOCR]; ocr.Requests != 5 || ocr.Cost != 0 {
		t.Errorf("ocr = %+v", ocr)
	}
	if d := s.ByFeature[domain.AIDigest]; d.Priced || d.Searches != 2 {
		t.Errorf("digest = %+v", d)
	}
	if len(s.People) != 3 || s.People[0].ActorID != 2 || s.People[1].ActorID != 1 {
		t.Errorf("people = %+v", s.People)
	}
	if len(s.Models) != 3 || s.Models[0].Provider != "ollama" || !s.Models[1].HasPrice || s.Models[2].HasPrice {
		t.Errorf("models = %+v", s.Models)
	}
}

func TestPriceCost(t *testing.T) {
	p := domain.AIPrice{Input: 1, Output: 2, Search: 35}
	if got := p.Cost(domain.AIUsage{PromptTokens: 500_000, OutputTokens: 250_000, Searches: 10}); got < 1.3499 || got > 1.3501 {
		t.Errorf("cost = %v", got)
	}
}

// TestBilled: what runs on the home's own machine costs nothing, whatever
// price somebody set for a model of the same name.
func TestBilled(t *testing.T) {
	for provider, want := range map[string]bool{"gemini": true, "ollama": false, "local": false} {
		if Billed(provider) != want {
			t.Errorf("Billed(%q) = %v", provider, !want)
		}
	}
	rows := []domain.AIUsage{
		{HomeID: 1, Feature: domain.AIVoice, Provider: "local", Model: "whisper", Requests: 4},
		{HomeID: 1, Feature: domain.AIVoice, Provider: "gemini", Model: "whisper", Requests: 1, PromptTokens: 1_000_000},
	}
	s := Summarize(rows, map[string]domain.AIPrice{"whisper": {Model: "whisper", Input: 2}})
	if v := s.ByFeature[domain.AIVoice]; v.Requests != 5 || v.Cost != 2 || len(s.Models) != 2 {
		t.Errorf("summary = %+v", s)
	}
	for _, m := range s.Models {
		if m.Provider == "local" && (m.Priced || m.Cost != 0) {
			t.Errorf("the local server is billed: %+v", m)
		}
	}
}
