package telegram

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/go-telegram/bot/models"

	"github.com/Octanium91/home-bot-go/internal/domain"
	"github.com/Octanium91/home-bot-go/internal/fsm"
	"github.com/Octanium91/home-bot-go/internal/service"
)

// lists.go is 📝 Lists (/lists, "lst:" callbacks): the home's plans and
// notes, a plan with its day and maybe its time ("Guests 20.12 18:00"), and
// the shopping list, ticked when bought. Everybody of the home uses them;
// an item is the home's unless added as one's own (👤). The digests tell
// them (internal/scheduler/digest.go).

const (
	// cbLists prefixes the buttons of the lists:
	//   lst:home | lst:plans | lst:shop
	//   lst:add:<plan|shop>:<home|own>
	//   lst:p:<id> (a plan's card) | lst:t:<id> (tick an entry)
	//   lst:e:<id> | lst:w:<id> (edit the text / the day)
	//   lst:s:<id> (home's <-> own) | lst:d:<id> (delete) | lst:u:<token> (undo)
	//   lst:clear (the bought entries go)
	cbLists = "lst:"
	// maxListButtons bounds the items of a screen.
	maxListButtons = 25
	// undoFor is how long a deleted item can be brought back.
	undoFor = time.Hour
)

// The dialogue states of the lists.
const (
	stListAddPlan  fsm.State = "list_add_plan"
	stListAddShop  fsm.State = "list_add_shop"
	stListEditText fsm.State = "list_edit_text"
	stListEditWhen fsm.State = "list_edit_when"
)

// undoBox keeps the items deleted lately, to bring one back.
type undoBox struct {
	mu    sync.Mutex
	items map[string]undoEntry
	next  int
}

type undoEntry struct {
	item *domain.HomeItem
	at   time.Time
}

// put keeps a deleted item and returns its token.
func (u *undoBox) put(i *domain.HomeItem, now time.Time) string {
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.items == nil {
		u.items = map[string]undoEntry{}
	}
	for k, e := range u.items {
		if now.Sub(e.at) > undoFor {
			delete(u.items, k)
		}
	}
	u.next++
	token := strconv.Itoa(u.next)
	u.items[token] = undoEntry{item: i, at: now}
	return token
}

// take returns and forgets a kept item of the home.
func (u *undoBox) take(token string, homeID int64, now time.Time) (*domain.HomeItem, bool) {
	u.mu.Lock()
	defer u.mu.Unlock()
	e, ok := u.items[token]
	if !ok || e.item.HomeID != homeID || now.Sub(e.at) > undoFor {
		return nil, false
	}
	delete(u.items, token)
	return e.item, true
}

// cmdLists handles /lists and the 📝 button.
func (b *Bot) cmdLists(ctx context.Context, c *call) {
	if b.deps.Items == nil {
		b.replyMenu(ctx, c, b.t(c.lang, "bot.unknown_command"))
		return
	}
	text, kb := b.listsHome(ctx, c)
	b.reply(ctx, c, text, kb)
}

// listsHome is the first screen: the two lists with their counts.
func (b *Bot) listsHome(ctx context.Context, c *call) (string, *models.InlineKeyboardMarkup) {
	lang := c.lang
	today := b.deps.Items.Today(c.home)
	plans, _ := b.deps.Items.Plans(ctx, c.home, c.actor, today, time.Time{}, true)
	shop, _ := b.deps.Items.Shopping(ctx, c.home, c.actor, false)
	return b.t(lang, "lists.title"), keyboard(
		row(btn(b.t(lang, "lists.btn_plans", map[string]any{"Count": len(plans)}), cbLists+"plans")),
		row(btn(b.t(lang, "lists.btn_shop", map[string]any{"Count": len(shop)}), cbLists+"shop")),
	)
}

// whenText renders the day and the time of a plan ("Sat 20.12 18:00",
// "today 18:00", "tomorrow").
func (b *Bot) whenText(lang domain.Language, i *domain.HomeItem, today time.Time) string {
	if !i.HasDate() {
		return ""
	}
	var day string
	switch int(i.Date.Sub(today).Hours() / 24) {
	case 0:
		day = b.t(lang, "lists.today")
	case 1:
		day = b.t(lang, "lists.tomorrow")
	default:
		day = b.t(lang, "lists.wd_"+strconv.Itoa(int(i.Date.Weekday()))) + " " + i.Date.Format("02.01")
		if i.Date.Year() != today.Year() {
			day = i.Date.Format("02.01.2006")
		}
	}
	if i.HasTime() {
		day += fmt.Sprintf(" %02d:%02d", i.Time/60, i.Time%60)
	}
	return day
}

// ownMark marks a person's own item.
func ownMark(i *domain.HomeItem) string {
	if i.Shared() {
		return ""
	}
	return "👤 "
}

// plansScreen lists the plans from today on and the notes.
func (b *Bot) plansScreen(ctx context.Context, c *call) (string, *models.InlineKeyboardMarkup) {
	lang := c.lang
	today := b.deps.Items.Today(c.home)
	items, err := b.deps.Items.Plans(ctx, c.home, c.actor, today, time.Time{}, true)
	if err != nil {
		return b.t(lang, "core.error_generic"), nil
	}
	text := b.t(lang, "lists.plans_title")
	if len(items) == 0 {
		text += "\n\n" + b.t(lang, "lists.plans_empty")
	}
	var rows [][]models.InlineKeyboardButton
	for n, i := range items {
		if n == maxListButtons {
			break
		}
		label := ownMark(i) + i.Text
		if w := b.whenText(lang, i, today); w != "" {
			label = ownMark(i) + w + " · " + i.Text
		}
		rows = append(rows, row(btn(label, cbLists+"p:"+strconv.FormatInt(i.ID, 10))))
	}
	rows = append(rows,
		row(btn(b.t(lang, "lists.btn_add_home"), cbLists+"add:plan:home"), btn(b.t(lang, "lists.btn_add_own"), cbLists+"add:plan:own")),
		b.backRow(lang, cbLists+"home"))
	return text, keyboard(rows...)
}

// shopScreen lists the shopping list, the bought entries ticked.
func (b *Bot) shopScreen(ctx context.Context, c *call) (string, *models.InlineKeyboardMarkup) {
	lang := c.lang
	items, err := b.deps.Items.Shopping(ctx, c.home, c.actor, true)
	if err != nil {
		return b.t(lang, "core.error_generic"), nil
	}
	text := b.t(lang, "lists.shop_title")
	if len(items) == 0 {
		text += "\n\n" + b.t(lang, "lists.shop_empty")
	}
	var rows [][]models.InlineKeyboardButton
	bought := 0
	for n, i := range items {
		if n == maxListButtons {
			break
		}
		box := "⬜ "
		if i.Done {
			box, bought = "✅ ", bought+1
		}
		rows = append(rows, row(btn(box+ownMark(i)+i.Text, cbLists+"t:"+strconv.FormatInt(i.ID, 10))))
	}
	rows = append(rows, row(btn(b.t(lang, "lists.btn_add_home"), cbLists+"add:shop:home"), btn(b.t(lang, "lists.btn_add_own"), cbLists+"add:shop:own")))
	if bought > 0 {
		rows = append(rows, row(btn(b.t(lang, "lists.btn_clear", map[string]any{"Count": bought}), cbLists+"clear")))
	}
	rows = append(rows, b.backRow(lang, cbLists+"home"))
	return text, keyboard(rows...)
}

// itemCard shows one plan with what can be done to it.
func (b *Bot) itemCard(ctx context.Context, c *call, i *domain.HomeItem) (string, *models.InlineKeyboardMarkup) {
	lang := c.lang
	id := strconv.FormatInt(i.ID, 10)
	when := b.whenText(lang, i, b.deps.Items.Today(c.home))
	if when == "" {
		when = b.t(lang, "lists.no_date")
	}
	whose := b.t(lang, "lists.whose_home")
	if !i.Shared() {
		whose = b.t(lang, "lists.whose_own")
	}
	author := ""
	if i.CreatedBy != 0 {
		if u, err := b.deps.Repos.Users.GetByID(ctx, i.CreatedBy); err == nil && u.Name != "" {
			author = b.t(lang, "lists.author", map[string]any{"Name": u.Name})
		}
	}
	text := b.t(lang, "lists.card", map[string]any{"Text": i.Text, "When": when, "Whose": whose, "Author": author})
	share := b.t(lang, "lists.btn_make_own")
	if !i.Shared() {
		share = b.t(lang, "lists.btn_make_home")
	}
	return text, keyboard(
		row(btn(b.t(lang, "lists.btn_edit"), cbLists+"e:"+id), btn(b.t(lang, "lists.btn_when"), cbLists+"w:"+id)),
		row(btn(share, cbLists+"s:"+id), btn(b.t(lang, "lists.btn_delete"), cbLists+"d:"+id)),
		b.backRow(lang, cbLists+"plans"),
	)
}

// cbList handles "lst:<arg>".
func (b *Bot) cbList(ctx context.Context, c *call, arg string) {
	lang := c.lang
	if b.deps.Items == nil {
		b.answer(ctx, c, b.t(lang, "core.invalid_choice"), false)
		return
	}
	show := func(toast, text string, kb *models.InlineKeyboardMarkup) {
		b.answer(ctx, c, toast, false)
		b.edit(ctx, c, text, kb)
	}
	parts := strings.Split(arg, ":")
	id, _ := strconv.ParseInt(part(parts, 1), 10, 64)
	gone := func(err error) bool {
		if err == nil {
			return false
		}
		if service.IsNotFound(err) {
			text, kb := b.listsHome(ctx, c)
			show(b.t(lang, "lists.gone"), text, kb)
			return true
		}
		b.reportError(ctx, c, err)
		return true
	}
	switch parts[0] {
	case "home":
		text, kb := b.listsHome(ctx, c)
		show("", text, kb)
	case "plans":
		text, kb := b.plansScreen(ctx, c)
		show("", text, kb)
	case "shop":
		text, kb := b.shopScreen(ctx, c)
		show("", text, kb)
	case "add":
		state, own := stListAddPlan, part(parts, 2) == "own"
		if part(parts, 1) == "shop" {
			state = stListAddShop
		}
		b.answer(ctx, c, "", false)
		b.startInput(ctx, c, state, map[string]any{"own": own})
	case "p":
		i, err := b.deps.Items.Get(ctx, c.home, c.actor, id)
		if gone(err) {
			return
		}
		text, kb := b.itemCard(ctx, c, i)
		show("", text, kb)
	case "t":
		if _, err := b.deps.Items.Toggle(ctx, c.home, c.actor, id); gone(err) {
			return
		}
		text, kb := b.shopScreen(ctx, c)
		show("", text, kb)
	case "s":
		i, err := b.deps.Items.Get(ctx, c.home, c.actor, id)
		if gone(err) {
			return
		}
		if i, err = b.deps.Items.SetShared(ctx, c.home, c.actor, id, !i.Shared()); gone(err) {
			return
		}
		text, kb := b.itemCard(ctx, c, i)
		show(b.t(lang, "bot.settings.saved"), text, kb)
	case "e", "w":
		if _, err := b.deps.Items.Get(ctx, c.home, c.actor, id); gone(err) {
			return
		}
		state := stListEditText
		if parts[0] == "w" {
			state = stListEditWhen
		}
		b.answer(ctx, c, "", false)
		b.startInput(ctx, c, state, map[string]any{"id": float64(id)})
	case "d":
		i, err := b.deps.Items.Delete(ctx, c.home, c.actor, id)
		if gone(err) {
			return
		}
		token := b.undo.put(i, b.now())
		back := "plans"
		if i.Kind == domain.ItemShopping {
			back = "shop"
		}
		show("", b.t(lang, "lists.deleted", map[string]any{"Text": i.Text}), keyboard(
			row(btn(b.t(lang, "lists.btn_undo"), cbLists+"u:"+token)), b.backRow(lang, cbLists+back)))
	case "u":
		i, ok := b.undo.take(part(parts, 1), c.home.ID, b.now())
		if !ok {
			text, kb := b.listsHome(ctx, c)
			show(b.t(lang, "lists.undo_late"), text, kb)
			return
		}
		if err := b.deps.Items.Restore(ctx, i); err != nil {
			b.reportError(ctx, c, err)
			return
		}
		if i.Kind == domain.ItemShopping {
			text, kb := b.shopScreen(ctx, c)
			show(b.t(lang, "lists.restored"), text, kb)
			return
		}
		text, kb := b.itemCard(ctx, c, i)
		show(b.t(lang, "lists.restored"), text, kb)
	case "clear":
		n, err := b.deps.Items.ClearBought(ctx, c.home, c.actor)
		if err != nil {
			b.reportError(ctx, c, err)
			return
		}
		text, kb := b.shopScreen(ctx, c)
		show(b.t(lang, "lists.cleared", map[string]any{"Count": n}), text, kb)
	default:
		b.answer(ctx, c, b.t(lang, "core.invalid_choice"), false)
	}
}

// sessionID reads the item id kept in a dialogue.
func sessionID(s *fsm.Session) int64 {
	if v, ok := s.Data["id"].(float64); ok {
		return int64(v)
	}
	return 0
}

// sessionOwn reads whether a dialogue adds one's own items.
func sessionOwn(s *fsm.Session) bool {
	own, _ := s.Data["own"].(bool)
	return own
}

// registerListStates registers the text inputs of the lists.
func (b *Bot) registerListStates() {
	prompt := func(id string) func(context.Context, *call, *fsm.Session) (string, *models.InlineKeyboardMarkup) {
		return func(_ context.Context, c *call, s *fsm.Session) (string, *models.InlineKeyboardMarkup) {
			text := b.t(c.lang, id)
			if sessionOwn(s) {
				text += "\n" + b.t(c.lang, "lists.prompt_own")
			}
			return text, keyboard(b.cancelRow(c.lang, cbLists+"home"))
		}
	}
	b.registerTextInput(stListAddPlan, textInput{
		prompt: prompt("lists.prompt_plan"),
		apply: func(ctx context.Context, c *call, s *fsm.Session, text string) error {
			i, err := b.deps.Items.Plan(ctx, c.home, c.actor, text, sessionOwn(s))
			if err == nil {
				s.Data["id"] = float64(i.ID)
			}
			return err
		},
		done: func(ctx context.Context, c *call, s *fsm.Session) {
			i, err := b.deps.Items.Get(ctx, c.home, c.actor, sessionID(s))
			if err != nil {
				b.reportError(ctx, c, err)
				return
			}
			text, kb := b.itemCard(ctx, c, i)
			b.reply(ctx, c, b.t(c.lang, "lists.added")+"\n\n"+text, kb)
		},
	})
	b.registerTextInput(stListAddShop, textInput{
		prompt: prompt("lists.prompt_shop"),
		apply: func(ctx context.Context, c *call, s *fsm.Session, text string) error {
			_, err := b.deps.Items.Shop(ctx, c.home, c.actor, text, sessionOwn(s))
			return err
		},
		done: func(ctx context.Context, c *call, _ *fsm.Session) {
			text, kb := b.shopScreen(ctx, c)
			b.reply(ctx, c, text, kb)
		},
	})
	edited := func(ctx context.Context, c *call, s *fsm.Session) {
		i, err := b.deps.Items.Get(ctx, c.home, c.actor, sessionID(s))
		if err != nil {
			b.reportError(ctx, c, err)
			return
		}
		text, kb := b.itemCard(ctx, c, i)
		b.reply(ctx, c, b.t(c.lang, "bot.settings.saved")+"\n\n"+text, kb)
	}
	b.registerTextInput(stListEditText, textInput{
		prompt: prompt("lists.prompt_edit"),
		apply: func(ctx context.Context, c *call, s *fsm.Session, text string) error {
			_, err := b.deps.Items.SetText(ctx, c.home, c.actor, sessionID(s), text)
			return err
		},
		done: edited,
	})
	b.registerTextInput(stListEditWhen, textInput{
		prompt: prompt("lists.prompt_when"),
		apply: func(ctx context.Context, c *call, s *fsm.Session, text string) error {
			_, err := b.deps.Items.SetWhen(ctx, c.home, c.actor, sessionID(s), text)
			return err
		},
		done: edited,
	})
}
