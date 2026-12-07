package app

import (
	"context"
	"fmt"
	"log/slog"

	"github.com/Octanium91/home-bot-go/internal/devices"
	"github.com/Octanium91/home-bot-go/internal/devices/wifi/matter"
	"github.com/Octanium91/home-bot-go/internal/devices/wifi/miio"
	"github.com/Octanium91/home-bot-go/internal/devices/wifi/scan"
	"github.com/Octanium91/home-bot-go/internal/devices/wifi/shelly"
	"github.com/Octanium91/home-bot-go/internal/devices/wifi/sonoff"
	"github.com/Octanium91/home-bot-go/internal/devices/wifi/tasmota"
	"github.com/Octanium91/home-bot-go/internal/devices/wifi/tuya"
	"github.com/Octanium91/home-bot-go/internal/devices/wifi/yeelight"
)

// wifiDrivers are the drivers of the Wi-Fi devices (internal/devices,
// driver.go), one per brand.
func wifiDrivers() []devices.Driver {
	return tuneDrivers([]devices.Driver{tuya.New(), miio.New(), shelly.New(), tasmota.New(), yeelight.New(), sonoff.New(), matter.New()})
}

// wifiTools finds Wi-Fi devices for the chat (telegram.WiFiTools).
type wifiTools struct {
	hub *devices.Hub
	log *slog.Logger
}

// Scan searches the home network with every driver.
func (w wifiTools) Scan(ctx context.Context) ([]devices.Found, error) {
	return scan.Scan(ctx, w.hub.Drivers(), scanOptions(scan.Options{Log: w.log}))
}

// Probe asks the driver of brand whether its device answers at addr.
func (w wifiTools) Probe(ctx context.Context, brand, addr string) (devices.Found, error) {
	for _, d := range w.hub.Drivers() {
		if d.Brand() == brand {
			return d.Probe(ctx, addr)
		}
	}
	return devices.Found{}, fmt.Errorf("%w: %s", devices.ErrNotThis, brand)
}

// TuyaFile reads tinytuya's devices.json.
func (w wifiTools) TuyaFile(data []byte) ([]devices.Import, error) {
	list, err := tuya.ParseDevicesJSON(data)
	if err != nil {
		return nil, err
	}
	out := make([]devices.Import, 0, len(list))
	for _, imp := range list {
		if imp.Key == "" || imp.Found.ID == "" {
			continue
		}
		out = append(out, devices.Import{Found: imp.Found, Secret: imp.Key, Mapping: imp.Mapping})
	}
	return out, nil
}
