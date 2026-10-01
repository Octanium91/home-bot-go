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
//	meter_input_pick   overview of the period (which meters of the home
//	                   already have a reading) with one button per meter,
//	                   the other month (mtr:period:<period>: the readings
//	                   handed over yesterday belong to the previous month),
//	                   Finish and Cancel; callback mtr:pick:<meter> ->
//	                   meter_input_value, mtr:done -> summary with the
//	                   "Confirm submission" button (domain.CBMeterSubmit) ->
//	                   idle; a photo is stored as a meter photo of the period
//	                   (photos.go)
//	meter_input_value  text value -> Record, then back to the overview
//	                   ("add another meter?"); a photo is stored as the
//	                   photo of that meter; mtr:back returns without
//	                   recording
//
// The dialogue is entered from /meters (the current month; the previous one
// is a button away), from the reminder button meter:enter:<period> and from
// "mtr:start:<period>[:submit]". The ":submit" variant confirms the
// submission automatically when the user finishes (see cbMeterSubmit).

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
	case "settings":
		// The home has no meters yet: the dialogue ends, their settings open.
		if !c.may(permConfigure) {
			b.deny(ctx, c)
			return
		}
		if err := b.fsm.Cancel(ctx, c.actor.ID); err != nil {
			b.reportError(ctx, c, err)
			return
		}
		b.answer(ctx, c, "", false)
		text, kb := b.metersMenu(ctx, c)
		b.edit(ctx, c, text, kb)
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
	if err := b.fsm.Start(ctx, c.actor.ID, stMeterPick, data); err != nil {
		b.reportError(ctx, c, err)
		return
	}
	s := &fsm.Session{UserID: c.home.ID, State: stMeterPick, Data: data}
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

// homeMeters lists the meters to show for a period: the meters of the home
// plus any other meter that already has a reading in it, in MeterTypes
// order.
func homeMeters(settings *domain.HomeSettings, latest map[domain.MeterType]*domain.MeterReading) []domain.MeterType {
	var out []domain.MeterType
	for _, m := range domain.MeterTypes {
		if _, ok := latest[m]; ok || settings.HasMeter(m) {
			out = append(out, m)
		}
	}
	return out
}

// periodNear reports whether readings may be entered for p when cur is the
// current month: the previous, the current or the next month.
func periodNear(cur, p domain.Period) bool {
	return p == cur || p == cur.Prev() || p == cur.Next()
}

// periodsBesides are the months offered besides p when cur is the current
// month: the previous and the current one (readings handed over at the
// start of a month belong to the month before).
func periodsBesides(cur, p domain.Period) []domain.Period {
	var out []domain.Period
	for _, q := range []domain.Period{cur.Prev(), cur} {
		if q != p {
			out = append(out, q)
		}
	}
	return out
}

// periodButton switches to period q ("📅 For September 2026").
func (b *Bot) periodButton(lang domain.Language, q domain.Period, data string) models.InlineKeyboardButton {
	return btn(b.t(lang, "finance.btn_period", map[string]any{"Period": b.periodName(lang, q)}), data)
}

// meterOverview renders which meters have a reading for the period and the
// pick / other month / Finish / Cancel buttons. more selects the "add
// another meter?" wording used after a value was recorded.
func (b *Bot) meterOverview(ctx context.Context, c *call, s *fsm.Session, more bool) (string, *models.InlineKeyboardMarkup, error) {
	lang := c.lang
	p := b.sessionPeriod(c, s)
	settings, err := b.deps.Home.Settings(ctx, c.home.ID)
	if err != nil {
		return "", nil, err
	}
	readings, err := b.deps.Meters.Readings(ctx, c.home.ID, p)
	if err != nil {
		return "", nil, err
	}
	latest := latestByMeter(readings)
	meters := homeMeters(settings, latest)
	authors := b.authors(ctx, c)

	var periodRow []models.InlineKeyboardButton
	for _, q := range periodsBesides(b.currentPeriod(c), p) {
		periodRow = append(periodRow, b.periodButton(lang, q, cbMtr+"period:"+q.String()))
	}
	title := b.t(lang, "finance.meters_title", map[string]any{"Period": b.periodName(lang, p)})
	if len(meters) == 0 {
		// The meters of the home are the superuser's to choose.
		var rows [][]models.InlineKeyboardButton
		if c.may(permConfigure) {
			rows = append(rows, row(btn(b.t(lang, "finance.btn_meters_settings"), cbMtr+"settings")))
		}
		rows = append(rows, b.cancelRow(lang, cbMtr+"cancel"))
		return title + "\n\n" + b.t(lang, "finance.meters_none_configured"), keyboard(rows...), nil
	}

	var sb strings.Builder
	sb.WriteString(title)
	sb.WriteString("\n\n")
	for _, m := range meters {
		if r, ok := latest[m]; ok {
			sb.WriteString(b.t(lang, "finance.meters_line_done", map[string]any{
				"Meter": b.meterName(lang, m), "Value": formatReading(r.Value),
			}))
			if name, ok := authors[r.CreatedBy]; ok {
				sb.WriteString(" · " + b.t(lang, "finance.report_by", map[string]any{"Name": name}))
			}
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
	sb.WriteString("\n")
	sb.WriteString(b.t(lang, "finance.meters_photo_hint"))

	var rows [][]models.InlineKeyboardButton
	var cur []models.InlineKeyboardButton
	for _, m := range meters {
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
		periodRow,
		row(btn(b.t(lang, "finance.btn_meters_finish"), cbMtr+"done")),
		b.cancelRow(lang, cbMtr+"cancel"),
	)
	return sb.String(), keyboard(rows...), nil
}

// meterValuePrompt asks for the value of the session meter, showing the
// previous reading (from an earlier period) so the user can sanity-check
// the number.
func (b *Bot) meterValuePrompt(ctx context.Context, c *call, s *fsm.Session) (string, *models.InlineKeyboardMarkup, error) {
	lang := c.lang
	p := b.sessionPeriod(c, s)
	m := domain.MeterType(s.String(keyMeter))
	prev, err := b.deps.Meters.PreviousBefore(ctx, c.home.ID, m, p)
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
	sb.WriteByte('\n')
	sb.WriteString(b.t(lang, "finance.meter_photo_hint"))
	return sb.String(), keyboard(row(
		btn(b.t(lang, "core.back"), cbMtr+"back"),
		btn(b.t(lang, "core.cancel"), cbMtr+"cancel"),
	)), nil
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

// stMeterPick handles the meter choice, the other month, Finish, photos and
// unexpected input.
func (b *Bot) stMeterPick(ctx context.Context, c *call, s *fsm.Session, ev fsm.Event) (fsm.State, error) {
	if ev.Kind == fsm.EventPhoto {
		b.saveMeterPhoto(ctx, c, b.sessionPeriod(c, s), "")
		return s.State, nil
	}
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
	case strings.HasPrefix(ev.Data, cbMtr+"period:"):
		p, err := domain.ParsePeriod(strings.TrimPrefix(ev.Data, cbMtr+"period:"))
		if err != nil || !periodNear(b.currentPeriod(c), p) {
			b.answer(ctx, c, b.t(c.lang, "core.invalid_choice"), false)
			return s.State, nil
		}
		s.Set(keyPeriod, p.String())
		return b.showOverview(ctx, c, s, false)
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

// stMeterValue parses the typed value, records it and returns to the
// overview. A photo instead of a number becomes the photo of that meter:
// it is read in the background and checked on its own card.
func (b *Bot) stMeterValue(ctx context.Context, c *call, s *fsm.Session, ev fsm.Event) (fsm.State, error) {
	var value float64
	switch {
	case ev.Kind == fsm.EventCallback && ev.Data == cbMtr+"back":
		s.Del(keyMeter)
		return b.showOverview(ctx, c, s, false)
	case ev.Kind == fsm.EventPhoto:
		b.saveMeterPhoto(ctx, c, b.sessionPeriod(c, s), domain.MeterType(s.String(keyMeter)))
		s.Del(keyMeter)
		text, kb, err := b.meterOverview(ctx, c, s, true)
		if err != nil {
			return stMeterPick, err
		}
		b.reply(ctx, c, text, kb)
		return stMeterPick, nil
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
	m := domain.MeterType(s.String(keyMeter))
	p := b.sessionPeriod(c, s)
	text, err := b.recordReading(ctx, c, p, m, value, domain.SourceManual, "")
	if err != nil {
		return s.State, err
	}
	s.Del(keyMeter)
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
// confirmation with the consumption since the previous period.
func (b *Bot) recordReading(ctx context.Context, c *call, p domain.Period, m domain.MeterType, value float64, source domain.PaymentSource, photoID string) (string, error) {
	prev, err := b.deps.Meters.PreviousBefore(ctx, c.home.ID, m, p)
	if err != nil && !errors.Is(err, domain.ErrNotFound) {
		return "", err
	}
	r, err := b.deps.Meters.Record(ctx, c.home.ID, p, m, value, source, photoID)
	if err != nil {
		return "", err
	}
	b.log.Info("telegram: meter reading recorded", "user", c.home.ID, "meter", m, "period", p.String(), "value", value, "source", r.Source)
	return b.readingText(c.lang, r, prev), nil
}

// readingText confirms a recorded reading with the consumption since prev
// (nil: none). A value below the previous reading is allowed (meter
// replaced, or a typo the user can correct by entering the meter again) but
// flagged.
func (b *Bot) readingText(lang domain.Language, r, prev *domain.MeterReading) string {
	text := b.t(lang, "finance.meter_recorded", map[string]any{
		"Meter": b.meterName(lang, r.Meter), "Value": formatReading(r.Value), "Period": b.periodName(lang, r.Period),
	})
	if prev != nil {
		delta := b.deps.Meters.Consumption(prev, r)
		if delta < 0 {
			text += "\n" + b.t(lang, "finance.meter_lower_warning", map[string]any{"Prev": formatReading(prev.Value)})
		} else {
			text += "\n" + b.t(lang, "finance.meter_consumption", map[string]any{"Delta": formatDelta(delta)})
		}
	}
	return text
}

// finishMeters renders the summary of the period. With readings the
// "Confirm submission to provider" button is offered (or the submission is
// confirmed right away when the dialogue was started with autoSubmit);
// without readings the dialogue simply ends.
func (b *Bot) finishMeters(ctx context.Context, c *call, s *fsm.Session) (fsm.State, error) {
	lang := c.lang
	p := b.sessionPeriod(c, s)
	readings, err := b.deps.Meters.Readings(ctx, c.home.ID, p)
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
		if err := b.deps.Meters.ConfirmSubmitted(ctx, c.home.ID, p, b.now()); err != nil {
			return s.State, err
		}
		b.log.Info("telegram: meter readings confirmed", "user", c.home.ID, "period", p.String())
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
		prev, err := b.deps.Meters.PreviousBefore(ctx, c.home.ID, m, p)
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
