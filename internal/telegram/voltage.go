package telegram

import (
	"context"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"

	"github.com/go-telegram/bot/models"

	"github.com/Octanium91/home-bot-go/internal/domain"
	"github.com/Octanium91/home-bot-go/internal/inverter/monitor"
)

// voltage.go is the report of the grid's voltage of an inverter
// ("inv:volt:<id>", from its status): the lowest, the mean and the highest
// voltage of each of the last days (inverter_days) and the last times it left
// the norm (the grid_voltage events of the journal), plain text to show or
// forward to whoever sets the inverter up.

// cbVoltage + inverter id opens the report.
const cbVoltage = "inv:volt:"

// Bounds of the report.
const (
	voltageDays     = 14
	voltageEpisodes = 10
)

// cbVoltageReport handles "inv:volt:<id>", and the records of the grid
// (traces.go).
func (b *Bot) cbVoltageReport(ctx context.Context, c *call, arg string) {
	for _, action := range []string{"tr", "csv"} {
		if rest, ok := strings.CutPrefix(arg, action+":"); ok {
			b.cbTrace(ctx, c, action, rest)
			return
		}
	}
	id, err := strconv.ParseInt(arg, 10, 64)
	if err != nil {
		b.answer(ctx, c, b.t(c.lang, "core.invalid_choice"), false)
		return
	}
	inv, err := b.deps.Inverters.Get(ctx, c.home.ID, id)
	if err != nil {
		b.answer(ctx, c, b.errorMessage(c.lang, err), true)
		return
	}
	b.answer(ctx, c, "", false)
	text := b.voltageReport(ctx, c.lang, c.home, inv, b.now())
	rows := b.traceRows(ctx, c.lang, c.home, inv)
	rows = append(rows, b.backRow(c.lang, domain.CBInverterStatus+arg))
	b.edit(ctx, c, text, keyboard(rows...))
}

// voltageReport renders the report as of now.
func (b *Bot) voltageReport(ctx context.Context, lang domain.Language, home *domain.User, inv *domain.Inverter, now time.Time) string {
	cfg := domain.DefaultMonitorConfig()
	loc := home.Location()
	local := now.In(loc)
	today := time.Date(local.Year(), local.Month(), local.Day(), 0, 0, 0, 0, loc)
	name := inv.Name
	if strings.TrimSpace(name) == "" {
		name = inv.Model
	}
	var sb strings.Builder
	sb.WriteString(b.t(lang, "bot.volt.title", map[string]any{"Name": name}))
	sb.WriteString("\n" + b.t(lang, "bot.volt.norm", map[string]any{"Low": int(cfg.VoltageLow), "High": int(cfg.VoltageHigh)}))

	// The days, newest first.
	var days []*domain.InverterDay
	if b.deps.Repos.InverterStates != nil {
		from := today.AddDate(0, 0, -(voltageDays - 1))
		d, err := b.deps.Repos.InverterStates.Days(ctx, inv.ID, dayDate(from), dayDate(today))
		if err != nil {
			b.log.Warn("telegram: the days of the voltage report", "inverter", inv.ID, "err", err)
		}
		days = d
	}
	var rows []string
	for i := len(days) - 1; i >= 0; i-- {
		d := days[i]
		if d.GridVoltageMin == nil || d.GridVoltageMax == nil || d.GridVoltageAvg == nil {
			continue
		}
		line := b.t(lang, "bot.volt.day", map[string]any{
			"Date":    d.Day.Format("02.01") + " " + b.t(lang, "bot.volt.wd."+strconv.Itoa(int(d.Day.Weekday()))),
			"Min":     roundVolts(*d.GridVoltageMin),
			"Avg":     roundVolts(*d.GridVoltageAvg),
			"Max":     roundVolts(*d.GridVoltageMax),
			"Outside": outsideMark(*d.GridVoltageMin, *d.GridVoltageMax, cfg),
		})
		if d.VoltageEpisodes > 0 {
			line += b.n(lang, "bot.volt.day_episodes", d.VoltageEpisodes)
		}
		rows = append(rows, line)
	}
	sb.WriteString("\n\n" + b.t(lang, "bot.volt.days_head"))
	if len(rows) == 0 {
		sb.WriteString("\n" + b.t(lang, "bot.volt.no_days"))
	} else {
		sb.WriteString("\n" + strings.Join(rows, "\n"))
	}

	// The last episodes, newest first.
	sb.WriteString("\n\n" + b.t(lang, "bot.volt.episodes_head"))
	episodes := b.voltageEpisodes(ctx, lang, home, inv, today.AddDate(0, 0, -(voltageDays-1)), now, loc)
	if len(episodes) == 0 {
		sb.WriteString("\n" + b.t(lang, "bot.volt.no_episodes"))
	} else {
		sb.WriteString("\n" + strings.Join(episodes, "\n"))
	}
	sb.WriteString("\n\n" + b.t(lang, "bot.volt.limits"))
	// The records of the grid around its events: below as buttons, or how
	// to turn them on.
	if inv.GridTrace {
		sb.WriteString(" " + b.t(lang, "bot.volt.traces_on"))
	} else {
		sb.WriteString("\n\n" + b.t(lang, "bot.volt.traces_off"))
	}
	return sb.String()
}

// voltageEpisodes renders the last episodes of [from, to): when, how low or
// high, the voltage before, and how long it lasted when it ended.
func (b *Bot) voltageEpisodes(ctx context.Context, lang domain.Language, home *domain.User, inv *domain.Inverter, from, to time.Time, loc *time.Location) []string {
	if b.deps.Repos.Journal == nil {
		return nil
	}
	entries, err := b.deps.Repos.Journal.List(ctx, home.ID, from, to.Add(time.Second),
		string(domain.EventGridVoltage), string(domain.EventGridVoltageNormal))
	if err != nil {
		b.log.Warn("telegram: the episodes of the voltage report", "inverter", inv.ID, "err", err)
		return nil
	}
	var out []string
	for i, e := range entries {
		if e.InverterID != inv.ID || e.Type != string(domain.EventGridVoltage) {
			continue
		}
		key := "bot.volt.low"
		if kind, _ := e.Details["kind"].(string); kind == "high" {
			key = "bot.volt.high"
		}
		line := b.t(lang, key, map[string]any{
			"When": e.OccurredAt.In(loc).Format("02.01 15:04"),
			"Volt": detailVolts(e.Details["voltage_v"]),
		})
		if before := detailVolts(e.Details["before_v"]); before != "" {
			line += b.t(lang, "bot.volt.before", map[string]any{"Volt": before})
		}
		// Its end: the next voltage entry of this inverter, when it is one.
		for _, n := range entries[i+1:] {
			if n.InverterID != inv.ID {
				continue
			}
			if n.Type == string(domain.EventGridVoltageNormal) {
				mins := detailInt(n.Details["minutes"])
				lasted := b.t(lang, "inverter.dur.under_min")
				if mins > 0 {
					lasted = monitor.HumanDuration(b.tr, lang, time.Duration(mins)*time.Minute)
				}
				line += b.t(lang, "bot.volt.lasted", map[string]any{
					"Lasted": lasted, "Min": detailVolts(n.Details["min_v"]), "Max": detailVolts(n.Details["max_v"])})
			}
			break
		}
		out = append(out, line)
	}
	// Newest first, the last few.
	for i, j := 0, len(out)-1; i < j; i, j = i+1, j-1 {
		out[i], out[j] = out[j], out[i]
	}
	if len(out) > voltageEpisodes {
		out = out[:voltageEpisodes]
	}
	return out
}

// outsideMark marks a day whose voltage left the norm.
func outsideMark(lo, hi float64, cfg domain.MonitorConfig) string {
	if lo < cfg.VoltageLow || hi > cfg.VoltageHigh {
		return " ⚠️"
	}
	return ""
}

// dayDate is the date of a local midnight as the day summaries keep it
// (midnight UTC).
func dayDate(t time.Time) time.Time {
	return time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, time.UTC)
}

func roundVolts(v float64) int { return int(math.Round(v)) }

// detailVolts renders a voltage of the journal details (a number, after
// JSON a float64) in whole volts; "" when missing.
func detailVolts(v any) string {
	switch x := v.(type) {
	case float64:
		return strconv.Itoa(roundVolts(x))
	case int:
		return strconv.Itoa(x)
	case nil:
		return ""
	}
	f, err := strconv.ParseFloat(fmt.Sprint(v), 64)
	if err != nil {
		return ""
	}
	return strconv.Itoa(roundVolts(f))
}

// voltageButton opens the report from the status.
func (b *Bot) voltageButton(lang domain.Language, id string) models.InlineKeyboardButton {
	return btn(b.t(lang, "bot.volt.btn"), cbVoltage+id)
}
