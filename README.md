# home-bot-go

<p align="center">
  <img src="docs/images/avatar.jpg" alt="Household Servitor, the bot's avatar" width="220">
</p>

<p align="center">
  <a href="https://github.com/Octanium91/home-bot-go/actions/workflows/ci.yml"><img src="https://github.com/Octanium91/home-bot-go/actions/workflows/ci.yml/badge.svg?branch=main" alt="CI"></a>
  <a href="https://github.com/Octanium91/home-bot-go/releases/latest"><img src="https://badgen.net/github/release/Octanium91/home-bot-go" alt="Latest release"></a>
  <a href="LICENSE"><img src="https://img.shields.io/badge/license-MIT-blue" alt="MIT license"></a>
</p>

A self-hosted Telegram bot for one household. It runs on a small always-on
machine at home (a mini PC, a NAS, a Raspberry Pi) and keeps the home's
life in one chat: rent and utility reminders, meter readings read from
photos, bills and monthly reports, a solar inverter watched over the local
network, shopping lists and plans, morning and evening digests, smart
devices and their schedules, and an optional assistant that answers
questions in plain words.

* Go 1.27.4 · PostgreSQL 18.7 · Docker images for linux/386, amd64 and arm64
* Languages: English (default), Ukrainian, Russian
* Your data stays at home, except what you choose to send to Google: see
  [What leaves the home](#what-leaves-the-home)

## Contents

* [What it does](#what-it-does)
* [Quick start](#quick-start)
* [Documentation](#documentation)
* [Commands](#commands)
* [People and roles](#people-and-roles)
* [What leaves the home](#what-leaves-the-home)
* [Releases](#releases)
* [Development](#development)
* [Contributing](#contributing)
* [License](#license)

## What it does

* **Rent and utilities.** Rent reminders some days before, on the day and
  when overdue, with ✅ Paid, ✏️ another amount and ⏰ tomorrow; meter
  reminders before and on the last day of handing them over; a utilities
  reminder on the day you usually pay them, again every few days until the
  bill is recorded. The evening digest tells what is due tomorrow.
* **Meter readings.** A checklist of the month (`/meters`), or just photos
  of the meters: they are read in the background and each gets a card to
  confirm, correct or move to another meter or month. Electricity (with day
  and night zones), gas, cold and hot water, heating. A reading lower than
  the previous one, or far above what the meter uses (a lost decimal
  point), is asked about before it is recorded.
* **Payments and reports.** The amount is all it takes ("850", "20$"); a
  photo or a screenshot of a receipt is read as one bill or one per service,
  and so is a PDF receipt from the bank, which the bot reads by itself. A
  receipt for a bill already typed by hand can replace it. 📄 Upload receipt
  (in /pay and under the utilities reminder) tells the bot beforehand that
  the files are the receipt of a utilities payment, and for which month.
  The current month, reports for 3, 6 or 12 months, who recorded what.
* **The inverter.** Deye, through its Solarman Wi-Fi logger or Modbus TCP,
  found on the home network by itself. Alerts: the
  grid lost and back, on battery, battery low, fast drain with the time
  left, charging, full, overheat, full load, the generator, the sun, the
  inverter offline, and (off by default) the grid voltage out of the norm
  and the inverter letting go of the grid on its own.
  Each person picks all, the important ones or none, and quiet nights. A
  voltage report of the last two weeks and (off by default) a record of
  the grid from 2 minutes before to 3 minutes after every outage, second
  by second, with a CSV file, to show whoever sets the inverter up.
* **🏠 Home.** The power and how long it has been out, the battery and how
  long it lasts, the load; the rent, the utilities and the readings for
  those who see the money.
* **📝 Lists.** Plans with a day and a time ("Guests 20.12 18:00"), notes and
  the shopping list, for the family or just for you. A plan can remind you
  at its time, with its steps, once or every day until a date, with ✅ Done
  and ⏰ Later on the message.
* **Digests.** A morning one about today and an evening one about tomorrow,
  each person's own, off by default, at the hour they choose: the weather
  of the city, the power yesterday and now, what is due, the plans and the
  shopping; with the assistant's model also a tip for the day (only
  when there is something to say: rain, frost, a blackout), the holidays, a
  fact or a joke and the events of the city (found with Google search, so
  Gemini only); the model writes those once for the whole home, not once a
  person. Calm by default; the lively
  style greets you differently every day, with a word about the weather,
  and costs no extra model requests.
* **🤖 The assistant** (optional). Questions in your own words, typed or by
  voice: the power, outages, the battery, energy by day and week, the event
  journal, payments and readings (for those who see the money), what is new
  in the bot. It keeps the lists too: "add milk", "move the doctor to
  Thursday", with ↩️ Undo. Reply to a message, forward one or send a link
  and ask about it: it reads public web pages itself (never an address of
  your home network) and can remember the last turns of a conversation. A
  local model (Ollama) or Google Gemini.
  📊 AI usage (/settings → 🤖 AI) shows what the models cost: today and
  this month, by feature, person and model, in dollars once you set the
  prices. 🚦 Limits there cap the requests to the paid models (none by
  default): for the home a day and a month, for one person a day, and the
  web searches a month. Models on your own server are never limited, and a
  home over its limit keeps working without those requests: the owner is
  told once.
* **No internet, no problem.** Notifications that cannot reach Telegram
  (no internet, the server restarting after a power cut) are kept and
  delivered as one message, with the outages and what happened meanwhile,
  once the connection is back.
* **The event journal.** Every event of the house (grid, battery,
  connection, reminders, payments, devices) is kept for 1 to 24 months (3
  by default); the assistant reads it.
* **Own devices over MQTT.** An ESP32, an ESP8266 or a Raspberry Pi
  registers with its states, actions and notifications and is used from
  the bot (`/devices`) with signed commands; the owner chooses which
  actions helpers may use, and a 🩺 check tells whether the device and the
  bot hear each other. The compose file runs a Mosquitto broker that the
  bot manages: each device gets its own login and key.
* **Wi-Fi devices.** Stock smart plugs, switches, lamps and sensors of Tuya
  (Smart Life), Xiaomi (Mi Home), Shelly, Tasmota, Yeelight and Sonoff (DIY
  mode), over their maker's local protocol, without their cloud. The bot
  searches the home network, tells which device is which and what each
  needs (a Tuya local key, a Xiaomi token, a password), and takes
  tinytuya's `devices.json` to add all Tuya devices at once. Matter devices
  are found and named, not controlled yet.
* **⏰ Schedules** for every device: an action at times of chosen weekdays,
  every N minutes, on days of the month, at sunrise or sunset, or once,
  optionally only when the grid, the battery or a state of the device says
  so, with the result reported. A time missed while the bot or the device
  was down is never sent late.
* **The bot itself.** A set-up wizard of four steps, invitations by one-time
  links, a web panel on the home network for the token and the status,
  `/about` and `/changes` with news after an update.

## Quick start

You need a Linux machine in the home network (x86, x64 or 64-bit ARM) with
Docker and the Compose plugin 2.24 or newer, and a bot token from
[@BotFather](https://t.me/BotFather) (`/newbot`).

```bash
# the docker compose archive of the latest release (homebot-build-N-docker-compose.zip)
TAG=$(curl -fsS https://api.github.com/repos/Octanium91/home-bot-go/releases/latest | grep -o '"tag_name": *"[^"]*"' | cut -d'"' -f4)
curl -fLO "https://github.com/Octanium91/home-bot-go/releases/download/$TAG/homebot-$TAG-docker-compose.zip"
unzip "homebot-$TAG-docker-compose.zip" && cd home-bot
cp .env.example .env        # change POSTGRES_PASSWORD; the port of the web panel
docker compose up -d
```

1. Open the web panel, `http://<the machine's IP>:8080`, from the home
   network and paste the token. With `POSTGRES_*` changed in `.env`, the
   panel first asks for the database:
   `postgres://homebot:<password>@db:5432/homebot?sslmode=disable`.
2. Send `/start` to your bot in Telegram. The first person becomes the
   owner of the home and a wizard of four steps follows: the language, the
   home (the currency, rent or not), the meters, the inverter.
3. Invite the rest of the household: /settings → 👥 People of the home.

Do steps 1 and 2 right after the start: the first person to write to the
bot owns the home. Then set the home's time zone (/settings → 📍 Home → 🕒, it starts
in `Europe/Kyiv`) and the city (/settings → 📍 Home → 🏠, for the weather
and sunrise schedules); [docs/INSTALL.md](docs/INSTALL.md#first-steps-in-the-bot)
lists the rest.

The compose file of the archive pulls the released image. The
`docker-compose.yml` in the repository builds the image from the sources
instead: it is for development.

[docs/INSTALL.md](docs/INSTALL.md) is the whole guide: Docker Compose or the
bare binary with systemd, host networking for inverter discovery, Ollama,
voice messages, devices, updates, backups, and what to do when something does not work.

## Documentation

| Document | For whom |
|----------|----------|
| [docs/INSTALL.md](docs/INSTALL.md) | installing, updating, backing up, troubleshooting |
| [docs/WIFI_DEVICES.md](docs/WIFI_DEVICES.md) | adding Tuya, Xiaomi, Shelly, Tasmota, Yeelight and Sonoff devices |
| [docs/DEVICES.md](docs/DEVICES.md) | firmware authors: the MQTT protocol, with a Raspberry Pi example and notes for ESP8266 and Arduino boards |
| [examples/esp32-gate](examples/esp32-gate) | a complete ESP32 sketch (a gate opener) |
| [docs/ARCHITECTURE.md](docs/ARCHITECTURE.md) | developers: packages, the database schema, the dialogues, every subsystem |
| [docs/LOADTEST.md](docs/LOADTEST.md) | developers: the load test (22 inverters, about 480 devices) and its results |
| [SECURITY.md](SECURITY.md) | reporting a vulnerability, running the bot safely |
| [AGENTS.md](AGENTS.md), [llms.txt](llms.txt) | AI coding agents and assistants: the layout, the checks and the rules of the project |
| [internal/changelog/changelog.json](internal/changelog/changelog.json) | what each build brought (also `/changes` in the bot) |

## Commands

Most of it is buttons. The menu at the bottom of the screen is the
sections of the bot: 🏠 Home, then 📝 Lists · 💸 Bills and ⚙️ Settings ·
❓ Help (a viewer has no Bills). What a section holds is on its screen:

* 🏠 Home: the status, 🔄 Refresh, ⚡ Power (the inverter in detail; a home
  with several asks which one) and 📡 Devices.
* 💸 Bills: what is due, then 💸 Record payment, 🔢 Enter readings,
  📄 a receipt to upload and 📊 Reports.
* ⚙️ Settings: your own (🔔 alerts and digests, the language) and, for the
  owner, the areas of the home: 💰 Rent and meters, ☀️ Inverters, 🤖 AI
  (🔑 keys and servers, the assistant, the photos, the voice, the usage),
  👥 People, 📍 Home (the address, the time zone, the history) and
  🛠 System (About, What's new, For technicians, the reset).

Every screen ends with ◀️ Back to where it was opened from, the first
screen of a section with ✖️ Close. ❓ Help explains the sections in a few
lines. The "/" command menu is published in each person's language with
the commands people use (`/status`, `/lists`, `/pay`, `/meters`, `/report`,
`/devices`, `/settings`, `/help`, `/cancel`); the rest answer when typed.

| Command | Description |
|---------|-------------|
| `/start` | the main menu (start or resume the setup wizard before that) |
| `/status` | the home: the power (how long it has been out) and the battery (how long it lasts), the house load, then the rent, the utilities of the previous month, the meter readings and the last internet outage, with a Refresh button |
| `/lists` | 📝 the home's plans and notes (a date and a time in the text: "Guests 20.12 18:00", "Movie tomorrow 19:00") and the shopping list, ticked when bought; for everybody or just for you; the digest reminds of them |
| `/bills` | 💸 Bills: what is due and the buttons of the section |
| `/pay` | record the rent (a rented home only), the utilities (a receipt to upload, all of them as one sum or one utility) or another payment: the amount is all it takes ("850", "20$"), the card that follows changes the month, the date or the note, or undoes it |
| `/meters` | a checklist of the month's meter readings (or the previous month's): tap a meter and type its value, or send its photo; a value lower than last month's, or far above what the meter uses, is asked about first |
| `/current_month` | the current month: the rent, the bills with their dates, the total; ◀️ / ▶️ walk the months, and a payment entered by mistake can be deleted there |
| `/report [3\|6\|12]` | the reports menu; with a number, the last N months: per month, the total, the monthly average and what it went on |
| `/settings` | the owner: their own alerts, digests and update news, the language, and the areas of the home: 💰 Rent and meters (with the hour of the reminders, the utilities line of the home status and 🧾 the utilities reminder), ☀️ Inverters and their alerts, 🤖 AI (🔑 the Google key and the home server, the assistant, photo recognition with the learned PDF receipt layouts, 🎙 speech recognition, 📊 AI usage with 🚦 limits), 👥 People, 📍 Home (the address, the time zone, the event history), 🛠 System (About, What's new, the look for new versions, the settings of the bot, the reset). Everybody else: their alerts, the digests, the update news and the language |
| `/users` | the people of the home (/settings → 👥): invite somebody with a one-time link, change a role, block or remove a member, withdraw an unused link |
| `/devices` | the devices of the home (MQTT and Wi-Fi): their states and actions, schedules, adding and searching, the broker |
| `/rescan` | rescan the network for inverters |
| `/language` | change the interface language |
| `/reset` | factory reset (asked twice) |
| `/cancel` | abort the current dialogue |
| `/about` | the build that runs: its number, commit, date and who built it |
| `/changes` | what's new: the changelog of the bot, newest first; after an update the bot tells what it brought, unless turned off |
| `/help` | how to use the bot: the buttons of your menu explained |

## People and roles

The bot serves one home. Its first user is the **owner**: everything, the
settings and the people included. The others come in with the owner's
invitations, as a **helper** (sees the money, records payments, meter
readings, photos and receipts, gets the rent, utilities and meter reminders, does not
change the settings) or a **viewer** (reads the home status without the
money, keeps the lists, gets the inverter alerts and the digests). Each
command, button and the menu follow the role; a stranger who finds the bot
is told it is private. What anybody records names them (the reports show
who), also once they left the home.

**Photos** of the meters (one or several at once) are stored as they arrive
and read in the background: by a local Ollama vision model first, by
Gemini when Ollama is off, unreachable or reads nothing (when switched on,
with your API key). Each photo gets its card with the value read, the
previous reading and the consumption: ✅ records it with the photo
attached, ✏️ corrects it, and the meter, the month or a second opinion from
Gemini are a button away. With both readers off you type the values. A
photo or a screenshot of a receipt is saved as one utility bill, or one per
service when it lists several, in its currency and for the month printed on
it. When such a bill (the same utility, amount and month) is recorded
already, the card says so and offers 🔄 Replace the recorded one: the
receipt is saved and the old bill deleted. A printed payment date later than
tomorrow, or over 13 months old, is not trusted: the bill is put down
as paid today and the card says what was printed.

**PDF receipts** from the bank (sent as files, one or several at once) need
no reader once the bot knows their layout: it takes the text out of the
file and reads it by itself. No bank's layout is built in; each one is
learned once, from the first receipt of that bank. Each page
is a service with its amount and the bank commission; the card starts with
the month of the bill (the one before the payment), the total and the day
of the payment, lists the services under them, says when
such a bill is recorded already, and saves it as one bill or one per
service. A layout the bot does not know is described by the AI once (the
text of the first page goes to the reader you set up, never the file);
after that the bot reads such receipts itself. A PDF that is not a payment
receipt (a brochure, a contract) is not read as a bill: the bot checks the
text itself before asking anybody, and the AI that describes a new layout
also says whether it is a receipt of a utility payment at all. A layout is recognised only
by all of its labels in the same order and every reading is checked, so a
changed receipt is never half-read. A service in the wrong category is put
right on the card and remembered. The learned layouts are listed in
`/settings` → 🤖 AI → 📷 Photos, where each can be forgotten.

**📄 Upload receipt** saves the guessing: press it in `/pay` → 💡 Utilities
(or at the amount of a bill, after picking its month there) or under the
utilities reminder, then send the bank's PDF files or photos, several at
once if you like, and press ✅ That is all. The bot then knows that these
are receipts of a utilities payment: it does not check whether a file looks
like one, the AI that has to describe a new layout is told so and cannot
turn the file away, and a photo is never taken for a meter. The bill is for
the month of the reminder or the one you picked; otherwise for the month
before the payment date, as usual. The card, the check for a bill recorded
already and 🔄 Replace work as for any receipt. Files sent without the
button are handled as before.

**The assistant** (/settings → 🤖 AI → 🤖 Assistant): once the owner
switches it on, anybody in the home can ask in their own words ("how much
power did we have yesterday?", "compare last week with the week before")
and it answers from the home's data. The numbers are computed by the bot,
the model only words them; the money only for those who see it. Every
question is logged with what it took, with 👍 / 👎 under each answer.
A question may be about a message (reply to it, or forward it) or a link:
the bot opens the page itself and hands its text to the model, public web
pages only; a page drawn by JavaScript cannot be read and the bot says so.
A message that is only a link is kept, with 📝 Summarise under it. The
owner picks the memory (🧠 Memory: off, the last turns of 20 minutes, or
the last turns of 12 hours from the log; each person's own, 🆕 New topic
starts afresh), whether links are opened, and whether Google may fetch a
page the bot could not.

**Voice messages** (up to 90 s) become text first, so they work wherever
text does: a question, an entry for a list, the value a dialogue waits for,
with or without the assistant (only a question needs it on). Who listens is the owner's choice (🤖 AI →
🎙 Speech recognition), off until made: a speech server of your own
(whisper.cpp from the optional `docker-compose.voice.yml`, or any server
with the OpenAI-style transcription API), a model of your Ollama that takes
sound, or Google. With the first two the voice stays at home; Google takes
over from them only if you allow it.

## What leaves the home

The database, the photos and the settings stay on your machine. The bot
talks to:

* **Telegram** (api.telegram.org): the chats, as any Telegram bot.
* **Open-Meteo**, only once the home has a city: its name, never the
  address, for the weather of the digests and the weather and sunrise or
  sunset that device schedules check (the weather at most once an hour).
  Without a city nothing goes there. The bot cannot clear a city once set
  yet, so leave it unset if you want none of this.
* **Google Gemini**, only if you give it an API key: the photos it is asked
  to read, the text of the first page of a PDF receipt of a kind the bot
  does not know yet (once per kind) and the name of a service on it that
  the bot cannot place, the assistant's questions with the data each needs (and what came with a question: the message replied to, the earlier turns, the text of a page asked about), voice
  messages (only if speech recognition is set to Google, or allowed to fall
  back to it), and the city for its events. The assistant starts set to
  Google, but without a key it does not answer and sends nothing: switch it
  to the home server (🤖 AI → 🤖 Assistant) to keep the questions at home. With Ollama on your own machine and no key, nothing
  goes to Google.
* **Devices** on the home network over their local protocols; no vendor
  cloud controls them. Only when a Xiaomi device is added, the bot fetches
  the description of its model from miot-spec.org (the model name, nothing
  of the home).
* **Hugging Face**, only with the optional speech server
  (`docker-compose.voice.yml`): its container downloads the speech model
  once, at its first start (nothing of the home).
* **GitHub**, once a day: the latest release of the bot and its
  changelog, to tell the owner about a new version (nothing of the home).
  The owner turns it off in ℹ️ About → 🔕 Stop looking for new versions.

The web panel answers private addresses only; keep it, and the database
port, off the internet ([SECURITY.md](SECURITY.md)).

## Releases

Every push to `main` that passes the tests and the end-to-end run is
released as `build-<N>` on the
[releases page](https://github.com/Octanium91/home-bot-go/releases):

* `homebot-linux-386`, `homebot-linux-amd64`, `homebot-linux-arm64`: the
  static binary (`./homebot -settings ./settings.json`, then the web panel
  on port 8080; `./homebot -version` prints the build);
* `homebot-build-N-docker-compose.zip`: `docker-compose.yml` with
  `.env.example`, `INSTALL.md` and the optional `docker-compose.voice.yml`
  (a speech server for voice messages), one for every platform. It runs
  `ghcr.io/octanium91/home-bot-go:build-N` (linux/386, amd64 and arm64:
  Docker pulls the variant of the machine);
* `SHA256SUMS` of the files.

The image on ghcr.io has the tags `build-N` and `latest` and is public.
`/about` in the bot shows the build that runs; a build made anywhere else
(`go run`, a local `docker compose build`) says it is a local build;
`make build` also stamps the commit and the date.

## Development

```bash
go build ./...          # Go 1.27.4 or newer (go.mod)
make lint               # gofmt and go vet
go test ./...
go run ./cmd/bot -settings data/settings.json   # then the web panel on :8080 asks for the database and the token
```

A local build of the whole stack: `docker compose up -d --build` in a
checkout builds the image instead of pulling it. The Makefile stamps the
commit, the date and the git user into the binary; `docker compose build`
takes `BUILD_COMMIT`, `BUILD_NUMBER`, `BUILD_DATE`, `BUILD_BY` and
`BUILD_REPO` from the environment.

### Testing

`go test ./...` is network-free: every package uses in-memory fakes, a fake
Telegram API, `net/httptest` servers and local Modbus / Solarman emulators.

The PostgreSQL repository has integration tests that run only when
`TEST_DATABASE_URL` is set. Each test creates a throw-away schema (the role
needs `CREATE SCHEMA`), runs the migrations in it and drops it afterwards,
so an existing database is safe to point at:

```bash
docker compose up -d db
TEST_DATABASE_URL='postgres://homebot:homebot@127.0.0.1:5432/homebot?sslmode=disable' \
  go test ./internal/repository/postgres/
```

The port must match `POSTGRES_HOST_PORT` from `.env`; `make test-db` builds
the same DSN when `POSTGRES_HOST_PORT` is exported.

The end-to-end test (`e2e/`, `make e2e`, needs Docker, a few minutes)
starts the docker-compose stack from scratch with a stand-in for
api.telegram.org (`e2e/faketg`) and plays the people through Telegram: the
set-up over the web panel's API, the wizard, a bill and its deletion, a
settings change and the restart it makes, a container restart, the
database down at start-up, and the web panel switched off. `E2E_KEEP=1`
leaves the stack (`homebot-e2e`) running.

The load test (`go run -tags loadtest ./cmd/loadtest -scenario smoke`, Docker) runs the bot
against simulated inverters and devices; see
[docs/LOADTEST.md](docs/LOADTEST.md).

CI (`.github/workflows/ci.yml`) runs `make lint` and every test with the
race detector against a `postgres:18.7-alpine` service, and the end-to-end
test as a job of its own.

## Contributing

Issues and pull requests are welcome. Before a pull request:

* `make lint` and `go test ./...` pass; new behaviour comes with tests.
* Code, comments, commit messages and docs are in English.
* Every user-facing text goes through the catalogues
  (`internal/i18n/locales/*.{en,uk,ru}.json`) with all three languages.
* A user-visible change adds an entry, in all three languages, to
  `internal/changelog/changelog.json`.
* A schema change is a new migration in `migrations/`, named by what it does
  (`00010_clock_jump.sql`); existing migrations are never edited.
* Go sources are LF in every checkout (`.gitattributes`), so `gofmt -l`
  works on Windows too.

Architecture, the database schema and the dialogue designs are in
[docs/ARCHITECTURE.md](docs/ARCHITECTURE.md).

## License

[MIT](LICENSE). To report a security problem, see [SECURITY.md](SECURITY.md).
