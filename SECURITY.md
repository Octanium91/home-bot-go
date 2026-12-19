# Security

## Reporting a problem

Please do not open a public issue for a security problem. Report it
privately through GitHub: the repository's **Security** tab →
**Report a vulnerability**. Say what is affected, how to reproduce it and
which build (`/about` in the bot, or `homebot -version`).

## Running the bot safely

* The web panel (port 8080) has no internet-grade hardening: keep it on the
  LAN or behind a VPN, never forward the port to the internet. It answers
  private addresses only.
* Keep `.env` and the settings file out of version control; `.env` holds
  the database password, the settings file the connection string with it.
* Change `POSTGRES_PASSWORD` from the example value before the first start
  (later changes in `.env` do not reach an existing database) and do not
  publish the database port beyond `127.0.0.1`.
* The bundled MQTT broker is published on `MQTT_PORT` (1883) of every
  interface, for the devices of the home: it requires a login, and the bot
  gives each device its own; keep the port off the internet too.
* The web panel has no login of its own: until the token is saved anybody
  in the home network can give one, and the first person to write to the
  bot becomes its owner. Save the token and send `/start` right after the
  first start.
* `GET /api/token?token=…` puts the token in the URL: use it from a shell
  whose history you clear, or use the page.
* The assistant opens links that people of the home send it (🧰 More →
  🤖 Assistant → 🔗 Opens links). It fetches public web pages only: an
  address of the home network, of the machine itself or of a device is
  refused, also behind a redirect or a name that resolves there
  (`internal/linkread`, `docs/ARCHITECTURE.md` §16.3). If the bot should
  make no outbound web requests at all, switch it off.
