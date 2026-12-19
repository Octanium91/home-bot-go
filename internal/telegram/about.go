package telegram

import (
	"context"
	"strings"
	"time"

	"github.com/go-telegram/bot/models"

	"github.com/Octanium91/home-bot-go/internal/buildinfo"
	"github.com/Octanium91/home-bot-go/internal/domain"
)

// about.go is /about and the ℹ️ About button of the help and of
// ⚙️ Settings → 🛠 System: which build
// of the bot runs (internal/buildinfo). A release build names its number,
// commit, date and who started it; any other build says it is a local or
// test one and shows what is known, "unknown" for the rest. 📜 What's new
// opens the changelog (changes.go).

// cmdAbout handles /about.
func (b *Bot) cmdAbout(ctx context.Context, c *call) {
	text, kb := b.aboutText(c.lang, c.home.Location(), b.buildInfo(), c.may(permConfigure))
	b.reply(ctx, c, text, kb)
}

// aboutText renders the build i, its times in loc, with a link to the
// commit when the repository is known, and a newer release (updates.go);
// owner adds the switch that looks for them.
func (b *Bot) aboutText(lang domain.Language, loc *time.Location, i buildinfo.Info, owner bool) (string, *models.InlineKeyboardMarkup) {
	if loc == nil {
		loc = time.UTC
	}
	unknown := b.t(lang, "bot.about.unknown")
	when := func(t time.Time) string {
		if t.IsZero() {
			return unknown
		}
		t = t.In(loc)
		return b.formatDate(lang, t) + " " + t.Format("15:04")
	}
	or := func(s string) string {
		if s == "" {
			return unknown
		}
		return s
	}
	commit := or(i.ShortCommit())
	if i.Modified {
		commit += b.t(lang, "bot.about.modified")
	}

	var sb strings.Builder
	sb.WriteString(b.t(lang, "bot.about.title"))
	sb.WriteString("\n\n")
	if i.Release {
		sb.WriteString(b.t(lang, "bot.about.release", map[string]any{"Number": i.Number}))
	} else {
		sb.WriteString(b.t(lang, "bot.about.local"))
	}
	for _, line := range []string{
		b.t(lang, "bot.about.commit", map[string]any{"Commit": commit}),
		b.t(lang, "bot.about.date", map[string]any{"Date": when(i.Date)}),
		b.t(lang, "bot.about.built_by", map[string]any{"Name": or(i.BuiltBy)}),
		b.t(lang, "bot.about.runtime", map[string]any{"Go": i.GoVersion, "Platform": i.Platform, "Since": when(i.Started)}),
	} {
		sb.WriteString("\n")
		sb.WriteString(line)
	}
	b.writeUpdateStatus(&sb, lang, loc, owner)
	var rows [][]models.InlineKeyboardButton
	if url := i.CommitURL(); url != "" {
		rows = append(rows, row(models.InlineKeyboardButton{Text: b.t(lang, "bot.about.btn_commit"), URL: url}))
	}
	if b.deps.Changes != nil {
		rows = append(rows, row(btn(b.t(lang, "bot.about.btn_changes"), cbChanges+"open")))
	}
	rows = append(rows, b.updateButtons(lang)...)
	if len(rows) == 0 {
		return sb.String(), nil
	}
	return sb.String(), keyboard(rows...)
}
