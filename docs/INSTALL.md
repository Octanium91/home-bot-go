# Installing the home bot

There are two ways to run the bot:

* **Docker Compose (recommended).** PostgreSQL comes with it, the bot takes
  that database by itself, and an update is two commands. The same
  `docker-compose.yml` works on x64 (amd64) and arm64: Docker pulls the
  variant of the machine. On 32-bit x86 Docker itself is hard to get, so
  use the binary there.
* **The binary.** One static file for Linux (386, amd64, arm64). You bring
  PostgreSQL and a service manager (systemd) yourself.

Both end the same way: a web panel on port 8080 takes the Telegram token,
and the rest of the set-up happens in Telegram.

## What you need

* A Telegram bot. Write `/newbot` to [@BotFather](https://t.me/BotFather)
  and keep the token it gives (`123456789:AAE…`).
* A machine in the home network that is always on: Linux on x86 (386), x64
  (amd64) or arm64 (e.g. a Raspberry Pi 4/5 with a 64-bit system). The bot
  needs little: about 20 MB of memory for itself, about 50 MB for
  PostgreSQL and 3 MB for the MQTT broker in a home with one inverter, and
  well under 1 GB of disk.
* Linux. The images and binaries are for linux/386, amd64 and arm64; there
  is no 32-bit ARM build (a Raspberry Pi needs a 64-bit system). Docker
  Desktop on Windows or macOS runs the bot, but without host networking,
  so it cannot search the network for inverters and Wi-Fi devices by
  broadcast.
* For Docker Compose: Docker Engine with the Compose plugin **2.24 or
  newer** (`docker compose version`); the compose file and the override
  below use features of that version.
* Optional:
  * an inverter in the same network: Deye through its Solarman Wi-Fi logger,
    or Modbus TCP;
  * [Ollama](https://ollama.com) with a vision model to read photos of
    meters and bills (the default model is `qwen2.5vl`), or a Gemini API key
    instead.

## 1. Docker Compose (recommended)

### Get the files

Download `homebot-build-N-docker-compose.zip` from the release and unpack it:

```bash
unzip homebot-build-N-docker-compose.zip
cd home-bot
cp .env.example .env
```

`home-bot/` holds `docker-compose.yml`, `.env.example`, this guide and the
optional `docker-compose.voice.yml` (a speech server, see
[Voice messages](#voice-messages-speech-recognition)). The
compose file runs the image `ghcr.io/octanium91/home-bot-go:build-N`.

Use the compose file of the archive. The `docker-compose.yml` in the
repository is for development: instead of pulling the released image it
builds one from the sources (the release swaps its `build:` block for the
`image:` line). From the sources instead: in a checkout of the repository,
`docker compose up -d --build`.

`.env` sets:

* `POSTGRES_USER`, `POSTGRES_PASSWORD`, `POSTGRES_DB`: the database
  container. With the defaults the bot finds the database by itself. With
  others, the web panel asks once for the connection string:
  `postgres://<user>:<password>@db:5432/<db>?sslmode=disable`.
  Choose them **before the first start**: PostgreSQL creates the user and
  the database once, in an empty `pgdata` volume, and a later change in
  `.env` does not reach it (change the password inside the database with
  `ALTER USER`, then give the bot the new connection string in 🛠 For
  technicians → 🗄 Database). The default password is safe only because
  the database port is published on `127.0.0.1`; change it anyway.
* `HOMEBOT_WEB_PORT`: the port of the web panel, 8080 by default.
* `MQTT_PORT`: the port devices reach the MQTT broker on, 1883 by default.
* `POSTGRES_HOST_PORT`: the port the database is published on, on
  `127.0.0.1` of the host only. Change it if a PostgreSQL of the host already
  uses 5432.

### Start

```bash
docker compose up -d
docker compose logs -f bot
```

The log says `web: the panel listens` and `no Telegram token yet: the web
panel asks for it`.

### Set up

1. Open `http://<the machine's IP>:8080` on a phone or a computer in the
   home network (`hostname -I` on the machine prints its IP). The panel
   answers private addresses only: 192.168.x.x, 10.x.x.x, 172.16–31.x.x and
   the machine itself.
2. Paste the token and press **Save**. You can tick **Switch the web panel
   off after saving**. The panel can be switched on and off later in the bot.

   Without a browser, the API does the same, once:

   ```bash
   curl "http://<the machine's IP>:8080/api/token?token=<the token>"
   ```

   The token then stays in the shell's history: clear it (`history -d`),
   or prefer the page. Add `&web=off` to switch the panel off afterwards. The answer names your
   bot: `{"ok": true, "bot": "my_home_bot", …}`.
3. In Telegram, send `/start` to your bot. The first person to write becomes
   the owner of the home. Four short steps follow, mostly buttons:
   the language, the home (the currency, rent or not), the meters, the
   inverter.
4. Invite the people of the home: /settings → 👥 People of the home. Everybody else
   needs such an invitation; the bot is private.

Do steps 2 and 3 **right away**, one after the other: until the token is
saved anybody in the home network can give the panel one, and the first
person to write to the bot owns the home. If somebody else got there first
on a fresh install, start over: `docker compose down -v` (it deletes the
volumes, the database included), `docker compose up -d`.

### First steps in the bot

The wizard asks only what the reminders need. Afterwards, as the owner:

* **The time zone of the home**: /settings → 📍 Home → 🕒 (the button
  shows the zone). A new home starts in `Europe/Kyiv`; the zone new homes
  start in is /settings → 🛠 System → 🛠 For technicians → 🕐.
  Reminders, digests, quiet nights and schedules follow the home's zone.
* **The city**: /settings → 📍 Home → 🏠 Change the address. The wizard does
  not ask; without a city there is no weather in the digests, no city
  events, and no schedules at sunrise or sunset.
* **The inverter**, if the wizard did not find it: set the network to
  search, /settings → 🛠 System → 🛠 For technicians → 🌐 Networks (for example `192.168.1.0/24`),
  then `/rescan`; or see host networking below. A Solarman Wi-Fi logger
  also asks for its serial number when added by address: the 10 digits on
  the sticker of the logger.
* **Photos** (/settings → 🤖 AI → 📷 Photos) and **the assistant**
  (🤖 AI → 🤖 Assistant), if wanted: the Google key or the address of the
  home server goes into 🤖 AI → 🔑 Keys and servers; see Ollama below.
* **The digests** are each person's own: /settings → 🔔 Alerts and digests
  (the owner; the others have them in /settings itself) → 🌅 Morning digest
  and 🌙 Evening digest.

The token is given **once**. Later it is changed in the bot: /settings → 🛠
System → 🛠 For technicians → 🔑 Bot token. The panel takes another token
only while Telegram refuses the stored one, for example after `/revoke` in
@BotFather. Then it opens even if it was switched off, or the bot could
never come back.

### Host networking (Linux): inverter and device discovery

The bot finds inverters on the network by itself. Over TCP that works in
Docker's usual network once the bot knows which network to search: /settings
→ 🛠 System → 🛠 For technicians → 🌐 Networks, for example `192.168.1.0/24`.

Broadcasts do not cross Docker's bridge, and two searches need them: a
Solarman Wi-Fi logger answering a UDP broadcast, and **the search for Wi-Fi
devices** (Tuya, Xiaomi, Shelly, Tasmota, Yeelight, Sonoff, Matter; without
host networking only ✏️ By address works). To use them, run the bot in the
host's network. Put a `docker-compose.override.yml` next to
`docker-compose.yml`:

```yaml
services:
  bot:
    network_mode: host
    ports: !reset []
```

`ports: !reset []` drops the published port: the panel listens on port 8080
of the host itself. With host networking the name `db` does not resolve, so
the bot needs another connection string. On a fresh install the panel
asks for it at the first start; on an install that already ran, the bot
tells the owner in Telegram that the database does not answer: send it
there. Give it
`postgres://<POSTGRES_USER>:<POSTGRES_PASSWORD>@127.0.0.1:<POSTGRES_HOST_PORT>/<POSTGRES_DB>?sslmode=disable`
with the values of `.env` (by default
`postgres://homebot:homebot@127.0.0.1:5432/homebot?sslmode=disable`).

A firewall on the host must let in UDP from the home network: Tuya devices
announce themselves to ports 6666 and 6667, and the answers to the bot's
searches come back from ports 48899 (Solarman), 7000 (Tuya), 54321
(Xiaomi), 1982 (Yeelight) and 5353 (mDNS: Shelly, Sonoff, Matter) to a port
of its own, so allowing UDP from the LAN subnet is simplest. Devices of
your own need TCP 1883 (MQTT).

### Reading photos: Ollama

In the bot: /settings → 🤖 AI → 📷 Photos. By default the bot asks the
Ollama of the Docker host, `http://host.docker.internal:11434`, for the
model `qwen2.5vl`. Download it once on the Ollama machine:

```bash
ollama pull qwen2.5vl
```

The address is changed in 🤖 AI → 🔑 Keys and servers → 🔗 Ollama address,
the model in 📷 Photos → 🛠 For technicians.

* On Linux, Ollama listens on `127.0.0.1` only, while the container comes
  through the Docker bridge. Either run the bot with host networking (above)
  and give it `http://127.0.0.1:11434`, or start Ollama with
  `OLLAMA_HOST=0.0.0.0` (systemd: `sudo systemctl edit ollama` and add
  `Environment="OLLAMA_HOST=0.0.0.0"`). The latter opens Ollama, which has
  no login, to the whole home network: block port 11434 for other machines
  in the host's firewall if that matters.
* Ollama on another machine: give the bot that machine's address, with
  Ollama listening on its network there.
* Instead of, or after, Ollama: a Gemini API key
  ([aistudio.google.com/apikey](https://aistudio.google.com/apikey)), in
  the same menu.

**PDF receipts** from the bank (sent as files) are read by the bot itself.
A reader is asked only once per bank, to describe a layout the bot has not
seen (the text of the first page, never the file); without a reader such a
receipt is not read and the bill is recorded with `/pay`. 📄 Upload receipt
in `/pay` → 💡 Utilities tells the bot beforehand that the files are a
utilities receipt.

**The assistant** (🤖 AI → 🤖 Assistant) uses the Ollama address or the
Google key of 🔑 Keys and servers. It starts set to **Google**, but without a Google key
it does not answer and nothing goes to Google; switch it to the home server
to keep the questions at home. A local model must support tool
calling and fit an 8k context (`OLLAMA_CONTEXT_LENGTH=8192`); with no model
chosen it takes the photo model. A free Google
key allows a few requests a minute and a limited number a day.
On the same screen: 🧠 Memory (off, short: the last turns of 20 minutes in
the bot's memory, the default, or lasting: the last turns of 12 hours from
the log; a small local model does better with short or off), 🔗 Opens
links (on by default: the bot itself fetches a public page somebody sent
and asked about; it needs outbound HTTP and HTTPS from the bot, and never
opens addresses of the home network), and with Google 🌐 Google reads what
the bot cannot (off by default: pages drawn by JavaScript or PDFs are then
fetched by Google, one more paid request each).

**What the models are asked** is counted in 🤖 AI → 📊 AI usage: today and
this month, by feature, person and model, in dollars (an estimate) once you
type the prices of your models there. 🚦 Limits on that screen cap the
requests to Google: of the home a day and a month, of one person a day, and
those with a web search a month. Nothing is limited until you set a limit,
and Ollama and the speech server of the home are never limited. A home over
a limit keeps working without those requests, and the owner is told once.

### Voice messages: speech recognition

A voice message (up to 90 s) becomes text, and then it is whatever a text
would be: a question to the assistant, an entry for a list, the value a
dialogue waits for. Nobody listens until the owner picks who: /settings →
🤖 AI → 🎙 Speech recognition. (A home that used voice before this
setting existed, with the assistant on and a Google key, stays on Google.)
The assistant does not have to be on for voice to work.

| Who listens | What it needs | Where the voice goes |
|---|---|---|
| 🖥 Speech server | a server with the OpenAI-style `/v1/audio/transcriptions`: whisper.cpp (below) or speaches | stays at home |
| 🏠 Ollama | a model that takes sound, e.g. `ollama pull gemma4:e4b`, on the Ollama of 🔑 Keys and servers | stays at home |
| ☁️ Google | the Google key of 🔑 Keys and servers | to Google; spends tokens |

🩺 Check on that screen asks the chosen one with a second of a tone the bot
makes itself and tells how long it took; for Ollama it first asks whether
the model takes sound. 🌐 Language is the hint the model gets: the language
of who speaks (the default: a Whisper model that guesses mixes Ukrainian
with Russian), none, or one language for everybody. ☁️ Google if it fails
lets Google take over from a server of the home that does not answer; it is
off unless you turn it on, so no tokens are spent behind your back. Every
transcription is in 📊 AI usage; the home's own servers cost nothing.

**The speech server (whisper.cpp).** The archive has
`docker-compose.voice.yml`, a second compose file with one service:

```bash
docker compose -f docker-compose.yml -f docker-compose.voice.yml up -d
docker compose -f docker-compose.yml -f docker-compose.voice.yml logs -f whisper
```

(Or put `COMPOSE_FILE=docker-compose.yml:docker-compose.voice.yml` into
`.env` once, and plain `docker compose` commands take both. With a
`docker-compose.override.yml` name it there too, between the two.) At its
first start the service downloads the model, about 0.9 GB, into the
`whispermodels` volume; the log then says `whisper server listening`. In
the bot: 🎙 Speech recognition → 🖥 Speech server, and the address:

* `http://whisper:8080` when the bot runs in Docker's usual network;
* `http://127.0.0.1:8178` when the bot runs with host networking (above),
  or as the binary on the same machine.

`.env` sets the rest (all optional):

* `WHISPER_MODEL`: `large-v3-turbo-q8_0` by default, the best for
  Ukrainian and Russian that is still quick on a processor. `small` or
  `base` should be quicker and hear worse. The `q5_0` files are smaller
  but are reported to be no quicker on a processor (not measured here).
* `WHISPER_CPUS` and `WHISPER_THREADS` (4 and 4): how much of the machine a
  transcription may take. Leave a couple of cores free, so that the bot
  keeps reading the inverters while somebody talks.
* `WHISPER_PORT` (8178): the port on `127.0.0.1` of the host. The server
  has no login: do not publish it to the network.
* `WHISPER_IMAGE`: the image is pinned to whisper.cpp v1.9.6 for
  linux/amd64; on linux/arm64 set
  `ghcr.io/ggml-org/whisper.cpp:main-arm64-96ec4d9823e9d0211944172da35f9f29134af990`.
  There is no linux/386 image.

How long it takes is an estimate, not a measurement on any particular
machine: with the default model on four cores of a recent desktop
processor, expect a few seconds for a short phrase and up to about a minute
for the full 90 s; an old or small processor takes several times longer
(pick `small` there). The bot waits up to two minutes and sends one voice
message at a time to a server of the home.

Another server works the same way if it has the OpenAI-style path: give its
base address (`/v1/audio/transcriptions` is added) or the whole address of
its transcription path, and the model if it wants one (speaches does:
🧠 Model). A whisper.cpp server started by hand needs
`--inference-path /v1/audio/transcriptions --convert -l auto`.

**Ollama.** Ollama takes WAV only, so the bot decodes the voice message
first with `opusdec`, which the Docker image carries. The plain binary needs
it on the machine: `opus-tools` (or `ffmpeg`) from the system's packages;
without one the bot says so instead of listening. An Ollama from before its
transcription API answers "too old" in 🩺 Check: update it. One voice
message at a time, and never together with a photo or an answer of the
assistant on the same Ollama.

### Devices: MQTT

The bot talks to devices of the home (an ESP board, a Raspberry Pi) through
an MQTT broker; the protocol is in [DEVICES.md](https://github.com/Octanium91/home-bot-go/blob/main/docs/DEVICES.md); stock
Wi-Fi plugs, switches and lamps are in [WIFI_DEVICES.md](https://github.com/Octanium91/home-bot-go/blob/main/docs/WIFI_DEVICES.md). The compose
file runs a Mosquitto broker (the `mqtt` service) that lets nobody in until
the owner turns the devices on in the bot: `/devices` → ▶️ Turn on devices.
Nothing to do on the server: at its first start the broker makes the
password of its admin and gives the bot a copy (the `mqttadmin` volume, read
only by the bot); the bot makes its own login and one per device it adds,
shown with the device's key. Devices on the network connect to port 1883 of
this machine (`MQTT_PORT` in `.env`). With host networking the bot finds the
broker on `127.0.0.1:MQTT_PORT` by itself.

A broker of your own works too: 🔌 Broker → ✏️ Own broker, then the logins
are yours to make ([DEVICES.md](https://github.com/Octanium91/home-bot-go/blob/main/docs/DEVICES.md) §10).

### Update

Back up first ([Back up](#back-up)): a newer build may change the
database, and the backup is the way back. Keep the compose file you run
too:

```bash
cp docker-compose.yml docker-compose.yml.before-update
```

The compose file of a release names its own build (`build-N`), so
`docker compose pull` alone finds nothing new: first unpack the archive of
a newer build over the folder. Your `.env`, `docker-compose.override.yml`
and the volumes stay. Then:

```bash
docker compose pull
docker compose up -d
```

From the sources: `git pull`, then `docker compose up -d --build`.

The bot migrates the database at start, each migration in a transaction:
the log says `postgres: migration applied` for each one and then
`postgres: schema up to date`. A migration that fails changes nothing and
the bot does not use the database (the log says `migrate database: ...`):
go back to the build you ran (below) and open an issue with the log.
`/changes` tells what is new. You need not watch the releases page: once a day the bot asks GitHub
for the latest release and tells the owner what a newer build brings (turn
it off in ℹ️ About → 🔕 Stop looking for new versions).

An install of an early build had `TELEGRAM_BOT_TOKEN` in `.env`: the bot
takes it over into the database at the first start, then the line can go.

### Go back to an earlier build

Put the compose file of the earlier build back and start it:

```bash
cp docker-compose.yml.before-update docker-compose.yml
docker compose up -d
```

A newer build that applied no migration leaves the database as the earlier
one knows it, and the earlier build simply runs on it. If it changed the
database (its first start logged `postgres: migration applied`), the
earlier build was not written for the new tables: go back to the backup
made before the update. A restore needs empty volumes, so this drops what
the bot recorded since the update:

```bash
docker compose down -v      # removes the containers and the volumes of the stack
```

then, with the earlier compose file in place, follow [Restore](#restore).
An override that keeps the data in folders instead of volumes (`./pgdata`,
`./botdata`) is not emptied by `-v`: move those folders aside yourself.

### Back up

The bot keeps everything in volumes named after the project, which is the
folder's name (`home-bot` for the release archive, `home-bot-go` for a
checkout of the repository):

* `<project>_pgdata`: the database;
* `<project>_botdata`: `settings.json`, `secret.key` and `telegram.token`;
* `<project>_mqttdata` and `<project>_mqttadmin`: the logins of the MQTT
  broker and its admin's password (without them, turn the devices on again
  and give every device 🔑 New key).

Back up the database and `botdata` **together**. The Telegram token and the Gemini key are
encrypted in the database with `secret.key`. A database restored without
that file works, but needs the token again (the panel asks for it), the
Gemini key again (🤖 AI → 🔑 Keys and servers), and the devices new keys and the broker again
(📡 Devices).

Run in the folder of `docker-compose.yml`, with the bot running:

```bash
U=$(sed -n 's/^POSTGRES_USER=//p' .env); U=${U:-homebot}
B=$(sed -n 's/^POSTGRES_DB=//p' .env); B=${B:-homebot}
P=$(docker compose config | sed -n 's/^name: //p')   # the project name
docker compose exec -T db pg_dump -U "$U" "$B" \
  | gzip > homebot-$(date +%F).sql.gz
for v in botdata mqttdata mqttadmin; do
  docker run --rm -v "${P}_$v":/data:ro -v "$PWD":/backup alpine:3.25 \
    tar czf /backup/$v-$(date +%F).tgz -C /data .
done
```

### Restore

Into a fresh install (the same `.env`, nothing started yet), with the
backup files in the folder; `D` is the date in their names:

```bash
U=$(sed -n 's/^POSTGRES_USER=//p' .env); U=${U:-homebot}
B=$(sed -n 's/^POSTGRES_DB=//p' .env); B=${B:-homebot}
D=2026-01-31
docker compose create                   # the containers and the volumes, nothing started
docker compose up -d --wait db          # the database, once it is ready
P=$(docker compose config | sed -n 's/^name: //p')
gunzip -c homebot-$D.sql.gz \
  | docker compose exec -T db psql -q -U "$U" "$B" >/dev/null
for v in botdata mqttdata mqttadmin; do
  docker run --rm -v "${P}_$v":/data -v "$PWD":/backup alpine:3.25 \
    tar xzf /backup/$v-$D.tgz -C /data
done
docker compose up -d
```

Restore into an empty database only: the bot migrates the database at its
first start, and a dump restored over that fails. To move the bot to
another machine, back up on the old one and restore on the new one.

## 2. The binary

### Install

Download the file of your machine from the release (`uname -m`: `x86_64`
is amd64, `aarch64` is arm64, `i686` is 386) with `SHA256SUMS`, and check
it:

```bash
TAG=$(curl -fsS https://api.github.com/repos/Octanium91/home-bot-go/releases/latest | grep -o '"tag_name": *"[^"]*"' | cut -d'"' -f4)
curl -fLO "https://github.com/Octanium91/home-bot-go/releases/download/$TAG/homebot-linux-amd64"
curl -fLO "https://github.com/Octanium91/home-bot-go/releases/download/$TAG/SHA256SUMS"
sha256sum --ignore-missing -c SHA256SUMS
sudo install -m 755 homebot-linux-amd64 /usr/local/bin/homebot
homebot -version
sudo useradd --system --create-home --home-dir /var/lib/homebot homebot
```

The binary is static. It needs the CA certificates of the system to reach
Telegram (the `ca-certificates` package, present on most systems).

### The database

PostgreSQL on the same machine or another one; the bot is tested with
PostgreSQL 18. Create a user and a database it owns (the bot creates its
tables at the first start, so the user needs to own the database or have
`CREATE` on it):

```bash
sudo -u postgres createuser --pwprompt homebot
sudo -u postgres createdb --owner homebot homebot
```

### Run as a service

`/etc/systemd/system/homebot.service`:

```ini
[Unit]
Description=Home bot
Wants=network-online.target
After=network-online.target postgresql.service

[Service]
User=homebot
ExecStart=/usr/local/bin/homebot -settings /var/lib/homebot/settings.json -web-addr :8080
Restart=always
RestartSec=5

[Install]
WantedBy=multi-user.target
```

```bash
sudo systemctl daemon-reload
sudo systemctl enable --now homebot
journalctl -u homebot -f
```

Then open `http://<the machine's IP>:8080`:

1. The database: paste
   `postgres://homebot:<the password>@127.0.0.1:5432/homebot?sslmode=disable`.
2. The token, as with Docker Compose. Then `/start` in Telegram.

Flags:

* `-settings <file>`: the settings file. `secret.key` and `telegram.token`
  are kept next to it. Back up that folder together with the database.
* `-web-addr <address>`: where the web panel listens: `:8080`, `9090` or
  `127.0.0.1:8080`. The default is `:8080`.
* `-version`: print the build and exit.

The bundled MQTT broker comes with Docker Compose only. For devices, run a
broker of your own (Mosquitto) and set it in /devices → 🔌 Broker → ✏️ Own
broker ([DEVICES.md](https://github.com/Octanium91/home-bot-go/blob/main/docs/DEVICES.md) §10).

To back up, dump the database and copy the settings folder, which holds
`secret.key`:

```bash
pg_dump -h 127.0.0.1 -U homebot homebot | gzip > homebot-$(date +%F).sql.gz
sudo tar czf homebot-data-$(date +%F).tgz -C /var/lib/homebot .
```

To restore, create the user and an empty database as above, load the dump
with `gunzip -c homebot-<date>.sql.gz | psql -h 127.0.0.1 -U homebot homebot`, put the
settings folder back, then start the service.

Outside Docker there is no `host.docker.internal`. Give the bot the Ollama
address `http://127.0.0.1:11434` in /settings → 🤖 AI → 🔑 Keys and servers.
Inverter discovery works directly: there is no Docker bridge in the way.

To update, back up (above), keep the file you run
(`sudo cp /usr/local/bin/homebot /usr/local/bin/homebot.before-update`),
replace `/usr/local/bin/homebot` with the newer file and run
`sudo systemctl restart homebot`. Going back is the same as with Docker
Compose: put the kept file back, and restore the backup first if the newer
build applied a migration (`journalctl -u homebot` shows
`postgres: migration applied`).

## When something does not work

* **The panel does not open.**
  * Check the bot is running: `docker compose ps`, or
    `systemctl status homebot`.
  * Check the port and a firewall on the machine (ufw: `sudo ufw allow 8080/tcp`).
  * The page "The panel opens from the home network only" means you came
    from outside the home network.
* **Is the bot alive while there is no internet?** The panel's page, or
  `curl http://<the machine's IP>:8080/api/status`, shows the bot, Telegram
  (connected, or since when not), the database, the inverters answering and
  the photos waiting. Statuses only, nothing personal.
* **"Telegram does not know this token".** Copy it again from @BotFather
  (`/mybots` → your bot → API Token).
* **"The database does not answer".**
  * Check the database (`docker compose ps db`).
  * The bot tries again every minute and tells the owner in Telegram.
  * Another database can be given in the bot: /settings → 🛠 System → 🛠 For
    technicians → 🗄 Database.
* **The web panel was switched off and is needed.** Switch it on in the bot:
  /settings → 🛠 System → 🛠 For technicians → 🖥 Web panel. While the bot
  cannot work without it (no token, a token refused), it opens by itself.
* **Logs.** `docker compose logs -f bot`, or `journalctl -u homebot -f`.
  More details: /settings → 🛠 System → 🛠 For technicians → 📝 Log level →
  debug.
