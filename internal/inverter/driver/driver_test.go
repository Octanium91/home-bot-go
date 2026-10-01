package driver

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/Octanium91/home-bot-go/internal/domain"
	"github.com/Octanium91/home-bot-go/internal/inverter/deye"
	"github.com/Octanium91/home-bot-go/internal/inverter/protocol/modbustest"
)

func TestOpenModbusTCP(t *testing.T) {
	srv := modbustest.Start(t, deye.SampleRegisters(deye.ProfileSinglePhase))
	inv := &domain.Inverter{Host: srv.Host(), Port: srv.Port(), Protocol: domain.ProtocolModbusTCP}
	d, err := Open(context.Background(), inv)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer d.Close()

	info, err := d.Info(context.Background())
	if err != nil {
		t.Fatalf("Info: %v", err)
	}
	if info.Serial != "2306012345" || info.RatedPowerW != 6000 {
		t.Fatalf("info = %+v", info)
	}
	tel, err := d.Read(context.Background())
	if err != nil {
		t.Fatalf("Read: %v", err)
	}
	if tel.BatterySOC != 78 || tel.BatteryPowerW != 1500 {
		t.Fatalf("telemetry = %+v", tel)
	}
}

func TestOpenSolarman(t *testing.T) {
	const serial = 4011223344
	srv := modbustest.StartSolarman(t, serial, deye.SampleRegisters(deye.ProfileThreePhase))
	inv := &domain.Inverter{
		Host:         srv.Host(),
		Port:         srv.Port(),
		Protocol:     domain.ProtocolSolarmanV5,
		LoggerSerial: serial,
		UnitID:       1,
		Model:        "Deye SUN-12K-SG04LP3",
	}
	d, err := OpenWithTimeout(context.Background(), inv, time.Second)
	if err != nil {
		t.Fatalf("OpenWithTimeout: %v", err)
	}
	defer d.Close()
	info, err := d.Info(context.Background())
	if err != nil {
		t.Fatalf("Info: %v", err)
	}
	if info.RatedPowerW != 12000 {
		t.Fatalf("info = %+v", info)
	}
	if dd, ok := d.(*deye.Driver); !ok || dd.Profile() != deye.ProfileThreePhase {
		t.Fatalf("driver = %T, profile forced by model hint expected", d)
	}
}

func TestOpenValidation(t *testing.T) {
	tests := []struct {
		name string
		inv  *domain.Inverter
		want error
	}{
		{"nil", nil, domain.ErrValidation},
		{"unsupported protocol", &domain.Inverter{Host: "10.0.0.1", Protocol: "mqtt"}, domain.ErrUnsupportedProtocol},
		{"empty protocol", &domain.Inverter{Host: "10.0.0.1"}, domain.ErrUnsupportedProtocol},
		{"empty host", &domain.Inverter{Protocol: domain.ProtocolModbusTCP}, domain.ErrValidation},
		{"bad port", &domain.Inverter{Host: "10.0.0.1", Port: 70000, Protocol: domain.ProtocolModbusTCP}, domain.ErrValidation},
		{"solarman without serial", &domain.Inverter{Host: "10.0.0.1", Protocol: domain.ProtocolSolarmanV5}, domain.ErrValidation},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, err := Open(context.Background(), tc.inv)
			if !errors.Is(err, tc.want) {
				t.Fatalf("err = %v, want %v", err, tc.want)
			}
		})
	}
}

func TestOpenDefaults(t *testing.T) {
	// Port 0 -> protocol default; unit 0 -> 1. Open must not dial, so an
	// unreachable host is fine here.
	inv := &domain.Inverter{Host: "192.0.2.1", Protocol: domain.ProtocolModbusTCP}
	d, err := Open(context.Background(), inv)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer d.Close()
	if inv.Port != 0 || inv.UnitID != 0 {
		t.Fatal("Open must not mutate the inverter")
	}

	// A cancelled context is refused up front.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := Open(ctx, inv); !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
}

func TestOpenUnreachable(t *testing.T) {
	// TEST-NET-1 address: nothing answers, connect times out quickly.
	inv := &domain.Inverter{Host: "192.0.2.1", Protocol: domain.ProtocolModbusTCP}
	d, err := OpenWithTimeout(context.Background(), inv, 200*time.Millisecond)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer d.Close()
	start := time.Now()
	_, err = d.Info(context.Background())
	if !errors.Is(err, domain.ErrDeviceUnreachable) {
		t.Fatalf("err = %v, want ErrDeviceUnreachable", err)
	}
	if el := time.Since(start); el > 3*time.Second {
		t.Fatalf("probe took %s, timeout not applied", el)
	}
}
