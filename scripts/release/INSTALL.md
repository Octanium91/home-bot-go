# Home bot: docker install

This archive runs one build of the bot with PostgreSQL: `docker-compose.yml`
and `.env.example`. The compose file names the image of the build,
`ghcr.io/octanium91/home-bot-go:build-N`, which holds linux/386 (x86),
linux/amd64 (x64) and linux/arm64: Docker pulls the one of the machine it
runs on, so the same file works on all of them.

1. `cp .env.example .env` (the `POSTGRES_*` there create the database
   container; `HOMEBOT_WEB_PORT` is the port of the web panel, 8080 by
   default).
2. `docker compose up -d`
3. Open `http://<this machine>:8080` from the home network (the panel
   answers private addresses only) and paste the token of your bot from
   @BotFather. You may tick "Switch the web panel off after saving"; it can
   be switched on and off in the bot later (/settings → 🛠 Bot). The same
   over the API, once: `curl "http://<this machine>:8080/api/token?token=<token>"`
   (`&web=off` to switch the panel off); `/api/status` tells how the bot is
   doing, statuses only.
4. Write /start to the bot in Telegram: the first person who writes becomes
   the owner of the home, the set-up goes on there.

The bot takes the database of this compose by itself; with another password
in `.env` the panel asks for the connection string first. The token is kept
in the database, encrypted with a key of the bot in its volume
(`/data/secret.key`): back the volume up with the database.

To update, unpack the archive of a newer build over this one (your `.env`
and the volumes stay) and `docker compose up -d`. An install of an earlier
build had `TELEGRAM_BOT_TOKEN` in `.env`: the bot takes it over into the
database at the first start, then the line can go from `.env`.

If the image is not public, log in first:
`docker login ghcr.io -u <GitHub user>` with a token that may read
packages.
