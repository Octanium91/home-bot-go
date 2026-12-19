package telegram

import (
	"context"
	"strconv"
	"strings"

	"github.com/go-telegram/bot/models"

	"github.com/Octanium91/home-bot-go/internal/changelog"
	"github.com/Octanium91/home-bot-go/internal/config"
	"github.com/Octanium91/home-bot-go/internal/domain"
)

// changes.go is the changelog of the bot (internal/changelog): /changes and
// ℹ️ About → 📜 What's new page through it, and a new release build tells
// every person of the home what it brought, once (announceChanges), unless
// they turned that off (users.news_off: ⚙️ Settings → 🆕 Update news, or
// 🔕 under the message).

// cbChanges is the prefix of the changelog.
const cbChanges = "chg:" // + open | <page> | mute

// changesPerPage is how many entries a page of the changelog shows.
const changesPerPage = 4

// cmdChanges handles /changes.
func (b *Bot) cmdChanges(ctx context.Context, c *call) {
	text, kb := b.changesPage(c.lang, 0)
	b.reply(ctx, c, text, kb)
}

// changesPage renders page (0: the newest entries) of the changelog.
func (b *Bot) changesPage(lang domain.Language, page int) (string, *models.InlineKeyboardMarkup) {
	if b.deps.Changes == nil {
		return b.t(lang, "bot.changes.none"), nil
	}
	entries := b.deps.Changes.Entries()
	pages := (len(entries) + changesPerPage - 1) / changesPerPage
	page = max(0, min(page, pages-1))
	from := page * changesPerPage
	shown := entries[from:min(from+changesPerPage, len(entries))]

	var sb strings.Builder
	sb.WriteString(b.t(lang, "bot.changes.title"))
	if pages > 1 {
		sb.WriteString(" " + b.t(lang, "bot.changes.page", map[string]any{"Page": page + 1, "Pages": pages}))
	}
	for _, e := range shown {
		sb.WriteString("\n\n")
		b.writeEntry(&sb, lang, e, true)
	}
	var nav []models.InlineKeyboardButton
	if page > 0 {
		nav = append(nav, btn(b.t(lang, "bot.changes.btn_newer"), cbChanges+strconv.Itoa(page-1)))
	}
	if page < pages-1 {
		nav = append(nav, btn(b.t(lang, "bot.changes.btn_older"), cbChanges+strconv.Itoa(page+1)))
	}
	if len(nav) == 0 {
		return sb.String(), nil
	}
	return sb.String(), keyboard(nav)
}

// writeEntry writes an entry: a heading with its build and day (when
// heading), then its points.
func (b *Bot) writeEntry(sb *strings.Builder, lang domain.Language, e changelog.Entry, heading bool) {
	if heading {
		day := b.formatDate(lang, e.Day())
		switch e.Build {
		case "":
			sb.WriteString(b.t(lang, "bot.changes.entry_next", map[string]any{"Date": day}))
		case "-":
			sb.WriteString(b.t(lang, "bot.changes.entry_early", map[string]any{"Date": day}))
		default:
			sb.WriteString(b.t(lang, "bot.changes.entry", map[string]any{"Number": e.Build, "Date": day}))
		}
	}
	for i, line := range e.In(lang) {
		if heading || i > 0 {
			sb.WriteString("\n")
		}
		sb.WriteString("• " + line)
	}
}

// cbChangesButton handles "chg:open" (the first page in a message of its
// own), "chg:<page>" and "chg:mute".
func (b *Bot) cbChangesButton(ctx context.Context, c *call, arg string) {
	lang := c.lang
	if arg == "mute" {
		if err := b.deps.Home.SetNewsOff(ctx, c.actor, true); err != nil {
			b.reportError(ctx, c, err)
			return
		}
		b.log.Info("telegram: update news off", "user", c.actor.ID)
		// Where it is turned back on: the owner has it one screen deeper.
		muted := "bot.changes.muted"
		if c.may(permConfigure) {
			muted += "_owner"
		}
		b.answer(ctx, c, b.t(lang, muted), true)
		b.setKeyboard(ctx, c.chatID, c.in.messageID, keyboard(row(btn(b.t(lang, "bot.changes.btn_all"), cbChanges+"open"))))
		return
	}
	if arg == "open" {
		// From ℹ️ About or an update message: a message of its own, the
		// one tapped stays.
		b.answer(ctx, c, "", false)
		text, kb := b.changesPage(lang, 0)
		b.reply(ctx, c, text, kb)
		return
	}
	page, err := strconv.Atoi(arg)
	if err != nil {
		b.answer(ctx, c, b.t(lang, "core.invalid_choice"), false)
		return
	}
	b.answer(ctx, c, "", false)
	text, kb := b.changesPage(lang, page)
	b.edit(ctx, c, text, kb)
}

// announceChanges tells every person of the home who did not turn it off
// what the entries of the changelog newer than the last told ones brought,
// once. Only a release build tells: a local or test one would tell what is
// not released. The first build with the changelog tells its own entry
// only. A send that fails for want of a connection leaves them all to the
// next start.
func (b *Bot) announceChanges(ctx context.Context) {
	if b.deps.Changes == nil || b.deps.Settings == nil {
		return
	}
	info := b.buildInfo()
	latest := b.deps.Changes.Latest()
	seen := b.deps.Settings.Get().ChangesSeen
	if !info.Release || latest.ID <= seen {
		return
	}
	if seen == 0 {
		seen = latest.ID - 1
	}
	fresh := b.deps.Changes.Since(seen)
	users, err := b.deps.Repos.Users.ListOnboarded(ctx)
	if err != nil {
		b.log.Warn("telegram: list the people for the update news", "err", err)
		return
	}
	told := 0
	for _, u := range users {
		if u.ChatID == 0 || u.NewsOff {
			continue
		}
		lang := u.Lang()
		var sb strings.Builder
		sb.WriteString(b.t(lang, "bot.changes.updated", map[string]any{"Number": info.Number}))
		for _, e := range fresh {
			sb.WriteString("\n\n")
			b.writeEntry(&sb, lang, e, len(fresh) > 1)
		}
		kb := keyboard(row(
			btn(b.t(lang, "bot.changes.btn_all"), cbChanges+"open"),
			btn(b.t(lang, "bot.changes.btn_mute"), cbChanges+"mute"),
		))
		if err := b.sendText(ctx, u.ChatID, sb.String(), kb); err != nil {
			if isNetworkError(err) {
				b.log.Warn("telegram: send the update news, left for the next start", "err", err)
				return
			}
			b.log.Info("telegram: send the update news", "user", u.ID, "err", err)
			continue
		}
		told++
	}
	if err := b.deps.Settings.Update(func(c *config.Config) { c.ChangesSeen = latest.ID }); err != nil {
		b.log.Warn("telegram: note the update news told", "err", err)
	}
	b.log.Info("telegram: the update news told", "people", told, "entries", len(fresh))
}
