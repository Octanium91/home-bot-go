package scheduler

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/Octanium91/home-bot-go/internal/domain"
	"github.com/Octanium91/home-bot-go/internal/weather"
)

// --- fakes of the digest ------------------------------------------------------

type fakeLocations struct{ domain.LocationRepository }

func (fakeLocations) Get(context.Context, int64) (*domain.Location, error) {
	return &domain.Location{City: "Kyiv", Address: "Street 1"}, nil
}

type fakeInverters struct{ domain.InverterRepository }

func (fakeInverters) ListByUser(context.Context, int64) ([]*domain.Inverter, error) {
	return []*domain.Inverter{{ID: 7, Name: "Deye", Enabled: true}}, nil
}

type fakeStates struct {
	domain.InverterStateRepository
	grid bool
}

func (f fakeStates) Days(_ context.Context, _ int64, since, _ time.Time) ([]*domain.InverterDay, error) {
	return []*domain.InverterDay{{Day: since, Outages: 4, OffGridMinutes: 402, LongestOutageMinutes: 146}}, nil
}

func (f fakeStates) GridOutages(context.Context, int64, time.Time, time.Time, time.Time) ([]*domain.GridOutage, error) {
	low := 90
	return []*domain.GridOutage{{SOCMin: &low}}, nil
}

func (f fakeStates) Get(context.Context, int64) (*domain.InverterState, error) {
	since := time.Date(2026, 12, 5, 8, 12, 0, 0, time.UTC)
	st := &domain.InverterState{GridPresent: f.grid, Last: &domain.Telemetry{GridPresent: f.grid, BatterySOC: 76}}
	if !f.grid {
		st.OffGridSince = &since
	}
	return st, nil
}

type fakeWeather struct {
	calls   int
	offsets []int
	// forecast, when set, is told in place of the rainy day.
	forecast *weather.Forecast
}

func (w *fakeWeather) Day(_ context.Context, city string, offset int) (*weather.Forecast, error) {
	w.offsets = append(w.offsets, offset)
	w.calls++
	if w.forecast != nil {
		return w.forecast, nil
	}
	return &weather.Forecast{Place: weather.Place{Name: city}, Code: 61, TempMinC: -2.4, TempMaxC: 3.1, PrecipitationPct: 70, WindMaxMS: 6.4,
		Hours: []weather.Hour{{Hour: 9, TempC: 0}, {Hour: 13, TempC: 2, PrecipitationPct: 80, Code: 61}}}, nil
}

type fakeAdvisor struct {
	asked []string
	// facts are the personal facts of the last request, shared the shared
	// ones.
	facts, shared string
}

func (a *fakeAdvisor) Advise(_ context.Context, ask Advice) map[domain.DigestPart]string {
	a.facts, a.shared = ask.Personal, ask.Shared
	out := map[domain.DigestPart]string{}
	for _, p := range ask.Parts {
		a.asked = append(a.asked, string(p))
		switch p {
		case domain.DigestTip:
			out[p] = "Rain from 12 to 15, take an umbrella."
		case domain.DigestHolidays:
			out[p] = "St. Nicholas Day"
		}
	}
	return out
}

// digestFixture is a home whose owner has the digest at 10:00, with an
// observer at 10:00 too; Kyiv time, the inverter without the grid.
func digestFixture(t *testing.T) (*fixture, *fakeWeather, *fakeAdvisor) {
	t.Helper()
	f := newFixture(t, domain.LangEN, rentOnly(5, 0, 9))
	owner := f.users.users[0]
	owner.DigestEnabled, owner.DigestHour = true, 10
	owner.DigestParts = append([]domain.DigestPart(nil), domain.DefaultDigestParts...)
	f.users.users = append(f.users.users, &domain.User{ID: 2, TelegramID: 43, ChatID: 200, Language: domain.LangEN,
		Timezone: "Europe/Kyiv", Onboarded: true, Role: domain.RoleObserver, HomeID: 1,
		DigestEnabled: true, DigestHour: 10, DigestParts: []domain.DigestPart{domain.DigestToday, domain.DigestTip, domain.DigestHolidays}})
	f.sched.repos.Locations = fakeLocations{}
	f.sched.repos.Inverters = fakeInverters{}
	f.sched.repos.InverterStates = fakeStates{grid: false}
	w, a := &fakeWeather{}, &fakeAdvisor{}
	f.sched.SetWeather(w)
	f.sched.SetAdvisor(a)
	return f, w, a
}

func (f *fixture) digests() []sentMsg {
	var out []sentMsg
	for _, m := range f.notifier.messages() {
		if strings.Contains(m.Text, "Good morning") {
			out = append(out, m)
		}
	}
	return out
}

func TestDigestAtTheHourOnce(t *testing.T) {
	f, w, _ := digestFixture(t)
	ctx := context.Background()
	// 09:50: not yet; 10:05: both; 11:00: not again.
	for _, now := range []time.Time{at(t, "Europe/Kyiv", 2026, 12, 5, 9, 50), at(t, "Europe/Kyiv", 2026, 12, 5, 10, 5),
		at(t, "Europe/Kyiv", 2026, 12, 5, 11, 0)} {
		if err := f.sched.RunOnce(ctx, now); err != nil {
			t.Fatalf("RunOnce at %v: %v", now, err)
		}
	}
	got := f.digests()
	if len(got) != 2 {
		t.Fatalf("digests = %d, want 2 (owner and observer, once)", len(got))
	}
	owner := got[0].Text
	if got[1].ChatID == 100 {
		owner = got[1].Text
	}
	for _, want := range []string{
		"🌅 Good morning!\n📆 Today: Saturday, ",
		"🌧 Kyiv: −2…+3 °C, rain\n☔ precipitation 70% · 💨 wind up to 6.4 m/s",
		"💡 Yesterday: power 17.3 h, without power 6.7 h · outages: 4, the longest 2 h 26 min, the battery went down to 90%",
		"🔦 Now no power since 10:12, battery 76%",
		"📅 Today: the rent is due",
	} {
		if !strings.Contains(owner, want) {
			t.Errorf("owner's digest lacks %q:\n%s", want, owner)
		}
	}
	if w.calls != 1 {
		t.Errorf("weather asked %d times for one home", w.calls)
	}

	// The next day at 14:00 is too late for a 10:00 digest.
	if err := f.sched.RunOnce(ctx, at(t, "Europe/Kyiv", 2026, 12, 6, 14, 0)); err != nil {
		t.Fatal(err)
	}
	if len(f.digests()) != 2 {
		t.Errorf("a digest went out 4 hours late")
	}
}

func TestDigestPartsAndAI(t *testing.T) {
	f, _, a := digestFixture(t)
	if err := f.sched.RunOnce(context.Background(), at(t, "Europe/Kyiv", 2026, 12, 5, 10, 5)); err != nil {
		t.Fatal(err)
	}
	var observer string
	for _, m := range f.digests() {
		if m.ChatID == 200 {
			observer = m.Text
		}
	}
	// The observer chose today (nothing due for who does not record), the
	// tip and the holidays: no weather, yesterday or now.
	if strings.Contains(observer, "Kyiv:") || strings.Contains(observer, "Yesterday") || strings.Contains(observer, "Now") ||
		strings.Contains(observer, "rent") {
		t.Errorf("observer's digest has parts not chosen:\n%s", observer)
	}
	for _, want := range []string{"🤖 Rain from 12 to 15, take an umbrella.", "🎉 Holidays: St. Nicholas Day"} {
		if !strings.Contains(observer, want) {
			t.Errorf("observer's digest lacks %q:\n%s", want, observer)
		}
	}
	// Only the observer asked the model, for their two parts, with the
	// hours of the rest of the day and the city.
	if strings.Join(a.asked, ",") != "tip,holidays" || !strings.Contains(a.facts, "13: 2, 80%, rain;") ||
		strings.Contains(a.facts, "09:") || !strings.Contains(a.facts, "The home is in Kyiv") ||
		!strings.HasSuffix(a.facts, "Worth a tip that day: rain likely; no grid power now.\n") {
		t.Errorf("asked %v with facts:\n%s", a.asked, a.facts)
	}
	// The holidays are the home's: asked with the day and the city alone.
	if a.shared != "The digest is about TODAY, Saturday 2026-12-05.\nThe home is in Kyiv (time zone Europe/Kyiv).\n" {
		t.Errorf("shared facts:\n%s", a.shared)
	}
}

func TestDigestOffSendsNothing(t *testing.T) {
	f, w, _ := digestFixture(t)
	for _, u := range f.users.users {
		u.DigestEnabled = false
	}
	if err := f.sched.RunOnce(context.Background(), at(t, "Europe/Kyiv", 2026, 12, 5, 10, 5)); err != nil {
		t.Fatal(err)
	}
	if len(f.digests()) != 0 || w.calls != 0 {
		t.Errorf("digests %d, weather calls %d with the digest off", len(f.digests()), w.calls)
	}
}

type fakeItems struct{ domain.ItemRepository }

func (fakeItems) List(_ context.Context, f domain.ItemFilter) ([]*domain.HomeItem, error) {
	if f.Kind == domain.ItemShopping {
		return []*domain.HomeItem{{Text: "milk"}, {Text: "bread"}}, nil
	}
	switch f.From.Day() {
	case 5:
		return []*domain.HomeItem{{Text: "Guests", Date: f.From, Time: 18 * 60}, {Text: "Call grandma", Date: f.From, Time: -1}}, nil
	case 6:
		return []*domain.HomeItem{{Text: "Movie night", Date: f.From, Time: 19 * 60}}, nil
	}
	return nil, nil
}

func TestDigestTellsTheLists(t *testing.T) {
	f, _, a := digestFixture(t)
	f.sched.repos.Items = fakeItems{}
	owner := f.users.users[0]
	owner.DigestParts = append(owner.DigestParts, domain.DigestPlans, domain.DigestShopping, domain.DigestTip)
	if err := f.sched.RunOnce(context.Background(), at(t, "Europe/Kyiv", 2026, 12, 5, 10, 5)); err != nil {
		t.Fatal(err)
	}
	var text string
	for _, m := range f.digests() {
		if m.ChatID == 100 {
			text = m.Text
		}
	}
	for _, want := range []string{"📅 Today: 18:00 Guests; Call grandma", "🛒 Don't forget to buy: milk, bread"} {
		if !strings.Contains(text, want) {
			t.Errorf("digest lacks %q:\n%s", want, text)
		}
	}
	if !strings.Contains(a.facts, "The family's plans that day: 18:00 Guests; Call grandma.") {
		t.Errorf("the tip's facts lack the plans:\n%s", a.facts)
	}
}

func TestEveningDigestIsAboutTomorrow(t *testing.T) {
	f, w, a := digestFixture(t)
	f.sched.repos.Items = fakeItems{}
	for _, u := range f.users.users {
		u.DigestEnabled = false
	}
	owner := f.users.users[0]
	owner.EveningEnabled, owner.EveningHour = true, 21
	owner.EveningParts = []domain.DigestPart{domain.DigestWeather, domain.DigestPlans, domain.DigestShopping, domain.DigestHolidays}
	ctx := context.Background()
	for _, h := range []int{20, 21, 22} {
		if err := f.sched.RunOnce(ctx, at(t, "Europe/Kyiv", 2026, 12, 5, h, 5)); err != nil {
			t.Fatal(err)
		}
	}
	var evening []sentMsg
	for _, m := range f.notifier.messages() {
		if strings.Contains(m.Text, "Good evening") {
			evening = append(evening, m)
		}
	}
	if len(evening) != 1 || len(f.digests()) != 0 {
		t.Fatalf("evening digests %d, morning %d", len(evening), len(f.digests()))
	}
	text := evening[0].Text
	for _, want := range []string{"🌙 Good evening!\n📆 Tomorrow: Sunday, ", "Kyiv: −2…+3 °C", "📅 Tomorrow: 19:00 Movie night",
		"🛒 Don't forget to buy: milk, bread\n\n🎉 Holidays: St. Nicholas Day"} {
		if !strings.Contains(text, want) {
			t.Errorf("evening digest lacks %q:\n%s", want, text)
		}
	}
	// No power of yesterday or now, nothing due today, in the evening.
	if strings.Contains(text, "Yesterday") || strings.Contains(text, "Now") || strings.Contains(text, "rent") {
		t.Errorf("evening digest tells today's things:\n%s", text)
	}
	if len(w.offsets) != 1 || w.offsets[0] != 1 {
		t.Errorf("weather asked for %v, want tomorrow", w.offsets)
	}
	// The holidays alone: the shared facts, about tomorrow, without the
	// plans of the person; no tip, no personal facts.
	if !strings.Contains(a.shared, "The digest is about TOMORROW, Sunday 2026-12-06") || strings.Contains(a.shared, "Movie night") || a.facts != "" {
		t.Errorf("facts for the model:\n%s\n%s", a.shared, a.facts)
	}
}
