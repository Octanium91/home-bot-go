//go:build loadtest

// Package scenario runs the load test of docs/LOADTEST.md (section 7): the
// stack (Docker containers, the bot built with the loadtest tag), the
// simulators, the people through the Telegram stand-in, the phases and the
// events, and the measurements of section 8.
package scenario

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"time"

	"github.com/Octanium91/home-bot-go/internal/loadtest/plan"
	"github.com/Octanium91/home-bot-go/internal/loadtest/simscan"
)

// Config is one run.
type Config struct {
	// Scenario is "smoke", "full" or "soak".
	Scenario string
	// Scale of the fleet (1: section 1 of the design).
	Scale float64
	// Repo is the repository root (the bot is built from it); Work holds
	// the bot's settings directory and binary; Out the results.
	Repo, Work, Out string

	PGPort, MQTTPort           int
	TGAddr, DebugAddr, WebAddr string
	// TGDelay is the stand-in's delay per call.
	TGDelay time.Duration

	// The lengths of the phases and events.
	Steady     time.Duration // 7.3
	Quiet      time.Duration // between events
	GridOut    time.Duration // E1: how long the grid is lost
	OfflineFor time.Duration // E3
	WrongFor   time.Duration // E4: before the right key is given
	BadFor     time.Duration // E7
	BrokerDown time.Duration // E8
	TGOutage   time.Duration // E9
	// Counts of the events.
	Offline, Stalled                    int // E3
	WrongTuya, WrongXiaomi, WrongShelly int // E4
	RightKeys                           int // E4: given again through the chat
	StallFew, StallMany                 int // E5
	Burst                               int // E6: actions in a minute
	Mass                                int // E2: schedules due in one minute
	// Soak (7.5): how long, and how often E3 and E6 come; 0 runs the
	// events of 7.4 instead.
	Soak, SoakEvery time.Duration
	// Keep leaves the containers running after the run.
	Keep bool
}

// Preset returns the configuration of a scenario; duration, when not 0,
// is the steady state's length.
func Preset(name string, duration time.Duration) (*Config, error) {
	c := &Config{Scenario: name, PGPort: 55435, MQTTPort: 18831, TGAddr: "127.0.0.1:18090",
		DebugAddr: "127.0.0.1:18082", WebAddr: "127.0.0.1:18081", TGDelay: 50 * time.Millisecond}
	switch name {
	case "full", "soak":
		c.Scale = 1
		c.Steady, c.Quiet = 30*time.Minute, 4*time.Minute
		c.GridOut, c.OfflineFor, c.WrongFor, c.BadFor, c.BrokerDown, c.TGOutage =
			12*time.Minute, 5*time.Minute, 3*time.Minute, time.Minute, 3*time.Minute, 2*time.Minute
		c.Offline, c.Stalled = 100, 30
		c.WrongTuya, c.WrongXiaomi, c.WrongShelly, c.RightKeys = 20, 5, 5, 3
		c.StallFew, c.StallMany = 4, 10
		c.Burst, c.Mass = 200, 30
		if name == "soak" {
			c.Soak, c.SoakEvery = 8*time.Hour, 30*time.Minute
		}
	case "smoke":
		c.Scale = 0.05
		c.Steady, c.Quiet = 2*time.Minute, 20*time.Second
		c.GridOut, c.OfflineFor, c.WrongFor, c.BadFor, c.BrokerDown, c.TGOutage =
			4*time.Minute, 150*time.Second, 75*time.Second, 20*time.Second, 75*time.Second, 45*time.Second
		c.Offline, c.Stalled = 8, 3
		c.WrongTuya, c.WrongXiaomi, c.WrongShelly, c.RightKeys = 1, 1, 1, 1
		c.StallFew, c.StallMany = 1, 3
		c.Burst, c.Mass = 30, 8
	default:
		return nil, fmt.Errorf("scenario %q: smoke, full or soak", name)
	}
	if duration > 0 {
		c.Steady = duration
	}
	return c, nil
}

// Preflight checks what 7.1 asks before anything starts; a failure says
// what to do.
func Preflight(ctx context.Context, c *Config) []error {
	var errs []error
	if err := DockerOK(ctx); err != nil {
		errs = append(errs, fmt.Errorf("Docker does not answer (start Docker Desktop): %w", err))
	}
	for _, a := range []string{c.TGAddr, c.DebugAddr, c.WebAddr, fmt.Sprintf("127.0.0.1:%d", c.PGPort), fmt.Sprintf("127.0.0.1:%d", c.MQTTPort)} {
		if err := portFree("tcp", a); err != nil {
			errs = append(errs, fmt.Errorf("%s is taken (another run, or change the port): %w", a, err))
		}
	}
	// One address per brand on the brand's port, the search responder,
	// and port 80 (Shelly, Tasmota).
	for _, a := range []string{"127.10.0.1:6668", "127.12.0.1:80", "127.13.0.1:80", "127.14.0.1:55443", "127.15.0.1:8081", "127.20.0.1:502", "127.20.0.2:8899"} {
		if err := portFree("tcp", a); err != nil {
			errs = append(errs, fmt.Errorf("loopback address %s cannot be bound (port 80 held by another program on all addresses?): %w", a, err))
		}
	}
	for _, a := range []string{"127.11.0.1:54321", fmt.Sprintf("%s:%d", plan.ResponderHost, simscan.MDNSPort), plan.ResponderHost + ":1982"} {
		if err := portFree("udp", a); err != nil {
			errs = append(errs, fmt.Errorf("UDP %s cannot be bound: %w", a, err))
		}
	}
	if out, _ := docker(ctx, "ps", "-a", "--filter", "name=hb-load-", "--format", "{{.Names}}"); out != "" {
		errs = append(errs, fmt.Errorf("containers of an earlier run exist (%s): run `loadtest down` first", out))
	}
	for _, d := range []string{c.Work, c.Out} {
		if entries, err := os.ReadDir(d); err == nil && len(entries) > 0 {
			errs = append(errs, fmt.Errorf("%s is not empty: give another -out / -work or empty it", d))
		}
	}
	if _, err := net.LookupHost("localhost"); err != nil {
		errs = append(errs, errors.New("localhost does not resolve"))
	}
	return errs
}
