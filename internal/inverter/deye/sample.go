package deye

import "math"

// Physical quantities encoded by SampleRegisters, exported so that tests in
// other packages can assert on decoded values without repeating the numbers.
const (
	SampleSerial             = "2306012345"
	SampleRatedSinglePhaseW  = 6000
	SampleRatedThreePhaseW   = 12000
	SampleBatteryLVVoltage   = 53.12 // 48 V battery (single-phase and LV three-phase)
	SampleBatteryHVVoltage   = 409.6 // high-voltage battery (HV three-phase)
	SampleBatteryHVCurrentA  = -3.66 // 1.5 kW at 409.6 V, charging
	SampleBatteryLVCurrentA  = -28.2 // 1.5 kW at 53 V, charging
	SampleBatteryChargeW     = 1500
	SampleBatterySOC         = 78
	SamplePV1W               = 1900
	SamplePV2W               = 1300
	SampleLoadW              = 1600
	SampleInverterW          = 1480
	SampleGridExportW        = 120
	SampleGridVoltage        = 230.4
	SampleDCTempC            = 41.5
	SampleACTempC            = 38.8
	SampleBatteryTempC       = 26.0
	SampleDailyPVKWh         = 12.3
	SampleTotalPVKWh         = 4567.8
	SampleProtocolVersionRaw = 0x0105
)

// SampleRegisters returns a plausible register snapshot for the profile: a
// 6 kW single-phase or 12 kW three-phase inverter in normal operation, on
// grid, PV producing 3.2 kW on two strings, battery charging at 1.5 kW, SOC
// 78 %, load 1.6 kW, DC heatsink 41.5 C (see the Sample* constants). Values
// are physical quantities encoded through each field's Scale and Offset, so
// the same scenario decodes identically on every profile whatever its
// register units (the HV three-phase profile, for instance, stores PV power
// in 10 W steps and a 409.6 V battery). It is meant for tests and emulators
// (feed it to modbustest.NewServer) so that every package can exercise the
// driver without real hardware.
func SampleRegisters(p *Profile) map[uint16]uint16 {
	regs := make(map[uint16]uint16, p.Registers())
	// A real device answers every register of a block, so start with zeros
	// for the whole map and overwrite the interesting ones.
	for _, b := range p.Blocks {
		for i := uint16(0); i < b.Count; i++ {
			regs[b.Start+i] = 0
		}
	}
	// set encodes a physical value into the named field's register(s) by
	// inverting Field.Value: raw = value/scale - offset.
	set := func(name string, value float64) {
		f, ok := p.Field(name)
		if !ok {
			return
		}
		scale := f.Scale
		if scale == 0 {
			scale = 1
		}
		raw := int64(math.Round(value/scale - f.Offset))
		if f.Count == 2 {
			regs[f.Addr] = uint16(uint32(raw))
			regs[f.hiAddr()] = uint16(uint32(raw) >> 16)
			return
		}
		regs[f.Addr] = uint16(int16(raw))
	}
	// Serial as ASCII, two characters per register.
	for i := 0; i < p.Map.SerialCount && 2*i < len(SampleSerial); i++ {
		hi := uint16(SampleSerial[2*i]) << 8
		var lo uint16
		if 2*i+1 < len(SampleSerial) {
			lo = uint16(SampleSerial[2*i+1])
		}
		regs[p.Map.SerialAddr+uint16(i)] = hi | lo
	}
	set("modbus_address", 1)
	set("protocol_version", SampleProtocolVersionRaw)
	if len(p.DeviceTypeCodes) > 0 {
		set(FieldDeviceType, float64(p.DeviceTypeCodes[0]))
	}
	batteryV, batteryA := SampleBatteryLVVoltage, SampleBatteryLVCurrentA
	if p == ProfileThreePhaseHV {
		batteryV, batteryA = SampleBatteryHVVoltage, SampleBatteryHVCurrentA
	}
	if p.Phases == 3 {
		set(FieldRatedPower, SampleRatedThreePhaseW)
	} else {
		set(FieldRatedPower, SampleRatedSinglePhaseW)
	}
	set(FieldStatus, StatusNormal)
	set(FieldDCTemp, SampleDCTempC)
	set(FieldACTemp, SampleACTempC)
	set(FieldBatterySOC, SampleBatterySOC)
	set(FieldBatteryPower, -SampleBatteryChargeW) // Deye: negative = charging
	set(FieldBatteryVoltage, batteryV)
	set(FieldBatteryCurrent, batteryA)
	set(FieldBatteryTemp, SampleBatteryTempC)
	set(FieldGridVoltage, SampleGridVoltage)
	set("grid_voltage_l2_v", 229.8)
	set("grid_voltage_l3_v", 231.1)
	set(FieldGridFrequency, 50.01)
	set(FieldGridPower, -SampleGridExportW) // exporting
	set(FieldGridConnected, 1)
	set(FieldLoadPower, SampleLoadW)
	set(FieldPV1Power, SamplePV1W)
	set(FieldPV2Power, SamplePV2W)
	set(FieldGenPower, 0)
	set(FieldInverterPower, SampleInverterW)
	set("daily_pv_kwh", SampleDailyPVKWh)
	set("total_pv_kwh", SampleTotalPVKWh)
	set("daily_load_kwh", 8.7)
	set("total_load_kwh", 3011.1)
	set("daily_battery_charge_kwh", 4.1)
	set("daily_battery_discharge_kwh", 3.8)
	set("total_battery_charge_kwh", 1234.5)
	set("total_battery_discharge_kwh", 1200.0)
	set("daily_grid_import_kwh", 1.2)
	set("daily_grid_export_kwh", 0.5)
	set("total_grid_import_kwh", 987.6)
	set("total_grid_export_kwh", 234.5)
	set("pv1_voltage_v", 385.0)
	set("pv1_current_a", 4.9)
	set("pv2_voltage_v", 371.0)
	set("pv2_current_a", 3.5)
	return regs
}
