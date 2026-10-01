// Package driver is the domain.DriverFactory: it turns a configured
// domain.Inverter into a ready-to-use domain.Driver by picking the transport
// (Modbus TCP or Solarman V5) and wrapping it in the Deye register driver.
//
// Open does not touch the network; the first Read / Info call dials.
package driver

import (
	"context"
	"fmt"
	"net"
	"strconv"
	"strings"
	"time"

	"github.com/Octanium91/home-bot-go/internal/domain"
	"github.com/Octanium91/home-bot-go/internal/inverter/deye"
	"github.com/Octanium91/home-bot-go/internal/inverter/protocol"
)

// DefaultTimeout bounds every request of drivers created by Open.
const DefaultTimeout = 5 * time.Second

// DefaultUnitID is the Modbus slave id used when the inverter has none set.
const DefaultUnitID uint8 = 1

// Compile-time check: Open matches domain.DriverFactory.
var _ domain.DriverFactory = Open

// Open creates a driver for inv with DefaultTimeout. It validates the
// protocol (domain.ErrUnsupportedProtocol), applies the protocol default
// port when Port is 0 and DefaultUnitID when UnitID is 0, and requires a
// logger serial for Solarman V5 (domain.ErrValidation otherwise).
func Open(ctx context.Context, inv *domain.Inverter) (domain.Driver, error) {
	return OpenWithTimeout(ctx, inv, DefaultTimeout)
}

// OpenWithTimeout is Open with an explicit per-request timeout; discovery
// uses a short one for fast probing. A non-positive timeout means
// DefaultTimeout.
func OpenWithTimeout(ctx context.Context, inv *domain.Inverter, timeout time.Duration) (domain.Driver, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if inv == nil {
		return nil, fmt.Errorf("%w: nil inverter", domain.ErrValidation)
	}
	if !inv.Protocol.Valid() {
		return nil, fmt.Errorf("%w: %q", domain.ErrUnsupportedProtocol, inv.Protocol)
	}
	host := strings.TrimSpace(inv.Host)
	if host == "" {
		return nil, fmt.Errorf("%w: inverter host is empty", domain.ErrValidation)
	}
	port := inv.Port
	if port == 0 {
		port = inv.Protocol.DefaultPort()
	}
	if port < 1 || port > 65535 {
		return nil, fmt.Errorf("%w: port %d out of range", domain.ErrValidation, port)
	}
	unitID := inv.UnitID
	if unitID == 0 {
		unitID = DefaultUnitID
	}
	if timeout <= 0 {
		timeout = DefaultTimeout
	}
	addr := net.JoinHostPort(host, strconv.Itoa(port))

	var transport protocol.Transport
	switch inv.Protocol {
	case domain.ProtocolModbusTCP:
		transport = protocol.NewModbusTCP(addr, timeout)
	case domain.ProtocolSolarmanV5:
		if inv.LoggerSerial == 0 {
			return nil, fmt.Errorf("%w: solarman v5 requires the logger serial", domain.ErrValidation)
		}
		transport = protocol.NewSolarmanV5(addr, inv.LoggerSerial, timeout)
	default:
		return nil, fmt.Errorf("%w: %q", domain.ErrUnsupportedProtocol, inv.Protocol)
	}
	return deye.NewDriver(transport, unitID, inv.Model), nil
}
