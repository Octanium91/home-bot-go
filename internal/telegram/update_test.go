package telegram

import (
	"context"
	"errors"
	"testing"

	"github.com/Octanium91/home-bot-go/internal/domain"
	"github.com/Octanium91/home-bot-go/internal/service"
)

func TestParseCommand(t *testing.T) {
	tests := []struct {
		in       string
		cmd, arg string
		ok       bool
	}{
		{"/start", "start", "", true},
		{"/report 6", "report", "6", true},
		{"/report@HomeBot 12", "report", "12", true},
		{"/Report@HomeBot", "report", "", true},
		{"/pay   rent now ", "pay", "rent now", true},
		{"hello", "", "", false},
		{"/", "", "", false},
		{"/@bot", "", "", false},
		{"", "", "", false},
	}
	for _, tc := range tests {
		cmd, arg, ok := parseCommand(tc.in)
		if cmd != tc.cmd || arg != tc.arg || ok != tc.ok {
			t.Errorf("parseCommand(%q) = (%q, %q, %v), want (%q, %q, %v)", tc.in, cmd, arg, ok, tc.cmd, tc.arg, tc.ok)
		}
	}
}

func TestCallbackRegistryLongestPrefix(t *testing.T) {
	r := newCallbackRegistry()
	var got []string
	mk := func(name string) callbackHandler {
		return func(context.Context, *call, string) { got = append(got, name) }
	}
	r.add(cbInv, mk("inv"), permConfigure, false)
	r.add(domain.CBInverterStatus, mk("status"), permAll, false)
	r.add(cbLang, mk("lang"), permAll, true)

	tests := []struct {
		data string
		want string
		arg  string
		ok   bool
	}{
		{"inv:status:7", "status", "7", true},
		{"inv:menu:7", "inv", "menu:7", true},
		{"inv:", "inv", "", true},
		{"lang:uk", "lang", "uk", true},
		{"rent:paid:2026-03", "", "", false},
		{"", "", "", false},
	}
	for _, tc := range tests {
		got = nil
		e, arg, ok := r.lookup(tc.data)
		if ok != tc.ok {
			t.Fatalf("lookup(%q) ok = %v, want %v", tc.data, ok, tc.ok)
		}
		if !ok {
			continue
		}
		e.fn(context.Background(), nil, arg)
		if len(got) != 1 || got[0] != tc.want || arg != tc.arg {
			t.Errorf("lookup(%q) -> handler %v arg %q, want %q %q", tc.data, got, arg, tc.want, tc.arg)
		}
	}
	// Public flag survives sorting.
	e, _, _ := r.lookup("lang:en")
	if !e.public {
		t.Error("lang: handler should be public")
	}
	// Prefixes are ordered longest first.
	p := r.prefixes()
	if p[0] != domain.CBInverterStatus {
		t.Errorf("longest prefix first: got %v", p)
	}
	// Duplicates panic.
	func() {
		defer func() {
			if recover() == nil {
				t.Error("duplicate prefix should panic")
			}
		}()
		r.add(cbInv, mk("dup"), permAll, false)
	}()
}

func TestBotRegistryHasEveryPrefix(t *testing.T) {
	tb := newTestBot(t)
	for _, p := range []string{cbLang, domain.CBInverterStatus, domain.CBRentPaid, domain.CBRentLater,
		domain.CBMeterEnter, domain.CBMeterSubmit, cbSet, cbInv, cbReport} {
		if _, _, ok := tb.callbacks.lookup(p + "x"); !ok {
			t.Errorf("prefix %q not registered", p)
		}
	}
	// The status prefix must win over the generic inverter prefix.
	e, arg, _ := tb.callbacks.lookup(domain.CBInverterStatus + "3")
	if e.prefix != domain.CBInverterStatus || arg != "3" {
		t.Errorf("inv:status lookup = %q/%q", e.prefix, arg)
	}
}

func TestParseHelpers(t *testing.T) {
	hostTests := []struct {
		in   string
		host string
		port int
		ok   bool
	}{
		{"192.168.1.10", "192.168.1.10", 0, true},
		{" 192.168.1.10:8899 ", "192.168.1.10", 8899, true},
		{"inverter.local:502", "inverter.local", 502, true},
		{"[fe80::1]:502", "fe80::1", 502, true},
		{"fe80::1", "fe80::1", 0, true},
		{"host:99999", "", 0, false},
		{"host:abc", "", 0, false},
		{"two words", "", 0, false},
		{"", "", 0, false},
	}
	for _, tc := range hostTests {
		h, p, ok := parseHostPort(tc.in)
		if h != tc.host || p != tc.port || ok != tc.ok {
			t.Errorf("parseHostPort(%q) = (%q, %d, %v), want (%q, %d, %v)", tc.in, h, p, ok, tc.host, tc.port, tc.ok)
		}
	}

	wattTests := []struct {
		in   string
		want int
		ok   bool
	}{
		{"6000", 6000, true},
		{"6 000 W", 6000, true},
		{"6kW", 6000, true},
		{"6.5 kw", 6500, true},
		{"0", 0, false},
		{"abc", 0, false},
	}
	for _, tc := range wattTests {
		got, ok := parseWatts(tc.in)
		if got != tc.want || ok != tc.ok {
			t.Errorf("parseWatts(%q) = (%d, %v), want (%d, %v)", tc.in, got, ok, tc.want, tc.ok)
		}
	}

	serialTests := []struct {
		in   string
		want uint32
		ok   bool
	}{
		{"2712345678", 2712345678, true},
		{" 42 ", 42, true},
		{"0", 0, false},
		{"99999999999", 0, false},
		{"12ab", 0, false},
	}
	for _, tc := range serialTests {
		got, ok := parseSerial(tc.in)
		if got != tc.want || ok != tc.ok {
			t.Errorf("parseSerial(%q) = (%d, %v), want (%d, %v)", tc.in, got, ok, tc.want, tc.ok)
		}
	}

	intTests := []struct {
		in   string
		want int
		ok   bool
	}{
		{"15", 15, true}, {" 3. ", 3, true}, {"x", 0, false}, {"1.5", 0, false},
	}
	for _, tc := range intTests {
		got, ok := parseInt(tc.in)
		if got != tc.want || ok != tc.ok {
			t.Errorf("parseInt(%q) = (%d, %v), want (%d, %v)", tc.in, got, ok, tc.want, tc.ok)
		}
	}
}

func TestErrorMessage(t *testing.T) {
	tb := newTestBot(t)
	en := domain.LangEN
	tests := []struct {
		name string
		err  error
		want string // message id whose English text is expected
	}{
		{"nil", nil, ""},
		{"validation reason", &service.ValidationError{Reason: service.ReasonRentDay}, "bot.validation.rent_day"},
		{"wrapped validation reason", errors.Join(errors.New("ctx"), &service.ValidationError{Reason: service.ReasonAlreadyExists}), "bot.validation.already_exists"},
		{"unknown reason", &service.ValidationError{Reason: "no_such_reason"}, "core.invalid_number"},
		{"domain parser", domain.ErrValidation, "core.invalid_number"},
		{"unreachable", domain.ErrDeviceUnreachable, "bot.err.unreachable"},
		{"disabled", domain.ErrFeatureDisabled, "bot.err.feature_disabled"},
		{"not found", domain.ErrNotFound, "bot.err.not_found"},
		{"timeout", context.DeadlineExceeded, "bot.err.timeout"},
		{"generic", errors.New("boom"), "core.error_generic"},
	}
	for _, tc := range tests {
		got := tb.errorMessage(en, tc.err)
		want := ""
		if tc.want != "" {
			want = tb.t(en, tc.want)
		}
		if got != want {
			t.Errorf("%s: errorMessage = %q, want %q", tc.name, got, want)
		}
	}
}

func TestSplitMessage(t *testing.T) {
	long := ""
	for i := 0; i < 50; i++ {
		long += "line number " + string(rune('a'+i%26)) + "\n"
	}
	chunks := splitMessage(long, 100)
	if len(chunks) < 2 {
		t.Fatalf("expected several chunks, got %d", len(chunks))
	}
	for _, c := range chunks {
		if len([]rune(c)) > 100 {
			t.Errorf("chunk longer than limit: %d", len([]rune(c)))
		}
	}
	if got := splitMessage("short", 100); len(got) != 1 || got[0] != "short" {
		t.Errorf("short text should stay one chunk: %v", got)
	}
}
