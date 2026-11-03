package domain

import (
	"fmt"
	"testing"
)

// TestTwoZoneElectricity: a day/night electricity meter is its two zones
// among the meters of the home, in place of the one-zone meter; switching
// the electricity off and on keeps the mode it is switched on in.
func TestTwoZoneElectricity(t *testing.T) {
	s := DefaultHomeSettings(1)
	if s.TwoZone() || !s.HasKind(MeterElectricity) {
		t.Fatalf("defaults: two zones %v", s.TwoZone())
	}
	s.SetTwoZone(true)
	if got := fmt.Sprint(s.Meters); got != "[electricity_day electricity_night gas water_cold water_hot heating]" {
		t.Errorf("two zones = %s", got)
	}
	if !s.TwoZone() || !s.HasKind(MeterElectricity) || s.HasMeter(MeterElectricity) {
		t.Errorf("two zones: kind %v, one-zone meter %v", s.HasKind(MeterElectricity), s.HasMeter(MeterElectricity))
	}
	s.SetMeter(MeterGas, false)
	if got := fmt.Sprint(s.Meters); got != "[electricity_day electricity_night water_cold water_hot heating]" {
		t.Errorf("without gas = %s", got)
	}
	s.SetMeter(MeterElectricity, false)
	if s.HasKind(MeterElectricity) || s.TwoZone() {
		t.Errorf("electricity off = %v", s.Meters)
	}
	// Without electricity there is no mode to switch.
	s.SetTwoZone(true)
	if s.HasKind(MeterElectricity) {
		t.Errorf("two zones without electricity = %v", s.Meters)
	}
	s.SetMeter(MeterElectricity, true)
	if got := fmt.Sprint(s.Meters); got != "[electricity water_cold water_hot heating]" {
		t.Errorf("electricity back = %s", got)
	}
	s.SetTwoZone(true)
	s.SetTwoZone(false)
	if got := fmt.Sprint(s.Meters); got != "[electricity water_cold water_hot heating]" {
		t.Errorf("one zone again = %s", got)
	}

	for _, m := range []MeterType{MeterElectricity, MeterElectricityDay, MeterElectricityNight} {
		if !m.Valid() || !m.Electricity() {
			t.Errorf("%s: valid %v, electricity %v", m, m.Valid(), m.Electricity())
		}
	}
	if MeterGas.Electricity() || MeterType("electricity_peak").Valid() {
		t.Error("gas is electricity, or a peak zone is known")
	}
}
