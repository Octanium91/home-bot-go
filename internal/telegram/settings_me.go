package telegram

import (
	"context"

	"github.com/go-telegram/bot/models"

	"github.com/Octanium91/home-bot-go/internal/domain"
)

// settings_me.go is what every person of the home sets for themselves
// ("me:" callbacks, for any role): which inverter alerts reach them (all,
// the important ones, none) and whether they come without a sound at night.
// A member's /settings is these and the language; the owner has them as
// 🔔 of the full menu (mineMenu).

// cbMe is the prefix of the personal settings.
const cbMe = "me:" // + menu | alerts | lvl:<level> | night | digest | dg:... | evening | eg:... | news | close

// alertLevelIcons mark the levels on their buttons.
var alertLevelIcons = map[domain.AlertLevel]string{
	domain.AlertsAll:       "🔔",
	domain.AlertsImportant: "❗",
	domain.AlertsNone:      "🔕",
}

// settingsScreen is /settings for the caller: the full menu for the owner,
// the personal settings for the others.
func (b *Bot) settingsScreen(ctx context.Context, c *call) (string, *models.InlineKeyboardMarkup) {
	if c.may(permConfigure) {
		return b.settingsMenu(ctx, c)
	}
	return b.memberSettings(c)
}

// memberSettings is the /settings of a member: their alerts and the
// language.
func (b *Bot) memberSettings(c *call) (string, *models.InlineKeyboardMarkup) {
	lang := c.lang
	return b.t(lang, "bot.me.title"), keyboard(
		row(btn(b.alertsButton(c), cbMe+"alerts")),
		row(btn(b.digestButton(c, morningSide), cbMe+"digest")),
		row(btn(b.digestButton(c, eveningSide), cbMe+"evening")),
		row(toggleButton(!c.actor.NewsOff, b.t(lang, "bot.me.btn_news"), cbMe+"news")),
		row(btn(languageName(lang), cbHelp+"lang")),
		row(btn(b.t(lang, "bot.settings.btn_close"), cbMe+"close")),
	)
}

// mineMenu is 🔔 of the owner's settings: the same alerts, digests and
// update news as a member's, with a Back to the settings.
func (b *Bot) mineMenu(c *call) (string, *models.InlineKeyboardMarkup) {
	lang := c.lang
	return b.t(lang, "bot.me.mine_title"), keyboard(
		row(btn(b.alertsButton(c), cbMe+"alerts")),
		row(btn(b.digestButton(c, morningSide), cbMe+"digest")),
		row(btn(b.digestButton(c, eveningSide), cbMe+"evening")),
		row(toggleButton(!c.actor.NewsOff, b.t(lang, "bot.me.btn_news"), cbMe+"news")),
		b.backRow(lang, cbSet+"menu"),
	)
}

// personalScreen is what "me:menu" shows, the screen the alerts and the
// digests go back to: 🔔 of the settings for the owner, the whole
// /settings for a member.
func (b *Bot) personalScreen(c *call) (string, *models.InlineKeyboardMarkup) {
	if c.may(permConfigure) {
		return b.mineMenu(c)
	}
	return b.memberSettings(c)
}

// alertsButton names the caller's level on the button that changes it.
func (b *Bot) alertsButton(c *call) string {
	return b.t(c.lang, "bot.me.btn_alerts", map[string]any{"Level": b.t(c.lang, "bot.me.level."+string(c.actor.Alerts.OrAll()))})
}

// alertsMenu lets the caller pick their level and the quiet night.
func (b *Bot) alertsMenu(c *call) (string, *models.InlineKeyboardMarkup) {
	lang := c.lang
	cur := c.actor.Alerts.OrAll()
	var levels [][]models.InlineKeyboardButton
	for _, l := range domain.AlertLevels {
		label := alertLevelIcons[l] + " " + b.t(lang, "bot.me.btn_level."+string(l))
		if l == cur {
			label = markOn + " " + label
		}
		levels = append(levels, row(btn(label, cbMe+"lvl:"+string(l))))
	}
	rows := append(levels,
		row(toggleButton(c.actor.QuietNight, b.t(lang, "bot.me.btn_night"), cbMe+"night")),
		b.backRow(lang, cbMe+"menu"),
	)
	return b.t(lang, "bot.me.alerts_title"), keyboard(rows...)
}

// cbPersonal handles "me:<arg>".
func (b *Bot) cbPersonal(ctx context.Context, c *call, arg string) {
	lang := c.lang
	show := func(toast string, text string, kb *models.InlineKeyboardMarkup) {
		b.answer(ctx, c, toast, false)
		b.edit(ctx, c, text, kb)
	}
	parts := splitArg(arg)
	switch parts[0] {
	case "", "menu":
		text, kb := b.personalScreen(c)
		show("", text, kb)
	case "alerts":
		text, kb := b.alertsMenu(c)
		show("", text, kb)
	case "lvl", "night":
		level, night := c.actor.Alerts.OrAll(), c.actor.QuietNight
		if parts[0] == "night" {
			night = !night
		} else {
			level = domain.AlertLevel(part(parts, 1))
		}
		if !level.Valid() {
			b.answer(ctx, c, b.t(lang, "core.invalid_choice"), false)
			return
		}
		if err := b.deps.Home.SetAlerts(ctx, c.actor, level, night); err != nil {
			b.reportError(ctx, c, err)
			return
		}
		b.log.Info("telegram: alerts set", "user", c.actor.ID, "level", level, "quiet_night", night)
		text, kb := b.alertsMenu(c)
		show(b.t(lang, "bot.settings.saved"), text, kb)
	case "news":
		if err := b.deps.Home.SetNewsOff(ctx, c.actor, !c.actor.NewsOff); err != nil {
			b.reportError(ctx, c, err)
			return
		}
		b.log.Info("telegram: update news set", "user", c.actor.ID, "off", c.actor.NewsOff)
		text, kb := b.personalScreen(c)
		show(b.t(lang, "bot.settings.saved"), text, kb)
	case "digest", "dg", "evening", "eg":
		b.cbDigest(ctx, c, parts)
	case "close":
		b.answer(ctx, c, "", false)
		b.dropKeyboard(ctx, c)
	default:
		b.answer(ctx, c, b.t(lang, "core.invalid_choice"), false)
	}
}
