//go:build !loadtest

package app

import (
	"log/slog"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Octanium91/home-bot-go/internal/devices"
	"github.com/Octanium91/home-bot-go/internal/devices/wifi/scan"
)

// The seams of the load test (docs/LOADTEST.md, 11.2): a release build
// talks to Telegram itself, has no debug listener, and searches the home
// network with the drivers as they are. loadtest.go replaces these under
// the loadtest build tag.

// telegramServer is the Bot API address; "" is Telegram's own.
func telegramServer() string { return "" }

// debugListener starts the debug listener of a load-test build.
func debugListener(*pgxpool.Pool, *slog.Logger) {}

// scanOptions are the options of a search of the network.
func scanOptions(o scan.Options) scan.Options { return o }

// tuneDrivers adjusts the Wi-Fi drivers of a load-test build.
func tuneDrivers(d []devices.Driver) []devices.Driver { return d }
