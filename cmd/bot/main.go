// Command bot is the entry point of the home management Telegram bot.
//
// The bot keeps its settings in a file (-settings, the container's volume by
// default) and sets itself up in its web panel (port 8080, the home network
// only; -web-addr, else web_addr of the settings, sets where it listens):
// the database when the one of docker compose does not answer, then the
// Telegram token, which it keeps in the database, sealed. A
// TELEGRAM_BOT_TOKEN in the environment (an earlier version needed it) is
// taken over into the database once. The process runs until SIGINT /
// SIGTERM.
package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"syscall"
	_ "time/tzdata" // the zones of the homes on a host without them (the bare binary)

	"github.com/Octanium91/home-bot-go/internal/app"
	"github.com/Octanium91/home-bot-go/internal/buildinfo"
	"github.com/Octanium91/home-bot-go/internal/config"
)

func main() {
	path := flag.String("settings", config.DefaultPath, "the settings file of the bot")
	version := flag.Bool("version", false, "print the build and exit")
	webAddr := flag.String("web-addr", "", `where the web panel listens: "host:port", ":port" or a port (default: web_addr of the settings, ":8080")`)
	flag.Parse()
	if *version {
		printVersion()
		return
	}
	if *webAddr != "" {
		addr, err := config.ParseWebAddr(*webAddr)
		if err != nil {
			fmt.Fprintln(os.Stderr, "-web-addr:", err)
			os.Exit(2)
		}
		*webAddr = addr
	}

	store, err := config.Open(*path)
	if err != nil {
		fmt.Fprintln(os.Stderr, "config:", err)
		os.Exit(2)
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	if err := app.Run(ctx, store, config.EnvToken(), *webAddr); err != nil && ctx.Err() == nil {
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
