package telegram

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"slices"
	"strings"

	"github.com/Octanium91/home-bot-go/internal/config"
	"github.com/Octanium91/home-bot-go/internal/domain"
)

// menu_refresh.go sends the people the main menu again when a new build
// changed it. Telegram keeps the reply keyboard a chat was sent until the
// bot sends another one, so buttons a build adds (or a label it renames,
// which the old keyboard would send in vain) would otherwise appear only
// after /start. The menu sent last is kept with the settings of the bot
// (config.Config.MenuSent / MenuLabels): an unchanged menu sends nothing.

// menuBefore is the menu every chat had before the bot kept the one it
// sent (builds before build-8): the base the first refresh names the new
// buttons against.
var menuBefore = []string{"status", "pay", "meters", "reports", "settings"}

// menuRoles are the roles whose menus are compared.
var menuRoles = []domain.Role{domain.RoleSuperuser, domain.RoleAdmin, domain.RoleObserver}

// menuKeys lists the keys of the menu entries role sees.
func menuKeys(role domain.Role) []string {
	var keys []string
	for _, e := range menuEntries {
		if allows(role, commandPerms[e.cmd]) {
			keys = append(keys, e.key)
		}
	}
	return keys
}

// menuState is the menu of this build: the keys by role and a digest of
// every label in every language.
func (b *Bot) menuState() (map[string][]string, string) {
	keys := make(map[string][]string, len(menuRoles))
	for _, role := range menuRoles {
		keys[string(role)] = menuKeys(role)
	}
	h := sha256.New()
	for _, lang := range domain.Languages {
		for _, e := range menuEntries {
			h.Write([]byte(string(lang) + "\x00" + e.key + "\x00" + b.t(lang, "bot.menu."+e.key) + "\x00"))
		}
	}
	return keys, hex.EncodeToString(h.Sum(nil))[:16]
}

// refreshMenus sends every active person of the bot the main menu of this
// build, once, when it differs from the one sent last, naming the buttons
// their role gained. A send that fails for want of a connection leaves the
// menu to be sent at the next start.
func (b *Bot) refreshMenus(ctx context.Context) {
	if b.deps.Settings == nil {
		return
	}
	keys, labels := b.menuState()
	sent := b.deps.Settings.Get()
	if sent.MenuLabels == labels && sameMenus(sent.MenuSent, keys) {
		return
	}
	before := sent.MenuSent
	if len(before) == 0 {
		before = map[string][]string{}
		for _, role := range menuRoles {
			for _, key := range menuKeys(role) {
				if slices.Contains(menuBefore, key) {
					before[string(role)] = append(before[string(role)], key)
				}
			}
		}
	}
	users, err := b.deps.Repos.Users.ListOnboarded(ctx)
	if err != nil {
		b.log.Warn("telegram: list the people for the new menu", "err", err)
		return
	}
	told := 0
	for _, u := range users {
		if u.ChatID == 0 {
			continue
		}
		lang := u.Lang()
		var added []string
		for _, key := range keys[string(u.Role)] {
			if !slices.Contains(before[string(u.Role)], key) {
				added = append(added, b.t(lang, "bot.menu."+key))
			}
		}
		text := b.t(lang, "bot.menu_updated")
		if len(added) > 0 {
			text = b.t(lang, "bot.menu_updated_new", map[string]any{"Buttons": strings.Join(added, ", ")})
		}
		// Where the buttons the menu no longer has went.
		was := sent.MenuSent[string(u.Role)]
		if len(sent.MenuSent) == 0 {
			was = menuBefore
		}
		if slices.Contains(added, b.t(lang, "bot.menu.bills")) && slices.Contains(was, "pay") {
			text += "\n" + b.t(lang, "bot.menu_moved_bills")
		}
		if slices.Contains(was, "users") && !slices.Contains(keys[string(u.Role)], "users") {
			text += "\n" + b.t(lang, "bot.menu_moved_users")
		}
		if _, err := b.sendMarkup(ctx, u.ChatID, text, b.mainMenu(ctx, homeOf(u), lang, u.Role)); err != nil {
			if isNetworkError(err) {
				b.log.Warn("telegram: send the new menu, left for the next start", "err", err)
				return
			}
			b.log.Info("telegram: send the new menu", "user", u.ID, "err", err)
			continue
		}
		told++
	}
	if err := b.deps.Settings.Update(func(c *config.Config) { c.MenuSent, c.MenuLabels = keys, labels }); err != nil {
		b.log.Warn("telegram: note the menu sent", "err", err)
	}
	b.log.Info("telegram: the new main menu sent", "people", told)
}

// homeOf is the id of the home of u: their own for the owner.
func homeOf(u *domain.User) int64 {
	if u.HomeID != 0 {
		return u.HomeID
	}
	return u.ID
}

// sameMenus compares the keys by role.
func sameMenus(a, b map[string][]string) bool {
	if len(a) != len(b) {
		return false
	}
	for role, keys := range a {
		if !slices.Equal(keys, b[role]) {
			return false
		}
	}
	return true
}
