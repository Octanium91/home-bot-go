package telegram

import (
	"context"
	"errors"
	"math"
	"strings"

	"github.com/go-telegram/bot/models"

	"github.com/Octanium91/home-bot-go/internal/domain"
	"github.com/Octanium91/home-bot-go/internal/fsm"
	"github.com/Octanium91/home-bot-go/internal/service"
)

// meters.go implements the meter reading dialogue (spec 1.5):
//
//	meter_input_pick   overview of the period (which meters already have a
//	                   reading) with one button per meter type, Finish and
//	                   Cancel; callback mtr:pick:<meter> -> meter_input_value,
//	                   mtr:done -> summary with the "Confirm submission"
//	                   button (domain.CBMeterSubmit) -> idle
//	meter_input_value  text value (or mtr:keep for an OCR value) -> Record,
//	                   then back to the overview ("add another meter?");
//	                   mtr:back returns without recording
//
// The dialogue is entered from /meters (current month), from the reminder
// button meter:enter:<period>, from "mtr:start:<period>[:submit]" and from
// the OCR "Edit" button. The ":submit" variant confirms the submission
// automatically when the user finishes (see cbMeterSubmit).

// cmdMeters starts the dialogue for the current month.
func (b *Bot) cmdMeters(ctx context.Context, c *call) {
	b.startMeters(ctx, c, b.currentPeriod(c), false)
}

// cbMeters routes "mtr:<arg>" callbacks.
func (b *Bot) cbMeters(ctx context.Context, c *call, arg string) {
	parts := splitArg(arg)
	switch parts[0] {
	case "start":
		p, ok := b.parsePeriodArg(ctx, c, part(parts, 1))
		if !ok {
			return
		}
		b.startMeters(ctx, c, p, part(parts, 2) == "submit")
	case "cancel":
		b.cancelDialogue(ctx, c)
	case "close":
		b.answer(ctx, c, "", false)
		b.dropKeyboard(ctx, c)
	default:
		b.dispatchDialogue(ctx, c)
	}
}

// startMeters begins the dialogue for period p (no FSM lock held) and
// shows the overview. autoSubmit makes Finish confirm the submission.
func (b *Bot) startMeters(ctx context.Context, c *call, p domain.Period, autoSubmit bool) {
	data := map[string]any{keyPeriod: p.String()}
	if autoSubmit {
		data[keyAutoSubmit] = true
	}
	if err := b.fsm.Start(ctx, c.user.ID, stMeterPick, data); err != nil {
		b.reportError(ctx, c, err)
		return
	}
	s := &fsm.Session{UserID: c.user.ID, State: stMeterPick, Data: data}
	text, kb, err := b.meterOverview(ctx, c, s, false)
	if err != nil {
		b.reportError(ctx, c, err)
		return
	}
	b.answer(ctx, c, "", false)
	b.edit(ctx, c, text, kb)
}

// latestByMeter picks the newest reading per meter type from the readings
// of one period (several rows per meter are possible when a value was
// re-entered).
func latestByMeter(rs []*domain.MeterReading) map[domain.MeterType]*domain.MeterReading {
	out := make(map[domain.MeterType]*domain.MeterReading, len(rs))
	for _, r := range rs {
		cur, ok := out[r.Meter]
		if !ok || r.TakenAt.After(cur.TakenAt) || (r.TakenAt.Equal(cur.TakenAt) && r.ID > cur.ID) {
			out[r.Meter] = r
		}
	}
	return out
}

// meterOverview renders which meters have a reading for the period and the
// pick / Finish / Cancel buttons. more selects the "add another meter?"
// wording used after a value was recorded.
func (b *Bot) meterOverview(ctx context.Context, c *call, s *fsm.Session, more bool) (string, *models.InlineKeyboardMarkup, error) {
	lang := c.lang
	p := b.sessionPeriod(c, s)
	readings, err := b.deps.Meters.Readings(ctx, c.user.ID, p)
	if err != nil {
		return "", nil, err
	}
	latest := latestByMeter(readings)

	var sb strings.Builder
	sb.WriteString(b.t(lang, "finance.meters_title", map[string]any{"Period": b.periodName(lang, p)}))
	sb.WriteString("\n\n")
	for _, m := range domain.MeterTypes {
		if r, ok := latest[m]; ok {
			sb.WriteString(b.t(lang, "finance.meters_line_done", map[string]any{
				"Meter": b.meterName(lang, m), "Value": formatReading(r.Value),
			}))
		} else {
			sb.WriteString(b.t(lang, "finance.meters_line_missing", map[string]any{"Meter": b.meterName(lang, m)}))
		}
		sb.WriteByte('\n')
	}
	sb.WriteString("\n")
	if more {
		sb.WriteString(b.t(lang, "finance.meters_more"))
	} else {
		sb.WriteString(b.t(lang, "finance.meters_pick"))
	}

	var rows [][]models.InlineKeyboardButton
	var cur []models.InlineKeyboardButton
	for _, m := range domain.MeterTypes {
		label := b.meterName(lang, m)
		if _, ok := latest[m]; ok {
			label = markOn + " " + label
		}
		cur = append(cur, btn(label, cbMtr+"pick:"+string(m)))
		if len(cur) == 2 {
			rows = append(rows, cur)
			cur = nil
		}
	}
	if len(cur) > 0 {
		rows = append(rows, cur)
	}
	rows = append(rows,
		row(btn(b.t(lang, "finance.btn_meters_finish"), cbMtr+"done")),
		b.cancelRow(lang, cbMtr+"cancel"),
	)
	return sb.String(), keyboard(rows...), nil
}

// meterValuePrompt asks for the value of the session meter, showing the
// previous reading (from an earlier period) so the user can sanity-check
// the number, plus the OCR value when the dialogue came from a photo.
func (b *Bot) meterValuePrompt(ctx context.Context, c *call, s *fsm.Session) (string, *models.InlineKeyboardMarkup, error) {
	lang := c.lang
	p := b.sessionPeriod(c, s)
	m := domain.MeterType(s.String(keyMeter))
	prev, err := b.deps.Meters.PreviousBefore(ctx, c.user.ID, m, p)
	if err != nil && !errors.Is(err, domain.ErrNotFound) {
		return "", nil, err
	}
	var sb strings.Builder
	sb.WriteString(b.t(lang, "finance.meter_value_prompt", map[string]any{
		"Meter": b.meterName(lang, m), "Period": b.periodName(lang, p),
	}))
	sb.WriteByte('\n')
	if prev != nil {
		sb.WriteString(b.t(lang, "finance.meter_prev", map[string]any{
			"Value": formatReading(prev.Value), "Period": b.periodName(lang, prev.Period),
		}))
	} else {
		sb.WriteString(b.t(lang, "finance.meter_no_prev"))
	}
	var rows [][]models.InlineKeyboardButton
	if s.Has(keyMeterPrefill) {
		v := s.Float(keyMeterPrefill)
		sb.WriteByte('\n')
		sb.WriteString(b.t(lang, "finance.meter_prefill", map[string]any{"Value": formatReading(v)}))
		rows = append(rows, row(btn(b.t(lang, "finance.btn_keep", map[string]any{"Value": formatReading(v)}), cbMtr+"keep")))
	}
	rows = append(rows, row(
		btn(b.t(lang, "core.back"), cbMtr+"back"),
		btn(b.t(lang, "core.cancel"), cbMtr+"cancel"),
	))
	return sb.String(), keyboard(rows...), nil
}

// showOverview renders the overview as the reply to the current input and
// returns meter_input_pick.
func (b *Bot) showOverview(ctx context.Context, c *call, s *fsm.Session, more bool) (fsm.State, error) {
	text, kb, err := b.meterOverview(ctx, c, s, more)
	if err != nil {
		return s.State, err
	}
	b.answer(ctx, c, "", false)
	b.edit(ctx, c, text, kb)
	return stMeterPick, nil
}

// stMeterPick handles the meter choice, Finish and unexpected input.
func (b *Bot) stMeterPick(ctx context.Context, c *call, s *fsm.Session, ev fsm.Event) (fsm.State, error) {
	if ev.Kind != fsm.EventCallback {
		b.answer(ctx, c, b.t(c.lang, "core.invalid_choice"), false)
		text, kb, err := b.meterOverview(ctx, c, s, false)
		if err != nil {
			return s.State, err
		}
		b.reply(ctx, c, text, kb)
		return s.State, nil
	}
	switch {
	case ev.Data == cbMtr+"done":
		return b.finishMeters(ctx, c, s)
	case strings.HasPrefix(ev.Data, cbMtr+"pick:"):
		m := domain.MeterType(strings.TrimPrefix(ev.Data, cbMtr+"pick:"))
		if !m.Valid() {
			b.answer(ctx, c, b.t(c.lang, "core.invalid_choice"), false)
			return s.State, nil
		}
		s.Set(keyMeter, string(m))
		text, kb, err := b.meterValuePrompt(ctx, c, s)
		if err != nil {
			return s.State, err
		}
		b.answer(ctx, c, "", false)
		b.edit(ctx, c, text, kb)
		return stMeterValue, nil
	default:
		b.answer(ctx, c, b.t(c.lang, "core.invalid_choice"), false)
		return s.State, nil
	}
}

// stMeterValue parses the typed value (or keeps the OCR one), records it
// and returns to the overview.
func (b *Bot) stMeterValue(ctx context.Context, c *call, s *fsm.Session, ev fsm.Event) (fsm.State, error) {
	var value float64
	switch {
	case ev.Kind == fsm.EventCallback && ev.Data == cbMtr+"back":
		s.Del(keyMeter)
		return b.showOverview(ctx, c, s, false)
	case ev.Kind == fsm.EventCallback && ev.Data == cbMtr+"keep" && s.Has(keyMeterPrefill):
		value = s.Float(keyMeterPrefill)
	case ev.Kind == fsm.EventText:
		v, err := domain.ParseFloat(ev.Text)
		if err != nil || !validReading(v) {
			return s.State, &service.ValidationError{Reason: service.ReasonValue}
		}
		value = v
	default:
		b.answer(ctx, c, b.t(c.lang, "core.invalid_choice"), false)
		text, kb, err := b.meterValuePrompt(ctx, c, s)
		if err != nil {
			return s.State, err
		}
		b.reply(ctx, c, text, kb)
		return s.State, nil
	}
	if !validReading(value) {
		return s.State, &service.ValidationError{Reason: service.ReasonValue}
	}
	m := domain.MeterType(s.String(keyMeter))
	p := b.sessionPeriod(c, s)
	text, err := b.recordReading(ctx, c, p, m, value, domain.PaymentSource(s.String(keyMeterSource)), s.String(keyMeterPhoto))
	if err != nil {
		return s.State, err
	}
	// The OCR hints apply to the first value only.
	s.Del(keyMeter)
	s.Del(keyMeterSource)
	s.Del(keyMeterPhoto)
	s.Del(keyMeterPrefill)
	b.answer(ctx, c, b.t(c.lang, "finance.saved_toast"), false)
	b.edit(ctx, c, text, nil)
	overview, kb, err := b.meterOverview(ctx, c, s, true)
	if err != nil {
		return stMeterPick, err
	}
	b.reply(ctx, c, overview, kb)
	return stMeterPick, nil
}

// recordReading stores one value through Meters.Record and renders the
// confirmation with the consumption since the previous period. A value
// below the previous reading is allowed (meter replaced or a typo the user
// can correct by entering the meter again) but flagged.
func (b *Bot) recordReading(ctx context.Context, c *call, p domain.Period, m domain.MeterType, value float64, source domain.PaymentSource, photoID string) (string, error) {
	prev, err := b.deps.Meters.PreviousBefore(ctx, c.user.ID, m, p)
	if err != nil && !errors.Is(err, domain.ErrNotFound) {
		return "", err
	}
	r, err := b.deps.Meters.Record(ctx, c.user.ID, p, m, value, source, photoID)
	if err != nil {
		return "", err
	}
	b.log.Info("telegram: meter reading recorded", "user", c.user.ID, "meter", m, "period", p.String(), "value", value, "source", r.Source)
	text := b.t(c.lang, "finance.meter_recorded", map[string]any{
		"Meter": b.meterName(c.lang, m), "Value": formatReading(r.Value), "Period": b.periodName(c.lang, p),
	})
	if prev != nil {
		delta := b.deps.Meters.Consumption(prev, r)
		if delta < 0 {
			text += "\n" + b.t(c.lang, "finance.meter_lower_warning", map[string]any{"Prev": formatReading(prev.Value)})
		} else {
			text += "\n" + b.t(c.lang, "finance.meter_consumption", map[string]any{"Delta": formatDelta(delta)})
		}
	}
	return text, nil
}

// finishMeters renders the summary of the period. With readings the
// "Confirm submission to provider" button is offered (or the submission is
// confirmed right away when the dialogue was started with autoSubmit);
// without readings the dialogue simply ends.
func (b *Bot) finishMeters(ctx context.Context, c *call, s *fsm.Session) (fsm.State, error) {
	lang := c.lang
	p := b.sessionPeriod(c, s)
	readings, err := b.deps.Meters.Readings(ctx, c.user.ID, p)
	if err != nil {
		return s.State, err
	}
	if len(readings) == 0 {
		b.answer(ctx, c, "", false)
		b.edit(ctx, c, b.t(lang, "finance.meters_nothing"), nil)
		return fsm.StateIdle, nil
	}
	text, err := b.meterSummary(ctx, c, p, readings)
	if err != nil {
		return s.State, err
	}
	if s.Bool(keyAutoSubmit) {
		if err := b.deps.Meters.ConfirmSubmitted(ctx, c.user.ID, p, b.now()); err != nil {
			return s.State, err
		}
		b.log.Info("telegram: meter readings confirmed", "user", c.user.ID, "period", p.String())
		b.answer(ctx, c, b.t(lang, "finance.meters_submitted_toast"), false)
		b.edit(ctx, c, text+"\n\n"+b.t(lang, "finance.meters_submitted", map[string]any{"Period": b.periodName(lang, p)}), nil)
		return fsm.StateIdle, nil
	}
	b.answer(ctx, c, "", false)
	b.edit(ctx, c, text+"\n\n"+b.t(lang, "finance.meters_confirm_hint"), b.submitKeyboard(lang, p))
	return fsm.StateIdle, nil
}

// meterSummary lists the newest reading of every meter of the period with
// the consumption since the previous period.
func (b *Bot) meterSummary(ctx context.Context, c *call, p domain.Period, readings []*domain.MeterReading) (string, error) {
	lang := c.lang
	latest := latestByMeter(readings)
	var sb strings.Builder
	sb.WriteString(b.t(lang, "finance.meters_summary", map[string]any{"Period": b.periodName(lang, p)}))
	for _, m := range domain.MeterTypes {
		r, ok := latest[m]
		if !ok {
			continue
		}
		line := b.t(lang, "finance.meters_summary_line", map[string]any{
			"Meter": b.meterName(lang, m), "Value": formatReading(r.Value),
		})
		prev, err := b.deps.Meters.PreviousBefore(ctx, c.user.ID, m, p)
		if err != nil && !errors.Is(err, domain.ErrNotFound) {
			return "", err
		}
		if prev != nil {
			line += " (" + formatDelta(b.deps.Meters.Consumption(prev, r)) + ")"
		}
		sb.WriteByte('\n')
		sb.WriteString(line)
	}
	return sb.String(), nil
}

// validReading reports whether v is a usable meter value (finite, >= 0).
func validReading(v float64) bool {
	return !math.IsNaN(v) && !math.IsInf(v, 0) && v >= 0
}

// registerMeterStates registers the meter_input_* states.
func (b *Bot) registerMeterStates() {
	b.fsm.Register(stMeterPick, b.withCall(b.stMeterPick))
	b.fsm.Register(stMeterValue, b.withCall(b.stMeterValue))
}
