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
	"github.com/Octanium91/home-bot-go/internal/config"
)

func main() {
	path := flag.String("settings", config.DefaultPath, "the settings file of the bot")
	flag.Parse()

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
