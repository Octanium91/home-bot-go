package scheduler

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"

	"github.com/Octanium91/home-bot-go/internal/domain"
	"github.com/Octanium91/home-bot-go/internal/weather"
)

// digest.go sends the morning digest: each person of the home who switched
// it on (domain.User.DigestEnabled) gets, at their hour (DigestHour, local
// to the home), the weather in the city of the home, how the power was
// yesterday, the power and the battery now, and, for whoever records, what
// is due today (the rent, the meter readings). It goes out at most once a
// day (the reminder log, kind "digest", the local date as the stage), and
// within digestLate of the hour: a bot that was down all morning sends no
// morning digest at night.

// digestLate is how long after its hour a missed digest still goes out.
const digestLate = 3 * time.Hour

// Weather tells today's weather in a city (weather.Client).
type Weather interface {
	Today(ctx context.Context, city string) (*weather.Forecast, error)
}

// SetWeather gives the digest the weather; nil leaves it out.
func (s *Scheduler) SetWeather(w Weather) { s.weather = w }

// Advisor writes the parts of the digest a language model writes (the
// assistant's model of the home, telegram.Bot): a tip for the day from the
// facts of the digest, today's holidays, a fact or a joke (domain.DigestPart.AI).
// All of one person go in one request; a part it cannot write (no model, a
// failure, nothing sure to say) is missing from the result.
type Advisor interface {
	Advise(ctx context.Context, home, person *domain.User, lang domain.Language, facts string, parts []domain.DigestPart) map[domain.DigestPart]string
}

// SetAdvisor gives the digest its writer of tips and jokes; nil leaves
// them out.
func (s *Scheduler) SetAdvisor(a Advisor) { s.advisor = a }

// processDigest sends the digests of the home of u that are due at now.
func (s *Scheduler) processDigest(ctx context.Context, u *domain.User, now time.Time) error {
	loc := u.Location()
	local := now.In(loc)
	members, err := s.repos.Users.Members(ctx, u.ID, false)
	if err != nil {
		return fmt.Errorf("people of the home: %w", err)
	}
	stage := domain.ReminderStage("day:" + local.Format(time.DateOnly))
	var (
		due         []*domain.User
		errs        []error
		needWeather bool
	)
	for _, m := range members {
		if !m.Active() || !m.Onboarded || m.ChatID == 0 || !m.DigestEnabled {
			continue
		}
		at := time.Date(local.Year(), local.Month(), local.Day(), m.DigestHour, 0, 0, 0, loc)
		if local.Before(at) || !local.Before(at.Add(digestLate)) {
			continue
		}
		// Already sent today: nothing is read or asked again for it.
		sent, err := s.repos.ReminderLog.WasSent(ctx, m.ID, domain.ReminderDigest, domain.PeriodOf(local), stage)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		if sent {
			continue
		}
		due = append(due, m)
		needWeather = needWeather || m.DigestHas(domain.DigestWeather) || m.DigestHas(domain.DigestTip)
	}
	if len(due) == 0 {
		return errors.Join(errs...)
	}
	facts := s.digestFacts(ctx, u, local, needWeather)
	for _, r := range due {
		var ai []domain.DigestPart
		for _, p := range r.DigestParts {
			if p.AI() {
				ai = append(ai, p)
			}
		}
		lists := s.digestLists(ctx, u, r, local)
		var written map[domain.DigestPart]string
		if s.advisor != nil && len(ai) > 0 {
			written = s.advisor.Advise(ctx, u, r, r.Lang(), facts.brief()+lists.brief(), ai)
		}
		text := s.digestText(r, facts, lists, written)
		if err := s.deliver(ctx, u, r, domain.ReminderDigest, domain.PeriodOf(local), stage, text, nil); err != nil {
			errs = append(errs, fmt.Errorf("digest to user %d: %w", r.ID, err))
		}
	}
	return errors.Join(errs...)
}

// personLists are a person's plans of the day and what is still to buy:
// the home's items and their own.
type personLists struct {
	plans    []*domain.HomeItem
	shopping []*domain.HomeItem
}

// digestLists reads the lists of person r of the home of u for the day of
// local; nothing without the lists.
func (s *Scheduler) digestLists(ctx context.Context, u, r *domain.User, local time.Time) personLists {
	var l personLists
	if s.repos.Items == nil {
		return l
	}
	day := time.Date(local.Year(), local.Month(), local.Day(), 0, 0, 0, 0, time.UTC)
	if r.DigestHas(domain.DigestPlans) || r.DigestHas(domain.DigestTip) {
		plans, err := s.repos.Items.List(ctx, domain.ItemFilter{HomeID: u.ID, Viewer: r.ID, Kind: domain.ItemPlan, From: day, To: day})
		if err != nil {
			s.logger.Warn("scheduler: the plans of the digest", "user_id", r.ID, "err", err)
		}
		l.plans = plans
	}
	if r.DigestHas(domain.DigestShopping) {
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
	return "Today's plans of the family: " + strings.Join(names, "; ") + ".\n"
}

// maxDigestShopping bounds the entries of the shopping list a digest names.
const maxDigestShopping = 15

// digestFacts are what the digests of one home tell, read once for all of
// its people.
type digestFacts struct {
	now       time.Time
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
func (s *Scheduler) digestFacts(ctx context.Context, u *domain.User, local time.Time, needWeather bool) digestFacts {
	f := digestFacts{now: local}
	loc := local.Location()
	if l, err := s.repos.Locations.Get(ctx, u.ID); err == nil {
		f.city = strings.TrimSpace(l.City)
	}
	if f.city != "" && s.weather != nil && needWeather {
		w, err := s.weather.Today(ctx, f.city)
		if err != nil {
			s.logger.Warn("scheduler: the weather of the digest", "user_id", u.ID, "err", err)
		} else {
			f.forecast = w
		}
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
	settings, err := s.repos.HomeSettings.Get(ctx, u.ID)
	if err != nil {
		return f
	}
	p := domain.PeriodOf(local)
	if settings.TracksRent() {
		due := settings.RentDueDate(p, loc)
		if days := daysBetween(dateOf(due), dateOf(local)); days >= 0 {
			if paid, err := s.repos.Payments.HasRentForPeriod(ctx, u.ID, p); err == nil && !paid {
				f.rentDue, f.rentOverdueDays = days == 0, days
			}
		}
	}
	if len(settings.Meters) > 0 && dateOf(settings.MeterDueDate(p, loc)).Equal(dateOf(local)) {
		if done, err := s.repos.MeterReadings.HasSubmittedForPeriod(ctx, u.ID, p); err == nil && !done {
			f.metersDue = true
		}
	}
	return f
}

// digestText renders the digest for one person, with the parts they chose
// and what the model wrote of them.
func (s *Scheduler) digestText(r *domain.User, f digestFacts, l personLists, written map[domain.DigestPart]string) string {
	lang, role := r.Lang(), r.Role
	t := func(id string, data ...map[string]any) string { return s.tr.T(lang, id, data...) }
	lines := []string{t("notify.digest.title", map[string]any{
		"Weekday": t("notify.weekday_" + strconv.Itoa(int(f.now.Weekday()))), "Date": s.formatDate(lang, f.now)})}

	if w := f.forecast; w != nil && r.DigestHas(domain.DigestWeather) {
		kind, icon := weather.Kind(w.Code)
		lines = append(lines, t("notify.digest.weather", map[string]any{
			"Icon": icon, "City": f.city, "Min": temp(w.TempMinC), "Max": temp(w.TempMaxC),
			"Kind": t("notify.weather." + kind), "Rain": w.PrecipitationPct, "Wind": number(lang, w.WindMaxMS),
		}))
	}

	if r.DigestHas(domain.DigestPlans) && len(l.plans) > 0 {
		names := make([]string, len(l.plans))
		for i, p := range l.plans {
			names[i] = planText(p)
		}
		lines = append(lines, t("notify.digest.plans", map[string]any{"Items": strings.Join(names, "; ")}))
	}
	if r.DigestHas(domain.DigestShopping) && len(l.shopping) > 0 {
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

	for _, y := range f.yesterday {
		if !r.DigestHas(domain.DigestYesterday) {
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
			lines = append(lines, prefix+t("notify.digest.yesterday_all"))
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
	}

	for _, n := range f.present {
		if !r.DigestHas(domain.DigestNow) {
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

	if role.Records() && r.DigestHas(domain.DigestToday) {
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
		if len(todo) > 0 {
			lines = append(lines, t("notify.digest.today", map[string]any{"Items": strings.Join(todo, "; ")}))
		}
	}
	for _, p := range []domain.DigestPart{domain.DigestTip, domain.DigestHolidays, domain.DigestFun} {
		if text := strings.TrimSpace(written[p]); text != "" && r.DigestHas(p) {
			lines = append(lines, t("notify.digest."+string(p), map[string]any{"Text": text}))
		}
	}
	if len(lines) == 1 {
		lines = append(lines, t("notify.digest.nothing"))
	}
	return strings.Join(lines, "\n")
}

// brief tells the facts of the digest to the model that writes the tip, in
// English (it answers in the person's language): the weather of the rest
// of the day hour by hour, yesterday's power and the power now.
func (f digestFacts) brief() string {
	var b strings.Builder
	fmt.Fprintf(&b, "Now: %s.\n", f.now.Format("Monday 2006-01-02, 15:04"))
	if f.city != "" {
		fmt.Fprintf(&b, "The home is in %s (time zone %s).\n", f.city, f.now.Location())
	}
	if w := f.forecast; w != nil {
		kind, _ := weather.Kind(w.Code)
		fmt.Fprintf(&b, "Weather in %s today: %s, %.0f to %.0f °C, precipitation up to %d%%, wind up to %.0f m/s.\n",
			f.city, strings.ReplaceAll(kind, "_", " "), w.TempMinC, w.TempMaxC, w.PrecipitationPct, w.WindMaxMS)
		b.WriteString("The rest of the day hour by hour (hour: °C, precipitation %, sky):")
		for _, h := range w.Hours {
			if h.Hour < f.now.Hour() {
				continue
			}
			k, _ := weather.Kind(h.Code)
			fmt.Fprintf(&b, " %02d: %.0f, %d%%, %s;", h.Hour, h.TempC, h.PrecipitationPct, strings.ReplaceAll(k, "_", " "))
		}
		b.WriteString("\n")
	}
	for _, y := range f.yesterday {
		d := y.day
		fmt.Fprintf(&b, "Yesterday the grid was off %d minutes in %d outages (the longest %d minutes).\n",
			min(d.OffGridMinutes, 1440), d.Outages, d.LongestOutageMinutes)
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
