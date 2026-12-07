package app

import (
	"testing"

	"github.com/Octanium91/home-bot-go/internal/devices"
	"github.com/Octanium91/home-bot-go/internal/domain"
)

// TestHomeOfSeveralInverters: the grid of the home is off when any
// inverter lost it, the battery is the lowest charge of the inverters with
// a battery and the powers add up.
func TestHomeOfSeveralInverters(t *testing.T) {
	st := &devices.HomeState{}
	addHomeInverter(st, &domain.Telemetry{GridPresent: true, BatterySOC: 90, BatteryVoltage: 52, BatteryPowerW: 100, LoadPowerW: 300, PVPowerW: 1000})
	addHomeInverter(st, &domain.Telemetry{GridPresent: true, LoadPowerW: 200})
	if !*st.Grid || *st.BatterySOC != 90 {
		t.Fatalf("grid %v, soc %d", *st.Grid, *st.BatterySOC)
	}
	addHomeInverter(st, &domain.Telemetry{GridPresent: false, BatterySOC: 40, BatteryVoltage: 48, BatteryPowerW: -500, LoadPowerW: 500})
	if *st.Grid || *st.BatterySOC != 40 || *st.BatteryW != -400 || *st.LoadW != 1000 || *st.PVW != 1000 {
		t.Fatalf("grid %v, soc %d, battery %d W, load %d W, pv %d W", *st.Grid, *st.BatterySOC, *st.BatteryW, *st.LoadW, *st.PVW)
	}

	none := &devices.HomeState{}
	addHomeInverter(none, &domain.Telemetry{GridPresent: true})
	if none.BatterySOC != nil {
		t.Errorf("a battery of %d%% without one", *none.BatterySOC)
	}
}
