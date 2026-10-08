// Command bot is the entry point of the home management Telegram bot.
//
// The Telegram bot token comes from the environment (TELEGRAM_BOT_TOKEN);
// everything else the bot keeps in its settings file (-settings, the
// container's volume by default), asked for over Telegram and changed in
// /settings. The process runs until SIGINT / SIGTERM.
package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"syscall"

	"github.com/Octanium91/home-bot-go/internal/app"
	"github.com/Octanium91/home-bot-go/internal/buildinfo"
	"github.com/Octanium91/home-bot-go/internal/config"
)

func main() {
	path := flag.String("settings", config.DefaultPath, "the settings file of the bot")
	version := flag.Bool("version", false, "print the build and exit")
	flag.Parse()
	if *version {
		printVersion()
		return
	}

	token, err := config.Token()
	if err != nil {
		fmt.Fprintln(os.Stderr, "config:", err)
		os.Exit(2)
	}
	store, err := config.Open(*path)
	if err != nil {
		fmt.Fprintln(os.Stderr, "config:", err)
		os.Exit(2)
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	if err := app.Run(ctx, token, store); err != nil && ctx.Err() == nil {
		fmt.Fprintln(os.Stderr, "fatal:", err)
		os.Exit(1)
	}
}

// printVersion prints the build (internal/buildinfo), "unknown" for what
// a local build does not know.
func printVersion() {
	i := buildinfo.Get()
	or := func(s string) string {
		if s == "" {
			return "unknown"
		}
		return s
	}
	kind := "local build"
	if i.Release {
		kind = "build " + i.Number
	}
	date := "unknown"
	if !i.Date.IsZero() {
		date = i.Date.UTC().Format("2006-01-02 15:04 UTC")
	}
	commit := or(i.Commit)
	if i.Modified {
		commit += " (modified)"
	}
	fmt.Printf("home-bot %s\ncommit:   %s\nbuilt:    %s\nbuilt by: %s\n%s %s\n",
		kind, commit, date, or(i.BuiltBy), i.GoVersion, i.Platform)
}
