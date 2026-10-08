# home-bot-go

<p align="center">
  <img src="docs/images/avatar.jpg" alt="Household Servitor, the bot's avatar" width="220">
</p>

Telegram home-management bot: rent and utility reminders, meter readings
read from photos (local Ollama, Gemini as the fallback, every value checked
by you), bills, monthly reports, and inverter monitoring over the local
network (Deye / Solarman / Modbus TCP).
Notifications that cannot reach Telegram (no internet, the server restarting
after a power cut) are kept in the database and delivered as one digest,
with the outages and what happened meanwhile, once the connection is back.
Every event of the house (grid, battery, connection, reminders, payments,
devices) is recorded in an event journal kept for 1 to 24 months (3 by
default, `/settings`), for later analysis of how stable the grid and the
connection were.

* Go 1.27.1 · PostgreSQL 18.6 · Alpine-only Docker images
* Languages: English (default), Ukrainian, Russian

## Quick start

```bash
cp .env.example .env        # the database password, the port of the web panel
docker compose up -d --build
docker compose logs -f bot
```

Then open the web panel, `http://<this machine>:8080`, from the home network
(it answers private addresses only; another port: `HOMEBOT_WEB_PORT` in
`.env`, which compose gives the bot as `-web-addr` and publishes) and paste the token of your bot from
@BotFather. The bot keeps it in the database, encrypted with its own key
(`/data/secret.key`, the volume of the bot, never the database; the Gemini
key of the photo reader is kept the same way), and a copy of it in the
volume, so that it can tell its owner when the database does not answer.
The token is taken once; later it is changed in the bot (/settings → 🛠 Bot
→ 🔑), and replaced in the panel only when Telegram refuses it (revoked in
@BotFather). The same over the API: `GET /api/token?token=…` (`&web=off`
switches the panel off afterwards, as the box of the form does) and
`GET /api/status`, which, like the page afterwards, shows how the bot is
doing (Telegram, the database, the inverters answering, the photos
waiting), statuses only: the way to tell whether the bot works while there
is no internet. The panel can be switched off and on in the bot (🛠 Bot →
🖥).

The database of docker compose
(`postgres://homebot:homebot@db:5432/homebot?sslmode=disable`) is taken by
itself when it answers; otherwise (another password, `network_mode: host`,
where it is `127.0.0.1` and the `POSTGRES_HOST_PORT`) the panel asks for
the connection string first. Then write /start to the bot: the first
Telegram user who writes to it becomes its superuser, the owner of the
home (until somebody does, the startup log says that the bot has no
superuser), and everybody else needs an invitation link of the superuser
(`/users`). The cold-start wizard takes four steps, mostly buttons, each
with a Back: the language; the currency of the payments and whether the home
is rented (and the rent, its day and its reminder); the meters of the home
and their day; whether there is an inverter (then its discovery, the battery
threshold and the alerts: all of them, or picked in groups).

The bot keeps its own settings in `/data/settings.json` (the `botdata`
volume): the database, and what the superuser changes in `/settings` → 🛠
Bot: the time to read a photo, the networks and ports to scan for inverters
(empty: the container's own networks, which only works with
`network_mode: host`; in the bridge network set your LAN, e.g.
`192.168.1.0/24`), how often the inverters are read, how long overheat or
full load lasts before it is told, the time zone of new people, the log
level, the token, the web panel. A change restarts the bot in place (a few
seconds). If the database cannot be reached at start-up, the bot tells the
owner in Telegram (with the copy of the token), tries again every minute and
takes another connection string from them (nobody else is answered
meanwhile).

An install of an earlier build had `TELEGRAM_BOT_TOKEN` in `.env`: the bot
takes it over into the database at the first start, then it can go.

* Ollama, the photo reader ("🏠 Home server"), is set in `/settings` → 📷
  Photo recognition → 🛠 For specialists (the Google key is on the menu
  itself); its default address is
  `http://host.docker.internal:11434`, the Docker host. On Linux Ollama
  binds `127.0.0.1` only by default while the container connects through
  the Docker bridge IP, so run it with `OLLAMA_HOST=0.0.0.0` (systemd:
  `systemctl edit ollama` → `Environment="OLLAMA_HOST=0.0.0.0"`) or give the
  host's LAN IP. With `network_mode: host` use `http://127.0.0.1:11434`.
* `POSTGRES_HOST_PORT` — the database is published on
  `127.0.0.1:<POSTGRES_HOST_PORT>` (default 5432). Change it when a local
  PostgreSQL already uses 5432, otherwise `docker compose up` fails with
  "port is already allocated".

## Commands

Most of it is buttons: the menu at the bottom of the screen follows the
role (the owner: 🏠 Home on the whole width, then 💸 Record payment ·
🔢 Readings, 📊 Reports · 👥 People, ⚙️ Settings · ❓ Help; a helper the
same without the people and the settings; a viewer 🏠 Home and ❓ Help).
❓ Help explains the buttons of the role in a few lines, with ℹ️ About and
the language a button away. Text the bot does not understand gets one line
pointing at the menu, and a menu button pressed in the middle of a dialogue
offers to drop it and go there. The "/" command menu is published in each
person's language (English, Ukrainian, Russian) with the commands people
use; `/current_month`, `/rescan`, `/reset` and `/about` answer when typed,
and during the set-up it offers `/start`, `/language` and `/cancel` only.
Anybody else sees `/start` only, and a stranger is told the bot is private
in their Telegram language. The descriptions below are the English ones.

| Command | Description |
|---------|-------------|
| `/start` | the main menu (start or resume the setup wizard before that) |
| `/status` | the home: the power (how long it has been out) and the battery (how long it lasts), the house load, then the rent, the utilities of the previous month, the meter readings and the last internet outage, with a Refresh button |
| `/pay` | record the rent (a rented home only), the utilities as one sum, or a utility bill: the amount is all it takes ("850", "20$"), the card that follows changes the month, the date or the note, or undoes it; a bill is for the month before its payment and in the household currency unless switched at the amount |
| `/meters` | a checklist of the month's meter readings (or, one button away, the previous month's): tap a meter and type its value, or send its photo; a value lower than last month's is asked about first, and the summary comes once every meter is in |
| `/current_month` | the current month: the rent, the bills with their dates, the total; ◀️ / ▶️ walk the months, and a payment entered by mistake can be deleted there |
| `/report [3\|6\|12]` | the reports menu (the current and the previous month, 3, 6 or 12 months); with a number, the last N months: per month, the total, the monthly average of the complete months and what it went on |
| `/settings` | the owner: the rent (or none: an own home), the meters of the home and their day, the hour of the reminders, the inverters (what each is for, its battery threshold, its alerts in groups, the technical data), your own alerts, the people, the language and the time zone; 🧰 More: the address, the utilities line of the home status, photo recognition, the event history, About, the settings of the bot, the reset. Everybody else: which inverter alerts reach them (all, the important ones, none; quiet at night) and the language |
| `/users` | the people of the home: invite somebody (helper or viewer): the one-time link comes at once, valid a day (or an hour, or a week), with a button that sends it through Telegram; change a member's role, block or remove them, withdraw an unused link; also the 👥 button of the main menu (the owner's) and of `/settings` |
| `/rescan` | rescan the network for inverters |
| `/language` | change the interface language |
| `/reset` | factory reset (asked twice) |
| `/cancel` | abort the current dialogue |
| `/about` | the build that runs: its number, commit, date and who built it (a local or test build says so); also the ℹ️ button of ❓ Help |
| `/help` | how to use the bot: the buttons of your menu explained (also ❓ Help) |

The bot is private and serves one home. Its first user is the superuser:
everything, the settings and the people of the home included. The others
come in with the superuser's invitations, as an **administrator** (sees the
money, records payments, meter readings, photos and receipts, gets the rent
and meter reminders, does not change the settings) or an **observer** (reads
the home status without the money, gets the inverter alerts). Each command,
button and the menu follow the role; somebody who is not of the home is
told, in English, that the bot is private. What anybody records names them
(the reports show who), also once they left the home.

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
  static binary (`chmod +x`, then `TELEGRAM_BOT_TOKEN=... ./homebot
  -settings ./settings.json`; `./homebot -version` prints the build);
* `homebot-build-N-docker-compose.zip`: one `docker-compose.yml` (with
  `.env.example` and `INSTALL.md`) for every platform. It runs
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
go build ./...          # needs Go 1.27.1 (go.mod pins the toolchain)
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
through Telegram: the database step of the set-up (a wrong password, then
the default), the wizard, a bill and its deletion from the report, a change
in `/settings` → 🛠 Bot and the restart it makes, a restart of the
container, and the database down at start-up (only the owner told, the bot
back by itself). `E2E_KEEP=1` leaves the stack (`homebot-e2e`) running.

CI (`.github/workflows/ci.yml`) runs `make lint` (gofmt, vet) and every
test with the race detector against a `postgres:18.6-alpine` service, the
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
