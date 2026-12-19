package telegram

import (
	"context"
	"strconv"
	"strings"

	"github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"

	"github.com/Octanium91/home-bot-go/internal/domain"
	"github.com/Octanium91/home-bot-go/internal/fsm"
	"github.com/Octanium91/home-bot-go/internal/i18n"
)

// Bot commands (without the slash). The order is the order shown in the
// Telegram command menu and in /help.
const (
	cmdStart        = "start"
	cmdStatus       = "status"
	cmdPay          = "pay"
	cmdMeters       = "meters"
	cmdCurrentMonth = "current_month"
	cmdReport       = "report"
	cmdSettings     = "settings"
	cmdUsers        = "users"
	cmdLists        = "lists"
	cmdBills        = "bills"
	cmdDevices      = "devices"
	cmdRescan       = "rescan"
	cmdLanguage     = "language"
	cmdReset        = "reset"
	cmdCancel       = "cancel"
	cmdAbout        = "about"
	cmdChanges      = "changes"
	cmdHelp         = "help"
)

// commandList is every command the bot answers; each has a
// "bot.cmd.<name>" description in the catalogues.
var commandList = []string{
	cmdStart, cmdStatus, cmdLists, cmdBills, cmdPay, cmdMeters, cmdCurrentMonth, cmdReport,
	cmdSettings, cmdUsers, cmdDevices, cmdRescan, cmdLanguage, cmdReset, cmdCancel, cmdAbout, cmdChanges, cmdHelp,
}

// publishedCommands are the commands of the "/" menu of Telegram: the
// sections and the shortcuts into 💸 Bills a person uses (/devices only
// where the bot has the devices, commandsFor). The rest (/start, /bills,
// /current_month, /users, /language, /rescan, /reset, /about, /changes)
// are buttons of the menus and still answer when typed.
var publishedCommands = []string{
	cmdStatus, cmdLists, cmdPay, cmdMeters, cmdReport, cmdDevices, cmdSettings, cmdHelp, cmdCancel,
}

// wizardCommands are the commands of the "/" menu while the set-up runs:
// the others would only say to finish it first.
var wizardCommands = []string{cmdStart, cmdLanguage, cmdCancel}

// Callback data prefixes owned by the Telegram layer (the shared ones live in
// package domain). Every payload stays well under Telegram's 64-byte limit.
const (
	cbLang          = "lang:"     // + language code
	cbReport        = "report:"   // + months
	cbSet           = "set:"      // + lang|tz|location|rent|meters|hour|inv
	cbInv           = "inv:"      // + menu:<id> | alerts:<id> | alert:<id>:<event> | edit:<field>:<id> | ...
	cbPay           = "pay:"      // + menu | util | rent[:...] | total | bill:<category> | receipt | cancel | ... (payments.go)
	cbMtr           = "mtr:"      // + <meter> | done | cancel
	cbPhoto         = "pho:"      // + <action>:<photo id>[:<arg>] (photos.go)
	cbReset         = "reset:"    // + yes | no
	cbUsers         = "usr:"      // + the people of the home (users.go)
	cbHomePrefix    = "home:"     // + refresh | menu | new | power | inv:<id> (status.go)
	cbOnbLang       = "onb:lang:" // + language code
	cbOnbCur        = "onb:cur:"  // + currency
	cbOnbBack       = "onb:back:" // + the step the button was shown at
	cbOnbRentDay    = "onb:rday:" // + day (31: the last day of the month)
	cbOnbRentRemind = "onb:rrem:" // + days before
	cbOnbMeterDay   = "onb:mday:" // + day | last
	cbOnbMeterLast  = cbOnbMeterDay + "last"
	cbOnbRent       = "onb:rent:"  // + yes | no
	cbOnbMtr        = "onb:mtr:"   // + <meter> | done
	cbOnbInv        = "onb:inv:"   // + yes | no (is there an inverter)
	cbOnbDev        = "onb:dev:"   // + <idx> | none | manual | rescan
	cbOnbProto      = "onb:proto:" // + protocol
	cbOnbThr        = "onb:thr:"   // + percent | default
	cbOnbThrDefault = cbOnbThr + "default"
	cbOnbPowerSkip  = "onb:power:skip"
	cbOnbAlert      = "onb:alert:" // + <event> | pick | done
	cbOnbAlertGroup = "onb:ag:"    // + alertGroups key
)

// setCommands publishes the command menu of the chats without one of their
// own: /start only, in every supported language (English by default). The
// bot is private, so a stranger can do nothing else; the people of the home
// get the menu of their role per chat (setChatCommands), and a member who
// loses access gets this one back (dropChatCommands).
func (b *Bot) setCommands(ctx context.Context) {
	build := func(lang domain.Language) []models.BotCommand {
		return []models.BotCommand{{Command: cmdStart, Description: b.t(lang, "bot.cmd."+cmdStart)}}
	}
	if _, err := b.api.SetMyCommands(ctx, &bot.SetMyCommandsParams{Commands: build(domain.DefaultLanguage)}); err != nil {
		b.log.Warn("telegram: set default commands", "err", err)
	}
	for _, lang := range domain.Languages {
		if _, err := b.api.SetMyCommands(ctx, &bot.SetMyCommandsParams{
			Commands: build(lang), LanguageCode: string(lang),
		}); err != nil {
			b.log.Warn("telegram: set commands", "lang", lang, "err", err)
		}
	}
}

// handleCommand runs a command outside the dialogue FSM. While the wizard is
// running only /start, /cancel, /reset and /language are accepted; while any
// other dialogue is running only /cancel, /reset and /start are (/start
// abandons the dialogue, every other command asks the user to finish or
// cancel it first).
func (b *Bot) handleCommand(ctx context.Context, c *call) {
	cmd := c.in.command
	sess, err := b.fsm.Current(ctx, c.actor.ID)
	if err != nil {
		b.reportError(ctx, c, err)
		return
	}
	active := sess != nil && sess.State != fsm.StateIdle

	if !c.actor.Onboarded {
		switch cmd {
		case cmdStart:
			b.startOnboarding(ctx, c)
		case cmdCancel:
			b.cmdCancel(ctx, c)
		case cmdReset:
			b.cmdReset(ctx, c)
		case cmdLanguage:
			b.cmdLanguage(ctx, c)
		default:
			// Remind the user where the wizard stopped and repeat the prompt.
			b.replyT(ctx, c, "bot.onb.finish_first")
			b.startOnboarding(ctx, c)
		}
		return
	}
	if !c.may(commandPerms[cmd]) {
		b.deny(ctx, c)
		return
	}
	if active && cmd != cmdCancel && cmd != cmdReset {
		if cmd != cmdStart {
			b.dialogBusy(ctx, c, cmd)
			return
		}
		// Users press /start to "reset the conversation": drop the dialogue.
		if err := b.abandonDialogue(ctx, c, sess); err != nil {
			b.reportError(ctx, c, err)
			return
		}
	}

	switch cmd {
	case cmdStart:
		b.replyMenu(ctx, c, b.t(c.lang, "bot.welcome_back"))
	case cmdHelp:
		b.cmdHelp(ctx, c)
	case cmdAbout:
		b.cmdAbout(ctx, c)
	case cmdChanges:
		b.cmdChanges(ctx, c)
	case cmdCancel:
		b.cmdCancel(ctx, c)
	case cmdLanguage:
		b.cmdLanguage(ctx, c)
	case cmdStatus:
		b.cmdStatus(ctx, c)
	case cmdLists:
		b.cmdLists(ctx, c)
	case cmdBills:
		b.cmdBills(ctx, c)
	case cmdDevices:
		b.cmdDevices(ctx, c)
	case cmdPay:
		b.cmdPay(ctx, c)
	case cmdMeters:
		b.cmdMeters(ctx, c)
	case cmdCurrentMonth:
		b.cmdCurrentMonth(ctx, c)
	case cmdReport:
		b.cmdReport(ctx, c)
	case cmdSettings:
		b.cmdSettings(ctx, c)
	case cmdUsers:
		b.cmdUsers(ctx, c)
	case cmdRescan:
		b.cmdRescan(ctx, c)
	case cmdReset:
		b.cmdReset(ctx, c)
	default:
		b.replyMenu(ctx, c, b.t(c.lang, "bot.unknown_command"))
	}
}

// cmdCancel aborts the running dialogue. The onboarding wizard is the
// exception: its progress is kept so the user can resume with /start (or
// with any message) from the step they stopped at. That includes a wizard
// step stashed by /reset: cancelling the confirmation puts the step back.
func (b *Bot) cmdCancel(ctx context.Context, c *call) {
	sess, err := b.fsm.Current(ctx, c.actor.ID)
	if err != nil {
		b.reportError(ctx, c, err)
		return
	}
	if !c.actor.Onboarded {
		if step, data, ok := wizardStep(sess); ok {
			if sess.State != step {
				// The /reset confirmation is declined: restore the stashed step.
				if err := b.fsm.Start(ctx, c.actor.ID, step, data); err != nil {
					b.reportError(ctx, c, err)
					return
				}
			}
			b.replyT(ctx, c, "bot.onb.cancelled")
			return
		}
	}
	if err := b.abandonDialogue(ctx, c, sess); err != nil {
		b.reportError(ctx, c, err)
		return
	}
	b.replyT(ctx, c, "core.cancelled")
}

// cmdLanguage shows the language picker.
func (b *Bot) cmdLanguage(ctx context.Context, c *call) {
	b.reply(ctx, c, b.t(c.lang, "bot.lang.choose"), languageKeyboard(cbLang))
}

// languageKeyboard lists every language with its self-name.
func languageKeyboard(prefix string) *models.InlineKeyboardMarkup {
	row := make([]models.InlineKeyboardButton, 0, len(domain.Languages))
	for _, l := range domain.Languages {
		row = append(row, btn(languageName(l), prefix+string(l)))
	}
	return keyboard(row)
}

// languageName returns the self-name of a language (i18n.LanguageName)
// prefixed with a flag.
func languageName(l domain.Language) string {
	flag := "🇬🇧"
	switch l {
	case domain.LangUK:
		flag = "🇺🇦"
	case domain.LangRU:
		flag = "🇷🇺"
	}
	return flag + " " + i18n.LanguageName(l)
}

// cbLanguage handles the "lang:<code>" picker (global, works any time).
func (b *Bot) cbLanguage(ctx context.Context, c *call, code string) {
	lang, ok := domain.ParseLanguage(code)
	if !ok {
		b.answer(ctx, c, b.t(c.lang, "core.invalid_choice"), false)
		return
	}
	if err := b.deps.Home.SetLanguage(ctx, c.actor, lang); err != nil {
		b.reportError(ctx, c, err)
		return
	}
	c.lang = lang
	b.answer(ctx, c, "", false)
	// The command menu of this chat follows the chosen language regardless
	// of the Telegram client locale.
	if c.actor.Onboarded {
		b.setChatCommands(ctx, c.chatID, lang, c.actor.Role)
	} else {
		b.setWizardCommands(ctx, c.chatID, lang)
	}
	if !c.actor.Onboarded {
		b.edit(ctx, c, b.t(lang, "bot.lang.changed"), nil)
		// Continue the wizard in the new language.
		b.resumeOnboarding(ctx, c)
		return
	}
	// Re-send the reply keyboard so its labels switch language as well.
	b.dropKeyboard(ctx, c)
	if _, err := b.sendMarkup(ctx, c.chatID, b.t(lang, "bot.lang.changed"), b.mainMenu(ctx, c.home.ID, lang, c.actor.Role)); err != nil {
		b.log.Warn("telegram: send language confirmation", "chat", c.chatID, "err", err)
	}
}

// refreshChatCommands publishes again the chat-scoped command list of every
// onboarded user (set when they chose their language or joined, and
// preferred by Telegram over the per-language lists), so that new command
// descriptions reach them after an update: the commands of their role.
func (b *Bot) refreshChatCommands(ctx context.Context) {
	users, err := b.deps.Repos.Users.ListOnboarded(ctx)
	if err != nil {
		b.log.Warn("telegram: list users for the command menu", "err", err)
		return
	}
	for _, u := range users {
		if u.ChatID != 0 {
			b.setChatCommands(ctx, u.ChatID, u.Lang(), u.Role)
		}
	}
}

// dropChatCommands deletes the command menu of one chat: whoever writes there
// is no longer of the home and gets the menu of strangers (setCommands).
func (b *Bot) dropChatCommands(ctx context.Context, chatID int64) {
	if chatID == 0 {
		return
	}
	if _, err := b.api.DeleteMyCommands(ctx, &bot.DeleteMyCommandsParams{
		Scope: &models.BotCommandScopeChat{ChatID: chatID},
	}); err != nil {
		b.log.Debug("telegram: delete chat commands", "chat", chatID, "err", err)
	}
}

// setChatCommands publishes the commands of role to one chat, in lang.
func (b *Bot) setChatCommands(ctx context.Context, chatID int64, lang domain.Language, role domain.Role) {
	b.publishCommands(ctx, chatID, lang, b.commandsFor(role))
}

// setWizardCommands publishes the commands of the set-up to one chat.
func (b *Bot) setWizardCommands(ctx context.Context, chatID int64, lang domain.Language) {
	b.publishCommands(ctx, chatID, lang, wizardCommands)
}

func (b *Bot) publishCommands(ctx context.Context, chatID int64, lang domain.Language, list []string) {
	cmds := make([]models.BotCommand, 0, len(list))
	for _, cmd := range list {
		cmds = append(cmds, models.BotCommand{Command: cmd, Description: b.t(lang, "bot.cmd."+cmd)})
	}
	if _, err := b.api.SetMyCommands(ctx, &bot.SetMyCommandsParams{
		Commands: cmds, Scope: &models.BotCommandScopeChat{ChatID: chatID},
	}); err != nil {
		b.log.Debug("telegram: set chat commands", "chat", chatID, "err", err)
	}
}

// Session keys of the reset confirmation: the wizard step (and its data)
// that /reset interrupted, restored when the user declines.
const (
	keyResetPrevState = "reset_prev_state"
	keyResetPrevData  = "reset_prev_data"
)

// wizardStep returns the wizard step a session holds together with the data
// collected so far. A live wizard session is returned as it is; a
// reset_confirm session that stashed an interrupted wizard step (cmdReset)
// is unwrapped, so that every way of backing out of the confirmation (the
// inline "No" button, /cancel, /start, /language, another command or a
// second /reset) resumes the wizard instead of restarting it. ok is false
// when sess holds no wizard progress.
func wizardStep(sess *fsm.Session) (step fsm.State, data map[string]any, ok bool) {
	switch {
	case sess == nil:
		return fsm.StateIdle, nil, false
	case isOnboardingState(sess.State):
		return sess.State, sess.Data, true
	case sess.State == stResetConfirm:
		prev := fsm.State(sess.String(keyResetPrevState))
		if !isOnboardingState(prev) {
			return fsm.StateIdle, nil, false
		}
		// The stashed map comes back from JSONB as map[string]any.
		data, _ := sess.Data[keyResetPrevData].(map[string]any)
		if data == nil {
			data = map[string]any{keyFlow: flowOnboarding}
		}
		return prev, data, true
	}
	return fsm.StateIdle, nil, false
}

// cmdReset asks for confirmation before the factory reset. A running wizard
// is stashed in the confirmation session so that declining resumes it (a
// stash already held by an earlier /reset is carried over); any other
// dialogue is abandoned.
func (b *Bot) cmdReset(ctx context.Context, c *call) {
	data := map[string]any{}
	if sess, err := b.fsm.Current(ctx, c.actor.ID); err == nil {
		if step, prev, ok := wizardStep(sess); ok {
			data[keyResetPrevState] = string(step)
			data[keyResetPrevData] = prev
		}
	}
	if err := b.fsm.Start(ctx, c.actor.ID, stResetConfirm, data); err != nil {
		b.reportError(ctx, c, err)
		return
	}
	text := b.t(c.lang, "bot.reset.confirm")
	if names := b.memberNames(ctx, c); names != "" {
		text += "\n\n" + b.t(c.lang, "bot.reset.members", map[string]any{"Names": names})
	}
	// The safe answer first, the one that deletes named in full.
	b.reply(ctx, c, text, keyboard(
		row(btn(b.t(c.lang, "bot.reset.btn_keep"), cbReset+"no")),
		row(btn(b.t(c.lang, "bot.reset.btn_yes"), cbReset+"yes")),
	))
}

// resetConfirm handles the confirmation buttons of /reset. On "yes" every
// row of the user is deleted; the same Telegram account is then registered
// again as a brand-new user and the cold-start wizard begins. On "no" an
// interrupted wizard step is resumed.
func (b *Bot) resetConfirm(ctx context.Context, c *call, s *fsm.Session, ev fsm.Event) (fsm.State, error) {
	if ev.Kind != fsm.EventCallback || !strings.HasPrefix(ev.Data, cbReset) {
		b.replyT(ctx, c, "core.invalid_choice")
		return s.State, nil
	}
	answer := strings.TrimPrefix(ev.Data, cbReset)
	if answer == "yes" {
		// Once more, the last step.
		b.answer(ctx, c, "", false)
		b.edit(ctx, c, b.t(c.lang, "bot.reset.sure"), keyboard(
			row(btn(b.t(c.lang, "bot.reset.btn_keep"), cbReset+"no")),
			row(btn(b.t(c.lang, "bot.reset.btn_sure"), cbReset+"sure")),
		))
		return s.State, nil
	}
	if answer != "sure" {
		b.answer(ctx, c, "", false)
		b.edit(ctx, c, b.t(c.lang, "bot.reset.kept"), nil)
		if step, data, ok := wizardStep(s); ok {
			// Resume the wizard where /reset interrupted it.
			s.Data = data
			b.wizard.prompt(ctx, c, s, step)
			return step, nil
		}
		return fsm.StateIdle, nil
	}
	oldID := c.home.ID
	members := b.members(ctx, c)
	fresh, err := b.deps.Home.Reset(ctx, c.actor)
	if err != nil {
		return s.State, err
	}
	// The members went with the home: they are told, and lose their menu.
	for _, m := range members {
		b.dropChatCommands(ctx, m.ChatID)
		if m.Active() {
			b.tellMember(ctx, m, "bot.members.removed_you", removeKeyboard())
		}
	}
	b.scans.clear(oldID)
	// The rows of the old account are gone: what follows is the fresh one's.
	ctx = domain.WithActor(ctx, fresh.ID)
	c.actor, c.home = fresh, fresh
	if err := b.deps.Monitor.Reload(ctx); err != nil {
		b.log.Warn("telegram: monitor reload after reset", "err", err)
	}
	b.answer(ctx, c, "", false)
	b.dropKeyboard(ctx, c)
	// A new message (not an edit) so the persistent main-menu keyboard of the
	// old account can be removed along with it.
	if _, err := b.sendMarkup(ctx, c.chatID, b.t(c.lang, "bot.reset.done"), removeKeyboard()); err != nil {
		b.log.Warn("telegram: send reset confirmation", "chat", c.chatID, "err", err)
	}

	b.startOnboarding(ctx, c)
	return fsm.StateIdle, nil
}

// parseIntArg parses an optional integer command argument.
func parseIntArg(args string) (int, bool) {
	args = strings.TrimSpace(args)
	if args == "" {
		return 0, false
	}
	n, err := strconv.Atoi(args)
	if err != nil {
		return 0, false
	}
	return n, true
}

// members returns the people of the home besides its superuser.
func (b *Bot) members(ctx context.Context, c *call) []*domain.User {
	people, err := b.deps.Home.Members(ctx, c.home.ID, false)
	if err != nil {
		b.log.Warn("telegram: load the people of the home", "home", c.home.ID, "err", err)
		return nil
	}
	out := people[:0]
	for _, m := range people {
		if m.ID != c.home.ID {
			out = append(out, m)
		}
	}
	return out
}

// memberNames names the active members of the home, for the /reset warning.
func (b *Bot) memberNames(ctx context.Context, c *call) string {
	var names []string
	for _, m := range b.members(ctx, c) {
		if m.Active() {
			names = append(names, m.DisplayName())
		}
	}
	return strings.Join(names, ", ")
}
