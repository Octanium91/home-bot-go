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
//	meter_input_pick   the checklist of the period (the meters of the home,
//	                   each with its reading or "not yet") with one button
//	                   per meter, the other month (mtr:period:<period>: the
//	                   readings handed over at the start of a month belong
//	                   to the one before) and Done; mtr:pick:<meter> ->
//	                   meter_input_value, mtr:done -> the summary with the
//	                   "Readings submitted" button (domain.CBMeterSubmit) ->
//	                   idle; a photo is stored as a meter photo of the period
//	                   (photos.go)
//	meter_input_value  the value typed is recorded and the checklist comes
//	                   back in the same message, or the summary once every
//	                   meter of the home has a reading; a value lower than
//	                   the previous reading is asked about first
//	                   (mtr:lowok records it, mtr:retype asks again); a photo
//	                   is stored as the photo of that meter; mtr:back returns
//	                   without recording
//
// A prompt answered by typing loses its buttons (keyPromptMsg). The
// dialogue is entered from /meters (the current month; the previous one is
// a button away), from the reminder button meter:enter:<period> and from
// "mtr:start:<period>[:submit]". The ":submit" variant confirms the
// submission automatically when the user finishes (see cbMeterSubmit).

// keyLowValue keeps a value lower than the previous reading while the user
// is asked whether it is right.
const keyLowValue = "low_value"

// keySuggest is the reading a doubted one may have meant (service.ReadingDoubt).
const keySuggest = "suggest"

// cmdMeters starts the dialogue for the current month.
func (b *Bot) cmdMeters(ctx context.Context, c *call) {
	b.startMeters(ctx, c, b.currentPeriod(c), false, false)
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
		b.startMeters(ctx, c, p, part(parts, 2) == "submit", false)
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
// shows the checklist in place of the button's message, or as a new one
// (anew: the message keeps what it says, a reminder its deadline).
func (b *Bot) startMeters(ctx context.Context, c *call, p domain.Period, autoSubmit, anew bool) {
	data := map[string]any{keyPeriod: p.String()}
	if autoSubmit {
		data[keyAutoSubmit] = true
	}
	if err := b.fsm.Start(ctx, c.actor.ID, stMeterPick, data); err != nil {
		b.reportError(ctx, c, err)
		return
	}
	s := &fsm.Session{UserID: c.home.ID, State: stMeterPick, Data: data}
	text, kb, err := b.meterOverview(ctx, c, s, "")
	if err != nil {
		b.reportError(ctx, c, err)
		return
	}
	b.answer(ctx, c, "", false)
	if anew {
		b.reply(ctx, c, text, kb)
		return
	}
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
// plus any other meter that already has a reading in it (the one-zone
// electricity meter before a day/night one, say), in AllMeterTypes order.
func homeMeters(settings *domain.HomeSettings, latest map[domain.MeterType]*domain.MeterReading) []domain.MeterType {
	var out []domain.MeterType
	for _, m := range domain.AllMeterTypes {
		if _, ok := latest[m]; ok || settings.HasMeter(m) {
			out = append(out, m)
		}
	}
	return out
}

// metersDone counts the meters of the home with a reading among latest.
func metersDone(settings *domain.HomeSettings, latest map[domain.MeterType]*domain.MeterReading) int {
	n := 0
	for _, m := range settings.Meters {
		if _, ok := latest[m]; ok {
			n++
		}
	}
	return n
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

// periodButton switches to month q, labelled by the message id
// ("📅 Enter for August", "📅 It is for August").
func (b *Bot) periodButton(lang domain.Language, id string, q domain.Period, data string) models.InlineKeyboardButton {
	return btn(b.t(lang, id, map[string]any{"Month": b.monthName(lang, q)}), data)
}

// meterOverview renders the checklist of the period: its deadline, the
// meters with their readings (who entered them, in a home of several
// people), a button per meter, the other month and Done. head, when set,
// opens the message (what was just recorded).
func (b *Bot) meterOverview(ctx context.Context, c *call, s *fsm.Session, head string) (string, *models.InlineKeyboardMarkup, error) {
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

	var lines []string
	if head != "" {
		lines = append(lines, head, "")
	}
	lines = append(lines, b.t(lang, "finance.meters_title", map[string]any{"Period": b.periodName(lang, p)}))
	if len(meters) == 0 {
		// The meters of the home are the superuser's to choose.
		var rows [][]models.InlineKeyboardButton
		if c.may(permConfigure) {
			rows = append(rows, row(btn(b.t(lang, "finance.btn_meters_settings"), cbMtr+"settings")))
		}
		rows = append(rows, b.cancelRow(lang, cbMtr+"cancel"))
		lines = append(lines, "", b.t(lang, "finance.meters_none_configured"))
		return strings.Join(lines, "\n"), keyboard(rows...), nil
	}
	if submitted, err := b.deps.Meters.IsSubmitted(ctx, c.home.ID, p); err == nil && !submitted {
		lines = append(lines, b.t(lang, "finance.meters_deadline", map[string]any{
			"Date": b.shortDate(lang, b.deps.Meters.DueDate(settings, p, c.home.Location())),
		}))
	}
	lines = append(lines, "")
	authors := b.authors(ctx, c)
	for _, m := range meters {
		r, ok := latest[m]
		if !ok {
			lines = append(lines, b.t(lang, "finance.meters_line_missing", map[string]any{"Meter": b.meterLabel(lang, m)}))
			continue
		}
		line := b.t(lang, "finance.meters_line_done", map[string]any{"Meter": b.meterLabel(lang, m), "Value": b.readingValue(lang, m, r.Value)})
		if name, ok := authors[r.CreatedBy]; ok {
			line += " · " + b.t(lang, "finance.report_by", map[string]any{"Name": name})
		}
		lines = append(lines, line)
	}
	lines = append(lines, "", b.t(lang, "finance.meters_pick"))

	var rows [][]models.InlineKeyboardButton
	var cur []models.InlineKeyboardButton
	for _, m := range meters {
		cur = append(cur, btn(b.meterLabel(lang, m), cbMtr+"pick:"+string(m)))
		if len(cur) == 2 {
			rows = append(rows, cur)
			cur = nil
		}
	}
	if len(cur) > 0 {
		rows = append(rows, cur)
	}
	var periodRow []models.InlineKeyboardButton
	for _, q := range periodsBesides(b.currentPeriod(c), p) {
		periodRow = append(periodRow, b.periodButton(lang, "finance.btn_period", q, cbMtr+"period:"+q.String()))
	}
	rows = append(rows, periodRow, row(btn(b.t(lang, "finance.btn_meters_finish"), cbMtr+"done")))
	return strings.Join(lines, "\n"), keyboard(rows...), nil
}

// meterValuePrompt asks for the value of the session meter, showing the
// previous reading (from an earlier period) so the user can sanity-check
// the number, and the one of this month when there is one already.
func (b *Bot) meterValuePrompt(ctx context.Context, c *call, s *fsm.Session) (string, *models.InlineKeyboardMarkup, error) {
	lang := c.lang
	p := b.sessionPeriod(c, s)
	m := domain.MeterType(s.String(keyMeter))
	prev, err := b.deps.Meters.PreviousBefore(ctx, c.home.ID, m, p)
	if err != nil && !errors.Is(err, domain.ErrNotFound) {
		return "", nil, err
	}
	lines := []string{b.t(lang, "finance.meter_value_prompt", map[string]any{
		"Meter": b.meterLabel(lang, m), "Period": b.monthName(lang, p),
	})}
	if prev != nil {
		lines = append(lines, b.t(lang, "finance.meter_prev", map[string]any{
			"Value": b.readingValue(lang, m, prev.Value), "Period": b.monthName(lang, prev.Period),
		}))
	} else {
		lines = append(lines, b.t(lang, "finance.meter_no_prev"))
	}
	if rs, err := b.deps.Meters.Readings(ctx, c.home.ID, p); err == nil {
		if r, ok := latestByMeter(rs)[m]; ok {
			lines = append(lines, b.t(lang, "finance.meter_current", map[string]any{"Value": b.readingValue(lang, m, r.Value)}))
		}
	}
	lines = append(lines, b.t(lang, "finance.meter_photo_hint"))
	return strings.Join(lines, "\n"), keyboard(b.backRow(lang, cbMtr+"back")), nil
}

// showOverview renders the checklist in place of the button's message (a
// new message for a typed input) and returns meter_input_pick.
func (b *Bot) showOverview(ctx context.Context, c *call, s *fsm.Session, head string) (fsm.State, error) {
	text, kb, err := b.meterOverview(ctx, c, s, head)
	if err != nil {
		return s.State, err
	}
	b.answer(ctx, c, "", false)
	b.edit(ctx, c, text, kb)
	return stMeterPick, nil
}

// stMeterPick handles the meter choice, the other month, Done, photos and
// unexpected input.
func (b *Bot) stMeterPick(ctx context.Context, c *call, s *fsm.Session, ev fsm.Event) (fsm.State, error) {
	if ev.Kind == fsm.EventPhoto {
		b.saveMeterPhoto(ctx, c, b.sessionPeriod(c, s), "")
		return s.State, nil
	}
	if ev.Kind != fsm.EventCallback {
		b.answer(ctx, c, b.t(c.lang, "core.invalid_choice"), false)
		text, kb, err := b.meterOverview(ctx, c, s, b.t(c.lang, "finance.meters_pick_first"))
		if err != nil {
			return s.State, err
		}
		b.reply(ctx, c, text, kb)
		return s.State, nil
	}
	switch {
	case ev.Data == cbMtr+"done":
		return b.finishMeters(ctx, c, s, "")
	case strings.HasPrefix(ev.Data, cbMtr+"period:"):
		p, err := domain.ParsePeriod(strings.TrimPrefix(ev.Data, cbMtr+"period:"))
		if err != nil || !periodNear(b.currentPeriod(c), p) {
			b.answer(ctx, c, b.t(c.lang, "core.invalid_choice"), false)
			return s.State, nil
		}
		s.Set(keyPeriod, p.String())
		return b.showOverview(ctx, c, s, "")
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
		s.Set(keyPromptMsg, c.in.messageID)
		return stMeterValue, nil
	default:
		b.answer(ctx, c, b.t(c.lang, "core.invalid_choice"), false)
		return s.State, nil
	}
}

// stMeterValue parses the typed value and records it; a value lower than
// the previous reading is asked about first. A photo instead of a number
// becomes the photo of that meter: it is read in the background and checked
// on its own card.
func (b *Bot) stMeterValue(ctx context.Context, c *call, s *fsm.Session, ev fsm.Event) (fsm.State, error) {
	lang := c.lang
	m := domain.MeterType(s.String(keyMeter))
	p := b.sessionPeriod(c, s)
	var (
		value     float64
		confirmed bool
	)
	switch {
	case ev.Kind == fsm.EventCallback && ev.Data == cbMtr+"back":
		s.Del(keyMeter)
		s.Del(keyLowValue)
		s.Del(keySuggest)
		return b.showOverview(ctx, c, s, "")
	case ev.Kind == fsm.EventCallback && ev.Data == cbMtr+"retype":
		s.Del(keyLowValue)
		s.Del(keySuggest)
		text, kb, err := b.meterValuePrompt(ctx, c, s)
		if err != nil {
			return s.State, err
		}
		b.answer(ctx, c, "", false)
		b.edit(ctx, c, text, kb)
		s.Set(keyPromptMsg, c.in.messageID)
		return s.State, nil
	case ev.Kind == fsm.EventCallback && ev.Data == cbMtr+"lowok" && s.Has(keyLowValue):
		value, confirmed = s.Float(keyLowValue), true
	case ev.Kind == fsm.EventCallback && ev.Data == cbMtr+"sugg" && s.Has(keySuggest):
		value, confirmed = s.Float(keySuggest), true
	case ev.Kind == fsm.EventPhoto:
		b.clearPrompt(ctx, c, s)
		b.saveMeterPhoto(ctx, c, p, m)
		s.Del(keyMeter)
		s.Del(keyLowValue)
		s.Del(keySuggest)
		text, kb, err := b.meterOverview(ctx, c, s, "")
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
		b.answer(ctx, c, b.t(lang, "core.invalid_choice"), false)
		text, kb, err := b.meterValuePrompt(ctx, c, s)
		if err != nil {
			return s.State, err
		}
		b.reply(ctx, c, text, kb)
		return s.State, nil
	}
	prev, err := b.deps.Meters.PreviousBefore(ctx, c.home.ID, m, p)
	if err != nil && !errors.Is(err, domain.ErrNotFound) {
		return s.State, err
	}
	if prev != nil && value < prev.Value && !confirmed {
		// A typo, or a meter replaced: asked before it spoils the
		// consumption.
		b.clearPrompt(ctx, c, s)
		s.Set(keyLowValue, value)
		id, err := b.sendTextID(ctx, c.chatID, b.t(lang, "finance.meter_lower_confirm", map[string]any{
			"Value": b.readingValue(lang, m, value), "Prev": b.readingValue(lang, m, prev.Value),
		}), keyboard(row(
			btn(b.t(lang, "finance.btn_meter_lower_ok"), cbMtr+"lowok"),
			btn(b.t(lang, "finance.btn_meter_retype"), cbMtr+"retype"),
		)))
		if err != nil {
			return s.State, err
		}
		s.Set(keyPromptMsg, id)
		return s.State, nil
	}
	if !confirmed {
		// Far more than the meter ever used: a lost decimal point, most
		// likely; asked before it spoils the consumption and the reports.
		d, err := b.deps.Meters.Doubt(ctx, c.home.ID, m, p, value)
		if err != nil {
			return s.State, err
		}
		if d != nil {
			b.clearPrompt(ctx, c, s)
			s.Set(keyLowValue, value)
			var rows [][]models.InlineKeyboardButton
			if d.Suggest > 0 {
				s.Set(keySuggest, d.Suggest)
				rows = append(rows, row(btn(b.t(lang, "finance.btn_reading_suggest", map[string]any{"Value": b.readingValue(lang, m, d.Suggest)}), cbMtr+"sugg")))
			} else {
				s.Del(keySuggest)
			}
			rows = append(rows, row(btn(b.t(lang, "finance.btn_meter_lower_ok"), cbMtr+"lowok"), btn(b.t(lang, "finance.btn_meter_retype"), cbMtr+"retype")))
			id, err := b.sendTextID(ctx, c.chatID, b.t(lang, "finance.meter_doubt_confirm", map[string]any{"Value": b.readingValue(lang, m, value)})+"\n"+b.doubtLine(lang, m, d), keyboard(rows...))
			if err != nil {
				return s.State, err
			}
			s.Set(keyPromptMsg, id)
			return s.State, nil
		}
	}
	r, err := b.deps.Meters.Record(ctx, c.home.ID, p, m, value, domain.SourceManual, "")
	if err != nil {
		return s.State, err
	}
	b.log.Info("telegram: meter reading recorded", "user", c.home.ID, "meter", m, "period", p.String(), "value", value, "source", r.Source)
	b.answer(ctx, c, b.t(lang, "finance.saved_toast"), false)
	if c.in.kind != inputCallback {
		b.clearPrompt(ctx, c, s)
	}
	s.Del(keyMeter)
	s.Del(keyLowValue)
	s.Del(keySuggest)
	s.Del(keyPromptMsg)
	return b.afterReading(ctx, c, s, b.readingText(lang, r, prev))
}

// afterReading shows what was recorded (line) with the checklist, or with
// the summary once every meter of the home has a reading of the month.
func (b *Bot) afterReading(ctx context.Context, c *call, s *fsm.Session, line string) (fsm.State, error) {
	settings, err := b.deps.Home.Settings(ctx, c.home.ID)
	if err != nil {
		return stMeterPick, err
	}
	readings, err := b.deps.Meters.Readings(ctx, c.home.ID, b.sessionPeriod(c, s))
	if err != nil {
		return stMeterPick, err
	}
	if len(settings.Meters) > 0 && metersDone(settings, latestByMeter(readings)) == len(settings.Meters) {
		return b.finishMeters(ctx, c, s, line)
	}
	return b.showOverview(ctx, c, s, line)
}

// readingText says what was recorded, with the consumption since prev
// (nil: none). A value below the previous reading (a meter replaced, the
// user said so) is flagged.
func (b *Bot) readingText(lang domain.Language, r, prev *domain.MeterReading) string {
	text := b.t(lang, "finance.meter_recorded", map[string]any{
		"Meter": b.meterLabel(lang, r.Meter), "Value": b.readingValue(lang, r.Meter, r.Value), "Period": b.monthName(lang, r.Period),
	})
	if prev != nil {
		delta := b.deps.Meters.Consumption(prev, r)
		if delta < 0 {
			text += "\n" + b.t(lang, "finance.meter_lower_warning", map[string]any{"Prev": b.readingValue(lang, r.Meter, prev.Value)})
		} else {
			text += "\n" + b.t(lang, "finance.meter_consumption", map[string]any{"Delta": b.deltaValue(lang, r.Meter, delta)})
		}
	}
	return text
}

// finishMeters ends the dialogue with the summary of the period (head, when
// set, opens it: what was recorded last): the readings with their
// consumption, how many of the meters of the home are in when not all, and
// the "Readings submitted" button (or the submission confirmed right away
// when the dialogue was started with autoSubmit). Without readings the
// dialogue simply ends.
func (b *Bot) finishMeters(ctx context.Context, c *call, s *fsm.Session, head string) (fsm.State, error) {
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
	settings, err := b.deps.Home.Settings(ctx, c.home.ID)
	if err != nil {
		return s.State, err
	}
	text, err := b.meterSummary(ctx, c, p, readings)
	if err != nil {
		return s.State, err
	}
	if done := metersDone(settings, latestByMeter(readings)); done < len(settings.Meters) {
		text += "\n" + b.t(lang, "finance.meters_partial", map[string]any{"Done": done, "Total": len(settings.Meters)})
	}
	if head != "" {
		text = head + "\n\n" + text
	}
	if s.Bool(keyAutoSubmit) {
		if err := b.deps.Meters.ConfirmSubmitted(ctx, c.home.ID, p, b.now()); err != nil {
			return s.State, err
		}
		b.log.Info("telegram: meter readings confirmed", "user", c.home.ID, "period", p.String())
		b.answer(ctx, c, b.t(lang, "finance.meters_submitted_toast"), false)
		b.edit(ctx, c, text+"\n\n"+b.t(lang, "finance.meters_submitted", map[string]any{"Period": b.monthName(lang, p)}), nil)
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
	lines := []string{b.t(lang, "finance.meters_summary", map[string]any{"Period": b.periodName(lang, p)})}
	for _, m := range domain.AllMeterTypes {
		r, ok := latest[m]
		if !ok {
			continue
		}
		line := b.t(lang, "finance.meters_summary_line", map[string]any{
			"Meter": b.meterLabel(lang, m), "Value": b.readingValue(lang, m, r.Value),
		})
		prev, err := b.deps.Meters.PreviousBefore(ctx, c.home.ID, m, p)
		if err != nil && !errors.Is(err, domain.ErrNotFound) {
			return "", err
		}
		if prev != nil {
			line += " (" + b.deltaValue(lang, m, b.deps.Meters.Consumption(prev, r)) + ")"
		}
		lines = append(lines, line)
	}
	return strings.Join(lines, "\n"), nil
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
