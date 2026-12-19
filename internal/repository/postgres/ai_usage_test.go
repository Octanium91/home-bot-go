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

// TestAILimits: the limits of a home are kept with its settings, the sums
// they are checked against count the paid providers only, and a limit
// reached is noted once a period.
func TestAILimits(t *testing.T) {
	db := newTestDB(t)
	u := db.newUser(t, 1)
	repo := db.repos.AIUsage
	day := time.Date(2026, 12, 19, 0, 0, 0, 0, time.UTC)
	add := func(d time.Time, actor int64, provider string, requests, searches int) {
		t.Helper()
		mustNoErr(t, "add", repo.Add(db.ctx, domain.AIUsage{HomeID: u.ID, ActorID: actor, Day: d, Feature: domain.AIAssistant,
			Provider: provider, Model: "m", Requests: requests, Searches: searches}))
	}
	add(day, u.ID, "gemini", 4, 1)
	add(day, 0, "gemini", 2, 2)
	add(day, u.ID, "ollama", 50, 0)
	add(day, u.ID, "local", 7, 0)
	add(day.AddDate(0, 0, -3), u.ID, "gemini", 10, 5)
	add(day.AddDate(0, -1, 0), u.ID, "gemini", 100, 100) // the month before
	add(day.AddDate(0, 0, 1), u.ID, "gemini", 9, 9)      // tomorrow

	used, err := repo.Used(db.ctx, u.ID, u.ID, day)
	mustNoErr(t, "used", err)
	if want := (domain.AIUsed{HomeDay: 6, HomeMonth: 16, PersonDay: 4, SearchesMonth: 8}); used != want {
		t.Errorf("used = %+v, want %+v", used, want)
	}
	if empty, err := repo.Used(db.ctx, u.ID+1000, 0, day); err != nil || empty != (domain.AIUsed{}) {
		t.Errorf("a home without rows = %+v, %v", empty, err)
	}

	for i, want := range []bool{true, false} {
		first, err := repo.LimitNotice(db.ctx, u.ID, domain.AILimitHomeDay, day)
		mustNoErr(t, "notice", err)
		if first != want {
			t.Errorf("notice %d: first = %v", i, first)
		}
	}
	if first, _ := repo.LimitNotice(db.ctx, u.ID, domain.AILimitHomeDay, day.AddDate(0, 0, 1)); !first {
		t.Error("another day is told again")
	}
	if first, _ := repo.LimitNotice(db.ctx, u.ID, domain.AILimitSearches, day); !first {
		t.Error("another limit is told again")
	}

	s := domain.DefaultHomeSettings(u.ID)
	s.AILimits = domain.AILimits{HomeDay: 100, HomeMonth: 2000, PersonDay: 20, SearchesMonth: 50}
	mustNoErr(t, "save", db.repos.HomeSettings.Upsert(db.ctx, s))
	got, err := db.repos.HomeSettings.Get(db.ctx, u.ID)
	mustNoErr(t, "get", err)
	if got.AILimits != s.AILimits {
		t.Errorf("limits = %+v", got.AILimits)
	}
}
