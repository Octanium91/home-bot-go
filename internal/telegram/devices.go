package telegram

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/go-telegram/bot/models"

	"github.com/Octanium91/home-bot-go/internal/devices"
	"github.com/Octanium91/home-bot-go/internal/domain"
	"github.com/Octanium91/home-bot-go/internal/fsm"
	"github.com/Octanium91/home-bot-go/internal/service"
)

// devices.go is 📡 Devices (/devices, "dev:" callbacks): the devices of the
// home talking over MQTT (internal/devices, docs/DEVICES.md). Everybody
// sees them and their states; an action is for the owner, and for helpers
// where the owner allows it; the owner adds and removes devices, gives
// them keys and sets the broker.

// DeviceHub is the channel of the devices (devices.Hub).
type DeviceHub interface {
	Broker() (configured bool, name string, connected bool)
	List(homeID int64, lang domain.Language) []devices.View
	Get(homeID, id int64) (devices.View, bool)
	Add(ctx context.Context, homeID int64, deviceID string, by int64) (devices.View, string, error)
	RenewKey(ctx context.Context, homeID, id int64) (string, error)
	Remove(ctx context.Context, homeID, id int64) error
	SetHelpers(ctx context.Context, homeID, id int64, actions []string) error
	Act(ctx context.Context, actor *domain.User, homeID, id int64, action string, params map[string]any) (devices.Result, error)
	Check(ctx context.Context, actor *domain.User, homeID, id int64) (devices.Result, time.Duration, error)
	// AddWiFi adds a Wi-Fi device, read first with its secret; SetSecret
	// gives one another secret; Seen takes the addresses a search found.
	AddWiFi(ctx context.Context, homeID int64, cfg devices.Config, secret string, by int64) (devices.View, error)
	SetSecret(ctx context.Context, homeID, id int64, secret string) error
	Seen(ctx context.Context, found []devices.Found)
}

// BrokerAdmin sets the broker of the devices (app.brokerAdmin): the one
// that comes with the bot, turned on and off from here, which keeps a login
// per device, or one of the owner's. A change takes effect on a restart.
type BrokerAdmin interface {
	// Bundled: the bundled broker is there; Active: the bot uses it.
	Bundled() bool
	Active() bool
	// Port is where devices reach the bundled broker on this machine.
	Port() string
	Enable(ctx context.Context) error
	Disable(ctx context.Context) error
	// SetOwn stores the address of the owner's broker ("" forgets it).
	SetOwn(ctx context.Context, address string) error
	// DevicePassword gives the device a new password in the bundled broker
	// ("" with another one); RemoveDevice drops its login.
	DevicePassword(ctx context.Context, deviceID string) (string, error)
	RemoveDevice(ctx context.Context, deviceID string) error
}

const (
	// cbDevices prefixes the buttons of the devices:
	//   dev:list | dev:c:<id> (a card; domain.CBDevice)
	//   dev:a:<id>:<action> (an action pressed) | dev:v:<token>:<value> (a value picked)
	//   dev:y:<token> (send) | dev:x:<token> (cancel)
	//   dev:m:<id> (manage) | dev:h:<id>:<action> (helpers may use it or not)
	//   dev:k:<id> | dev:ky:<id> (a new key) | dev:rm:<id> | dev:rmy:<id> (remove)
	//   dev:add | dev:broker | dev:on (the bundled broker) | dev:bset | dev:boff | dev:boffy
	cbDevices = "dev:"
	// devicesDoc is where the protocol is described.
	devicesDoc = "https://github.com/Octanium91/home-bot-go/blob/main/docs/DEVICES.md"
	// pendingFor is how long an action being filled in is kept.
	pendingFor = 10 * time.Minute
	// maxNumberButtons: a number param with this many values or fewer is
	// picked with buttons, else typed.
	maxNumberButtons = 12
)

// The dialogue states of the devices.
const (
	stDevAdd    fsm.State = "dev_add"
	stDevBroker fsm.State = "dev_broker"
	stDevParam  fsm.State = "dev_param"
)

// Validation reasons of the devices ("bot.validation.<reason>").
const (
	reasonDeviceID    = "device_id"
	reasonDeviceTaken = "device_taken"
	reasonBroker      = "broker"
	reasonDeviceParam = "device_param"
)

// pendingAction is an action whose params are being filled in.
type pendingAction struct {
	homeID, device, actor int64
	action                string
	params                map[string]any
	at                    time.Time
	// sched, when set, makes it a schedule (schedules.go): once the params
	// are in, it asks when instead of sending.
	sched *scheduleDraft
}

// pendingBox keeps the actions being filled in, by a random token (a
// stale button from before a restart must not match a new draft); each
// step keeps one alive another pendingFor.
type pendingBox struct {
	mu    sync.Mutex
	items map[string]*pendingAction
}

func (p *pendingBox) put(a *pendingAction) string {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.items == nil {
		p.items = map[string]*pendingAction{}
	}
	for k, x := range p.items {
		if a.at.Sub(x.at) > pendingFor {
			delete(p.items, k)
		}
	}
	var raw [6]byte
	_, _ = rand.Read(raw[:])
	token := hex.EncodeToString(raw[:])
	p.items[token] = a
	return token
}

func (p *pendingBox) get(token string, actor int64, now time.Time) (*pendingAction, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	a, ok := p.items[token]
	if !ok || a.actor != actor || now.Sub(a.at) > pendingFor {
		return nil, false
	}
	a.at = now
	return a, true
}

func (p *pendingBox) drop(token string) {
	p.mu.Lock()
	delete(p.items, token)
	p.mu.Unlock()
}

// cmdDevices handles /devices.
func (b *Bot) cmdDevices(ctx context.Context, c *call) {
	if b.deps.Devices == nil {
		b.replyMenu(ctx, c, b.t(c.lang, "bot.unknown_command"))
		return
	}
	text, kb := b.devicesScreen(ctx, c)
	b.reply(ctx, c, text, kb)
}

// deviceMark is the dot of a device: online, offline, not registered yet.
func deviceMark(v *devices.View) string {
	switch {
	case v.Manifest == nil:
		return "⏳"
	case v.Online:
		return "🟢"
	}
	return "⚪"
}

// devicesPerPage is how many devices one page of the list shows: Telegram
// refuses a keyboard of about a hundred buttons and more.
const devicesPerPage = 20

// devicePage is the page of the list that shows the device id (0: not in
// it).
func (b *Bot) devicePage(c *call, id int64) int {
	for i, v := range b.deps.Devices.List(c.home.ID, c.lang) {
		if v.ID == id {
			return i / devicesPerPage
		}
	}
	return 0
}

// devicesScreen lists the devices of the home, the first page.
func (b *Bot) devicesScreen(ctx context.Context, c *call) (string, *models.InlineKeyboardMarkup) {
	return b.devicesPage(ctx, c, 0)
}

// devicesPage lists the devices of the home, page by page.
func (b *Bot) devicesPage(ctx context.Context, c *call, page int) (string, *models.InlineKeyboardMarkup) {
	lang := c.lang
	hub := b.deps.Devices
	list := hub.List(c.home.ID, lang)
	pages := max(1, (len(list)+devicesPerPage-1)/devicesPerPage)
	page = min(max(page, 0), pages-1)
	lines := []string{b.t(lang, "devices.title")}
	owner := c.may(permConfigure)
	turnOn := false
	if owner {
		lines = append(lines, b.brokerLine(lang))
		configured, _, _ := hub.Broker()
		turnOn = !configured && b.deps.Broker != nil && b.deps.Broker.Bundled()
	}
	if len(list) == 0 {
		lines = append(lines, "", b.t(lang, "devices.empty"))
		if owner {
			lines = append(lines, b.t(lang, "devices.empty_owner", map[string]any{"Doc": devicesDoc}))
		}
	}
	var rows [][]models.InlineKeyboardButton
	for i := page * devicesPerPage; i < min(len(list), (page+1)*devicesPerPage); i++ {
		v := &list[i]
		rows = append(rows, row(btn(deviceMark(v)+" "+v.Name(lang), domain.CBDevice+strconv.FormatInt(v.ID, 10))))
	}
	if pages > 1 {
		online := 0
		for i := range list {
			if list[i].Online {
				online++
			}
		}
		lines = append(lines, b.t(lang, "devices.page", map[string]any{
			"Page": page + 1, "Pages": pages, "Count": len(list), "Online": online}))
		var nav []models.InlineKeyboardButton
		if page > 0 {
			nav = append(nav, btn("◀️ "+strconv.Itoa(page), cbDevices+"list:"+strconv.Itoa(page-1)))
		}
		if page < pages-1 {
			nav = append(nav, btn(strconv.Itoa(page+2)+" ▶️", cbDevices+"list:"+strconv.Itoa(page+1)))
		}
		rows = append(rows, nav)
	}
	if label := b.schedulesLine(ctx, c); label != "" {
		rows = append(rows, row(btn(label, cbSchedules+"l")))
	}
	if turnOn {
		rows = append(rows, row(btn(b.t(lang, "devices.btn_on"), cbDevices+"on")))
	}
	if owner {
		rows = append(rows, row(btn(b.t(lang, "devices.btn_add"), cbDevices+"add"), btn(b.t(lang, "devices.btn_broker"), cbDevices+"broker")))
	}
	// The devices are a part of the home: back to its status.
	rows = append(rows, b.backRow(lang, cbHomePrefix+"menu"))
	return strings.Join(lines, "\n"), keyboard(rows...)
}

// brokerLine tells the broker of the devices and whether the bot is
// connected to it.
func (b *Bot) brokerLine(lang domain.Language) string {
	configured, name, connected := b.deps.Devices.Broker()
	if b.deps.Broker != nil && b.deps.Broker.Active() {
		name = b.t(lang, "devices.broker_bundled")
	}
	switch {
	case !configured && b.deps.Broker != nil && b.deps.Broker.Bundled():
		return b.t(lang, "devices.broker_none_bundled")
	case !configured:
		return b.t(lang, "devices.broker_none")
	case connected:
		return b.t(lang, "devices.broker_on", map[string]any{"Broker": name})
	}
	return b.t(lang, "devices.broker_off", map[string]any{"Broker": name})
}

// formatNumber renders a number without a needless fraction.
func formatNumber(f float64) string { return devices.FormatNumber(f) }

// stateValue renders the value of a state.
func (b *Bot) stateValue(lang domain.Language, d *devices.StateDef, v any) string {
	switch x := v.(type) {
	case nil:
		return "—"
	case bool:
		if x {
			return b.t(lang, "devices.yes")
		}
		return b.t(lang, "devices.no")
	case float64:
		s := formatNumber(x)
		if d.Unit != "" {
			s += " " + devices.Clean(d.Unit, 12)
		}
		return s
	case string:
		if d.Type == devices.TypeEnum {
			return d.ValueIn(lang, x)
		}
		return x
	}
	return devices.Clean(fmt.Sprint(v), devices.MaxText)
}

// deviceCard shows a device: its states and the actions the person may
// use.
func (b *Bot) deviceCard(c *call, v *devices.View) (string, *models.InlineKeyboardMarkup) {
	lang := c.lang
	id := strconv.FormatInt(v.ID, 10)
	lines := []string{"📡 " + v.Name(lang)}
	switch {
	case v.Manifest == nil:
		lines = append(lines, b.t(lang, "devices.waiting", map[string]any{"ID": v.DeviceID}))
	case v.Online:
		lines = append(lines, b.t(lang, "devices.online", map[string]any{"Since": b.clock(lang, c.home.Location(), v.StatusAt)}))
	case v.StatusAt.IsZero():
		lines = append(lines, b.t(lang, "devices.offline_never"))
	default:
		lines = append(lines, b.t(lang, "devices.offline", map[string]any{"Since": b.clock(lang, c.home.Location(), v.StatusAt)}))
	}
	var rows [][]models.InlineKeyboardButton
	if v.WiFi() {
		lines = append(lines, b.wifiLine(lang, v))
	}
	if m := v.Manifest; m != nil {
		if about := strings.TrimSpace(strings.Join([]string{devices.Clean(m.Model, 40), fwText(m.FW)}, " ")); about != "" {
			lines = append(lines, about)
		}
		if len(m.States) > 0 {
			lines = append(lines, "")
			for i := range m.States {
				d := &m.States[i]
				lines = append(lines, d.TitleIn(lang)+": "+b.stateValue(lang, d, v.State[d.ID]))
			}
			if !v.StateAt.IsZero() {
				lines = append(lines, b.t(lang, "devices.updated", map[string]any{"At": b.clock(lang, c.home.Location(), v.StateAt)}))
			}
		}
		var actions []models.InlineKeyboardButton
		for i := range m.Actions {
			a := &m.Actions[i]
			if !v.MayUse(c.actor, a.ID) {
				continue
			}
			actions = append(actions, btn(a.TitleIn(lang), cbDevices+"a:"+id+":"+a.ID))
		}
		for i := 0; i < len(actions); i += 2 {
			rows = append(rows, actions[i:min(i+2, len(actions))])
		}
	}
	bottom := row(btn(b.t(lang, "devices.btn_refresh"), domain.CBDevice+id))
	if mayCheck(c.actor) {
		bottom = append(bottom, btn(b.t(lang, "devices.btn_check"), cbDevices+"t:"+id))
	}
	if c.may(permConfigure) {
		bottom = append(bottom, btn(b.t(lang, "devices.btn_manage"), cbDevices+"m:"+id))
	}
	rows = append(rows, bottom)
	if b.deps.Schedules != nil && v.Manifest != nil {
		rows = append(rows, row(btn(b.t(lang, "devices.sch_btn_list"), cbSchedules+"l:"+id)))
	}
	rows = append(rows, b.backRow(lang, cbDevices+"list:"+strconv.Itoa(b.devicePage(c, v.ID))))
	return strings.Join(lines, "\n"), keyboard(rows...)
}

// mayCheck: the owner and helpers may test a device; viewers only see.
func mayCheck(u *domain.User) bool {
	return u.Role == domain.RoleSuperuser || u.Role == domain.RoleAdmin
}

// checkDevice sends the test to the device and shows the answer with its
// card.
func (b *Bot) checkDevice(ctx context.Context, c *call, v *devices.View) {
	lang := c.lang
	b.answer(ctx, c, "", false)
	b.edit(ctx, c, b.t(lang, "devices.checking", map[string]any{"Device": v.Name(lang)}), nil)
	res, took, err := b.deps.Devices.Check(ctx, c.actor, c.home.ID, v.ID)
	var line string
	switch {
	case err == nil:
		line = b.t(lang, "devices.check_ok", map[string]any{"MS": took.Milliseconds()})
		if res.Text != "" {
			line += "\n" + devices.Clean(res.Text, devices.MaxText)
		}
	case errors.Is(err, devices.ErrNoAnswer):
		line = b.t(lang, "devices.check_none")
	case errors.Is(err, devices.ErrNotConnected):
		line = b.t(lang, "devices.err_broker")
	case errors.Is(err, devices.ErrNotAllowed):
		b.deny(ctx, c)
		return
	default:
		b.log.Warn("telegram: check a device", "device", v.DeviceID, "err", err)
		line = b.t(lang, "core.error_generic")
	}
	if fresh, ok := b.deps.Devices.Get(c.home.ID, v.ID); ok {
		v = &fresh
	}
	text, kb := b.deviceCard(c, v)
	b.edit(ctx, c, line+"\n\n"+text, kb)
}

func fwText(fw string) string {
	if fw = devices.Clean(fw, 20); fw != "" {
		return "· fw " + fw
	}
	return ""
}

// manageScreen is the owner's screen of a device: which actions helpers
// may use, a new key, the removal.
func (b *Bot) manageScreen(c *call, v *devices.View) (string, *models.InlineKeyboardMarkup) {
	lang := c.lang
	id := strconv.FormatInt(v.ID, 10)
	text := b.t(lang, "devices.manage", map[string]any{"Name": v.Name(lang), "ID": v.DeviceID})
	var rows [][]models.InlineKeyboardButton
	if v.Manifest != nil && len(v.Manifest.Actions) > 0 {
		text += "\n\n" + b.t(lang, "devices.helpers_hint")
		for i := range v.Manifest.Actions {
			a := &v.Manifest.Actions[i]
			rows = append(rows, row(toggleButton(slices.Contains(v.Helpers, a.ID), a.TitleIn(lang), cbDevices+"h:"+id+":"+a.ID)))
		}
	}
	key := btn(b.t(lang, "devices.btn_key"), cbDevices+"k:"+id)
	if v.WiFi() {
		key = btn(b.t(lang, "devices.wifi_btn_secret"), cbWiFi+"sec:"+id)
	}
	rows = append(rows,
		row(key, btn(b.t(lang, "devices.btn_remove"), cbDevices+"rm:"+id)),
		b.backRow(lang, domain.CBDevice+id))
	return text, keyboard(rows...)
}

// brokerScreen tells the broker and offers to change it or switch it off.
func (b *Bot) brokerScreen(c *call) (string, *models.InlineKeyboardMarkup) {
	lang := c.lang
	configured, _, _ := b.deps.Devices.Broker()
	state := b.brokerLine(lang)
	ba := b.deps.Broker
	var rows [][]models.InlineKeyboardButton
	switch {
	case ba != nil && ba.Active():
		state += "\n" + b.t(lang, "devices.broker_bundled_hint", map[string]any{"Port": ba.Port()})
	case ba != nil && ba.Bundled():
		rows = append(rows, row(btn(b.t(lang, "devices.btn_on"), cbDevices+"on")))
	}
	if ba != nil {
		rows = append(rows, row(btn(b.t(lang, "devices.btn_broker_set"), cbDevices+"bset")))
	}
	if configured {
		rows = append(rows, row(btn(b.t(lang, "devices.btn_broker_off"), cbDevices+"boff")))
	}
	rows = append(rows, b.backRow(lang, cbDevices+"list"))
	return b.t(lang, "devices.broker_title", map[string]any{"State": state}), keyboard(rows...)
}

// cbDevice handles "dev:<arg>".
func (b *Bot) cbDevice(ctx context.Context, c *call, arg string) {
	lang := c.lang
	hub := b.deps.Devices
	if hub == nil {
		b.answer(ctx, c, b.t(lang, "core.invalid_choice"), false)
		return
	}
	show := func(toast, text string, kb *models.InlineKeyboardMarkup) {
		b.answer(ctx, c, toast, false)
		b.edit(ctx, c, text, kb)
	}
	parts := strings.Split(arg, ":")
	id, _ := strconv.ParseInt(part(parts, 1), 10, 64)
	device := func() (*devices.View, bool) {
		v, ok := hub.Get(c.home.ID, id)
		if !ok {
			text, kb := b.devicesScreen(ctx, c)
			show(b.t(lang, "devices.gone"), text, kb)
			return nil, false
		}
		return &v, true
	}
	owner := c.may(permConfigure)
	ownerOnly := map[string]bool{"m": true, "h": true, "k": true, "ky": true, "rm": true, "rmy": true,
		"add": true, "broker": true, "on": true, "bset": true, "boff": true, "boffy": true}
	if ownerOnly[parts[0]] && !owner {
		b.deny(ctx, c)
		return
	}
	switch parts[0] {
	case "list":
		page := 0
		if len(parts) > 1 {
			page, _ = strconv.Atoi(parts[1])
		}
		text, kb := b.devicesPage(ctx, c, page)
		show("", text, kb)
	case "c":
		if v, ok := device(); ok {
			text, kb := b.deviceCard(c, v)
			show("", text, kb)
		}
	case "a":
		v, ok := device()
		if !ok {
			return
		}
		action := part(parts, 2)
		if v.Manifest == nil || !v.MayUse(c.actor, action) {
			b.deny(ctx, c)
			return
		}
		if _, ok := v.Manifest.Action(action); !ok {
			b.answer(ctx, c, b.t(lang, "devices.gone"), true)
			return
		}
		b.cancelInput(ctx, c)
		token := b.pending.put(&pendingAction{homeID: c.home.ID, device: v.ID, actor: c.actor.ID, action: action,
			params: map[string]any{}, at: b.now()})
		b.answer(ctx, c, "", false)
		b.askParam(ctx, c, token)
	case "v":
		p, ok := b.pending.get(part(parts, 1), c.actor.ID, b.now())
		if !ok {
			b.answer(ctx, c, b.t(lang, "devices.expired"), true)
			return
		}
		_, _, param, ok := b.pendingParam(c, p)
		if !ok || param == nil {
			b.answer(ctx, c, b.t(lang, "devices.expired"), true)
			return
		}
		value, ok := paramChoice(param, part(parts, 2))
		if !ok {
			b.answer(ctx, c, b.t(lang, "core.invalid_choice"), false)
			return
		}
		p.params[param.ID] = value
		b.answer(ctx, c, "", false)
		b.askParam(ctx, c, part(parts, 1))
	case "y":
		token := part(parts, 1)
		p, ok := b.pending.get(token, c.actor.ID, b.now())
		if !ok || p.sched != nil { // a schedule is saved, never sent from here
			b.answer(ctx, c, b.t(lang, "devices.expired"), true)
			return
		}
		b.answer(ctx, c, "", false)
		b.sendAction(ctx, c, token, p)
	case "x":
		token := part(parts, 1)
		p, ok := b.pending.get(token, c.actor.ID, b.now())
		b.pending.drop(token)
		b.cancelInput(ctx, c)
		if ok {
			if v, found := hub.Get(c.home.ID, p.device); found {
				text, kb := b.deviceCard(c, &v)
				show(b.t(lang, "devices.cancelled"), text, kb)
				return
			}
		}
		text, kb := b.devicesScreen(ctx, c)
		show(b.t(lang, "devices.cancelled"), text, kb)
	case "m":
		if v, ok := device(); ok {
			text, kb := b.manageScreen(c, v)
			show("", text, kb)
		}
	case "h":
		v, ok := device()
		if !ok {
			return
		}
		action := part(parts, 2)
		if v.Manifest == nil {
			return
		}
		if _, ok := v.Manifest.Action(action); !ok {
			b.answer(ctx, c, b.t(lang, "devices.gone"), true)
			return
		}
		helpers := slices.Clone(v.Helpers)
		if i := slices.Index(helpers, action); i >= 0 {
			helpers = slices.Delete(helpers, i, i+1)
		} else {
			helpers = append(helpers, action)
		}
		if err := hub.SetHelpers(ctx, c.home.ID, v.ID, helpers); err != nil {
			b.reportError(ctx, c, err)
			return
		}
		v.Helpers = helpers
		text, kb := b.manageScreen(c, v)
		show(b.t(lang, "bot.settings.saved"), text, kb)
	case "k":
		if v, ok := device(); ok {
			show("", b.t(lang, "devices.key_ask", map[string]any{"Name": v.Name(lang)}), keyboard(
				row(btn(b.t(lang, "devices.btn_key_yes"), cbDevices+"ky:"+part(parts, 1))),
				b.backRow(lang, cbDevices+"m:"+part(parts, 1))))
		}
	case "ky":
		v, ok := device()
		if !ok {
			return
		}
		key, err := hub.RenewKey(ctx, c.home.ID, v.ID)
		if err != nil {
			b.reportError(ctx, c, err)
			return
		}
		show("", b.t(lang, "devices.key_new", map[string]any{"Name": v.Name(lang), "ID": v.DeviceID, "Key": key,
			"Login": b.loginText(ctx, lang, v.DeviceID)}), keyboard(b.backRow(lang, domain.CBDevice+part(parts, 1))))
	case "rm":
		if v, ok := device(); ok {
			show("", b.t(lang, "devices.remove_ask", map[string]any{"Name": v.Name(lang)}), keyboard(
				row(btn(b.t(lang, "devices.btn_remove_yes"), cbDevices+"rmy:"+part(parts, 1))),
				b.backRow(lang, cbDevices+"m:"+part(parts, 1))))
		}
	case "t":
		if v, ok := device(); ok {
			b.checkDevice(ctx, c, v)
		}
	case "rmy":
		v, ok := device()
		if !ok {
			return
		}
		if err := hub.Remove(ctx, c.home.ID, v.ID); err != nil {
			b.reportError(ctx, c, err)
			return
		}
		if b.deps.Broker != nil && !v.WiFi() {
			if err := b.deps.Broker.RemoveDevice(ctx, v.DeviceID); err != nil {
				b.log.Warn("telegram: drop the broker login of a device", "device", v.DeviceID, "err", err)
			}
		}
		text, kb := b.devicesScreen(ctx, c)
		show(b.t(lang, "devices.removed", map[string]any{"Name": v.Name(lang)}), text, kb)
	case "add":
		text, kb := b.wifiMenu(c)
		show("", text, kb)
	case "broker":
		text, kb := b.brokerScreen(c)
		show("", text, kb)
	case "on":
		ba := b.deps.Broker
		if ba == nil || !ba.Bundled() {
			b.answer(ctx, c, b.t(lang, "core.invalid_choice"), false)
			return
		}
		b.answer(ctx, c, "", false)
		if err := ba.Enable(ctx); err != nil {
			b.log.Warn("telegram: turn on the bundled broker", "err", err)
			text, kb := b.brokerScreen(c)
			b.edit(ctx, c, b.t(lang, "devices.on_failed")+"\n\n"+text, kb)
			return
		}
		b.log.Info("telegram: the devices are on with the bundled broker", "by", c.actor.ID)
		b.edit(ctx, c, b.t(lang, "devices.on_done"), nil)
		b.restartWanted.Store(true)
	case "bset":
		if b.deps.Broker == nil {
			b.answer(ctx, c, b.t(lang, "core.invalid_choice"), false)
			return
		}
		b.answer(ctx, c, "", false)
		b.startInput(ctx, c, stDevBroker, nil)
	case "boff":
		show("", b.t(lang, "devices.broker_off_ask"), keyboard(
			row(btn(b.t(lang, "devices.btn_broker_off_yes"), cbDevices+"boffy")), b.backRow(lang, cbDevices+"broker")))
	case "boffy":
		ba := b.deps.Broker
		if ba == nil {
			b.answer(ctx, c, b.t(lang, "core.invalid_choice"), false)
			return
		}
		off := func() error { return ba.SetOwn(ctx, "") }
		if ba.Active() {
			off = func() error { return ba.Disable(ctx) }
		}
		if err := off(); err != nil {
			b.reportError(ctx, c, err)
			return
		}
		b.log.Info("telegram: the broker of the devices is switched off", "by", c.actor.ID)
		show("", b.t(lang, "devices.broker_saved"), nil)
		b.restartWanted.Store(true)
	default:
		b.answer(ctx, c, b.t(lang, "core.invalid_choice"), false)
	}
}

// pendingParam returns the device, the action and the param an action
// being filled in waits for (param nil: all are in).
func (b *Bot) pendingParam(c *call, p *pendingAction) (*devices.View, *devices.ActionDef, *devices.Param, bool) {
	v, ok := b.deps.Devices.Get(c.home.ID, p.device)
	if !ok || v.Manifest == nil {
		return nil, nil, nil, false
	}
	def, ok := v.Manifest.Action(p.action)
	if !ok {
		return nil, nil, nil, false
	}
	for i := range def.Params {
		if _, done := p.params[def.Params[i].ID]; !done {
			return &v, def, &def.Params[i], true
		}
	}
	return &v, def, nil, true
}

// numberValues lists the values of a number param when they are few.
func numberValues(p *devices.Param) []float64 {
	n := math.Floor((*p.Max-*p.Min) / *p.Step + 1e-9)
	if n+1 > maxNumberButtons {
		return nil
	}
	out := make([]float64, 0, int(n)+1)
	for i := 0; i <= int(n); i++ {
		out = append(out, math.Round((*p.Min+float64(i)**p.Step)*1e6)/1e6)
	}
	return out
}

// paramChoice is the value of a button of the param.
func paramChoice(p *devices.Param, arg string) (any, bool) {
	i, err := strconv.Atoi(arg)
	if err != nil || i < 0 {
		return nil, false
	}
	switch p.Type {
	case devices.TypeBool:
		if i > 1 {
			return nil, false
		}
		return i == 1, true
	case devices.TypeEnum:
		if i >= len(p.Values) {
			return nil, false
		}
		return p.Values[i], true
	case devices.TypeNumber:
		vals := numberValues(p)
		if i >= len(vals) {
			return nil, false
		}
		return vals[i], true
	}
	return nil, false
}

// paramValue renders a value picked for a param.
func (b *Bot) paramValue(lang domain.Language, p *devices.Param, v any) string {
	return devices.ParamText(b.tr, lang, p, v)
}

// askParam is nextParam for a button: a param to type starts the input.
func (b *Bot) askParam(ctx context.Context, c *call, token string) {
	if b.nextParam(ctx, c, token) {
		if err := b.fsm.Start(ctx, c.actor.ID, stDevParam, map[string]any{"token": token}); err != nil {
			b.reportError(ctx, c, err)
		}
	}
}

// nextParam asks for the next param of an action being filled in, asks to
// confirm it, or sends it. It tells whether the next param is typed: the
// caller starts (or keeps) stDevParam then.
func (b *Bot) nextParam(ctx context.Context, c *call, token string) bool {
	lang := c.lang
	p, ok := b.pending.get(token, c.actor.ID, b.now())
	if !ok {
		b.edit(ctx, c, b.t(lang, "devices.expired"), nil)
		return false
	}
	v, def, param, ok := b.pendingParam(c, p)
	if !ok {
		b.pending.drop(token)
		b.edit(ctx, c, b.t(lang, "devices.gone"), nil)
		return false
	}
	head := "📡 " + v.Name(lang) + " · " + def.TitleIn(lang)
	if p.sched != nil {
		head = "⏰ " + v.Name(lang) + " · " + def.TitleIn(lang)
	}
	cancel := b.cancelRow(lang, cbDevices+"x:"+token)
	if param != nil {
		prompt := head + "\n\n" + b.t(lang, "devices.param", map[string]any{"Param": param.TitleIn(lang)})
		var buttons []models.InlineKeyboardButton
		switch param.Type {
		case devices.TypeBool:
			buttons = []models.InlineKeyboardButton{
				btn(b.t(lang, "devices.yes"), cbDevices+"v:"+token+":1"), btn(b.t(lang, "devices.no"), cbDevices+"v:"+token+":0")}
		case devices.TypeEnum:
			for i, x := range param.Values {
				buttons = append(buttons, btn(param.ValueIn(lang, x), cbDevices+"v:"+token+":"+strconv.Itoa(i)))
			}
		case devices.TypeNumber:
			for i, x := range numberValues(param) {
				buttons = append(buttons, btn(b.paramValue(lang, param, x), cbDevices+"v:"+token+":"+strconv.Itoa(i)))
			}
		}
		if len(buttons) > 0 {
			var rows [][]models.InlineKeyboardButton
			for i := 0; i < len(buttons); i += 3 {
				rows = append(rows, buttons[i:min(i+3, len(buttons))])
			}
			b.edit(ctx, c, prompt, keyboard(append(rows, cancel)...))
			return false
		}
		// A number of many values, or a text: typed.
		hint := "devices.type_text"
		data := map[string]any{"Max": param.MaxLen}
		if param.Type == devices.TypeNumber {
			hint = "devices.type_number"
			data = map[string]any{"Min": formatNumber(*param.Min), "Max": formatNumber(*param.Max), "Step": formatNumber(*param.Step)}
		}
		b.edit(ctx, c, prompt+"\n"+b.t(lang, hint, data), keyboard(cancel))
		return true
	}
	if p.sched != nil {
		b.whenScreen(ctx, c, token)
		return false
	}
	if def.Confirm {
		lines := []string{head}
		for i := range def.Params {
			pp := &def.Params[i]
			lines = append(lines, pp.TitleIn(lang)+": "+b.paramValue(lang, pp, p.params[pp.ID]))
		}
		lines = append(lines, "", b.t(lang, "devices.confirm"))
		b.edit(ctx, c, strings.Join(lines, "\n"), keyboard(
			row(btn(b.t(lang, "devices.btn_send"), cbDevices+"y:"+token)), cancel))
		return false
	}
	b.sendAction(ctx, c, token, p)
	return false
}

// sendAction sends an action and shows the answer with the device's card.
func (b *Bot) sendAction(ctx context.Context, c *call, token string, p *pendingAction) {
	lang := c.lang
	b.pending.drop(token)
	v, ok := b.deps.Devices.Get(c.home.ID, p.device)
	if !ok || v.Manifest == nil {
		b.edit(ctx, c, b.t(lang, "devices.gone"), nil)
		return
	}
	def, ok := v.Manifest.Action(p.action)
	if !ok {
		b.edit(ctx, c, b.t(lang, "devices.gone"), nil)
		return
	}
	title := def.TitleIn(lang)
	sending := b.t(lang, "devices.sending", map[string]any{"Action": title, "Device": v.Name(lang)})
	messageID := 0
	switch {
	case c.in.kind == inputCallback && b.pace != nil && b.pace.busy(c.chatID):
		// Messages to the chat are queued (a burst of presses): the
		// command does not wait behind its own "sending" line; the answer
		// replaces the message when its turn comes.
		messageID = c.in.messageID
	case c.in.kind == inputCallback:
		messageID, _ = b.editText(ctx, c.chatID, c.in.messageID, sending, nil)
	default:
		messageID, _ = b.sendTextID(ctx, c.chatID, sending, nil)
	}
	res, err := b.deps.Devices.Act(ctx, c.actor, c.home.ID, p.device, p.action, p.params)
	var line string
	switch {
	case err == nil && res.OK:
		line = b.t(lang, "devices.done", map[string]any{"Action": title})
	case err == nil:
		line = b.t(lang, "devices.failed", map[string]any{"Action": title})
	case errors.Is(err, devices.ErrNoAnswer):
		line = b.t(lang, "devices.no_answer", map[string]any{"Action": title})
	case errors.Is(err, devices.ErrOffline):
		line = b.t(lang, "devices.err_offline")
	case errors.Is(err, devices.ErrNotConnected):
		line = b.t(lang, "devices.err_broker")
	case errors.Is(err, devices.ErrNotAllowed):
		line = b.t(lang, "bot.members.denied", map[string]any{"Role": b.roleName(lang, c.actor.Role)})
	case errors.Is(err, devices.ErrParam), errors.Is(err, devices.ErrNoAction):
		line = b.t(lang, "devices.err_changed")
	default:
		b.log.Warn("telegram: a device action", "device", v.DeviceID, "action", p.action, "err", err)
		line = b.t(lang, "core.error_generic")
	}
	if err == nil && res.Text != "" {
		line += "\n" + res.Text
	}
	if fresh, ok := b.deps.Devices.Get(c.home.ID, p.device); ok {
		v = fresh
	}
	text, kb := b.deviceCard(c, &v)
	if _, err := b.editText(ctx, c.chatID, messageID, line+"\n\n"+text, kb); err != nil {
		b.log.Warn("telegram: show a device's answer", "chat", c.chatID, "err", err)
	}
}

// loginText gives the device a new login in the bundled broker and tells
// it; with another broker it says to make one with the device's id; a
// failure says to try 🔑 again.
func (b *Bot) loginText(ctx context.Context, lang domain.Language, deviceID string) string {
	ba := b.deps.Broker
	if ba == nil || !ba.Active() {
		return "\n\n" + b.t(lang, "devices.login_own", map[string]any{"ID": deviceID})
	}
	pw, err := ba.DevicePassword(ctx, deviceID)
	if err != nil {
		b.log.Warn("telegram: a broker login for a device", "device", deviceID, "err", err)
		return "\n\n" + b.t(lang, "devices.login_failed")
	}
	if pw == "" {
		return ""
	}
	return "\n\n" + b.t(lang, "devices.login", map[string]any{"ID": deviceID, "Password": pw, "Port": ba.Port()})
}

// registerDeviceStates registers the text inputs of the devices.
func (b *Bot) registerDeviceStates() {
	b.registerTextInput(stDevAdd, textInput{
		prompt: func(_ context.Context, c *call, _ *fsm.Session) (string, *models.InlineKeyboardMarkup) {
			return b.t(c.lang, "devices.prompt_add"), keyboard(b.cancelRow(c.lang, cbDevices+"list"))
		},
		apply: func(ctx context.Context, c *call, s *fsm.Session, text string) error {
			id := strings.ToLower(strings.TrimSpace(text))
			if !devices.ValidID(id) {
				return &service.ValidationError{Reason: reasonDeviceID}
			}
			v, key, err := b.deps.Devices.Add(ctx, c.home.ID, id, c.actor.ID)
			if errors.Is(err, devices.ErrTaken) {
				return &service.ValidationError{Reason: reasonDeviceTaken}
			}
			if err != nil {
				return err
			}
			s.Data["id"], s.Data["key"] = float64(v.ID), key
			return nil
		},
		done: func(ctx context.Context, c *call, s *fsm.Session) {
			id := sessionID(s)
			v, ok := b.deps.Devices.Get(c.home.ID, id)
			if !ok {
				return
			}
			key, _ := s.Data["key"].(string)
			b.reply(ctx, c, b.t(c.lang, "devices.added", map[string]any{"ID": v.DeviceID, "Key": key, "Doc": devicesDoc,
				"Login": b.loginText(ctx, c.lang, v.DeviceID)}),
				keyboard(row(btn(b.t(c.lang, "devices.btn_open"), domain.CBDevice+strconv.FormatInt(id, 10)))))
		},
	})
	b.inputs[stDevBroker] = textInput{prompt: func(_ context.Context, c *call, _ *fsm.Session) (string, *models.InlineKeyboardMarkup) {
		return b.t(c.lang, "devices.prompt_broker"), keyboard(b.cancelRow(c.lang, cbDevices+"broker"))
	}}
	b.fsm.Register(stDevBroker, b.withCall(b.stDeviceBroker))
	b.inputs[stDevParam] = textInput{prompt: func(_ context.Context, c *call, s *fsm.Session) (string, *models.InlineKeyboardMarkup) {
		token, _ := s.Data["token"].(string)
		return b.t(c.lang, "devices.param_again"), keyboard(b.cancelRow(c.lang, cbDevices+"x:"+token))
	}}
	b.fsm.Register(stDevParam, b.withCall(b.stDeviceParam))
}

// stDeviceBroker takes the address of the broker: it carries a password, so
// the message goes at once; then the bot restarts with it.
func (b *Bot) stDeviceBroker(ctx context.Context, c *call, s *fsm.Session, ev fsm.Event) (fsm.State, error) {
	lang := c.lang
	if ev.Kind != fsm.EventText {
		b.answer(ctx, c, b.t(lang, "core.invalid_choice"), false)
		text, kb := b.inputs[stDevBroker].prompt(ctx, c, s)
		b.reply(ctx, c, text, kb)
		return s.State, nil
	}
	b.deleteMessage(ctx, c.chatID, c.in.messageID)
	address := strings.TrimSpace(ev.Text)
	if _, err := devices.ParseBroker(address); err != nil {
		b.reply(ctx, c, b.t(lang, "bot.validation."+reasonBroker), keyboard(b.cancelRow(lang, cbDevices+"broker")))
		return s.State, nil
	}
	if b.deps.Broker == nil {
		return s.State, domain.ErrFeatureDisabled
	}
	if err := b.deps.Broker.SetOwn(ctx, address); err != nil {
		return s.State, err
	}
	b.log.Info("telegram: the broker of the devices is changed", "by", c.actor.ID)
	b.reply(ctx, c, b.t(lang, "devices.broker_saved"), nil)
	b.restartWanted.Store(true)
	return fsm.StateIdle, nil
}

// stDeviceParam takes a typed value of an action's param.
func (b *Bot) stDeviceParam(ctx context.Context, c *call, s *fsm.Session, ev fsm.Event) (fsm.State, error) {
	lang := c.lang
	token, _ := s.Data["token"].(string)
	p, ok := b.pending.get(token, c.actor.ID, b.now())
	if !ok {
		b.reply(ctx, c, b.t(lang, "devices.expired"), nil)
		return fsm.StateIdle, nil
	}
	if ev.Kind != fsm.EventText {
		b.answer(ctx, c, b.t(lang, "core.invalid_choice"), false)
		return s.State, nil
	}
	_, _, param, ok := b.pendingParam(c, p)
	if !ok || param == nil {
		b.pending.drop(token)
		b.reply(ctx, c, b.t(lang, "devices.gone"), nil)
		return fsm.StateIdle, nil
	}
	var raw any = devices.Clean(ev.Text, devices.MaxText)
	if param.Type == devices.TypeNumber {
		f, err := strconv.ParseFloat(strings.ReplaceAll(strings.TrimSpace(ev.Text), ",", "."), 64)
		if err != nil {
			return s.State, &service.ValidationError{Reason: reasonDeviceParam}
		}
		raw = f
	}
	value, err := param.Value(raw)
	if err != nil {
		return s.State, &service.ValidationError{Reason: reasonDeviceParam}
	}
	p.params[param.ID] = value
	// The next step answers in a new message: the typed value is the last
	// one in the chat.
	if b.nextParam(ctx, c, token) {
		return stDevParam, nil
	}
	return fsm.StateIdle, nil
}

// cancelInput ends a param being typed, if any.
func (b *Bot) cancelInput(ctx context.Context, c *call) {
	if s, err := b.fsm.Current(ctx, c.actor.ID); err == nil && s != nil && (s.State == stDevParam || s.State == stSchTime) {
		if err := b.fsm.Cancel(ctx, c.actor.ID); err != nil {
			b.log.Warn("telegram: end a device param", "user", c.actor.ID, "err", err)
		}
	}
}

// devicesLine is the line of the devices in the home status: how many are
// online; "" for a home without devices.
func (b *Bot) devicesLine(c *call) string {
	if b.deps.Devices == nil {
		return ""
	}
	list := b.deps.Devices.List(c.home.ID, c.lang)
	if len(list) == 0 {
		return ""
	}
	online := 0
	for i := range list {
		if list[i].Online {
			online++
		}
	}
	return b.t(c.lang, "devices.status_line", map[string]any{"Online": online, "Count": len(list)})
}
