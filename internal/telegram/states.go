package telegram

import (
	"context"
	"errors"
	"strings"

	"github.com/go-telegram/bot/models"

	"github.com/Octanium91/home-bot-go/internal/fsm"
)

// Dialogue states owned by this package. The onboarding names follow
// docs/ARCHITECTURE.md section 3 exactly; the others are grouped by the
// dialogue they belong to.
const (
	// --- cold-start wizard (onboarding.go) --------------------------------
	stOnbLanguage fsm.State = "onb_language"
	// the city and the address are no longer asked: a session left at them
	// by an earlier version goes on at the currency
	stOnbCity         fsm.State = "onb_city"
	stOnbAddress      fsm.State = "onb_address"
	stOnbRentAsk      fsm.State = "onb_rent_ask"
	stOnbRentAmount   fsm.State = "onb_rent_amount"
	stOnbRentCurrency fsm.State = "onb_rent_currency"
	stOnbRentDay      fsm.State = "onb_rent_day"
	stOnbRentRemind   fsm.State = "onb_rent_remind"
	stOnbMeters       fsm.State = "onb_meters"
	stOnbMeterDay     fsm.State = "onb_meter_day"
	stOnbInvAsk       fsm.State = "onb_inv_ask"

	// --- inverter discovery / setup (discovery.go), shared by the wizard
	// and /rescan; the session key keyFlow tells them apart ----------------
	stOnbDiscovery         fsm.State = "onb_discovery"
	stOnbInvSerial         fsm.State = "onb_inv_serial"
	stOnbInvManualHost     fsm.State = "onb_inv_manual_host"
	stOnbInvManualProtocol fsm.State = "onb_inv_manual_protocol"
	stOnbInvPower          fsm.State = "onb_inv_power"
	stOnbInvThreshold      fsm.State = "onb_inv_threshold"
	stOnbInvAlerts         fsm.State = "onb_inv_alerts"

	// --- /reset confirmation (commands.go) --------------------------------
	stResetConfirm fsm.State = "reset_confirm"

	// --- /settings text inputs (settings.go) ------------------------------
	stSettingsCity       fsm.State = "settings_city"
	stSettingsAddress    fsm.State = "settings_address"
	stSettingsRentAmount fsm.State = "settings_rent_amount"
	stSettingsRentDay    fsm.State = "settings_rent_day"
	stSettingsRentRemind fsm.State = "settings_rent_remind"
	// the rent switched on: amount, due day, reminder in turn
	stSettingsRentOnAmount fsm.State = "settings_rent_on_amount"
	stSettingsRentOnDay    fsm.State = "settings_rent_on_day"
	stSettingsRentOnRemind fsm.State = "settings_rent_on_remind"
	stSettingsMeterDay     fsm.State = "settings_meter_day"
	stSettingsMeterRemind  fsm.State = "settings_meter_remind"
	stSettingsNotifyHour   fsm.State = "settings_notify_hour"
	stSettingsTimezone     fsm.State = "settings_timezone"
	stSettingsHistory      fsm.State = "settings_history"
	// photo readers (settings_ocr.go)
	stSettingsOllamaURL   fsm.State = "settings_ollama_url"
	stSettingsOllamaModel fsm.State = "settings_ollama_model"
	stSettingsGeminiKey   fsm.State = "settings_gemini_key"
	stSettingsGeminiModel fsm.State = "settings_gemini_model"
	// stSettingsAssistantModel takes the model of the assistant.
	stSettingsAssistantModel fsm.State = "settings_assistant_model"
	// speech recognition (settings_voice.go)
	stSettingsVoiceURL         fsm.State = "settings_voice_url"
	stSettingsVoiceModel       fsm.State = "settings_voice_model"
	stSettingsVoiceOllamaModel fsm.State = "settings_voice_ollama_model"
	// stSettingsAIPrice takes the price of a model (settings_ai.go).
	stSettingsAIPrice fsm.State = "settings_ai_price"
	stSettingsAILimit fsm.State = "settings_ai_limit"
	// the settings of the bot (settings_bot.go)
	stSettingsBotDB            fsm.State = "settings_bot_db"
	stSettingsBotToken         fsm.State = "settings_bot_token"
	stSettingsBotOllamaTimeout fsm.State = "settings_bot_ollama_timeout"
	stSettingsBotSubnets       fsm.State = "settings_bot_subnets"
	stSettingsBotPorts         fsm.State = "settings_bot_ports"
	stSettingsBotScanTimeout   fsm.State = "settings_bot_scan_timeout"
	stSettingsBotConcurrency   fsm.State = "settings_bot_concurrency"
	stSettingsBotPoll          fsm.State = "settings_bot_poll"
	stSettingsBotProlonged     fsm.State = "settings_bot_prolonged"
	stSettingsBotTimezone      fsm.State = "settings_bot_timezone"

	// --- per-inverter settings inputs (inverters.go) ----------------------
	stSettingsInvName      fsm.State = "settings_inv_name"
	stSettingsInvPower     fsm.State = "settings_inv_power"
	stSettingsInvThreshold fsm.State = "settings_inv_threshold"
	stSettingsInvOverheat  fsm.State = "settings_inv_overheat"
)

// onboardingStates is the set of wizard states: /cancel keeps them (the
// wizard is resumable) and the router re-sends their prompt when a
// not-yet-onboarded user sends something unrelated.
var onboardingStates = map[fsm.State]bool{
	stOnbLanguage: true, stOnbCity: true, stOnbAddress: true, stOnbRentAsk: true,
	stOnbRentAmount: true, stOnbRentCurrency: true, stOnbRentDay: true,
	stOnbRentRemind: true, stOnbMeters: true, stOnbMeterDay: true, stOnbInvAsk: true, stOnbDiscovery: true,
	stOnbInvSerial: true, stOnbInvManualHost: true, stOnbInvManualProtocol: true,
	stOnbInvPower: true, stOnbInvThreshold: true, stOnbInvAlerts: true,
}

// isOnboardingState reports whether s belongs to the cold-start wizard.
func isOnboardingState(s fsm.State) bool { return onboardingStates[s] }

// stateHandler is an fsm.Handler that also receives the per-update call
// (user, language, chat, input). Every dialogue handler in this package has
// this shape; withCall adapts it to the FSM.
type stateHandler func(ctx context.Context, c *call, s *fsm.Session, ev fsm.Event) (fsm.State, error)

// errNoCall is returned when an event reaches a handler without the call
// context (a programming error: every dispatch goes through call.event).
var errNoCall = errors.New("telegram: fsm event without call context")

// photoStates are the dialogue states that take photos themselves: the
// meter dialogue stores them as its meter photos (meters.go), the wait for
// a receipt as the receipt it was said to be, PDF files included
// (receipt_upload.go).
var photoStates = map[fsm.State]bool{stMeterPick: true, stMeterValue: true, stBillReceipt: true}

// statePerm is what a dialogue state needs: the finance dialogues record,
// the settings, the inverter steps (the wizard, /rescan) and the reset
// configure.
func statePerm(st fsm.State) permission {
	name := string(st)
	switch {
	case strings.HasPrefix(name, "bill_"), strings.HasPrefix(name, "meter_input_"), st == stPhotoValue:
		return permRecord
	case strings.HasPrefix(name, "settings_"), strings.HasPrefix(name, "onb_"), strings.HasPrefix(name, "wifi_"), st == stResetConfirm:
		return permConfigure
	}
	return permAll
}

// withCall adapts a stateHandler to fsm.Handler by extracting the call that
// call.event stored in Event.Raw. A photo sent in a dialogue that does not
// take photos is stored like one sent outside any (its card shows up) and
// the dialogue goes on; the wizard of a user not onboarded yet keeps its
// own way with it.
func (b *Bot) withCall(h stateHandler) fsm.Handler {
	return func(ctx context.Context, s *fsm.Session, ev fsm.Event) (fsm.State, error) {
		c := callOf(ev)
		if c == nil {
			return s.State, errNoCall
		}
		if ev.Kind == fsm.EventCallback && ev.Data == cbScanDone && s.State != stOnbDiscovery {
			// A network scan finished after the dialogue moved on: the
			// synthetic event is ignored and runScan edits the placeholder.
			return s.State, nil
		}
		if !c.may(statePerm(s.State)) {
			// The role changed while the dialogue ran: it ends here.
			b.deny(ctx, c)
			return fsm.StateIdle, nil
		}
		// A PDF is a bill whatever the dialogue (no meter photo of the
		// meter dialogue).
		if ev.Kind == fsm.EventPhoto && c.actor.Onboarded && (!photoStates[s.State] || (c.in.pdf && s.State != stBillReceipt)) {
			b.handlePhoto(ctx, c)
			return s.State, nil
		}
		return h(ctx, c, s, ev)
	}
}

// textInput describes a dialogue step that asks for exactly one text value:
// prompt renders the question, apply validates and stores the answer, and
// done runs after a successful apply (typically it shows the menu again).
// Callback presses in such a step are answered with "pick an option" and the
// prompt is repeated; cancellation happens through the global "set:cancel"
// button or /cancel.
type textInput struct {
	prompt func(ctx context.Context, c *call, s *fsm.Session) (string, *models.InlineKeyboardMarkup)
	apply  func(ctx context.Context, c *call, s *fsm.Session, text string) error
	done   func(ctx context.Context, c *call, s *fsm.Session)
	// next, when set, chains another textInput step after a successful
	// apply (its prompt is sent) instead of ending the dialogue.
	next fsm.State
}

// registerTextInput binds a textInput to state.
func (b *Bot) registerTextInput(state fsm.State, in textInput) {
	b.inputs[state] = in
	b.fsm.Register(state, b.withCall(func(ctx context.Context, c *call, s *fsm.Session, ev fsm.Event) (fsm.State, error) {
		if ev.Kind != fsm.EventText {
			b.answer(ctx, c, b.t(c.lang, "core.invalid_choice"), false)
			text, kb := in.prompt(ctx, c, s)
			b.reply(ctx, c, text, kb)
			return s.State, nil
		}
		if err := in.apply(ctx, c, s, ev.Text); err != nil {
			return s.State, err
		}
		if in.next != fsm.StateIdle {
			if nxt, ok := b.inputs[in.next]; ok {
				text, kb := nxt.prompt(ctx, c, s)
				b.reply(ctx, c, text, kb)
			}
			return in.next, nil
		}
		if in.done != nil {
			in.done(ctx, c, s)
		}
		return fsm.StateIdle, nil
	}))
}

// startInput begins a textInput dialogue: it stores data as the session and
// sends the prompt. Any running dialogue of the user is replaced.
func (b *Bot) startInput(ctx context.Context, c *call, state fsm.State, data map[string]any) {
	if err := b.fsm.Start(ctx, c.actor.ID, state, data); err != nil {
		b.reportError(ctx, c, err)
		return
	}
	sess, err := b.fsm.Current(ctx, c.actor.ID)
	if err != nil || sess == nil {
		b.reportError(ctx, c, err)
		return
	}
	in, ok := b.inputs[state]
	if !ok {
		b.reportError(ctx, c, errors.New("telegram: no prompt for state "+string(state)))
		return
	}
	text, kb := in.prompt(ctx, c, sess)
	b.edit(ctx, c, text, kb)
}

// registerStates registers every FSM state handler. It runs once from newBot.
func (b *Bot) registerStates() {
	b.inputs = make(map[fsm.State]textInput)

	// Cold-start wizard (onboarding.go).
	w := b.wizard
	b.fsm.Register(stOnbLanguage, b.withCall(w.stLanguage))
	b.fsm.Register(stOnbCity, b.withCall(w.stLocation))
	b.fsm.Register(stOnbAddress, b.withCall(w.stLocation))
	b.fsm.Register(stOnbRentCurrency, b.withCall(w.withBack(w.stRentCurrency)))
	b.fsm.Register(stOnbRentAsk, b.withCall(w.withBack(w.stRentAsk)))
	b.fsm.Register(stOnbRentAmount, b.withCall(w.withBack(w.stRentAmount)))
	b.fsm.Register(stOnbRentDay, b.withCall(w.withBack(w.stRentDay)))
	b.fsm.Register(stOnbRentRemind, b.withCall(w.withBack(w.stRentRemind)))
	b.fsm.Register(stOnbMeters, b.withCall(w.withBack(w.stMeters)))
	b.fsm.Register(stOnbMeterDay, b.withCall(w.withBack(w.stMeterDay)))
	b.fsm.Register(stOnbInvAsk, b.withCall(w.withBack(w.stInvAsk)))

	// Inverter discovery and setup (discovery.go), shared with /rescan.
	b.fsm.Register(stOnbDiscovery, b.withCall(b.stDiscovery))
	b.fsm.Register(stOnbInvSerial, b.withCall(b.stInvSerial))
	b.fsm.Register(stOnbInvManualHost, b.withCall(b.stInvManualHost))
	b.fsm.Register(stOnbInvManualProtocol, b.withCall(b.stInvManualProtocol))
	b.fsm.Register(stOnbInvPower, b.withCall(b.stInvPower))
	b.fsm.Register(stOnbInvThreshold, b.withCall(b.stInvThreshold))
	b.fsm.Register(stOnbInvAlerts, b.withCall(b.stInvAlerts))

	// /reset confirmation (commands.go).
	b.fsm.Register(stResetConfirm, b.withCall(b.resetConfirm))

	// /settings inputs (settings.go) and per-inverter inputs (inverters.go).
	b.registerSettingsStates()
	b.registerInverterStates()

	// Registration point for the finance dialogues (meter_input_*, bill_*,
	// photo_value): finance.go implements registerFinanceStates.
	b.registerFinanceStates()
}
