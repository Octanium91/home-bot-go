package telegram

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"time"

	"github.com/go-telegram/bot/models"

	"github.com/Octanium91/home-bot-go/internal/domain"
	"github.com/Octanium91/home-bot-go/internal/inverter/monitor"
)

// refreshTimeout bounds one on-demand inverter read triggered by the
// "Refresh" button (the monitor serialises it through the poller).
const refreshTimeout = 30 * time.Second

// cmdStatus lists every inverter with its current monitor state. Each
// message carries a "Refresh" button (domain.CBInverterStatus + id, the same
// button alerts use) and a shortcut to the inverter settings.
func (b *Bot) cmdStatus(ctx context.Context, c *call) {
	invs, err := b.deps.Inverters.List(ctx, c.user.ID)
	if err != nil {
		b.reportError(ctx, c, err)
		return
	}
	if len(invs) == 0 {
		b.reply(ctx, c, b.t(c.lang, "bot.status.no_inverters"),
			keyboard(row(btn(b.t(c.lang, "bot.invset.btn_rescan"), cbInv+"rescan"))))
		return
	}
	for _, inv := range invs {
		st, _ := b.deps.Monitor.State(inv.ID)
		b.reply(ctx, c, b.statusText(c, inv, st, ""), b.statusKeyboard(c.lang, inv.ID))
	}
}

// statusText renders the monitor summary plus an "updated at" line, which
// also guarantees that consecutive refreshes produce different texts (Telegram
// refuses to edit a message into identical content).
func (b *Bot) statusText(c *call, inv *domain.Inverter, st *domain.InverterState, note string) string {
	text := monitor.FormatStatus(b.tr, c.lang, inv, st)
	if note != "" {
		text += "\n" + note
	}
	now := b.now().In(c.user.Location())
	return text + "\n" + b.t(c.lang, "bot.status.updated_at", map[string]any{"Time": now.Format("15:04:05")})
}

// statusKeyboard is the Refresh / Settings row under a status message.
func (b *Bot) statusKeyboard(lang domain.Language, inverterID int64) *models.InlineKeyboardMarkup {
	id := strconv.FormatInt(inverterID, 10)
	return keyboard(row(
		btn(b.t(lang, "bot.status.btn_refresh"), domain.CBInverterStatus+id),
		btn(b.t(lang, "bot.status.btn_settings"), cbInv+"menu:"+id),
	))
}

// alertHead returns the trigger line of an alert notification when the
// pressed button belongs to one, "" otherwise. The monitor sends an alert as
// a single line with the Status button (monitor/notify.go); refreshing it in
// place turns it into "<alert line>\n\n<status summary>", the shape alerts
// of earlier versions had from the start. Either way the line that says what
// happened must survive the refresh. A /status card starts with the status
// title and the inverter submenu spans several lines without a blank one, so
// neither matches. For the two-part shape the title is compared in the
// user's current language: an alert sent in a language changed since is
// refreshed without its head.
func (b *Bot) alertHead(c *call, inv *domain.Inverter) string {
	text := strings.TrimSpace(c.in.cbText)
	title, _, _ := strings.Cut(monitor.FormatStatus(b.tr, c.lang, inv, nil), "\n")
	if text == "" || title == "" {
		return ""
	}
	head, rest, ok := strings.Cut(text, "\n\n")
	if !ok {
		if strings.Contains(text, "\n") || strings.HasPrefix(text, title) {
			return ""
		}
		return text
	}
	if strings.TrimSpace(head) == "" || !strings.HasPrefix(rest, title) {
		return ""
	}
	return head
}

// cbInverterStatus handles "inv:status:<id>": it forces a fresh read through
// the monitor and edits the message with the new summary (keeping the
// trigger line when the message is an alert). A disabled or unknown
// inverter (monitor reports ErrNotFound) shows the stored state.
func (b *Bot) cbInverterStatus(ctx context.Context, c *call, arg string) {
	id, err := strconv.ParseInt(arg, 10, 64)
	if err != nil {
		b.answer(ctx, c, b.t(c.lang, "core.invalid_choice"), false)
		return
	}
	inv, err := b.deps.Inverters.Get(ctx, c.user.ID, id)
	if err != nil {
		b.answer(ctx, c, b.errorMessage(c.lang, err), true)
		return
	}
	// Answer right away: the read below may take up to refreshTimeout and an
	// unanswered callback keeps the client's spinner running.
	b.answer(ctx, c, "", false)
	b.typing(ctx, c.chatID)
	rctx, cancel := context.WithTimeout(ctx, refreshTimeout)
	_, rerr := b.deps.Monitor.Refresh(rctx, id)
	cancel()
	note := ""
	if rerr != nil && !errors.Is(rerr, domain.ErrNotFound) {
		b.log.Debug("telegram: inverter refresh failed", "inverter", id, "err", rerr)
		note = b.t(c.lang, "bot.status.refresh_failed", map[string]any{"Error": b.errorMessage(c.lang, rerr)})
	}
	st, _ := b.deps.Monitor.State(id)
	text := b.statusText(c, inv, st, note)
	if head := b.alertHead(c, inv); head != "" {
		text = head + "\n\n" + text
	}
	b.edit(ctx, c, text, b.statusKeyboard(c.lang, id))
}
