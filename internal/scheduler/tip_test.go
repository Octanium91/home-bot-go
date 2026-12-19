package scheduler

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Octanium91/home-bot-go/internal/domain"
	"github.com/Octanium91/home-bot-go/internal/weather"
)

func TestTipReasons(t *testing.T) {
	kyiv, err := time.LoadLocation("Europe/Kyiv")
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 5, 10, 5, 0, 0, kyiv)
	day := time.Date(2026, 12, 5, 0, 0, 0, 0, kyiv)
	calm := func() *weather.Forecast {
		return &weather.Forecast{Code: 3, TempMinC: 2, TempMaxC: 8, PrecipitationPct: 20, WindMaxMS: 5,
			Hours: []weather.Hour{{Hour: 8, PrecipitationPct: 90, Code: 61}, {Hour: 12, PrecipitationPct: 10, Code: 3}, {Hour: 18, PrecipitationPct: 45, Code: 3}}}
	}
	power := func(grid bool, charge int, answering bool) []inverterNow {
		return []inverterNow{{state: &domain.InverterState{Last: &domain.Telemetry{GridPresent: grid, BatterySOC: charge}}, answering: answering}}
	}
	plan := func(minute int) personLists {
		return personLists{plans: []*domain.HomeItem{{Text: "Guests", Date: day, Time: minute}}}
	}
	cases := []struct {
		name    string
		evening bool
		weather func(w *weather.Forecast)
		present []inverterNow
		lists   personLists
		want    []tipReason
	}{
		// The rain of 08:00 is over at 10:05; 45% at 18:00 is no reason.
		{name: "a quiet day"},
		{name: "a quiet day with the grid on", present: power(true, 80, true)},
		{name: "a plan alone", lists: plan(12 * 60)},
		{name: "a plan without a time", lists: plan(-1)},
		// The evening digest is about the whole of tomorrow.
		{name: "rain in the morning of tomorrow", evening: true, want: []tipReason{tipRain}},
		{name: "rain ahead", weather: func(w *weather.Forecast) { w.Hours[1].PrecipitationPct = 60 }, want: []tipReason{tipRain}},
		{name: "rain just under", weather: func(w *weather.Forecast) { w.Hours[1].PrecipitationPct = 59 }},
		{name: "snow ahead", weather: func(w *weather.Forecast) { w.Hours[1] = weather.Hour{Hour: 12, PrecipitationPct: 70, Code: 73} }, want: []tipReason{tipSnow}},
		{name: "snow not likely", weather: func(w *weather.Forecast) { w.Hours[1] = weather.Hour{Hour: 12, PrecipitationPct: 30, Code: 73} }},
		{name: "a thunderstorm", weather: func(w *weather.Forecast) { w.Hours[2].Code = 95 }, want: []tipReason{tipStorm}},
		{name: "freezing rain", weather: func(w *weather.Forecast) { w.Hours[2].Code = 66 }, want: []tipReason{tipIce}},
		{name: "a plan in the rain", lists: plan(18*60 + 30), want: []tipReason{tipPlanWeather}},
		{name: "a plan in a dry hour", lists: plan(12 * 60)},
		{name: "frost", weather: func(w *weather.Forecast) { w.TempMinC = -10 }, want: []tipReason{tipFrost}},
		{name: "heat", weather: func(w *weather.Forecast) { w.TempMaxC = 30 }, want: []tipReason{tipHeat}},
		{name: "wind", weather: func(w *weather.Forecast) { w.WindMaxMS = 15 }, want: []tipReason{tipWind}},
		{name: "wind just under", weather: func(w *weather.Forecast) { w.WindMaxMS = 14.9 }},
		// Without the hours the figures of the day speak.
		{name: "the day without hours", weather: func(w *weather.Forecast) { w.Hours, w.PrecipitationPct, w.Code = nil, 80, 61 }, want: []tipReason{tipRain}},
		{name: "a blackout", present: power(false, 76, true), want: []tipReason{tipBlackout}},
		{name: "a low battery", present: power(true, 30, true), want: []tipReason{tipLowBattery}},
		{name: "a blackout on a low battery", present: power(false, 12, true), want: []tipReason{tipBlackout, tipLowBattery}},
		// An inverter that does not answer tells nothing sure.
		{name: "a silent inverter", present: power(false, 5, false)},
		{name: "several at once", weather: func(w *weather.Forecast) { w.Hours[1].PrecipitationPct, w.WindMaxMS = 80, 20 }, present: power(false, 76, true),
			want: []tipReason{tipRain, tipWind, tipBlackout}},
	}
	for _, c := range cases {
		f := digestFacts{now: now, day: day, evening: c.evening, forecast: calm(), present: c.present}
		if c.weather != nil {
			c.weather(f.forecast)
		}
		if got := tipReasons(f, c.lists); !slices.Equal(got, c.want) {
			t.Errorf("%s: reasons = %q, want %q", c.name, got, c.want)
		}
	}
	// Without a forecast and the power: nothing.
	if got := tipReasons(digestFacts{now: now, day: day}, plan(12*60)); got != nil {
		t.Errorf("no facts: reasons = %q", got)
	}
	if got := tipBrief([]tipReason{tipRain, tipBlackout}); got != "Worth a tip that day: rain likely; no grid power now.\n" || tipBrief(nil) != "" {
		t.Errorf("brief = %q", got)
	}
}

func TestAdvisedParts(t *testing.T) {
	all := []domain.DigestPart{domain.DigestWeather, domain.DigestTip, domain.DigestHolidays, domain.DigestEvents, domain.DigestFun}
	city := digestFacts{city: "Kyiv"}
	if got := advisedParts(all, city, []tipReason{tipRain}); !slices.Equal(got, all[1:]) {
		t.Errorf("with a reason and a city = %v", got)
	}
	if got := advisedParts(all, city, nil); !slices.Equal(got, all[2:]) {
		t.Errorf("without a reason = %v", got)
	}
	// The events of a city nobody named cannot be found.
	if got := advisedParts(all, digestFacts{}, nil); !slices.Equal(got, []domain.DigestPart{domain.DigestHolidays, domain.DigestFun}) {
		t.Errorf("without a city = %v", got)
	}
	if got := advisedParts([]domain.DigestPart{domain.DigestWeather, domain.DigestTip}, city, nil); got != nil {
		t.Errorf("a tip alone without a reason = %v", got)
	}
}

func TestDigestHasNoTipWithoutAReason(t *testing.T) {
	f, w, a := digestFixture(t)
	// A quiet day: overcast, dry, the grid on.
	w.forecast = &weather.Forecast{Code: 3, TempMinC: 2, TempMaxC: 8, PrecipitationPct: 10, WindMaxMS: 4,
		Hours: []weather.Hour{{Hour: 13, TempC: 7, PrecipitationPct: 10, Code: 3}}}
	f.sched.repos.InverterStates = fakeStates{grid: true}
	if err := f.sched.RunOnce(context.Background(), at(t, "Europe/Kyiv", 2026, 12, 5, 10, 5)); err != nil {
		t.Fatal(err)
	}
	var observer string
	for _, m := range f.digests() {
		if m.ChatID == 200 {
			observer = m.Text
		}
	}
	// The observer chose the tip and the holidays: the model is asked for
	// the holidays alone, with no personal facts, and the digest has no tip.
	if strings.Join(a.asked, ",") != "holidays" || a.facts != "" {
		t.Errorf("asked %v with facts %q", a.asked, a.facts)
	}
	if strings.Contains(observer, "🤖") || !strings.Contains(observer, "🎉 Holidays: St. Nicholas Day") {
		t.Errorf("observer's digest:\n%s", observer)
	}
}
