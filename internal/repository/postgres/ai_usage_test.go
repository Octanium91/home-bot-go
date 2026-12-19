package postgres

import (
	"testing"
	"time"

	"github.com/Octanium91/home-bot-go/internal/domain"
)

func TestAIUsageLedger(t *testing.T) {
	db := newTestDB(t)
	u := db.newUser(t, 1)
	repo := db.repos.AIUsage
	day := time.Date(2026, 12, 19, 0, 0, 0, 0, time.UTC)
	add := func(x domain.AIUsage) {
		t.Helper()
		x.HomeID, x.Day = u.ID, day
		mustNoErr(t, "add", repo.Add(db.ctx, x))
	}
	// The same day, person, feature and model add up in one row.
	add(domain.AIUsage{ActorID: u.ID, Feature: domain.AIOCR, Provider: "gemini", Model: "flash", Requests: 1, PromptTokens: 800, OutputTokens: 30})
	add(domain.AIUsage{ActorID: u.ID, Feature: domain.AIOCR, Provider: "gemini", Model: "flash", Requests: 1, Failed: 1})
	add(domain.AIUsage{Feature: domain.AIDigest, Provider: "gemini", Model: "flash", Requests: 1, Searches: 1, PromptTokens: 500})
	mustErrIs(t, "unknown feature", repo.Add(db.ctx, domain.AIUsage{HomeID: u.ID, Day: day, Feature: "chess"}), domain.ErrValidation)

	rows, err := repo.List(db.ctx, u.ID, day, day)
	mustNoErr(t, "list", err)
	if len(rows) != 2 {
		t.Fatalf("rows = %+v", rows)
	}
	byFeature := map[domain.AIFeature]domain.AIUsage{}
	for _, r := range rows {
		byFeature[r.Feature] = r
	}
	if o := byFeature[domain.AIOCR]; o.Requests != 2 || o.Failed != 1 || o.PromptTokens != 800 || o.OutputTokens != 30 || !o.Day.Equal(day) {
		t.Errorf("ocr = %+v", o)
	}
	if d := byFeature[domain.AIDigest]; d.ActorID != 0 || d.Searches != 1 {
		t.Errorf("digest = %+v", d)
	}
	if rows, _ := repo.List(db.ctx, u.ID, day.AddDate(0, 0, 1), day.AddDate(0, 0, 2)); len(rows) != 0 {
		t.Errorf("another day = %+v", rows)
	}

	mustNoErr(t, "price", repo.SetPrice(db.ctx, u.ID, domain.AIPrice{Model: "flash", Input: 0.3, Output: 2.5, Search: 35}))
	mustNoErr(t, "price again", repo.SetPrice(db.ctx, u.ID, domain.AIPrice{Model: "flash", Input: 0.25, Output: 2}))
	prices, err := repo.Prices(db.ctx, u.ID)
	mustNoErr(t, "prices", err)
	if p := prices["flash"]; len(prices) != 1 || p.Input != 0.25 || p.Output != 2 || p.Search != 0 {
		t.Errorf("prices = %+v", prices)
	}
	mustNoErr(t, "forget", repo.DeletePrice(db.ctx, u.ID, "flash"))
	if prices, _ = repo.Prices(db.ctx, u.ID); len(prices) != 0 {
		t.Errorf("after forgetting = %+v", prices)
	}
}
