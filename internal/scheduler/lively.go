package scheduler

import (
	"hash/fnv"
	"math/rand/v2"
	"strconv"
	"time"

	"github.com/Octanium91/home-bot-go/internal/domain"
	"github.com/Octanium91/home-bot-go/internal/weather"
)

// lively.go is the lively style of the digests (domain.DigestLively, a
// person's choice in their digest settings): the greeting, the line of a
// day without news, a remark on the weather, the line of a day with the
// power on all along and a wish at the end come from pools of hand-written
// lines (locales/lively.<lang>.json: "lively.<pool>_1", "_2", ...), one a
// day. The pick depends only on the day, the person and the pool, so a
// digest sent again says the same; every line of a pool comes once in as
// many days as it has lines, never the same two days running. No model is
// asked for any of it: the style costs nothing. The facts (numbers, times,
// outages, the rent, the meters) keep their plain lines.

// Pools of the lively lines.
const (
	poolHelloMorning   = "lively.hello_am"
	poolHelloEvening   = "lively.hello_pm"
	poolNothingMorning = "lively.nothing_am"
	poolNothingEvening = "lively.nothing_pm"
	poolByeMorning     = "lively.bye_am"
	poolByeEvening     = "lively.bye_pm"
	poolPowerAllDay    = "lively.power_all"
	poolWeather        = "lively.wx_" // + weatherMood
)

// poolSize is how many lines the pool has: "_1" to "_n" in English, which
// every language has as well (the catalogue test).
func (s *Scheduler) poolSize(pool string) int {
	n := 0
	for s.tr.Has(domain.LangEN, pool+"_"+strconv.Itoa(n+1)) {
		n++
	}
	return n
}

// lively returns the line of the pool for person on day, in lang; "" for
// an empty pool.
func (s *Scheduler) lively(lang domain.Language, pool string, day time.Time, person int64, data ...map[string]any) string {
	n := s.poolSize(pool)
	if n == 0 {
		return ""
	}
	return s.tr.T(lang, pool+"_"+strconv.Itoa(pick(n, day, person, pool)+1), data...)
}

// pick chooses one of n lines for the day (a local date), the person and
// the pool: the days go in cycles of n, each cycle a shuffle of the n
// lines of its own, and the first day of a cycle never repeats the last of
// the one before.
func pick(n int, day time.Time, person int64, pool string) int {
	if n <= 1 {
		return 0
	}
	d := civilDay(day)
	if n == 2 {
		// Two lines take turns.
		return int((d + int64(seed(person, pool, 0)%2)) % 2)
	}
	cycle, pos := floorDiv(d, int64(n)), int(floorMod(d, int64(n)))
	perm := shuffle(n, person, pool, cycle)
	if prev := shuffle(n, person, pool, cycle-1); perm[0] == prev[n-1] {
		// The swap touches the first two only, so the last line of the
		// cycle before (n > 2) is the same whichever way it went.
		perm[0], perm[1] = perm[1], perm[0]
	}
	return perm[pos]
}

// civilDay numbers the calendar date of t (its own zone) from 1970-01-01.
func civilDay(t time.Time) int64 {
	return time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, time.UTC).Unix() / 86400
}

func shuffle(n int, person int64, pool string, cycle int64) []int {
	r := rand.New(rand.NewPCG(seed(person, pool, cycle), 0x9e3779b97f4a7c15))
	return r.Perm(n)
}

func seed(person int64, pool string, cycle int64) uint64 {
	h := fnv.New64a()
	h.Write([]byte(strconv.FormatInt(person, 10) + "|" + pool + "|" + strconv.FormatInt(cycle, 10)))
	return h.Sum64()
}

func floorDiv(a, b int64) int64 {
	q := a / b
	if a%b != 0 && (a < 0) != (b < 0) {
		q--
	}
	return q
}

func floorMod(a, b int64) int64 { return a - floorDiv(a, b)*b }

// weatherMood is what the remark on the weather of the day speaks of, the
// first that holds; "" for a day without anything to remark.
func weatherMood(w *weather.Forecast) string {
	kind, _ := weather.Kind(w.Code)
	switch {
	case kind == "thunderstorm":
		return "storm"
	case kind == "freezing_rain":
		return "ice"
	case kind == "snow":
		return "snow"
	case kind == "rain" || kind == "drizzle" || w.PrecipitationPct >= 60:
		return "rain"
	case w.TempMinC <= frostC:
		return "frost"
	case w.TempMaxC >= heatC:
		return "heat"
	case w.WindMaxMS >= strongWindMS:
		return "wind"
	case kind == "fog":
		return "fog"
	case kind == "clear":
		return "clear"
	}
	return ""
}
