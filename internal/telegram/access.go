package telegram

import (
	"context"
	"strings"
	"unicode/utf8"

	"github.com/go-telegram/bot/models"

	"github.com/Octanium91/home-bot-go/internal/domain"
)

// access.go decides what the actor of a call may do by their role
// (domain.Role): every command, callback prefix and photo goes through
// here. The superuser configures the home, administrators record money,
// readings and photos, observers read the home status and get the inverter
// alerts.

// permission is what an action needs.
type permission int

const (
	// permAll: anybody of the home.
	permAll permission = iota
	// permRecord: the money, the meter readings, the photos (superuser and
	// administrators).
	permRecord
	// permConfigure: the settings, the inverters, the people of the home,
	// the reset (the superuser).
	permConfigure
)

// commandPerms is what the commands need (permAll when not listed).
var commandPerms = map[string]permission{
	cmdBills:        permRecord,
	cmdPay:          permRecord,
	cmdMeters:       permRecord,
	cmdCurrentMonth: permRecord,
	cmdReport:       permRecord,
	cmdUsers:        permConfigure,
	cmdRescan:       permConfigure,
	cmdReset:        permConfigure,
}

// allows reports whether role may do what p asks for.
func allows(role domain.Role, p permission) bool {
	switch p {
	case permRecord:
		return role.Records()
	case permConfigure:
		return role.Configures()
	}
	return true
}

// may reports whether the actor of the call may do what p asks for.
func (c *call) may(p permission) bool { return allows(c.actor.Role, p) }

// commandsFor lists the published commands of role, in their order;
// /devices only where the bot has the devices.
func (b *Bot) commandsFor(role domain.Role) []string {
	out := make([]string, 0, len(publishedCommands))
	for _, cmd := range publishedCommands {
		if cmd == cmdDevices && b.deps.Devices == nil {
			continue
		}
		if allows(role, commandPerms[cmd]) {
			out = append(out, cmd)
		}
	}
	return out
}

// deny tells the actor that their role does not allow what they tried.
func (b *Bot) deny(ctx context.Context, c *call) {
	msg := b.t(c.lang, "bot.members.denied", map[string]any{"Role": b.roleName(c.lang, c.actor.Role)})
	if c.in.kind == inputCallback && !c.answered {
		b.answer(ctx, c, msg, true)
		return
	}
	b.reply(ctx, c, msg, nil)
}

// roleName is the name of a role in lang.
func (b *Bot) roleName(lang domain.Language, r domain.Role) string {
	return b.t(lang, "bot.members.role."+string(r))
}

// roleIcon marks a role in the lists of people.
func roleIcon(r domain.Role) string {
	switch r {
	case domain.RoleSuperuser:
		return "👑"
	case domain.RoleAdmin:
		return "🧾"
	}
	return "👁"
}

// maxNameRunes caps a Telegram name kept for a user.
const maxNameRunes = 64

// fullName is the name of a Telegram user as the others of the home see it.
func fullName(u *models.User) string {
	if u == nil {
		return ""
	}
	name := strings.TrimSpace(strings.TrimSpace(u.FirstName) + " " + strings.TrimSpace(u.LastName))
	if utf8.RuneCountInString(name) > maxNameRunes {
		name = string([]rune(name)[:maxNameRunes])
	}
	return name
}
