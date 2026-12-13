package scheduler

import (
	"context"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Octanium91/home-bot-go/internal/domain"
	"github.com/Octanium91/home-bot-go/internal/weather"
)

func TestPickRotates(t *testing.T) {
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	for n := 1; n <= 10; n++ {
		for _, person := range []int64{1, 2, 124} {
			prev := -1
			seen := map[int]int{}
			for d := 0; d < 40*n; d++ {
				day := start.AddDate(0, 0, d)
				got := pick(n, day, person, "lively.hello_am")
				if got < 0 || got >= n {
					t.Fatalf("n=%d: pick = %d", n, got)
				}
				if again := pick(n, day, person, "lively.hello_am"); again != got {
					t.Fatalf("n=%d: the pick of a day changed: %d, then %d", n, got, again)
				}
				if n > 1 && got == prev {
					t.Errorf("n=%d person %d: line %d two days running at %s", n, person, got, day.Format(time.DateOnly))
				}
				prev = got
				seen[got]++
			}
			// Every line comes as often as the others (40 cycles; the
			// window need not start a cycle).
			for i := 0; i < n; i++ {
				if seen[i] < 39 || seen[i] > 41 {
					t.Errorf("n=%d person %d: line %d came %d times in %d days, want about 40", n, person, i, seen[i], 40*n)
				}
			}
		}
	}
}

func TestPickTheDayIsLocal(t *testing.T) {
	kyiv, err := time.LoadLocation("Europe/Kyiv")
	if err != nil {
		t.Skip(err)
	}
	// 00:30 in Kyiv is still the day before in UTC: the date of the home counts.
	local := time.Date(2026, 12, 6, 0, 30, 0, 0, kyiv)
	if pick(10, local, 1, "p") != pick(10, time.Date(2026, 12, 6, 0, 0, 0, 0, time.UTC), 1, "p") {
		t.Error("the pick follows the UTC date, not the home's")
	}
}

func TestLivelyPools(t *testing.T) {
	f := newFixture(t, domain.LangEN, rentOnly(5, 0, 9))
	s := f.sched
	for _, pool := range []string{poolHelloMorning, poolHelloEvening, poolNothingMorning, poolNothingEvening,
		poolByeMorning, poolByeEvening, poolPowerAllDay} {
		if s.poolSize(pool) < 2 {
			t.Errorf("pool %s has %d lines", pool, s.poolSize(pool))
		}
	}
	moods := []string{"storm", "ice", "snow", "rain", "frost", "heat", "wind", "fog", "clear"}
	for _, m := range moods {
		if s.poolSize(poolWeather+m) < 2 {
			t.Errorf("weather pool %s has %d lines", m, s.poolSize(poolWeather+m))
		}
	}
	for _, lang := range domain.Languages {
		for _, m := range moods {
			for i := 1; i <= s.poolSize(poolWeather+m); i++ {
				if !s.tr.Has(lang, poolWeather+m+"_"+strconv.Itoa(i)) {
					t.Errorf("%s lacks %s%s_%d", lang, poolWeather, m, i)
				}
			}
		}
	}
	for _, c := range []struct {
		w    weather.Forecast
		mood string
	}{
		{weather.Forecast{Code: 95}, "storm"},
		{weather.Forecast{Code: 66}, "ice"},
		{weather.Forecast{Code: 73}, "snow"},
		{weather.Forecast{Code: 3, PrecipitationPct: 70}, "rain"},
		{weather.Forecast{Code: 0, TempMinC: -15}, "frost"},
		{weather.Forecast{Code: 2, TempMaxC: 33}, "heat"},
		{weather.Forecast{Code: 3, WindMaxMS: 17}, "wind"},
		{weather.Forecast{Code: 45}, "fog"},
		{weather.Forecast{Code: 0, TempMaxC: 20}, "clear"},
		{weather.Forecast{Code: 3, TempMaxC: 12}, ""},
	} {
		if got := weatherMood(&c.w); got != c.mood {
			t.Errorf("weatherMood(%+v) = %q, want %q", c.w, got, c.mood)
		}
	}
}

// messagesTo are the texts sent to the chat.
func (f *fixture) messagesTo(chat int64) []string {
	var out []string
	for _, m := range f.notifier.messages() {
		if m.ChatID == chat {
			out = append(out, m.Text)
		}
	}
	return out
}

func TestLivelyDigest(t *testing.T) {
	f, _, _ := digestFixture(t)
	owner := f.users.users[0]
	owner.DigestStyle = domain.DigestLively
	ctx := context.Background()
	for _, day := range []int{5, 6} {
		if err := f.sched.RunOnce(ctx, at(t, "Europe/Kyiv", 2026, 12, day, 10, 5)); err != nil {
			t.Fatal(err)
		}
	}
	var texts []string
	for _, m := range f.messagesTo(100) {
		if strings.Contains(m, "📆 Today:") {
			texts = append(texts, m)
		}
	}
	if len(texts) != 2 {
		t.Fatalf("the owner got %d digests, want 2", len(texts))
	}
	first, second := texts[0], texts[1]
	// The facts keep their plain lines.
	for _, want := range []string{
		"📆 Today: Saturday, ",
		"🌧 Kyiv: −2…+3 °C, rain\n☔ precipitation 70% · 💨 wind up to 6.4 m/s",
		"💡 Yesterday: power 17.3 h, without power 6.7 h · outages: 4, the longest 2 h 26 min, the battery went down to 90%",
		"🔦 Now no power since 10:12, battery 76%",
		"📅 Today: the rent is due",
	} {
		if !strings.Contains(first, want) {
			t.Errorf("lively digest lacks %q:\n%s", want, first)
		}
	}
	greeting := func(text string) string { return strings.SplitN(text, "\n", 2)[0] }
	if greeting(first) == greeting(second) {
		t.Errorf("the same greeting two days running: %q", greeting(first))
	}
	hellos := map[string]bool{}
	for i := 1; i <= f.sched.poolSize(poolHelloMorning); i++ {
		hellos[f.sched.tr.T(domain.LangEN, poolHelloMorning+"_"+strconv.Itoa(i))] = true
	}
	if !hellos[greeting(first)] {
		t.Errorf("the first line %q is not a morning greeting", greeting(first))
	}
	// No tip was chosen: a remark on the rain, and a wish at the end
	// (no joke either).
	rain := []string{f.sched.tr.T(domain.LangEN, "lively.wx_rain_1"), f.sched.tr.T(domain.LangEN, "lively.wx_rain_2")}
	if !strings.Contains(first, rain[0]) && !strings.Contains(first, rain[1]) {
		t.Errorf("no remark on the rain:\n%s", first)
	}
	last := first[strings.LastIndex(first, "\n\n")+2:]
	byes := map[string]bool{}
	for i := 1; i <= f.sched.poolSize(poolByeMorning); i++ {
		byes[f.sched.tr.T(domain.LangEN, poolByeMorning+"_"+strconv.Itoa(i))] = true
	}
	if !byes[last] {
		t.Errorf("the digest does not end with a wish: %q", last)
	}

	// The observer stayed calm: the plain title, no wish.
	calm := f.messagesTo(200)
	if len(calm) == 0 || !strings.HasPrefix(calm[0], "🌅 Good morning!\n📆 Today: Saturday, ") {
		t.Fatalf("calm digest changed: %q", calm)
	}
	for bye := range byes {
		if strings.Contains(calm[0], bye) {
			t.Errorf("calm digest has a wish:\n%s", calm[0])
		}
	}
}

func TestLivelyYieldsToTipAndJoke(t *testing.T) {
	f, _, _ := digestFixture(t)
	s := f.sched
	r := &domain.User{ID: 9, Language: domain.LangEN, Role: domain.RoleObserver, DigestStyle: domain.DigestLively,
		DigestParts: []domain.DigestPart{domain.DigestWeather, domain.DigestTip, domain.DigestFun, domain.DigestYesterday}}
	day := time.Date(2026, 12, 5, 0, 0, 0, 0, time.UTC)
	facts := digestFacts{now: day.Add(10 * time.Hour), day: day, city: "Kyiv",
		forecast:  &weather.Forecast{Code: 0, TempMinC: 1, TempMaxC: 8},
		yesterday: []inverterDay{{name: "Deye", day: &domain.InverterDay{}, totalInverter: 1}}}
	written := map[domain.DigestPart]string{domain.DigestTip: "Sunny all day.", domain.DigestFun: "A joke."}
	text := s.digestText(r, facts, personLists{}, written, morningDigest)
	for i := 1; i <= s.poolSize(poolWeather+"clear"); i++ {
		if strings.Contains(text, s.tr.T(domain.LangEN, poolWeather+"clear_"+strconv.Itoa(i))) {
			t.Errorf("a remark on the weather next to the tip:\n%s", text)
		}
	}
	if !strings.HasSuffix(text, "A joke.") {
		t.Errorf("the joke does not end the digest:\n%s", text)
	}
	// The power on all day is told the lively way.
	if strings.Contains(text, s.tr.T(domain.LangEN, "notify.digest.yesterday_all")+"\n") ||
		!strings.Contains(text, s.lively(domain.LangEN, poolPowerAllDay, day, r.ID)) {
		t.Errorf("power of yesterday:\n%s", text)
	}

	// Without the tip, the remark comes; without anything, a lively "nothing".
	text = s.digestText(r, facts, personLists{}, map[domain.DigestPart]string{domain.DigestFun: "A joke."}, morningDigest)
	if !strings.Contains(text, s.lively(domain.LangEN, poolWeather+"clear", day, r.ID)) {
		t.Errorf("no remark on the clear sky:\n%s", text)
	}
	empty := &domain.User{ID: 9, Language: domain.LangEN, Role: domain.RoleObserver, DigestStyle: domain.DigestLively}
	text = s.digestText(empty, digestFacts{now: day, day: day}, personLists{}, nil, eveningDigest)
	if want := s.lively(domain.LangEN, poolNothingEvening, day, 9); !strings.HasSuffix(text, want) ||
		!strings.Contains(text, "📆 Tomorrow:") {
		t.Errorf("lively evening with nothing:\n%s", text)
	}
}

func TestDigestVoltageLine(t *testing.T) {
	f, _, _ := digestFixture(t)
	s := f.sched
	v := func(x float64) *float64 { return &x }
	r := &domain.User{ID: 9, Language: domain.LangUK, Role: domain.RoleObserver, DigestParts: []domain.DigestPart{domain.DigestYesterday}}
	day := time.Date(2026, 12, 5, 0, 0, 0, 0, time.UTC)
	facts := func(d *domain.InverterDay) digestFacts {
		return digestFacts{now: day, day: day, yesterday: []inverterDay{{name: "Deye", day: d, totalInverter: 1}}}
	}
	text := s.digestText(r, facts(&domain.InverterDay{Outages: 2, OffGridMinutes: 120, LongestOutageMinutes: 70,
		GridVoltageMin: v(184.4), GridVoltageMax: v(235.6), VoltageEpisodes: 2}), personLists{}, nil, morningDigest)
	if !strings.Contains(text, "\n🔌 Напруга мережі вчора: 184–236 В (норма 207–253 В), поза нормою 2 рази") {
		t.Errorf("no voltage line:\n%s", text)
	}
	// A day within the norm says nothing of it.
	text = s.digestText(r, facts(&domain.InverterDay{GridVoltageMin: v(212), GridVoltageMax: v(236)}), personLists{}, nil, morningDigest)
	if strings.Contains(text, "🔌") {
		t.Errorf("a voltage line for a day within the norm:\n%s", text)
	}
}
