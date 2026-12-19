package telegram

import (
	"context"
	"strings"
	"sync"
	"time"

	"github.com/go-telegram/bot/models"

	"github.com/Octanium91/home-bot-go/internal/changelog"
	"github.com/Octanium91/home-bot-go/internal/config"
	"github.com/Octanium91/home-bot-go/internal/domain"
	"github.com/Octanium91/home-bot-go/internal/journal"
	"github.com/Octanium91/home-bot-go/internal/update"
)

// updates.go looks for a newer release of the bot (internal/update) once a
// day, and at once when turned back on, unless the owner turned it off in
// ℹ️ About (config.UpdateCheckOff). A newer release whose changelog
// has entries this build does not know is told to the superuser once, with
// those entries in their language and the way to update; ℹ️ About names it
// to everybody. Only a release build looks: a local one has no number to
// compare.

// cbUpdates is the prefix of the switch in ℹ️ About.
const cbUpdates = "upd:" // + on | off

const (
	// updateFirst is the wait before the first look after a start: the
	// bot settles first, and a restart loop does not ask GitHub each time.
	updateFirst = 2 * time.Minute
	// updateEvery is how often it looks.
	updateEvery = 24 * time.Hour
)

// UpdateChecker finds the latest release of the bot (update.Checker).
type UpdateChecker interface {
	Latest(ctx context.Context) (update.Release, error)
}

// releaseState is what the last look found.
type releaseState struct {
	mu      sync.Mutex
	latest  update.Release
	checked time.Time
	failed  bool
}

// lookingForUpdates reports whether this build can look: a release build
// with a checker and the settings.
func (b *Bot) lookingForUpdates() bool {
	return b.deps.Updates != nil && b.deps.Settings != nil && b.buildInfo().Release
}

// runUpdates looks for a newer release while ctx lives.
func (b *Bot) runUpdates(ctx context.Context) {
	wait := time.NewTimer(updateFirst)
	defer wait.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-wait.C:
		case <-b.updateNow:
			if !wait.Stop() {
				select {
				case <-wait.C:
				default:
				}
			}
		}
		b.checkUpdate(ctx)
		wait.Reset(updateEvery)
	}
}

// wakeUpdates asks runUpdates to look now.
func (b *Bot) wakeUpdates() {
	select {
	case b.updateNow <- struct{}{}:
	default:
	}
}

// checkUpdate looks once, when turned on, and tells the superuser about a
// newer release with entries they were not told about.
func (b *Bot) checkUpdate(ctx context.Context) {
	if !b.lookingForUpdates() || b.deps.Settings.Get().UpdateCheckOff {
		return
	}
	rel, err := b.deps.Updates.Latest(ctx)
	b.release.mu.Lock()
	b.release.checked, b.release.failed = b.now(), err != nil
	if err == nil {
		b.release.latest = rel
	}
	b.release.mu.Unlock()
	if err != nil {
		b.log.Warn("telegram: look for a newer release", "err", err)
		return
	}
	current := b.buildInfo().Number
	if !rel.Newer(current) {
		b.log.Debug("telegram: no newer release", "latest", rel.Number, "current", current)
		return
	}
	known := b.deps.Settings.Get().UpdateToldEntry
	if b.deps.Changes != nil {
		known = max(known, b.deps.Changes.Latest().ID)
	}
	var fresh []changelog.Entry
	for _, e := range rel.Entries {
		if e.ID > known {
			fresh = append(fresh, e)
		}
	}
	if len(fresh) == 0 {
		// A release of documents only: ℹ️ About names it, nobody is told.
		b.log.Info("telegram: a newer release without news", "latest", rel.Number, "current", current)
		return
	}
	users, err := b.deps.Repos.Users.ListOnboarded(ctx)
	if err != nil {
		b.log.Warn("telegram: list the people for the new release", "err", err)
		return
	}
	told := 0
	for _, u := range users {
		if u.ChatID == 0 || u.Role != domain.RoleSuperuser {
			continue
		}
		text, kb := b.updateMessage(u.Lang(), rel, current, fresh)
		if err := b.sendText(ctx, u.ChatID, text, kb); err != nil {
			if isNetworkError(err) {
				b.log.Warn("telegram: tell about the new release, left for the next look", "err", err)
				return
			}
			b.log.Info("telegram: tell about the new release", "user", u.ID, "err", err)
			continue
		}
		told++
	}
	// Journaled once, with the news noted as told (a send that failed for
	// want of a connection comes back at the next look).
	journal.Record(ctx, b.deps.Repos.Journal, domain.JournalEntry{
		Category: domain.JournalBot, Type: domain.EntryUpdateAvailable, OccurredAt: b.now(),
		Details: map[string]any{"build": rel.Number, "current": current, "entries": len(fresh), "url": rel.URL, "told": told},
	})
	if err := b.deps.Settings.Update(func(c *config.Config) { c.UpdateToldEntry = fresh[0].ID }); err != nil {
		b.log.Warn("telegram: note the new release told", "err", err)
	}
	b.log.Info("telegram: told about a new release", "latest", rel.Number, "current", current, "people", told, "entries", len(fresh))
}

// updateMessage tells about the release rel: what its entries newer than
// this build bring and where to update.
func (b *Bot) updateMessage(lang domain.Language, rel update.Release, current string, fresh []changelog.Entry) (string, *models.InlineKeyboardMarkup) {
	var sb strings.Builder
	sb.WriteString(b.t(lang, "bot.update.available", map[string]any{"Number": rel.Number, "Current": current}))
	for _, e := range fresh {
		sb.WriteString("\n\n")
		if len(fresh) > 1 {
			sb.WriteString(b.t(lang, "bot.update.entry", map[string]any{"Date": b.formatDate(lang, e.Day())}))
			sb.WriteString("\n")
		}
		for i, line := range e.In(lang) {
			if i > 0 {
				sb.WriteString("\n")
			}
			sb.WriteString("• " + line)
		}
	}
	sb.WriteString("\n\n")
	sb.WriteString(b.t(lang, "bot.update.how"))
	var buttons []models.InlineKeyboardButton
	if rel.URL != "" {
		buttons = append(buttons, models.InlineKeyboardButton{Text: b.t(lang, "bot.update.btn_release"), URL: rel.URL})
	}
	buttons = append(buttons, models.InlineKeyboardButton{Text: b.t(lang, "bot.update.btn_how"), URL: b.repository() + "/blob/main/docs/INSTALL.md#update"})
	return sb.String(), keyboard(buttons)
}

// repository is the web address of the repository of this build.
func (b *Bot) repository() string {
	if r := b.buildInfo().Repository; r != "" {
		return strings.TrimSuffix(r, "/")
	}
	return update.DefaultRepository
}

// writeUpdateStatus adds to ℹ️ About the newer release when one is known,
// and, for the superuser, whether the bot looks for them.
func (b *Bot) writeUpdateStatus(sb *strings.Builder, lang domain.Language, loc *time.Location, owner bool) {
	if !b.lookingForUpdates() {
		return
	}
	on := !b.deps.Settings.Get().UpdateCheckOff
	b.release.mu.Lock()
	latest, checked, failed := b.release.latest, b.release.checked, b.release.failed
	b.release.mu.Unlock()
	current := b.buildInfo().Number
	if on && latest.Newer(current) {
		sb.WriteString("\n\n")
		sb.WriteString(b.t(lang, "bot.update.newer", map[string]any{"Number": latest.Number}))
	}
	if !owner {
		return
	}
	sb.WriteString("\n\n")
	switch {
	case !on:
		sb.WriteString(b.t(lang, "bot.update.off"))
	case checked.IsZero():
		sb.WriteString(b.t(lang, "bot.update.on_waiting"))
	default:
		t := checked.In(loc)
		when := b.formatDate(lang, t) + " " + t.Format("15:04")
		switch {
		case failed:
			sb.WriteString(b.t(lang, "bot.update.on_failed", map[string]any{"When": when}))
		case latest.Newer(current):
			sb.WriteString(b.t(lang, "bot.update.on_checked", map[string]any{"When": when}))
		default:
			sb.WriteString(b.t(lang, "bot.update.on_newest", map[string]any{"When": when}))
		}
	}
}

// updateButtons are the buttons of ℹ️ About for the newer release. The
// switch is the owner's, in ⚙️ Settings → 🛠 System ("set:upd").
func (b *Bot) updateButtons(lang domain.Language) [][]models.InlineKeyboardButton {
	if !b.lookingForUpdates() {
		return nil
	}
	var rows [][]models.InlineKeyboardButton
	on := !b.deps.Settings.Get().UpdateCheckOff
	b.release.mu.Lock()
	latest := b.release.latest
	b.release.mu.Unlock()
	if on && latest.Newer(b.buildInfo().Number) && latest.URL != "" {
		rows = append(rows, row(models.InlineKeyboardButton{Text: b.t(lang, "bot.update.btn_release"), URL: latest.URL}))
	}
	return rows
}

// cbUpdatesButton handles "upd:on" and "upd:off" (the superuser): the
// switch ℹ️ About had in earlier builds, still under their messages.
func (b *Bot) cbUpdatesButton(ctx context.Context, c *call, arg string) {
	if !b.lookingForUpdates() || (arg != "on" && arg != "off") {
		b.answer(ctx, c, b.t(c.lang, "core.invalid_choice"), false)
		return
	}
	if !b.setUpdateCheck(ctx, c, arg == "on") {
		return
	}
	text, kb := b.aboutText(c.lang, c.home.Location(), b.buildInfo(), true)
	b.edit(ctx, c, text, kb)
}

// setUpdateCheck turns the look for new versions on or off and answers the
// button; false when the setting could not be saved (answered too).
func (b *Bot) setUpdateCheck(ctx context.Context, c *call, on bool) bool {
	lang := c.lang
	if err := b.deps.Settings.Update(func(s *config.Config) { s.UpdateCheckOff = !on }); err != nil {
		b.answer(ctx, c, b.errorMessage(lang, err), true)
		return false
	}
	b.log.Info("telegram: looking for new releases", "on", on, "user", c.actor.ID)
	if on {
		b.answer(ctx, c, b.t(lang, "bot.update.turned_on"), true)
		b.wakeUpdates()
	} else {
		b.answer(ctx, c, b.t(lang, "bot.update.turned_off"), false)
	}
	return true
}
