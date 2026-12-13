package telegram

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"runtime/debug"
	"strconv"
	"strings"
	"time"

	"github.com/go-telegram/bot/models"

	"github.com/Octanium91/home-bot-go/internal/domain"
	"github.com/Octanium91/home-bot-go/internal/fsm"
	"github.com/Octanium91/home-bot-go/internal/inverter/discovery"
	"github.com/Octanium91/home-bot-go/internal/service"
)

// discovery.go implements the inverter discovery and setup steps shared by
// the onboarding wizard and /rescan:
//
//	(onb_inv_ask ─onb:inv:yes─►) onb_discovery ──onb:dev:<idx>──► (onb_inv_serial) ─► onb_inv_power ─► onb_inv_threshold ─► onb_inv_alerts ─► finish
//	     │  onb:dev:manual ─► onb_inv_manual_host ─► onb_inv_manual_protocol ─► (onb_inv_serial) ─┘
//	     └─ onb:dev:none ─► finish
//
// The network scan itself runs in a goroutine with its own timeout; when it
// finishes it hands the result to the onb_discovery handler through a
// synthetic callback (cbScanDone) so the session is updated under the
// user's FSM lock and the "scanning…" message is edited into the device
// list. The chosen endpoint and the created inverter id are kept in the
// session so the remaining steps survive a restart.

const (
	// scanTimeout bounds one network scan (independent of the update context).
	scanTimeout = 90 * time.Second
	// cbScanDone is the synthetic callback data the scan goroutine dispatches
	// into the onb_discovery state; Telegram never sends it.
	cbScanDone = "onb:scan:done"
	// cbOnbDevBack returns from the serial / manual steps to the device list.
	cbOnbDevBack = cbOnbDev + "back"
	// maxDeviceButtons caps the number of pick buttons (the text lists all).
	maxDeviceButtons = 20
	// defaultBatteryLowPct is offered by the threshold step's button.
	defaultBatteryLowPct = service.DefaultBatteryLowPct
	// Rated power range accepted from the user (watts).
	minRatedPowerW = 500
	maxRatedPowerW = 200_000
)

// Session keys of the discovery steps.
const (
	keyDevices   = "devices"    // JSON array of domain.DiscoveredDevice
	keyScanError = "scan_error" // kind of the last scan failure (scanErr*)
	keyInvHost   = "inv_host"
	keyInvPort   = "inv_port"
	keyInvProto  = "inv_proto"
	keyInvSerial = "inv_serial"
	keyInvID     = "inv_id" // id of the inverter created in this dialogue
)

// Kinds of scan failure kept in the session under keyScanError. The kind is
// language independent so that the prompt can be rendered again in the
// current language (the wizard allows /language at any step); the error
// itself cannot be reconstructed from a string, so it is classified once
// (scanErrorKind) and mapped back to a representative error for rendering
// (scanErrorOfKind).
const (
	scanErrNoTargets   = "no_targets"
	scanErrDisabled    = "disabled"
	scanErrUnreachable = "unreachable"
	scanErrTimeout     = "timeout"
	scanErrGeneric     = "generic"
)

// errScanFailed stands for every scan failure without a dedicated message.
var errScanFailed = errors.New("telegram: network scan failed")

// scanErrorKind classifies a scan failure for the session.
func scanErrorKind(err error) string {
	switch {
	case errors.Is(err, discovery.ErrNoTargets):
		return scanErrNoTargets
	case errors.Is(err, domain.ErrFeatureDisabled):
		return scanErrDisabled
	case errors.Is(err, domain.ErrDeviceUnreachable):
		return scanErrUnreachable
	case errors.Is(err, context.DeadlineExceeded):
		return scanErrTimeout
	default:
		return scanErrGeneric
	}
}

// scanErrorOfKind returns an error that scanErrorText renders like the
// failure the kind was derived from.
func scanErrorOfKind(kind string) error {
	switch kind {
	case scanErrNoTargets:
		return discovery.ErrNoTargets
	case scanErrDisabled:
		return domain.ErrFeatureDisabled
	case scanErrUnreachable:
		return domain.ErrDeviceUnreachable
	case scanErrTimeout:
		return context.DeadlineExceeded
	default:
		return errScanFailed
	}
}

// startScan sends the "scanning…" placeholder and runs the discovery in the
// background. A second scan for the same user is refused while one runs.
func (b *Bot) startScan(ctx context.Context, c *call) {
	if !b.scans.begin(c.actor.ID) {
		b.replyT(ctx, c, "bot.scan.running")
		return
	}
	msg, err := b.sendMarkup(ctx, c.chatID, b.t(c.lang, "bot.scan.started"), nil)
	if err != nil {
		b.log.Warn("telegram: send scan placeholder", "chat", c.chatID, "err", err)
	}
	msgID := 0
	if msg != nil {
		msgID = msg.ID
	}
	go b.runScan(c.actor, c.lang, c.chatID, msgID)
}

// runScan performs the scan (own context, scanTimeout) and delivers the
// result to the dialogue. It runs in its own goroutine.
func (b *Bot) runScan(user *domain.User, lang domain.Language, chatID int64, msgID int) {
	defer func() {
		if r := recover(); r != nil {
			b.log.Error("telegram: scan goroutine panicked", "panic", r, "stack", string(debug.Stack()))
			b.scans.finish(user.ID, nil, fmt.Errorf("scan panicked: %v", r))
		}
	}()
	sctx, cancel := context.WithTimeout(context.Background(), scanTimeout)
	devs, err := b.deps.Inverters.Scan(sctx)
	cancel()
	b.scans.finish(user.ID, devs, err)
	b.log.Info("telegram: network scan finished", "user", user.ID, "devices", len(devs), "err", err)

	ctx, hcancel := context.WithTimeout(context.Background(), handlerTimeout)
	defer hcancel()
	// Only the superuser scans: they act in their own home.
	c := b.newCall(user, user, input{kind: inputCallback, chatID: chatID, messageID: msgID, data: cbScanDone})
	c.lang = lang
	// Dispatch takes the user's FSM lock, so it waits for the transition into
	// onb_discovery made by the handler that started this scan (a scan that
	// finishes faster than the transition is persisted must not be lost).
	// Every other state ignores the synthetic event (see withCall).
	handled, derr := b.fsm.Dispatch(ctx, user.ID, c.event())
	if derr != nil {
		b.reportError(ctx, c, derr)
		return
	}
	if handled && c.scanDelivered {
		return
	}
	// The dialogue moved on (cancelled, reset, manual entry): still replace
	// the placeholder so the message does not stay at "scanning…" forever.
	text, _ := b.scanResult(lang, devs, err, false)
	b.edit(ctx, c, text, nil)
}

// scanResult renders the outcome of a scan: the device list (numbered, one
// line each) or the failure, plus the pick / rescan / manual / skip buttons
// when withButtons is set.
func (b *Bot) scanResult(lang domain.Language, devs []domain.DiscoveredDevice, err error, withButtons bool) (string, *models.InlineKeyboardMarkup) {
	var text string
	switch {
	case err != nil:
		text = b.scanErrorText(lang, err)
	case len(devs) == 0:
		text = b.t(lang, "bot.scan.none_found")
	default:
		var sb strings.Builder
		sb.WriteString(b.n(lang, "bot.scan.found", len(devs)))
		sb.WriteString("\n\n")
		for i, d := range devs {
			sb.WriteString(b.deviceLine(lang, i+1, d))
			sb.WriteByte('\n')
		}
		sb.WriteString("\n")
		sb.WriteString(b.t(lang, "bot.scan.pick"))
		text = sb.String()
	}
	if !withButtons {
		return text, nil
	}
	return text, b.deviceKeyboard(lang, devs)
}

// scanErrorText translates a scan failure.
func (b *Bot) scanErrorText(lang domain.Language, err error) string {
	switch {
	case errors.Is(err, discovery.ErrNoTargets):
		return b.t(lang, "bot.scan.no_targets")
	case errors.Is(err, domain.ErrFeatureDisabled):
		return b.t(lang, "bot.scan.disabled")
	default:
		return b.t(lang, "bot.scan.failed", map[string]any{"Error": b.errorMessage(lang, err)})
	}
}

// deviceLine formats one discovered device for the list.
func (b *Bot) deviceLine(lang domain.Language, n int, d domain.DiscoveredDevice) string {
	data := map[string]any{
		"N":        n,
		"Address":  d.Address(),
		"Protocol": b.protocolName(lang, d.Protocol),
	}
	if d.Info != nil {
		model := strings.TrimSpace(d.Info.Model)
		if model == "" {
			model = service.DefaultInverterName
		}
		data["Model"] = model
		data["Serial"] = d.Info.Serial
		data["Watts"] = d.Info.RatedPowerW
		return b.t(lang, "bot.scan.dev_ok", data)
	}
	data["Error"] = b.deviceError(lang, d.Error)
	return b.t(lang, "bot.scan.dev_err", data)
}

// Diagnostics the scanner puts into DiscoveredDevice.Error for a host that
// could not be identified (internal/inverter/discovery describe()), besides
// the exported ReasonLoggerSerialRequired / ReasonPortClosed. They are
// matched here so that the device list is fully translated; a diagnostic
// the scanner adds later falls back to bot.scan.err_unknown.
const (
	scanReasonCancelled       = "cancelled"
	scanReasonTimeout         = "no response (timeout)"
	scanReasonConnectPrefix   = "connection failed: "
	scanReasonModbusExcPrefix = "modbus exception "
)

// deviceError translates a scanner reason; anything unrecognised is
// reported as "could not identify" rather than shown in English.
func (b *Bot) deviceError(lang domain.Language, reason string) string {
	switch reason {
	case discovery.ReasonLoggerSerialRequired:
		return b.t(lang, "bot.scan.err_serial")
	case discovery.ReasonPortClosed:
		return b.t(lang, "bot.scan.err_port_closed")
	case scanReasonCancelled:
		return b.t(lang, "bot.scan.err_cancelled")
	case scanReasonTimeout:
		return b.t(lang, "bot.scan.err_timeout")
	}
	switch {
	case strings.HasPrefix(reason, scanReasonConnectPrefix):
		return b.t(lang, "bot.scan.err_connect")
	case strings.HasPrefix(reason, scanReasonModbusExcPrefix):
		// The remainder is "0x<code> (function 0x<fn>)"; the exception code
		// is what the user can act on.
		code, _, _ := strings.Cut(strings.TrimSpace(strings.TrimPrefix(reason, scanReasonModbusExcPrefix)), " ")
		return b.t(lang, "bot.scan.err_modbus", map[string]any{"Code": code})
	}
	return b.t(lang, "bot.scan.err_unknown")
}

// protocolName returns the localized protocol label.
func (b *Bot) protocolName(lang domain.Language, p domain.Protocol) string {
	switch p {
	case domain.ProtocolSolarmanV5:
		return b.t(lang, "bot.inv.proto.solarman_v5")
	case domain.ProtocolModbusTCP:
		return b.t(lang, "bot.inv.proto.modbus_tcp")
	}
	return string(p)
}

// deviceKeyboard builds the pick buttons ("onb:dev:<idx>") followed by the
// rescan / manual / skip rows.
func (b *Bot) deviceKeyboard(lang domain.Language, devs []domain.DiscoveredDevice) *models.InlineKeyboardMarkup {
	var rows [][]models.InlineKeyboardButton
	for i, d := range devs {
		if i >= maxDeviceButtons {
			break
		}
		label := d.Address()
		if d.Info != nil && strings.TrimSpace(d.Info.Model) != "" {
			label = strings.TrimSpace(d.Info.Model) + " (" + d.Host + ")"
		}
		rows = append(rows, row(btn(fmt.Sprintf("%d. %s", i+1, label), cbOnbDev+strconv.Itoa(i))))
	}
	rows = append(rows, b.scanChoiceRows(lang)...)
	return keyboard(rows...)
}

// scanChoiceRows are the rescan / manual entry / skip buttons.
func (b *Bot) scanChoiceRows(lang domain.Language) [][]models.InlineKeyboardButton {
	return [][]models.InlineKeyboardButton{
		row(btn(b.t(lang, "bot.scan.btn_rescan"), cbOnbDev+"rescan"),
			btn(b.t(lang, "bot.scan.btn_manual"), cbOnbDev+"manual")),
		row(btn(b.t(lang, "bot.scan.btn_skip"), cbOnbDev+"none")),
	}
}

// sessionDevices decodes the devices stored by the scan-done handler.
func sessionDevices(s *fsm.Session) []domain.DiscoveredDevice {
	raw := s.String(keyDevices)
	if raw == "" {
		return nil
	}
	var devs []domain.DiscoveredDevice
	if err := json.Unmarshal([]byte(raw), &devs); err != nil {
		return nil
	}
	return devs
}

// sessionEndpoint returns the endpoint chosen or typed in this dialogue.
func sessionEndpoint(s *fsm.Session) (host string, port int, proto domain.Protocol, serial uint32) {
	return s.String(keyInvHost), s.Int(keyInvPort), domain.Protocol(s.String(keyInvProto)), uint32(s.Int64(keyInvSerial))
}

// sessionInverter loads the inverter created in this dialogue.
func (b *Bot) sessionInverter(ctx context.Context, c *call, s *fsm.Session) (*domain.Inverter, error) {
	id := s.Int64(keyInvID)
	if id == 0 {
		return nil, fmt.Errorf("telegram: no inverter in session: %w", domain.ErrNotFound)
	}
	return b.deps.Inverters.Get(ctx, c.home.ID, id)
}

// promptInverterStep sends the prompt of one discovery / setup step.
func (b *Bot) promptInverterStep(ctx context.Context, c *call, s *fsm.Session, state fsm.State) {
	lang := c.lang
	host, port, _, _ := sessionEndpoint(s)
	address := net.JoinHostPort(host, strconv.Itoa(port))
	back := b.backRow(lang, cbOnbDevBack)
	// The question, the part of the wizard on top of it.
	ask := func(text string, kb *models.InlineKeyboardMarkup) {
		b.reply(ctx, c, b.stepHead(lang, s, state)+text, kb)
	}
	switch state {
	case stOnbDiscovery:
		switch {
		case s.String(keyScanError) != "":
			ask(b.scanErrorText(lang, scanErrorOfKind(s.String(keyScanError))), keyboard(b.scanChoiceRows(lang)...))
		case s.Has(keyDevices):
			ask(b.scanResult(lang, sessionDevices(s), nil, true))
		default:
			if _, running := b.scans.get(c.actor.ID); running {
				b.replyT(ctx, c, "bot.scan.running")
				return
			}
			ask(b.t(lang, "bot.scan.none_yet"), keyboard(b.scanChoiceRows(lang)...))
		}
	case stOnbInvSerial:
		ask(b.t(lang, "bot.inv.serial_prompt", map[string]any{"Address": address}), keyboard(back))
	case stOnbInvManualHost:
		ask(b.t(lang, "bot.inv.manual_host"), keyboard(back))
	case stOnbInvManualProtocol:
		ask(b.t(lang, "bot.inv.manual_protocol", map[string]any{"Host": host}), b.protocolKeyboard(lang, cbOnbProto, back))
	case stOnbInvPower:
		name := ""
		if inv, err := b.sessionInverter(ctx, c, s); err == nil {
			name = inv.Name
		}
		ask(b.t(lang, "bot.inv.power_prompt", map[string]any{"Name": name, "Min": minRatedPowerW, "Max": maxRatedPowerW}),
			keyboard(row(btn(b.t(lang, "core.skip"), cbOnbPowerSkip))))
	case stOnbInvThreshold:
		pcts := make([]models.InlineKeyboardButton, 0, len(quickThresholds))
		for _, p := range quickThresholds {
			pcts = append(pcts, btn(strconv.Itoa(p)+"%", cbOnbThr+strconv.Itoa(p)))
		}
		ask(b.t(lang, "bot.inv.threshold_prompt"), keyboard(pcts))
	case stOnbInvAlerts:
		// The usual alerts are on (domain.DefaultAlertSettings): kept with a tap,
		// or picked in groups.
		ask(b.t(lang, "bot.onb.alerts_default"), keyboard(row(
			btn(b.t(lang, "bot.onb.btn_alerts_keep"), cbOnbAlert+"done"),
			btn(b.t(lang, "bot.onb.btn_alerts_pick"), cbOnbAlert+"pick"))))
	}
}

// wizardAlerts renders the alerts of the inverter of the wizard in groups
// ("onb:ag:<group>") with Done.
func (b *Bot) wizardAlerts(ctx context.Context, c *call, s *fsm.Session) (string, *models.InlineKeyboardMarkup, error) {
	inv, err := b.sessionInverter(ctx, c, s)
	if err != nil {
		return "", nil, err
	}
	alerts, err := b.deps.Inverters.Alerts(ctx, c.home.ID, inv.ID)
	if err != nil {
		return "", nil, err
	}
	rows := append(b.alertGroupRows(c.lang, alerts, cbOnbAlertGroup), row(btn(b.t(c.lang, "core.done"), cbOnbAlert+"done")))
	return b.t(c.lang, "bot.onb.alerts_pick", map[string]any{"Name": inv.Name}), keyboard(rows...), nil
}

// gotoInvStep sends the prompt of state and returns it as the next state.
func (b *Bot) gotoInvStep(ctx context.Context, c *call, s *fsm.Session, state fsm.State) (fsm.State, error) {
	b.promptInverterStep(ctx, c, s, state)
	return state, nil
}

// repeatInvStep answers an unexpected input by repeating the current prompt.
func (b *Bot) repeatInvStep(ctx context.Context, c *call, s *fsm.Session) (fsm.State, error) {
	b.answer(ctx, c, b.t(c.lang, "core.invalid_choice"), false)
	if c.in.kind != inputCallback {
		b.replyT(ctx, c, "core.invalid_choice")
	}
	b.promptInverterStep(ctx, c, s, s.State)
	return s.State, nil
}

// stDiscovery handles the device list: the synthetic scan-done event, the
// pick buttons and the rescan / manual / none choices. While the scan is
// running every other input is answered with "still scanning".
func (b *Bot) stDiscovery(ctx context.Context, c *call, s *fsm.Session, ev fsm.Event) (fsm.State, error) {
	if ev.Kind == fsm.EventCallback {
		switch {
		case ev.Data == cbScanDone:
			c.scanDelivered = true
			devs, err, _ := b.scans.result(c.actor.ID)
			s.Del(keyDevices)
			s.Del(keyScanError)
			if err != nil {
				s.Set(keyScanError, scanErrorKind(err))
			} else if raw, jerr := json.Marshal(devs); jerr == nil {
				s.Set(keyDevices, string(raw))
			}
			text, kb := b.scanResult(c.lang, devs, err, true)
			b.edit(ctx, c, text, kb)
			return s.State, nil
		case strings.HasPrefix(ev.Data, cbOnbDev):
			return b.pickDevice(ctx, c, s, strings.TrimPrefix(ev.Data, cbOnbDev))
		}
	}
	if _, running := b.scans.get(c.actor.ID); running {
		b.answer(ctx, c, b.t(c.lang, "bot.scan.running"), false)
		b.replyT(ctx, c, "bot.scan.running")
		return s.State, nil
	}
	return b.repeatInvStep(ctx, c, s)
}

// pickDevice handles "onb:dev:<arg>".
func (b *Bot) pickDevice(ctx context.Context, c *call, s *fsm.Session, arg string) (fsm.State, error) {
	switch arg {
	case "rescan":
		s.Del(keyDevices)
		s.Del(keyScanError)
		b.answer(ctx, c, "", false)
		b.dropKeyboard(ctx, c)
		b.startScan(ctx, c)
		return s.State, nil
	case "manual":
		b.answer(ctx, c, "", false)
		b.dropKeyboard(ctx, c)
		return b.gotoInvStep(ctx, c, s, stOnbInvManualHost)
	case "none":
		b.answer(ctx, c, "", false)
		b.dropKeyboard(ctx, c)
		return b.finishInverterFlow(ctx, c, s)
	case "back":
		b.answer(ctx, c, "", false)
		return b.gotoInvStep(ctx, c, s, stOnbDiscovery)
	}
	idx, err := strconv.Atoi(arg)
	devs := sessionDevices(s)
	if err != nil || idx < 0 || idx >= len(devs) {
		b.answer(ctx, c, "", false)
		b.reply(ctx, c, b.t(c.lang, "bot.scan.expired"), keyboard(b.scanChoiceRows(c.lang)...))
		return s.State, nil
	}
	dev := devs[idx]
	serial := dev.LoggerSerial
	if serial == 0 && dev.Info != nil {
		serial = dev.Info.LoggerSerial
	}
	s.Set(keyInvHost, dev.Host)
	s.Set(keyInvPort, dev.Port)
	s.Set(keyInvProto, string(dev.Protocol))
	s.Set(keyInvSerial, int64(serial))
	b.answer(ctx, c, "", false)
	if dev.Protocol == domain.ProtocolSolarmanV5 && serial == 0 {
		// The logger did not answer UDP discovery: ask for the serial, then
		// probe and add the device from the serial step.
		return b.gotoInvStep(ctx, c, s, stOnbInvSerial)
	}
	inv, err := b.deps.Inverters.AddDiscovered(ctx, c.home.ID, dev, "")
	return b.afterAdd(ctx, c, s, inv, err)
}

// afterAdd continues after an attempt to store an inverter: duplicates send
// the user back to the list, other errors are reported, and on success the
// rated power step is skipped when the registers reported the value.
//
// The monitor is reloaded right away so that polling starts as soon as the
// row exists; the remaining steps (rated power, threshold) only change
// evaluation parameters, which the monitor picks up on the next Reload
// (finishInverterFlow) by restarting the poller with its persisted state.
// This way an inverter added through /rescan is monitored even when the
// user abandons the dialogue before the alert toggles.
func (b *Bot) afterAdd(ctx context.Context, c *call, s *fsm.Session, inv *domain.Inverter, err error) (fsm.State, error) {
	if errors.Is(err, service.ErrInverterMoved) {
		// An inverter of the home at a new address: moved, nothing to set.
		b.dropKeyboard(ctx, c)
		b.reloadMonitor(ctx, c)
		b.replyT(ctx, c, "bot.inv.moved", map[string]any{"Name": inv.Name, "Address": inv.Address()})
		if s.String(keyFlow) == flowRescan {
			return fsm.StateIdle, nil
		}
		return b.gotoInvStep(ctx, c, s, stOnbDiscovery)
	}
	if err != nil {
		if service.ValidationReason(err) == service.ReasonAlreadyExists {
			b.replyT(ctx, c, "bot.validation.already_exists")
			return b.gotoInvStep(ctx, c, s, stOnbDiscovery)
		}
		return s.State, err
	}
	b.dropKeyboard(ctx, c)
	s.Set(keyInvID, inv.ID)
	b.reloadMonitor(ctx, c)
	b.replyT(ctx, c, "bot.inv.added", map[string]any{"Name": inv.Name, "Address": inv.Address()})
	if inv.RatedPowerW <= 0 {
		return b.gotoInvStep(ctx, c, s, stOnbInvPower)
	}
	b.replyT(ctx, c, "bot.inv.power_detected", map[string]any{"Watts": inv.RatedPowerW})
	return b.gotoInvStep(ctx, c, s, stOnbInvThreshold)
}

// stInvSerial asks for the Solarman logger serial, then probes and adds the
// endpoint kept in the session.
func (b *Bot) stInvSerial(ctx context.Context, c *call, s *fsm.Session, ev fsm.Event) (fsm.State, error) {
	if ev.Kind == fsm.EventCallback && ev.Data == cbOnbDevBack {
		b.answer(ctx, c, "", false)
		return b.gotoInvStep(ctx, c, s, stOnbDiscovery)
	}
	if ev.Kind != fsm.EventText {
		return b.repeatInvStep(ctx, c, s)
	}
	serial, ok := parseSerial(ev.Text)
	if !ok {
		b.replyT(ctx, c, "bot.inv.bad_serial")
		return s.State, nil
	}
	s.Set(keyInvSerial, int64(serial))
	host, port, proto, _ := sessionEndpoint(s)
	if !proto.Valid() {
		proto = domain.ProtocolSolarmanV5
	}
	b.typing(ctx, c.chatID)
	inv, err := b.deps.Inverters.AddManual(ctx, c.home.ID, host, port, proto, serial, "")
	if err != nil && service.IsUnreachable(err) {
		b.reply(ctx, c, b.t(c.lang, "bot.inv.unreachable", map[string]any{"Address": net.JoinHostPort(host, strconv.Itoa(port))}),
			keyboard(b.backRow(c.lang, cbOnbDevBack)))
		return s.State, nil
	}
	return b.afterAdd(ctx, c, s, inv, err)
}

// stInvManualHost parses "host" or "host:port".
func (b *Bot) stInvManualHost(ctx context.Context, c *call, s *fsm.Session, ev fsm.Event) (fsm.State, error) {
	if ev.Kind == fsm.EventCallback && ev.Data == cbOnbDevBack {
		b.answer(ctx, c, "", false)
		return b.gotoInvStep(ctx, c, s, stOnbDiscovery)
	}
	if ev.Kind != fsm.EventText {
		return b.repeatInvStep(ctx, c, s)
	}
	host, port, ok := parseHostPort(ev.Text)
	if !ok {
		b.replyT(ctx, c, "bot.inv.bad_host")
		return s.State, nil
	}
	s.Set(keyInvHost, host)
	s.Set(keyInvPort, port)
	s.Set(keyInvSerial, 0)
	return b.gotoInvStep(ctx, c, s, stOnbInvManualProtocol)
}

// stInvManualProtocol handles "onb:proto:<protocol>" and probes the manual
// endpoint (Solarman first asks for the logger serial).
func (b *Bot) stInvManualProtocol(ctx context.Context, c *call, s *fsm.Session, ev fsm.Event) (fsm.State, error) {
	if ev.Kind != fsm.EventCallback {
		return b.repeatInvStep(ctx, c, s)
	}
	if ev.Data == cbOnbDevBack {
		b.answer(ctx, c, "", false)
		return b.gotoInvStep(ctx, c, s, stOnbDiscovery)
	}
	if !strings.HasPrefix(ev.Data, cbOnbProto) {
		return b.repeatInvStep(ctx, c, s)
	}
	proto := domain.Protocol(strings.TrimPrefix(ev.Data, cbOnbProto))
	if !proto.Valid() {
		b.answer(ctx, c, b.t(c.lang, "core.invalid_choice"), false)
		return s.State, nil
	}
	host, port, _, _ := sessionEndpoint(s)
	if port == 0 {
		port = proto.DefaultPort()
	}
	s.Set(keyInvProto, string(proto))
	s.Set(keyInvPort, port)
	address := net.JoinHostPort(host, strconv.Itoa(port))
	b.answer(ctx, c, "", false)
	b.edit(ctx, c, b.t(c.lang, "bot.inv.proto_set", map[string]any{"Address": address, "Protocol": b.protocolName(c.lang, proto)}), nil)
	if proto == domain.ProtocolSolarmanV5 {
		return b.gotoInvStep(ctx, c, s, stOnbInvSerial)
	}
	b.typing(ctx, c.chatID)
	inv, err := b.deps.Inverters.AddManual(ctx, c.home.ID, host, port, proto, 0, "")
	if err != nil && service.IsUnreachable(err) {
		b.replyT(ctx, c, "bot.inv.unreachable", map[string]any{"Address": address})
		return b.gotoInvStep(ctx, c, s, stOnbInvManualHost)
	}
	return b.afterAdd(ctx, c, s, inv, err)
}

// stInvPower asks for the nominal power when the registers did not report it.
func (b *Bot) stInvPower(ctx context.Context, c *call, s *fsm.Session, ev fsm.Event) (fsm.State, error) {
	if ev.Kind == fsm.EventCallback && ev.Data == cbOnbPowerSkip {
		b.answer(ctx, c, "", false)
		b.edit(ctx, c, b.t(c.lang, "bot.inv.power_skipped"), nil)
		return b.gotoInvStep(ctx, c, s, stOnbInvThreshold)
	}
	if ev.Kind != fsm.EventText {
		return b.repeatInvStep(ctx, c, s)
	}
	watts, ok := parseWatts(ev.Text)
	if !ok || watts < minRatedPowerW || watts > maxRatedPowerW {
		return s.State, &service.ValidationError{Reason: service.ReasonRatedPower}
	}
	if err := b.deps.Inverters.SetRatedPower(ctx, c.home.ID, s.Int64(keyInvID), watts); err != nil {
		return s.State, err
	}
	b.replyT(ctx, c, "bot.inv.power_saved", map[string]any{"Watts": watts})
	return b.gotoInvStep(ctx, c, s, stOnbInvThreshold)
}

// stInvThreshold takes the battery-low percentage: a button
// ("onb:thr:<pct>", "default" of an earlier version) or a typed 1..99.
func (b *Bot) stInvThreshold(ctx context.Context, c *call, s *fsm.Session, ev fsm.Event) (fsm.State, error) {
	var pct int
	switch {
	case ev.Kind == fsm.EventCallback && strings.HasPrefix(ev.Data, cbOnbThr):
		pct = defaultBatteryLowPct
		if ev.Data != cbOnbThrDefault {
			p, err := strconv.Atoi(strings.TrimPrefix(ev.Data, cbOnbThr))
			if err != nil || p < 1 || p > 99 {
				return b.repeatInvStep(ctx, c, s)
			}
			pct = p
		}
	case ev.Kind == fsm.EventText:
		p, ok := parseInt(strings.TrimSuffix(strings.TrimSpace(ev.Text), "%"))
		if !ok || p < 1 || p > 99 {
			return s.State, &service.ValidationError{Reason: service.ReasonBatteryThreshold}
		}
		pct = p
	default:
		return b.repeatInvStep(ctx, c, s)
	}
	if err := b.deps.Inverters.SetBatteryThreshold(ctx, c.home.ID, s.Int64(keyInvID), pct); err != nil {
		return s.State, err
	}
	// The question of a button becomes the receipt; a typed answer gets one.
	b.answer(ctx, c, "", false)
	b.edit(ctx, c, b.t(c.lang, "bot.inv.threshold_saved", map[string]any{"Pct": pct}), nil)
	return b.gotoInvStep(ctx, c, s, stOnbInvAlerts)
}

// stInvAlerts keeps every alert ("onb:alert:done") or shows them in groups
// ("onb:alert:pick"), each group switched by "onb:ag:<group>" (the toggle
// of one alert, "onb:alert:<event>", of an earlier version as well).
func (b *Bot) stInvAlerts(ctx context.Context, c *call, s *fsm.Session, ev fsm.Event) (fsm.State, error) {
	if ev.Kind != fsm.EventCallback {
		return b.repeatInvStep(ctx, c, s)
	}
	switch {
	case ev.Data == cbOnbAlert+"done":
		b.answer(ctx, c, "", false)
		b.edit(ctx, c, b.t(c.lang, "bot.inv.alerts_saved"), nil)
		return b.finishInverterFlow(ctx, c, s)
	case ev.Data == cbOnbAlert+"pick":
	case strings.HasPrefix(ev.Data, cbOnbAlertGroup):
		inv, err := b.sessionInverter(ctx, c, s)
		if err != nil {
			return s.State, err
		}
		if err := b.toggleAlertGroup(ctx, c, inv, strings.TrimPrefix(ev.Data, cbOnbAlertGroup)); err != nil {
			return s.State, err
		}
	case strings.HasPrefix(ev.Data, cbOnbAlert):
		event := domain.EventType(strings.TrimPrefix(ev.Data, cbOnbAlert))
		if _, err := b.deps.Inverters.ToggleAlert(ctx, c.home.ID, s.Int64(keyInvID), event); err != nil {
			return s.State, err
		}
	default:
		return b.repeatInvStep(ctx, c, s)
	}
	text, kb, err := b.wizardAlerts(ctx, c, s)
	if err != nil {
		return s.State, err
	}
	b.answer(ctx, c, "", false)
	b.edit(ctx, c, b.stepHead(c.lang, s, s.State)+text, kb)
	return s.State, nil
}

// finishInverterFlow ends the shared steps: /rescan reports the outcome and
// reloads the monitor, the wizard completes the onboarding.
func (b *Bot) finishInverterFlow(ctx context.Context, c *call, s *fsm.Session) (fsm.State, error) {
	invID := s.Int64(keyInvID)
	if s.String(keyFlow) == flowRescan {
		if err := b.deps.Monitor.Reload(ctx); err != nil {
			b.log.Warn("telegram: monitor reload after rescan", "user", c.home.ID, "err", err)
		}
		if invID == 0 {
			b.replyT(ctx, c, "bot.rescan.nothing")
			return fsm.StateIdle, nil
		}
		name := ""
		if inv, err := b.deps.Inverters.Get(ctx, c.home.ID, invID); err == nil {
			name = inv.Name
		}
		b.replyT(ctx, c, "bot.rescan.added", map[string]any{"Name": name})
		return fsm.StateIdle, nil
	}
	if invID == 0 {
		b.replyT(ctx, c, "bot.onb.no_inverter")
	}
	if err := b.finishOnboarding(ctx, c); err != nil {
		return s.State, err
	}
	return fsm.StateIdle, nil
}

// cmdRescan starts the discovery dialogue for an onboarded user; devices
// found are added next to the existing ones.
func (b *Bot) cmdRescan(ctx context.Context, c *call) {
	if err := b.fsm.Start(ctx, c.actor.ID, stOnbDiscovery, map[string]any{keyFlow: flowRescan}); err != nil {
		b.reportError(ctx, c, err)
		return
	}
	b.startScan(ctx, c)
}

// parseSerial parses a Solarman logger serial (decimal, fits uint32, > 0).
func parseSerial(text string) (uint32, bool) {
	text = strings.TrimSpace(text)
	n, err := strconv.ParseUint(text, 10, 32)
	if err != nil || n == 0 {
		return 0, false
	}
	return uint32(n), true
}

// parseHostPort accepts "host" or "host:port" ("[v6]:port" as well); port
// 0 means "use the protocol default".
func parseHostPort(text string) (host string, port int, ok bool) {
	text = strings.TrimSpace(text)
	if text == "" || strings.ContainsAny(text, " \t/") {
		return "", 0, false
	}
	if strings.Count(text, ":") == 0 {
		return text, 0, true
	}
	h, p, err := net.SplitHostPort(text)
	if err != nil {
		// A bare IPv6 address without a port.
		if ip := net.ParseIP(text); ip != nil {
			return text, 0, true
		}
		return "", 0, false
	}
	n, err := strconv.Atoi(p)
	if err != nil || n < 1 || n > 65535 || h == "" {
		return "", 0, false
	}
	return h, n, true
}

// parseWatts parses "6000", "6000 W", "6 kW", "6.5kw" into watts.
func parseWatts(text string) (int, bool) {
	t := strings.ToLower(strings.TrimSpace(text))
	t = strings.ReplaceAll(t, " ", "")
	t = strings.ReplaceAll(t, " ", "")
	mult := 1.0
	switch {
	case strings.HasSuffix(t, "kw"):
		mult = 1000
		t = strings.TrimSuffix(t, "kw")
	case strings.HasSuffix(t, "w"):
		t = strings.TrimSuffix(t, "w")
	}
	v, err := domain.ParseFloat(t)
	if err != nil || v <= 0 {
		return 0, false
	}
	return int(v*mult + 0.5), true
}
