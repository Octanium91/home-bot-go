package telegram

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/go-telegram/bot/models"

	"github.com/Octanium91/home-bot-go/internal/domain"
	"github.com/Octanium91/home-bot-go/internal/llm"
	"github.com/Octanium91/home-bot-go/internal/ocr"
	"github.com/Octanium91/home-bot-go/internal/scheduler"
)

// digest.go is the bot's side of the morning digest (internal/scheduler,
// digest.go): every person's own settings ("me:digest...": on or off, the
// hour, the parts), and the writer of the parts a model writes (Advise):
// one request to the assistant's model of the home a person a day, logged
// like a question to the assistant.

// The Bot writes the AI parts of the digest.
var _ scheduler.Advisor = (*Bot)(nil)

// adviseTimeout bounds the request of one person's digest.
const adviseTimeout = 2 * time.Minute

// digestLabels are the line labels of the model's answer, by part.
var digestLabels = map[domain.DigestPart]string{
	domain.DigestTip:      "TIP",
	domain.DigestHolidays: "HOLIDAYS",
	domain.DigestFun:      "FUN",
}

// Advise implements scheduler.Advisor with the assistant's model of the
// home; nothing when the home has none.
func (b *Bot) Advise(ctx context.Context, home, person *domain.User, lang domain.Language, facts string, parts []domain.DigestPart) map[domain.DigestPart]string {
	s, err := b.deps.Home.Settings(ctx, home.ID)
	if err != nil {
		return nil
	}
	model, ok := b.assistantModel(s)
	if !ok || len(parts) == 0 {
		return nil
	}
	if model.Name() == ocr.ReaderOllama {
		b.gpu.Lock()
		defer b.gpu.Unlock()
	}
	ctx, cancel := context.WithTimeout(ctx, adviseTimeout)
	defer cancel()
	start := b.now()
	msgs := []llm.Message{
		{Role: llm.RoleSystem, Content: digestPrompt(lang, parts)},
		{Role: llm.RoleUser, Content: facts},
	}
	reply, err := model.Chat(ctx, msgs, nil, askOptions)
	q := &domain.AssistantRequest{
		UserID: home.ID, ActorID: person.ID, Role: person.Role, Language: lang, AskedAt: start,
		Question: "[digest] " + joinParts(parts), Provider: model.Name(), Model: model.Model(), Rounds: 1,
		Duration: b.now().Sub(start), Status: "ok",
	}
	var out map[domain.DigestPart]string
	if err != nil {
		q.Status, q.Error = "error", err.Error()
		b.log.Warn("telegram: the AI parts of the digest", "home", home.ID, "err", err)
	} else {
		q.Answer, q.PromptTokens, q.OutputTokens = reply.Message.Content, reply.Usage.PromptTokens, reply.Usage.OutputTokens
		if reply.Model != "" {
			q.Model = reply.Model
		}
		out = parseDigestAnswer(reply.Message.Content, parts)
		if len(out) == 0 {
			q.Status = "no_answer"
		}
	}
	if b.deps.Repos.AssistantLog != nil {
		lctx, lcancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		if err := b.deps.Repos.AssistantLog.Add(lctx, q); err != nil {
			b.log.Warn("telegram: log the digest request", "err", err)
		}
		lcancel()
	}
	return out
}

// digestLanguages name the languages of the answers.
var digestLanguages = map[domain.Language]string{domain.LangEN: "English", domain.LangUK: "Ukrainian", domain.LangRU: "Russian"}

// digestPrompt asks for the parts, one line each, in the person's language.
func digestPrompt(lang domain.Language, parts []domain.DigestPart) string {
	name := digestLanguages[lang]
	if name == "" {
		name = "English"
	}
	var sb strings.Builder
	fmt.Fprintf(&sb, "You write a few lines of the morning digest a home's Telegram bot sends to a person of the home. "+
		"The facts of the home are in the message. Write in %s. Answer only with the lines asked for below, each on its own "+
		"line and starting with its label; no other text, no Markdown.\n", name)
	for _, p := range parts {
		switch p {
		case domain.DigestTip:
			sb.WriteString("TIP: one practical sentence for today from the facts: the weather hour by hour (say when rain, " +
				"snow or strong wind come and go, with the hours), a blackout and the battery. Use only the facts given; " +
				"do not invent times or numbers.\n")
		case domain.DigestHolidays:
			sb.WriteString("HOLIDAYS: today's holidays and observances: of the country of the home, international, and the " +
				"day of the city of the home if it is today; at most three, comma-separated. Only those you are sure fall on " +
				"exactly this date; if none, or you are not sure, write HOLIDAYS: -\n")
		case domain.DigestFun:
			sb.WriteString("FUN: one short interesting fact or a light joke for the family, at most two sentences; " +
				"nothing about politics, war or blackouts.\n")
		}
	}
	return sb.String()
}

// parseDigestAnswer takes the labelled lines of the model's answer; a
// part written "-" or missing is left out.
func parseDigestAnswer(text string, parts []domain.DigestPart) map[domain.DigestPart]string {
	out := map[domain.DigestPart]string{}
	for _, line := range strings.Split(text, "\n") {
		line = strings.TrimSpace(strings.Trim(strings.TrimSpace(line), "*"))
		for _, p := range parts {
			label := digestLabels[p] + ":"
			if !strings.HasPrefix(strings.ToUpper(line), label) {
				continue
			}
			v := strings.TrimSpace(strings.Trim(strings.TrimSpace(line[len(label):]), "*"))
			if v != "" && v != "-" && v != "—" {
				out[p] = v
			}
		}
	}
	return out
}

func joinParts(parts []domain.DigestPart) string {
	names := make([]string, len(parts))
	for i, p := range parts {
		names[i] = string(p)
	}
	return strings.Join(names, ",")
}

// --- the person's settings ---------------------------------------------------

// digestHours are the hours offered for the digest.
var digestHours = []int{6, 7, 8, 9, 10, 11, 12}

// digestButton names the state of the caller's digest on the button of the
// personal settings.
func (b *Bot) digestButton(c *call) string {
	state := b.t(c.lang, "bot.me.digest_off")
	if c.actor.DigestEnabled {
		state = fmt.Sprintf("%d:00", c.actor.DigestHour)
	}
	return b.t(c.lang, "bot.me.btn_digest", map[string]any{"State": state})
}

// digestMenu renders the caller's digest: on or off, the hour, the parts.
func (b *Bot) digestMenu(ctx context.Context, c *call) (string, *models.InlineKeyboardMarkup) {
	lang, u := c.lang, c.actor
	state := b.t(lang, "bot.me.digest_off_state")
	if u.DigestEnabled {
		state = b.t(lang, "bot.me.digest_on_state")
	}
	text := b.t(lang, "bot.me.digest_title", map[string]any{"State": state, "Hour": u.DigestHour})
	var notes []string
	if u.DigestHas(domain.DigestWeather) {
		if l, err := b.deps.Home.Location(ctx, c.home.ID); err != nil || strings.TrimSpace(l.City) == "" {
			notes = append(notes, b.t(lang, "bot.me.digest_no_city"))
		}
	}
	ai := false
	for _, p := range u.DigestParts {
		ai = ai || p.AI()
	}
	if ai {
		if s, err := b.deps.Home.Settings(ctx, c.home.ID); err == nil {
			if _, ok := b.assistantModel(s); !ok {
				notes = append(notes, b.t(lang, "bot.me.digest_ai_note"))
			}
		}
	}
	if len(notes) > 0 {
		text += "\n\n" + strings.Join(notes, "\n")
	}
	rows := [][]models.InlineKeyboardButton{
		row(toggleButton(u.DigestEnabled, b.t(lang, "bot.me.btn_digest_toggle"), cbMe+"dg:on"),
			btn(b.t(lang, "bot.me.btn_digest_hour", map[string]any{"Hour": u.DigestHour}), cbMe+"dg:hours")),
	}
	for _, p := range domain.DigestParts {
		if p == domain.DigestToday && !u.Role.Records() {
			continue // nothing is due today for whoever does not record
		}
		rows = append(rows, row(toggleButton(u.DigestHas(p), b.t(lang, "bot.me.part."+string(p)), cbMe+"dg:p:"+string(p))))
	}
	rows = append(rows, b.backRow(lang, cbMe+"menu"))
	return text, keyboard(rows...)
}

// digestHourMenu offers the hours.
func (b *Bot) digestHourMenu(c *call) (string, *models.InlineKeyboardMarkup) {
	var r []models.InlineKeyboardButton
	for _, h := range digestHours {
		label := fmt.Sprintf("%d:00", h)
		if h == c.actor.DigestHour {
			label = markOn + " " + label
		}
		r = append(r, btn(label, cbMe+"dg:h:"+strconv.Itoa(h)))
	}
	return b.t(c.lang, "bot.me.digest_hour_title"), keyboard(r[:4], r[4:], b.backRow(c.lang, cbMe+"digest"))
}

// cbDigest handles "me:digest" and "me:dg:<on|hours|h:<hour>|p:<part>>".
func (b *Bot) cbDigest(ctx context.Context, c *call, parts []string) {
	lang, u := c.lang, c.actor
	show := func(toast string) {
		text, kb := b.digestMenu(ctx, c)
		b.answer(ctx, c, toast, false)
		b.edit(ctx, c, text, kb)
	}
	if parts[0] == "digest" {
		show("")
		return
	}
	enabled, hour := u.DigestEnabled, u.DigestHour
	chosen := append([]domain.DigestPart(nil), u.DigestParts...)
	switch part(parts, 1) {
	case "on":
		enabled = !enabled
	case "hours":
		text, kb := b.digestHourMenu(c)
		b.answer(ctx, c, "", false)
		b.edit(ctx, c, text, kb)
		return
	case "h":
		h, err := strconv.Atoi(part(parts, 2))
		if err != nil {
			b.answer(ctx, c, b.t(lang, "core.invalid_choice"), false)
			return
		}
		hour = h
	case "p":
		p := domain.DigestPart(part(parts, 2))
		if u.DigestHas(p) {
			kept := chosen[:0]
			for _, x := range chosen {
				if x != p {
					kept = append(kept, x)
				}
			}
			chosen = kept
		} else {
			// In the order the digest tells them.
			var ordered []domain.DigestPart
			for _, x := range domain.DigestParts {
				if x == p || u.DigestHas(x) {
					ordered = append(ordered, x)
				}
			}
			chosen = ordered
		}
	default:
		b.answer(ctx, c, b.t(lang, "core.invalid_choice"), false)
		return
	}
	if err := b.deps.Home.SetDigest(ctx, u, enabled, hour, chosen); err != nil {
		b.reportError(ctx, c, err)
		return
	}
	b.log.Info("telegram: digest set", "user", u.ID, "enabled", enabled, "hour", hour, "parts", joinParts(chosen))
	show(b.t(lang, "bot.settings.saved"))
}
