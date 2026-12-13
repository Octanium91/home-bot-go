package deye

import (
	"strings"

	"github.com/Octanium91/home-bot-go/internal/domain"
	"github.com/Octanium91/home-bot-go/internal/inverter/protocol"
)

// Device type codes reported in holding register 0 (Deye Modbus
// documentation / Home Assistant solarman "Device Type" lookup).
const (
	DeviceTypeString          uint16 = 0x0002 // String (grid-tie) inverter
	DeviceTypeSinglePhaseHyb  uint16 = 0x0003 // Single-phase low-voltage hybrid (SG0xLP1, AI-W5.1)
	DeviceTypeMicro           uint16 = 0x0004 // Micro-inverter
	DeviceTypeThreePhaseLVHyb uint16 = 0x0005 // Three-phase low-voltage hybrid (SG04LP3)
	DeviceTypeThreePhaseHVHyb uint16 = 0x0006 // Three-phase high-voltage hybrid (SG01HP3)
	DeviceTypeThreePhaseHV15  uint16 = 0x0600 // Three-phase high-voltage hybrid 6-15 kW
)

// DeviceTypeName returns a human readable name for a register-0 code.
func DeviceTypeName(code uint16) string {
	switch code {
	case DeviceTypeString:
		return "String Inverter"
	case DeviceTypeSinglePhaseHyb:
		return "Single-Phase Hybrid Inverter"
	case DeviceTypeMicro:
		return "Microinverter"
	case DeviceTypeThreePhaseLVHyb:
		return "LV 3-Phase Hybrid Inverter"
	case DeviceTypeThreePhaseHVHyb:
		return "HV 3-Phase Hybrid Inverter"
	case DeviceTypeThreePhaseHV15:
		return "HV 3-Phase Hybrid Inverter 6-15kW"
	default:
		return "Unknown"
	}
}

// Running-status codes shared by every Deye hybrid family.
const (
	StatusStandby   = 0
	StatusSelfCheck = 1
	StatusNormal    = 2
	StatusAlarm     = 3
	StatusFault     = 4
)

// StatusName returns the text for a running-status code.
func StatusName(code int) string {
	switch code {
	case StatusStandby:
		return "standby"
	case StatusSelfCheck:
		return "self-check"
	case StatusNormal:
		return "normal"
	case StatusAlarm:
		return "alarm"
	case StatusFault:
		return "fault"
	default:
		return "unknown"
	}
}

// Field names shared by the profiles. Profile-specific extra fields use
// free-form names; these are the ones the Mapping refers to.
const (
	FieldDeviceType     = "device_type"
	FieldRatedPower     = "rated_power_w"
	FieldStatus         = "running_status"
	FieldDCTemp         = "dc_temp_c"
	FieldACTemp         = "ac_temp_c"
	FieldBatterySOC     = "battery_soc"
	FieldBatteryPower   = "battery_power_w"
	FieldBatteryVoltage = "battery_voltage_v"
	FieldBatteryCurrent = "battery_current_a"
	FieldBatteryTemp    = "battery_temp_c"
	FieldGridVoltage    = "grid_voltage_v"
	FieldGridPower      = "grid_power_w"
	FieldGridConnected  = "grid_connected"
	FieldGridFrequency  = "grid_frequency_hz"
	FieldLoadPower      = "load_power_w"
	FieldPV1Power       = "pv1_power_w"
	FieldPV2Power       = "pv2_power_w"
	FieldPV3Power       = "pv3_power_w"
	FieldPV4Power       = "pv4_power_w"
	FieldGenPower       = "gen_power_w"
	FieldInverterPower  = "inverter_power_w"
	FieldFaultWord1     = "fault_word_1"
	FieldFaultWord2     = "fault_word_2"
	FieldFaultWord3     = "fault_word_3"
	FieldFaultWord4     = "fault_word_4"

	FieldTotalGridImport       = "total_grid_import_kwh"
	FieldTotalGridExport       = "total_grid_export_kwh"
	FieldTotalLoad             = "total_load_kwh"
	FieldTotalPV               = "total_pv_kwh"
	FieldTotalBatteryCharge    = "total_battery_charge_kwh"
	FieldTotalBatteryDischarge = "total_battery_discharge_kwh"
)

// Plausible nominal power per family, in watts (Profile.RatedPowerMinW /
// RatedPowerMaxW). Single-phase hybrids span 3.6..16 kW, three-phase ones
// 5..12 kW (SG04LP3) and 5..50 kW (SG01HP3); the windows leave headroom for
// future models while still rejecting a register read in the wrong units
// for the common sizes (6 kW in plain watts decodes as 600 W, 12 kW as
// 1200 W: both below the minimum).
const (
	singlePhaseMinRatedW = 1000
	singlePhaseMaxRatedW = 20000
	threePhaseMinRatedW  = 3000
	threePhaseMaxRatedW  = 100000
)

// temp is the Deye temperature encoding: (raw - 1000) / 10 degrees C.
func temp(name string, addr uint16, doc string) Field {
	return Field{Name: name, Addr: addr, Count: 1, Offset: -1000, Scale: 0.1, Doc: doc}
}

// u16 is an unsigned single register with a scale.
func u16(name string, addr uint16, scale float64, doc string) Field {
	return Field{Name: name, Addr: addr, Count: 1, Scale: scale, Doc: doc}
}

// i16 is a signed single register with a scale.
func i16(name string, addr uint16, scale float64, doc string) Field {
	return Field{Name: name, Addr: addr, Count: 1, Signed: true, Scale: scale, Doc: doc}
}

// u32 is an unsigned register pair (low word first) with a scale.
func u32(name string, addr uint16, scale float64, doc string) Field {
	return Field{Name: name, Addr: addr, Count: 2, Scale: scale, Doc: doc}
}

// i32 is a signed register pair (low word first) with a scale.
func i32(name string, addr uint16, scale float64, doc string) Field {
	return Field{Name: name, Addr: addr, Count: 2, Signed: true, Scale: scale, Doc: doc}
}

// u32split is an unsigned 32-bit value whose high word does not follow the
// low one.
func u32split(name string, lo, hi uint16, scale float64, doc string) Field {
	return Field{Name: name, Addr: lo, HiAddr: hi, Count: 2, Scale: scale, Doc: doc}
}

// commonMapping is the Mapping shared by the shipped profiles: they use the
// same field names, only the addresses, scales and the number of PV strings
// (pvPower) differ.
func commonMapping(pvPower ...string) Mapping {
	return Mapping{
		DeviceType:     FieldDeviceType,
		SerialAddr:     3,
		SerialCount:    5,
		RatedPower:     FieldRatedPower,
		Status:         FieldStatus,
		DCTemp:         FieldDCTemp,
		ACTemp:         FieldACTemp,
		BatterySOC:     FieldBatterySOC,
		BatteryPower:   FieldBatteryPower,
		BatteryVoltage: FieldBatteryVoltage,
		BatteryCurrent: FieldBatteryCurrent,
		BatteryTemp:    FieldBatteryTemp,
		GridVoltage:    FieldGridVoltage,
		GridPower:      FieldGridPower,
		GridConnected:  FieldGridConnected,
		LoadPower:      FieldLoadPower,
		PVPower:        pvPower,
		GenPower:       FieldGenPower,
		InverterPower:  FieldInverterPower,
		GridFrequency:  FieldGridFrequency,
		Energy: map[domain.EnergyCounter]string{
			domain.CounterGridImport:       FieldTotalGridImport,
			domain.CounterGridExport:       FieldTotalGridExport,
			domain.CounterLoad:             FieldTotalLoad,
			domain.CounterPV:               FieldTotalPV,
			domain.CounterBatteryCharge:    FieldTotalBatteryCharge,
			domain.CounterBatteryDischarge: FieldTotalBatteryDischarge,
		},
		FaultWords: []string{FieldFaultWord1, FieldFaultWord2, FieldFaultWord3, FieldFaultWord4},
	}
}

// ProfileSinglePhase is the register map of Deye low-voltage single-phase
// hybrids: SUN-3.6/5/6/8/10/12K-SG0xLP1(-EU) and the AI-W5.1 all-in-one.
//
// Sources: Deye "Modbus RTU protocol for single-phase hybrid inverter", the
// kellerza/sunsynk single_phase definitions and the Home Assistant solarman
// integration definition deye_hybrid.yaml. All registers are holding
// registers (FC 0x03). Addresses that vary between firmware revisions are
// marked in the field docs.
var ProfileSinglePhase = &Profile{
	Name:            "deye_single_phase",
	Model:           "Deye SUN-xK-SG0xLP1 / AI-W5.1 single-phase hybrid",
	Phases:          1,
	DeviceTypeCodes: []uint16{DeviceTypeSinglePhaseHyb},
	FC:              protocol.FCReadHolding,
	Blocks: []Block{
		{Start: 0, Count: 24},   // identification: device type, serial, rated power
		{Start: 59, Count: 54},  // 59..112: status, energies, temperatures, faults, PV strings
		{Start: 150, Count: 45}, // 150..194: voltages, powers, battery, grid status
	},
	Fast: []Block{{Start: 150, Count: 45}},
	Fields: []Field{
		u16(FieldDeviceType, 0, 1, "Device type (reg 0): 0x0003 = single-phase hybrid"),
		u16("modbus_address", 1, 1, "Modbus address (reg 1)"),
		u16("protocol_version", 2, 1, "Communication protocol version (reg 2)"),
		// Serial number occupies registers 3..7 as ASCII (Mapping.SerialAddr).
		// Unlike the three-phase families the single-phase rated power lives
		// in regs 16-17 (sunsynk single_phase, solarman deye_hybrid.yaml
		// 0x0010-0x0011); reg 20 is not the rated power on this family.
		u32(FieldRatedPower, 16, 0.1, "Rated power (regs 16-17), 0.1 W, low word first"),

		u16(FieldStatus, 59, 1, "Running status (reg 59): 0 standby, 1 self-check, 2 normal, 3 alarm, 4 fault"),
		// The active energy is the inverter's net AC output: negative while it
		// takes more from the AC side than it gives, as an AI-W5.1 without
		// panels charging from the grid does (reg 60 read 0xFFF8, -0.8 kWh).
		i16("daily_active_energy_kwh", 60, 0.1, "Daily active energy (reg 60), signed, 0.1 kWh"),
		i32("total_active_energy_kwh", 63, 0.1, "Total active energy (regs 63-64), signed, 0.1 kWh"),
		u16("daily_battery_charge_kwh", 70, 0.1, "Daily battery charge (reg 70), 0.1 kWh"),
		u16("daily_battery_discharge_kwh", 71, 0.1, "Daily battery discharge (reg 71), 0.1 kWh"),
		u32(FieldTotalBatteryCharge, 72, 0.1, "Total battery charge (regs 72-73), 0.1 kWh"),
		u32(FieldTotalBatteryDischarge, 74, 0.1, "Total battery discharge (regs 74-75), 0.1 kWh"),
		u16("daily_grid_import_kwh", 76, 0.1, "Daily energy bought from grid (reg 76), 0.1 kWh"),
		u16("daily_grid_export_kwh", 77, 0.1, "Daily energy sold to grid (reg 77), 0.1 kWh"),
		u32split(FieldTotalGridImport, 78, 80, 0.1, "Total energy bought from grid (reg 78 low word, reg 80 high word), 0.1 kWh"),
		u16(FieldGridFrequency, 79, 0.01, "Grid frequency (reg 79), 0.01 Hz"),
		u32(FieldTotalGridExport, 81, 0.1, "Total energy sold to grid (regs 81-82), 0.1 kWh"),
		u16("daily_load_kwh", 84, 0.1, "Daily load consumption (reg 84), 0.1 kWh"),
		u32(FieldTotalLoad, 85, 0.1, "Total load consumption (regs 85-86), 0.1 kWh"),
		temp(FieldDCTemp, 90, "DC (heatsink) temperature (reg 90), (raw-1000)/10 C"),
		temp(FieldACTemp, 91, "AC (heatsink) temperature (reg 91), (raw-1000)/10 C"),
		u32(FieldTotalPV, 96, 0.1, "Total PV production (regs 96-97), 0.1 kWh"),
		u16(FieldFaultWord1, 103, 1, "Fault information word 1 (reg 103), bits F1..F16"),
		u16(FieldFaultWord2, 104, 1, "Fault information word 2 (reg 104), bits F17..F32"),
		u16(FieldFaultWord3, 105, 1, "Fault information word 3 (reg 105), bits F33..F48"),
		u16(FieldFaultWord4, 106, 1, "Fault information word 4 (reg 106), bits F49..F64"),
		u16("daily_pv_kwh", 108, 0.1, "Daily PV production (reg 108), 0.1 kWh"),
		u16("pv1_voltage_v", 109, 0.1, "PV1 voltage (reg 109), 0.1 V"),
		u16("pv1_current_a", 110, 0.1, "PV1 current (reg 110), 0.1 A"),
		u16("pv2_voltage_v", 111, 0.1, "PV2 voltage (reg 111), 0.1 V"),
		u16("pv2_current_a", 112, 0.1, "PV2 current (reg 112), 0.1 A"),

		u16(FieldGridVoltage, 150, 0.1, "Grid voltage L1 (reg 150), 0.1 V"),
		u16("grid_voltage_l2_v", 151, 0.1, "Grid voltage L2 (reg 151), 0.1 V (split-phase units)"),
		u16("load_voltage_v", 157, 0.1, "Load voltage (reg 157), 0.1 V"),
		i16(FieldGenPower, 166, 1, "Generator / smart-load port total power (reg 166), W"),
		i16("grid_ct_l1_power_w", 167, 1, "Internal CT L1 power (reg 167), W"),
		i16("grid_ct_l2_power_w", 168, 1, "Internal CT L2 power (reg 168), W"),
		i16(FieldGridPower, 169, 1, "Total grid power (reg 169), W, + import / - export"),
		i16("external_ct_power_w", 172, 1, "Total external CT power (reg 172), W"),
		i16("inverter_l1_power_w", 173, 1, "Inverter output power L1 (reg 173), W"),
		i16("inverter_l2_power_w", 174, 1, "Inverter output power L2 (reg 174), W"),
		i16(FieldInverterPower, 175, 1, "Total inverter output power (reg 175), W"),
		i16("load_l1_power_w", 176, 1, "Load power L1 (reg 176), W"),
		i16("load_l2_power_w", 177, 1, "Load power L2 (reg 177), W"),
		i16(FieldLoadPower, 178, 1, "Total load power (reg 178), W"),
		temp(FieldBatteryTemp, 182, "Battery temperature (reg 182), (raw-1000)/10 C"),
		u16(FieldBatteryVoltage, 183, 0.01, "Battery voltage (reg 183), 0.01 V"),
		u16(FieldBatterySOC, 184, 1, "Battery SOC (reg 184), %"),
		u16(FieldPV1Power, 186, 1, "PV1 input power (reg 186), W"),
		u16(FieldPV2Power, 187, 1, "PV2 input power (reg 187), W"),
		i16(FieldBatteryPower, 190, 1, "Battery power (reg 190), W, + discharge / - charge"),
		i16(FieldBatteryCurrent, 191, 0.01, "Battery current (reg 191), 0.01 A, + discharge"),
		u16(FieldGridConnected, 194, 1, "Grid-connected status (reg 194): 0 off-grid, 1 on-grid"),
	},
	Map:                        commonMapping(FieldPV1Power, FieldPV2Power),
	RatedPowerMinW:             singlePhaseMinRatedW,
	RatedPowerMaxW:             singlePhaseMaxRatedW,
	BatteryPositiveIsDischarge: true,
	GridPositiveIsExport:       false,
}

// threePhaseBlocks are the address ranges shared by both three-phase
// profiles; the HV profile extends the last block to 683 for PV3/PV4.
func threePhaseBlocks(lastCount uint16) []Block {
	return []Block{
		{Start: 0, Count: 24},          // identification
		{Start: 500, Count: 57},        // 500..556: status, energies, temperatures, grid status, faults
		{Start: 586, Count: lastCount}, // 586..: battery, grid, inverter, load, generator, PV
	}
}

// threePhaseFast is the light read of the three-phase families: the
// battery, the grid's voltages and frequency, the powers up to the load
// (586..653). The grid-connected status (reg 552) is not in it: the grid
// counts by its voltage there.
var threePhaseFast = []Block{{Start: 586, Count: 68}}

// threePhaseCommonFields returns the fields whose address and scale are the
// same on the LV (SG04LP3) and HV (SG01HP3) three-phase families:
// identification, status, energies, temperatures, faults, grid, inverter,
// load and generator. Battery and PV registers share addresses but not
// units between the families, so each profile defines its own.
func threePhaseCommonFields() []Field {
	return []Field{
		u16(FieldDeviceType, 0, 1, "Device type (reg 0): 0x0005 LV / 0x0006, 0x0600 HV three-phase hybrid"),
		u16("modbus_address", 1, 1, "Modbus address (reg 1)"),
		u16("protocol_version", 2, 1, "Communication protocol version (reg 2)"),
		// Serial number occupies registers 3..7 as ASCII (Mapping.SerialAddr).
		u32(FieldRatedPower, 20, 0.1, "Rated power (regs 20-21), 0.1 W, low word first"),

		u16(FieldStatus, 500, 1, "Running status (reg 500): 0 standby, 1 self-check, 2 normal, 3 alarm, 4 fault"),
		u16("daily_battery_charge_kwh", 514, 0.1, "Daily battery charge (reg 514), 0.1 kWh"),
		u16("daily_battery_discharge_kwh", 515, 0.1, "Daily battery discharge (reg 515), 0.1 kWh"),
		u32(FieldTotalBatteryCharge, 516, 0.1, "Total battery charge (regs 516-517), 0.1 kWh"),
		u32(FieldTotalBatteryDischarge, 518, 0.1, "Total battery discharge (regs 518-519), 0.1 kWh"),
		u16("daily_grid_import_kwh", 520, 0.1, "Daily energy bought from grid (reg 520), 0.1 kWh"),
		u16("daily_grid_export_kwh", 521, 0.1, "Daily energy sold to grid (reg 521), 0.1 kWh"),
		u32(FieldTotalGridImport, 522, 0.1, "Total energy bought from grid (regs 522-523), 0.1 kWh"),
		u32(FieldTotalGridExport, 524, 0.1, "Total energy sold to grid (regs 524-525), 0.1 kWh"),
		u16("daily_load_kwh", 526, 0.1, "Daily load consumption (reg 526), 0.1 kWh"),
		u32(FieldTotalLoad, 527, 0.1, "Total load consumption (regs 527-528), 0.1 kWh"),
		u16("daily_pv_kwh", 529, 0.1, "Daily PV production (reg 529), 0.1 kWh"),
		u32(FieldTotalPV, 534, 0.1, "Total PV production (regs 534-535), 0.1 kWh"),
		temp(FieldDCTemp, 540, "DC (heatsink) temperature (reg 540), (raw-1000)/10 C"),
		temp(FieldACTemp, 541, "AC (heatsink) temperature (reg 541), (raw-1000)/10 C"),
		u16(FieldGridConnected, 552, 1, "Grid-connected status (reg 552): 0 off-grid, 1 on-grid"),
		u16(FieldFaultWord1, 553, 1, "Fault information word 1 (reg 553), bits F1..F16"),
		u16(FieldFaultWord2, 554, 1, "Fault information word 2 (reg 554), bits F17..F32"),
		u16(FieldFaultWord3, 555, 1, "Fault information word 3 (reg 555), bits F33..F48"),
		u16(FieldFaultWord4, 556, 1, "Fault information word 4 (reg 556), bits F49..F64"),

		temp(FieldBatteryTemp, 586, "Battery temperature (reg 586), (raw-1000)/10 C"),
		u16(FieldBatterySOC, 588, 1, "Battery SOC (reg 588), %"),
		i16(FieldBatteryCurrent, 591, 0.01, "Battery current (reg 591), 0.01 A, + discharge"),
		u16(FieldGridVoltage, 598, 0.1, "Grid voltage L1 (reg 598), 0.1 V"),
		u16("grid_voltage_l2_v", 599, 0.1, "Grid voltage L2 (reg 599), 0.1 V"),
		u16("grid_voltage_l3_v", 600, 0.1, "Grid voltage L3 (reg 600), 0.1 V"),
		u16(FieldGridFrequency, 609, 0.01, "Grid frequency (reg 609), 0.01 Hz"),
		i16("grid_ct_l1_power_w", 616, 1, "Internal CT L1 power (reg 616), W"),
		i16("grid_ct_l2_power_w", 617, 1, "Internal CT L2 power (reg 617), W"),
		i16("grid_ct_l3_power_w", 618, 1, "Internal CT L3 power (reg 618), W"),
		i16(FieldGridPower, 625, 1, "Total grid power (reg 625), W, + import / - export"),
		i16("inverter_l1_power_w", 633, 1, "Inverter output power L1 (reg 633), W"),
		i16("inverter_l2_power_w", 634, 1, "Inverter output power L2 (reg 634), W"),
		i16("inverter_l3_power_w", 635, 1, "Inverter output power L3 (reg 635), W"),
		i16(FieldInverterPower, 636, 1, "Total inverter output power (reg 636), W"),
		i16("load_l1_power_w", 650, 1, "Load power L1 (reg 650), W"),
		i16("load_l2_power_w", 651, 1, "Load power L2 (reg 651), W"),
		i16("load_l3_power_w", 652, 1, "Load power L3 (reg 652), W"),
		i16(FieldLoadPower, 653, 1, "Total load power (reg 653), W"),
		i16("gen_l1_power_w", 664, 1, "Generator port power L1 (reg 664), W"),
		i16("gen_l2_power_w", 665, 1, "Generator port power L2 (reg 665), W"),
		i16("gen_l3_power_w", 666, 1, "Generator port power L3 (reg 666), W"),
		i16(FieldGenPower, 667, 1, "Total generator port power (reg 667), W"),
		u16("pv1_voltage_v", 676, 0.1, "PV1 voltage (reg 676), 0.1 V"),
		u16("pv1_current_a", 677, 0.1, "PV1 current (reg 677), 0.1 A"),
		u16("pv2_voltage_v", 678, 0.1, "PV2 voltage (reg 678), 0.1 V"),
		u16("pv2_current_a", 679, 0.1, "PV2 current (reg 679), 0.1 A"),
	}
}

// ProfileThreePhase is the register map of Deye low-voltage three-phase
// hybrids: SUN-5/6/8/10/12K-SG04LP3(-EU). They have two PV strings and a
// 48 V battery and report power in plain watts.
//
// Sources: Deye "Modbus RTU protocol for three-phase hybrid inverter", the
// kellerza/sunsynk three_phase_common / three_phase_lv definitions and the
// Home Assistant solarman definition deye_sg04lp3.yaml. Holding registers,
// FC 0x03.
var ProfileThreePhase = &Profile{
	Name:            "deye_three_phase",
	Model:           "Deye SUN-xK-SG04LP3 three-phase LV hybrid",
	Phases:          3,
	DeviceTypeCodes: []uint16{DeviceTypeThreePhaseLVHyb},
	FC:              protocol.FCReadHolding,
	Blocks:          threePhaseBlocks(94), // 586..679
	Fast:            threePhaseFast,
	Fields: append(threePhaseCommonFields(),
		u16(FieldBatteryVoltage, 587, 0.01, "Battery voltage (reg 587), 0.01 V"),
		i16(FieldBatteryPower, 590, 1, "Battery power (reg 590), W, + discharge / - charge"),
		// Regs 674/675 (PV3/PV4) are fetched with the block but the LV
		// family has two MPPTs only, so they are not decoded.
		u16(FieldPV1Power, 672, 1, "PV1 input power (reg 672), W"),
		u16(FieldPV2Power, 673, 1, "PV2 input power (reg 673), W"),
	),
	Map:                        commonMapping(FieldPV1Power, FieldPV2Power),
	RatedPowerMinW:             threePhaseMinRatedW,
	RatedPowerMaxW:             threePhaseMaxRatedW,
	BatteryPositiveIsDischarge: true,
	GridPositiveIsExport:       false,
}

// ProfileThreePhaseHV is the register map of Deye high-voltage three-phase
// hybrids: SUN-5..50K-SG01HP3(-EU) (device type 0x0006) and the 6-15 kW HV
// family (0x0600). They share the LV register layout but report PV string
// power and battery power in 10 W units and battery voltage in 0.1 V (the
// battery runs at 160..800 V), and have up to four PV strings (regs 672..675,
// voltages/currents 676..683), all of which feed Telemetry.PVPowerW.
//
// Sources: Deye "Modbus RTU protocol for three-phase HV hybrid inverter" and
// the kellerza/sunsynk three_phase_hv definitions (PV1..PV4 power x10,
// battery voltage x0.1, battery power x10). Holding registers, FC 0x03.
var ProfileThreePhaseHV = &Profile{
	Name:            "deye_three_phase_hv",
	Model:           "Deye SUN-xK-SG01HP3 three-phase HV hybrid",
	Phases:          3,
	DeviceTypeCodes: []uint16{DeviceTypeThreePhaseHVHyb, DeviceTypeThreePhaseHV15},
	FC:              protocol.FCReadHolding,
	Blocks:          threePhaseBlocks(98), // 586..683
	Fast:            threePhaseFast,
	Fields: append(threePhaseCommonFields(),
		u16(FieldBatteryVoltage, 587, 0.1, "Battery voltage (reg 587), 0.1 V (high-voltage battery)"),
		i16(FieldBatteryPower, 590, 10, "Battery power (reg 590), 10 W, + discharge / - charge"),
		u16(FieldPV1Power, 672, 10, "PV1 input power (reg 672), 10 W"),
		u16(FieldPV2Power, 673, 10, "PV2 input power (reg 673), 10 W"),
		u16(FieldPV3Power, 674, 10, "PV3 input power (reg 674), 10 W (0 on 2-MPPT units)"),
		u16(FieldPV4Power, 675, 10, "PV4 input power (reg 675), 10 W (0 on 2/3-MPPT units)"),
		u16("pv3_voltage_v", 680, 0.1, "PV3 voltage (reg 680), 0.1 V"),
		u16("pv3_current_a", 681, 0.1, "PV3 current (reg 681), 0.1 A"),
		u16("pv4_voltage_v", 682, 0.1, "PV4 voltage (reg 682), 0.1 V"),
		u16("pv4_current_a", 683, 0.1, "PV4 current (reg 683), 0.1 A"),
	),
	Map:                        commonMapping(FieldPV1Power, FieldPV2Power, FieldPV3Power, FieldPV4Power),
	RatedPowerMinW:             threePhaseMinRatedW,
	RatedPowerMaxW:             threePhaseMaxRatedW,
	BatteryPositiveIsDischarge: true,
	GridPositiveIsExport:       false,
}

// Profiles lists every shipped profile in detection order.
var Profiles = []*Profile{ProfileSinglePhase, ProfileThreePhase, ProfileThreePhaseHV}

// DefaultProfile is used when the device type is unknown and no hint matches.
var DefaultProfile = ProfileSinglePhase

// ProfileByDeviceType returns the profile whose DeviceTypeCodes contain
// code, or nil.
func ProfileByDeviceType(code uint16) *Profile {
	for _, p := range Profiles {
		if p.Matches(code) {
			return p
		}
	}
	return nil
}

// ProfileByHint interprets a model string typed by the user or stored in
// domain.Inverter.Model ("Deye SUN-12K-SG04LP3", "SUN-20K-SG01HP3-EU-AM2",
// "AI-W5.1", a Profile.Name) and returns the profile it designates, or nil
// when the string does not pin one down. A bare "three phase" is such a
// case: the LV and HV three-phase families decode differently, so the
// driver must detect the family from the device-type register instead.
func ProfileByHint(hint string) *Profile {
	hint = strings.TrimSpace(hint)
	if hint == "" {
		return nil
	}
	for _, p := range Profiles {
		if strings.EqualFold(hint, p.Name) {
			return p
		}
	}
	h := strings.NewReplacer(" ", "", "-", "", "_", "").Replace(strings.ToLower(hint))
	for _, key := range []string{"sg01hp3", "hp3"} {
		if strings.Contains(h, key) {
			return ProfileThreePhaseHV
		}
	}
	for _, key := range []string{"sg04lp3", "lp3"} {
		if strings.Contains(h, key) {
			return ProfileThreePhase
		}
	}
	for _, key := range []string{"lp1", "singlephase", "1phase", "single", "aiw5", "w5.1", "однофаз"} {
		if strings.Contains(h, key) {
			return ProfileSinglePhase
		}
	}
	return nil
}
