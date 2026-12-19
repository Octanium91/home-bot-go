# Instructions for AI coding agents

home-bot-go is a self-hosted Telegram bot for one household, in Go
(1.27.4, `go.mod`) with PostgreSQL. Read `README.md` first; the design of
every subsystem is in `docs/ARCHITECTURE.md`, installation in
`docs/INSTALL.md`, the device protocol in `docs/DEVICES.md`.

## Layout

* `cmd/bot`: the entry point (flags `-settings`, `-web-addr`, `-version`).
* `internal/app`: wiring, restarts. `internal/domain`: types and interfaces,
  imports nothing of the project. `internal/service`: business rules.
* `internal/telegram`: the chat (dialogues, menus, callbacks).
  `internal/web`: the set-up panel. `internal/scheduler`: reminders and
  digests. `internal/inverter`: discovery, protocols, monitoring.
  `internal/devices` (+ `devices/wifi/*`): MQTT and Wi-Fi devices, schedules.
  `internal/assistant`, `internal/llm`, `internal/ollama`, `internal/gemini`:
  models. `internal/stt`: speech to text on the home's servers.
  `internal/pdfreceipt`: PDF receipts read in Go by learned layouts.
  `internal/linkread`: the web pages the assistant reads, public addresses
  only.
  `internal/aiusage`: the usage ledger of every model request; the owner's
  limits on the paid ones are checked in `internal/telegram/ai_limits.go`.
  `internal/repository/postgres`: storage.
* `internal/i18n/locales/*.{en,uk,ru}.json`: every user-facing text.
* `internal/changelog/changelog.json`: what each build brought.
* `migrations/`: goose migrations, applied by the bot at start.
* `internal/loadtest`, `cmd/loadtest`: built only with `-tags loadtest`.

## Before you finish a change

```bash
make lint            # gofmt -l and go vet
go test ./...        # network-free; fakes for Telegram, devices, models
```

PostgreSQL tests run only with `TEST_DATABASE_URL` set (`make test-db`); the
end-to-end test is `make e2e` (Docker). New behaviour comes with tests.

## Rules

* English everywhere in the repository: code, identifiers, comments,
  commit messages, docs.
* No user-facing string in Go code: add a key to the catalogue of its area
  in **all three** languages, `en`, `uk` and `ru`, in the same change.
* A user-visible change adds an entry at the top of
  `internal/changelog/changelog.json`: the next `id`, the date, and `lines`
  in `en`, `uk` and `ru` (no build field: the first release build that runs with the entry
  notes its number).
* A schema change is a new migration, `NNNNN_what_it_does.sql`; never edit
  an existing one.
* A new kind of event is recorded in the event journal (`internal/journal`)
  and covered by a test.
* New features are generic (not tied to one home, brand instance or city)
  and off by default where they send anything outside the home.
* Secrets (the bot token, API keys, device keys) are sealed in the database
  (`internal/secret`); never log them or put them in the settings file.
* The bot sits in the home network. Anything that opens an address a person
  or a page supplied goes through `internal/linkread` (public addresses
  only, checked when dialled); never `http.Get` such an address.
* Go sources are LF (`.gitattributes`); keep the line endings of other files
  as they are.
* Docs and tests use generic data: `192.168.1.x`, Kyiv or Lviv, synthetic
  serials and Telegram ids.
