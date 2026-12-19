package telegram

import (
	"context"
	"slices"
	"strings"

	"github.com/go-telegram/bot/models"

	"github.com/Octanium91/home-bot-go/internal/domain"
)

// keyboards.go holds the inline / reply keyboard builders shared by every
// handler: option rows, toggle rows, the currency and language pickers,
// yes/no and back/cancel rows and the reply-keyboard main menu. The
// low-level btn / keyboard / keyboardFrom helpers live in bot.go.

// Toggle markers shown in front of on/off labels.
const (
	markOn = "✅"
	// journalMark marks the alerts a solar station journals only.
	journalMark = "📓"
	// markPart marks a group of switches some of which are on.
	markPart = "🔸"
	// markOff is a box, not ❌: a cross reads as an error or a deletion.
	markOff = "⬜"
)

// row builds one keyboard row.
func row(buttons ...models.InlineKeyboardButton) []models.InlineKeyboardButton {
	return buttons
}

// singleRows puts every button on its own row.
func singleRows(buttons ...models.InlineKeyboardButton) [][]models.InlineKeyboardButton {
	rows := make([][]models.InlineKeyboardButton, 0, len(buttons))
	for _, bt := range buttons {
		rows = append(rows, row(bt))
	}
	return rows
}

// onOff returns the marker for a toggle state.
func onOff(on bool) string {
	if on {
		return markOn
	}
	return markOff
}

// toggleButton renders "✅ label" / "⬜ label" with the given callback data.
func toggleButton(on bool, label, data string) models.InlineKeyboardButton {
	return btn(onOff(on)+" "+label, data)
}

// cancelRow is a single "Cancel" button.
func (b *Bot) cancelRow(lang domain.Language, data string) []models.InlineKeyboardButton {
	return row(btn(b.t(lang, "core.cancel"), data))
}

// backRow is a single "Back" button.
func (b *Bot) backRow(lang domain.Language, data string) []models.InlineKeyboardButton {
	return row(btn(b.t(lang, "core.back"), data))
}

// yesNoKeyboard renders a confirmation with "Yes" / "No" buttons.
func (b *Bot) yesNoKeyboard(lang domain.Language, yesData, noData string) *models.InlineKeyboardMarkup {
	return keyboard(row(
		btn(b.t(lang, "core.yes"), yesData),
		btn(b.t(lang, "core.no"), noData),
	))
}

// currencyKeyboard lists domain.Currencies; the callback data is prefix +
// currency code.
func (b *Bot) currencyKeyboard(lang domain.Language, prefix string) *models.InlineKeyboardMarkup {
	r := make([]models.InlineKeyboardButton, 0, len(domain.Currencies))
	for _, cur := range domain.Currencies {
		r = append(r, btn(b.t(lang, "currency."+string(cur)), prefix+string(cur)))
	}
	return keyboard(r)
}

// protocolKeyboard offers the supported inverter protocols by the way the
// inverter is connected (a Wi-Fi module speaks Solarman, a LAN cable
// Modbus); the callback data is prefix + protocol.
func (b *Bot) protocolKeyboard(lang domain.Language, prefix string, extra ...[]models.InlineKeyboardButton) *models.InlineKeyboardMarkup {
	rows := [][]models.InlineKeyboardButton{
		row(btn(b.t(lang, "bot.inv.btn_proto_wifi"), prefix+string(domain.ProtocolSolarmanV5))),
		row(btn(b.t(lang, "bot.inv.btn_proto_lan"), prefix+string(domain.ProtocolModbusTCP))),
	}
	rows = append(rows, extra...)
	return keyboard(rows...)
}

// alertsKeyboard renders one toggle row per domain.AllEvents entry (label
// from the shared "event.<type>" ids, journalMark after those a solar
// station journals only when solar) followed by a final button. The
// callback data of a toggle is prefix + event type; the final button carries
// doneData. It is used by the wizard ("onb:alert:") and by the per-inverter
// settings ("inv:alert:<id>:").
func (b *Bot) alertsKeyboard(lang domain.Language, alerts map[domain.EventType]bool, solar bool, prefix, doneText, doneData string) *models.InlineKeyboardMarkup {
	rows := make([][]models.InlineKeyboardButton, 0, len(domain.AllEvents)+1)
	for _, e := range domain.AllEvents {
		on, ok := alerts[e]
		if !ok {
			on = e.OnByDefault() // a missing row: the default (domain.DefaultAlertSettings)
		}
		label := b.t(lang, "event."+string(e))
		if solar && slices.Contains(domain.SolarRoutine, e) {
			label += " " + journalMark
		}
		rows = append(rows, row(toggleButton(on, label, prefix+string(e))))
	}
	rows = append(rows, row(btn(doneText, doneData)))
	return keyboard(rows...)
}

// --- reply keyboard main menu ------------------------------------------------

// menuEntry maps a main-menu label ("bot.menu.<key>") to the command it
// triggers. The order is the layout order of the keyboard; a wide entry
// takes a row of its own, the others go two per row.
type menuEntry struct {
	key  string
	cmd  string
	wide bool
}

// menuEntries is the main menu: the sections of the bot, not its actions.
// The home comes first, on the whole width; the owner's and a helper's
// menu is
//
//	[🏠 Home]
//	[📝 Lists]    [💸 Bills]
//	[⚙️ Settings] [❓ Help]
//
// and every role sees the entries its commands allow (a viewer: the home,
// the lists, the settings and the help). What a section holds is on its
// screen: recording a payment, the readings and the reports in 💸 Bills
// (hub.go), the people in ⚙️ Settings.
var menuEntries = []menuEntry{
	{key: "status", cmd: cmdStatus, wide: true},
	{key: "lists", cmd: cmdLists},
	{key: "bills", cmd: cmdBills},
	{key: "settings", cmd: cmdSettings},
	{key: "help", cmd: cmdHelp},
}

// legacyMenuLabels are the labels of earlier builds that keyboards kept by
// Telegram may still send (menu_refresh.go sends the new ones): they still
// work. The last four rows are the buttons the menu had before 💸 Bills.
var legacyMenuLabels = map[string]string{
	"⚡ status": cmdStatus, "⚡ стан": cmdStatus, "⚡ состояние": cmdStatus,
	"💸 pay": cmdPay, "💸 оплата": cmdPay,
	"🔢 meters": cmdMeters, "🔢 лічильники": cmdMeters, "🔢 счётчики": cmdMeters,
	"ℹ️ about": cmdAbout, "ℹ️ про бота": cmdAbout, "ℹ️ о боте": cmdAbout,
	"💸 record payment": cmdPay, "💸 записати оплату": cmdPay, "💸 записать оплату": cmdPay,
	"🔢 readings": cmdMeters, "🔢 показники": cmdMeters, "🔢 показания": cmdMeters,
	"📊 reports": cmdReport, "📊 звіти": cmdReport, "📊 отчёты": cmdReport,
	"👥 people": cmdUsers, "👥 люди": cmdUsers,
}

// mainMenu builds the persistent reply keyboard of role with localized
// labels: the entries whose commands the role may use, with a hint in the
// input field (a question, where the home homeID has the assistant on).
func (b *Bot) mainMenu(ctx context.Context, homeID int64, lang domain.Language, role domain.Role) *models.ReplyKeyboardMarkup {
	var rows [][]models.KeyboardButton
	var cur []models.KeyboardButton
	flush := func() {
		if len(cur) > 0 {
			rows = append(rows, cur)
			cur = nil
		}
	}
	for _, e := range menuEntries {
		if !allows(role, commandPerms[e.cmd]) {
			continue
		}
		label := models.KeyboardButton{Text: b.t(lang, "bot.menu."+e.key)}
		if e.wide {
			flush()
			rows = append(rows, []models.KeyboardButton{label})
			continue
		}
		cur = append(cur, label)
		if len(cur) == 2 {
			flush()
		}
	}
	flush()
	placeholder := "bot.menu.placeholder_view"
	if role.Records() {
		placeholder = "bot.menu.placeholder"
	}
	if b.assistantOn(ctx, homeID) {
		placeholder += "_ask"
	}
	return &models.ReplyKeyboardMarkup{
		Keyboard:              rows,
		ResizeKeyboard:        true,
		IsPersistent:          true,
		InputFieldPlaceholder: b.t(lang, placeholder),
	}
}

// assistantOn reports whether the home has the assistant switched on and
// set up: its people can just ask.
func (b *Bot) assistantOn(ctx context.Context, homeID int64) bool {
	if b.deps.Assistant == nil || homeID == 0 {
		return false
	}
	s, err := b.deps.Home.Settings(ctx, homeID)
	if err != nil {
		return false
	}
	_, ok := b.assistantModel(s)
	return ok
}

// menuCommand maps the text of a pressed main-menu button (in any supported
// language, an earlier build's label too) to its command. ok is false for
// ordinary text.
func (b *Bot) menuCommand(text string) (cmd string, ok bool) {
	text = strings.TrimSpace(text)
	if text == "" {
		return "", false
	}
	for _, lang := range domain.Languages {
		for _, e := range menuEntries {
			if strings.EqualFold(text, b.t(lang, "bot.menu."+e.key)) {
				return e.cmd, true
			}
		}
	}
	cmd, ok = legacyMenuLabels[strings.ToLower(text)]
	return cmd, ok
}

// menuLabel is the label of the menu entry of cmd ("" when the menu has
// none).
func (b *Bot) menuLabel(lang domain.Language, cmd string) string {
	for _, e := range menuEntries {
		if e.cmd == cmd {
			return b.t(lang, "bot.menu."+e.key)
		}
	}
	return ""
}

// removeKeyboard hides the reply keyboard (used after /reset).
func removeKeyboard() *models.ReplyKeyboardRemove {
	return &models.ReplyKeyboardRemove{RemoveKeyboard: true}
}
