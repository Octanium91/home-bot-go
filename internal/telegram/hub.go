package telegram

import (
	"context"
	"strings"
	"time"

	"github.com/go-telegram/bot/models"

	"github.com/Octanium91/home-bot-go/internal/domain"
)

// hub.go is 💸 Bills (/bills and the menu button, "bills:" callbacks): the
// section of whoever records the money. Its screen says what is due (the
// rent, the utilities, the meter readings: the lines of the home status)
// and opens what the section holds: recording a payment (/pay), the
// readings (/meters), a receipt to upload and the reports (/report). The
// first screens of /pay and /report go back to it.

// cbBills prefixes the buttons of the section: bills:menu | bills:close.
const cbBills = "bills:"

// cmdBills handles /bills and the 💸 menu button.
func (b *Bot) cmdBills(ctx context.Context, c *call) {
	text, kb, err := b.billsHub(ctx, c)
	if err != nil {
		b.reportError(ctx, c, err)
		return
	}
	b.reply(ctx, c, text, kb)
}

// cbBillsHub handles "bills:<arg>".
func (b *Bot) cbBillsHub(ctx context.Context, c *call, arg string) {
	switch arg {
	case "", "menu":
		text, kb, err := b.billsHub(ctx, c)
		if err != nil {
			b.reportError(ctx, c, err)
			return
		}
		b.answer(ctx, c, "", false)
		b.edit(ctx, c, text, kb)
	case "close":
		b.answer(ctx, c, "", false)
		b.dropKeyboard(ctx, c)
	default:
		b.answer(ctx, c, b.t(c.lang, "core.invalid_choice"), false)
	}
}

// billsHub renders the section: what is due, then its buttons.
func (b *Bot) billsHub(ctx context.Context, c *call) (string, *models.InlineKeyboardMarkup, error) {
	lang, now := c.lang, b.now()
	settings, err := b.deps.Home.Settings(ctx, c.home.ID)
	if err != nil {
		return "", nil, err
	}
	lines := []string{b.t(lang, "finance.hub_title")}
	due, err := b.moneyLines(ctx, c, settings, now)
	if err != nil {
		return "", nil, err
	}
	if len(due) > 0 {
		lines = append(append(lines, ""), due...)
	}
	lines = append(lines, "", b.t(lang, "finance.hub_photo"))
	rows := [][]models.InlineKeyboardButton{
		row(btn(b.t(lang, "finance.hub_btn_pay"), cbPay+"menu"),
			btn(b.t(lang, "finance.hub_btn_meters"), cbMtr+"start:"+b.currentPeriod(c).String())),
	}
	if b.deps.Photos != nil {
		rows = append(rows, row(btn(b.t(lang, "finance.btn_upload_receipt"), cbPay+"receipt")))
	}
	rows = append(rows,
		row(btn(b.t(lang, "finance.hub_btn_reports"), cbReport+"menu")),
		row(btn(b.t(lang, "bot.settings.btn_close"), cbBills+"close")))
	return strings.Join(lines, "\n"), keyboard(rows...), nil
}

// moneyLines are the lines of what is due, for those who see the money:
// the rent (a rented home only), the utilities paid for the previous month
// (unless switched off) and the meter readings of the period that matters
// now (a home with meters). The home status and 💸 Bills show them.
func (b *Bot) moneyLines(ctx context.Context, c *call, settings *domain.HomeSettings, now time.Time) ([]string, error) {
	if !c.may(permRecord) {
		return nil, nil
	}
	var out []string
	if settings.TracksRent() {
		rent, err := b.homeRent(ctx, c, settings, now)
		if err != nil {
			return nil, err
		}
		out = append(out, b.rentLine(c.lang, rent))
	}
	if settings.UtilitiesEnabled {
		line, err := b.utilitiesLine(ctx, c, settings, now)
		if err != nil {
			return nil, err
		}
		out = append(out, line)
	}
	if len(settings.Meters) > 0 {
		meters, err := b.deps.Meters.Upcoming(ctx, c.home, settings, now)
		if err != nil {
			return nil, err
		}
		out = append(out, b.metersLine(c.lang, meters))
	}
	return out, nil
}
