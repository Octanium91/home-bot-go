package domain

import (
	"errors"
	"testing"
	"time"
)

func TestParseAmount(t *testing.T) {
	cases := map[string]int64{
		"1200":    120000,
		"1200.50": 120050,
		"1 200,5": 120050,
		"0.99":    99,
		"12.345":  1234,
		"-5":      -500,
		".5":      50,
		"1 000":   100000,

		// Largest whole part that still fits into int64 minor units.
		"92233720368547757":     9223372036854775700,
		"92233720368547757.99":  9223372036854775799,
		"-92233720368547757.99": -9223372036854775799,
	}
	for in, want := range cases {
		got, err := ParseAmount(in)
		if err != nil {
			t.Errorf("ParseAmount(%q): unexpected error %v", in, err)
			continue
		}
		if got != want {
			t.Errorf("ParseAmount(%q) = %d, want %d", in, got, want)
		}
	}
	bad := []string{
		"", "abc", "1.2.3", "12,3x", "--5",
		// Whole parts that overflow int64 when scaled to minor units. Before the
		// overflow guard these wrapped silently, e.g. "184467440737095517" -> 84.
		"184467440737095517",
		"92233720368547758",
		"99999999999999999",
		"100000000000000000",
		"9223372036854775807",
		"-9223372036854775807",
		"--9223372036854775808",
	}
	for _, in := range bad {
		if got, err := ParseAmount(in); err == nil {
			t.Errorf("ParseAmount(%q) = %d, expected error", in, got)
		} else if !errors.Is(err, ErrValidation) {
			t.Errorf("ParseAmount(%q): error %v does not wrap ErrValidation", in, err)
		}
	}
}

func TestFormatAmount(t *testing.T) {
	if got := FormatAmount(120050); got != "1200.50" {
		t.Errorf("got %q", got)
	}
	if got := FormatAmount(-5); got != "-0.05" {
		t.Errorf("got %q", got)
	}
}

func TestPeriod(t *testing.T) {
	p := Period{Year: 2026, Month: time.February}
	if p.Days() != 28 {
		t.Errorf("Feb 2026 days = %d", p.Days())
	}
	if p.ClampDay(31) != 28 {
		t.Errorf("clamp = %d", p.ClampDay(31))
	}
	if p.Next().String() != "2026-03" || p.Prev().String() != "2026-01" {
		t.Errorf("next/prev wrong: %s %s", p.Next(), p.Prev())
	}
	if (Period{Year: 2025, Month: 12}).Next().String() != "2026-01" {
		t.Errorf("year rollover broken")
	}
	q, err := ParsePeriod("2026-09")
	if err != nil || q.Year != 2026 || q.Month != time.September {
		t.Errorf("ParsePeriod: %v %v", q, err)
	}
	if !p.Before(q) || q.Before(p) {
		t.Errorf("Before broken")
	}
	loc, _ := time.LoadLocation("Europe/Kyiv")
	d := p.DayInLocation(31, loc)
	if d.Day() != 28 || d.Location() != loc || d.Hour() != 0 {
		t.Errorf("DayInLocation = %v", d)
	}
}

func TestParseLanguage(t *testing.T) {
	for in, want := range map[string]Language{"en": LangEN, "UA": LangUK, "uk": LangUK, "ru-RU": LangRU, "en_US": LangEN} {
		got, ok := ParseLanguage(in)
		if !ok || got != want {
			t.Errorf("ParseLanguage(%q) = %q,%v", in, got, ok)
		}
	}
	if _, ok := ParseLanguage("de"); ok {
		t.Errorf("de should be unsupported")
	}
}

func TestOverdueStage(t *testing.T) {
	d := time.Date(2026, 9, 15, 10, 0, 0, 0, time.UTC)
	if got := OverdueStage(d); got != "overdue:2026-09-15" {
		t.Errorf("got %q", got)
	}
}

func TestInverterMode(t *testing.T) {
	for _, m := range InverterModes {
		if !m.Valid() {
			t.Errorf("%q is not valid", m)
		}
	}
	if InverterMode("").Valid() || InverterMode("sometimes").Valid() {
		t.Error("an unknown mode is valid")
	}
	if (&Inverter{}).ModeOrAuto() != ModeAuto {
		t.Error("an unset mode is not auto")
	}
	solar := &InverterState{Solar: true}
	cases := []struct {
		mode InverterMode
		st   *InverterState
		want bool
	}{
		{"", nil, false},
		{"", solar, true},
		{ModeAuto, &InverterState{}, false},
		{ModeAuto, solar, true},
		{ModeBackup, solar, false},
		{ModeSolar, nil, true},
	}
	for _, tc := range cases {
		if got := (&Inverter{Mode: tc.mode}).SolarStation(tc.st); got != tc.want {
			t.Errorf("mode %q, state %+v: SolarStation = %v, want %v", tc.mode, tc.st, got, tc.want)
		}
	}
}

func TestMoneyFormat(t *testing.T) {
	for _, c := range []struct {
		m    Money
		lang Language
		want string
	}{
		{Money{1200000, CurrencyUAH}, LangRU, "12 000 ₴"},
		{Money{85050, CurrencyUAH}, LangUK, "850,50 ₴"},
		{Money{10000, CurrencyUSD}, LangRU, "100 $"},
		{Money{1200000, CurrencyUAH}, LangEN, "₴12,000"},
		{Money{85050, CurrencyUAH}, LangEN, "₴850.50"},
		{Money{123456789, CurrencyEUR}, LangEN, "€1,234,567.89"},
		{Money{-5000, CurrencyUSD}, LangEN, "-$50"},
		{Money{-5000, CurrencyUAH}, LangRU, "-50 ₴"},
		{Money{0, CurrencyUAH}, LangRU, "0 ₴"},
		{Money{99, CurrencyUAH}, LangRU, "0,99 ₴"},
		{Money{1500, "PLN"}, LangEN, "15 PLN"},
	} {
		if got := c.m.Format(c.lang); got != c.want {
			t.Errorf("%v in %s = %q, want %q", c.m, c.lang, got, c.want)
		}
	}
}
