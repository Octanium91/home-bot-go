package telegram

import (
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"

	"github.com/Octanium91/home-bot-go/internal/domain"
	"github.com/Octanium91/home-bot-go/internal/i18n"
	"github.com/Octanium91/home-bot-go/internal/service"
)

// localesDir is the catalogue directory relative to this package.
const localesDir = "../i18n/locales"

// loadKeys reads the top-level keys of one catalogue file.
func loadKeys(t *testing.T, name string) map[string]struct{} {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(localesDir, name))
	if err != nil {
		t.Fatalf("read %s: %v", name, err)
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(data, &raw); err != nil {
		t.Fatalf("parse %s: %v", name, err)
	}
	keys := make(map[string]struct{}, len(raw))
	for k := range raw {
		keys[k] = struct{}{}
	}
	return keys
}

// TestBotCataloguesConsistent checks that bot.en/uk/ru.json carry the same
// ids and that every id is prefixed with "bot.".
func TestBotCataloguesConsistent(t *testing.T) {
	en := loadKeys(t, "bot.en.json")
	if len(en) == 0 {
		t.Fatal("bot.en.json has no keys")
	}
	for k := range en {
		if !strings.HasPrefix(k, "bot.") {
			t.Errorf("key %q is not prefixed with bot.", k)
		}
	}
	for _, other := range []string{"bot.uk.json", "bot.ru.json"} {
		keys := loadKeys(t, other)
		for k := range en {
			if _, ok := keys[k]; !ok {
				t.Errorf("%s: missing %q", other, k)
			}
		}
		for k := range keys {
			if _, ok := en[k]; !ok {
				t.Errorf("%s: extra key %q not in bot.en.json", other, k)
			}
		}
	}
}

// TestReferencedKeysExist greps the Go sources of this package for "bot.*"
// string literals and checks that every referenced id (including the
// dynamically composed bot.cmd.*, bot.menu.* and bot.validation.* families)
// is defined in the English catalogue and translated in every language.
func TestReferencedKeysExist(t *testing.T) {
	tr, err := i18n.New()
	if err != nil {
		t.Fatalf("i18n.New: %v", err)
	}
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	re := regexp.MustCompile(`"(bot\.[a-z0-9_.]+)"`)
	refs := map[string]struct{}{}
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		src, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		for _, m := range re.FindAllStringSubmatch(string(src), -1) {
			key := m[1]
			if strings.HasSuffix(key, ".") {
				continue // prefix of a composed key, expanded below
			}
			refs[key] = struct{}{}
		}
	}
	for _, cmd := range commandList {
		refs["bot.cmd."+cmd] = struct{}{}
	}
	for _, e := range menuEntries {
		refs["bot.menu."+e.key] = struct{}{}
	}
	for _, reason := range []string{
		service.ReasonAmount, service.ReasonCurrency, service.ReasonCategory, service.ReasonPeriod,
		service.ReasonDate, service.ReasonNote, service.ReasonSource, service.ReasonAlreadyPaid,
		service.ReasonMonths, service.ReasonLanguage, service.ReasonTimezone, service.ReasonCity,
		service.ReasonAddress, service.ReasonRentDay, service.ReasonRentRemindDays, service.ReasonMeterDay,
		service.ReasonMeterRemindDays, service.ReasonNotifyHour, service.ReasonHistoryMonths, service.ReasonMeter, service.ReasonValue,
		service.ReasonNoReadings, service.ReasonName, service.ReasonHost, service.ReasonPort,
		service.ReasonProtocol, service.ReasonLoggerSerial, service.ReasonRatedPower,
		service.ReasonBatteryThreshold, service.ReasonOverheatTemp, service.ReasonInverterMode, service.ReasonEvent, service.ReasonAlerts,
		service.ReasonAlreadyExists, service.ReasonUser,
		reasonBotDuration, reasonBotPorts, reasonBotSubnets, reasonBotConcurrency,
	} {
		refs["bot.validation."+reason] = struct{}{}
	}
	if len(refs) < 50 {
		t.Fatalf("suspiciously few references found: %d", len(refs))
	}
	keys := make([]string, 0, len(refs))
	for k := range refs {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		for _, lang := range domain.Languages {
			if !tr.Has(lang, k) {
				t.Errorf("%s: referenced key %q is not defined", lang, k)
			}
		}
	}
	// Shared ids from other areas that this package relies on.
	for _, k := range []string{"core.cancel", "core.back", "core.done", "core.skip", "core.yes", "core.no",
		"core.on", "core.off", "core.cancelled", "core.invalid_choice", "core.invalid_number",
		"core.error_generic", "core.not_allowed", "currency.UAH", "event.grid_lost"} {
		if !tr.Has(domain.LangEN, k) {
			t.Errorf("shared key %q missing", k)
		}
	}
}

// TestTemplatesRender makes sure the templated messages accept the data the
// handlers pass (a typo in a placeholder would render "<no value>").
func TestTemplatesRender(t *testing.T) {
	tr, err := i18n.New()
	if err != nil {
		t.Fatal(err)
	}
	cases := map[string]map[string]any{
		"bot.onb.saved_rent":             {"Rent": "x", "Day": "5", "Remind": "3"},
		"bot.onb.saved_no_rent":          {"Currency": "UAH"},
		"bot.onb.saved_meters":           {"Meters": "m", "Day": "31", "Remind": "3"},
		"bot.onb.progress":               {"N": 2, "Of": 4, "Part": "p"},
		"bot.onb.rent_amount":            {"Currency": "UAH"},
		"bot.onb.rent_day":               {"Rent": "x"},
		"bot.onb.rent_day_set":           {"Day": "5"},
		"bot.onb.day":                    {"Day": 5},
		"bot.onb.rent_remind_set":        {"When": "w"},
		"bot.onb.meter_day_set":          {"Day": "5"},
		"bot.onb.alerts_pick":            {"Name": "n"},
		"bot.onb.saved_footer":           {"NotifyHr": 9},
		"bot.onb.home_currency_set":      {"Currency": "UAH"},
		"bot.onb.meters_set":             {"Meters": "m"},
		"bot.settings.rent.title_off":    {"Currency": "UAH"},
		"bot.home.utilities_none":        {"Period": "p"},
		"bot.home.utilities_paid":        {"Period": "p", "Amount": "a"},
		"bot.scan.failed":                {"Error": "e"},
		"bot.scan.dev_ok":                {"N": 1, "Address": "a", "Protocol": "p", "Model": "m", "Serial": "s", "Watts": 6000},
		"bot.scan.dev_err":               {"N": 1, "Address": "a", "Protocol": "p", "Error": "e"},
		"bot.scan.err_modbus":            {"Code": "0x02"},
		"bot.inv.serial_prompt":          {"Address": "a"},
		"bot.inv.manual_protocol":        {"Host": "h"},
		"bot.inv.proto_set":              {"Address": "a", "Protocol": "p"},
		"bot.inv.unreachable":            {"Address": "a"},
		"bot.inv.added":                  {"Name": "n", "Address": "a"},
		"bot.inv.power_detected":         {"Watts": 6000},
		"bot.inv.power_prompt":           {"Name": "n", "Min": 500, "Max": 200000},
		"bot.inv.power_saved":            {"Watts": 6000},
		"bot.inv.threshold_saved":        {"Pct": 30},
		"bot.rescan.added":               {"Name": "n"},
		"bot.status.updated_at":          {"Time": "12:00:00"},
		"bot.status.refresh_failed":      {"Error": "e"},
		"bot.settings.rent.title":        {"Rent": "r", "Day": 1, "Remind": 2},
		"bot.settings.meters.title":      {"Day": 1, "Remind": 2, "Meters": "m"},
		"bot.settings.ocr.title":         {"OllamaState": "s", "URL": "u", "OllamaModel": "m", "GeminiState": "s", "Key": "k", "GeminiModel": "m"},
		"bot.settings.ocr.check_ok":      {"Reader": "r", "Model": "m"},
		"bot.settings.ocr.check_unready": {"Reader": "r"},
		"bot.invset.title":               {"Name": "n", "State": "s", "Mode": "m", "Threshold": 30, "On": 12, "All": 14},
		"bot.invset.tech_title":          {"Name": "n", "Model": "m", "Serial": "s", "Address": "a", "Protocol": "p", "Rated": "r", "Battery": "b", "Overheat": "65", "LastSeen": "never"},
		"bot.invset.battery_kwh":         {"KWh": "20,5"},
		"bot.invset.btn_mode":            {"Mode": "m"},
		"bot.invset.btn_threshold":       {"Pct": 30},
		"bot.invset.mode_title":          {"Name": "n", "Now": "auto"},
		"bot.invset.mode_saved":          {"Mode": "m"},
		"bot.invset.rated_value":         {"Watts": 6000, "Source": "s"},
		"bot.invset.alerts_title":        {"Name": "n"},
		"bot.invset.prompt.power":        {"Min": 500, "Max": 200000},
		"bot.invset.prompt.overheat":     {"MinTemp": 20, "MaxTemp": 150},
		"bot.invset.delete_confirm":      {"Name": "n"},
		"bot.invset.deleted":             {"Name": "n"},
		"bot.invset.power_refreshed":     {"Watts": 6000},
		"bot.link.offline":               {"From": "14:00", "To": "15:30", "Duration": "1 h 30 min"},
		"bot.link.down":                  {"From": "11:00", "To": "14:00", "Duration": "3 h"},
		"bot.link.last_reading":          {"Name": "n", "At": "10:55", "Grid": "no grid", "SOC": 4},
		"bot.link.sent_late":             {"At": "14:10"},
	}
	for id, data := range cases {
		for _, lang := range domain.Languages {
			out := tr.T(lang, id, data)
			if out == id || strings.Contains(out, "<no value>") || strings.Contains(out, "{{") {
				t.Errorf("%s %s rendered %q", lang, id, out)
			}
		}
	}
	for _, lang := range domain.Languages {
		for _, n := range []int{1, 2, 5, 21} {
			out := tr.N(lang, "bot.scan.found", n)
			if !strings.Contains(out, "{{") && strings.Contains(out, "bot.scan.found") {
				t.Errorf("%s plural %d rendered %q", lang, n, out)
			}
		}
	}
}
