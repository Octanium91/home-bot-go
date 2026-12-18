package postgres

import (
	"testing"

	"github.com/Octanium91/home-bot-go/internal/domain"
)

func TestUtilitiesReminderSettings(t *testing.T) {
	db := newTestDB(t)
	u := db.newUser(t, 1)
	s := domain.DefaultHomeSettings(u.ID)
	s.UtilitiesRepeatDays = 0 // the default
	mustNoErr(t, "upsert", db.repos.HomeSettings.Upsert(db.ctx, s))
	got, err := db.repos.HomeSettings.Get(db.ctx, u.ID)
	mustNoErr(t, "get", err)
	if got.UtilitiesDay != 0 || got.UtilitiesRepeatDays != domain.DefaultUtilitiesRepeat {
		t.Fatalf("defaults = %d / %d", got.UtilitiesDay, got.UtilitiesRepeatDays)
	}
	got.UtilitiesDay, got.UtilitiesRepeatDays = 12, 5
	mustNoErr(t, "upsert", db.repos.HomeSettings.Upsert(db.ctx, got))
	if again, _ := db.repos.HomeSettings.Get(db.ctx, u.ID); again.UtilitiesDay != 12 || again.UtilitiesRepeatDays != 5 {
		t.Errorf("stored = %d / %d", again.UtilitiesDay, again.UtilitiesRepeatDays)
	}
	// A new user's evening digest tells what is due tomorrow.
	if !u.EveningHas(domain.DigestToday) {
		t.Errorf("evening parts = %v", u.EveningParts)
	}
}
