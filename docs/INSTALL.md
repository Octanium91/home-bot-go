# Installing the home bot

There are two ways to run the bot:

* **Docker Compose (recommended).** PostgreSQL comes with it, the bot takes
  that database by itself, and an update is two commands. The same
  `docker-compose.yml` works on x86, x64 and arm64: Docker pulls the variant
  of the machine.
* **The binary.** One static file for Linux (386, amd64, arm64). You bring
  PostgreSQL and a service manager (systemd) yourself.

Both end the same way: a web panel on port 8080 takes the Telegram token,
and the rest of the set-up happens in Telegram.

## What you need

* A Telegram bot. Write `/newbot` to [@BotFather](https://t.me/BotFather)
  and keep the token it gives (`123456789:AAE…`).
* A machine in the home network that is always on: Linux on x86 (386), x64
  (amd64) or arm64 (e.g. a Raspberry Pi 4/5 with a 64-bit system). The bot
  needs little: about 20 MB of memory for itself and about 100 MB for
  PostgreSQL, and well under 1 GB of disk.
* For Docker Compose: Docker Engine with the Compose plugin
  (`docker compose version` prints a version).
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

`home-bot/` holds `docker-compose.yml`, `.env.example` and this guide. The
compose file runs the image `ghcr.io/octanium91/home-bot-go:build-N`.

From the sources instead: in a checkout of the repository the same
`docker-compose.yml` builds the image, `docker compose up -d --build`.

`.env` sets:

* `POSTGRES_USER`, `POSTGRES_PASSWORD`, `POSTGRES_DB`: the database
  container. With the defaults the bot finds the database by itself. With
  others, the web panel asks once for the connection string:
  `postgres://<user>:<password>@db:5432/<db>?sslmode=disable`.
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

   Add `&web=off` to switch the panel off afterwards. The answer names your
   bot: `{"ok": true, "bot": "my_home_bot", …}`.
3. In Telegram, send `/start` to your bot. The first person to write becomes
   the owner of the home. Four short steps follow, mostly buttons:
   the language, the home (the currency, rent or not), the meters, the
   inverter.
4. Invite the people of the home: 👥 People in the menu. Everybody else
   needs such an invitation; the bot is private.

The token is given **once**. Later it is changed in the bot: /settings → 🧰
More → 🛠 For technicians → 🔑 Bot token. The panel takes another token
only while Telegram refuses the stored one, for example after `/revoke` in
@BotFather. Then it opens even if it was switched off, or the bot could
never come back.

### Inverter discovery: host networking (Linux)

The bot finds inverters on the network by itself. Over TCP that works in
Docker's usual network once the bot knows which network to search: /settings
→ 🧰 More → 🛠 For technicians → 🌐 Networks, for example `192.168.1.0/24`.

A Solarman Wi-Fi logger also answers a UDP broadcast, which does not cross
Docker's bridge. To use it, run the bot in the host's network. Put a
`docker-compose.override.yml` next to `docker-compose.yml`:

```yaml
services:
  bot:
    network_mode: host
    ports: !reset []
```

`ports: !reset []` drops the published port: the panel listens on port 8080
of the host itself. With host networking the name `db` does not resolve, so
at the first start the panel asks for the database. Give it
`postgres://homebot:homebot@127.0.0.1:5432/homebot?sslmode=disable`, with
the `POSTGRES_HOST_PORT` of `.env` instead of 5432 if you changed it.

### Reading photos: Ollama

In the bot: /settings → 🧰 More → 📷 Photos. By default the bot asks the
Ollama of the Docker host, `http://host.docker.internal:11434`, for the
model `qwen2.5vl`.

* On Linux, Ollama listens on `127.0.0.1` only, while the container comes
  through the Docker bridge. Start Ollama with `OLLAMA_HOST=0.0.0.0`
  (systemd: `sudo systemctl edit ollama` and add
  `Environment="OLLAMA_HOST=0.0.0.0"`), or give the bot the LAN IP of the
  host.
* With host networking, give `http://127.0.0.1:11434`.
* Instead of, or after, Ollama: a Gemini API key, in the same menu.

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

Unpack the archive of a newer build over the folder. Your `.env` and the
volumes stay. Then:

```bash
docker compose pull
docker compose up -d
```

The database is migrated by the bot at start.

An install of an early build had `TELEGRAM_BOT_TOKEN` in `.env`: the bot
takes it over into the database at the first start, then the line can go.

### Back up

The bot keeps everything in volumes named after the folder (`home-bot`):

* `home-bot_pgdata`: the database;
* `home-bot_botdata`: `settings.json`, `secret.key` and `telegram.token`.
* `home-bot_mqttdata` and `home-bot_mqttadmin`: the logins of the MQTT
  broker and its admin's password (without them, turn the devices on again
  and give every device 🔑 New key).

Back up the database and `botdata` **together**. The Telegram token and the Gemini key are
encrypted in the database with `secret.key`. A database restored without
that file works, but needs the token again (the panel asks for it), the
Gemini key again (📷 Photos), and the devices new keys and the broker again
(📡 Devices).

```bash
docker compose exec -T db pg_dump -U homebot homebot | gzip > homebot-$(date +%F).sql.gz
docker run --rm -v home-bot_botdata:/data:ro -v "$PWD":/backup alpine:3.25 \
  tar czf /backup/botdata-$(date +%F).tgz -C /data .
for v in mqttdata mqttadmin; do
  docker run --rm -v home-bot_$v:/data:ro -v "$PWD":/backup alpine:3.25 \
    tar czf /backup/$v-$(date +%F).tgz -C /data .
done
```

## 2. The binary

### Install

Download the file of your machine from the release (`uname -m`: `x86_64`
is amd64, `aarch64` is arm64, `i686` is 386):

```bash
sudo install -m 755 homebot-linux-amd64 /usr/local/bin/homebot
homebot -version
sudo useradd --system --create-home --home-dir /var/lib/homebot homebot
```

The binary is static. It needs the CA certificates of the system to reach
Telegram (the `ca-certificates` package, present on most systems).

### The database

PostgreSQL on the same machine or another one; the bot is tested with
PostgreSQL 18. Create a user and a database:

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

Outside Docker there is no `host.docker.internal`. Give the bot the Ollama
address `http://127.0.0.1:11434` in /settings → 🧰 More → 📷 Photos.
Inverter discovery works directly: there is no Docker bridge in the way.

To update, replace `/usr/local/bin/homebot` with the newer file and run
`sudo systemctl restart homebot`.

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
  * Another database can be given in the bot: /settings → 🧰 More → 🛠 For
    technicians → 🗄 Database.
* **The web panel was switched off and is needed.** Switch it on in the bot:
  /settings → 🧰 More → 🛠 For technicians → 🖥 Web panel. While the bot
  cannot work without it (no token, a token refused), it opens by itself.
* **Logs.** `docker compose logs -f bot`, or `journalctl -u homebot -f`.
  More details: /settings → 🧰 More → 🛠 For technicians → 📝 Log level →
  debug.
