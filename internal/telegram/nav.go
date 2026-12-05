package telegram

import (
	"context"
	"strconv"
	"strings"

	"github.com/go-telegram/bot/models"
)

// nav.go is how a person finds their way: the help (/help and the ❓ menu
// button: what each button of their menu does, then About and the
// language), the answer to text the bot did not understand (one line
// pointing at the menu, not the list of commands), and the way out of a
// dialogue into another section (a menu button pressed mid-dialogue).

// Callback data prefixes of this file.
const (
	cbHelp   = "help:" // + about | lang
	cbDialog = "dlg:"  // + go:<command>
)

// helpLines are the lines of the help, by the menu entry they explain.
var helpLines = []struct{ key, cmd string }{
	{"status", cmdStatus},
	{"lists", cmdLists},
	{"pay", cmdPay},
	{"meters", cmdMeters},
	{"reports", cmdReport},
	{"users", cmdUsers},
	{"settings", cmdSettings},
}

// cmdHelp handles /help and the ❓ menu button.
func (b *Bot) cmdHelp(ctx context.Context, c *call) {
	text, kb := b.helpScreen(c)
	if s, err := b.deps.Home.Settings(ctx, c.home.ID); err == nil {
		if _, ok := b.assistantModel(s); ok {
			text += "\n\n" + b.t(c.lang, "assistant.help")
		}
	}
	b.reply(ctx, c, text, kb)
}

// helpScreen explains the menu of the caller's role in a few lines, with
// the photo hint for whoever records and the alerts for an observer.
func (b *Bot) helpScreen(c *call) (string, *models.InlineKeyboardMarkup) {
	lang, role := c.lang, c.actor.Role
	var sb strings.Builder
	sb.WriteString(b.t(lang, "bot.help.title"))
	sb.WriteString("\n")
	for _, l := range helpLines {
		if !allows(role, commandPerms[l.cmd]) {
			continue
		}
		key := "bot.help.line." + l.key
		if l.cmd == cmdSettings && !role.Configures() {
			// A member's settings are their own.
			key = "bot.help.line.settings_member"
		}
		sb.WriteString("\n")
		sb.WriteString(b.t(lang, key))
	}
	sb.WriteString("\n\n")
	if role.Records() {
		sb.WriteString(b.t(lang, "bot.help.photo"))
	} else {
		sb.WriteString(b.t(lang, "bot.help.observer"))
	}
	sb.WriteString("\n\n")
	sb.WriteString(b.t(lang, "bot.help.footer"))
	return sb.String(), keyboard(row(
		btn(b.t(lang, "bot.help.btn_about"), cbHelp+"about"),
		btn(b.t(lang, "bot.help.btn_lang"), cbHelp+"lang"),
	))
}

// cbHelpButton handles the buttons of the help.
func (b *Bot) cbHelpButton(ctx context.Context, c *call, arg string) {
	b.answer(ctx, c, "", false)
	switch arg {
	case "about":
		b.cmdAbout(ctx, c)
	case "lang":
		b.cmdLanguage(ctx, c)
	}
}

// replyMenu sends text with the main menu of the caller, which also puts
// back a keyboard Telegram lost or an older build sent.
func (b *Bot) replyMenu(ctx context.Context, c *call, text string) {
	if _, err := b.sendMarkup(ctx, c.chatID, text, b.mainMenu(c.lang, c.actor.Role)); err != nil {
		b.log.Warn("telegram: send menu failed", "chat", c.chatID, "err", err)
	}
}

// fallback answers text the bot did not understand: a question to the
// assistant when the home has it, otherwise one line pointing at the menu
// (a number from whoever records: at the readings).
func (b *Bot) fallback(ctx context.Context, c *call) {
	number := looksLikeNumber(c.in.text)
	if !number && b.askAssistant(ctx, c) {
		return
	}
	if c.actor.Role.Records() && number {
		// A reading typed with no dialogue open: one button away.
		b.reply(ctx, c, b.t(c.lang, "bot.fallback_number"), keyboard(row(
			btn(b.t(c.lang, "finance.btn_meters_enter"), cbMtr+"start:"+b.currentPeriod(c).String()))))
		return
	}
	b.replyMenu(ctx, c, b.t(c.lang, "bot.fallback"))
}

// looksLikeNumber reports whether text is a number ("12345", "12 345,6").
func looksLikeNumber(text string) bool {
	t := strings.NewReplacer(" ", "", " ", "", ",", ".").Replace(strings.TrimSpace(text))
	if t == "" {
		return false
	}
	_, err := strconv.ParseFloat(t, 64)
	return err == nil
}

// dialogBusy answers a command (a menu button) pressed while a dialogue
// waits for an answer: answer it, or drop it and go where the button
// leads.
func (b *Bot) dialogBusy(ctx context.Context, c *call, cmd string) {
	section := b.menuLabel(c.lang, cmd)
	if section == "" {
		section = "/" + cmd
	}
	b.reply(ctx, c, b.t(c.lang, "bot.dialog_active"), keyboard(row(
		btn(b.t(c.lang, "bot.dialog_switch", map[string]any{"Section": section}), cbDialog+"go:"+cmd),
	)))
}

// cbDialogSwitch handles "dlg:go:<command>": the dialogue is dropped and
// the command runs as if it had been sent.
func (b *Bot) cbDialogSwitch(ctx context.Context, c *call, arg string) {
	cmd, ok := strings.CutPrefix(arg, "go:")
	if !ok || !strings.Contains(" "+strings.Join(commandList, " ")+" ", " "+cmd+" ") {
		b.answer(ctx, c, b.t(c.lang, "core.invalid_choice"), false)
		return
	}
	if !c.may(commandPerms[cmd]) {
		b.deny(ctx, c)
		return
	}
	sess, err := b.fsm.Current(ctx, c.actor.ID)
	if err != nil {
		b.reportError(ctx, c, err)
		return
	}
	if sess != nil {
		if err := b.abandonDialogue(ctx, c, sess); err != nil {
			b.reportError(ctx, c, err)
			return
		}
	}
	b.answer(ctx, c, "", false)
	b.dropKeyboard(ctx, c)
	// The command as if the menu button had been pressed again.
	in := c.in
	in.kind, in.command, in.args, in.text = inputCommand, cmd, "", b.menuLabel(c.lang, cmd)
	if in.text == "" {
		in.text = "/" + cmd
	}
	c.in = in
	b.handleCommand(ctx, c)
}
