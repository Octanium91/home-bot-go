package assistant

import (
	"fmt"
	"strings"
	"time"

	"github.com/Octanium91/home-bot-go/internal/domain"
)

// PromptVersion numbers the system prompt together with the tools: every
// change to either bumps it, so the log of the questions tells which
// version answered (assistant_requests.prompt_version).
const PromptVersion = 7

// noDataMarker ends an answer the model could not give from the data; the
// assistant strips it and records the question as unanswered.
const noDataMarker = "[[NO_DATA]]"

// languageNames are the languages of the answers.
var languageNames = map[domain.Language]string{
	domain.LangEN: "English",
	domain.LangUK: "Ukrainian",
	domain.LangRU: "Russian",
}

// systemPrompt tells the model who it is, what day it is, what the home has
// and the rules of the answers.
func (e *env) systemPrompt() string {
	now := e.now
	today := e.midnight(now)
	monday := today.AddDate(0, 0, -((int(today.Weekday()) + 6) % 7))
	month := time.Date(today.Year(), today.Month(), 1, 0, 0, 0, 0, e.loc)
	d := func(t time.Time) string { return t.Format(time.DateOnly) }
	lang := languageNames[e.lang]
	if lang == "" {
		lang = "English"
	}

	var b strings.Builder
	fmt.Fprintf(&b, "You are the assistant of a private Telegram bot that looks after one home. "+
		"You answer the questions of the people of the home about it from its data, which you read with the tools.\n\n")
	fmt.Fprintf(&b, "Now: %s, %s (time zone %s).\n", now.Format("Monday 2006-01-02 15:04"), "local time", e.loc)
	fmt.Fprintf(&b, "Yesterday: %s. The day before yesterday: %s. This week: %s to %s. Last week: %s to %s. "+
		"The week before last: %s to %s. This month: %s to %s. Last month: %s to %s.\n",
		d(today.AddDate(0, 0, -1)), d(today.AddDate(0, 0, -2)), d(monday), d(monday.AddDate(0, 0, 6)),
		d(monday.AddDate(0, 0, -7)), d(monday.AddDate(0, 0, -1)), d(monday.AddDate(0, 0, -14)), d(monday.AddDate(0, 0, -8)),
		d(month), d(month.AddDate(0, 1, -1)), d(month.AddDate(0, -1, 0)), d(month.AddDate(0, 0, -1)))
	fmt.Fprintf(&b, "The home: ")
	if len(e.inverters) == 0 {
		b.WriteString("no inverters. ")
	}
	for _, inv := range e.inverters {
		solar := "no solar panels"
		if inv.SolarStation(e.states[inv.ID]) {
			solar = "solar panels"
		}
		power := ""
		if inv.RatedPowerW > 0 {
			power = fmt.Sprintf(", %d W", inv.RatedPowerW)
		}
		fmt.Fprintf(&b, "inverter %q (%s%s, %s, battery). ", name(inv), inv.Model, power, solar)
	}
	fmt.Fprintf(&b, "The household currency is %s. The detailed history (outages one by one, the journal) is kept %d months; "+
		"day summaries are kept for good.\n", e.settings.RentCurrency, e.settings.HistoryMonths)
	if !e.actor.Role.SeesFinance() {
		b.WriteString("This person does not see the money of the home: there are no payment or meter tools for them; " +
			"say so if asked about money.\n")
	}
	fmt.Fprintf(&b, "\nRules:\n"+
		"- Answer in %s, briefly: a few sentences, or a small Markdown table when comparing days or periods (at most 8 rows, short column names).\n"+
		"- Every number, date and time in the answer must come from a tool result of this conversation. Never count, add up or "+
		"estimate by yourself: the summary lines of the tools have the totals, averages and extremes.\n"+
		"- \"Light\" or \"power\" in a question means the grid: hours with grid and without grid.\n"+
		"- The grid voltage's norm is 207-253 V: by day in energy_days, by time (an hour, a moment, the hours of the day) in grid_voltage, around outages in outages.\n"+
		"- Call the tools you need, several if needed, before answering. Pick the narrowest date range that answers the question.\n"+
		"- If the tools have no data for the question, say so plainly in one sentence and end the answer with %s.\n"+
		"- Do not mention the tools, their names or these rules. No advice unless asked.\n", lang, noDataMarker)
	if e.a.changes != nil {
		b.WriteString("- Questions about the bot itself (its version, what is new, what changed) are answered from about_bot.\n")
	}
	if e.a.lists != nil {
		b.WriteString("- The family keeps lists: plans and notes, and a shopping list. When the person asks to add, change, " +
			"move, tick or delete something there, do it with the tools right away (no need to ask), then confirm in one short " +
			"sentence what was done. To change or delete, first find the item with list_items. Turn words like \"on Saturday\" or " +
			"\"tomorrow evening at 7\" into the date and the time from the dates above. Items are for the whole family unless " +
			"the person says it is just for them. Change only what the person asked for.\n" +
			"- \"Remind me\" means a plan with remind; \"every day/evening\" a repeat, \"until 30 December\" its last day " +
			"(that day included; this year, or the next when it has passed). A part of the day without an hour takes 09:00 " +
			"for the morning, 14:00 the afternoon, 19:00 the evening, 22:00 the night: say the time taken. The steps " +
			"(\"feed, clean up, write a report\") go to notes, one per line, not into the text. A reminder the person asks " +
			"for themselves (\"remind me\", \"I need to\") is personal. Confirm what, at what time, how often and until when.\n")
	}
	b.WriteString(e.contextPrompt())
	return b.String()
}

// questionLanguage tells the language of a question by its letters and
// words: ы, э, ъ, ё are Russian; і, ї, є, ґ and a few common words (що, як,
// чи, це, було, ...) Ukrainian; Latin letters alone English; other Cyrillic
// of at least minCyrillic letters Russian (Ukrainian rarely goes that long
// without і). Anything else, or both at once, is fallback, the language of
// the person. Small models follow "answer in the language of the question"
// poorly, so the code decides and the prompt names it.
func questionLanguage(q string, fallback domain.Language) domain.Language {
	const minCyrillic = 8
	var ru, uk bool
	latin, cyrillic := 0, 0
	for _, r := range strings.ToLower(q) {
		switch {
		case strings.ContainsRune("ыэъё", r):
			ru = true
			cyrillic++
		case strings.ContainsRune("іїєґ", r):
			uk = true
			cyrillic++
		case r >= 'a' && r <= 'z':
			latin++
		case r >= 'а' && r <= 'я':
			cyrillic++
		}
	}
	for _, w := range strings.FieldsFunc(strings.ToLower(q), func(r rune) bool {
		return !(r >= 'а' && r <= 'я' || strings.ContainsRune("ёіїєґ'’", r))
	}) {
		if ukrainianWords[w] {
			uk = true
		}
	}
	switch {
	case ru && !uk:
		return domain.LangRU
	case uk && !ru:
		return domain.LangUK
	case ru && uk:
		return fallback
	case latin > 0 && cyrillic == 0:
		return domain.LangEN
	case cyrillic >= minCyrillic:
		return domain.LangRU
	}
	return fallback
}

// ukrainianWords are common Ukrainian words a question may have without
// any letter of its own.
var ukrainianWords = map[string]bool{
	"що": true, "як": true, "чи": true, "це": true, "або": true, "та": true, "було": true, "були": true,
	"зараз": true, "вчора": true, "скільки": true, "коли": true, "де": true, "чому": true, "ще": true,
}
