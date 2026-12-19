package telegram

import (
	"context"
	"errors"
	"net"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/go-telegram/bot/models"

	"github.com/Octanium91/home-bot-go/internal/config"
	"github.com/Octanium91/home-bot-go/internal/domain"
	"github.com/Octanium91/home-bot-go/internal/fsm"
	"github.com/Octanium91/home-bot-go/internal/service"
	"github.com/Octanium91/home-bot-go/internal/web"
)

// settings_bot.go is the "🛠 For technicians" submenu of /settings → 🛠 System ("set:bot:<arg>"):
// the settings of the whole bot (Deps.Settings, the file config.Store
// keeps), which once were environment variables. The database comes
// first: another connection string is tried before it is stored (the
// message carrying it is deleted at once, it holds the password). Any
// change restarts the bot to take effect (Deps.Restart, once the update is
// handled): a few seconds, nothing is lost.

// maxScanConcurrency bounds the parallel probes of a scan.
const maxScanConcurrency = 1024

// Validation reasons of the bot settings ("bot.validation.<reason>").
const (
	reasonBotDuration    = "bot_duration"
	reasonBotPorts       = "bot_ports"
	reasonBotSubnets     = "bot_subnets"
	reasonBotConcurrency = "bot_concurrency"
)

// botSettingsMenu renders the settings of the bot and the buttons that
// change them.
func (b *Bot) botSettingsMenu(c *call) (string, *models.InlineKeyboardMarkup) {
	lang := c.lang
	s := b.deps.Settings.Get()
	subnets := b.t(lang, "bot.botset.subnets_auto")
	if len(s.ScanSubnets) > 0 {
		subnets = strings.Join(s.ScanSubnets, ", ")
	}
	web := b.t(lang, "bot.botset.web_off")
	webBtn := "bot.botset.btn_web_off"
	if !s.WebDisabled {
		// The address the panel listens on (the flag over the file).
		addr := s.WebAddr
		if b.cfg.WebAddr != "" {
			addr = b.cfg.WebAddr
		}
		_, port, _ := net.SplitHostPort(addr)
		web = b.t(lang, "bot.botset.web_on", map[string]any{"Port": port})
		webBtn = "bot.botset.btn_web_on"
	}
	text := b.t(lang, "bot.botset.summary", map[string]any{
		"Web":           web,
		"Database":      config.DatabaseName(s.DatabaseURL),
		"OllamaTimeout": shortDuration(s.OllamaTimeout),
		"Subnets":       subnets,
		"Ports":         joinInts(s.ScanPorts),
		"ScanTimeout":   shortDuration(s.ScanTimeout),
		"Concurrency":   s.ScanConcurrency,
		"Poll":          shortDuration(s.InverterPollInterval),
		"Prolonged":     shortDuration(s.InverterProlongedDuration),
		"Timezone":      s.DefaultTimezone,
		"LogLevel":      s.LogLevel,
	})
	set := func(id, arg string) models.InlineKeyboardButton {
		return btn(b.t(lang, id), cbSet+"bot:"+arg)
	}
	rows := [][]models.InlineKeyboardButton{row(set("bot.botset.btn_db", "db"), set(webBtn, "web"))}
	if b.deps.SaveToken != nil {
		rows = append(rows, row(set("bot.botset.btn_token", "token")))
	}
	return text, keyboard(append(rows,
		row(set("bot.botset.btn_ollama_timeout", "ollama_timeout"), set("bot.botset.btn_subnets", "subnets")),
		row(set("bot.botset.btn_ports", "ports"), set("bot.botset.btn_scan_timeout", "scan_timeout")),
		row(set("bot.botset.btn_concurrency", "concurrency"), set("bot.botset.btn_poll", "poll")),
		row(set("bot.botset.btn_prolonged", "prolonged"), set("bot.botset.btn_tz", "tz")),
		row(set("bot.botset.btn_log", "log")),
		b.backRow(lang, cbSet+"sys"),
	)...)
}

// botStates are the text inputs of the menu by their argument.
var botStates = map[string]fsm.State{
	"db":             stSettingsBotDB,
	"token":          stSettingsBotToken,
	"ollama_timeout": stSettingsBotOllamaTimeout,
	"subnets":        stSettingsBotSubnets,
	"ports":          stSettingsBotPorts,
	"scan_timeout":   stSettingsBotScanTimeout,
	"concurrency":    stSettingsBotConcurrency,
	"poll":           stSettingsBotPoll,
	"prolonged":      stSettingsBotProlonged,
	"tz":             stSettingsBotTimezone,
}

// cbBotSettings handles "set:bot[:<arg>[:<value>]]".
func (b *Bot) cbBotSettings(ctx context.Context, c *call, parts []string) {
	lang := c.lang
	if b.deps.Settings == nil {
		b.answer(ctx, c, b.t(lang, "core.invalid_choice"), false)
		return
	}
	arg := part(parts, 1)
	switch {
	case arg == "":
		text, kb := b.botSettingsMenu(c)
		b.answer(ctx, c, "", false)
		b.edit(ctx, c, text, kb)
	case arg == "web":
		// The panel comes and goes with the restart.
		if err := b.deps.Settings.Update(func(s *config.Config) { s.WebDisabled = !s.WebDisabled }); err != nil {
			b.answer(ctx, c, b.errorMessage(lang, err), true)
			return
		}
		b.answer(ctx, c, "", false)
		b.edit(ctx, c, b.t(lang, "bot.botset.saved"), nil)
		b.restartWanted.Store(true)
	case arg == "token" && b.deps.SaveToken == nil:
		b.answer(ctx, c, b.t(lang, "core.invalid_choice"), false)
	case arg == "log" && part(parts, 2) == "":
		cur := b.deps.Settings.Get().LogLevel
		var levels []models.InlineKeyboardButton
		for _, l := range config.LogLevels {
			label := l
			if l == cur {
				label = markOn + " " + l
			}
			levels = append(levels, btn(label, cbSet+"bot:log:"+l))
		}
		b.answer(ctx, c, "", false)
		b.edit(ctx, c, b.t(lang, "bot.botset.prompt.log"), keyboard(levels, b.backRow(lang, cbSet+"bot")))
	case arg == "log":
		level := part(parts, 2)
		if !slices.Contains(config.LogLevels, level) {
			b.answer(ctx, c, b.t(lang, "core.invalid_choice"), false)
			return
		}
		if err := b.deps.Settings.Update(func(s *config.Config) { s.LogLevel = level }); err != nil {
			b.answer(ctx, c, b.errorMessage(lang, err), true)
			return
		}
		b.answer(ctx, c, "", false)
		b.edit(ctx, c, b.t(lang, "bot.botset.saved"), nil)
		b.restartWanted.Store(true)
	default:
		state, ok := botStates[arg]
		if !ok {
			b.answer(ctx, c, b.t(lang, "core.invalid_choice"), false)
			return
		}
		b.answer(ctx, c, "", false)
		b.startInput(ctx, c, state, nil)
	}
}

// botPrompt builds the prompt of a text input: the message id with the
// current value.
func (b *Bot) botPrompt(id string, current func(config.Config) string) func(context.Context, *call, *fsm.Session) (string, *models.InlineKeyboardMarkup) {
	return func(_ context.Context, c *call, _ *fsm.Session) (string, *models.InlineKeyboardMarkup) {
		return b.t(c.lang, id, map[string]any{"Current": current(b.deps.Settings.Get())}),
			keyboard(b.cancelRow(c.lang, cbSet+"cancel"))
	}
}

// botSaved tells that a setting is saved and asks for the restart.
func (b *Bot) botSaved(ctx context.Context, c *call, _ *fsm.Session) {
	b.reply(ctx, c, b.t(c.lang, "bot.botset.saved"), nil)
	b.restartWanted.Store(true)
}

// botDuration builds the apply of a duration setting.
func (b *Bot) botDuration(set func(*config.Config, time.Duration)) func(context.Context, *call, *fsm.Session, string) error {
	return func(_ context.Context, _ *call, _ *fsm.Session, text string) error {
		d, err := config.ParseDuration(text)
		if err != nil {
			return &service.ValidationError{Reason: reasonBotDuration}
		}
		return b.deps.Settings.Update(func(s *config.Config) { set(s, d) })
	}
}

// registerBotSettingsStates registers the text inputs of the menu.
func (b *Bot) registerBotSettingsStates() {
	b.inputs[stSettingsBotDB] = textInput{prompt: b.botPrompt("bot.botset.prompt.db", func(s config.Config) string {
		return config.DatabaseName(s.DatabaseURL)
	})}
	b.fsm.Register(stSettingsBotDB, b.withCall(b.stBotDatabase))
	b.inputs[stSettingsBotToken] = textInput{prompt: func(_ context.Context, c *call, _ *fsm.Session) (string, *models.InlineKeyboardMarkup) {
		return b.t(c.lang, "bot.botset.prompt.token"), keyboard(b.cancelRow(c.lang, cbSet+"cancel"))
	}}
	b.fsm.Register(stSettingsBotToken, b.withCall(b.stBotToken))

	durations := []struct {
		state fsm.State
		id    string
		get   func(config.Config) time.Duration
		set   func(*config.Config, time.Duration)
	}{
		{stSettingsBotOllamaTimeout, "bot.botset.prompt.ollama_timeout", func(s config.Config) time.Duration { return s.OllamaTimeout },
			func(s *config.Config, d time.Duration) { s.OllamaTimeout = d }},
		{stSettingsBotScanTimeout, "bot.botset.prompt.scan_timeout", func(s config.Config) time.Duration { return s.ScanTimeout },
			func(s *config.Config, d time.Duration) { s.ScanTimeout = d }},
		{stSettingsBotPoll, "bot.botset.prompt.poll", func(s config.Config) time.Duration { return s.InverterPollInterval },
			func(s *config.Config, d time.Duration) { s.InverterPollInterval = d }},
		{stSettingsBotProlonged, "bot.botset.prompt.prolonged", func(s config.Config) time.Duration { return s.InverterProlongedDuration },
			func(s *config.Config, d time.Duration) { s.InverterProlongedDuration = d }},
	}
	for _, d := range durations {
		b.registerTextInput(d.state, textInput{
			prompt: b.botPrompt(d.id, func(s config.Config) string { return shortDuration(d.get(s)) }),
			apply:  b.botDuration(d.set),
			done:   b.botSaved,
		})
	}
	b.registerTextInput(stSettingsBotSubnets, textInput{
		prompt: b.botPrompt("bot.botset.prompt.subnets", func(s config.Config) string {
			if len(s.ScanSubnets) == 0 {
				return "auto"
			}
			return strings.Join(s.ScanSubnets, ", ")
		}),
		apply: func(_ context.Context, _ *call, _ *fsm.Session, text string) error {
			subnets, err := config.ParseSubnets(text)
			if err != nil {
				return &service.ValidationError{Reason: reasonBotSubnets}
			}
			return b.deps.Settings.Update(func(s *config.Config) { s.ScanSubnets = subnets })
		},
		done: b.botSaved,
	})
	b.registerTextInput(stSettingsBotPorts, textInput{
		prompt: b.botPrompt("bot.botset.prompt.ports", func(s config.Config) string { return joinInts(s.ScanPorts) }),
		apply: func(_ context.Context, _ *call, _ *fsm.Session, text string) error {
			ports, err := config.ParsePorts(text)
			if err != nil {
				return &service.ValidationError{Reason: reasonBotPorts}
			}
			return b.deps.Settings.Update(func(s *config.Config) { s.ScanPorts = ports })
		},
		done: b.botSaved,
	})
	b.registerTextInput(stSettingsBotConcurrency, textInput{
		prompt: b.botPrompt("bot.botset.prompt.concurrency", func(s config.Config) string { return strconv.Itoa(s.ScanConcurrency) }),
		apply: func(_ context.Context, _ *call, _ *fsm.Session, text string) error {
			n, ok := parseInt(text)
			if !ok || n < 1 || n > maxScanConcurrency {
				return &service.ValidationError{Reason: reasonBotConcurrency}
			}
			return b.deps.Settings.Update(func(s *config.Config) { s.ScanConcurrency = n })
		},
		done: b.botSaved,
	})
	b.registerTextInput(stSettingsBotTimezone, textInput{
		prompt: b.botPrompt("bot.botset.prompt.tz", func(s config.Config) string { return s.DefaultTimezone }),
		apply: func(_ context.Context, _ *call, _ *fsm.Session, text string) error {
			tz := strings.TrimSpace(text)
			if err := config.ValidTimezone(tz); err != nil {
				return &service.ValidationError{Reason: service.ReasonTimezone}
			}
			return b.deps.Settings.Update(func(s *config.Config) { s.DefaultTimezone = tz })
		},
		done: b.botSaved,
	})
}

// stBotDatabase takes another connection string: it must connect before
// it is stored, and then the bot restarts in that database (which has its
// own data: an empty one starts the set-up anew).
func (b *Bot) stBotDatabase(ctx context.Context, c *call, s *fsm.Session, ev fsm.Event) (fsm.State, error) {
	lang := c.lang
	prompt := func() {
		text, kb := b.inputs[stSettingsBotDB].prompt(ctx, c, s)
		b.reply(ctx, c, text, kb)
	}
	if ev.Kind != fsm.EventText {
		b.answer(ctx, c, b.t(lang, "core.invalid_choice"), false)
		prompt()
		return s.State, nil
	}
	// It carries the password: gone from the chat at once.
	b.deleteMessage(ctx, c.chatID, c.in.messageID)
	dsn := strings.TrimSpace(ev.Text)
	name := config.DatabaseName(dsn)
	switch {
	case name == "":
		b.reply(ctx, c, b.t(lang, "bot.setup.bad_url"), keyboard(b.cancelRow(lang, cbSet+"cancel")))
		return s.State, nil
	case dsn == b.deps.Settings.Get().DatabaseURL:
		b.reply(ctx, c, b.t(lang, "bot.botset.db_same", map[string]any{"Name": name}), nil)
		return fsm.StateIdle, nil
	case b.deps.CheckDatabase == nil:
		return s.State, domain.ErrFeatureDisabled
	}
	b.reply(ctx, c, b.t(lang, "bot.setup.checking", map[string]any{"Name": name}), nil)
	if err := b.deps.CheckDatabase(ctx, dsn); err != nil {
		reason := config.HidePassword(err.Error(), dsn, 300)
		b.log.Info("telegram: another database does not answer", "database", name, "err", reason)
		b.reply(ctx, c, b.t(lang, "bot.setup.failed", map[string]any{"Name": name, "Error": reason}),
			keyboard(b.cancelRow(lang, cbSet+"cancel")))
		return s.State, nil
	}
	if err := b.deps.Settings.Update(func(cfg *config.Config) { cfg.DatabaseURL = dsn }); err != nil {
		return s.State, err
	}
	b.log.Info("telegram: the database is changed", "database", name, "by", c.actor.ID)
	b.reply(ctx, c, b.t(lang, "bot.botset.db_saved", map[string]any{"Name": name}), nil)
	b.restartWanted.Store(true)
	return fsm.StateIdle, nil
}

// stBotToken takes another Telegram token: Telegram must know it before it
// is stored (sealed, in the database), then the bot restarts with it.
func (b *Bot) stBotToken(ctx context.Context, c *call, s *fsm.Session, ev fsm.Event) (fsm.State, error) {
	lang := c.lang
	if ev.Kind != fsm.EventText {
		b.answer(ctx, c, b.t(lang, "core.invalid_choice"), false)
		text, kb := b.inputs[stSettingsBotToken].prompt(ctx, c, s)
		b.reply(ctx, c, text, kb)
		return s.State, nil
	}
	// It is the key to the bot: gone from the chat at once.
	b.deleteMessage(ctx, c.chatID, c.in.messageID)
	token := strings.TrimSpace(ev.Text)
	switch {
	case !web.ValidToken(token):
		b.reply(ctx, c, b.t(lang, "bot.botset.token_bad"), keyboard(b.cancelRow(lang, cbSet+"cancel")))
		return s.State, nil
	case token == b.cfg.TelegramToken:
		b.reply(ctx, c, b.t(lang, "bot.botset.token_same"), nil)
		return fsm.StateIdle, nil
	case b.deps.SaveToken == nil:
		return s.State, domain.ErrFeatureDisabled
	}
	username, err := b.deps.SaveToken(ctx, token)
	if errors.Is(err, web.ErrTokenUnknown) {
		b.reply(ctx, c, b.t(lang, "bot.botset.token_unknown"), keyboard(b.cancelRow(lang, cbSet+"cancel")))
		return s.State, nil
	}
	if err != nil {
		return s.State, err
	}
	b.log.Info("telegram: the token is changed", "bot", username, "by", c.actor.ID)
	b.reply(ctx, c, b.t(lang, "bot.botset.token_saved", map[string]any{"Bot": username}), nil)
	b.restartWanted.Store(true)
	return fsm.StateIdle, nil
}

// shortDuration renders a duration without its zero tail ("2m", not
// "2m0s").
func shortDuration(d time.Duration) string {
	s := d.String()
	if strings.HasSuffix(s, "m0s") {
		s = strings.TrimSuffix(s, "0s")
	}
	if strings.HasSuffix(s, "h0m") {
		s = strings.TrimSuffix(s, "0m")
	}
	return s
}

// joinInts renders numbers separated by commas.
func joinInts(ns []int) string {
	out := make([]string, len(ns))
	for i, n := range ns {
		out[i] = strconv.Itoa(n)
	}
	return strings.Join(out, ", ")
}
