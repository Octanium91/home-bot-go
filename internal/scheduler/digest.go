package scheduler

import (
	"context"
	"errors"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/Octanium91/home-bot-go/internal/domain"
	"github.com/Octanium91/home-bot-go/internal/weather"
)

// digest.go sends the digests: in the morning about today, in the evening
// about tomorrow. Each person of the home who switched one on gets it at
// their hour (local to the home) with the parts they chose: the weather in
// the city of the home, the plans of the day and what is still to buy, and
// in the morning how the power was yesterday, the power and the battery now
// and, for whoever records, what is due today (the rent, the meter
// readings); a tip, the holidays, the events of the city and a fact or a
// joke written by the assistant's model. Each goes out at most once a day
// (the reminder log, kind "digest" or "evening", the local date as the
// stage), and within digestLate of the hour: a bot that was down all
// morning sends no morning digest at night.

// digestLate is how long after its hour a missed digest still goes out.
const digestLate = 3 * time.Hour

// Weather tells the weather of today (offset 0) or tomorrow (1) in a city
// (weather.Client).
type Weather interface {
	Day(ctx context.Context, city string, offset int) (*weather.Forecast, error)
}

// digestKind is the morning digest or the evening one.
type digestKind struct {
	log domain.ReminderKind
	// offset is the day the digest is about: today (0) or tomorrow (1).
	offset int
	on     func(*domain.User) bool
	hour   func(*domain.User) int
	parts  func(*domain.User) []domain.DigestPart
}

var (
	morningDigest = digestKind{log: domain.ReminderDigest, offset: 0,
		on: func(u *domain.User) bool { return u.DigestEnabled }, hour: func(u *domain.User) int { return u.DigestHour },
		parts: func(u *domain.User) []domain.DigestPart { return u.DigestParts }}
	eveningDigest = digestKind{log: domain.ReminderEvening, offset: 1,
		on: func(u *domain.User) bool { return u.EveningEnabled }, hour: func(u *domain.User) int { return u.EveningHour },
		parts: func(u *domain.User) []domain.DigestPart { return u.EveningParts }}
)

// has tells whether person u's digest of this kind has the part.
func (k digestKind) has(u *domain.User, p domain.DigestPart) bool {
	for _, x := range k.parts(u) {
		if x == p {
			return true
		}
	}
	return false
}

// evening tells the digest about tomorrow.
func (k digestKind) evening() bool { return k.offset > 0 }

// SetWeather gives the digest the weather; nil leaves it out.
func (s *Scheduler) SetWeather(w Weather) { s.weather = w }

// Advisor writes the parts of the digest a language model writes (the
// assistant's model of the home, telegram.Bot): a tip for the day from the
// facts of the digest, the holidays and the events of the day, a fact or a
// joke (domain.DigestPart.AI). A part it cannot write (no model, a
// failure, nothing sure to say) is missing from the result.
//
// The parts that are the same for everybody of the home
// (domain.DigestPart.Shared) are written once a day and reused, from
// Advice.Shared alone; the tip is written for the person, from
// Advice.Personal.
type Advisor interface {
	Advise(ctx context.Context, a Advice) map[domain.DigestPart]string
}

// Advice is what the Advisor is asked: the AI parts of one person's digest.
type Advice struct {
	Home, Person *domain.User
	Lang         domain.Language
	// Day is the day the digest is about (local midnight), Evening the
	// evening digest (about tomorrow).
	Day     time.Time
	Evening bool
	// Shared are the facts for the parts everybody of the home shares: the
	// day and the city, nothing of a person. Personal are the facts for the
	// tip: the weather hour by hour, the power, the person's plans and what
	// the tip is about.
	Shared, Personal string
	Parts            []domain.DigestPart
}

// SetAdvisor gives the digest its writer of tips and jokes; nil leaves
// them out.
func (s *Scheduler) SetAdvisor(a Advisor) { s.advisor = a }

// processDigest sends the digests of the home of u that are due at now,
// the morning ones and the evening ones.
func (s *Scheduler) processDigest(ctx context.Context, u *domain.User, now time.Time) error {
	members, err := s.repos.Users.Members(ctx, u.ID, false)
	if err != nil {
		return fmt.Errorf("people of the home: %w", err)
	}
	return errors.Join(s.processKind(ctx, u, members, now, morningDigest), s.processKind(ctx, u, members, now, eveningDigest))
}

// processKind sends the digests of one kind of the home of u due at now.
func (s *Scheduler) processKind(ctx context.Context, u *domain.User, members []*domain.User, now time.Time, k digestKind) error {
	loc := u.Location()
	local := now.In(loc)
	stage := domain.ReminderStage("day:" + local.Format(time.DateOnly))
	var (
		due         []*domain.User
		errs        []error
		needWeather bool
	)
	for _, m := range members {
		if !m.Active() || !m.Onboarded || m.ChatID == 0 || !k.on(m) {
			continue
		}
		at := time.Date(local.Year(), local.Month(), local.Day(), k.hour(m), 0, 0, 0, loc)
		if local.Before(at) || !local.Before(at.Add(digestLate)) {
			continue
		}
		// Already sent today: nothing is read or asked again for it.
		sent, err := s.repos.ReminderLog.WasSent(ctx, m.ID, k.log, domain.PeriodOf(local), stage)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		if sent {
			continue
		}
		due = append(due, m)
		needWeather = needWeather || k.has(m, domain.DigestWeather) || k.has(m, domain.DigestTip)
	}
	if len(due) == 0 {
		return errors.Join(errs...)
	}
	facts := s.digestFacts(ctx, u, local, needWeather, k)
	for _, r := range due {
		lists := s.digestLists(ctx, u, r, facts.day, k)
		// The tip only on a day with a reason for one (tip.go).
		reasons := tipReasons(facts, lists)
		ai := advisedParts(k.parts(r), facts, reasons)
		var written map[domain.DigestPart]string
		if s.advisor != nil && len(ai) > 0 {
			a := Advice{Home: u, Person: r, Lang: r.Lang(), Day: facts.day, Evening: k.evening(), Shared: facts.sharedBrief(), Parts: ai}
			if slices.Contains(ai, domain.DigestTip) {
				a.Personal = facts.brief() + lists.brief() + tipBrief(reasons)
			}
			written = s.advisor.Advise(ctx, a)
		}
		text := s.digestText(r, facts, lists, written, k)
		if err := s.deliver(ctx, u, r, k.log, domain.PeriodOf(local), stage, text, nil); err != nil {
			errs = append(errs, fmt.Errorf("%s digest to user %d: %w", k.log, r.ID, err))
		}
	}
	return errors.Join(errs...)
}

// personLists are a person's plans of the day and what is still to buy:
// the home's items and their own.
type personLists struct {
	plans    []*domain.HomeItem
	shopping []*domain.HomeItem
	evening  bool
}

// digestLists reads the lists of person r of the home of u for day (a
// local date); nothing without the lists.
func (s *Scheduler) digestLists(ctx context.Context, u, r *domain.User, day time.Time, k digestKind) personLists {
	l := personLists{evening: k.evening()}
	if s.repos.Items == nil {
		return l
	}
	date := time.Date(day.Year(), day.Month(), day.Day(), 0, 0, 0, 0, time.UTC)
	if k.has(r, domain.DigestPlans) || k.has(r, domain.DigestTip) {
		plans, err := s.repos.Items.List(ctx, domain.ItemFilter{HomeID: u.ID, Viewer: r.ID, Kind: domain.ItemPlan, From: date, To: date})
		if err != nil {
			s.logger.Warn("scheduler: the plans of the digest", "user_id", r.ID, "err", err)
		}
		l.plans = plans
	}
	if k.has(r, domain.DigestShopping) {
		shop, err := s.repos.Items.List(ctx, domain.ItemFilter{HomeID: u.ID, Viewer: r.ID, Kind: domain.ItemShopping})
		if err != nil {
			s.logger.Warn("scheduler: the shopping list of the digest", "user_id", r.ID, "err", err)
		}
		l.shopping = shop
	}
	return l
}

// planText renders a plan of the day: its time first when it has one.
func planText(i *domain.HomeItem) string {
	if i.HasTime() {
		return fmt.Sprintf("%02d:%02d %s", i.Time/60, i.Time%60, i.Text)
	}
	return i.Text
}

// brief tells the person's plans of the day to the model of the tip.
func (l personLists) brief() string {
	if len(l.plans) == 0 {
		return ""
	}
	names := make([]string, len(l.plans))
	for i, p := range l.plans {
		names[i] = planText(p)
	}
	return "The family's plans that day: " + strings.Join(names, "; ") + ".\n"
}

// maxDigestShopping bounds the entries of the shopping list a digest names.
const maxDigestShopping = 15

// digestFacts are what the digests of one home tell, read once for all of
// its people.
type digestFacts struct {
	now time.Time
	// day is the day the digest is about (local midnight): today or
	// tomorrow.
	day       time.Time
	evening   bool
	city      string
	forecast  *weather.Forecast
	yesterday []inverterDay
	present   []inverterNow
	// rentDue and rentOverdueDays: the rent of the month is due today, or
	// unpaid since that many days; metersDue: today is the last day of the
	// readings, not submitted yet.
	rentDue         bool
	rentOverdueDays int
	metersDue       bool
	// utilitiesDue: the utilities of utilitiesPeriod are due on the day;
	// utilitiesLate: they are not recorded since utilitiesDate (morning).
	utilitiesDue    bool
	utilitiesLate   bool
	utilitiesPeriod domain.Period
	utilitiesDate   time.Time
}

type inverterDay struct {
	name          string
	day           *domain.InverterDay
	lowestCharge  int
	knownLowest   bool
	totalInverter int
}

type inverterNow struct {
	name       string
	state      *domain.InverterState
	answering  bool
	gridSince  *time.Time
	inverterOf int
}

// digestFacts reads the facts of the home of u (the weather only when
// needWeather); what cannot be read is left out of the digest (logged).
func (s *Scheduler) digestFacts(ctx context.Context, u *domain.User, local time.Time, needWeather bool, k digestKind) digestFacts {
	loc := local.Location()
	f := digestFacts{now: local, evening: k.evening(),
		day: time.Date(local.Year(), local.Month(), local.Day(), 0, 0, 0, 0, loc).AddDate(0, 0, k.offset)}
	if l, err := s.repos.Locations.Get(ctx, u.ID); err == nil {
		f.city = strings.TrimSpace(l.City)
	}
	if f.city != "" && s.weather != nil && needWeather {
		w, err := s.weather.Day(ctx, f.city, k.offset)
		if err != nil {
			s.logger.Warn("scheduler: the weather of the digest", "user_id", u.ID, "err", err)
		} else {
			f.forecast = w
		}
	}
	if k.evening() {
		// The evening digest is about tomorrow: no power of yesterday or
		// now; what is due tomorrow.
		s.dueFacts(ctx, u, &f)
		return f
	}
	invs, err := s.repos.Inverters.ListByUser(ctx, u.ID)
	if err != nil {
		s.logger.Warn("scheduler: the inverters of the digest", "user_id", u.ID, "err", err)
	}
	today := time.Date(local.Year(), local.Month(), local.Day(), 0, 0, 0, 0, loc)
	yesterday := today.AddDate(0, 0, -1)
	for _, inv := range invs {
		name := inv.Name
		if strings.TrimSpace(name) == "" {
			name = inv.Model
		}
		days, err := s.repos.InverterStates.Days(ctx, inv.ID, yesterday, yesterday)
		if err == nil && len(days) == 1 {
			d := inverterDay{name: name, day: days[0], totalInverter: len(invs)}
			if outs, err := s.repos.InverterStates.GridOutages(ctx, inv.ID, yesterday, today, local); err == nil {
				for _, o := range outs {
					for _, p := range []*int{o.SOCMin, o.SOCEnd} {
						if p != nil && (!d.knownLowest || *p < d.lowestCharge) {
							d.lowestCharge, d.knownLowest = *p, true
						}
					}
				}
			}
			f.yesterday = append(f.yesterday, d)
		}
		if st, err := s.repos.InverterStates.Get(ctx, inv.ID); err == nil && st.Last != nil {
			f.present = append(f.present, inverterNow{name: name, state: st, answering: st.ConsecutiveErrors == 0,
				gridSince: st.OffGridSince, inverterOf: len(invs)})
		}
	}
	s.dueFacts(ctx, u, &f)
	return f
}

// dueFacts reads what is due on the day of the digest (f.day): the rent,
// the last day of the meters, the utilities; the morning one also what is
// overdue (the evening one tells tomorrow only).
func (s *Scheduler) dueFacts(ctx context.Context, u *domain.User, f *digestFacts) {
	settings, err := s.repos.HomeSettings.Get(ctx, u.ID)
	if err != nil {
		return
	}
	loc := f.day.Location()
	p := domain.PeriodOf(f.day)
	if settings.TracksRent() {
		due := settings.RentDueDate(p, loc)
		if days := daysBetween(dateOf(due), f.day); days == 0 || (days > 0 && !f.evening) {
			if paid, err := s.repos.Payments.HasRentForPeriod(ctx, u.ID, p); err == nil && !paid {
				f.rentDue, f.rentOverdueDays = days == 0, days
			}
		}
	}
	if len(settings.Meters) > 0 && sameDate(settings.MeterDueDate(p, loc), f.day) {
		if done, err := s.repos.MeterReadings.HasSubmittedForPeriod(ctx, u.ID, p); err == nil && !done {
			f.metersDue = true
		}
	}
	bills := p.Prev()
	due := settings.UtilitiesDueDate(bills, loc)
	if !settings.UtilitiesEnabled || due.IsZero() {
		return
	}
	days := daysBetween(due, f.day)
	if days < 0 || (days > 0 && f.evening) {
		return
	}
	paid, err := s.repos.Payments.List(ctx, domain.PaymentFilter{UserID: u.ID, From: bills, To: bills, Kind: domain.PaymentUtility})
	if err != nil || len(paid) > 0 {
		return
	}
	if skipped, err := s.repos.ReminderLog.WasSent(ctx, u.ID, domain.ReminderUtility, bills, domain.StageSkip); err != nil || skipped {
		return
	}
	f.utilitiesDue, f.utilitiesLate = days == 0, days > 0
	f.utilitiesPeriod, f.utilitiesDate = bills, due
}

// digestText renders the digest for one person, with the parts they chose
// and what the model wrote of them.
func (s *Scheduler) digestText(r *domain.User, f digestFacts, l personLists, written map[domain.DigestPart]string, k digestKind) string {
	lang, role := r.Lang(), r.Role
	t := func(id string, data ...map[string]any) string { return s.tr.T(lang, id, data...) }
	area := "notify.digest."
	if k.evening() {
		area = "notify.evening."
	}
	// The digest is told in blocks parted by an empty line: the day, the
	// weather with the tip, the plans and duties, the power, the holidays
	// and the city, the joke.
	var blocks [][]string
	var lines []string
	block := func() {
		if len(lines) > 0 {
			blocks = append(blocks, lines)
			lines = nil
		}
	}
	said := map[domain.DigestPart]bool{}
	say := func(p domain.DigestPart) {
		if text := strings.TrimSpace(written[p]); text != "" && k.has(r, p) {
			lines = append(lines, t("notify.digest."+string(p), map[string]any{"Text": text}))
			said[p] = true
		}
	}
	// The lively style (lively.go): its lines, one of a pool a day.
	lively := r.DigestStyle.Lively()
	vary := func(morning, evening string) string {
		pool := morning
		if k.evening() {
			pool = evening
		}
		return s.lively(lang, pool, f.day, r.ID)
	}
	day := map[string]any{"Weekday": t("notify.weekday_" + strconv.Itoa(int(f.day.Weekday()))), "Date": s.formatDate(lang, f.day)}
	if hello := vary(poolHelloMorning, poolHelloEvening); lively && hello != "" {
		lines = append(lines, hello, t(area+"day", day))
	} else {
		lines = append(lines, t(area+"title", day))
	}
	block()

	if w := f.forecast; w != nil && k.has(r, domain.DigestWeather) {
		kind, icon := weather.Kind(w.Code)
		lines = append(lines, t("notify.digest.weather", map[string]any{
			"Icon": icon, "City": f.city, "Min": temp(w.TempMinC), "Max": temp(w.TempMaxC),
			"Kind": t("notify.weather." + kind), "Rain": w.PrecipitationPct, "Wind": number(lang, w.WindMaxMS),
		}))
	}
	say(domain.DigestTip)
	if w := f.forecast; lively && w != nil && k.has(r, domain.DigestWeather) && !said[domain.DigestTip] {
		// A remark on the weather when no tip speaks of it already.
		if mood := weatherMood(w); mood != "" {
			if line := s.lively(lang, poolWeather+mood, f.day, r.ID); line != "" {
				lines = append(lines, line)
			}
		}
	}
	block()

	if k.has(r, domain.DigestPlans) && len(l.plans) > 0 {
		names := make([]string, len(l.plans))
		for i, p := range l.plans {
			names[i] = planText(p)
		}
		lines = append(lines, t(area+"plans", map[string]any{"Items": strings.Join(names, "; ")}))
	}
	if k.has(r, domain.DigestShopping) && len(l.shopping) > 0 {
		var names []string
		for i, it := range l.shopping {
			if i == maxDigestShopping {
				names = append(names, "…")
				break
			}
			names = append(names, it.Text)
		}
		lines = append(lines, t("notify.digest.shopping", map[string]any{"Items": strings.Join(names, ", ")}))
	}
	if role.Records() && k.has(r, domain.DigestToday) {
		var todo []string
		switch {
		case f.rentDue:
			todo = append(todo, t("notify.digest.todo_rent"))
		case f.rentOverdueDays > 0:
			todo = append(todo, s.tr.N(lang, "notify.digest.todo_rent_overdue", f.rentOverdueDays))
		}
		if f.metersDue {
			todo = append(todo, t("notify.digest.todo_meters"))
		}
		util := map[string]any{"Period": s.periodName(lang, f.utilitiesPeriod), "DueDate": s.formatDate(lang, f.utilitiesDate)}
		switch {
		case f.utilitiesDue:
			todo = append(todo, t("notify.digest.todo_utilities", util))
		case f.utilitiesLate:
			todo = append(todo, t("notify.digest.todo_utilities_late", util))
		}
		if len(todo) > 0 {
			lines = append(lines, t(area+"today", map[string]any{"Items": strings.Join(todo, "; ")}))
		}
	}
	block()

	for _, y := range f.yesterday {
		if !k.has(r, domain.DigestYesterday) {
			break
		}
		d := y.day
		prefix := ""
		if y.totalInverter > 1 {
			prefix = y.name + ": "
		}
		span := 24 * 60
		off := min(d.OffGridMinutes, span)
		if d.Outages == 0 && off == 0 {
			line := t("notify.digest.yesterday_all")
			if v := s.lively(lang, poolPowerAllDay, f.day, r.ID); lively && v != "" {
				line = v
			}
			lines = append(lines, prefix+line)
			if v := s.voltageLine(lang, d); v != "" {
				lines = append(lines, prefix+v)
			}
			continue
		}
		line := prefix + t("notify.digest.yesterday", map[string]any{
			"On": number(lang, float64(span-off)/60), "Off": number(lang, float64(off)/60), "Outages": d.Outages,
			"Longest": s.duration(lang, time.Duration(d.LongestOutageMinutes)*time.Minute),
		})
		if y.knownLowest {
			line += t("notify.digest.lowest", map[string]any{"Charge": y.lowestCharge})
		}
		lines = append(lines, line)
		if v := s.voltageLine(lang, d); v != "" {
			lines = append(lines, prefix+v)
		}
	}

	for _, n := range f.present {
		if !k.has(r, domain.DigestNow) {
			break
		}
		prefix := ""
		if n.inverterOf > 1 {
			prefix = n.name + ": "
		}
		last := n.state.Last
		switch {
		case !n.answering:
			lines = append(lines, prefix+t("notify.digest.now_silent"))
		case last.GridPresent:
			lines = append(lines, prefix+t("notify.digest.now_on", map[string]any{"Charge": last.BatterySOC}))
		case n.gridSince != nil:
			lines = append(lines, prefix+t("notify.digest.now_off", map[string]any{
				"Since": n.gridSince.In(f.now.Location()).Format("15:04"), "Charge": last.BatterySOC}))
		default:
			lines = append(lines, prefix+t("notify.digest.now_off_unknown", map[string]any{"Charge": last.BatterySOC}))
		}
	}
	block()
	say(domain.DigestHolidays)
	say(domain.DigestEvents)
	block()
	say(domain.DigestFun)
	block()
	switch {
	case len(blocks) == 1:
		nothing := t(area + "nothing")
		if v := vary(poolNothingMorning, poolNothingEvening); lively && v != "" {
			nothing = v
		}
		blocks = append(blocks, []string{nothing})
	case lively && !said[domain.DigestFun]:
		// A wish at the end, unless a joke ends the digest already.
		if bye := vary(poolByeMorning, poolByeEvening); bye != "" {
			blocks = append(blocks, []string{bye})
		}
	}
	out := make([]string, len(blocks))
	for i, b := range blocks {
		out[i] = strings.Join(b, "\n")
	}
	return strings.Join(out, "\n\n")
}

// sharedBrief tells the model what the parts everybody of the home shares
// need (the holidays, the events of the city, the fun): the day the digest
// is about and where the home is. Nothing of a person, and nothing that
// changes within the day: one answer serves the whole home.
func (f digestFacts) sharedBrief() string {
	var b strings.Builder
	if f.evening {
		fmt.Fprintf(&b, "The digest is about TOMORROW, %s: write everything for that day.\n", f.day.Format("Monday 2006-01-02"))
	} else {
		fmt.Fprintf(&b, "The digest is about TODAY, %s.\n", f.day.Format("Monday 2006-01-02"))
	}
	if f.city != "" {
		fmt.Fprintf(&b, "The home is in %s (time zone %s).\n", f.city, f.now.Location())
	} else {
		fmt.Fprintf(&b, "The time zone of the home is %s.\n", f.now.Location())
	}
	return b.String()
}

// brief tells the facts of the digest to the model that writes the tip, in
// English (it answers in the person's language): the weather of the rest
// of the day hour by hour, yesterday's power and the power now.
func (f digestFacts) brief() string {
	var b strings.Builder
	fmt.Fprintf(&b, "Now: %s.\n", f.now.Format("Monday 2006-01-02, 15:04"))
	b.WriteString(f.sharedBrief())
	if w := f.forecast; w != nil {
		kind, _ := weather.Kind(w.Code)
		fmt.Fprintf(&b, "Weather in %s that day: %s, %.0f to %.0f °C, precipitation up to %d%%, wind up to %.0f m/s.\n",
			f.city, strings.ReplaceAll(kind, "_", " "), w.TempMinC, w.TempMaxC, w.PrecipitationPct, w.WindMaxMS)
		b.WriteString("That day hour by hour (hour: °C, precipitation %, sky):")
		for _, h := range f.hoursAhead() {
			k, _ := weather.Kind(h.Code)
			fmt.Fprintf(&b, " %02d: %.0f, %d%%, %s;", h.Hour, h.TempC, h.PrecipitationPct, strings.ReplaceAll(k, "_", " "))
		}
		b.WriteString("\n")
	}
	for _, y := range f.yesterday {
		d := y.day
		fmt.Fprintf(&b, "Yesterday the grid was off %d minutes in %d outages (the longest %d minutes).\n",
			min(d.OffGridMinutes, 1440), d.Outages, d.LongestOutageMinutes)
		if d.GridVoltageMin != nil && d.GridVoltageMax != nil {
			fmt.Fprintf(&b, "Yesterday the grid voltage was %.0f to %.0f V (the norm is 207 to 253 V).\n", *d.GridVoltageMin, *d.GridVoltageMax)
		}
	}
	for _, n := range f.present {
		if n.state.Last.GridPresent {
			fmt.Fprintf(&b, "Now the grid is on; the home battery is at %d%%.\n", n.state.Last.BatterySOC)
		} else {
			fmt.Fprintf(&b, "Now there is no grid power (a blackout); the home battery is at %d%%.\n", n.state.Last.BatterySOC)
		}
	}
	return b.String()
}

// voltageLine tells the grid's voltage of the day d when it left the norm
// (domain.MonitorConfig VoltageLow..VoltageHigh): how low and high it went,
// and how many times it was out; "" for a day within it.
func (s *Scheduler) voltageLine(lang domain.Language, d *domain.InverterDay) string {
	if d.GridVoltageMin == nil || d.GridVoltageMax == nil {
		return ""
	}
	cfg := domain.DefaultMonitorConfig()
	if *d.GridVoltageMin >= cfg.VoltageLow && *d.GridVoltageMax <= cfg.VoltageHigh && d.VoltageEpisodes == 0 {
		return ""
	}
	line := s.tr.T(lang, "notify.digest.voltage", map[string]any{
		"Min": strconv.Itoa(int(math.Round(*d.GridVoltageMin))), "Max": strconv.Itoa(int(math.Round(*d.GridVoltageMax)))})
	if d.VoltageEpisodes > 0 {
		line += s.tr.N(lang, "notify.digest.voltage_episodes", d.VoltageEpisodes)
	}
	return line
}

// duration renders "2 h 26 min" (notify.digest.dur_*).
func (s *Scheduler) duration(lang domain.Language, d time.Duration) string {
	h, m := int(d/time.Hour), int(d/time.Minute)%60
	data := map[string]any{"H": h, "M": m}
	switch {
	case h > 0 && m > 0:
		return s.tr.T(lang, "notify.digest.dur_hm", data)
	case h > 0:
		return s.tr.T(lang, "notify.digest.dur_h", data)
	}
	return s.tr.T(lang, "notify.digest.dur_m", data)
}

// number renders a number with one decimal, with a comma in Ukrainian and
// Russian ("17,3"), without a trailing zero ("6").
func number(lang domain.Language, v float64) string {
	out := strconv.FormatFloat(math.Round(v*10)/10, 'f', -1, 64)
	if lang != domain.LangEN {
		out = strings.Replace(out, ".", ",", 1)
	}
	return out
}

// temp renders a temperature as a whole number with its sign ("+3", "−2",
// "0").
func temp(v float64) string {
	n := int(math.Round(v))
	switch {
	case n > 0:
		return "+" + strconv.Itoa(n)
	case n < 0:
		return "−" + strconv.Itoa(-n)
	}
	return "0"
}
