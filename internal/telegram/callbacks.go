package telegram

import (
	"context"
	"sort"
	"strings"

	"github.com/Octanium91/home-bot-go/internal/domain"
)

// callbackHandler processes a stateless callback query. arg is the callback
// data with the registered prefix stripped.
type callbackHandler func(ctx context.Context, c *call, arg string)

// callbackEntry is one registered prefix.
type callbackEntry struct {
	prefix string
	fn     callbackHandler
	// perm is what the buttons of the prefix need (access.go).
	perm permission
	// public marks handlers that work before the wizard finished (the
	// language picker); every other prefix is refused until onboarding is
	// complete.
	public bool
}

// callbackRegistry maps callback-data prefixes to handlers. Prefixes may
// overlap ("inv:" and "inv:status:"): lookup always picks the longest match,
// so the shared domain.CBInverterStatus prefix wins over the generic
// inverter menu prefix.
type callbackRegistry struct {
	entries []callbackEntry
}

// newCallbackRegistry creates an empty registry.
func newCallbackRegistry() *callbackRegistry {
	return &callbackRegistry{}
}

// add registers fn for prefix, for the users perm allows. Registering a
// prefix twice panics: it is a programming error that would silently shadow
// a handler.
func (r *callbackRegistry) add(prefix string, fn callbackHandler, perm permission, public bool) {
	if prefix == "" || fn == nil {
		panic("telegram: callback prefix and handler are required")
	}
	for _, e := range r.entries {
		if e.prefix == prefix {
			panic("telegram: duplicate callback prefix " + prefix)
		}
	}
	r.entries = append(r.entries, callbackEntry{prefix: prefix, fn: fn, perm: perm, public: public})
	// Keep the longest prefixes first so lookup can stop at the first match.
	sort.SliceStable(r.entries, func(i, j int) bool {
		return len(r.entries[i].prefix) > len(r.entries[j].prefix)
	})
}

// lookup finds the entry with the longest prefix matching data and returns
// it together with the remaining argument.
func (r *callbackRegistry) lookup(data string) (entry callbackEntry, arg string, ok bool) {
	for _, e := range r.entries {
		if strings.HasPrefix(data, e.prefix) {
			return e, strings.TrimPrefix(data, e.prefix), true
		}
	}
	return callbackEntry{}, "", false
}

// prefixes returns the registered prefixes, longest first (for tests / logs).
func (r *callbackRegistry) prefixes() []string {
	out := make([]string, 0, len(r.entries))
	for _, e := range r.entries {
		out = append(out, e.prefix)
	}
	return out
}

// registerCallbacks fills the registry with every stateless callback prefix
// of the bot. Dialogue-specific callbacks (wizard buttons such as
// "onb:dev:<idx>") are NOT registered here: they reach the FSM handler of
// the current state through Dispatch.
func (b *Bot) registerCallbacks() {
	// Language picker: works before onboarding as well.
	b.callbacks.add(cbLang, b.cbLanguage, permAll, true)

	// Shared prefixes built by the scheduler / monitor (package domain).
	b.callbacks.add(domain.CBInverterStatus, b.cbInverterStatus, permAll, false)
	b.callbacks.add(cbVoltage, b.cbVoltageReport, permAll, false)
	b.callbacks.add(domain.CBRentPaid, b.cbRentPaid, permRecord, false)
	b.callbacks.add(domain.CBRentLater, b.cbRentLater, permRecord, false)
	b.callbacks.add(domain.CBMeterEnter, b.cbMeterEnter, permRecord, false)
	b.callbacks.add(domain.CBMeterSubmit, b.cbMeterSubmit, permRecord, false)
	b.callbacks.add(domain.CBUtilPaid, b.cbUtilPaid, permRecord, false)
	b.callbacks.add(domain.CBUtilLater, b.cbUtilLater, permRecord, false)
	b.callbacks.add(domain.CBUtilSkip, b.cbUtilSkip, permRecord, false)
	b.callbacks.add(domain.CBUtilReceipt, b.cbUtilReceipt, permRecord, false)
	b.callbacks.add(domain.CBPlanDone, b.cbPlanDone, permAll, false)
	b.callbacks.add(domain.CBPlanSnooze, b.cbPlanSnooze, permAll, false)

	// Menus owned by this package.
	b.callbacks.add(cbSet, b.cbSettings, permConfigure, false)
	b.callbacks.add(cbInv, b.cbInverter, permConfigure, false)
	b.callbacks.add(cbUsers, b.cbUsers, permConfigure, false)
	b.callbacks.add(cbReport, b.cbReport, permRecord, false)
	b.callbacks.add(cbHomePrefix, b.cbHome, permAll, false)
	b.callbacks.add(cbHelp, b.cbHelpButton, permAll, false)
	b.callbacks.add(cbMe, b.cbPersonal, permAll, false)
	b.callbacks.add(cbDialog, b.cbDialogSwitch, permAll, false)
	b.callbacks.add(cbAsk, b.cbAskButton, permAll, false)
	b.callbacks.add(cbLists, b.cbList, permAll, false)
	b.callbacks.add(cbDevices, b.cbDevice, permAll, false)
	b.callbacks.add(cbWiFi, b.cbWiFiDevice, permConfigure, false)
	b.callbacks.add(cbSchedules, b.cbSchedule, permAll, false)
	b.callbacks.add(cbChanges, b.cbChangesButton, permAll, false)
	b.callbacks.add(cbUpdates, b.cbUpdatesButton, permConfigure, false)

	// Registration point for the finance handlers (pay:, mtr:, ocr:, ...).
	b.registerFinanceCallbacks()
}
