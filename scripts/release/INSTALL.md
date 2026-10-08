# Home bot: docker install

This archive runs one build of the bot with PostgreSQL: `docker-compose.yml`
and `.env.example`. The compose file names the image of the build,
`ghcr.io/octanium91/home-bot-go:build-N`, which holds linux/386 (x86),
linux/amd64 (x64) and linux/arm64: Docker pulls the one of the machine it
runs on, so the same file works on all of them.

1. `cp .env.example .env` and set `TELEGRAM_BOT_TOKEN` (the token from
   @BotFather; the `POSTGRES_*` there create the database container).
2. `docker compose up -d`
3. Write to the bot in Telegram. The set-up begins with the database: send
   its connection string, or take the database of this compose with one
   button. The first person who writes becomes the owner of the home.

To update, unpack the archive of a newer build over this one (your `.env`
and the volumes stay) and `docker compose up -d`.

If the image is not public, log in first:
`docker login ghcr.io -u <GitHub user>` with a token that may read
packages.
