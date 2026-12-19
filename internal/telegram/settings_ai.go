package telegram

import (
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/go-telegram/bot/models"

	"github.com/Octanium91/home-bot-go/internal/aiusage"
	"github.com/Octanium91/home-bot-go/internal/domain"
	"github.com/Octanium91/home-bot-go/internal/fsm"
	"github.com/Octanium91/home-bot-go/internal/service"
)

// settings_ai.go is the "AI usage" screen of the settings (set:aiu): what
// the models cost the home today and this month, by feature, person and
// model, the prices the owner sets to see it in dollars, and the limits on
// the requests to the paid models next to what is used of them
// (domain.AILimits; ai_limits.go applies them). Callbacks:
//
//   - set:aiu            the screen;
//   - set:aiu:p:<n>      the price of the n-th model of the screen (typed);
//   - set:aiu:l          the limits;
//   - set:aiu:l:<kind>   one limit (typed; 0 for none).
//
// The usage itself is recorded where the models are asked (aiusage.Record).

// keyAIModel is the model whose price is typed (stSettingsAIPrice),
// keyAILimit the limit that is typed (stSettingsAILimit).
const (
	keyAIModel = "ai_model"
	keyAILimit = "ai_limit"
)

// aiFeatureKeys name the features on the screen.
var aiFeatureKeys = map[domain.AIFeature]string{
	domain.AIAssistant: "bot.settings.ai.f_assistant", domain.AIDigest: "bot.settings.ai.f_digest",
	domain.AIOCR: "bot.settings.ai.f_ocr", domain.AIVoice: "bot.settings.ai.f_voice", domain.AILearning: "bot.settings.ai.f_learning",
}

// aiUsageMonth reads the usage of the home this month and today (its local
// dates) with its prices.
func (b *Bot) aiUsageMonth(ctx context.Context, c *call) (month, today aiusage.Summary, err error) {
	month, today, _, err = b.aiUsageRows(ctx, c)
	return month, today, err
}

// aiUsageRows is aiUsageMonth with what counts against the limits of the
// home: PersonDay is that of the person who asked the most today.
func (b *Bot) aiUsageRows(ctx context.Context, c *call) (month, today aiusage.Summary, used domain.AIUsed, err error) {
	repo := b.deps.Repos.AIUsage
	if repo == nil {
		return aiusage.Summarize(nil, nil), aiusage.Summarize(nil, nil), used, nil
	}
	day := aiusage.Local(b.now(), c.home.Location())
	rows, err := repo.List(ctx, c.home.ID, aiusage.MonthStart(day), day)
	if err != nil {
		return month, today, used, err
	}
	used = aiusage.Used(rows, 0, day)
	used.PersonDay = aiusage.TopPerson(rows, day)
	prices, err := repo.Prices(ctx, c.home.ID)
	if err != nil {
		return month, today, used, err
	}
	var todays []domain.AIUsage
	for _, u := range rows {
		if u.Day.Equal(day) {
			todays = append(todays, u)
		}
	}
	return aiusage.Summarize(rows, prices), aiusage.Summarize(todays, prices), used, nil
}

// aiLimitLines are the limits next to what is used of them, one a line;
// all tells to list those not set too.
func (b *Bot) aiLimitLines(lang domain.Language, limits domain.AILimits, used domain.AIUsed, all bool) []string {
	var lines []string
	for _, k := range domain.AILimitKinds {
		limit := b.t(lang, "bot.settings.ai.no_limit")
		if v := limits.Of(k); v > 0 {
			limit = strconv.Itoa(v)
		} else if !all {
			continue
		}
		lines = append(lines, b.t(lang, "bot.settings.ai.limit_line", map[string]any{
			"Name": b.t(lang, "bot.settings.ai.limit."+string(k)), "Used": used.Of(k), "Limit": limit,
		}))
	}
	return lines
}

// aiLimitsMenu renders the limits (set:aiu:l); note (when not empty) comes
// first.
func (b *Bot) aiLimitsMenu(ctx context.Context, c *call, note string) (string, *models.InlineKeyboardMarkup) {
	lang := c.lang
	s, err := b.deps.Home.Settings(ctx, c.home.ID)
	if err != nil {
		return b.t(lang, "core.error_generic"), keyboard(b.backRow(lang, cbSet+"aiu"))
	}
	_, _, used, err := b.aiUsageRows(ctx, c)
	if err != nil {
		b.log.Warn("telegram: load the AI usage", "home", c.home.ID, "err", err)
		return b.t(lang, "core.error_generic"), keyboard(b.backRow(lang, cbSet+"aiu"))
	}
	var lines []string
	if note != "" {
		lines = append(lines, note, "")
	}
	lines = append(lines, b.t(lang, "bot.settings.ai.limits_title"), "")
	lines = append(lines, b.aiLimitLines(lang, s.AILimits, used, true)...)
	var rows [][]models.InlineKeyboardButton
	for _, k := range domain.AILimitKinds {
		limit := b.t(lang, "bot.settings.ai.no_limit")
		if v := s.AILimits.Of(k); v > 0 {
			limit = strconv.Itoa(v)
		}
		rows = append(rows, row(btn(b.t(lang, "bot.settings.ai.btn_limit", map[string]any{
			"Name": b.t(lang, "bot.settings.ai.limit."+string(k)), "Limit": limit,
		}), cbSet+"aiu:l:"+string(k))))
	}
	rows = append(rows, b.backRow(lang, cbSet+"aiu"))
	return strings.Join(lines, "\n"), keyboard(rows...)
}

// tokenCount writes a number of tokens shortly: 950, 12.3k, 4.5M.
func tokenCount(n int64) string {
	switch {
	case n >= 1_000_000:
		return strconv.FormatFloat(float64(n)/1e6, 'f', 1, 64) + "M"
	case n >= 10_000:
		return strconv.FormatInt((n+500)/1000, 10) + "k"
	case n >= 1000:
		return strconv.FormatFloat(float64(n)/1e3, 'f', 1, 64) + "k"
	}
	return strconv.FormatInt(n, 10)
}

// dollars writes an estimate in US dollars.
func dollars(v float64) string {
	if v > 0 && v < 0.01 {
		return "<$0.01"
	}
	return fmt.Sprintf("$%.2f", v)
}

// aiTotalsLine is one line of totals: requests, tokens (in/out), searches
// and the estimate when there is a price.
func (b *Bot) aiTotalsLine(lang domain.Language, t aiusage.Totals) string {
	s := b.t(lang, "bot.settings.ai.totals", map[string]any{
		"Requests": t.Requests, "Tokens": tokenCount(t.Tokens()), "In": tokenCount(t.PromptTokens), "Out": tokenCount(t.OutputTokens),
	})
	if t.Failed > 0 {
		s += b.t(lang, "bot.settings.ai.failed", map[string]any{"Count": t.Failed})
	}
	if t.Searches > 0 {
		s += b.t(lang, "bot.settings.ai.searches", map[string]any{"Count": t.Searches})
	}
	if t.Priced {
		s += " · ≈ " + dollars(t.Cost)
	}
	return s
}

// aiUsageMenu renders the screen; note (when not empty) comes first.
func (b *Bot) aiUsageMenu(ctx context.Context, c *call, note string) (string, *models.InlineKeyboardMarkup) {
	lang := c.lang
	month, today, used, err := b.aiUsageRows(ctx, c)
	var s *domain.HomeSettings
	if err == nil {
		s, err = b.deps.Home.Settings(ctx, c.home.ID)
	}
	if err != nil {
		b.log.Warn("telegram: load the AI usage", "home", c.home.ID, "err", err)
		return b.t(lang, "core.error_generic"), keyboard(b.backRow(lang, cbSet+"more"))
	}
	var lines []string
	if note != "" {
		lines = append(lines, note, "")
	}
	lines = append(lines, b.t(lang, "bot.settings.ai.title"), "")
	if month.All.Requests == 0 {
		lines = append(lines, b.t(lang, "bot.settings.ai.none"))
	} else {
		lines = append(lines,
			b.t(lang, "bot.settings.ai.today")+" "+b.aiTotalsLine(lang, today.All),
			b.t(lang, "bot.settings.ai.month")+" "+b.aiTotalsLine(lang, month.All),
			"", b.t(lang, "bot.settings.ai.by_feature"))
		for _, f := range domain.AIFeatures {
			if t, ok := month.ByFeature[f]; ok {
				lines = append(lines, b.t(lang, aiFeatureKeys[f])+": "+b.aiTotalsLine(lang, t))
			}
		}
		names := map[int64]string{0: b.t(lang, "bot.settings.ai.the_home")}
		if people, err := b.deps.Home.Members(ctx, c.home.ID, true); err == nil {
			for _, p := range people {
				names[p.ID] = p.DisplayName()
			}
		}
		lines = append(lines, "", b.t(lang, "bot.settings.ai.by_person"))
		for i, p := range month.People {
			if i == 5 {
				break
			}
			name, ok := names[p.ActorID]
			if !ok {
				name = b.t(lang, "bot.settings.ai.someone")
			}
			lines = append(lines, "• "+name+": "+tokenCount(p.Tokens()))
		}
		lines = append(lines, "", b.t(lang, "bot.settings.ai.by_model"))
		for _, m := range month.Models {
			line := "• " + m.Model + " (" + m.Provider + "): " + tokenCount(m.Tokens())
			switch {
			case !aiusage.Billed(m.Provider):
				line += " · " + b.t(lang, "bot.settings.ai.local")
			case m.Priced:
				line += " · ≈ " + dollars(m.Cost)
			}
			lines = append(lines, line)
		}
		lines = append(lines, "", b.t(lang, "bot.settings.ai.estimate"))
	}
	if s.AILimits.Any() {
		lines = append(lines, "", b.t(lang, "bot.settings.ai.limits_head"))
		lines = append(lines, b.aiLimitLines(lang, s.AILimits, used, false)...)
	} else {
		lines = append(lines, "", b.t(lang, "bot.settings.ai.limits_none"))
	}
	var rows [][]models.InlineKeyboardButton
	for i, m := range month.Models {
		if !aiusage.Billed(m.Provider) || m.Model == "" {
			continue
		}
		key := "bot.settings.ai.btn_price"
		if m.HasPrice {
			key = "bot.settings.ai.btn_price_set"
		}
		rows = append(rows, row(btn(b.t(lang, key, map[string]any{"Model": m.Model}), cbSet+"aiu:p:"+strconv.Itoa(i))))
	}
	if b.deps.Repos.AIUsage != nil {
		rows = append(rows, row(btn(b.t(lang, "bot.settings.ai.btn_limits"), cbSet+"aiu:l")))
	}
	rows = append(rows, b.backRow(lang, cbSet+"more"))
	return strings.Join(lines, "\n"), keyboard(rows...)
}

// cbAIUsage handles set:aiu[:...].
func (b *Bot) cbAIUsage(ctx context.Context, c *call, arg string) {
	lang := c.lang
	parts := splitArg(arg)
	switch part(parts, 0) {
	case "":
		b.answer(ctx, c, "", false)
		text, kb := b.aiUsageMenu(ctx, c, "")
		b.edit(ctx, c, text, kb)
	case "p":
		month, _, err := b.aiUsageMonth(ctx, c)
		if err != nil {
			b.reportError(ctx, c, err)
			return
		}
		i, err := strconv.Atoi(part(parts, 1))
		if err != nil || i < 0 || i >= len(month.Models) || !aiusage.Billed(month.Models[i].Provider) || b.deps.Repos.AIUsage == nil {
			b.answer(ctx, c, b.t(lang, "core.invalid_choice"), false)
			return
		}
		b.startInput(ctx, c, stSettingsAIPrice, map[string]any{keyAIModel: month.Models[i].Model})
	case "l":
		kind := domain.AILimitKind(part(parts, 1))
		switch {
		case kind == "":
			b.answer(ctx, c, "", false)
			text, kb := b.aiLimitsMenu(ctx, c, "")
			b.edit(ctx, c, text, kb)
		case slices.Contains(domain.AILimitKinds, kind) && b.deps.Repos.AIUsage != nil:
			b.startInput(ctx, c, stSettingsAILimit, map[string]any{keyAILimit: string(kind)})
		default:
			b.answer(ctx, c, b.t(lang, "core.invalid_choice"), false)
		}
	default:
		b.answer(ctx, c, b.t(lang, "core.invalid_choice"), false)
	}
}

// parsePrice reads "<input> <output> [<search>]" in US dollars (commas as
// decimal points too); "0" alone forgets the price (ok, nil).
func parsePrice(text string) (p *domain.AIPrice, ok bool) {
	fields := strings.Fields(strings.ReplaceAll(strings.ReplaceAll(text, "$", ""), ",", "."))
	if len(fields) == 1 && fields[0] == "0" {
		return nil, true
	}
	if len(fields) < 2 || len(fields) > 3 {
		return nil, false
	}
	var v [3]float64
	for i, f := range fields {
		x, err := strconv.ParseFloat(f, 64)
		if err != nil || x < 0 || x > 100000 {
			return nil, false
		}
		v[i] = x
	}
	return &domain.AIPrice{Input: v[0], Output: v[1], Search: v[2]}, true
}

// parseLimit reads a limit: a whole number of requests, 0 for none.
func parseLimit(text string) (int, bool) {
	n, err := strconv.Atoi(strings.ReplaceAll(strings.TrimSpace(text), " ", ""))
	if err != nil || n < 0 || n > domain.MaxAILimit {
		return 0, false
	}
	return n, true
}

// registerAIUsageStates registers the price and the limit inputs of the
// screen.
func (b *Bot) registerAIUsageStates() {
	b.registerTextInput(stSettingsAILimit, textInput{
		prompt: func(_ context.Context, c *call, s *fsm.Session) (string, *models.InlineKeyboardMarkup) {
			return b.t(c.lang, "bot.settings.ai.prompt_limit", map[string]any{"Name": b.t(c.lang, "bot.settings.ai.limit."+s.String(keyAILimit))}),
				keyboard(b.cancelRow(c.lang, cbSet+"cancel"))
		},
		apply: func(ctx context.Context, c *call, s *fsm.Session, text string) error {
			n, ok := parseLimit(text)
			kind := domain.AILimitKind(s.String(keyAILimit))
			if !ok || !slices.Contains(domain.AILimitKinds, kind) {
				return &service.ValidationError{Reason: service.ReasonAILimit}
			}
			return b.updateSettings(ctx, c, func(st *domain.HomeSettings) { st.AILimits.Set(kind, n) })
		},
		done: func(ctx context.Context, c *call, _ *fsm.Session) {
			text, kb := b.aiLimitsMenu(ctx, c, b.t(c.lang, "bot.settings.saved"))
			b.reply(ctx, c, text, kb)
		},
	})
	b.registerTextInput(stSettingsAIPrice, textInput{
		prompt: func(_ context.Context, c *call, s *fsm.Session) (string, *models.InlineKeyboardMarkup) {
			return b.t(c.lang, "bot.settings.ai.prompt_price", map[string]any{"Model": s.String(keyAIModel)}),
				keyboard(b.cancelRow(c.lang, cbSet+"cancel"))
		},
		apply: func(ctx context.Context, c *call, s *fsm.Session, text string) error {
			p, ok := parsePrice(text)
			if !ok {
				return &service.ValidationError{Reason: "ai_price"}
			}
			model := s.String(keyAIModel)
			if p == nil {
				return b.deps.Repos.AIUsage.DeletePrice(ctx, c.home.ID, model)
			}
			p.Model = model
			return b.deps.Repos.AIUsage.SetPrice(ctx, c.home.ID, *p)
		},
		done: func(ctx context.Context, c *call, _ *fsm.Session) {
			text, kb := b.aiUsageMenu(ctx, c, b.t(c.lang, "bot.settings.saved"))
			b.reply(ctx, c, text, kb)
		},
	})
}
