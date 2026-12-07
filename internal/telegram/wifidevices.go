package telegram

import (
	"context"
	"errors"
	"net"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/go-telegram/bot/models"

	"github.com/Octanium91/home-bot-go/internal/devices"
	"github.com/Octanium91/home-bot-go/internal/domain"
	"github.com/Octanium91/home-bot-go/internal/fsm"
)

// wifidevices.go is adding Wi-Fi devices of their maker's protocol (Tuya,
// Xiaomi, Shelly, Tasmota, Yeelight, Sonoff; Matter found and explained)
// from 📡 Devices: the bot searches the home network and tells what it
// found and what each needs, or takes tinytuya's devices.json, or checks an
// address the owner types. "wf:" callbacks, owner only:
//
//	wf:menu (how to add) | wf:scan | wf:f:<i> (a found device) | wf:a:<i> (add it)
//	wf:k:<i> (type its key) | wf:tuya (devices.json) | wf:addr (by address)
//	wf:pb:<brand> (the brand of the address) | wf:mqtt (own device) | wf:sec:<id> (change a device's key)

// WiFiTools finds Wi-Fi devices (app.wifiTools).
type WiFiTools interface {
	// Scan searches the home network with every driver.
	Scan(ctx context.Context) ([]devices.Found, error)
	// Probe checks whether a device of brand answers at addr.
	Probe(ctx context.Context, brand, addr string) (devices.Found, error)
	// TuyaFile reads tinytuya's devices.json: the devices with their keys.
	TuyaFile(data []byte) ([]devices.Import, error)
}

const (
	cbWiFi = "wf:"
	// wifiScanTimeout bounds a search of the network; wifiKeep is how long its
	// results are kept for the buttons.
	wifiScanTimeout = 25 * time.Second
	wifiKeep        = 30 * time.Minute
	// maxFoundButtons is how many found devices get a button.
	maxFoundButtons = 30
	// maxTuyaFile is the largest devices.json taken.
	maxTuyaFile = 1 << 20
)

// The dialogue states of the Wi-Fi devices (owner only: statePerm).
const (
	stWiFiSecret fsm.State = "wifi_secret"
	stWiFiAddr   fsm.State = "wifi_addr"
	stWiFiTuya   fsm.State = "wifi_tuya"
)

// wifiFound is what the last search found for a person, with the keys of
// a devices.json they sent.
type wifiFound struct {
	at      time.Time
	list    []devices.Found
	imports map[string]devices.Import
}

// wifiBox keeps each person's last search.
type wifiBox struct {
	mu    sync.Mutex
	items map[int64]*wifiFound
}

func (w *wifiBox) put(actor int64, f *wifiFound) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.items == nil {
		w.items = map[int64]*wifiFound{}
	}
	for k, x := range w.items {
		if f.at.Sub(x.at) > wifiKeep {
			delete(w.items, k)
		}
	}
	w.items[actor] = f
}

func (w *wifiBox) get(actor int64, now time.Time) (*wifiFound, bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	f, ok := w.items[actor]
	if !ok || now.Sub(f.at) > wifiKeep {
		return nil, false
	}
	return f, true
}

// item returns the found device i of the person's last search.
func (w *wifiBox) item(actor int64, now time.Time, i int) (devices.Found, bool) {
	f, ok := w.get(actor, now)
	if !ok || i < 0 || i >= len(f.list) {
		return devices.Found{}, false
	}
	return f.list[i], true
}

// add puts a found device into the person's list (a probed address) and
// returns its index.
func (w *wifiBox) add(actor int64, now time.Time, d devices.Found) int {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.items == nil {
		w.items = map[int64]*wifiFound{}
	}
	f, ok := w.items[actor]
	if !ok || now.Sub(f.at) > wifiKeep {
		f = &wifiFound{}
		w.items[actor] = f
	}
	f.at = now
	for i, x := range f.list {
		if x.Brand == d.Brand && x.ID == d.ID {
			f.list[i] = d
			return i
		}
	}
	f.list = append(f.list, d)
	return len(f.list) - 1
}

// brandName is how a brand is written.
func brandName(brand string) string {
	switch brand {
	case devices.BrandTuya:
		return "Tuya"
	case devices.BrandXiaomi:
		return "Xiaomi"
	case devices.BrandShelly:
		return "Shelly"
	case devices.BrandTasmota:
		return "Tasmota"
	case devices.BrandYeelight:
		return "Yeelight"
	case devices.BrandSonoff:
		return "Sonoff"
	case devices.BrandMatter:
		return "Matter"
	}
	return brand
}

// addedID returns the id of the device of the home that f is, 0 for none.
func (b *Bot) addedID(c *call, f devices.Found) int64 {
	want := devices.WiFiDeviceID(f.Brand, f.ID)
	for _, v := range b.deps.Devices.List(c.home.ID, c.lang) {
		if v.DeviceID == want {
			return v.ID
		}
	}
	return 0
}

// foundMark is the mark of a found device: added, ready, needs a key, cannot.
func (b *Bot) foundMark(c *call, f devices.Found) string {
	switch {
	case b.addedID(c, f) != 0:
		return "✅"
	case f.Need == devices.NeedNone:
		return "➕"
	case f.Need == devices.NeedUnsupported:
		return "ℹ️"
	}
	return "🔑"
}

// foundLabel is one line of a found device: brand, model or name, address.
func foundLabel(f devices.Found) string {
	parts := []string{brandName(f.Brand)}
	what := strings.TrimSpace(f.Name)
	if what == "" {
		what = strings.TrimSpace(f.Model)
	}
	if what != "" {
		parts = append(parts, devices.Clean(what, 28))
	}
	if host := hostOf(f.Addr); host != "" {
		parts = append(parts, host)
	}
	return strings.Join(parts, " · ")
}

func hostOf(addr string) string {
	if h, _, err := net.SplitHostPort(addr); err == nil {
		return h
	}
	return addr
}

// wifiMenu is how to add a device.
func (b *Bot) wifiMenu(c *call) (string, *models.InlineKeyboardMarkup) {
	lang := c.lang
	rows := [][]models.InlineKeyboardButton{}
	if b.deps.WiFi != nil {
		rows = append(rows,
			row(btn(b.t(lang, "devices.wifi_btn_scan"), cbWiFi+"scan")),
			row(btn(b.t(lang, "devices.wifi_btn_tuya"), cbWiFi+"tuya"), btn(b.t(lang, "devices.wifi_btn_addr"), cbWiFi+"addr")))
	}
	rows = append(rows, row(btn(b.t(lang, "devices.wifi_btn_mqtt"), cbWiFi+"mqtt")), b.backRow(lang, cbDevices+"list"))
	return b.t(lang, "devices.wifi_menu"), keyboard(rows...)
}

// foundScreen lists what the last search found.
func (b *Bot) foundScreen(c *call, f *wifiFound) (string, *models.InlineKeyboardMarkup) {
	lang := c.lang
	var rows [][]models.InlineKeyboardButton
	if len(f.list) == 0 {
		rows = append(rows, row(btn(b.t(lang, "devices.wifi_btn_again"), cbWiFi+"scan"), btn(b.t(lang, "devices.wifi_btn_addr"), cbWiFi+"addr")),
			b.backRow(lang, cbWiFi+"menu"))
		return b.t(lang, "devices.wifi_none"), keyboard(rows...)
	}
	for i, d := range f.list {
		if i >= maxFoundButtons {
			break
		}
		rows = append(rows, row(btn(b.foundMark(c, d)+" "+foundLabel(d), cbWiFi+"f:"+strconv.Itoa(i))))
	}
	rows = append(rows, row(btn(b.t(lang, "devices.wifi_btn_again"), cbWiFi+"scan")), b.backRow(lang, cbWiFi+"menu"))
	text := b.t(lang, "devices.wifi_found", map[string]any{"Count": len(f.list)})
	if len(f.list) > maxFoundButtons {
		text += "\n" + b.t(lang, "devices.wifi_found_more", map[string]any{"Shown": maxFoundButtons})
	}
	return text + "\n\n" + b.t(lang, "devices.wifi_legend"), keyboard(rows...)
}

// foundCard tells one found device: what it is and what to do to add it.
func (b *Bot) foundCard(c *call, i int, f devices.Found) (string, *models.InlineKeyboardMarkup) {
	lang := c.lang
	idx := strconv.Itoa(i)
	lines := []string{"📶 " + foundLabel(f)}
	if f.Model != "" && f.Name != "" {
		lines = append(lines, b.t(lang, "devices.wifi_model", map[string]any{"Model": devices.Clean(f.Model, 40)}))
	}
	if f.Version != "" {
		lines = append(lines, b.t(lang, "devices.wifi_version", map[string]any{"Version": devices.Clean(f.Version, 20)}))
	}
	lines = append(lines, b.t(lang, "devices.wifi_addr", map[string]any{"Addr": devices.Clean(f.Addr, 40)}), "")
	var rows [][]models.InlineKeyboardButton
	if id := b.addedID(c, f); id != 0 {
		lines = append(lines, b.t(lang, "devices.wifi_added_already"))
		rows = append(rows, row(btn(b.t(lang, "devices.btn_open"), domain.CBDevice+strconv.FormatInt(id, 10))))
		return strings.Join(lines, "\n"), keyboard(append(rows, b.backRow(lang, cbWiFi+"list"))...)
	}
	switch f.Need {
	case devices.NeedNone:
		lines = append(lines, b.t(lang, "devices.wifi_ready"))
		rows = append(rows, row(btn(b.t(lang, "devices.wifi_btn_add"), cbWiFi+"a:"+idx)))
	case devices.NeedKey:
		lines = append(lines, b.t(lang, "devices.wifi_how_tuya"))
		rows = append(rows, row(btn(b.t(lang, "devices.wifi_btn_key"), cbWiFi+"k:"+idx)),
			row(btn(b.t(lang, "devices.wifi_btn_tuya"), cbWiFi+"tuya")))
	case devices.NeedToken:
		lines = append(lines, b.t(lang, "devices.wifi_how_xiaomi"))
		rows = append(rows, row(btn(b.t(lang, "devices.wifi_btn_token"), cbWiFi+"k:"+idx)))
	case devices.NeedPassword:
		lines = append(lines, b.t(lang, "devices.wifi_how_password_"+f.Brand))
		rows = append(rows, row(btn(b.t(lang, "devices.wifi_btn_password"), cbWiFi+"k:"+idx)))
	case devices.NeedUnsupported:
		if f.Why == "" {
			lines = append(lines, b.t(lang, "devices.wifi_err_unsupported"))
			break
		}
		lines = append(lines, b.t(lang, "devices.why_"+f.Why, map[string]any{"Version": devices.Clean(f.Version, 20)}))
	}
	rows = append(rows, b.backRow(lang, cbWiFi+"list"))
	return strings.Join(lines, "\n"), keyboard(rows...)
}

// cbWiFiDevice handles "wf:<arg>".
func (b *Bot) cbWiFiDevice(ctx context.Context, c *call, arg string) {
	lang := c.lang
	if b.deps.Devices == nil || !c.may(permConfigure) {
		b.deny(ctx, c)
		return
	}
	show := func(toast, text string, kb *models.InlineKeyboardMarkup) {
		b.answer(ctx, c, toast, false)
		b.edit(ctx, c, text, kb)
	}
	parts := strings.Split(arg, ":")
	i, _ := strconv.Atoi(part(parts, 1))
	found := func() (devices.Found, bool) {
		f, ok := b.wifi.item(c.actor.ID, b.now(), i)
		if !ok {
			b.answer(ctx, c, b.t(lang, "devices.wifi_expired"), true)
		}
		return f, ok
	}
	switch parts[0] {
	case "menu":
		text, kb := b.wifiMenu(c)
		show("", text, kb)
	case "mqtt":
		b.answer(ctx, c, "", false)
		b.startInput(ctx, c, stDevAdd, nil)
	case "scan":
		if b.deps.WiFi == nil {
			b.answer(ctx, c, b.t(lang, "core.invalid_choice"), false)
			return
		}
		b.answer(ctx, c, "", false)
		b.edit(ctx, c, b.t(lang, "devices.wifi_scanning"), nil)
		f := b.scanWiFi(ctx)
		if f == nil {
			b.edit(ctx, c, b.t(lang, "devices.wifi_scan_failed"), keyboard(b.backRow(lang, cbWiFi+"menu")))
			return
		}
		b.wifi.put(c.actor.ID, f)
		text, kb := b.foundScreen(c, f)
		b.edit(ctx, c, text, kb)
	case "list":
		f, ok := b.wifi.get(c.actor.ID, b.now())
		if !ok {
			text, kb := b.wifiMenu(c)
			show(b.t(lang, "devices.wifi_expired"), text, kb)
			return
		}
		text, kb := b.foundScreen(c, f)
		show("", text, kb)
	case "f":
		if f, ok := found(); ok {
			text, kb := b.foundCard(c, i, f)
			show("", text, kb)
		}
	case "a":
		f, ok := found()
		if !ok {
			return
		}
		if f.Need != devices.NeedNone {
			b.answer(ctx, c, b.t(lang, "core.invalid_choice"), false)
			return
		}
		b.answer(ctx, c, "", false)
		b.edit(ctx, c, b.t(lang, "devices.wifi_adding", map[string]any{"Device": foundLabel(f)}), nil)
		text, kb, _ := b.addWiFi(ctx, c, f, "")
		b.edit(ctx, c, text, kb)
	case "k":
		f, ok := found()
		if !ok {
			return
		}
		if f.Need != devices.NeedKey && f.Need != devices.NeedToken && f.Need != devices.NeedPassword {
			b.answer(ctx, c, b.t(lang, "core.invalid_choice"), false)
			return
		}
		b.answer(ctx, c, "", false)
		b.startInput(ctx, c, stWiFiSecret, map[string]any{"i": float64(i)})
	case "tuya":
		if b.deps.WiFi == nil {
			b.answer(ctx, c, b.t(lang, "core.invalid_choice"), false)
			return
		}
		b.answer(ctx, c, "", false)
		b.startInput(ctx, c, stWiFiTuya, nil)
	case "addr":
		var rows [][]models.InlineKeyboardButton
		var line []models.InlineKeyboardButton
		for _, brand := range devices.Brands {
			if brand == devices.BrandMatter {
				continue
			}
			line = append(line, btn(brandName(brand), cbWiFi+"pb:"+brand))
			if len(line) == 3 {
				rows, line = append(rows, line), nil
			}
		}
		if len(line) > 0 {
			rows = append(rows, line)
		}
		show("", b.t(lang, "devices.wifi_addr_brand"), keyboard(append(rows, b.backRow(lang, cbWiFi+"menu"))...))
	case "pb":
		brand := part(parts, 1)
		if brand == devices.BrandTuya {
			b.answer(ctx, c, "", false)
			b.startInput(ctx, c, stWiFiTuya, nil)
			return
		}
		b.answer(ctx, c, "", false)
		b.startInput(ctx, c, stWiFiAddr, map[string]any{"brand": brand})
	case "sec":
		id, _ := strconv.ParseInt(part(parts, 1), 10, 64)
		v, ok := b.deps.Devices.Get(c.home.ID, id)
		if !ok || !v.WiFi() {
			b.answer(ctx, c, b.t(lang, "devices.gone"), true)
			return
		}
		b.answer(ctx, c, "", false)
		b.startInput(ctx, c, stWiFiSecret, map[string]any{"device": float64(id)})
	default:
		b.answer(ctx, c, b.t(lang, "core.invalid_choice"), false)
	}
}

// scanWiFi searches the network; nil when the search failed.
func (b *Bot) scanWiFi(ctx context.Context) *wifiFound {
	sctx, cancel := context.WithTimeout(ctx, wifiScanTimeout)
	defer cancel()
	list, err := b.deps.WiFi.Scan(sctx)
	if err != nil {
		b.log.Warn("telegram: search the network for Wi-Fi devices", "err", err)
		return nil
	}
	b.deps.Devices.Seen(ctx, list)
	b.log.Info("telegram: Wi-Fi devices found", "count", len(list))
	return &wifiFound{at: b.now(), list: list}
}

// addWiFi adds a found device with its secret and tells how it went.
func (b *Bot) addWiFi(ctx context.Context, c *call, f devices.Found, secret string) (string, *models.InlineKeyboardMarkup, error) {
	lang := c.lang
	v, err := b.deps.Devices.AddWiFi(ctx, c.home.ID, devices.ConfigOf(f), secret, c.actor.ID)
	if err != nil {
		return b.wifiError(c, err, f), keyboard(b.backRow(lang, cbWiFi+"list")), err
	}
	b.log.Info("telegram: a Wi-Fi device is added", "device", v.DeviceID, "by", c.actor.ID)
	return b.t(lang, "devices.wifi_added", map[string]any{"Name": v.Name(lang)}),
		keyboard(row(btn(b.t(lang, "devices.btn_open"), domain.CBDevice+strconv.FormatInt(v.ID, 10))), b.backRow(lang, cbWiFi+"list")), nil
}

// wifiError tells why a Wi-Fi device could not be added or read.
func (b *Bot) wifiError(c *call, err error, f devices.Found) string {
	lang := c.lang
	switch {
	case errors.Is(err, devices.ErrAuth):
		return b.t(lang, "devices.wifi_err_auth_"+string(needOf(f)))
	case errors.Is(err, devices.ErrTaken):
		return b.t(lang, "devices.wifi_added_already")
	case errors.Is(err, devices.ErrUnreachable), errors.Is(err, context.DeadlineExceeded):
		return b.t(lang, "devices.wifi_err_unreachable")
	case errors.Is(err, devices.ErrNoSpec):
		return b.t(lang, "devices.wifi_err_spec")
	case errors.Is(err, devices.ErrUnsupported):
		return b.t(lang, "devices.wifi_err_unsupported")
	}
	b.log.Warn("telegram: add a Wi-Fi device", "brand", f.Brand, "err", err)
	return b.t(lang, "devices.wifi_err_other")
}

// needOf is what a device's secret is, for the texts: a key, a token, a
// password.
func needOf(f devices.Found) devices.Need {
	switch f.Brand {
	case devices.BrandTuya:
		return devices.NeedKey
	case devices.BrandXiaomi:
		return devices.NeedToken
	}
	return devices.NeedPassword
}

var (
	tuyaKeyPattern = regexp.MustCompile(`^[\x21-\x7e]{16}$`)
	tokenPattern   = regexp.MustCompile(`^[0-9a-fA-F]{32}$`)
	hostPattern    = regexp.MustCompile(`^[a-zA-Z0-9]([a-zA-Z0-9.-]*[a-zA-Z0-9])?$`)
)

// checkSecret checks the form of a secret the owner typed.
func checkSecret(need devices.Need, s string) bool {
	switch need {
	case devices.NeedKey:
		return tuyaKeyPattern.MatchString(s)
	case devices.NeedToken:
		return tokenPattern.MatchString(s)
	}
	return s != "" && utf8.RuneCountInString(s) <= 64 && !strings.ContainsAny(s, "\n\r")
}

// registerWiFiStates registers the inputs of the Wi-Fi devices.
func (b *Bot) registerWiFiStates() {
	b.inputs[stWiFiSecret] = textInput{prompt: func(_ context.Context, c *call, s *fsm.Session) (string, *models.InlineKeyboardMarkup) {
		need, _ := b.secretTarget(c, s)
		return b.t(c.lang, "devices.wifi_prompt_"+string(need)), keyboard(b.cancelRow(c.lang, cbWiFi+"list"))
	}}
	b.fsm.Register(stWiFiSecret, b.withCall(b.stWiFiSecret))
	b.inputs[stWiFiAddr] = textInput{prompt: func(_ context.Context, c *call, s *fsm.Session) (string, *models.InlineKeyboardMarkup) {
		brand, _ := s.Data["brand"].(string)
		return b.t(c.lang, "devices.wifi_prompt_addr", map[string]any{"Brand": brandName(brand)}), keyboard(b.cancelRow(c.lang, cbWiFi+"menu"))
	}}
	b.fsm.Register(stWiFiAddr, b.withCall(b.stWiFiAddr))
	b.inputs[stWiFiTuya] = textInput{prompt: func(_ context.Context, c *call, _ *fsm.Session) (string, *models.InlineKeyboardMarkup) {
		return b.t(c.lang, "devices.wifi_prompt_tuya"), keyboard(b.cancelRow(c.lang, cbWiFi+"menu"))
	}}
	b.fsm.Register(stWiFiTuya, b.withCall(b.stWiFiTuya))
}

// secretTarget is what the secret being typed is for: a found device of
// the last search, or a device of the home whose key changes. found is
// false for the latter.
func (b *Bot) secretTarget(c *call, s *fsm.Session) (devices.Need, *devices.Found) {
	if id, ok := s.Data["device"].(float64); ok {
		if v, found := b.deps.Devices.Get(c.home.ID, int64(id)); found {
			return needOf(devices.Found{Brand: v.Kind}), nil
		}
		return devices.NeedPassword, nil
	}
	i, _ := s.Data["i"].(float64)
	f, ok := b.wifi.item(c.actor.ID, b.now(), int(i))
	if !ok {
		return devices.NeedPassword, nil
	}
	return f.Need, &f
}

// stWiFiSecret takes a key, a token or a password: the message goes at
// once, then the device is added, or the device of the home gets it.
func (b *Bot) stWiFiSecret(ctx context.Context, c *call, s *fsm.Session, ev fsm.Event) (fsm.State, error) {
	lang := c.lang
	if ev.Kind != fsm.EventText {
		b.answer(ctx, c, b.t(lang, "core.invalid_choice"), false)
		text, kb := b.inputs[stWiFiSecret].prompt(ctx, c, s)
		b.reply(ctx, c, text, kb)
		return s.State, nil
	}
	b.deleteMessage(ctx, c.chatID, c.in.messageID)
	secret := strings.TrimSpace(ev.Text)
	need, f := b.secretTarget(c, s)
	if id, ok := s.Data["device"].(float64); ok {
		v, found := b.deps.Devices.Get(c.home.ID, int64(id))
		if !found {
			b.reply(ctx, c, b.t(lang, "devices.gone"), nil)
			return fsm.StateIdle, nil
		}
		if !checkSecret(need, secret) {
			b.reply(ctx, c, b.t(lang, "devices.wifi_bad_"+string(need)), keyboard(b.cancelRow(lang, domain.CBDevice+strconv.FormatInt(v.ID, 10))))
			return s.State, nil
		}
		wait, _ := b.sendTextID(ctx, c.chatID, b.t(lang, "devices.wifi_checking"), nil)
		err := b.deps.Devices.SetSecret(ctx, c.home.ID, v.ID, secret)
		back := keyboard(row(btn(b.t(lang, "devices.btn_open"), domain.CBDevice+strconv.FormatInt(v.ID, 10))))
		if err != nil {
			_, _ = b.editText(ctx, c.chatID, wait, b.wifiError(c, err, devices.Found{Brand: v.Kind}), back)
			if errors.Is(err, devices.ErrAuth) {
				return s.State, nil // another try
			}
			return fsm.StateIdle, nil
		}
		b.log.Info("telegram: a Wi-Fi device has a new key", "device", v.DeviceID, "by", c.actor.ID)
		_, _ = b.editText(ctx, c.chatID, wait, b.t(lang, "devices.wifi_key_saved", map[string]any{"Name": v.Name(lang)}), back)
		return fsm.StateIdle, nil
	}
	if f == nil {
		b.reply(ctx, c, b.t(lang, "devices.wifi_expired"), nil)
		return fsm.StateIdle, nil
	}
	if !checkSecret(need, secret) {
		b.reply(ctx, c, b.t(lang, "devices.wifi_bad_"+string(need)), keyboard(b.cancelRow(lang, cbWiFi+"list")))
		return s.State, nil
	}
	if need == devices.NeedToken {
		secret = strings.ToLower(secret)
	}
	wait, _ := b.sendTextID(ctx, c.chatID, b.t(lang, "devices.wifi_adding", map[string]any{"Device": foundLabel(*f)}), nil)
	text, kb, err := b.addWiFi(ctx, c, *f, secret)
	_, _ = b.editText(ctx, c.chatID, wait, text, kb)
	if errors.Is(err, devices.ErrAuth) {
		return s.State, nil // a wrong key: another try
	}
	return fsm.StateIdle, nil
}

// stWiFiAddr takes the address of a device of a brand and checks it.
func (b *Bot) stWiFiAddr(ctx context.Context, c *call, s *fsm.Session, ev fsm.Event) (fsm.State, error) {
	lang := c.lang
	brand, _ := s.Data["brand"].(string)
	if ev.Kind != fsm.EventText {
		b.answer(ctx, c, b.t(lang, "core.invalid_choice"), false)
		text, kb := b.inputs[stWiFiAddr].prompt(ctx, c, s)
		b.reply(ctx, c, text, kb)
		return s.State, nil
	}
	addr := strings.TrimSpace(ev.Text)
	if !validAddr(addr) {
		b.reply(ctx, c, b.t(lang, "devices.wifi_bad_addr"), keyboard(b.cancelRow(lang, cbWiFi+"menu")))
		return s.State, nil
	}
	wait, _ := b.sendTextID(ctx, c.chatID, b.t(lang, "devices.wifi_checking"), nil)
	pctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	f, err := b.deps.WiFi.Probe(pctx, brand, addr)
	if err != nil {
		key := "devices.wifi_probe_none"
		if brand == devices.BrandYeelight {
			key = "devices.why_" + devices.WhyYeelightLAN
		}
		_, _ = b.editText(ctx, c.chatID, wait, b.t(lang, key, map[string]any{"Brand": brandName(brand), "Addr": addr}),
			keyboard(b.cancelRow(lang, cbWiFi+"menu")))
		return s.State, nil
	}
	i := b.wifi.add(c.actor.ID, b.now(), f)
	text, kb := b.foundCard(c, i, f)
	_, _ = b.editText(ctx, c.chatID, wait, text, kb)
	return fsm.StateIdle, nil
}

// validAddr: an IPv4 address or a host name, with a port or without.
func validAddr(s string) bool {
	host := s
	if h, p, err := net.SplitHostPort(s); err == nil {
		if n, err := strconv.Atoi(p); err != nil || n < 1 || n > 65535 {
			return false
		}
		host = h
	}
	if ip := net.ParseIP(host); ip != nil {
		return ip.To4() != nil
	}
	return len(host) <= 253 && hostPattern.MatchString(host)
}

// stWiFiTuya takes tinytuya's devices.json (a file, or its text pasted):
// the bot searches the network for the devices in it and adds those it
// finds with their keys; a device already added gets its key again (it
// changes when the device is paired anew).
func (b *Bot) stWiFiTuya(ctx context.Context, c *call, s *fsm.Session, ev fsm.Event) (fsm.State, error) {
	lang := c.lang
	var data []byte
	switch ev.Kind {
	case fsm.EventDocument:
		if c.in.docSize > maxTuyaFile {
			b.reply(ctx, c, b.t(lang, "devices.wifi_tuya_bad"), keyboard(b.cancelRow(lang, cbWiFi+"menu")))
			return s.State, nil
		}
		raw, err := b.downloadFile(ctx, ev.FileID, maxTuyaFile, errors.New("telegram: devices.json too large"))
		if err != nil {
			b.log.Warn("telegram: download devices.json", "err", err)
			b.reply(ctx, c, b.t(lang, "devices.wifi_tuya_bad"), keyboard(b.cancelRow(lang, cbWiFi+"menu")))
			return s.State, nil
		}
		data = raw
	case fsm.EventText:
		data = []byte(ev.Text)
	default:
		b.answer(ctx, c, b.t(lang, "core.invalid_choice"), false)
		text, kb := b.inputs[stWiFiTuya].prompt(ctx, c, s)
		b.reply(ctx, c, text, kb)
		return s.State, nil
	}
	// It carries the keys: the message goes at once.
	b.deleteMessage(ctx, c.chatID, c.in.messageID)
	imports, err := b.deps.WiFi.TuyaFile(data)
	if err != nil || len(imports) == 0 {
		b.reply(ctx, c, b.t(lang, "devices.wifi_tuya_bad"), keyboard(b.cancelRow(lang, cbWiFi+"menu")))
		return s.State, nil
	}
	wait, _ := b.sendTextID(ctx, c.chatID, b.t(lang, "devices.wifi_tuya_searching", map[string]any{"Count": len(imports)}), nil)
	found := b.scanWiFi(ctx)
	seen := map[string]devices.Found{}
	if found != nil {
		for _, f := range found.list {
			if f.Brand == devices.BrandTuya {
				seen[f.ID] = f
			}
		}
	}
	var added, renewed, missing, refused, failed []string
	for _, imp := range imports {
		f := imp.Found
		name := f.Name
		if name == "" {
			name = f.ID
		}
		name = devices.Clean(name, 40)
		if there, ok := seen[f.ID]; ok {
			f.Addr = there.Addr
			if f.Version == "" {
				f.Version = there.Version
			}
		}
		if f.Need == devices.NeedUnsupported {
			// A device behind a Tuya hub, or of a protocol the bot does not
			// speak.
			failed = append(failed, name)
			continue
		}
		if id := b.addedID(c, f); id != 0 {
			if err := b.deps.Devices.SetSecret(ctx, c.home.ID, id, imp.Secret); err == nil {
				renewed = append(renewed, name)
			} else if errors.Is(err, devices.ErrAuth) {
				refused = append(refused, name)
			}
			continue
		}
		if f.Addr == "" {
			missing = append(missing, name)
			continue
		}
		f.Need = devices.NeedNone
		cfg := devices.ConfigOf(f)
		cfg.Mapping = imp.Mapping
		_, err := b.deps.Devices.AddWiFi(ctx, c.home.ID, cfg, imp.Secret, c.actor.ID)
		switch {
		case err == nil:
			added = append(added, name)
		case errors.Is(err, devices.ErrAuth):
			refused = append(refused, name)
		case errors.Is(err, devices.ErrUnreachable), errors.Is(err, context.DeadlineExceeded):
			missing = append(missing, name)
		default:
			b.log.Warn("telegram: add a Tuya device from devices.json", "err", err)
			failed = append(failed, name)
		}
	}
	b.log.Info("telegram: devices.json taken", "added", len(added), "renewed", len(renewed), "missing", len(missing),
		"refused", len(refused), "failed", len(failed), "by", c.actor.ID)
	lines := []string{b.t(lang, "devices.wifi_tuya_done")}
	for _, g := range []struct {
		key   string
		names []string
	}{{"devices.wifi_tuya_added", added}, {"devices.wifi_tuya_renewed", renewed}, {"devices.wifi_tuya_missing", missing},
		{"devices.wifi_tuya_refused", refused}, {"devices.wifi_tuya_failed", failed}} {
		if len(g.names) > 0 {
			lines = append(lines, "", b.t(lang, g.key, map[string]any{"Names": strings.Join(g.names, ", ")}))
		}
	}
	text := strings.Join(lines, "\n")
	kb := keyboard(row(btn(b.t(lang, "devices.wifi_btn_list"), cbDevices+"list")))
	if _, err := b.editText(ctx, c.chatID, wait, text, kb); err != nil {
		b.reply(ctx, c, text, kb)
	}
	return fsm.StateIdle, nil
}

// wifiLine is the line of a Wi-Fi device in its card: brand and address.
func (b *Bot) wifiLine(lang domain.Language, v *devices.View) string {
	return b.t(lang, "devices.wifi_card", map[string]any{"Brand": brandName(v.Kind), "Addr": devices.Clean(hostOf(v.Addr), 40)})
}
