package telegram

import (
	"context"
	"encoding/csv"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"

	"github.com/go-telegram/bot/models"

	"github.com/Octanium91/home-bot-go/internal/domain"
	"github.com/Octanium91/home-bot-go/internal/inverter/monitor"
)

// traces.go shows the records of the grid around its events
// (domain.GridTrace, internal/inverter/monitor/trace.go) from the voltage
// report: "inv:volt:tr:<inverter>:<record>" a record as text (a summary and
// the voltage second by second near the event, every 10 s further out),
// "inv:volt:csv:<inverter>:<record>" every sample of it as a CSV file for
// whoever sets the inverter up.

// Bounds of the records' screens.
const (
	traceButtons = 5
	// traceNear is the span around the event shown sample by sample;
	// further out one sample per traceStep.
	traceNear = 20 * time.Second
	traceStep = 10 * time.Second
)

// traceRows lists the last records as buttons, one per row.
func (b *Bot) traceRows(ctx context.Context, lang domain.Language, home *domain.User, inv *domain.Inverter) [][]models.InlineKeyboardButton {
	if b.deps.Repos.GridTraces == nil {
		return nil
	}
	list, err := b.deps.Repos.GridTraces.List(ctx, inv.ID, traceButtons)
	if err != nil {
		b.log.Warn("telegram: the records of the grid", "inverter", inv.ID, "err", err)
		return nil
	}
	id := strconv.FormatInt(inv.ID, 10)
	var rows [][]models.InlineKeyboardButton
	for _, tr := range list {
		label := b.t(lang, "bot.trace.btn", map[string]any{
			"When": tr.At.In(home.Location()).Format("02.01 15:04"),
			"Kind": b.t(lang, "bot.trace.kind."+string(tr.Kind)),
		})
		rows = append(rows, row(btn(label, cbVoltage+"tr:"+id+":"+strconv.FormatInt(tr.ID, 10))))
	}
	return rows
}

// cbTrace handles "tr:<inverter>:<record>" and "csv:<inverter>:<record>"
// of the voltage report.
func (b *Bot) cbTrace(ctx context.Context, c *call, action, arg string) {
	invPart, trPart, ok := strings.Cut(arg, ":")
	invID, err1 := strconv.ParseInt(invPart, 10, 64)
	trID, err2 := strconv.ParseInt(trPart, 10, 64)
	if !ok || err1 != nil || err2 != nil {
		b.answer(ctx, c, b.t(c.lang, "core.invalid_choice"), false)
		return
	}
	inv, err := b.deps.Inverters.Get(ctx, c.home.ID, invID)
	if err != nil {
		b.answer(ctx, c, b.errorMessage(c.lang, err), true)
		return
	}
	if b.deps.Repos.GridTraces == nil {
		b.answer(ctx, c, b.t(c.lang, "core.invalid_choice"), false)
		return
	}
	tr, err := b.deps.Repos.GridTraces.Get(ctx, inv.ID, trID)
	if err != nil {
		b.answer(ctx, c, b.errorMessage(c.lang, err), true)
		return
	}
	if action == "csv" {
		b.answer(ctx, c, "", false)
		name := fmt.Sprintf("grid-%s-%s.csv", tr.Kind, tr.At.In(c.home.Location()).Format("2006-01-02-1504"))
		caption := b.t(c.lang, "bot.trace.csv_caption", map[string]any{
			"Name": inverterLabel(inv), "When": tr.At.In(c.home.Location()).Format("02.01.2006 15:04:05"),
			"Kind": b.t(c.lang, "bot.trace.kind."+string(tr.Kind)),
		})
		if err := b.sendDocument(ctx, c.chatID, name, traceCSV(tr, c.home.Location()), caption); err != nil {
			b.log.Warn("telegram: send a record", "inverter", inv.ID, "trace", tr.ID, "err", err)
		}
		return
	}
	b.answer(ctx, c, "", false)
	sid := strconv.FormatInt(inv.ID, 10)
	kb := keyboard(
		row(btn(b.t(c.lang, "bot.trace.btn_csv"), cbVoltage+"csv:"+sid+":"+trPart)),
		b.backRow(c.lang, cbVoltage+sid),
	)
	b.edit(ctx, c, b.traceText(c.lang, inv, tr, c.home.Location()), kb)
}

// inverterLabel names an inverter in a text.
func inverterLabel(inv *domain.Inverter) string {
	if strings.TrimSpace(inv.Name) != "" {
		return inv.Name
	}
	return inv.Model
}

// traceText renders a record: what happened when, the summary, then the
// timeline.
func (b *Bot) traceText(lang domain.Language, inv *domain.Inverter, tr *domain.GridTrace, loc *time.Location) string {
	sum := monitor.SummarizeTrace(tr, domain.DefaultMonitorConfig())
	secs := func(s int) string { return signedSeconds(s) }
	var sb strings.Builder
	sb.WriteString(b.t(lang, "bot.trace.title", map[string]any{"Name": inverterLabel(inv)}))
	sb.WriteString("\n" + b.t(lang, "bot.trace.event", map[string]any{
		"Kind": b.t(lang, "bot.trace.kind."+string(tr.Kind)), "When": tr.At.In(loc).Format("02.01.2006 15:04:05"),
	}))
	line := func(key string, data map[string]any) { sb.WriteString("\n" + b.t(lang, key, data)) }
	if sum.BeforeMin != nil {
		line("bot.trace.before", map[string]any{"Min": roundVolts(*sum.BeforeMin), "Avg": roundVolts(*sum.BeforeAvg),
			"Max": roundVolts(*sum.BeforeMax), "Last": roundVolts(*sum.LastBefore), "At": secs(sum.LastBeforeS)})
	}
	if sum.RelayOffV != nil {
		line("bot.trace.relay_off", map[string]any{"Volt": roundVolts(*sum.RelayOffV), "At": secs(sum.RelayOffS)})
	}
	if sum.FirstAfterV != nil && tr.Kind != domain.EventGridLost {
		line("bot.trace.first_after", map[string]any{"Volt": roundVolts(*sum.FirstAfterV), "At": secs(sum.FirstAfterS)})
	} else if sum.FirstAfterV != nil {
		line("bot.trace.back_in", map[string]any{"Volt": roundVolts(*sum.FirstAfterV), "At": secs(sum.FirstAfterS)})
	}
	if sum.AfterMin != nil {
		line("bot.trace.after", map[string]any{"Min": roundVolts(*sum.AfterMin), "Max": roundVolts(*sum.AfterMax)})
	}
	if sum.SettledS != nil {
		line("bot.trace.settled", map[string]any{"At": secs(*sum.SettledS)})
	}
	if sum.RelayOnS != nil {
		line("bot.trace.relay_on", map[string]any{"At": secs(*sum.RelayOnS)})
	}
	if sum.Fault != 0 || sum.Status != 0 {
		line("bot.trace.fault", map[string]any{"Fault": sum.Fault, "Status": sum.Status})
	}
	if !tr.Done {
		line("bot.trace.cut", nil)
	}
	line("bot.trace.samples", map[string]any{"Count": sum.Samples, "Gap": sum.Gap})

	sb.WriteString("\n\n" + b.t(lang, "bot.trace.timeline"))
	for _, s := range traceTimeline(tr) {
		at := int(math.Round(s.At.Sub(tr.At).Seconds()))
		v := b.t(lang, "bot.trace.no_grid")
		if s.V > 0 {
			v = strconv.FormatFloat(s.V, 'f', -1, 64) + " " + b.t(lang, "bot.trace.volt")
		}
		l := secs(at) + "  " + v
		switch s.Relay {
		case 0:
			l += "  " + b.t(lang, "bot.trace.off_grid")
		}
		sb.WriteString("\n" + l)
	}
	return sb.String()
}

// signedSeconds renders seconds from the event: "−12 s", "0 s", "+75 s".
func signedSeconds(s int) string {
	switch {
	case s < 0:
		return "−" + strconv.Itoa(-s) + " s"
	case s > 0:
		return "+" + strconv.Itoa(s) + " s"
	}
	return "0 s"
}

// traceTimeline picks the samples of the text: every one within traceNear
// of the event or where the grid or the inverter's hold of it changed, one
// per traceStep further out.
func traceTimeline(tr *domain.GridTrace) []domain.TraceSample {
	var out []domain.TraceSample
	var lastStep time.Time
	for i, s := range tr.Samples {
		d := s.At.Sub(tr.At)
		changed := i > 0 && ((s.V > 0) != (tr.Samples[i-1].V > 0) || s.Relay != tr.Samples[i-1].Relay)
		near := d > -traceNear && d < traceNear
		if near || changed || lastStep.IsZero() || s.At.Sub(lastStep) >= traceStep || i == len(tr.Samples)-1 {
			out = append(out, s)
			lastStep = s.At
		}
	}
	return out
}

// traceCSV writes every sample of a record, local time first.
func traceCSV(tr *domain.GridTrace, loc *time.Location) []byte {
	var sb strings.Builder
	w := csv.NewWriter(&sb)
	_ = w.Write([]string{"time", "seconds_from_event", "grid_voltage_v", "grid_frequency_hz", "inverter_on_grid",
		"grid_power_w", "load_power_w", "battery_power_w", "battery_soc", "status", "fault", "read"})
	for _, s := range tr.Samples {
		relay := ""
		if s.Relay >= 0 {
			relay = strconv.Itoa(s.Relay)
		}
		hz, status, fault, read := "", "", "", "light"
		if s.Full {
			read = "full"
			status, fault = strconv.Itoa(s.Status), strconv.Itoa(s.Fault)
			if s.Hz > 0 {
				hz = strconv.FormatFloat(s.Hz, 'f', 2, 64)
			}
		}
		_ = w.Write([]string{
			s.At.In(loc).Format("2006-01-02 15:04:05.000"),
			strconv.FormatFloat(s.At.Sub(tr.At).Seconds(), 'f', 1, 64),
			strconv.FormatFloat(s.V, 'f', 1, 64), hz, relay,
			strconv.Itoa(s.GridW), strconv.Itoa(s.LoadW), strconv.Itoa(s.BattW), strconv.Itoa(s.SOC),
			status, fault, read,
		})
	}
	w.Flush()
	return []byte(sb.String())
}
