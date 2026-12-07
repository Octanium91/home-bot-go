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
* Keep `.env` and the settings file out of version control; they hold the
  database connection string with its password.
* Change `POSTGRES_PASSWORD` from the example value and do not publish the
  database port.
* The bundled MQTT broker requires a password; give each device its own key
  (the bot does this when a device is added).
