package telegram

import (
	"context"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/go-telegram/bot/models"

	"github.com/Octanium91/home-bot-go/internal/domain"
	"github.com/Octanium91/home-bot-go/internal/service"
)

// users.go is /users, the people of the home (the superuser only): the
// members with their roles, a card per member to change the role, block or
// remove them, and the invitations: a one-time link with a role and a
// lifetime, and the links still unused (to withdraw). The member concerned
// is told of every change, in their language.
//
// Callback payloads ("usr:" prefix):
//
//	usr:list                      the people of the home
//	usr:m:<id>                    the card of a member
//	usr:role:<id>:<role>          give a member another role
//	usr:block:<id> / unblock:<id> keep a member out, let them in again
//	usr:del:<id> / delok:<id>     remove a member (asked first)
//	usr:inv                       invite: pick the role
//	usr:inv:<role>                the link, valid a day (defaultInviteTTL),
//	                              with a share button
//	usr:inv:<role>:<hours>        the link, valid that long
//	usr:ttl:<id>:<role>:<hours>   another lifetime: the link <id> is
//	                              withdrawn and a new one made
//	usr:links                     the unused invitations
//	usr:revoke:<id>               withdraw one
//	usr:close                     close the menu

// cmdUsers shows the people of the home.
func (b *Bot) cmdUsers(ctx context.Context, c *call) {
	text, kb, err := b.usersMenu(ctx, c)
	if err != nil {
		b.reportError(ctx, c, err)
		return
	}
	b.reply(ctx, c, text, kb)
}

// usersMenu lists the people of the home with a button per member, the
// invitation button and the unused invitations.
func (b *Bot) usersMenu(ctx context.Context, c *call) (string, *models.InlineKeyboardMarkup, error) {
	lang := c.lang
	members, err := b.deps.Home.Members(ctx, c.home.ID, false)
	if err != nil {
		return "", nil, err
	}
	invites, err := b.deps.Home.Invites(ctx, c.home.ID)
	if err != nil {
		return "", nil, err
	}
	lines := []string{b.t(lang, "bot.members.title"), ""}
	var rows [][]models.InlineKeyboardButton
	for _, m := range members {
		line := b.t(lang, "bot.members.line", map[string]any{
			"Icon": roleIcon(m.Role), "Name": m.DisplayName(), "Role": b.roleName(lang, m.Role),
		})
		if m.ID == c.actor.ID {
			line += b.t(lang, "bot.members.you")
		}
		if m.Blocked {
			line += b.t(lang, "bot.members.blocked_mark")
		}
		lines = append(lines, line)
		if m.Role != domain.RoleSuperuser {
			rows = append(rows, row(btn(roleIcon(m.Role)+" "+m.DisplayName(), cbUsers+"m:"+strconv.FormatInt(m.ID, 10))))
		}
	}
	if len(members) < 2 {
		lines = append(lines, "", b.t(lang, "bot.members.alone"))
	}
	actions := row(btn(b.t(lang, "bot.members.btn_invite"), cbUsers+"inv"))
	if len(invites) > 0 {
		actions = append(actions, btn(b.n(lang, "bot.members.btn_links", len(invites)), cbUsers+"links"))
	}
	rows = append(rows, actions, row(btn(b.t(lang, "bot.settings.btn_close"), cbUsers+"close")))
	return strings.Join(lines, "\n"), keyboard(rows...), nil
}

// memberCard shows one member: the role and what it allows, since when
// they are in the home, a block; with the buttons to change them.
func (b *Bot) memberCard(c *call, m *domain.User) (string, *models.InlineKeyboardMarkup) {
	lang := c.lang
	id := strconv.FormatInt(m.ID, 10)
	username := ""
	if m.Username != "" && m.Name != "" {
		username = " (@" + m.Username + ")"
	}
	text := b.t(lang, "bot.members.card", map[string]any{
		"Icon": roleIcon(m.Role), "Name": m.DisplayName(), "Username": username,
		"Role": b.roleName(lang, m.Role), "Hint": b.t(lang, "bot.members.role_hint."+string(m.Role)),
		"Since": b.formatDate(lang, m.CreatedAt.In(c.home.Location())),
	})
	if m.Blocked {
		text += "\n" + b.t(lang, "bot.members.card_blocked")
	}
	other, label := domain.RoleObserver, "bot.members.btn_make_observer"
	if m.Role == domain.RoleObserver {
		other, label = domain.RoleAdmin, "bot.members.btn_make_admin"
	}
	block := btn(b.t(lang, "bot.members.btn_block"), cbUsers+"block:"+id)
	if m.Blocked {
		block = btn(b.t(lang, "bot.members.btn_unblock"), cbUsers+"unblock:"+id)
	}
	return text, keyboard(
		row(btn(b.t(lang, label), cbUsers+"role:"+id+":"+string(other))),
		row(block, btn(b.t(lang, "bot.members.btn_remove"), cbUsers+"del:"+id)),
		b.backRow(lang, cbUsers+"list"),
	)
}

// cbUsers routes "usr:<arg>".
func (b *Bot) cbUsers(ctx context.Context, c *call, arg string) {
	parts := splitArg(arg)
	lang := c.lang
	show := func(text string, kb *models.InlineKeyboardMarkup) {
		b.answer(ctx, c, "", false)
		b.edit(ctx, c, text, kb)
	}
	showList := func() {
		text, kb, err := b.usersMenu(ctx, c)
		if err != nil {
			b.reportError(ctx, c, err)
			return
		}
		show(text, kb)
	}
	id, _ := strconv.ParseInt(part(parts, 1), 10, 64)
	switch parts[0] {
	case "", "list":
		showList()
	case "open":
		// From another section (the settings): a message of its own, so
		// that the screen it was opened from stays.
		b.answer(ctx, c, "", false)
		b.cmdUsers(ctx, c)
	case "close":
		b.answer(ctx, c, "", false)
		b.dropKeyboard(ctx, c)
	case "m":
		m, ok := b.loadMember(ctx, c, id)
		if ok {
			show(b.memberCard(c, m))
		}
	case "role":
		m, err := b.deps.Home.SetRole(ctx, c.home.ID, id, domain.Role(part(parts, 2)))
		if !b.memberChanged(ctx, c, m, err) {
			return
		}
		b.endDialogue(ctx, m)
		b.tellMember(ctx, m, "bot.members.now_role", b.mainMenu(ctx, c.home.ID, m.Lang(), m.Role))
		b.setChatCommands(ctx, m.ChatID, m.Lang(), m.Role)
		show(b.memberCard(c, m))
	case "block", "unblock":
		blocked := parts[0] == "block"
		m, err := b.deps.Home.SetBlocked(ctx, c.home.ID, id, blocked)
		if !b.memberChanged(ctx, c, m, err) {
			return
		}
		if blocked {
			b.endDialogue(ctx, m)
			b.tellMember(ctx, m, "bot.members.blocked_you", removeKeyboard())
			b.dropChatCommands(ctx, m.ChatID)
		} else {
			b.tellMember(ctx, m, "bot.members.unblocked_you", b.mainMenu(ctx, c.home.ID, m.Lang(), m.Role))
			b.setChatCommands(ctx, m.ChatID, m.Lang(), m.Role)
		}
		show(b.memberCard(c, m))
	case "del":
		m, ok := b.loadMember(ctx, c, id)
		if !ok {
			return
		}
		show(b.t(lang, "bot.members.remove_confirm", map[string]any{"Name": m.DisplayName()}), keyboard(
			row(btn(b.t(lang, "bot.members.btn_remove_yes"), cbUsers+"delok:"+part(parts, 1))),
			b.backRow(lang, cbUsers+"m:"+part(parts, 1)),
		))
	case "delok":
		m, err := b.deps.Home.RemoveMember(ctx, c.home.ID, id)
		if !b.memberChanged(ctx, c, m, err) {
			return
		}
		b.endDialogue(ctx, m)
		b.tellMember(ctx, m, "bot.members.removed_you", removeKeyboard())
		b.dropChatCommands(ctx, m.ChatID)
		b.answer(ctx, c, b.t(lang, "bot.members.removed", map[string]any{"Name": m.DisplayName()}), false)
		showList()
	case "inv":
		b.cbInvite(ctx, c, parts[1:], show)
	case "ttl":
		// The link of another lifetime replaces the one shown.
		if err := b.deps.Home.RevokeInvite(ctx, c.home.ID, id); err != nil && service.ValidationReason(err) != service.ReasonInvite {
			b.reportError(ctx, c, err)
			return
		}
		b.cbInvite(ctx, c, parts[2:], show)
	case "links":
		b.showInvites(ctx, c, "")
	case "revoke":
		if err := b.deps.Home.RevokeInvite(ctx, c.home.ID, id); err != nil {
			if service.ValidationReason(err) == service.ReasonInvite {
				b.showInvites(ctx, c, b.t(lang, "bot.members.revoked"))
				return
			}
			b.reportError(ctx, c, err)
			return
		}
		b.log.Info("telegram: invitation withdrawn", "home", c.home.ID, "invite", id)
		b.showInvites(ctx, c, b.t(lang, "bot.members.revoked"))
	default:
		b.answer(ctx, c, b.t(lang, "core.invalid_choice"), false)
	}
}

// loadMember finds a member of the home for a card (the list shows again
// when they are gone).
func (b *Bot) loadMember(ctx context.Context, c *call, id int64) (*domain.User, bool) {
	members, err := b.deps.Home.Members(ctx, c.home.ID, false)
	if err != nil {
		b.reportError(ctx, c, err)
		return nil, false
	}
	for _, m := range members {
		if m.ID == id && m.Role != domain.RoleSuperuser {
			return m, true
		}
	}
	b.answer(ctx, c, b.t(c.lang, "bot.members.gone"), false)
	if text, kb, err := b.usersMenu(ctx, c); err == nil {
		b.edit(ctx, c, text, kb)
	}
	return nil, false
}

// memberChanged handles the outcome of a change of a member: true when it
// went through (logged), false when it was answered already.
func (b *Bot) memberChanged(ctx context.Context, c *call, m *domain.User, err error) bool {
	if service.ValidationReason(err) == service.ReasonMember {
		b.answer(ctx, c, b.t(c.lang, "bot.members.gone"), false)
		if text, kb, lerr := b.usersMenu(ctx, c); lerr == nil {
			b.edit(ctx, c, text, kb)
		}
		return false
	}
	if err != nil {
		b.reportError(ctx, c, err)
		return false
	}
	b.log.Info("telegram: member changed", "home", c.home.ID, "member", m.ID, "role", m.Role,
		"blocked", m.Blocked, "removed", !m.RemovedAt.IsZero())
	b.answer(ctx, c, b.t(c.lang, "bot.settings.saved"), false)
	return true
}

// endDialogue ends the dialogue of a member whose role or access changed,
// through the machine: it waits for a step of theirs being handled, which
// would save the session again otherwise.
func (b *Bot) endDialogue(ctx context.Context, m *domain.User) {
	if err := b.fsm.Cancel(ctx, m.ID); err != nil {
		b.log.Warn("telegram: end the dialogue of a member", "member", m.ID, "err", err)
	}
}

// tellMember lets a member know what the superuser changed, in their
// language, with the reply keyboard that fits now (markup).
func (b *Bot) tellMember(ctx context.Context, m *domain.User, id string, markup models.ReplyMarkup) {
	if m.ChatID == 0 {
		return
	}
	lang := m.Lang()
	text := b.t(lang, id, map[string]any{
		"Role": b.roleName(lang, m.Role), "Hint": b.t(lang, "bot.members.role_hint."+string(m.Role)),
	})
	if _, err := b.sendMarkup(ctx, m.ChatID, text, markup); err != nil {
		b.log.Warn("telegram: tell a member", "member", m.ID, "err", err)
	}
}

// defaultInviteTTL is how long a link works unless the superuser picks
// another lifetime.
const defaultInviteTTL = 24 * time.Hour

// cbInvite walks through an invitation: the role, then the link at once,
// valid a day, with the buttons that send it, give it another lifetime or
// withdraw it.
func (b *Bot) cbInvite(ctx context.Context, c *call, args []string, show func(string, *models.InlineKeyboardMarkup)) {
	lang := c.lang
	role := domain.Role(part(args, 0))
	switch {
	case len(args) == 0:
		show(b.t(lang, "bot.members.invite_role"), keyboard(
			row(btn(b.t(lang, "bot.members.btn_role_admin"), cbUsers+"inv:"+string(domain.RoleAdmin))),
			row(btn(b.t(lang, "bot.members.btn_role_observer"), cbUsers+"inv:"+string(domain.RoleObserver))),
			b.backRow(lang, cbUsers+"list"),
		))
		return
	case !role.Member():
		b.answer(ctx, c, b.t(lang, "core.invalid_choice"), false)
		return
	}
	ttl := defaultInviteTTL
	if len(args) > 1 {
		hours, err := strconv.Atoi(part(args, 1))
		if err != nil {
			b.answer(ctx, c, b.t(lang, "core.invalid_choice"), false)
			return
		}
		ttl = time.Duration(hours) * time.Hour
	}
	token, inv, err := b.deps.Home.Invite(ctx, c.actor, role, ttl)
	if err != nil {
		b.reportError(ctx, c, err)
		return
	}
	hours := int(ttl / time.Hour)
	b.log.Info("telegram: invitation made", "home", c.home.ID, "invite", inv.ID, "role", role, "hours", hours)
	link := "https://t.me/" + b.botUsername(ctx) + "?start=" + token
	text := b.t(lang, "bot.members.invite_link", map[string]any{
		"Role": b.roleName(lang, role), "Until": b.formatTime(lang, inv.ExpiresAt.In(c.home.Location())), "Link": link,
	})
	// The next lifetime, round the list.
	next := service.InviteTTLs[0]
	for i, t := range service.InviteTTLs {
		if t == ttl && i+1 < len(service.InviteTTLs) {
			next = service.InviteTTLs[i+1]
		}
	}
	id := strconv.FormatInt(inv.ID, 10)
	share := "https://t.me/share/url?url=" + url.QueryEscape(link) + "&text=" + url.QueryEscape(b.t(lang, "bot.members.share_text"))
	show(text, keyboard(
		row(models.InlineKeyboardButton{Text: b.t(lang, "bot.members.btn_share"), URL: share}),
		row(btn(b.t(lang, "bot.members.btn_ttl", map[string]any{"TTL": b.t(lang, "bot.members.ttl."+strconv.Itoa(hours))}),
			cbUsers+"ttl:"+id+":"+string(role)+":"+strconv.Itoa(int(next/time.Hour)))),
		row(btn(b.t(lang, "bot.members.btn_revoke"), cbUsers+"revoke:"+id)),
		b.backRow(lang, cbUsers+"list"),
	))
}

// showInvites lists the unused invitations with a button to withdraw each;
// toast answers the button that led here.
func (b *Bot) showInvites(ctx context.Context, c *call, toast string) {
	lang := c.lang
	invites, err := b.deps.Home.Invites(ctx, c.home.ID)
	if err != nil {
		b.reportError(ctx, c, err)
		return
	}
	lines := []string{b.t(lang, "bot.members.links_title"), ""}
	var rows [][]models.InlineKeyboardButton
	if len(invites) == 0 {
		lines = append(lines, b.t(lang, "bot.members.links_none"))
	}
	for i, inv := range invites {
		lines = append(lines, b.t(lang, "bot.members.link_line", map[string]any{
			"N": i + 1, "Role": b.roleName(lang, inv.Role), "Until": b.formatTime(lang, inv.ExpiresAt.In(c.home.Location())),
		}))
		rows = append(rows, row(btn(b.t(lang, "bot.members.btn_revoke_n", map[string]any{"N": i + 1}),
			cbUsers+"revoke:"+strconv.FormatInt(inv.ID, 10))))
	}
	rows = append(rows, b.backRow(lang, cbUsers+"list"))
	b.answer(ctx, c, toast, false)
	b.edit(ctx, c, strings.Join(lines, "\n"), keyboard(rows...))
}

// formatTime renders a moment: the date and the time of day.
func (b *Bot) formatTime(lang domain.Language, t time.Time) string {
	return b.formatDate(lang, t) + " " + t.Format("15:04")
}

// welcomeMember greets a member who joined with an invitation (their role,
// what they can do, the main menu of their role) and tells the superuser.
func (b *Bot) welcomeMember(ctx context.Context, c *call) {
	role := c.actor.Role
	b.setChatCommands(ctx, c.chatID, c.lang, role)
	text := b.t(c.lang, "bot.members.welcome", map[string]any{
		"Owner": c.home.DisplayName(), "YouCan": b.t(c.lang, "bot.members.you_can."+string(role)),
	})
	if _, err := b.sendMarkup(ctx, c.chatID, text, b.mainMenu(ctx, c.home.ID, c.lang, role)); err != nil {
		b.log.Warn("telegram: welcome a member", "member", c.actor.ID, "err", err)
	}
	if c.home.ChatID == 0 || c.home.ID == c.actor.ID {
		return
	}
	lang := c.home.Lang()
	if err := b.sendText(ctx, c.home.ChatID, b.t(lang, "bot.members.joined", map[string]any{
		"Name": c.actor.DisplayName(), "Role": b.roleName(lang, role),
	}), keyboard(row(btn(b.t(lang, "bot.members.btn_open"), cbUsers+"m:"+strconv.FormatInt(c.actor.ID, 10))))); err != nil {
		b.log.Warn("telegram: tell the superuser about a member", "member", c.actor.ID, "err", err)
	}
}

// botUsername is the bot's username for the invitation links, asked from
// Telegram once.
func (b *Bot) botUsername(ctx context.Context) string {
	b.username.Lock()
	defer b.username.Unlock()
	if b.username.name == "" {
		if me, err := b.api.GetMe(ctx); err == nil && me != nil {
			b.username.name = me.Username
		} else {
			b.log.Warn("telegram: find the bot's username", "err", err)
		}
	}
	return b.username.name
}

// cachedName is a lazily filled name.
type cachedName struct {
	sync.Mutex
	name string
}
