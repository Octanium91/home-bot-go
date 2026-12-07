//go:build loadtest

// Command loadtest runs the synthetic load test of docs/LOADTEST.md.
//
//	go run -tags loadtest ./cmd/loadtest -scenario smoke
//	go run -tags loadtest ./cmd/loadtest -scenario full
//	go run -tags loadtest ./cmd/loadtest -scenario soak
//	go run -tags loadtest ./cmd/loadtest preflight
//	go run -tags loadtest ./cmd/loadtest down
package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"time"

	"github.com/Octanium91/home-bot-go/internal/loadtest/scenario"
)

func main() {
	cmd := "run"
	args := os.Args[1:]
	if len(args) > 0 && (args[0] == "run" || args[0] == "preflight" || args[0] == "down") {
		cmd, args = args[0], args[1:]
	}
	fs := flag.NewFlagSet("loadtest", flag.ExitOnError)
	name := fs.String("scenario", "smoke", "smoke (about 15 minutes, a twentieth of the fleet), full (section 7, about 100 minutes) or soak (7.5, about 9 hours)")
	duration := fs.Duration("duration", 0, "length of the steady state (0: the scenario's own)")
	soak := fs.Duration("soak", 0, "length of the soak (scenario soak; 0: 8 hours)")
	stamp := time.Now().Format("20060102-150405")
	out := fs.String("out", filepath.Join("loadtest-results", stamp), "directory for results.json, summary.txt and the logs")
	work := fs.String("work", "", "directory for the bot's binary and settings (default: <out>/work)")
	keep := fs.Bool("keep", false, "leave the hb-load- containers running afterwards")
	_ = fs.Parse(args)

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()

	if cmd == "down" {
		if err := scenario.ContainersDown(ctx); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		return
	}
	c, err := scenario.Preset(*name, *duration)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}
	repo, err := os.Getwd()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	if _, err := os.Stat(filepath.Join(repo, "go.mod")); err != nil {
		fmt.Fprintln(os.Stderr, "run it from the repository root")
		os.Exit(2)
	}
	if *soak > 0 && c.Soak > 0 {
		c.Soak = *soak
	}
	c.Repo, c.Keep = repo, *keep
	c.Out, _ = filepath.Abs(*out)
	if *work == "" {
		*work = filepath.Join(c.Out, "work")
	}
	c.Work, _ = filepath.Abs(*work)

	if errs := scenario.Preflight(ctx, c); len(errs) > 0 {
		for _, e := range errs {
			fmt.Fprintln(os.Stderr, "preflight:", e)
		}
		os.Exit(1)
	}
	if cmd == "preflight" {
		fmt.Println("preflight: ready")
		return
	}
	fmt.Printf("load test %s; results in %s\n", c.Scenario, c.Out)
	if err := scenario.Run(ctx, c); err != nil {
		fmt.Fprintln(os.Stderr, "loadtest:", err)
		fmt.Printf("results (partial) in %s\n", c.Out)
		os.Exit(1)
	}
	fmt.Printf("done: %s\n", filepath.Join(c.Out, "summary.txt"))
}
