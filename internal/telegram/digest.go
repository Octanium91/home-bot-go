package telegram

import (
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/go-telegram/bot/models"

	"github.com/Octanium91/home-bot-go/internal/aiusage"
	"github.com/Octanium91/home-bot-go/internal/domain"
	"github.com/Octanium91/home-bot-go/internal/llm"
	"github.com/Octanium91/home-bot-go/internal/ocr"
	"github.com/Octanium91/home-bot-go/internal/scheduler"
)

// digest.go is the bot's side of the morning digest (internal/scheduler,
// digest.go): every person's own settings ("me:digest...": on or off, the
// hour, the parts), and the writer of the parts a model writes (Advise).
// The parts everybody of the home shares (the holidays, the events of the
// city, the fun) are asked once a day for the home and kept (digestCache);
// the tip is asked for the person. Every request is logged like a question
// to the assistant and counted in the usage ledger.

// The Bot writes the AI parts of the digest.
var _ scheduler.Advisor = (*Bot)(nil)

// adviseTimeout bounds one request of the digest.
const adviseTimeout = 2 * time.Minute

// digestLabels are the line labels of the model's answer, by part.
var digestLabels = map[domain.DigestPart]string{
	domain.DigestTip:      "TIP",
	domain.DigestHolidays: "HOLIDAYS",
	domain.DigestEvents:   "EVENTS",
	domain.DigestFun:      "FUN",
}

// digestKey is what the shared parts of a digest depend on: the home, the
// day the digest is about and its side (the morning one of a day and the
// evening one before it are told apart), the language and the tone they
// are written in, and the model that writes them.
type digestKey struct {
	home            int64
	day             string
	evening, lively bool
	lang            domain.Language
	provider, model string
}

// digestShared are the shared parts written under one key. Its lock is
// held while the model is asked, so the digests of two people that need the
// same parts at the same minute make one request, not two.
type digestShared struct {
	mu  sync.Mutex
	day time.Time
	// parts are the answers kept: the text, or "" when the model said it
	// has nothing for that day ("-"). A part that failed or was missing in
	// the answer is not kept: the next digest asks for it again.
	parts map[domain.DigestPart]string
}

// digestCache keeps the shared parts of the digests in memory: a restart
// in the middle of a day costs one more request a key, no more.
type digestCache struct {
	mu      sync.Mutex
	entries map[digestKey]*digestShared
}

// digestCacheDays is how long after its day an entry stays (the homes are
// in different time zones, and the evening digest is about tomorrow).
const digestCacheDays = 2

// entry returns the shared parts of the key, new when there are none, and
// drops those of the days gone.
func (c *digestCache) entry(k digestKey, day time.Time) *digestShared {
	c.mu.Lock()
	defer c.mu.Unlock()
	if e, ok := c.entries[k]; ok {
		return e
	}
	if c.entries == nil {
		c.entries = map[digestKey]*digestShared{}
	}
	for old, e := range c.entries {
		if e.day.Before(day.AddDate(0, 0, -digestCacheDays)) {
			delete(c.entries, old)
		}
	}
	e := &digestShared{day: day, parts: map[domain.DigestPart]string{}}
	c.entries[k] = e
	return e
}

// Advise implements scheduler.Advisor with the assistant's model of the
// home; nothing when the home has none. The shared parts come from the
// day's cache, and only those not there yet are asked for, in one request
// with the shared facts alone; the tip is asked in a request of its own,
// with the person's facts. A home that reached a limit on its requests
// (ai_limits.go) gets what the cache holds and nothing new: the digest goes
// out with the parts the bot writes itself.
func (b *Bot) Advise(ctx context.Context, a scheduler.Advice) map[domain.DigestPart]string {
	s, err := b.deps.Home.Settings(ctx, a.Home.ID)
	if err != nil {
		return nil
	}
	model, ok := b.assistantModel(s)
	if !ok {
		return nil
	}
	var shared []domain.DigestPart
	tip := false
	for _, p := range a.Parts {
		switch {
		case p == domain.DigestEvents && model.Name() == ocr.ReaderOllama:
			// The events of the city need a search on the web, which the
			// home server has not.
		case p.Shared():
			shared = append(shared, p)
		case p == domain.DigestTip:
			tip = true
		}
	}
	// The limits of the home are asked about when a request is needed, not
	// for what the day's cache holds, and once a digest.
	var asked, stopped bool
	blocked := func() bool {
		if !asked {
			asked, stopped = true, b.aiBlocked(ctx, a.Home, s, a.Person.ID, domain.AIDigest, model.Name()) != ""
		}
		return stopped
	}
	out := map[domain.DigestPart]string{}
	if len(shared) > 0 {
		key := digestKey{home: a.Home.ID, day: a.Day.Format(time.DateOnly), evening: a.Evening, lively: a.Person.DigestStyle.Lively(),
			lang: a.Lang, provider: model.Name(), model: model.Model()}
		e := b.digests.entry(key, a.Day)
		e.mu.Lock()
		var missing []domain.DigestPart
		for _, p := range shared {
			if text, ok := e.parts[p]; !ok {
				missing = append(missing, p)
			} else if text != "" {
				out[p] = text
			}
		}
		if len(missing) > 0 && blocked() {
			missing = nil
		}
		if i := slices.Index(missing, domain.DigestEvents); i >= 0 && b.aiSearchBlocked(ctx, a.Home, s, a.Person.ID, domain.AIDigest) {
			// No more searches this month: the other parts are asked for.
			missing = slices.Delete(missing, i, i+1)
		}
		if len(missing) > 0 {
			written, none := b.askDigest(ctx, model, a, missing, a.Shared)
			for _, p := range missing {
				if text := written[p]; text != "" {
					e.parts[p], out[p] = text, text
				} else if slices.Contains(none, p) {
					e.parts[p] = ""
				}
			}
		}
		e.mu.Unlock()
	}
	if tip && !blocked() {
		written, _ := b.askDigest(ctx, model, a, []domain.DigestPart{domain.DigestTip}, a.Personal)
		if text := written[domain.DigestTip]; text != "" {
			out[domain.DigestTip] = text
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// askDigest asks the model for the parts with the facts: one request,
// logged and counted on the person whose digest needed it. It returns what
// was written and the parts the model said it has nothing for.
func (b *Bot) askDigest(ctx context.Context, model llm.Chatter, a scheduler.Advice, parts []domain.DigestPart, facts string) (map[domain.DigestPart]string, []domain.DigestPart) {
	home, person := a.Home, a.Person
	opts := askOptions
	if model.Name() == ocr.ReaderOllama {
		b.gpu.Lock()
		defer b.gpu.Unlock()
	} else if slices.Contains(parts, domain.DigestEvents) {
		opts.Search = true
	}
	ctx, cancel := context.WithTimeout(ctx, adviseTimeout)
	defer cancel()
	start := b.now()
	msgs := []llm.Message{
		{Role: llm.RoleSystem, Content: digestPrompt(a.Lang, parts, person.DigestStyle.Lively())},
		{Role: llm.RoleUser, Content: facts},
	}
	reply, err := model.Chat(ctx, msgs, nil, opts)
	q := &domain.AssistantRequest{
		UserID: home.ID, ActorID: person.ID, Role: person.Role, Language: a.Lang, AskedAt: start,
		Question: "[digest] " + joinParts(parts), Provider: model.Name(), Model: model.Model(), Rounds: 1,
		Duration: b.now().Sub(start), Status: "ok",
	}
	var (
		out  map[domain.DigestPart]string
		none []domain.DigestPart
	)
	if err != nil {
		q.Status, q.Error = "error", err.Error()
		b.log.Warn("telegram: the AI parts of the digest", "home", home.ID, "err", err)
	} else {
		q.Answer, q.PromptTokens, q.OutputTokens = reply.Message.Content, reply.Usage.PromptTokens, reply.Usage.OutputTokens
		if reply.Model != "" {
			q.Model = reply.Model
		}
		out, none = parseDigestAnswer(reply.Message.Content, parts)
		if len(out) == 0 {
			q.Status = "no_answer"
		}
	}
	usage := domain.AIUsage{HomeID: home.ID, ActorID: person.ID, Day: aiusage.Local(start, home.Location()), Feature: domain.AIDigest,
		Provider: q.Provider, Model: q.Model, PromptTokens: int64(q.PromptTokens), OutputTokens: int64(q.OutputTokens)}
	switch {
	case err != nil:
		usage.Failed = 1
	case opts.Search:
		usage.Searches = 1 // one request with the search on; Gemini may run several queries in it
	}
	aiusage.Record(ctx, b.deps.Repos.AIUsage, b.log, usage)
	if b.deps.Repos.AssistantLog != nil {
		lctx, lcancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		if err := b.deps.Repos.AssistantLog.Add(lctx, q); err != nil {
			b.log.Warn("telegram: log the digest request", "err", err)
		}
		lcancel()
	}
	return out, none
}

// digestLanguages name the languages of the answers.
var digestLanguages = map[domain.Language]string{domain.LangEN: "English", domain.LangUK: "Ukrainian", domain.LangRU: "Russian"}

// digestPrompt asks for the parts, one line each, in the person's language,
// about the day of the digest (today or tomorrow: the facts say); lively
// asks for a warmer tone (the person's digest style).
func digestPrompt(lang domain.Language, parts []domain.DigestPart, lively bool) string {
	name := digestLanguages[lang]
	if name == "" {
		name = "English"
	}
	var sb strings.Builder
	fmt.Fprintf(&sb, "You write a few lines of the digest a home's Telegram bot sends to a person of the home. "+
		"The facts of the home are in the message, with the day the digest is about (today or tomorrow): everything "+
		"you write is about that day. Write in %s. Answer only with the lines asked for below, each on its own line and "+
		"starting with its label; no other text, no Markdown.\n", name)
	if lively {
		sb.WriteString("Tone: warm, light and a little playful, like a cheerful member of the family; a smile is welcome " +
			"in TIP and FUN, but every time and number stays exact, and never joke about blackouts, war, money or health.\n")
	}
	for _, p := range parts {
		switch p {
		case domain.DigestTip:
			sb.WriteString("TIP: one practical sentence for that day from the facts: the weather hour by hour (say when rain, " +
				"snow or strong wind come and go, with the hours), the family's plans, a blackout and the battery; the facts end with what is worth " +
				"a tip that day: speak of that. Use only the facts given; do not invent times or numbers.\n")
		case domain.DigestHolidays:
			sb.WriteString("HOLIDAYS: the holidays and observances of that day: of the country of the home, international, " +
				"and the day of the city of the home if it is that day; at most three, comma-separated. Only those you are " +
				"sure fall on exactly that date; if none, or you are not sure, write HOLIDAYS: -\n")
		case domain.DigestEvents:
			sb.WriteString("EVENTS: public events in the city of the home on that date that you find with Google Search: " +
				"concerts, performances, fairs, exhibitions, city celebrations; at most three, each with its time and place " +
				"when known, separated by \"; \". Only events you found for exactly that date in that city; if none, write EVENTS: -\n")
		case domain.DigestFun:
			sb.WriteString("FUN: one short interesting fact or a light joke for the family, at most two sentences; " +
				"nothing about politics, war or blackouts.\n")
		}
	}
	return sb.String()
}

// parseDigestAnswer takes the labelled lines of the model's answer: what
// it wrote, and the parts it wrote "-" for (nothing that day); a part
// missing in the answer is in neither.
func parseDigestAnswer(text string, parts []domain.DigestPart) (map[domain.DigestPart]string, []domain.DigestPart) {
	out := map[domain.DigestPart]string{}
	var none []domain.DigestPart
	for _, line := range strings.Split(text, "\n") {
		line = strings.TrimSpace(strings.Trim(strings.TrimSpace(line), "*"))
		for _, p := range parts {
			label := digestLabels[p] + ":"
			if !strings.HasPrefix(strings.ToUpper(line), label) {
				continue
			}
			v := strings.TrimSpace(strings.Trim(strings.TrimSpace(line[len(label):]), "*"))
			switch {
			case v == "-" || v == "—" || v == "–":
				if _, written := out[p]; !written && !slices.Contains(none, p) {
					none = append(none, p)
				}
			case v != "":
				out[p] = v
			}
		}
	}
	return out, none
}

func joinParts(parts []domain.DigestPart) string {
	names := make([]string, len(parts))
	for i, p := range parts {
		names[i] = string(p)
	}
	return strings.Join(names, ",")
}

// --- the person's settings ---------------------------------------------------

// digestSide is the morning digest or the evening one in the settings.
type digestSide struct {
	// open is the callback of its screen, prefix that of its buttons
	// ("me:dg:..." / "me:eg:...").
	open, prefix string
	// keys of its strings: the button, the title, the toggle.
	btnKey, titleKey, toggleKey string
	hours                       []int
	all                         []domain.DigestPart
	on                          func(*domain.User) bool
	hour                        func(*domain.User) int
	parts                       func(*domain.User) []domain.DigestPart
	set                         func(b *Bot, ctx context.Context, u *domain.User, on bool, hour int, parts []domain.DigestPart) error
}

var (
	morningSide = digestSide{open: "digest", prefix: "dg", btnKey: "bot.me.btn_digest", titleKey: "bot.me.digest_title",
		toggleKey: "bot.me.btn_digest_toggle", hours: []int{6, 7, 8, 9, 10, 11, 12}, all: domain.DigestParts,
		on: func(u *domain.User) bool { return u.DigestEnabled }, hour: func(u *domain.User) int { return u.DigestHour },
		parts: func(u *domain.User) []domain.DigestPart { return u.DigestParts },
		set: func(b *Bot, ctx context.Context, u *domain.User, on bool, hour int, parts []domain.DigestPart) error {
			return b.deps.Home.SetDigest(ctx, u, on, hour, parts)
		}}
	eveningSide = digestSide{open: "evening", prefix: "eg", btnKey: "bot.me.btn_evening", titleKey: "bot.me.evening_title",
		toggleKey: "bot.me.btn_evening_toggle", hours: []int{18, 19, 20, 21, 22, 23}, all: domain.EveningParts,
		on: func(u *domain.User) bool { return u.EveningEnabled }, hour: func(u *domain.User) int { return u.EveningHour },
		parts: func(u *domain.User) []domain.DigestPart { return u.EveningParts },
		set: func(b *Bot, ctx context.Context, u *domain.User, on bool, hour int, parts []domain.DigestPart) error {
			return b.deps.Home.SetEvening(ctx, u, on, hour, parts)
		}}
)

// has tells whether the side of the person has the part.
func (d digestSide) has(u *domain.User, p domain.DigestPart) bool {
	return slices.Contains(d.parts(u), p)
}

// digestButton names the state of a digest of the caller on the button of
// the personal settings.
func (b *Bot) digestButton(c *call, d digestSide) string {
	state := b.t(c.lang, "bot.me.digest_off")
	if d.on(c.actor) {
		state = fmt.Sprintf("%d:00", d.hour(c.actor))
	}
	return b.t(c.lang, d.btnKey, map[string]any{"State": state})
}

// digestMenu renders a digest of the caller: on or off, the hour, the parts.
func (b *Bot) digestMenu(ctx context.Context, c *call, d digestSide) (string, *models.InlineKeyboardMarkup) {
	lang, u := c.lang, c.actor
	state := b.t(lang, "bot.me.digest_off_state")
	if d.on(u) {
		state = b.t(lang, "bot.me.digest_on_state")
	}
	text := b.t(lang, d.titleKey, map[string]any{"State": state, "Hour": d.hour(u)})
	text += "\n" + b.t(lang, "bot.me.digest_style_line", map[string]any{"Style": b.digestStyleName(lang, u)})
	var notes []string
	if d.has(u, domain.DigestWeather) {
		if l, err := b.deps.Home.Location(ctx, c.home.ID); err != nil || strings.TrimSpace(l.City) == "" {
			notes = append(notes, b.t(lang, "bot.me.digest_no_city"))
		}
	}
	ai := false
	for _, p := range d.parts(u) {
		ai = ai || p.AI()
	}
	if ai {
		if s, err := b.deps.Home.Settings(ctx, c.home.ID); err == nil {
			if m, ok := b.assistantModel(s); !ok {
				notes = append(notes, b.t(lang, "bot.me.digest_ai_note"))
			} else if d.has(u, domain.DigestEvents) && m.Name() == ocr.ReaderOllama {
				notes = append(notes, b.t(lang, "bot.me.digest_events_note"))
			}
		}
	}
	if len(notes) > 0 {
		text += "\n\n" + strings.Join(notes, "\n")
	}
	p := cbMe + d.prefix + ":"
	rows := [][]models.InlineKeyboardButton{
		row(toggleButton(d.on(u), b.t(lang, d.toggleKey), p+"on"),
			btn(b.t(lang, "bot.me.btn_digest_hour", map[string]any{"Hour": d.hour(u)}), p+"hours")),
		row(btn(b.t(lang, "bot.me.btn_digest_style", map[string]any{"Style": b.digestStyleName(lang, u)}), p+"style")),
	}
	for _, x := range d.all {
		if x == domain.DigestToday && !u.Role.Records() {
			continue // nothing is due today for whoever does not record
		}
		label := "bot.me.part." + string(x)
		if ev := "bot.me.evpart." + string(x); d.prefix == eveningSide.prefix && b.tr.Has(domain.DefaultLanguage, ev) {
			label = ev // the evening one is about tomorrow
		}
		rows = append(rows, row(toggleButton(d.has(u, x), b.t(lang, label), p+"p:"+string(x))))
	}
	rows = append(rows, b.backRow(lang, cbMe+"menu"))
	return text, keyboard(rows...)
}

// digestStyleName names the style of the person's digests.
func (b *Bot) digestStyleName(lang domain.Language, u *domain.User) string {
	if u.DigestStyle.Lively() {
		return b.t(lang, "bot.me.style_lively")
	}
	return b.t(lang, "bot.me.style_calm")
}

// digestHourMenu offers the hours of a digest.
func (b *Bot) digestHourMenu(c *call, d digestSide) (string, *models.InlineKeyboardMarkup) {
	var r []models.InlineKeyboardButton
	for _, h := range d.hours {
		label := fmt.Sprintf("%d:00", h)
		if h == d.hour(c.actor) {
			label = markOn + " " + label
		}
		r = append(r, btn(label, cbMe+d.prefix+":h:"+strconv.Itoa(h)))
	}
	half := (len(r) + 1) / 2
	return b.t(c.lang, "bot.me.digest_hour_title"), keyboard(r[:half], r[half:], b.backRow(c.lang, cbMe+d.open))
}

// cbDigest handles "me:digest" / "me:evening" and "me:<dg|eg>:<on|hours|h:<hour>|p:<part>|style>".
func (b *Bot) cbDigest(ctx context.Context, c *call, parts []string) {
	lang, u := c.lang, c.actor
	d := morningSide
	if parts[0] == "evening" || parts[0] == "eg" {
		d = eveningSide
	}
	show := func(toast string) {
		text, kb := b.digestMenu(ctx, c, d)
		b.answer(ctx, c, toast, false)
		b.edit(ctx, c, text, kb)
	}
	if parts[0] == d.open {
		show("")
		return
	}
	enabled, hour := d.on(u), d.hour(u)
	chosen := append([]domain.DigestPart(nil), d.parts(u)...)
	switch part(parts, 1) {
	case "style":
		// One style for both digests.
		style := domain.DigestLively
		if u.DigestStyle.Lively() {
			style = domain.DigestCalm
		}
		if err := b.deps.Home.SetDigestStyle(ctx, u, style); err != nil {
			b.reportError(ctx, c, err)
			return
		}
		b.log.Info("telegram: digest style set", "user", u.ID, "style", style)
		show(b.t(lang, "bot.settings.saved"))
		return
	case "on":
		enabled = !enabled
	case "hours":
		text, kb := b.digestHourMenu(c, d)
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
		x := domain.DigestPart(part(parts, 2))
		if d.has(u, x) {
			kept := chosen[:0]
			for _, y := range chosen {
				if y != x {
					kept = append(kept, y)
				}
			}
			chosen = kept
		} else {
			// In the order the digest tells them.
			var ordered []domain.DigestPart
			for _, y := range d.all {
				if y == x || d.has(u, y) {
					ordered = append(ordered, y)
				}
			}
			chosen = ordered
		}
	default:
		b.answer(ctx, c, b.t(lang, "core.invalid_choice"), false)
		return
	}
	if err := d.set(b, ctx, u, enabled, hour, chosen); err != nil {
		b.reportError(ctx, c, err)
		return
	}
	b.log.Info("telegram: digest set", "user", u.ID, "kind", d.open, "enabled", enabled, "hour", hour, "parts", joinParts(chosen))
	show(b.t(lang, "bot.settings.saved"))
}
