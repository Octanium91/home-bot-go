package telegram

import (
	"context"
	"strconv"
	"strings"

	"github.com/go-telegram/bot/models"

	"github.com/Octanium91/home-bot-go/internal/domain"
)

// settings_receipts.go is the list of the PDF receipt layouts the home has
// learned (documents.go), under /settings → 🤖 AI → 📷 Photos ("set:ocr:tpl"): what
// each is told by (its labels), who described it and how often it read a
// file since; a layout can be forgotten ("set:ocr:tpldel:<id>"), and is
// learned anew from the next file that has it.

// receiptTemplates lists the templates of the home (nil without the store).
func (b *Bot) receiptTemplates(ctx context.Context, homeID int64) []*domain.ReceiptTemplate {
	if b.deps.Repos.Receipts == nil {
		return nil
	}
	rows, err := b.deps.Repos.Receipts.Templates(ctx, homeID)
	if err != nil {
		b.log.Warn("telegram: list the receipt templates", "user", homeID, "err", err)
	}
	return rows
}

// templatesMenu lists the learned layouts, a button each.
func (b *Bot) templatesMenu(ctx context.Context, c *call) (string, *models.InlineKeyboardMarkup) {
	lang := c.lang
	rows := b.receiptTemplates(ctx, c.home.ID)
	lines := []string{b.t(lang, "bot.settings.ocr.tpl_title")}
	var kb [][]models.InlineKeyboardButton
	if len(rows) == 0 {
		lines = append(lines, "", b.t(lang, "bot.settings.ocr.tpl_none"))
	}
	for _, row0 := range rows {
		lines = append(lines, b.templateLine(c, row0))
		kb = append(kb, row(btn("📄 "+truncateRunes(row0.Name, 40), cbSet+"ocr:tpl:"+strconv.FormatInt(row0.ID, 10))))
	}
	return strings.Join(lines, "\n"), keyboard(append(kb, b.backRow(lang, cbSet+"ocr"))...)
}

// templateLine sums a template up: when it was learned and how it served.
func (b *Bot) templateLine(c *call, t *domain.ReceiptTemplate) string {
	loc := c.home.Location()
	data := map[string]any{"Name": t.Name, "Learned": b.shortDate(c.lang, t.CreatedAt.In(loc)), "Count": t.Hits}
	if t.Hits == 0 || t.LastUsedAt.IsZero() {
		return b.t(c.lang, "bot.settings.ocr.tpl_line_new", data)
	}
	data["Last"] = b.shortDate(c.lang, t.LastUsedAt.In(loc))
	return b.n(c.lang, "bot.settings.ocr.tpl_line", t.Hits, data)
}

// templateCard shows one layout: its labels, in order, and who described
// it; ok is false when the home has no such layout.
func (b *Bot) templateCard(ctx context.Context, c *call, id int64) (text string, kb *models.InlineKeyboardMarkup, ok bool) {
	lang := c.lang
	for _, t := range b.receiptTemplates(ctx, c.home.ID) {
		if t.ID != id {
			continue
		}
		labels := b.t(lang, "bot.settings.ocr.tpl_broken")
		if tpl, ok := templateOf(t); ok {
			labels = truncateRunes(strings.Join(tpl.Labels, " · "), 2500)
		}
		text := b.templateLine(c, t) + "\n" + b.t(lang, "bot.settings.ocr.tpl_card", map[string]any{"Model": t.Model, "Labels": labels})
		sid := strconv.FormatInt(t.ID, 10)
		return text, keyboard(
			row(btn(b.t(lang, "bot.settings.ocr.btn_tpl_delete"), cbSet+"ocr:tpldel:"+sid)),
			b.backRow(lang, cbSet+"ocr:tpl"),
		), true
	}
	return "", nil, false
}

// cbReceiptTemplates handles "set:ocr:tpl[:<id>]" and "set:ocr:tpldel:<id>";
// it reports false for anything else.
func (b *Bot) cbReceiptTemplates(ctx context.Context, c *call, arg string) bool {
	action, rest, _ := strings.Cut(arg, ":")
	if action != "tpl" && action != "tpldel" {
		return false
	}
	list := func() {
		text, kb := b.templatesMenu(ctx, c)
		b.edit(ctx, c, text, kb)
	}
	if action == "tpl" && rest == "" {
		b.answer(ctx, c, "", false)
		list()
		return true
	}
	id, err := strconv.ParseInt(rest, 10, 64)
	if err != nil || b.deps.Repos.Receipts == nil {
		b.answer(ctx, c, b.t(c.lang, "core.invalid_choice"), false)
		return true
	}
	if action == "tpl" {
		text, kb, ok := b.templateCard(ctx, c, id)
		if !ok {
			b.answer(ctx, c, b.t(c.lang, "bot.settings.ocr.tpl_gone"), false)
			list()
			return true
		}
		b.answer(ctx, c, "", false)
		b.edit(ctx, c, text, kb)
		return true
	}
	name := ""
	for _, t := range b.receiptTemplates(ctx, c.home.ID) {
		if t.ID == id {
			name = t.Name
		}
	}
	switch err := b.deps.Repos.Receipts.DeleteTemplate(ctx, c.home.ID, id); {
	case err == nil:
		b.log.Info("telegram: receipt template deleted", "user", c.home.ID, "template", id)
		b.journalTemplate(ctx, c.home.ID, domain.EntryReceiptTemplateDeleted, map[string]any{"template_id": id, "template": name, "by": c.actor.ID})
		b.answer(ctx, c, b.t(c.lang, "bot.settings.ocr.tpl_deleted"), false)
	default:
		b.answer(ctx, c, b.t(c.lang, "bot.settings.ocr.tpl_gone"), false)
	}
	list()
	return true
}
