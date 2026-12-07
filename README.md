# home-bot-go

<p align="center">
  <img src="docs/images/avatar.jpg" alt="Household Servitor, the bot's avatar" width="220">
</p>

Telegram home-management bot: rent and utility reminders, meter readings
read from photos (local Ollama, Gemini as the fallback, every value checked
by you), bills, monthly reports, and inverter monitoring over the local
network (Deye / Solarman / Modbus TCP).

* Go 1.27.4 · PostgreSQL 18.7 · Alpine-only Docker images
* Languages: English (default), Ukrainian, Russian

## What it does

The home has one **owner** (the first person to `/start`), **helpers** (they
record the money and the readings) and **viewers** (they see the home and
get the alerts, not the money).

* **Rent and utilities.** Rent reminders some days before, on the day and
  when overdue, with ✅ Paid, ✏️ another amount and ⏰ tomorrow; meter
  reminders before and on the last day of handing them over.
* **Meter readings.** A checklist of the month (`/meters`), or just photos
  of the meters: they are read in the background and each gets a card to
  confirm, correct or move to another meter or month. Electricity (with day
  and night zones), gas, cold and hot water, heating.
* **Payments and reports.** The amount is all it takes ("850", "20$"); a
  photo or a screenshot of a receipt is read as one bill or one per service.
  The current month, reports for 3, 6 or 12 months, who recorded what.
* **The inverter.** Found on the home network by itself. Alerts: the grid
  lost and back, on battery, battery low, fast drain with the time left,
  charging, full, overheat, full load, the generator, the sun, the inverter
  offline. Each person picks all, the important ones or none, and quiet
  nights.
* **🏠 Home.** The power and how long it has been out, the battery and how
  long it lasts, the load; the rent, the utilities and the readings for
  those who see the money.
* **📝 Lists.** Plans with a day and a time ("Guests 20.12 18:00"), notes and
  the shopping list, for the family or just for you.
* **Digests.** A morning one about today and an evening one about tomorrow,
  each person's own, off by default, at the hour they choose: the weather
  of the city (Open-Meteo, only the city leaves the bot), the power
  yesterday and now, what is due, the plans and the shopping; with the
  assistant's model also a tip for the day, the holidays, a fact or a joke,
  and in the evening the events of the city (Google finds them, so Gemini
  only).
* **🤖 The assistant** (optional). Questions in your own words, typed or by
  voice: the power, outages, the battery, energy by day and week, the event
  journal, payments and readings (for those who see the money), what is new
  in the bot. It keeps the lists too: "add milk", "move the doctor to
  Thursday", with ↩️ Undo.
* **No internet, no problem.** Notifications that cannot reach Telegram
  (no internet, the server restarting after a power cut) are kept and
  delivered as one message, with the outages and what happened meanwhile,
  once the connection is back.
* **The event journal.** Every event of the house (grid, battery,
  connection, reminders, payments, devices) is kept for 1 to 24 months (3
  by default, `/settings`); the assistant reads it.
* **The bot itself.** A set-up wizard of four steps, invitations by one-time
  links, a web panel on the home network for the token and the status,
  `/about` and `/changes` with news after an update.
* **Devices.** An ESP or a Raspberry Pi registers over MQTT with its
  states, actions and notifications, and is used from the bot (`/devices`)
  with signed commands; the owner chooses which actions helpers may use, and
  a 🩺 check (both ways) tells whether the device and the bot hear each other.
  ⏰ Schedules send an action at times of chosen weekdays, every N minutes,
  on days of the month, at the sunrise or the sunset, or once, optionally
  only when the grid, the battery or a state of the device says so, and
  report the result; a time missed while the bot or the device was down is
  never sent late.
  [docs/DEVICES.md](docs/DEVICES.md) is the protocol for firmware, with a
  Raspberry Pi example, a complete ESP32 sketch
  ([examples/esp32-gate](examples/esp32-gate)) and notes for the ESP8266 and
  Arduino boards. The compose file runs a Mosquitto broker the bot keeps
  itself: the devices are turned on in the chat, and each device gets its
  login with its key.
* **Wi-Fi devices.** Stock smart plugs, switches, lamps and sensors of Tuya
  (Smart Life), Xiaomi (Mi Home), Shelly, Tasmota, Yeelight and Sonoff (DIY
  mode) are controlled over their maker's local protocol, with the same
  states, actions and schedules. The bot searches the home network and
  tells which device is which and what each needs (a Tuya local key, a
  Xiaomi token, a password), takes tinytuya's `devices.json` to add all Tuya
  devices at once, and names Matter devices it cannot control yet.
  [docs/WIFI_DEVICES.md](docs/WIFI_DEVICES.md) has the instructions.

## Quick start

[docs/INSTALL.md](docs/INSTALL.md) is the whole guide: Docker Compose
(recommended) or the bare binary, host networking for inverter discovery,
Ollama, updates, backups, and what to do when something does not work. In
short, with Docker Compose:

```bash
cp .env.example .env        # the database password, the port of the web panel
docker compose up -d
```

Then open the web panel, `http://<this machine>:8080`, from the home network
and paste the token of your bot from @BotFather (or, once, `curl
"http://<this machine>:8080/api/token?token=<token>"`), and send `/start` to
the bot in Telegram: the first person becomes the owner of the home, a
wizard of four steps follows, everybody else comes with an invitation
(👥 People).

How it is kept:

* The database of docker compose is taken by itself when it answers with
  its default credentials; otherwise the panel asks for the connection
  string first.
* The token lives in the database, encrypted with a key of the bot in its
  volume (`/data/secret.key`, never the database), as does the Gemini key of
  the photo reader; a copy of the token in the volume lets the bot tell its
  owner when the database does not answer. It is given once: later it is
  changed in the bot (/settings → 🧰 More → 🛠 For technicians → 🔑), and
  the panel takes another only while Telegram refuses the stored one
  (revoked in @BotFather).
* Afterwards the panel and `GET /api/status` show how the bot is doing
  (Telegram, the database, the inverters answering, the photos waiting),
  statuses only: the way to tell whether it works while there is no
  internet. It can be switched off and on in the bot (🛠 For technicians →
  🖥), its port is `HOMEBOT_WEB_PORT` (the `-web-addr` flag of the binary).
* The bot keeps its own settings in `/data/settings.json` (the `botdata`
  volume): the database, and what the owner changes in /settings → 🧰 More
  → 🛠 For technicians: the time to read a photo, the networks and ports to
  scan for inverters (empty: the container's own networks, which only works
  with `network_mode: host`; in the bridge network set your LAN, e.g.
  `192.168.1.0/24`), how often the inverters are read, how long overheat or
  full load lasts before it is told, the time zone of new people, the log
  level, the token, the web panel. A change restarts the bot in place (a few
  seconds). If the database cannot be reached at start-up, the bot tells the
  owner in Telegram, tries again every minute and takes another connection
  string from them (nobody else is answered meanwhile).
* An install of an earlier build had `TELEGRAM_BOT_TOKEN` in `.env`: the bot
  takes it over into the database at the first start, then it can go.

## Commands

Most of it is buttons: the menu at the bottom of the screen follows the
role (the owner: 🏠 Home and 📝 Lists on the whole width, then 💸 Record
payment · 🔢 Readings, 📊 Reports · 👥 People, ⚙️ Settings · ❓ Help; a
helper the same without the people; a viewer 🏠 Home, 📝 Lists, ⚙️ Settings
and ❓ Help).
❓ Help explains the buttons of the role in a few lines, with ℹ️ About and
the language a button away. Text the bot does not understand gets one line
pointing at the menu, and a menu button pressed in the middle of a dialogue
offers to drop it and go there. The "/" command menu is published in each
person's language (English, Ukrainian, Russian) with the commands people
use; `/current_month`, `/rescan`, `/reset`, `/about` and `/changes` answer when typed,
and during the set-up it offers `/start`, `/language` and `/cancel` only.
Anybody else sees `/start` only, and a stranger is told the bot is private
in their Telegram language. The descriptions below are the English ones.

| Command | Description |
|---------|-------------|
| `/start` | the main menu (start or resume the setup wizard before that) |
| `/status` | the home: the power (how long it has been out) and the battery (how long it lasts), the house load, then the rent, the utilities of the previous month, the meter readings and the last internet outage, with a Refresh button |
| `/lists` | 📝 the home's plans and notes (a date and a time in the text: "Guests 20.12 18:00", "Movie tomorrow 19:00") and the shopping list, ticked when bought; for everybody or just for you; the digest reminds of them |
| `/pay` | record the rent (a rented home only), the utilities as one sum, or a utility bill: the amount is all it takes ("850", "20$"), the card that follows changes the month, the date or the note, or undoes it; a bill is for the month before its payment and in the household currency unless switched at the amount |
| `/meters` | a checklist of the month's meter readings (or, one button away, the previous month's): tap a meter and type its value, or send its photo; a value lower than last month's is asked about first, and the summary comes once every meter is in |
| `/current_month` | the current month: the rent, the bills with their dates, the total; ◀️ / ▶️ walk the months, and a payment entered by mistake can be deleted there |
| `/report [3\|6\|12]` | the reports menu (the current and the previous month, 3, 6 or 12 months); with a number, the last N months: per month, the total, the monthly average of the complete months and what it went on |
| `/settings` | the owner: the rent (or none: an own home), the meters of the home (an electricity meter with day and night zones too) and their day, the hour of the reminders, the inverters (what each is for, its battery threshold, its alerts in groups, the technical data), your own alerts, the people, the language and the time zone; 🧰 More: the address, the utilities line of the home status, photo recognition, the assistant, the event history, About, the settings of the bot, the reset. Everybody else: which inverter alerts reach them (all, the important ones, none; quiet at night), the morning and evening digests, the update news and the language |
| `/users` | the people of the home: invite somebody (helper or viewer): the one-time link comes at once, valid a day (or an hour, or a week), with a button that sends it through Telegram; change a member's role, block or remove them, withdraw an unused link; also the 👥 button of the main menu (the owner's) and of `/settings` |
| `/rescan` | rescan the network for inverters |
| `/language` | change the interface language |
| `/reset` | factory reset (asked twice) |
| `/cancel` | abort the current dialogue |
| `/about` | the build that runs: its number, commit, date and who built it (a local or test build says so); also the ℹ️ button of ❓ Help |
| `/changes` | what's new: the changelog of the bot, newest first (also 📜 under `/about`); after an update the bot tells what it brought, unless turned off in ⚙️ Settings → 🆕 Update news |
| `/help` | how to use the bot: the buttons of your menu explained (also ❓ Help) |

The bot is private and serves one home. Its first user is the owner:
everything, the settings and the people of the home included. The others
come in with the owner's invitations, as a **helper** (sees the money,
records payments, meter readings, photos and receipts, gets the rent and
meter reminders, does not change the settings) or a **viewer** (reads the
home status without the money, keeps the lists, gets the inverter alerts
and the digests). Each command,
button and the menu follow the role; somebody who is not of the home is
told, in English, that the bot is private. What anybody records names them
(the reports show who), also once they left the home.

**The assistant** (optional, /settings → 🧰 More → 🤖 Assistant): once the
owner switches it on, anybody in the home can write a question in their own
words ("how much power did we have yesterday?", "compare last week with the
week before", "how long does the battery last?") and it answers from the
home's data, with a small table when it compares: the home server's model
(Ollama) or Google's (Gemini, the key of the photo reader; the data a
question needs goes to Google, and a free key allows a few questions a
day). The numbers are computed by the bot, the model only words them; the
money only for those who see it. Every question is logged with what it
took, to make the answers better (👍 / 👎 under each answer).
Voice messages work too (Google's model listens, up to 90 s): the bot
quotes what it heard and goes on as if it had been written.
The assistant keeps the lists too, by text or by voice: "add milk and
bread", "guests on Saturday at 18:00", "move the doctor to Thursday", "the
milk is bought"; every answer that changed something has ↩️ Undo.

Photos of the meters (one or several at once) are stored as they arrive and
read in the background: by the local Ollama first, by Gemini when Ollama is
off, unreachable or reads nothing (when switched on, with your API key). Each
photo then gets its card with the value read, the previous reading and the
consumption: ✅ records it with the photo attached, ✏️ corrects the value,
and the meter, the month (readings handed over on the 1st belong to the
previous one) or a second opinion from Gemini are a button away. With both
readers off you type the values from the photos. A photo or a screenshot of
a receipt gets its card too: saved as one utility bill, or one per service
when it lists several, in its currency and for the month printed on it (the
month before the payment otherwise), or edited first. Several screenshots of
one bill sent in one message (an album) are read together as one receipt;
an album of meter photos gives a card per photo. Choose the meters your home
has in `/settings`: readings are asked for, reminded about and read for those
only.

## Releases

Every push to `main` that passes the tests and the end-to-end run is
released as `build-<N>` (N: the number of the CI run) on the
[releases page](https://github.com/Octanium91/home-bot-go/releases):

* `homebot-linux-386`, `homebot-linux-amd64`, `homebot-linux-arm64`: the
  static binary (`./homebot -settings ./settings.json`, then the web panel
  on port 8080; `./homebot -version` prints the build; see
  [docs/INSTALL.md](docs/INSTALL.md));
* `homebot-build-N-docker-compose.zip`: one `docker-compose.yml` (with
  `.env.example` and `INSTALL.md`, the guide) for every platform. It runs
  `ghcr.io/octanium91/home-bot-go:build-N`, one image for linux/386,
  linux/amd64 and linux/arm64: Docker pulls the variant of the machine;
* `SHA256SUMS` of the files.

The image on ghcr.io has the tags `build-N` and `latest`; the release keeps
the newest five builds there. While the package is private, a machine
needs `docker login ghcr.io` (a token that may read packages) to pull it. `/about` in the bot shows the build that runs; a build
made anywhere else (`go run`, a local `docker compose build`) says it is a
local or test build and shows what it knows (the commit and the date of
the checkout). The Makefile stamps the commit, the date and the git user;
`docker compose build` takes `BUILD_COMMIT`, `BUILD_NUMBER`, `BUILD_DATE`,
`BUILD_BY` and `BUILD_REPO` from the environment.

## Development

```bash
go build ./...          # needs Go 1.27.4 (go.mod pins the toolchain)
go vet ./...
go test ./...
TELEGRAM_BOT_TOKEN=... go run ./cmd/bot -settings data/settings.json
```

### Testing

`go test ./...` is network-free: every package uses in-memory fakes, a fake
Telegram API, `net/httptest` servers and local Modbus / Solarman emulators.

The PostgreSQL repository additionally has integration tests that run only
when `TEST_DATABASE_URL` is set; otherwise they are skipped. Each test
creates a throw-away schema (the role needs `CREATE SCHEMA` on the
database), runs the migrations in it and drops it afterwards, so an
existing database is safe to point at:

```bash
docker compose up -d db
TEST_DATABASE_URL='postgres://homebot:homebot@127.0.0.1:5432/homebot?sslmode=disable' \
  go test ./internal/repository/postgres/
```

The port in `TEST_DATABASE_URL` must match `POSTGRES_HOST_PORT` from `.env`
(5432 unless you changed it). `make test-db` builds the same DSN from
`POSTGRES_HOST_PORT` when `TEST_DATABASE_URL` is not set.

The end-to-end test (`e2e/`, `make e2e`, needs Docker, a few minutes)
starts the docker-compose stack from scratch, with a stand-in for
api.telegram.org (`e2e/faketg`: the bot image runs unchanged, the name
resolves to it and its certificate is trusted), and plays the people
through Telegram: the set-up over the API of the web panel (the token
once, then sealed in the database), the wizard, a bill and its deletion from
the report, a change in /settings → 🛠 For technicians and the restart it
makes, a restart of the container, the database down at start-up (only the
owner told, the bot back by itself), and the web panel switched off. `E2E_KEEP=1` leaves the stack (`homebot-e2e`) running.

CI (`.github/workflows/ci.yml`) runs `make lint` (gofmt, vet) and every
test with the race detector against a `postgres:18.7-alpine` service, the
integration tests included, and the end-to-end test as a job of its own. Go sources are LF in every checkout
(`.gitattributes`), so `gofmt -l` works on Windows too. Name a migration by
what it does (`00010_clock_jump.sql`), not by the work that brought it.

A static Linux binary (what the Dockerfile produces) can be checked without
Docker:

```bash
CGO_ENABLED=0 GOOS=linux go build -o /dev/null ./cmd/bot
```

Architecture, DB schema and the FSM designs are documented in
[docs/ARCHITECTURE.md](docs/ARCHITECTURE.md).
