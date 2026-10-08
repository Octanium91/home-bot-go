# Home bot: docker install

This archive is one build of the bot for one CPU architecture: the image of
the bot (`home-bot-image.tar`), the `docker-compose.yml` that runs it with
PostgreSQL, and `.env.example`.

1. Load the image: `docker load -i home-bot-image.tar`
2. `cp .env.example .env` and set `TELEGRAM_BOT_TOKEN` (the token from
   @BotFather; the `POSTGRES_*` there create the database container).
3. `docker compose up -d`
4. Write to the bot in Telegram. The set-up begins with the database: send
   its connection string, or take the database of this compose with one
   button. The first person who writes becomes the owner of the home.

To update, unpack the archive of a newer build over this one (your `.env`
and the volumes stay), `docker load -i home-bot-image.tar` and
`docker compose up -d`.

The same image is published, for linux/386, linux/amd64 and linux/arm64 in
one, as `ghcr.io/octanium91/home-bot-go` (the tag of this build, and
`latest`), for those with access to the repository.
