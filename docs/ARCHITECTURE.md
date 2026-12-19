# Home Management Bot — Architecture

Telegram bot that manages household finance routines (rent, utility meters and
bills, reports) and monitors solar/hybrid inverters on the local network.

* **Language:** Go 1.27.4 (`go.mod` pins the toolchain).
* **Database:** PostgreSQL 18.7 (`postgres:18.7-alpine`).
* **Containers:** Alpine images only (`golang:1.27.5-alpine` build stage,
  `alpine:3.25` runtime, `postgres:18.7-alpine`).
* **OCR (optional):** a local Ollama vision model first, Google Gemini
  second, each switched on per home (§6).

## 1. Layering

```
┌──────────────────────────────────────────────────────────────────────┐
│ cmd/bot                       entry point, flags, signals            │
│ internal/app                  dependency wiring, restarts, errgroup  │
├──────────────────────────────────────────────────────────────────────┤
│ HANDLERS                                                             │
│  internal/telegram            update routing, commands, callbacks,   │
│                               onboarding wizard (fsm), Notifier impl │
│  internal/scheduler           cron-driven reminder jobs, the digests │
│  internal/setup               the database step over Telegram        │
│  internal/web                 web panel: set-up steps, status page   │
│  internal/inverter/monitor    telemetry pollers + event FSM          │
├──────────────────────────────────────────────────────────────────────┤
│ SERVICES                                                             │
│  internal/service             Home, Rent, Meters, Bills, Reports,    │
│                               Inverters, Photos, Items (the rules)   │
│  internal/assistant           questions answered by a model + tools  │
│  internal/devices             device hub (MQTT, Wi-Fi), schedules    │
│  internal/devices/wifi/*      Wi-Fi drivers by brand, LAN search     │
│  internal/ocr                 photo reading: prompt, parsing, chain  │
│  internal/ollama, gemini      the photo readers (ocr.Reader) and     │
│                               the assistant's models (llm.Chatter)   │
│  internal/stt                 speech to text on the home's servers   │
│                               (whisper.cpp, Ollama), OGG → WAV       │
│  internal/weather             a city's weather (Open-Meteo)          │
│  internal/linkread            web pages for the assistant: public    │
│                               addresses only (SSRF), text in Go      │
│  internal/inverter/discovery  LAN scanner (domain.Scanner)           │
│  internal/inverter/driver     driver factory (domain.DriverFactory)  │
│  internal/inverter/deye       Deye register profiles → Telemetry     │
│  internal/inverter/protocol   Modbus PDU/TCP, Solarman V5 framing    │
├──────────────────────────────────────────────────────────────────────┤
│ REPOSITORIES                                                         │
│  internal/repository/postgres pgx implementations, goose migrations  │
├──────────────────────────────────────────────────────────────────────┤
│ SHARED                                                               │
│  internal/domain   entities, enums, repository/driver/notifier       │
│                    interfaces, sentinel errors, callback prefixes    │
│  internal/i18n     go-i18n wrapper + embedded JSON catalogues        │
│  internal/fsm      persisted per-user dialogue state machine         │
│  internal/config   the settings file (Store); the token is in the DB │
│  internal/secret   the key file, secrets sealed with AES-256-GCM     │
│  internal/journal  journal.Record, the history pruner (Pruner)       │
│  internal/llm      chat types: messages, tools, llm.Chatter          │
│  internal/buildinfo the build that runs (stamped with -ldflags)      │
│  internal/changelog what each build brought (changelog.json)         │
│  internal/update   the latest release on GitHub (opt-in)             │
│  migrations        embedded SQL (goose)                              │
├──────────────────────────────────────────────────────────────────────┤
│ LOAD TEST ONLY (build tag loadtest)                                  │
│  internal/loadtest/*          simulated Telegram, inverters, devices │
│                               and networks (docs/LOADTEST.md)        │
└──────────────────────────────────────────────────────────────────────┘
```

Dependency rule: arrows only point downwards. `domain` imports nothing from
the project; every other package may import `domain`, `i18n`, `fsm`, `config`,
`journal` (which imports only `domain`), `llm`, `secret` and `buildinfo`
(which import nothing) and `changelog` (only `domain`). The Wi-Fi drivers
(`devices/wifi/*`) import `devices`, never the other way round; the hub
gets them from `app`. The `loadtest` packages are built only with the
`loadtest` tag.

## 2. Database schema (PostgreSQL 18.7)

See [`migrations/00001_init.sql`](../migrations/00001_init.sql).

| Table | Purpose |
|-------|---------|
| `users` | Telegram user, chat id, language, time zone, `onboarded` flag; the people of the home (§13): `role` (`superuser`, `admin`, `observer`), `home_id` (the superuser whose home a member belongs to, NULL for the superuser), Telegram `name` / `username`, `blocked`, `removed_at` (the row of a removed member stays), `invited_by`; the inverter alerts the person wants (`alerts`: `all`, `important`, `none`) and `quiet_night` (migration 00011) ; the morning digest (`digest_enabled`, `digest_hour` 0..23, default 10, `digest_parts` TEXT[], migration 00016, §5.1) ; the evening digest (`evening_enabled`, `evening_hour` default 21, `evening_parts`, migration 00018) ; `news_off`: not told what a new build brought (migration 00019, §14) ; `digest_style` of both digests, `calm` (default) or `lively` (migration 00024, §5.1) |
| `invites` | invitations to a home: the SHA-256 of a one-time token, the role, `expires_at`, `used_at` / `used_by`, `revoked_at` |
| `bot_secrets` | the secrets of the bot itself, sealed (`internal/secret`): `telegram_token` (migration 00013), `mqtt_broker` (the address of the devices' broker with the bot's login, §18), `mqtt_bundled` (`1` while that broker is the bundled one; not sealed) |
| `devices` | the devices of a home over MQTT (§18): `device_id` (unique, the MQTT id), `key` (sealed), the last `manifest` and `state` (JSONB, with their times), `online` / `status_at`, `helpers` (the actions helpers may use), `created_by` (migration 00020); `kind` (`mqtt` or the brand of a Wi-Fi device) and `config` (JSONB, what its driver keeps; migration 00022) |
| `device_schedules` | the schedules of the devices (§18): `device_id` (cascade), `action`, `params` (JSONB), `kind` (`weekly`, `interval`, `monthly`, `sun`, `once`) and `spec` (JSONB, `domain.ScheduleSpec`: `days` a bit per weekday, `times` minutes of the home's day, `date`, `every` / `from` / `to`, `month_days` with -1 the last, `sun` / `offset`), `conditions` (JSONB, `domain.ScheduleCondition`: `grid`, `battery_min` / `battery_max`, `state`), `enabled` / `paused_why`, `report` (`all` / `failures`), `created_by` (whose rights it runs with), `updated_at` (Telegram's time of the last save: occurrences before it are not run, and the runner stops a schedule only if it was not saved since it read it) (migration 00021) |
| `device_schedule_runs` | an occurrence of a schedule, `(schedule_id, due_at)` unique: claimed (`started`, `missed` or `skipped`) before the command goes out, then `ok` / `failed` / `no_answer` / `unknown` with the device's text (for `missed`, why; for `skipped`, the condition and its value then as JSON); pruned daily after 90 days |
| `home_items` | the lists of a home (§17): `kind` `plan` (with `due_date` and maybe `due_time`: a plan; without: a note) or `shopping`, `text`, `owner_id` (NULL: the home's, the default; else one person's own), `done` / `done_at`, `created_by`; bought entries go a week after the tick, past plans with the journal (migration 00017). A plan's reminder (§17, migration 00027): `notes` (its steps, one per line), `repeat_days` (the weekdays, bit 1 << weekday; 0 once) from `due_date` to `until_date` (inclusive; none: for good, never pruned), `remind` (a message at `due_time`), `last_done`, `snooze_until`, `skip_from` / `skip_until` |
| `ai_usage` | the usage ledger of the models (§16.1): one row per home, local day, person (0: the home itself), feature (`assistant`, `digest`, `ocr`, `voice`, `learning`), provider and model, adding up requests, failed ones, prompt and output tokens and searches; kept 13 months whatever `history_months` (migration 00030) |
| `ai_prices` | the prices the owner set per model, US dollars per 1M prompt/output tokens and per 1000 searches, for the estimate on the AI usage screen (migration 00030) |
| `ai_limit_notices` | the owner was told that a limit on the paid requests was reached (§16.2): home, `kind` (`home_day`, `home_month`, `person_day`, `searches_month`) and `period` (the day, or the first day of the month, by the home's local date), so that they are told once; pruned with `ai_usage` (migration 00033) |
| `assistant_requests` | every question to the assistant (§16): the home and who asked (role, language of the answer), the question, the answer, the status and error, provider, model, `prompt_version`, rounds, tokens, duration, the 👍/👎 `feedback`; pruned with the journal (`history_months`) (migration 00014); a person's last answered questions are the assistant's lasting memory (§16.3, index `assistant_requests_actor`, migration 00034) |
| `assistant_steps` | the tool calls of a question in order: round, tool, arguments (`JSONB`), the result the model got, rows, whether rows were left out, error, duration |
| `locations` | city + address (1:1 with user; set in `/settings` → 📍 Home, the wizard does not ask) |
| `home_settings` | whether the home is rented (`rent_enabled`; an own home has no rent, `rent_currency` stays the household currency) and since when (`rent_since`: months due before are never overdue), rent amount (minor units) / currency / due day / remind-days, `utilities_enabled` (the utilities line of the home status), `utilities_day` / `utilities_repeat_days` (the utilities reminder: 0 is off; again every 2, 3, 5 or 7 days), meter day / remind-days, the meters of the home (`meters`, all five by default; empty: no readings; a day/night electricity meter is `electricity_day` and `electricity_night` in place of `electricity`; `meters_since`: when a home without meters got some), notify hour, history retention (`history_months`, 1..24, default 3), the photo readers (`ocr_ollama_*`, `ocr_gemini_*`: switches, address, models, the Gemini key), the assistant (`assistant_enabled`, `assistant_provider` `ollama`/`gemini`, `assistant_model`, empty: the photo reader's model; migration 00015; what a question may bring, §16.3: `assistant_memory` `off`/`short`/`log`, `assistant_links`: it opens the links people send, `assistant_url_context`: Google may fetch a page the bot could not read; migration 00034, with `short`, on and off for the homes there are), speech recognition (§16: `voice_provider` ``/`local`/`ollama`/`gemini`, empty: off; `voice_local_url`, `voice_local_model`, `voice_ollama_model`, `voice_language` ``: the speaker's / `auto` / a language code, `voice_fallback`: Google may take over; migration 00031, which sets `gemini` for the homes whose assistant was on with a Google key), the limits on the requests to the paid models (`ai_limit_home_day`, `ai_limit_home_month`, `ai_limit_person_day`, `ai_limit_searches_month`: 0, the default, is no limit; §16.2, migration 00033) |
| `dialog_states` | persisted FSM session (`state`, `data JSONB`) — the "onboarding params" while the wizard runs |
| `payments` | rent payments and utility bills; `period` = first day of covered month; `created_by` who recorded it |
| `meter_readings` | one row per meter per period; `submitted_at` set on confirmation (`submitted_by` who confirmed); `created_by` who recorded it |
| `photos` | every photo sent to the bot with its downloaded copy, the queue of the background reader (`status`, `retry_at`, `attempts`), the value or the receipt (`receipt JSONB`) read and by whom, whether its card still has to reach the user (`card_pending`), its album (`group_id`, `lead_id`: the photo whose card carries the album's receipt), the reading recorded from it, when its card waiting for a check was last brought back (`nudged_at`, `nudges`, migration 00012), what its sender said it is before sending it (`as_receipt`: the receipt of a utilities payment; `bill_period`: the month chosen for that bill, NULL for none; migration 00032, §6.2) (§6); the copy goes once the photo is recorded, and with the journal after `history_months` |
| `receipt_templates` | the layouts of PDF receipts a home has learned (§6.1, migration 00029): `name` (the issuer), `signature` (the hash of its labels in order, unique per home), `spec` (JSONB: a `pdfreceipt.Template`, data and no code), the `model` that described it, `created_by`, `hits` and `last_used_at` |
| `receipt_services` | the utility of a service named on receipts, per home (§6.1): `service` (the name folded), `category`, `source` (`user`: set on a card; `model`: a model's answer, never over a person's) |
| `reminder_log` | idempotency ledger `(user, kind, period, stage)` for the scheduler |
| `inverters` | host/port/protocol/logger serial, rated power (+ source), thresholds, enabled, `mode` (`auto` / `backup` / `solar`, §4.4), `grid_trace` (the records of the grid, §4.4, migration 00026) |
| `grid_traces` | the records of the grid around its events (§4.4): the inverter, the journal entry of the event, its kind and time, the samples as one JSON array, `done`; pruned with the history (`history_months`) |
| `inverter_alerts` | `(inverter_id, event) → enabled` toggles |
| `inverter_state` | serialized `domain.InverterState` (FSM state + timers) |
| `event_log` | the house event journal (§11): every event, inverter ones included, kept for the owner's `history_months` |
| `inverter_telemetry` | the minute history of an inverter (pruned with the journal, `history_months`): SOC, the powers of the battery, grid, load, sun, generator and of the inverter itself, temperature, grid present, the grid's voltage and frequency (the last sample of the minute, and since migration 00025 `grid_voltage_min_v` / `grid_voltage_max_v`, the extremes of every sample of the minute), the battery's voltage and temperature, the six lifetime energy counters (kWh, NULL where absent or a glitch) |
| `inverter_days` | one row per inverter and day of the home (its local date), kept for good: the energy of the day and the lifetime counters at its end (grid import / export, load, sun, battery charge / discharge), the outages that began that day, the minutes without the grid and the longest outage, the extremes of the grid's voltage and frequency and of the battery's voltage and temperature, `voltage_episodes`: the times the voltage left the norm (migration 00025, §4.4) |
| `outbox` | notifications kept while Telegram is unreachable (chat, text, buttons, time) |
| `bot_outages` | periods without Telegram (`offline`) or without the bot running (`down`, with the last inverter readings before it); `reported` once told |
| `bot_heartbeat` | when the bot was last alive (one row); a gap at start-up is a `down` outage |

The data of a home is stored under its superuser's id (`user_id` of the
data tables is the home). All child tables cascade on user delete, the
members of the home and its invitations too, so `/reset` is a single
`DELETE FROM users WHERE id = $1`. Who recorded something (`created_by`,
`submitted_by`, `photos.sent_by`, `event_log.actor_id`) is kept with
`ON DELETE SET NULL`; members are removed softly, so their name stays.

Money is stored as `BIGINT` minor units (kopecks/cents) — never floats.
Amounts of different currencies are never added together: `Payments.Totals`
returns one aggregate per month **and** currency, the reports are expressed in
the household (rent) currency, and payments in any other currency are summed
separately (`Other`) and listed below the totals.

## 3. Telegram dialogue FSM (`internal/fsm`)

* One `Session{State, Data}` per user, persisted in `dialog_states`.
* `Machine.Dispatch(userID, Event)` runs the handler registered for the
  user's current state under a per-user mutex; the handler returns the next
  state (`StateIdle` ends the dialogue).
* Commands are handled outside the FSM. `/cancel` clears the session and
  `/start` abandons it (and shows the menu); any other command while a
  dialogue is active is answered with "finish or /cancel first" **except**
  during onboarding, where `/cancel` keeps the wizard progress (resumable)
  and commands other than `/start`, `/cancel`, `/reset` and `/language`
  are refused with a reminder of the current step.

### Step 0: the database and the token (`internal/web`, `internal/setup`)

The bot proper needs the database for everything (the people of the home,
the dialogues), and the Telegram token lives in it, so the set-up starts
before it, in the web panel (§15): while the settings file holds no
connection string, the database of docker compose
(`config.DefaultDatabaseURL`) is taken by itself when it answers
(`postgres.Check`, 10 s); otherwise the panel asks for one (it must connect
before it is stored). Then, with no token in the database, the panel asks
for it: Telegram is asked whose bot it is (`getMe`; a token Telegram does
not know is refused, one that cannot be checked for want of Telegram is
stored and refused later if wrong), it is stored sealed in `bot_secrets`
with a sealed copy in the volume (`/data/telegram.token`), and the bot
proper starts: `/start` goes on with `onb_language`, the first visitor
becoming the superuser.

The token is taken once. ⚙️ Settings → 🛠 System → 🛠 For technicians → 🔑
changes it later (the message carrying it is deleted at once, Telegram must
know it); the panel
takes another only while Telegram refuses the one stored (`401` at `getMe`
or polling: `telegram.ErrTokenRefused` ends the run, `web.PhaseTokenRefused`),
or while it cannot be decrypted (the key file replaced). A database without
a token takes the copy (another database chosen) or `TELEGRAM_BOT_TOKEN` of
the environment (an earlier version read it from there: taken over once,
then the line can go).

The Telegram dialogue of `internal/setup` (with the token of the copy)
asks for a connection string while none is stored and a token is known
already, and comes back when a stored database cannot be reached at
start-up (Connect gives up after about a minute, or the migration fails):
then only the owner (`OwnerTelegramID`, noted with their language in the
settings whenever the superuser writes) is told and answered, offered
another connection string or a retry, and the stored one is tried again
every minute by itself; a stranger gets no answer, so a database down never
opens the bot to anybody else.

### Cold-start wizard states

The wizard has four parts, named on top of every question ("Step 2 of 4 ·
Home", `wizardPart`; not in `/rescan`): the language, the home, the meters,
the inverter. The usual answers are buttons (the days 1, 5, 10, 15, 20, 25
and the last of the month, the reminders, the battery levels); a number can
be typed as well. A button answer turns its question into a one-line
receipt. Every question of the home and the meters has a Back
(`onb:back:<state>`, `prevStep`) that keeps the answers; the Back of a
question answered already is only answered.

| State | Input | Next |
|-------|-------|------|
| `onb_language` | callback `onb:lang:<en|uk|ru>` | `onb_rent_currency` |
| `onb_rent_currency` | callback `onb:cur:<UAH|USD|EUR>` (the currency of the payments of the home) | `onb_rent_ask` |
| `onb_rent_ask` | callback `onb:rent:yes` (rented) / `onb:rent:no` (own home, no rent) | `onb_rent_amount` / `onb_meters` |
| `onb_rent_amount` | text (amount > 0; 0 takes the own-home path) | `onb_rent_day` |
| `onb_rent_day` | callback `onb:rday:<day>` (31: the last day) / text 1..31 | `onb_rent_remind` |
| `onb_rent_remind` | callback `onb:rrem:<0|1|3|7>` / text 0..28 | `onb_meters` |
| `onb_meters` | callbacks `onb:mtr:<meter>` (toggles, all on at first), `onb:mtr:done` | `onb_meter_day`; with no meters the settings are saved |
| `onb_meter_day` | callback `onb:mday:<day>` / text 1..31 | `onb_inv_ask` (settings saved and summed up) |
| `onb_inv_ask` | callback `onb:inv:yes` / `onb:inv:no` | `onb_discovery` (the scan starts in a goroutine) / done |
| `onb_discovery` | callback `onb:dev:<idx>` / `onb:dev:none` / `onb:dev:manual` / `onb:dev:rescan` | `onb_inv_serial` (solarman w/o serial) → `onb_inv_power` → `onb_inv_threshold` → `onb_inv_alerts`, or straight to "done" when none |
| `onb_inv_serial` | text logger serial (Solarman) → probe | `onb_inv_power` / `onb_inv_threshold` |
| `onb_inv_manual_host` | text `host[:port]` | `onb_inv_manual_protocol` (Wi-Fi module: Solarman, LAN cable: Modbus) → probe |
| `onb_inv_power` | text watts (skipped when read from registers) | `onb_inv_threshold` |
| `onb_inv_threshold` | callback `onb:thr:<20|30|40|50>` / text 1..99 % | `onb_inv_alerts` |
| `onb_inv_alerts` | callback `onb:alert:done` (every alert kept) / `onb:alert:pick` (the alert groups of the inverter menu, §13: `onb:ag:<group>`) | idle (user marked onboarded, monitor reloaded) |

The wizard is started automatically for any user whose `onboarded` flag is
false (cold start, after `/reset`, or a brand-new user). The city and the
address are no longer asked: a session left at `onb_city` / `onb_address`
by an earlier version goes on at the currency, one that asked for the
currency after the rent goes on where it was. The monitor is
reloaded as soon as an inverter row is created (`afterAdd`) and again when
the flow ends, so polling starts even if the dialogue is abandoned midway.

`/rescan` reuses the `onb_discovery` … `onb_inv_alerts` states with the
session key `flow=rescan`; it ends with a summary instead of marking the
user onboarded. `/reset` runs through `reset_confirm` (inline yes / no);
"yes" deletes the user row (cascade), reloads the monitor, removes the
reply keyboard and starts the wizard again for a freshly registered user.

Other dialogues reuse the same machine: `meter_input_*`, `bill_*`,
`photo_value`, `settings_*` (the rent switched on asks `settings_rent_on_amount`
→ `settings_rent_on_day` → `settings_rent_on_remind` and saves them together),
`settings_inv_*`. A photo sent in a dialogue other than the meter one is
stored like any other (§6) and the dialogue goes on; a card button that
would start a dialogue does not replace one in progress (the value prompt of
a photo gives way, and the meter dialogue it interrupts goes on afterwards;
the wait for the files of a receipt, `bill_receipt`, gives way too). The
photos and the PDF files sent in `bill_receipt` are the receipt it waits
for (§6.2).

## 4. Inverter monitoring

### 4.1 Protocols (`internal/inverter/protocol`)

* **Modbus TCP** (port 502): MBAP header + PDU, FC 0x03 / 0x04.
* **Solarman V5** (port 8899): Modbus RTU frame (with CRC16) wrapped in the
  logger's V5 envelope (`A5 len 10 45 seq serial(4) | frame-type 02 ... | rtu | checksum 15`).
  Requires the logger serial, obtained by UDP discovery
  (`WIFIKIT-214028-READ` → `ip,mac,serial` on port 48899) or typed by the user.

### 4.2 Deye profiles (`internal/inverter/deye`)

Register maps are **data** (`Profile` structs); three ship with the package:
single-phase low-voltage hybrid (SUN-3.6/5/6/8/10/12K-SG0xLP1, AI-W5.1
family), three-phase low-voltage (SUN-5..12K-SG04LP3: plain watts, two PV
strings) and three-phase high-voltage (SUN-xK-SG01HP3: PV and battery power
in 10 W units, up to four PV strings). The driver detects the profile from the
device-type register (a stored model string naming the family, e.g. "SG01HP3",
pins it as well) and reads the rated power from the registers (single-phase
regs 16-17, three-phase regs 20-21, 0.1 W); a value outside the family's
plausible window decodes as 0 and the wizard asks the user. Drivers normalise
sign conventions to `domain.Telemetry` (battery +charging / −discharging, grid
+import / −export).

Besides the powers a sample carries the grid frequency and the six lifetime
energy counters (`Telemetry.Energy`, kWh: grid import and export, load, sun,
battery charge and discharge; `Mapping.Energy`). A 32-bit field may keep its
high word apart from the low one (`Field.HiAddr`): the single-phase total
grid import is regs 78 (low) and 80 (high) around the frequency in 79. The
single-phase active energy (reg 60, regs 63-64) is signed: an inverter
without panels charging from the grid gives out less than it takes, so it
reads negative.

### 4.3 Discovery (`internal/inverter/discovery`)

1. Determine target subnets: the networks of ⚙️ Settings → 🛠 System → 🛠 For
   technicians → 🌐 Networks or the container's own IPv4
   networks (private ranges, capped to /24).
2. UDP broadcast Solarman discovery on 48899 (best effort).
3. Bounded-concurrency TCP connect sweep over every host × the ports to probe.
4. For each open port, try to identify: Modbus TCP read of serial/rated
   power; Solarman read when a logger serial is known.
5. Return `[]domain.DiscoveredDevice`. The Telegram layer runs the scan in a
   goroutine, sends "scanning…" immediately and edits the message when done.

### 4.4 Telemetry FSM (`internal/inverter/monitor`)

One poller goroutine per enabled inverter. Each sample goes through a pure
`Evaluate(prev State, t Telemetry, now, cfg, inverter) (next State, []Event)`:

| Event | Rule |
|-------|------|
| `grid_lost` / `grid_restored` | edge on `GridPresent` |
| `grid_voltage` / `grid_voltage_normal` | the grid's voltage out of `VoltageLow`..`VoltageHigh` (207..253 V, 230 V ± 10 %, EN 50160) on two samples in a row, or once beyond it by `VoltageFar` (12 V), with the grid there and not in its first `VoltageSettle` (30 s, `GridBackAt`) / back within the norm minus `VoltageHysteresis` (3 V) for `VoltageCalm` (2 min). Details: `kind` (`low`, `high`), `voltage_v`, `before_v` (the last one within the norm); the end has `min_v`, `max_v` (of the samples out of the calm band) and `minutes`. An episode opened within `VoltageAlertEvery` (30 min) of the last one told is `quiet`: journaled only, and so is its end. The grid lost ends an episode without a word (`grid_lost` carries `voltage_v`, the voltage just before). Off by default (`EventType.OnByDefault`; the toggle group "Grid voltage"). Only what lasts a sample or more is seen: the bot reads every 10 s, and the inverter's value is an RMS it refreshes about once a second |
| `grid_relay_off` / `grid_relay_on` | the inverter's grid-connected register (Deye reg 194 single-phase, 552 three-phase; `Telemetry.Relay`) goes off while the voltage is still above 100 V: the inverter let go of a grid it found out of its own limits, and the house runs on the battery although `GridPresent` stays (the drivers count the grid by its voltage as well) / goes on again, with `off_s` (seconds since it let go) or `back_s` (since the grid came back: after every outage). Details: `voltage_v`, `frequency_hz`. Off by default (the toggle group "Inverter leaves or takes the grid") |
| `on_battery` | edge: grid absent **and** battery discharging (< −50 W) |
| `battery_low` | SOC < threshold; re-arms above threshold + hysteresis |
| `battery_drain` | grid absent ≥ `DrainWindow` (30 min) and the average battery discharge over that window above `DrainMinWatts` (1000 W) for `DrainSettle` (5 min, `DrainOverSince`), with the house still above the limit over the last 2 minutes; tells the average of the last 5 minutes, the house's pace (told the moment the rolling average crossed, it always read just above 1000 W; with the settle and the last 2 minutes a kettle long switched off no longer warns); projects the time to empty from the SOC fall over the window. Once per discharge, repeated once with fresh figures when SOC < `DrainLowSOC` (50%) whatever the drain is by then (not repeated if the first one already showed it below); both re-arm only with the grid back and SOC ≥ `DrainRearmSOC` (90%) |
| `charging_started` | within a battery cycle only (`InverterState.Cycle`): the battery charges (> +50 W) below 100% after it gave power (< −50 W: the house ran on it, with the grid or without); once per discharge. The inverter topping up a full battery (a few hundred watts at 100% for some minutes, every few hours) is no news |
| `battery_full` | SOC reaches 100% at the end of that charge, with how long it took (`charge_minutes`, from `InverterState.ChargingSince`, set when the charge began; a discharge on the way starts it anew); a full reading ends the cycle silently otherwise (an outage too short to move the SOC, a charge that went by while the inverter was not read) |
| `generator_started` | edge: gen power > 100 W |
| `pv_started` | edge: PV > `PVStartWatts` |
| `solar_found` | an inverter not yet known to have panels produces for `SolarConfirm` (10 min) without a break (`InverterState.SolarFrom`; a minute of sun on a mirror, or a misread, does not count): it has panels, `InverterState.Solar` is set. Not a toggle of its own (`AllEvents`): told in auto mode, which turns to a solar station with it, journaled only otherwise |
| `pv_stopped` | PV ≤ `PVStartWatts` continuously for `PVStopDebounce` after producing |
| `overheat` | temp > `OverheatTempC` continuously ≥ `ProlongedDuration` (2 min); fires once until temp < threshold − hysteresis |
| `full_load` | inverter output ≥ `FullLoadRatio` (90%) × `RatedPowerW` continuously ≥ `ProlongedDuration`; fires once until output < ratio − `FullLoadHysteresisRatio` (80%). Output is the inverter's own conversion power (Deye reg 175), so load the grid passes through in bypass never counts; nominal power from registers or user, never hard-coded |
| `device_changed` | not a toggle of its own (`AllEvents`), told to the owner: a fresh connection (after a failed read, at most every 10 min) reads the device information (`Driver.Info`), and another serial behind the same logger is another inverter. Its model, serial and rated power are taken over (the rated power the owner gave as well), its energy counters start anew at once (`InverterState.Counters` dropped, not an hour of glitches). Without another serial, a serial read for the first time, another model or the rated power of the registers (not the owner's) are taken quietly |
| `offline` / `online` | the inverter marked offline after `OfflineAfterErrors` consecutive read failures (for the status) and not answering for `OfflineAlertAfter` (5 min, since it was last seen: `FailingSince`, `OfflineAlerted`) / the first success after that alert; a shorter drop-out of a logger on a flaky Wi-Fi is not told |

Edge events are suppressed on the first sample after start (`Initialized`).

**The grid's voltage** is also in the status (`inverter.status.grid_voltage`,
and how long and how far it has been out while an episode goes on), in the
`yesterday` part of the digest when the day left the norm ("184–236 V, out
of the norm 2 times", `Scheduler.voltageLine`), and in a report of its own:
⚡ Grid voltage under the status (`inv:volt:<id>`, `telegram/voltage.go`):
the lowest, mean and highest of the last 14 days (`inverter_days`) and the
last 10 episodes from the journal, plain text to forward to whoever sets the
inverter up. The extremes of a history row come from
`InverterState.MinuteVoltageMin/Max`, kept over every sample of the minute.

**The records of the grid** (`trace.go`; `Inverter.GridTrace`, off by
default, ⚙️ Settings → ☀️ Inverters → the inverter → 📈 Grid records around outages): the
poller also reads the inverter lightly (`domain.FastReader`, Deye
`Profile.Fast`: one request of 150..194 single-phase, 586..653
three-phase) every `TraceEvery` (2 s, or 4 × the last round trip) between
the regular reads, skipping one due within 0.5 s, into a ring of the last
`TraceBefore` (2 min); the light samples also feed the minute extremes. A
light read that sees the grid or the inverter's hold of it change makes a
regular read at once, so `grid_lost` comes within seconds. `grid_lost`,
`grid_restored`, `grid_relay_off` (and `grid_relay_on` with no record
running) start a record: the ring is stored at once (`grid_traces`) and the
samples of the next `TraceAfter` (3 min: the inverter takes a returned grid
a minute or more after it comes) are added; then the record is done and its
summary journaled (`grid_trace`, journal-only: the voltage before, at which
the inverter let go, the first after, when it settled within the norm minus
the hysteresis for 30 s, when the inverter took the grid, fault codes;
`SummarizeTrace`). A failed light read never counts towards offline: it
drops the connection (the next regular read dials), waits `TracePause`
(30 s) doubling up to 10 min, and after 5 in a row the light reads stop
until the poller restarts (`grid_trace_paused`, journal-only, a status
line): the records go on from the regular reads. The ⚡ report lists the last
5 records (`inv:volt:tr:<inverter>:<record>`, `telegram/traces.go`): the
summary and the voltage sample by sample within 20 s of the event, every
10 s further out; 📄 CSV sends every sample as a file
(`inv:volt:csv:...`) for whoever sets the inverter up.
State (including the `*Since` timers) is persisted after every sample so a
restart does not reset a running overheat timer.

**How long the battery lasts, as the grid goes** (`capacity.go`). The
`grid_lost` and `on_battery` events carry a forecast (`minutes_left`, the
same `Forecast` clause as `battery_drain`), made before the charge has
fallen and a pace could be measured: the energy one percent of the charge
gave in the discharges of the last 30 days of the history
(`InverterStateRepository.Discharges`: the rows below −50 W, split where
they are more than 5 min apart; per discharge the lifetime discharge
counter of the inverter, or the battery power over time without one; a
discharge of less than 2% does not count, and all of them must add up to
5% before anything is told), times the charge left, over the greater of the
house load and the battery discharge of the sample. Kept 6 h per inverter;
nothing is told for an idle house (< 50 W) or beyond a week. The projection
runs to 0%, like the drain forecast. The same estimate, times a hundred, is
the battery of the technical data of the inverter (`Monitor.BatteryKWh`).

**The load an outage tells.** `grid_lost` and `on_battery` carry the load of
the house (`load_w`), told in the alert. The sample taken while the inverter
switches over to the battery reads 0 W although the house did not stop: the
events then take the load of the sample before (`homeLoad`, from
`InverterState.Last`), and the forecast above reckons with that load too
(the greatest of it, the sample's own load and the battery discharge).

**History and days.** Every `HistoryInterval` (1 min) the last sample becomes
a row of `inverter_telemetry`. Its energy counters are checked first
(`acceptEnergy`, the last accepted readings in `InverterState.Counters`): a
counter only grows, and no faster than 30 kW (or three times the rated
power) could move it since; a reading below or beyond is a glitch and stays
out of the row, and a counter that disagrees for an hour is taken as it is
(a reset device). Every 15 min the poller rolls up the home's yesterday and
today (`RollUpDay`, local midnights of the owner's time zone) into
`inverter_days`: the energy of the day as the growth of the counters since
the end of the previous day to the first reading, then from one reading to
the next (a counter that started anew, another inverter behind the logger,
counts from where it starts: nothing of the day is lost), the counters at
its end, the outages from the
journal (an outage runs from `grid_lost` to the next grid event; one going
on counts until now), the extremes of the grid and the battery (not the
-100 °C a battery reads while its BMS has not answered yet). The days are
kept for good, so the energy, the outages and the battery's wear stay
known after the minute history and the journal are pruned. Each counter
counts on its own: its first and last reading of the day are the first and
last rows that have it, so a counter missing from a row (a glitch kept out)
does not take the others' readings with it.

**Outages one by one.** `GridOutages` lists the outages that began in a
span the way `RollUpDay` counts them (from `grid_lost` to the next grid
event, one going on until now, events stamped in the future left out), so
the list and the days agree: the charge when the grid went and came back
(from the events), whether a `grid_restored` ended it (not: one going on,
or another `grid_lost` after a missed return), and from the minute history
within it the lowest charge and the average and highest load of the house.
Nothing is stored for it: it lives as long as the journal and the history
(`history_months`).

**A wrong clock.** The host cannot tell a wrong wall clock by itself: its
time sync can take the time of a broken time server and jump months or
years ahead, "synchronized", for minutes or hours. The bot learns Telegram's time from the Date header of its answers
(`domain.ServerTime`, filled in by the HTTP transport of the bot; a clock
far enough off makes TLS refuse Telegram's certificate, so no answer, no
time). A poller dates a history row or rolls up a day only with a wall
clock within 2 min of Telegram's time, which then anchors its
`domain.ClockGuard`; while Telegram's time is not known (no internet, when
an outage makes the history matter most) the guard lets the clock date them
unless it jumped since the anchor by more than 2 min, and it never takes a
jump for the time by itself. A stored state's times that lie ahead of now
are forgotten when the poller starts and when the clock is back in line
(`sanitizeState`: the last history row, the timers, the drain window, the
accepted counters), so a state saved while the clock ran ahead does not stop
the history until it catches up. What a wrong clock dated in the future
goes with the pruner (§11).

**Telling.** Every event is stored in
the journal (`event_log`, §11) and told through `domain.Notifier` when its
per-inverter toggle is on, the events that always come together in one
message (`poller.handleEvents`): the grid lost and the battery taking over
in one sample make one line (`inverter.alert.grid_lost_on_battery`), and
the charging that starts within 10 min after the people were told the grid
is back is journaled only (`notified` false): the inverter takes the grid a
minute or so after it returns, and charging the battery that carried the
house is what follows. An outage thus makes three messages: the grid lost,
the grid back (with how long it was gone, `off_minutes`), the battery full.
An alert is one line: what happened, the number that matters, what to do,
"· <name>".

**Who hears what.** Every person of the home chooses their alerts
(`/settings` → 🔔 Alerts and digests for the owner, `/settings` → 🔔 for the others; `me:` callbacks, `users.alerts`): all, the important ones
(`EventType.Important`: the power, the battery running out, overheating,
overload, the inverter not answering) or none, and whether they are
soundless at night (`quiet_night`, 22–8 in the home's zone). Routine news
(charging, a full battery, the sun, the generator, an inverter back) comes
without a sound (`domain.WithQuiet` on the context: `disable_notification`).
The panels found (`solar_found`) are news for the owner only, whose settings
they change. Nobody wanting an alert leaves it not notified.

**Operating mode** (`inverters.mode`, `/settings` → ☀️ Inverters → the inverter → 🔀): what
the inverter is for. A **backup supply** (`backup`) tells everything above.
A **solar station** (`solar`) charges and empties its battery every day, so
its routine is journaled only (`solarRoutine`): the charging, the full
battery, the start and end of solar generation and the battery low while
the grid is there; outages, and the battery low and the drain forecast
during them, are told as ever. **Auto** (the default) is a backup supply
until the inverter produced solar power (`InverterState.Solar`) and a solar
station from then on (`solar_found`, told once with a line that says so).
The alert toggles mark the events a solar station only journals (📓,
`domain.SolarRoutine`) and say so. The inverter's own work mode (selling
first, zero export, time of use) does not tell whether panels are there,
hence the setting.

**A moved inverter.** A device found by `/rescan` (or typed) that has the
logger serial or the inverter serial of an inverter of the home is that
inverter at a new address (a DHCP lease ran out): `AddDiscovered` moves it
(`ErrInverterMoved`, journaled `inverter_moved`) instead of adding a second
one, so its history, days and settings stay.

## 5. Scheduler (`internal/scheduler`)

`robfig/cron` ticks every 15 minutes; `RunOnce` also runs once right after
start-up. For each onboarded user it computes the user's local date/hour and,
once the local hour is **≥** `notify_hour` (not "equals": a bot that was down
at 09:00 still delivers at 11:00, and the start-up pass catches up ticks
missed while it was down), it evaluates:

* **Rent** — for a rented home only (`HomeSettings.TracksRent`: rented, with
  a rent amount), for the previous, current and next period (previous so an unpaid
  rent keeps producing overdue reminders after the month rolled over, next so
  the `before` reminder for a due date on the 1st fires at the end of the
  preceding month): `before` when `today == due − remind_days`, `due` when
  `today == due`, and `overdue:<date>` daily while `today > due` and no rent
  payment exists for the period. A period whose due date lies before the day
  the user registered with the bot (`users.created_at` in the user's zone) is
  not tracked at all, so a tenant who onboards on the 15th is never told that
  the previous month is overdue; `service.Rent` applies the same rule to
  `/pay`. Each message carries "Paid <amount>" (`rent:paid:<YYYY-MM>`),
  "Paid a different amount" (`pay:rent:amount:<YYYY-MM>`) and the
  dismissal (`rent:later:<YYYY-MM>`): "Got it" before the due day, "Remind
  me tomorrow" from then on, its toast saying when the next one comes. Paid,
  the reminder keeps its text with the record appended and an undo
  (`pay:undo:<id>`); the others of the home who record are told.
* **Meters** — for the current and next period, in a home with meters:
  `before` (3 days by default) and `due`, until readings for the period are
  marked submitted. Buttons:
  "Enter readings" (`meter:enter:<YYYY-MM>`) and "Already submitted"
  (`meter:submit:<YYYY-MM>`).
* **Utilities** — in a home with the utilities line and a utilities day
  (`utilities_day`, 0: off), for the previous period (the bill of November
  is paid in December): `due` on the day (the 31st is the last day of a
  shorter month), then `repeat:<date>` every `utilities_repeat_days` days
  (2, 3, 5 or 7; 3 by default) until the end of the month, while no utility
  payment of the period exists and the home did not put the period aside.
  Buttons: "Paid, record it" (`util:paid:<YYYY-MM>`: the bill dialogue with
  the utilities category and the period chosen, source `reminder`),
  "Upload receipt" (`util:receipt:<YYYY-MM>`: the receipts of that payment
  are sent next and read for the period of the reminder, §6.2),
  "Later" (`util:later:<YYYY-MM>`: drops the keyboard, its toast tells in
  how many days it comes again) and "Not this month"
  (`util:skip:<YYYY-MM>`: the `skip` stage in `reminder_log` for the home,
  journaled `utilities_skipped`).

The pass does nothing while the wall clock is not confirmed
(`domain.ClockGuard`, as for the plans): a clock that jumped years ahead
would mark every reminder of the months between as sent.

`reminder_log` guarantees at-most-once delivery per `(user, kind, period, stage)`,
which is what makes the at-or-after rule and the repeated passes safe.

### 5.1 The morning digest (`internal/scheduler/digest.go`, `internal/weather`, `internal/telegram/digest.go`)

Optional and off by default, each person's own: ⚙️ Settings (the owner's
menu or a member's) → 🌅 Morning digest: on or off, the hour (6 to 12, local
to the home) and the parts (`domain.DigestPart`), ticked by default the
first six (`domain.DefaultDigestParts`):

| Part | What it tells |
|------|---------------|
| `weather` | today in the city of the home (its address, `locations.city`): the range of the temperature, the sky, the chance of precipitation, the strongest wind (Open-Meteo, `internal/weather`) |
| `yesterday` | `inverter_days` of yesterday: hours with and without the grid, the outages and the longest; the lowest charge of yesterday's outages (`GridOutages`) |
| `now` | the inverter's state: the grid and since when it is gone, the charge; that it does not answer |
| `today` | for whoever records: the rent due today or overdue (unpaid), the last day of the meter readings (not submitted) |
| `plans` | the plans of the day from 📝 Lists (the home's and the person's own), their time first |
| `shopping` | what is still to buy (up to 15 entries) |
| `tip` | a tip for the day the assistant's model writes from the facts: the rest of the day hour by hour, the plans of the day, yesterday, now; only on a day with a reason for one (below) |
| `holidays` | today's holidays the model names: the country's, international, the city's day; only those it is sure of |
| `events` | public events of the city that day (concerts, fairs, celebrations) the model finds with Google Search (Gemini only) |
| `fun` | a fact or a light joke the model writes |

The scheduler's pass (every 15 minutes) sends it at or after the hour, at
most `digestLate` (3 h) after it, once a day (`reminder_log`, kind `digest`,
the local date as the stage; checked before anything is read, so a digest
sent is never built again). The facts of a home are read once a pass for all
its people, the weather only when somebody wants it or a tip.

**Weather.** Open-Meteo, free and without a key; only the city leaves the
bot, never the address. The geocoding matches names by their beginning, so a
Ukrainian name looked up in Russian finds a village whose name only starts
like it, far away: the city is looked up in
Ukrainian, Russian and English in turn, the first language with a place of
exactly that name wins (the most populous of them), otherwise the most
populous place the first language found. Places are cached for good,
forecasts for an hour; the forecast asks the day (`daily`) and the hours
(`hourly`) in the place's time zone, the wind in m/s.

**The AI parts** (`tip`, `holidays`, `events`, `fun`) need the home's
assistant (§16) switched on: `scheduler.Advisor`, implemented by the bot
(`Bot.Advise`), asks its model without tools, in the person's language, for
labelled lines (`TIP:`, `HOLIDAYS:`, `EVENTS:`, `FUN:`; `-` for nothing
sure). Go decides what is asked, and the model gets the least it needs:

* **The shared parts** (`domain.DigestPart.Shared`: `holidays`, `events`,
  `fun`) speak of the day and the city, never of a person, so they are
  written once for the home and reused. Their facts are two lines
  (`digestFacts.sharedBrief`: the day the digest is about, the city and the
  time zone): no weather, no power, nobody's plans. The answers are kept in
  memory (`digestCache` in `internal/telegram/digest.go`) under the home,
  the day the digest is about, its side (morning or evening), the language,
  the style (calm or lively: the prompt asks for another tone) and the
  provider with its model. A digest takes what is there and asks, in one
  request, only for the parts that are missing; the lock of the entry is
  held meanwhile, so two digests of the same minute make one request. An
  answer of `-` is kept too (nothing that day: nobody asks again); a
  request that failed, or a line the answer lacks, is not, so the next
  digest of the home asks for it once more. Entries leave two days after
  their day; a restart in the middle of a day costs one more request a key.
  The events of a home without a city are not asked for at all.
* **The tip** is the person's own (their plans, the power of the moment),
  and asked only when `tipReasons` (`internal/scheduler/tip.go`) finds
  something worth one in the facts already read: in the hours still ahead
  (all of tomorrow in the evening) a thunderstorm or freezing rain,
  precipitation of 60 % or more (snow or rain), or 40 % or more at the hour
  of a plan with a time; the day's frost (≤ −10 °C), heat (≥ 30 °C) or wind
  (≥ 15 m/s); in the morning no grid power now, or a battery at 30 % or
  under (of an inverter that answers). A plan alone, yesterday's outages
  and what is due are no reason: the digest tells them as they are. With a
  reason the request carries the full facts (`digestFacts.brief`: the hours
  ahead, yesterday, now; the person's plans) ending with "Worth a tip that
  day: …"; without one there is no request and no tip line that day.

So a home of N people with the same language and style makes one request a
day and side for the shared parts instead of N (one Google search instead
of N), and a tip request a person only on the days with a reason. Every
request is logged in `assistant_requests` (question `[digest] holidays,fun`
or `[digest] tip`) and counted in the usage ledger (§16.1) on the person
whose digest made it; a part taken from the cache costs and records
nothing. Without the model, when it fails, or when a limit of the home
stops the request (§16.2), the digest goes without those lines.

**The evening digest** is the same machinery about tomorrow
(`digestKind`: `morningDigest`, offset 0, and `eveningDigest`, offset 1,
each with its switch, hour, parts and reminder kind, `digest` / `evening`):
on or off, the hour (18 to 23, default 21) and the parts of
`domain.EveningParts` (tomorrow's weather, plans and the shopping list by
default, and what is due tomorrow; the tip, the holidays, the events of
the city and the fun to choose), never the power of yesterday or now. Its
`today` part ("📌 Tomorrow:") tells the rent due tomorrow, the utilities due
tomorrow and the last day of the meter readings; the morning one also tells
the rent overdue and the utilities not recorded since their day. The
title names tomorrow, the plans line says "Tomorrow", the weather is
tomorrow's (`weather.Client.Day(city, 1)`: the forecast asks for two days
at once), and the facts for the model start with "The digest is about
TOMORROW, <date>": every AI part is about that day.

**The events of the city** (`events`, in both digests) are the one AI part
that needs the web: `llm.Options.Search` adds Gemini's Google Search tool
(`{"google_search": {}}`) to the shared request that asks for them (once
a home, day and side, as above); the
prompt asks for at most three events found for exactly that date in that
city, with their time and place, or "-". The home server cannot search: its
requests leave the events out, and the settings screen says so.

**The style** (`users.digest_style`, `domain.DigestStyle`; 🎭 Style on both
digest screens, one for both) is `calm` by default: the lines above. A
`lively` digest (`internal/scheduler/lively.go`) adds hand-written lines
from pools in `locales/lively.<lang>.json` (`lively.<pool>_1`, `_2`, ...;
the size is probed with `Translator.Has`): a greeting in place of "Good
morning" / "Good evening" (the date goes on the next line,
`notify.<digest|evening>.day`), a remark on the weather of the day when no
tip was written (storm, ice, snow, rain, frost ≤ −10 °C, heat ≥ 30 °C, wind
≥ 15 m/s, fog or a clear sky, the first that holds), a livelier "power on
all day", a livelier "nothing", and a wish at the end when no joke ends the
digest. The outages, the charge, the rent and the meters keep their plain
lines. `pick` chooses a line by the local date, the person and the pool:
the days go in cycles as long as the pool, each a shuffle of its own, so
every line comes once a cycle and never two days running, and a digest
built again says the same. No model is asked for any of it; when the
person also has AI parts, their requests ask for a warmer tone
("Tone: warm, light and a little playful… every time and number stays
exact").

## 6. Photos (`internal/telegram/photos.go`, `internal/ocr`, `internal/ollama`, `internal/gemini`)

**Stored first.** Every photo is a `photos` row before anything else
happens: the Telegram file id, the user's message and the bot's progress
message (a reply to the photo), the purpose (`auto`: meter or receipt, the
reader tells; `meter`: sent in the meter dialogue, with its meter when the
dialogue asked for one; `document`: a PDF file, §6.1) and the month (the
current one; the dialogue's month in `/meters`). A photo or a file sent
after "Upload receipt" also keeps that it is a receipt and the month of its
bill (§6.2). Images sent as files count
as photos (JPEG, PNG, WebP; other formats are refused with a hint). A meter reading and a receipt
always wait for the user's check.

**Albums.** Photos sent together as one message (a Telegram media group,
`group_id`) share one progress message, which counts them, and are held
(`retry_at`) until the album has been complete for `albumSettle` (3 s).
Then they are read together, as the pages or screenshots of one bill
(`ocr.Request.Images`, one request with every image, the prompt says they
may overlap), unless one of them is known to show a meter; when that yields
a receipt, the photo with the progress message carries it and the others
follow it (`lead_id`: no card of their own, deleted with it, read again
with it). Otherwise (meter photos) every photo is read on its own and gets
its own card. A page that arrives after its album was read (Telegram may
deliver it late) joins the album's card (`lead_id`, nothing read); its reply
carries the button that reads the album again with it (`pho:retry:<lead>`).

**Read in the background.** One worker (`runPhotos`) serves the queue
oldest first, one photo at a time (a local GPU reads one image at a time
anyway): it downloads the photo once and keeps the copy (`image`), then
`ocr.ReadChain` asks the readers of the user in turn, the first usable
answer wins:

1. **Ollama** (`internal/ollama`): `POST {url}/api/generate` with the
   images, the prompt and the JSON schema of the answer (`format`,
   structured outputs), `think: false` (a thinking model such as gemma4
   would otherwise write its thoughts into the JSON). Address and model come
   from the user's settings or default to `http://host.docker.internal:11434`
   (the Docker host) / `qwen2.5vl` (`ollama.DefaultURL` / `DefaultModel`).
2. **Gemini** (`internal/gemini`): `POST
   /v1beta/models/{model}:generateContent` with the image inline and
   `responseMimeType: application/json`, the key in `x-goog-api-key` (never
   in the URL). Default model `gemini-3.5-flash`.

A reader that fails (unreachable, model missing, key refused, quota,
timeout, no usable answer) hands the photo to the next one; the reasons are
kept (`failures`, `reader:reason`) and shown to the owner of the home (the
readers are theirs to set up; a helper is not told about servers). A
download that fails puts the
photo back in the queue (`retry_at`, doubling from 30 s to 30 min); while
Telegram answers otherwise the attempts are counted and after six the card
asks for the value. Photos left in `reading` by a restart are queued again
at start-up, those left by a failed write after 15 minutes. A card that
cannot reach Telegram stays `card_pending` and is delivered once it answers
again. `ocr.Prompt` tells the model what is known: that the photo shows a
meter, which meters the home has, that the images are one album. A photo
that waited longer than `slowCard` (15 s) gets its card as a new reply,
which notifies, and its progress message is deleted; a quicker one has the
progress message edited into the card.

**While it waits** (`photo_wait.go`). A photo sent while others wait says
how many are ahead of it (`Photos.Ahead`: queued or being read, sent
before it, its own album apart), and the worker brings these progress
messages up to date whenever it takes the next photo (`refreshWaiting`,
from the notes kept in memory: after a restart a message keeps its last
count until the card replaces it): the count goes down, then "reading".
When a reader cannot read the photo and the next one takes over
(`ocr.ReadChainNotify`), the progress message says it is read again.

**Not forgotten.** A card left without its check (`review` or `manual`,
untouched for `nudgeAfter`, 3 h, but for less than a week) comes back as a
new reply to the photo, which notifies, with a line saying since when it
waits; the old card is deleted (or, older than Telegram lets a bot delete,
points at the new one). Once a day at most, in the daytime of the home
(from its reminder hour, not at night), three times (`nudges`), never while
its value prompt is open; the idle worker looks every 10 minutes.

**Checked by the user.** The progress message becomes the photo's card,
its buttons carry the photo id (`pho:<action>:<id>[:<arg>]`), so any number
of photos can wait at once:

* **review** (a value was read): meter, month, value with its unit, the
  previous reading and the consumption, warnings (lower than before, the
  month already has a value, a reading not sure). One main button records
  the value ("✅ Yes, save", "✅ Yes, replace" over a value of the month;
  `source ocr`, the photo's file id attached), then "Another number"
  (`photo_value` dialogue, `source manual`) and "Wrong meter", the other
  month and one "Read again": Gemini, for a second opinion, after the home
  server read it (a failed second opinion keeps the first value), every
  reader otherwise; "Don't save" is alone on the last row.
* **manual** (nobody read it, or both readers are off): a tip for the next
  photo (closer, no flash) when nothing was found or it was too large, the
  reasons (the owner), the meter to pick or "Type the number", the month,
  "Read again" when a reader is set up.
* **receipt** (`ocr.go`): the total, its utility, the month (printed on it,
  else the month before the payment), the payment date (one outside 13
  months back .. tomorrow is today, and the card says what was printed:
  `Receipt.PrintedDate`) and, for a bill that lists
  several services, the services: such a card starts with the month, the
  total and the payment date, the services under them, and so does the
  confirmation of the bills saved per service. ✅ saves it as one bill (its payment card
  follows, as after `/pay`), or one bill per service (each with its category
  and the service as the note), ✏️ edits it in the bill dialogue with every
  recognised value a "Keep" button away (the caption of the photo is the
  note), the month can be changed and it can be read again. Bills keep the
  currency of the receipt, unless "💱 It is <home>" (`pho:cur:<id>:<code>`)
  says it is the household one (a note says when it is not, or when the
  printed currency is not one the bot keeps). The photo is claimed before a
  bill is recorded (`Photos.SaveReceipt`), so the card and the dialogue
  cannot both save it, and a save broken off keeps only the services not
  saved yet; the copies of the photos go once it is saved. A bill of the
  same utility, amount and month recorded before is named on the card with
  "🔄 Replace the recorded one" (`pho:rr:<id>:<payment>`): the receipt is
  saved (per service when it lists several), then that bill is deleted
  (`Bills.Replace`, `payment_deleted` with `replaced_by_photo`); the bill
  is looked up again on the press, so a stale button saves nothing. The copy of a
  photo never recorded goes with the journal, after the home's
  `history_months`.

The actions run under the per-user lock and claim the photo first, so a
double tap records once. The confirmation of a reading names the meters of
the home still missing for the month, with a button that enters them; once
none is missing, the summary with the "submitted" button is part of it.

**Typed by hand** (`meters.go`). `/meters` is a checklist of the month: the
deadline, each meter of the home with its reading (who entered it, in a
home of several people) or "not yet", a button per meter, the other month
and Done. A meter's prompt shows the previous reading and the one of the
month when there is one; the value typed comes back as one message, what
was recorded with the checklist (the summary once every meter has a
reading). A value lower than the previous reading is asked about before it
is recorded (`mtr:lowok`, `mtr:retype`), and so is one far above what
the meter uses (`service.Meters.Doubt`: more since the previous reading
than five times its largest month, or than a floor per meter kind, 2000 m³
of gas, 3000 kWh, 100 m³ of water, 30 Gcal, times the months between):
the question offers the reading with its decimal point moved back 1 to 4
places when that fits (`mtr:sugg`). The photo card says the same and
records the suggestion with `pho:okv:<id>:<value>`. Done with meters missing says how
many are in; the submission ("📨 Readings submitted") stops the reminders.
Values are written the way the language writes numbers ("12 345,6" /
"12,345.6"), with the unit of the meter (kWh, m³; none for heating). A
number typed with no dialogue open offers the readings.

**Settings.** `/settings` → 💰 Rent and meters → 🔢 picks the meters of the home (the meter
dialogue, the reminders, the home status and the readers only deal with
those). An electricity meter with two zones (day T1 and night T2, as the
Ukrainian tariffs have them) is switched on there, next to the electricity
on its row (🌗, `set:meters:zones`; the list of the meters names it as one,
"(day/night)"; `HomeSettings.SetTwoZone`): the home then has the meters
`electricity_day` and `electricity_night` (`domain.AllMeterTypes`) instead
of `electricity`, each with its readings, previous values and consumption;
the readings of the one-zone meter before stay in their months, and a zone
has no previous value to compare with until its first month. The readers
are told the zones (`electricity_day` / `electricity_night` by T1/T2,
1.8.1/1.8.2, a sun or a moon on the display); a photo of the electricity
without a zone asks which one. `/settings` → 🤖 AI → 📷 Photos says in words what the two readers are (the home server: photos
stay at home; Google: a free key, photos go to Google), switches them
and checks the readers; the Google key and the address of the home server
are taken in 🤖 AI → 🔑 Keys and servers (`set:prov`; the message with the
key is deleted as soon as it is read, the key is only shown masked). The check (`Reader.Check`: the Ollama model is
pulled, the key is accepted), with what to do about a failure; a reader
switched on and a key entered are checked at once. The address and the
models are in "🛠 For technicians" (`set:ocr:adv`).

### 6.1 PDF receipts (`internal/pdfreceipt`, `internal/telegram/documents.go`)

A PDF sent as a file (`application/pdf`, 10 MB at most) is a bill: a payment
receipt of a bank, one payment per page. It is stored and queued like a
photo (`purpose` `document`, its copy in `image`), whatever dialogue is
open, and ends on the card of a receipt: the pages are the services (the
service as printed, without the payer and the account; its utility; what
was paid, the commission included and shown), the total with the
commissions, the day of the receipt and the month before it. The PDF files
sent together (a media group) are one bill, as the photos of an album are.
The card says when the home has such a bill already (same utility, month
and amount: typed by hand before, or the same file again); this goes for
receipts read from photos too.

**The server does the work, a model as little as can be.** Whatever Go can
parse, compute or format is done in Go; a model costs tokens and is asked
only for what the server cannot know, once, with the smallest input, and
its answer is kept so that the question never comes again. This is the rule
for every use of a model in the bot (the assistant computes in SQL and Go,
§16; the digests send facts, §5.1); here it reads:

1. **The text** is taken out of the file in Go (`pdfreceipt.Text`, the
   library `github.com/ledongthuc/pdf`: pure Go, no OCR, the fonts'
   `ToUnicode` maps give the Cyrillic): the pieces of text of a page, top
   to bottom and left to right. A scan (no text), a damaged or protected
   file, more than 60 pages: the file is not read, and says why.
2. **A layout the home has learned is read in Go** (`pdfreceipt.Template`). A template is
   data, never code: the labels of the layout (the pieces that are the same
   on every receipt of the kind: field captions, headers, the issuer; a
   piece the model names that has no word of letters or carries five digits
   in a row, such as the document's own number or an account, is left out
   by `pdfreceipt.LabelLike`, else no other file would match), in
   the order of the page, and for each field (date, total, amount,
   commission, purpose) the label it belongs to and how many pieces after
   it the value stands. A page has the layout only when the labels it
   carries are exactly those, each once and in that order (`Signature`: a
   hash of the folded labels; a label missing, added or moved is another
   layout), and every page of the file must have it. What is read is then
   checked: a date, a positive amount, a commission not below zero, a total
   that is the amount plus the commission, a purpose, and one day and one
   currency for all the pages. A file that has the layout and fails the
   check is not read by that template (journal `receipt_template_missed`).
   No layout is built in: the bot ships no bank's receipt, every template
   is the home's own (`receipt_templates`), learned at step 4. The examples
   of the code and its tests are invented (a "Testbank"), never a real
   document.
3. **Any other file has to look like a payment receipt**, which Go checks
   before a model is asked or anything is recorded
   (`pdfreceipt.LooksLikeReceipt`): its first page prints a date that
   exists, an amount of money (with its cents or its currency) and a word
   about paying, in Ukrainian, Russian or English (amount, paid, payment,
   receipt, commission and the like; no bank is named). A brochure, a
   contract or a ticket fails and is told so at once ("It does not look
   like a payment receipt…", `pdf:not_receipt`): no model, no bill, the
   copy of the file dropped as for any file that was not read.
4. **An unknown layout is described by a model once** (`learn.go`), when
   the home has a photo reader set up (the readers' models, in their order,
   behind `llm.Chatter`): the model gets the numbered pieces of the first
   page only (never the file, never the other pages) and answers whether
   the page is a receipt of a payment for a home utility or service (gas,
   electricity, water, heating, waste, internet, rent…) and, with numbers,
   which pieces are labels, which label and which piece each field is, and
   the total it read. A page the model calls no such receipt teaches
   nothing: the card says it is not a receipt of a utility payment
   (`pdf:not_utility`) and the journal keeps `receipt_template_discarded`
   with the reason "not a utility payment receipt". Otherwise Go makes the
   template out of the answer and keeps it only when it reads that very
   file right, every page of it, the first to the total the model read
   (`receipt_template_learned`; anything else is thrown away,
   `receipt_template_discarded`, and the file stays unread). Every later
   file of the layout is read at step 2, with no model (`receipt_template_used`, `hits`). An issuer that changes its
   layout has a new signature: the new layout is learned, the old template
   stays until the owner forgets it (`/settings` → 🤖 AI → 📷 Photos → 📄, with the labels
   of each layout; `receipt_template_deleted`).
5. **The utility of a service** is what the home said (the 🏷 button of the
   card sets the category of a service and remembers it,
   `receipt_services`), else what the words of its name say
   (`pdfreceipt.CategoryOf`: the bank's shorthand in capitals, with Latin
   look-alikes among the Cyrillic letters, compared folded). A name nobody
   knows is asked of a model, the name alone, once (the answer is
   remembered, and a person's answer is never replaced); without a model it
   is "other" until somebody corrects it.

Without a reader set up, steps 4 and 5 ask nobody: an unknown layout is not
read ("Record the bill with /pay"), an unknown service is "other". The
first receipt of a bank therefore asks a model once; nothing is read until
a layout has been learned. The
questions to a model are logged with the assistant's (`assistant_requests`,
"[receipt] layout" / "[receipt] services", with their tokens).

**Which sum is which.** The instructions of step 4 name the three sums of a
page: the total is what the payer was charged in all, the commission
included; the amount is the payment itself, without the commission; the
fee is the commission. A page that prints the amount sent and a separate
commission, and no sum of the two, has an amount and a fee and no total (an
amount printed next to a commission is never the total), and what the model
gives as paid is then their sum. The template adds or subtracts
accordingly (`Template.payment`), and it is kept only when it reads the
very sum the model gave as paid: a description that names the amount as
the total while giving their sum as paid, or names it right and leaves the
commission out of what was paid, contradicts itself and is thrown away.
Go cannot tell more than that from the page alone: a model that takes the
amount for the total and is consistent about it would be believed, which
is what the wording of the instructions is there to prevent.

### 6.2 "Upload receipt" (`internal/telegram/receipt_upload.go`)

The person can say what the files are before sending them: "📄 Upload
receipt" on the utilities screen of `/pay` (`pay:receipt`), at the amount step of the
bill dialogue (`pay:upload`) and under the utilities reminder
(`util:receipt:<YYYY-MM>`). The bot asks for the receipt ("PDF files from
the bank or photos, several at once is fine") and waits in `bill_receipt`:
every photo and PDF file sent there is stored as the receipt of a utilities
payment (`photos.as_receipt`), for the month of the reminder or the one
picked at the amount step (`photos.bill_period`; none chosen: the month
before the payment date, as for any receipt). Once a file came the prompt
keeps one button, "That is all" (`pay:done`); before that "Back" leads to
the amount of the bill (to the utilities screen of `/pay` when the button
was pressed there) and Cancel ends it. The wait also ends by itself: a file that comes
more than 30 minutes after the button (after the latest file) is an
ordinary one again. A card button that starts a dialogue (editing the
receipt just read) takes the place of the wait.

Since the bot knows what it was sent, nothing has to guess:

* a PDF file is not checked for looking like a receipt (step 3 of §6.1 is
  left out), and the model that describes an unknown layout gets other
  instructions (`pdfreceipt.LearnSystemKnown`): it is told that the page is
  the receipt of a payment for home utilities and is not asked whether it
  is one. An answer that says it is none is as invalid as any other that
  makes no sense (`Draft.KnownTemplate`; `receipt_template_discarded`, the
  file is not read), never "not a utility receipt". The layout learned is
  the home's like any other: later files of the kind need neither the
  button nor a model;
* a photo is read with `ocr.Request.Receipt`: the reader is told that it is
  a receipt (and nothing about meters), and what it answers is taken as a
  receipt whatever it calls it; an answer with no amount is no answer. A
  photo nobody could read says so and points at `/pay`: it never asks for a
  meter or a value;
* the month chosen wins over the one worked out from the payment date or
  printed on the receipt (`sentAs`).

Everything else is as for any receipt: the files sent together are one
bill, the date checks, the card that waits for a check, the bill recorded
already and 🔄 Replace. The journal entry `photo_read` carries
`as_receipt` for such a photo.

## 7. Constructor contract (what `internal/app` calls)

| Package | Signature |
|---------|-----------|
| `buildinfo` | `Get() Info` (`Release`, `Commit`, `Number`, `Date`, `BuiltBy`, `CommitURL()`; see §14) |
| `config` | `EnvToken() string` (`TELEGRAM_BOT_TOKEN` of an earlier version, "" without one); `Open(path) (*Store, error)`; `Store.Get() Config`; `Store.Update(func(*Config)) error`; `ParseWebAddr(s) (string, error)` |
| `secret` | `Open(path) (*Box, error)` (the key file `secret.key` beside the settings, made when missing); `Box.Seal(name, plain)`, `Box.Unseal(name, sealed)` |
| `web` | `New(*i18n.Translator, *slog.Logger, Hooks{Database, Token}, started time.Time, zone *time.Location) *Panel`; `Set(Phase, live)`; `Listen(addr) error`; `Close()` |
| `setup` | `Run(ctx, token, last int64, Params{Store, Translator, Logger, Check, Failure, Retry}) (last int64, error)` |
| `postgres` | `Connect(ctx, dsn) (*pgxpool.Pool, error)`; `Check(ctx, dsn) error`; `Migrate(ctx, pool) error`; `NewRepositories(pool, WithSecrets(box)) *domain.Repositories`; `NewSecrets(pool) *Secrets` (`bot_secrets`); `SealSecrets(ctx, pool, box) (int, error)` |
| `service` | `NewHome(repos, defaultTZ) *Home`; `NewRent(repos) *Rent`; `NewMeters(repos) *Meters`; `NewBills(repos) *Bills`; `NewReports(repos) *Reports`; `NewInverters(repos, domain.Scanner, domain.DriverFactory) *Inverters`; `NewPhotos(repos, *Meters, *Bills) *Photos`; `NewItems(repos) *Items` |
| `assistant` | `New(repos, BatteryEstimator, *slog.Logger) *Assistant` (the monitor estimates the battery); `SetLists(ListKeeper)`; `SetChanges(*changelog.Book, func() buildinfo.Info)` |
| `changelog` | `Stamp(noted map[int]string, current string) (map[int]string, bool)`; `Load(noted) Book` |
| `update` | `New(repository string) (*Checker, error)` (`ErrNotGitHub` for a repository elsewhere); `Checker.Latest(ctx) (Release, error)`, the `telegram.UpdateChecker` of `Deps.Updates` |
| `weather` | `New() *Client` |
| `devices` | `New(repos, *i18n.Translator, *Broker, Dialer, HomeSource, *slog.Logger) *Hub` (`Dial` is the `Dialer`; a nil broker: none set); `SetDrivers(...Driver)`; `SetNotifier(domain.Notifier)`; `Load(ctx) error`; `Run(ctx) error`. `NewSchedules(repos, *Hub, *i18n.Translator, *domain.ServerTime, *slog.Logger) *Schedules`; `SetPlace(func)`; `SetNotifier`; `Run(ctx) error`. `NewBundled(passwordFile, addrs) *Bundled` |
| `discovery` | `New(Config{Subnets, Ports, Timeout, Concurrency, Logger}) *Scanner` (implements `domain.Scanner`) |
| `driver` | `Open(ctx, *domain.Inverter) (domain.Driver, error)` |
| `monitor` | `New(repos, *i18n.Translator, domain.DriverFactory, domain.MonitorConfig, *slog.Logger) *Monitor`; `SetNotifier(domain.Notifier)`; `SetServerTime(*domain.ServerTime)`; `Run(ctx) error`; `Reload(ctx) error`; `State(inverterID) (*domain.InverterState, bool)`; `Refresh(ctx, inverterID) (*domain.Telemetry, error)`; `FormatStatus(tr, lang, inv, state) string` |
| `ollama` | `New(baseURL, model, timeout) *Client` (an `ocr.Reader`: `Read(ctx, ocr.Request) (*ocr.Extraction, error)`, `Check(ctx) error`) |
| `gemini` | `New(apiKey, model, timeout) *Client` (an `ocr.Reader`) |
| `scheduler` | `New(repos, *i18n.Translator, domain.Notifier, *slog.Logger) *Scheduler`; `SetWeather(Weather)`; `SetAdvisor(Advisor)`; `Run(ctx) error`; `RunOnce(ctx, now time.Time) error` |
| `telegram` | `New(*config.Config, Deps) (*Bot, error)`; `RecordStartup(ctx)`; `Run(ctx) error`; `*Bot` implements `domain.Notifier`. `Deps.Monitor` is satisfied by `*monitor.Monitor`; `Deps.Readers` (`ReaderFactory`: `Ollama(url, model)`, `Gemini(key, model)`) creates the photo readers of a user; `Deps.ServerTime` learns Telegram's time; `Deps.Settings` (`*config.Store`), `Deps.CheckDatabase`, `Deps.SaveToken`, `Deps.Restart` serve ⚙️ Settings → 🛠 System → 🛠 For technicians; `Deps.Assistant`, `Deps.Items`, `Deps.Chats` (`ChatFactory`: the assistant's models) and `Deps.Changes` serve the assistant, the lists and the changelog; `Deps.Updates` (`UpdateChecker`: `*update.Checker`) finds the latest release (ℹ️ About); `Deps.Devices` (`*devices.Hub`), `Deps.WiFi`, `Deps.Schedules` and `Deps.Broker` (`BrokerAdmin`, the bundled broker's admin of `app`) serve 📡 Devices; `Deps.LastUpdate` / `LastUpdate() int64` hand the Telegram offset from run to run |
| `journal` | `Record(ctx, domain.JournalRepository, domain.JournalEntry)`; `NewPruner(domain.JournalRepository, *domain.ServerTime, *slog.Logger) *Pruner`; `Run(ctx) error` |

`main` reads the settings file (`config.Open`, `-settings`,
`/data/settings.json` by default) and calls
`app.Run(ctx, store, config.EnvToken(), *webAddr)` (`-web-addr`). `Run`
opens the key file (`secret.Open`) and the web panel (`web.New`), then
loops: without a database that answers it waits for the panel and, with a
token known, runs `setup.Run` too (§3); without a token it waits for the
panel; then `serve` runs until ctx ends, Telegram refuses the token or the settings change
(`errRestart`, asked for by `Deps.Restart` once the update that changed them
is handled), and around again with the settings as they are then; the
translator and the server time (`domain.ServerTime`) last across the runs,
the last Telegram update handled is passed on. Wiring order in `serve`:
repositories (with the box; the owner noted in the settings) and the
secrets → scanner, driver factory, monitor → services → the server time
for the monitor → lists (`service.NewItems`), `assistant.New` with the
lists and the changelog (`changelog.Stamp`, `Load`) → `weather.New`, the
device hub (`devices.New` with the broker of `bot_secrets`, the Wi-Fi
drivers, `Hub.Load`) → the schedules runner (`devices.NewSchedules`, the
home's place) → Telegram bot (receives the monitor, the services, the
reader and chat factories, the assistant, the changelog, the server time,
the settings, the hub, the schedules and the broker admin,
`newBrokerAdmin`) → `SetNotifier(bot)` of the monitor, the hub and the
schedules → the panel shown running → scheduler (with the bot as notifier,
the weather and the bot as advisor) → `bot.RecordStartup` (before any
worker, see §10) → `errgroup` running `bot.Run` (which also runs the photo
worker), `monitor.Run`, `scheduler.Run`, `hub.Run`, `schedules.Run`, the
journal pruner's `Run` (with the server time) and the wait for a restart;
each returns nil on context cancellation.

## 8. i18n

`internal/i18n/locales/<area>.<lang>.json`, merged per language. Ownership:

| File prefix | Owner |
|-------------|-------|
| `core.*` | shared enums (currencies, categories, meters, event names) |
| `bot.*` | Telegram core: commands, wizard, discovery, settings, status |
| `finance.*` | Telegram finance dialogues: rent, bills, meters, reports, photos |
| `notify.*` | scheduler reminders (also month names / date format reused by the bot) |
| `inverter.*` | monitor alert messages, status output |
| `assistant.*` | the assistant in the chat: its settings screen, thinking, failures, feedback, undo |
| `lists.*` | 📝 Lists: plans, notes, shopping, their cards |
| `lively.*` | the hand-written lines of the lively digest style (§5.1) |
| `voice.*` | voice messages: what was heard, why it could not be; the speech recognition screen (`voice.settings.*`) |
| `devices.*` | 📡 Devices: the list and cards, the broker, the schedules, the conditions, the Wi-Fi devices |
| `web.*` | the web panel (§15) |

`go test ./internal/i18n` fails if any id is missing in any language;
`internal/telegram` additionally checks that every `bot.*` / `finance.*`
id referenced from Go exists and renders without `<no value>`.

## 9. Configuration

The environment holds little the bot needs (see
[`.env.example`](../.env.example): the `POSTGRES_*` there are for the
database container, `HOMEBOT_WEB_PORT` the port of the panel, given to the
bot as `-web-addr` and published by docker compose;
`TELEGRAM_BOT_TOKEN` of an earlier version is taken over into the
database). The bot reads two variables of the bundled MQTT broker (§18):
`MQTT_PORT`, the port devices reach it on with host networking (default
1883), and `MQTT_ADMIN_FILE`, the file with its admin password (default
`/mqtt/password`, the `mqttadmin` volume). Everything else is the bot's own settings file (`config.Store`,
JSON, mode 0600: it holds the database password, written through a
temporary file renamed over it), `/data/settings.json` in the container
(the `botdata` volume; `-settings` elsewhere), with two files beside it:
`secret.key` (32 random bytes, mode 0600, made at the first start: the key
that seals the Telegram token and the Gemini keys of the homes, AES-256-GCM,
`internal/secret`; a value sealed for one use does not open for another)
and `telegram.token` (the sealed copy of the token). A dump of the database
alone gives no secret away; a database restored without the volume needs
the token again (the panel asks) and the Gemini key (`/settings` → 🤖 AI → 🔑 Keys and servers).
Gemini keys an earlier version kept as they were are sealed at start-up
(`postgres.SealSecrets`).

In the table, 🛠 is ⚙️ Settings → 🛠 System → 🛠 For technicians.

| Setting | Default | Set in |
|---------|---------|--------|
| `database_url` | none: the one of docker compose when it answers, else the panel asks (§3) | step 0 (§3); ⚙️ Settings → 🛠 System → 🛠 For technicians → 🗄 |
| `web_disabled`, `web_addr` | on, `:8080` | the box of the token step; 🛠 → 🖥 (§15); the address by hand, or the `-web-addr` flag over it (`host:port`, `:port` or a port) |
| `owner_telegram_id`, `owner_language` | noted by the bot | — (the set-up while the database is down) |
| `ollama_timeout` | `2m` | 🛠 → 📷 |
| `scan_subnets` | empty: the container's own networks | 🛠 → 🌐 |
| `scan_ports` | `502, 8899` | 🛠 → 🔌 |
| `scan_timeout`, `scan_concurrency` | `500ms`, `64` | 🛠 → ⏳, 🧵 |
| `inverter_poll_interval` | `10s` | 🛠 → 🔁 |
| `inverter_prolonged_duration` | `2m` | 🛠 → 🌡 |
| `default_timezone` | `Europe/Kyiv` | 🛠 → 🕐 |
| `log_level` | `info` | 🛠 → 📝 |
| `menu_sent`, `menu_labels` | noted by the bot | — (the main menu sent last: a build whose menu differs sends every active person the new reply keyboard once, naming the new buttons and where the ones it no longer has went; Telegram keeps a keyboard until the bot sends another) |
| `changes_seen`, `change_builds` | noted by the bot | — (the newest changelog entry the people were told about, and the release build each entry first ran in: §14) |
| `update_check_off` | `false` (the bot looks) | ℹ️ About → 🔕 / 🔎 (the superuser; no restart) |
| `update_told_entry` | noted by the bot | — (the newest changelog entry of a newer release the owner was told about: §14) |

A missing file is a bot nobody has set up; a file that does not parse or
holds a wrong value (a duration without a unit, a port out of range, an
unknown zone) stops the bot with the reason instead of a guess. `Update`
validates before it writes. A change in 🛠 For technicians (superuser only, like all of
`/settings`) restarts the bot in place: the dialogue state is saved, the
update is confirmed, the pollers and the photo worker start again. Another
database is tried before it is stored (the message with the string is
deleted at once) and has its own data: the bot starts with what is in it.
The Ollama address and model are settings of the home (📷), defaulting to
the Docker host.

Nothing in the configuration names the owner: the first Telegram user who
writes to the bot becomes its superuser (§13), and `Bot.Run` logs at
startup while the bot has none.

## 10. Delivery while Telegram is unreachable (`internal/telegram/link.go`)

Alerts and reminders reach the user through `Bot.Send` (`domain.Notifier`).

* **Detection.** Telegram is probed with `getMe` every 30 s. A request that
  fails at the network level (DNS, connect, TLS, timeout: a `net.Error` in
  the chain) counts as a failure; an answer of the Bot API, even an error,
  proves Telegram is reachable. Two failures in a row (probes or sends) open
  an `offline` outage dated from the first one; the first successful probe
  ends it.
* **Keeping.** While offline, or while older notifications still wait, `Send`
  stores the notification in `outbox` without trying Telegram and returns
  nil, so the monitor counts the alert as delivered and the scheduler marks
  the reminder sent: it is not lost and not duplicated. A failed send is kept
  the same way. Polling errors are logged at debug level while offline.
* **Downtime.** A heartbeat row is written every minute and on shutdown.
  `RecordStartup`, called before the workers start, treats a heartbeat older
  than 2 minutes as a period the bot did not run (server off, container
  stopped) and stores a `down` outage together with the last persisted sample
  of every enabled inverter, read before the monitor replaces it. An
  `offline` outage left open by the previous run ends where the bot stopped
  when there was such a downtime (the two do not overlap), otherwise it
  continues until the first successful probe. A heartbeat that lies in the
  future (a clock that ran ahead) tells no downtime and is overwritten.
  Kept notifications and untold outages found at start-up are delivered by
  the first flush; with nothing kept, notifications go out at once.
  Everything is in PostgreSQL, so it survives power cuts.
* **Digest.** When Telegram answers and something waits, every onboarded user
  (and any other chat with kept notifications) gets one message: "back
  online", each outage with its period and duration (with the user's last
  inverter readings before a downtime) and the kept notifications with their
  times, without buttons. Kept notifications whose buttons act (reminders)
  follow one by one with their buttons and a "delivered late" line; the
  inverter Status button is dropped. A send that fails for want of a
  connection stops the flush and what was not delivered stays; a chat
  Telegram refuses for good (400, 403) is dropped. "Too many requests" (429)
  is waited out once when Telegram asks for 30 s or less; that and any other
  answer (a 5xx) keep the notification for the next flush, which runs on the
  next probe. Which outages a chat was told is remembered, so a flush cut
  short does not tell them again. An outage under a minute
  (`minToldOutage`) is no news: it stays in the journal and is marked
  reported, but the digest leaves it out (no digest at all when nothing else
  waits), and so does the internet line of `/status`.

## 11. Event journal (`event_log`, `internal/journal`)

Every event the bot observes or causes is recorded in one table, so the
history of the house can be analysed later: how stable the grid was, how
often and how long the connection dropped, when rent was paid. An entry has
an owner (`user_id`, NULL for bot-wide entries), an optional inverter, a
category, a type, the time and a JSONB `details` document. Packages write it
through `journal.Record`, which never fails the action it records (a missing
repository is a no-op, a failure is logged).

| Category | Type | Written by | Details |
|----------|------|------------|---------|
| `inverter` | every `domain.EventType` (`grid_lost`, `grid_restored`, `grid_voltage`, `grid_voltage_normal`, `grid_relay_off`, `grid_relay_on`, `grid_trace`, `grid_trace_paused`, `on_battery`, `battery_low`, `battery_drain`, `charging_started`, `battery_full`, `generator_started`, `full_load`, `pv_started`, `pv_stopped`, `solar_found`, `overheat`, `device_changed`, `offline`, `online`) | monitor (`InverterEventRepository` is backed by the journal) | the event's values; `grid_restored` carries `off_minutes`, how long the grid was gone; `notified` column: whether the alert went out |
| `connectivity` | `telegram_offline` / `telegram_online` | telegram link watcher | `error` / `since`, `minutes` |
| `connectivity` | `bot_down` (at the time the bot stopped) | telegram `RecordStartup` | `until`, `minutes` |
| `reminder` | `reminder_sent` | scheduler | `kind` (`rent`, `meter`, `utility`, `plan`, the digests `digest` / `evening`), `period`, `stage` (a plan's `i<id>:<date>:<HH:MM>`; the utilities' `due`, `repeat:<date>`) |
| `reminder` | `utilities_skipped` | telegram (reminders.go: "Not this month" on the utilities reminder, §5) | `period`, `by` |
| `reminder` | `plan_done`, `plan_snoozed` | service (`Items.Done`, `Items.Snooze`: ✅ and ⏰ on a plan's reminder, or the assistant) | `item_id`, `text`, `day` / `until`, `by` |
| `finance` | `rent_paid`, `bill_added`, `payment_changed`, `payment_deleted`, `meter_reading`, `meters_submitted` | services Rent, Bills, Meters | amounts in minor units, currency, period, meter, value, source (`ocr`: confirmed as read from a photo, `manual`: typed); a payment corrected on its card: `payment_id` and the `from` / `to` of what changed (`period`, `paid_at`, `note`); a payment deleted (an undo, a report): its `kind`, `category`, `amount`, `currency`, `period` |
| `finance` | `receipt_template_learned`, `receipt_template_used`, `receipt_template_discarded`, `receipt_template_missed`, `receipt_template_deleted` | telegram (`documents.go`, `settings_receipts.go`; §6.1) | `photo_id`, `template_id`, `template` (its name), `model`, `labels` (how many), `pages`, `hits`, the `reason` a description was thrown away or a file was not read, `by` who forgot a layout |
| `finance` | `photo_read` (every read of a photo, an album or a PDF file, failed ones included; `reader` `pdf` and `model` the layout for a file the bot read itself), `photo_deleted` | service Photos | `photo_id`, `purpose`, `kind`, `period`, `reader`, `model`, `meter`, `value`, a receipt's `amount`, `currency`, `items` and `photos` (of an album), `failures` (`reader:reason`), `seconds`; `status` of a deleted photo |
| `settings` | `rent_enabled`, `rent_disabled`, `meters_changed` | service Home (`SaveSettings`) | the rent `amount`, `currency`, `day`; the `meters` of the home |
| `device` | `inverter_added`, `inverter_removed`, `inverter_enabled`, `inverter_disabled`, `inverter_moved`, `grid_trace_on`, `grid_trace_off` | service Inverters | name, address, protocol, rated power; `from` / `to` of a moved one; the records of the grid of an inverter switched on or off (§4.4): the inverter alone, no details |
| `device` | `device_added`, `device_removed`, `device_key_renewed`, `device_registered`, `device_online`, `device_offline`, `device_action`, `device_checked`, `device_notified`, `device_rejected` | `devices.Hub` (§18) | `device` (its id) always; a manifest's `name`, `fw` and counts; an action's `action`, `params`, `req` and `ok` / `text` / `ms` or `error`; a check's `req`, `ok` / `text` / `ms` or `error`; a notification's `id`, `text`; a refused message's `kind`, `why` (at most once an hour per device and kind); `schedule` on an action a schedule sent |
| `device` | `device_schedule_added`, `device_schedule_changed`, `device_schedule_removed`, `device_schedule_paused`, `device_schedule_resumed`, `device_schedule_missed`, `device_schedule_skipped` | `devices.Schedules` (§18) | `schedule` (its id), `device`, `action`; when: `kind`, `spec`, `params`, `conditions`; a pause's `why`; a skip's `due`, `condition` and `now` (its value then, "" not known); a miss's `due` and `why` (`bot_down`, `offline`, `broker`, `clock`, `unknown`, or why a command checked a moment before was refused: `not_allowed`, `action_gone`, `params`, `error`) |
| `bot` | `update_available` | telegram (updates.go) | `build` (the newer release), `current`, `entries` (how many new), `url`, `told` (how many people) |
| `bot` | `voice_fallback`, `voice_failed` | telegram (voice.go; §16) | Google took over from a server of the home (allowed by the owner): `from`, `to`, `reason`, `seconds`; a voice message nobody turned into text: `provider`, `model`, `reason` (`unavailable`, `timeout`, `model`, `no_audio`, `no_endpoint`, `no_decoder`, `auth`, `quota`, `invalid`, `failed`), `seconds` |
| `bot` | `ai_limit_reached` | telegram (ai_limits.go; §16.2) | a limit on the requests to the paid models stopped a request for the first time in its day or month, and the owner was told: `limit` (`home_day`, `home_month`, `person_day`, `searches_month`), `value` (the limit), `used`, `feature` (what was asked for); the actor is the person whose request it was |
| `people` | `invite_created`, `invite_revoked`, `member_joined`, `member_role`, `member_blocked`, `member_unblocked`, `member_removed` | service Home (members.go) | `invite_id`, `role` and `expires_at`; the `member_id`, `name`, `role` (`from` / `to`), `again` for a member who came back |

Every entry names who caused it (`actor_id`, from the context of the request:
`domain.WithActor`); 0 is the bot itself (the monitor, the scheduler).

**Rule: every new kind of event must be recorded in the journal** (add a
type constant next to the others in `internal/domain/journal.go`, call
`journal.Record` where the event happens, extend this table and add a test
that checks the entry).

Retention: each user chooses 1..24 months in `/settings` (`history_months`,
default 3). The pruner (`journal.Pruner`, every 6 hours) deletes, as of now,
the user's journal entries, the telemetry samples of their inverters, the
questions to their assistant and the copies of their photos older than that, bot-wide entries and reported
outages older than the longest retention of any user. The days of the
inverters (`inverter_days`, a row a day) are kept for good, and the usage
ledger of the models (`ai_usage`, with `ai_limit_notices`) for 13 months
whatever the home chose (`domain.AIUsageMonths`). The first round
runs 5 minutes after start-up, when the bot has heard from Telegram, and a
round prunes only by a wall clock within 10 min of Telegram's time
(`domain.ServerTime`, §4.4): a clock running ahead would otherwise take the
whole history with it (a guard of the clock against itself takes a wrong
time that lasts for hours for the time). Without Telegram's time the round
waits for the next one. A checked round also deletes what is dated more
than a day after now, journal entries, telemetry samples, the days of the
inverters, outages and the assistant's questions: what a wrong clock dated goes once it is right
(migration 00010 deleted, once, what was stamped more than a day ahead).
Payments and
meter readings are
records, not history, and are never pruned. An entry outlives its inverter
(`inverter_id` becomes NULL); deleting the user (`/reset`) deletes their
entries.

## 12. Home status (`/status`, `internal/telegram/status.go`)

One message with the state of the home for a phone, the time in its title,
refreshed in place by its button (`home:refresh`, which first reads every
enabled inverter through `Monitor.Refresh`; `home:new` sends it as a new
message, from the outage digest):

* **Inverters** first: one `monitor.FormatBrief` block each, its name only in
  a home with several: the power (how long it has been out:
  `OffGridSince`), the battery (how long it lasts at the pace its charge
  fell: `BatteryLeft`, the drain window), the house load, the sun and the
  generator only when they give power, an overheating, a fault; "not
  answering, last seen" instead of stale values; "not followed" for a
  paused one, a note when the refresh read failed. A home with one inverter
  has its details a button away (`inv:status:<id>`).
* **Rent** (a rented home only, `TracksRent`): the previous month while it is
  overdue, otherwise the current month whether paid or not (unlike
  `Rent.Upcoming`, which moves on to the next unpaid month for `/pay`), the
  next one when the current month fell due before the user registered:
  paid / due in N days / due today / N days overdue.
* **Utilities** (unless switched off in `/settings`): what the utility
  payments for the previous month add up to (utilities are paid for the
  month behind; per currency), or "nothing recorded yet".
* **Meter readings** (for whoever records; skipped for a home without
  meters): the period of `Meters.Upcoming` (the previous month while
  overdue, otherwise the current one; a month whose day lies before the user
  registered is not tracked): submitted / due / overdue.
* **Internet**: the last Telegram outage of the past 30 days from the
  journal, when there was one.

Rent and money are for those who see the money (`permRecord`).

The detailed card of one inverter (`monitor.FormatStatus`) stays behind the
Status button of the alerts (`inv:status:<id>`) and in the inverter menu.

**Recording a payment.** `/pay` asks what was paid: the rent of the
upcoming month (a rented home), the utilities (`pay:util`) or another
payment (`pay:bill:other`). The utilities are a screen of their own, with
"⬅️ Back" to the first one: "📄 Upload receipt" (`pay:receipt`; the amount
step of a bill has it too, `pay:upload`: the bill is then read from the
bank's receipt and not typed, §6.2), all the utilities as one sum
(`pay:total`, category `utilities`) and a button per utility (`pay:bill:<category>`). A bill needs its amount
only (a currency may be typed with it: "20$", "50 €", "100 грн"): it is
recorded at once, paid today, for the month before the current one and in
the household currency unless the amount step picks the month (`pay:per:`)
or the currency (`pay:cur:`); the answered prompt loses its buttons. A bill
like one recorded already (the utility, month and amount) is asked about
first (`bill_duplicate`). The card of the payment corrects the rest: another
month (`pay:fix:month:<id>`, three a page), another date (`pay:fix:date:<id>`:
today, yesterday, the day before, the four days before them by their dates
(`pay:day:<id>:<n>`), or typed, "5.10" this year or the last),
a note (`pay:fix:note:<id>`), the undo (`pay:undo:<id>`) and another payment
(`pay:new`). A date corrected into another month than the bill's asks
whether the bill is for it (`pay:mon:<id>:<YYYY-MM>`). `Bills.Change`
stores a correction (`Payments.Update`: period, date and note) and
journals it. A rent recorded tells the others who record. The receipts keep
their step-by-step dialogue (`bill_date`, `bill_period`, `bill_note`); its
date step offers the same days (`pay:date:today`, `pay:date:ago:<n>`).

**Reports.** The menu names the current and the previous month
(`report:m:<YYYY-MM>`) and offers 3, 6 and 12 months (`report:3|6|12`). A
month lists its rent (or that it is not paid yet, while the month runs, or
not recorded) and its bills under their sum, each payment with its date,
note and, in a home of several people, who recorded it; then the total and
the sums in other currencies. The running month is marked, and without
bills it says that they are paid in the month after. ◀️ / ▶️ walk the months
(not past the current one). A range lists its months (each a button), the
total, the monthly average of the complete months (the running one aside)
and what the money went on.

**Correcting the records.** The month report (`/current_month`, the months
of the reports menu) offers whoever records to delete a payment of the
month entered by mistake ("🗑 Delete a record"), a bill or a rent payment (the
month is due again): the list of them (`report:del:<YYYY-MM>`), the question
(`report:delp:<id>:<YYYY-MM>`, the way back first), the deletion
(`report:delok:...`, journaled with what it was), the month again
(`report:m:<YYYY-MM>`). The
rent switched off and on again within a day (`rentToggleGrace`, read from
the journal) keeps `rent_since`: a month already due stays due, it is a
mistake put right, not a new rent.

## 13. People of the home (`internal/service/members.go`, `internal/telegram/users.go`, `access.go`)

**Who gets in.** The bot is private and serves one home. Every update goes
through `Home.Admit`: a member of the home is let in as they are (their chat
and Telegram names refreshed); the first visitor of a bot without a
superuser becomes it (the startup log says while there is none); a newcomer
with an invitation link (`/start <token>`) joins with its role; anybody
else, and a blocked or removed member, is refused with an English message
that the bot is private (a link that does not work says so). Admissions of
newcomers run one at a time and look the visitor up again, so two quick
updates of one person (a double tap on the link, the first user's quick
second message) see each other's outcome. `/reset` deletes the home and
makes the same account its superuser again in one step, so nobody can claim
the bot in between.

A dialogue state needs the role of its dialogue (`statePerm`: the finance
dialogues record, the settings, the inverter steps and the reset
configure): a member whose role changed while a dialogue ran loses it at the
next step. Photos of a sender who no longer records for the home are
handed over to the superuser (their cards would wait in a chat whose
buttons are refused), and the notifications kept while Telegram was
unreachable are delivered only to the active people of a home, the
reminders only to those who still record.

**Roles** (`domain.Role`; people see them as owner / helper / viewer):

| Role | Can | Cannot |
|------|-----|--------|
| `superuser` | everything: the settings, the inverters, the devices and their broker, `/users`, `/reset` | — (one, the first user; no role leads to it) |
| `admin` | see the money (`/pay`, reports, rent and utilities in the status), record payments, meter readings, photos and receipts, get the rent, utilities and meter reminders; use the device actions the owner allows helpers, and schedule them | change the settings, the inverters, the devices or the people |
| `observer` | read the home status without the money, get the inverter alerts, see the devices and their schedules | see money, record anything, send photos, use a device action |

Every role keeps 📝 Lists (§17), asks the assistant while it is on (§16)
and has its own alerts, digests and update news; the digest's rent and
meter line goes only to whoever records.

`access.go` checks every command (`commandPerms`), every callback prefix
(the `perm` of its registration) and every photo; the main menu, `/help` and
the chat's command list show only what the role may use, and the status
hides the money and the settings buttons accordingly. The menu of a chat
without one of its own is `/start` only: a stranger can do nothing else,
and a member who is blocked or removed loses the chat's menu and gets that
one. The "/" menu of a member lists the commands people use
(`publishedCommands`: `/status`, `/lists`, `/pay`, `/meters`, `/report`,
`/devices` where the bot has the devices, `/settings`, `/help`, `/cancel`;
`/start`, `/bills`, `/current_month`, `/users`, `/language`, `/rescan`,
`/reset`, `/about`, `/changes` are menu buttons and still answer when
typed), `/start`, `/language` and `/cancel` while the set-up runs.

**The menu** (`keyboards.go`) is the sections of the bot, not its actions:
🏠 Home, 📝 Lists · 💸 Bills, ⚙️ Settings · ❓ Help (a viewer has no
Bills). The labels the menu had before (Record payment, Readings, Reports,
People, in every language) stay in `legacyMenuLabels`, so a keyboard
Telegram still shows works until `menu_refresh.go` sends the new one, with
a line about where those buttons went. What a section holds is on its
screen: 🏠 Home (`status.go`) has 🔄 Refresh, ⚡ Power (`home:power`: the
inverter card with a Back to the home, `home:inv:<id>`; a home with several
inverters asks which one) and 📡 Devices (always for the owner where the
bot has the devices; `dev:list`, whose list goes back with `home:menu`);
💸 Bills (`hub.go`, `/bills`, `bills:`) says what is due and opens
`pay:menu`, `mtr:start:<period>`, `pay:receipt` and `report:menu`, and the
first screens of /pay and /report go back to it. The rules of the buttons:
a screen opened inside a section replaces the message and ends with
◀️ Back to its parent; a jump to another section (the people from the
settings, `usr:open`) is a new message; the first screen of a section ends
with ✖️ Close. With the assistant on, the hint in the input field says that
a question may just be asked.

Navigation (`nav.go`): ❓ Help explains the
sections of the role (`helpScreen`, with About and the language), text the
bot does not understand gets `bot.fallback` with the menu (a number:
`bot.fallback_number`), a command or menu button in the middle of a
dialogue answers `bot.dialog_active` with `dlg:go:<command>`, which drops
the dialogue and runs the command. `/reset` asks twice, the safe button
first. A stranger's refusal is in their Telegram language.

**Invitations.** `/users` (the 👥 button of the owner's `/settings`,
`usr:open`) → ➕ → the role → how long the link works (1 hour,
1 day, 7 days) → `https://t.me/<bot>?start=<token>`: 24 random bytes,
only their SHA-256 is stored (`invites`). `Invites.Redeem` marks a token
used in one statement, so a link lets one person in; an unused one can be
withdrawn. The newcomer gets the language of their Telegram client (when the
bot speaks it), the home's time zone and the main menu of their role; the
superuser is told.

**Changing members.** The card of a member changes the role (admin ↔
observer), blocks / lets in again and removes; the member is told in their
language and loses a dialogue they may no longer have. A removed member's
row stays (`removed_at`): what they recorded keeps their name ("no longer in
the home" in the reports), and a new invitation brings them back on the same
row. `/reset` deletes the people of the home with it: its question names
them, and afterwards the active ones are told and every one loses the
chat's menu.

**Whose data, who did it.** A call carries the `actor` (the person: their
dialogue, chat, language, role) and the `home` (the superuser whose data it
is: its id keys every query, its time zone dates periods). `domain.WithActor`
puts the actor in the request context; the services stamp `created_by`
(payments, readings), `submitted_by`, `photos.sent_by` and the journal's
`actor_id` from it. A photo's card goes to the sender's chat, in their
language. The scheduler sends a home's reminders to the superuser and the
active administrators (each in their language, with a reminder ledger of
their own); the monitor sends the inverter alerts to everybody active of the
home who wants them (§4.4, "Who hears what").

**Settings.** `/settings` is the owner's tree (`settings.go`), each button
showing what it is set to. The first screen is what is the person's own
(🔔 Alerts and digests, `me:menu`: the alerts, the morning and evening
digests (§5.1) and the update news (§14); the language) and the areas of
the home, each a screen with a Back to the first one:
💰 Rent and meters (`set:money`: the rent, the meters, the hour of the
reminders, the utilities line and, while it is on, 🧾 the utilities
reminder, `set:util`: the day of the month or off, and again every 2, 3, 5
or 7 days; §5); ☀️ Inverters (`set:inv`); 🤖 AI (`set:ai`: 🔑 Keys and
servers, `set:prov`, the Google key and the address of the home server
that the photos, the assistant, the voice and the digests share; 🤖
Assistant (§16), photo recognition with the learned PDF layouts (§6.1),
🎙 Speech recognition (§16), 📊 AI usage with its 🚦 Limits (§16.1,
§16.2)); 👥 People (`usr:open`, a new message); 📍 Home (`set:home`: the
address, the time zone, the history); 🛠 System (`set:sys`: About, What's
new, the look for new versions, `set:upd`, 🛠 For technicians, the reset).
Buttons of older messages still work: `set:more` opens the first screen,
`set:ocr:key` and `set:ocr:url` ask for the key and the address, `upd:on`
and `upd:off` switch the look for new versions. A change typed comes back
to the screen it was opened from; the time zone of the home is the people's too. A member's
`/settings` is their own: their alerts, the morning and evening digests,
the update news and the language (`me:`).

**The inverter menu.** What it is for, the battery threshold, the alerts and
the name; its technical data (the model, the address, the rated power, the
overheat threshold, pausing, deleting: asked with the pause offered
instead) a button away (`inv:tech:<id>`). The alerts come in groups that
switch together (`inv:ag:<id>:<group>`: the power, the battery, charging,
the sun, overheating and overload, the inverter answering, the generator),
each toggle one screen further (`inv:alertsall:<id>`).

## 14. Builds and releases (`internal/buildinfo`, `.github/workflows/ci.yml`)

The release pipeline stamps the build into `internal/buildinfo` with
`-ldflags -X`: the commit, the build number (the CI run), the date and who
started it (the GitHub user of the push), and the repository for the commit
link. `buildinfo.Get` gives them to `/about` (and the ℹ️ About button of the help and of 🛠 System) and
`homebot -version`; without a build number it is no release, and what is
missing comes from Go's own VCS information of the checkout (the revision,
its time, uncommitted changes) or reads "unknown". The Dockerfile takes the
same stamps as build arguments (`BUILD_*`) and cross-compiles in a build
stage on the builder's platform (`TARGETOS` / `TARGETARCH`), so a
multi-platform image never runs Go under emulation.

CI runs `test` (lint, the race detector, the PostgreSQL tests, the release
compose file rendered) and `e2e` for every push and pull request; a push to
`main` that passed both runs `release`: the static binaries for linux/386,
amd64 and arm64 (the bare files), the image of all three pushed as one to
`ghcr.io/octanium91/home-bot-go` (`build-N`, `latest`), the docker compose
zip (one `docker-compose.yml` for every platform, with the image in place of
the build, `scripts/release/compose.py`, `.env.example`, `docs/INSTALL.md`
and the optional `docker-compose.voice.yml`, the speech server of §16:
Docker pulls the variant of the machine), `SHA256SUMS`, and the GitHub
release `build-N` at the commit. The images stay on ghcr.io (the package is
public), so the compose file of a release keeps pulling.

**The changelog** (`internal/changelog`, `internal/telegram/changes.go`)
tells the people what each build brought. The entries are written by hand
in `internal/changelog/changelog.json`, newest first, each with its id, its
day and its points in every language of the bot (the package test checks
the ids, the days and that every language has as many points as English).
A build number is known only once CI made the release, after the commit
that adds the entry, so a new entry is written without one:
`changelog.Stamp` notes the number of the first release build that starts
with it, kept with the settings of the bot (`config.Config.ChangeBuilds`);
the older entries carry theirs in the file (`"-"`: the first versions,
before the builds were numbered). `/changes` and ℹ️ About → 📜 What's new
page through it, four entries a page. A release build that starts with
entries newer than the last told (`config.Config.ChangesSeen`) sends every
person of the home who did not turn it off (`users.news_off`: ⚙️ Settings →
🆕 Update news, for the owner under 🔔 Alerts and digests, or 🔕 under the message) what they brought, once; the
first build with the changelog tells only its own entry, a local or test
build tells nothing, and a send that fails for want of a connection leaves
the news to the next start. The assistant's `about_bot` tool (§16) reads
the same book: the build that runs and the entries in the language of the
question.

**New releases** (`internal/update`, `internal/telegram/updates.go`) are
looked for by default; the superuser can turn it off in ℹ️ About (🔕 Stop
looking for new versions; `config.Config.UpdateCheckOff`, no restart). Only
a release build looks: a local one has no number to compare. Two minutes
after a start, then once a day, and at once when turned back on, the bot asks
`api.github.com` for the latest release of the repository the build came
from (`buildinfo.Repository`, stamped by CI; a fork looks at its own) and
reads the `changelog.json` of that tag from `raw.githubusercontent.com`:
nothing about the home goes with either. A release with a higher number
whose changelog has entries newer than this build's (and than
`config.Config.UpdateToldEntry`) is told to the superuser once, those
entries in their language, with links to the release and to the Update
section of `docs/INSTALL.md`, and journaled (`bot` / `update_available`).
A newer release without such entries (documents only) is not told; ℹ️ About
names any newer build to everybody, and to the superuser when the bot last
looked and what it found. A send that fails for want of a connection leaves
it to the next look.

**Writing an entry.** A change people notice gets one: the next id, the
day, one to three short points in English, Ukrainian and Russian, no build
(the bot notes it). Updates under the hood (Go, the libraries, the
images) get one too, in a line or two, so the people see what changed;
only the inner work of a change already told does not.

## 15. Web panel (`internal/web`)

A small web server of the bot (`-web-addr`, else `web_addr`, `:8080`;
docker compose passes `HOMEBOT_WEB_PORT` as the flag and publishes that
port, so one variable holds with `network_mode: host` too) for the home
network only: a request from an address
that is not loopback, private (RFC 1918, `fc00::/7`) or link-local gets
403, a form sent from another site as well (`Origin`). It lives across
the runs of the bot (`app.runner`): the listener comes and goes with
`web_disabled`, the phase (`web.Phase`) follows the bot.

* **Set-up** (§3): the database (only while none is stored: a stored one
  that does not answer is the owner's to change, in Telegram, or anybody on
  the network could point the bot at a database of their own), the token
  (once, or while Telegram refuses the one stored), with a box that
  switches the panel off after saving. The panel opens for these steps even
  when switched off: the bot cannot work without them.
* **Status**, the page (reloads every 15 s) and `GET /api/status` (JSON):
  the phase, the build, since when it runs, Telegram (connected, or since
  when not: the link watcher, §10), the database, the inverters followed
  and answering, the photos waiting. Nothing personal: no names, amounts,
  readings or chat ids. It is how to tell whether the bot works while
  there is no internet.
* **API**: `GET|POST /api/token?token=…[&web=off]`, the token step for a
  script (200 with the username of the bot, 400 not a token, 422 unknown to
  Telegram, 409 a token is set already). The query holds the token: the
  server logs no requests.

Pages in the language of the browser (`Accept-Language`, `?lang=`),
catalogue `web.*`. No JavaScript; a Content-Security-Policy without
scripts, `no-store`.

## 16. Assistant (`internal/assistant`, `internal/llm`)

The people of a home ask about it in their own words ("how much power did
we have yesterday?", "compare last week with the week before"), and a
language model answers from the home's data. It is optional; the model is
the local Ollama or Gemini, both behind `llm.Chatter` (`Chat`: the
conversation, the tools, the reply with its tool calls and token counts).

**Numbers come from code.** The model never sees raw rows to count: it
calls tools, and every tool computes in SQL and Go and answers with a
Markdown table whose summary lines carry the totals, averages and extremes
of the whole range, and say when rows were left out ("Shown 15 of 47
rows"); the rows of the days, weeks and months are named "yesterday", "last
week", "the week before last", "last month" where they are, so the model
need not match dates: given a week of the raw journal, a small local model
miscounted the outages; with the tools it got the numbers right. The tools:

| Tool | What it answers from |
|------|----------------------|
| `home_now` | the inverters' states: grid and since when, charge, powers, temperatures |
| `energy_days` | `inverter_days` by day, ISO week, month or in total: hours with and without the grid, outages, kWh of the house, the grid, the battery (and the sun with panels), the grid's voltage (lowest, mean of the day means, highest, times out of the norm) |
| `outages` | `GridOutages` (§4): each outage with its charge and load and the grid's voltage of the minute before it and of the first minute after the return, the summary over all |
| `grid_voltage` | `VoltageBuckets` over `inverter_telemetry` (the minute extremes of §4.4, the last sample in older rows): by time (a step of 1 to 1440 minutes picked to stay within 60 rows, the runs without grid or data merged, the outages of a range up to two days noted), by day, or by hour of the day; optional local hours of every day (through midnight), a moment as ±5 minutes; minutes below 207 V and above 253 V |
| `battery` | the usable energy learnt from the discharges (`Monitor.BatteryKWh`) and the hours it lasts at the load now, the average of 7 days, the average during the outages of 14 days and a given load |
| `journal` | `event_log`, by category and type, most recent first |
| `payments` | the payments for the months asked or paid in them (a bill is paid the month after) |
| `meter_readings` | the readings by month with the consumption |
| `about_bot` | the build that runs and the changelog (§14), in the language of the question; prompt version 6 |
| `read_link` | a web page the person sent, by its number in the list of the prompt: its title and main text, read by the bot (§16.3); offered only when the question has links and the owner lets the assistant open them; prompt version 7 |

The money tools (`payments`, `meter_readings`) are offered only to the roles
that see the money; the journal hides the finance entries from them and the
people entries from all but the owner. A wrong argument (a date not
`YYYY-MM-DD`) goes back to the model as an error line it can act on.

**One question** (`Assistant.Ask`): the system prompt (who it is, now and
the dates of yesterday, the weeks and the months, what the home has, the
rules: every number from a tool, no counting, "light" means the grid, say so
and end with `[[NO_DATA]]` when the data does not answer), the question, then
up to five rounds; the last one asks for an answer with what it has. At most
four calls a round, a tool's answer cut at 9,000 characters, four minutes
in all. The language of the answer is decided by the code from the letters
and a few words of the question (Russian, Ukrainian, English; the person's
language when unclear): small models ignore "answer in the language of the
question". The `Result` keeps everything the question took (each call with
its arguments, result, rows and time; the rounds, the tokens, the status
`ok` / `no_data` / `no_answer` / `timeout` / `error`) and `PromptVersion`,
which every change to the prompt or the tools bumps.

**Size.** A question takes about 3,500 to 4,500 tokens over two rounds
(the prompt with the tools is about 1,600), which fits a local model with
an 8k context (Ollama's `OLLAMA_CONTEXT_LENGTH`): the assistant sends no
`num_ctx`, since another size than the photo reader's makes Ollama reload
the model. On an integrated GPU an answer takes from seconds to tens of
seconds.

**Gemini.** The free tier of the Gemini API allows a handful of requests a
minute and a limited number a day (the settings screen says "a few
questions a day"), and a question takes two or three; Google's
models are also busy at times (503 "high demand"). A request to the model
that gets a 429 is sent again after the wait the API names
(`google.rpc.RetryInfo`, `llm.RetryAfter`, up to 45 s), one that gets a 503
after 2 and 5 s; two retries at most, within the question's time, counted
in `Result.Retries`. Gemini 3 thinks at length by default (`high`): the
assistant asks for `thinkingLevel: low` (`llm.Options.Thinking`), the
tools having done the reasoning.

**The log.** Every question is written to `assistant_requests` with its calls
in `assistant_steps` (`Assistant.Ask`, after the answer, also after a
failure or a timeout, in a context of its own), so how the answers go can be
studied: which questions end without data (a tool or a column missing),
which chains of calls repeat (a tool to add), which arguments the model gets
wrong (a description to fix), which answers people mark 👎 and which are slow.
Each row carries `prompt_version`, to compare before and after a change. The
person's 👍/👎 is `Assistant.Feedback` (`SetFeedback`, only on a question of
their home); `Stats` sums a home's questions for the settings screen and
`List` gives them back with their steps (the replay and the export). The
questions go with the journal after `history_months`.

**In the chat** (`internal/telegram/assistant.go`). The owner switches the
assistant on in /settings → 🤖 AI → 🤖 Assistant and picks the home server
(the Ollama address of 🔑 Keys and servers) or Google (the key given there), and
a model (empty: the photo reader's); the screen warns that with Google the
data a question needs goes to Google, checks the model with one short
request, and sums up the last 30 days of the log. Then any text the bot
does not understand from anybody in the home is a question (`fallback`),
except a number, which still offers the meter readings, and text under
three letters. "⏳ Thinking…" comes at once; the question runs in the
background (`Bot.asking`, waited for when the bot stops) while the chat
shows "typing…", one at a time (`askTurn`: a second one says it is next),
and with the home server it holds `Bot.gpu`, which the photo reader holds
too, one model at a time on one graphics chip. The answer replaces the
placeholder in Telegram HTML (`assistantHTML`: tables become an aligned
monospace block, `**bold**` and `` `code` `` their tags, lists bullets;
HTML Telegram refuses goes plain), with 👍 / 👎 (`ask:fb:<id>:<1|-1>`, the
log's feedback) and, while the assistant remembers the conversation,
🆕 New topic (§16.3). A failure says why in a line: the time ran out, the
model cannot be reached, Google's quota is used up, Google refuses the key
(to the owner). A person asks at most 30 questions an hour. ❓ Help adds a
line about asking while the assistant is on.

**Voice messages** (`internal/telegram/voice.go`, `internal/stt`,
`gemini.Client.Transcribe`). A voice message (Telegram's OGG/Opus, up to
90 s) becomes text before it is routed (`route`), so whatever takes text
takes a voice too: a question, the value a dialogue waits for, a command.
It does not depend on the assistant: only the question path needs it on.
Who listens is a setting of the home (`domain.VoiceSettings`, off by
default; ⚙️ → 🤖 AI → 🎙 Speech recognition, `settings_voice.go`,
`set:stt`); all three are an `llm.Transcriber`:

| Provider | Client | What goes out |
|---|---|---|
| `local`, a speech server of the home | `stt.Local`: multipart `POST {url}/v1/audio/transcriptions` (whisper.cpp server with `--inference-path` and `--convert`, speaches; an address with a path of its own is kept) | the OGG as it is, `language`, `prompt`, `temperature` 0, `response_format` `json`, `model` when one is named |
| `ollama`, an audio model of the home's Ollama (at the photo reader's address) | `stt.Ollama`: the same path of Ollama's OpenAI-style API, which takes WAV only | the voice decoded to 16 kHz mono WAV (`stt.Decoder`), `model`, `language`, `prompt` |
| `gemini` | `gemini.Client.Transcribe`, with the photo reader's key (the assistant's model when it is Google's) | the audio inline and a prompt that names the languages |

The bot does what it can itself and the model gets the least: for a server
of the home the language is a code (the hint of the settings: the
speaker's language by default, since a Whisper model that detects the
language picks one for every 30 s and mixes Ukrainian with Russian; `auto`
sends none), the `prompt` is a vocabulary built in Go (`voiceVocabulary`,
`stt.Prompt`: the lists, the meters of the home, the newest shopping
entries, at most 400 characters), and what such models make up on silence
("Thanks for watching", "Субтитры сделал …", `[BLANK_AUDIO]`) is dropped in
Go (`stt.Clean`). Google gets no vocabulary and the languages in words
(theirs first, then Ukrainian or Russian): without them a short message
came back in another language (a Russian phrase heard as Polish).

A server of the home hears one message at a time (`Bot.voiceTurn`; Ollama
also holds `Bot.gpu`, like a photo read) within two minutes, Google within
one. Ollama's WAV comes from `stt.ExecDecoder`: `opusdec` (opus-tools, in
the image, about 1.2 MB) or an `ffmpeg` of the machine, run with the voice
on stdin; the header a decoder leaves unfinished in a pipe is written anew
and stereo is mixed down (`normalizeWAV`). A build without either answers
`stt.ErrNoDecoder` and says so. Refusals are typed: `stt.ErrNoAudio` (400,
the model does not take sound), `stt.ErrNoEndpoint` (404 of the path: an
Ollama from before the API, a wrong address), `ocr.ErrModelNotFound` (not
pulled), `ocr.ErrUnavailable` (5xx, no connection), a deadline.

When the provider fails, Google takes over only if the owner allowed it
(`voice_fallback`, off by default: no tokens are spent silently), which is
journaled (`voice_fallback`); a message nobody turned into text is too
(`voice_failed`), and whoever sets the home up reads why in the chat. 🔎
Check sends `stt.TestClip`, a second of a tone made in Go (no recording of
a voice is kept with the bot), and tells how long the answer took; for
Ollama it first asks `/api/show` whether the model has the `audio`
capability (not pulled: `ollama pull …`; no sound: a model that has it is
named). The bot quotes what it heard ("🎤 «…»") as a reply to the voice,
then goes on with those words; every transcription, failed ones included,
goes to the usage ledger and to the assistant's log (`[voice] N s`) under
its provider and model, and counts against the person's questions an hour.
The optional whisper.cpp service is `docker-compose.voice.yml`
(`docs/INSTALL.md`).

**What a question may bring** is §16.3: the earlier turns of the person's
conversation, the message they reply to or forwarded, and the links they
sent.

### 16.1 AI usage (`internal/aiusage`, `internal/telegram/settings_ai.go`)

Every request to a model is added to `ai_usage` where it is sent, by
`aiusage.Record` (detached, logged on failure, never failing the caller):
the photo readers through `readWith` (each reader asked, from
`ocr.Result.Calls`; Gemini reports `usageMetadata`, Ollama its eval counts),
the assistant once per question (`rounds + retries` requests), the digest's
AI parts (on the person whose digest made the request: the shared parts
are asked once a home and day, §5.1; a request with Google Search on counts
one search, though Gemini may run several queries in it), voice messages (under the
provider that heard them: `local`, `ollama` or `gemini`) and the PDF
layout and service questions. The day is the home's local date. Ollama and
the local speech server run on the home's own machine: they are counted
(with the tokens they report, none for whisper.cpp) but never priced
(`aiusage.Billed`).

⚙️ Settings → 🤖 AI → 📊 AI usage (`set:aiu`) shows today and this month:
totals, by feature, the five people who used the most and the models. The
owner may type a price for a billed model (`set:aiu:p:<n>`, "input output
[search]", 0 forgets it, stored in `ai_prices`); the screen then shows an
estimate in dollars, labelled as one: free quotas and discounts are not
known to the bot.

### 16.2 AI limits (`internal/telegram/ai_limits.go`, `domain.AILimits`)

The owner may cap what the home asks of the paid models: 🚦 Limits on the
AI usage screen (`set:aiu:l`, a limit typed after `set:aiu:l:<kind>`, 0
takes it off) sets the requests of the home a day (`home_day`) and a month
(`home_month`), of one person a day (`person_day`) and the requests with
Google Search a month (`searches_month`). They are kept in `home_settings`
and are 0, no limit, until set; the usage screen shows each limit that is
set next to what is used of it ("Home, today: 37 / 100"; for one person,
whoever asked the most today).

* **What is counted: requests**, as the ledger counts them (a question to
  the assistant is one per round, failed requests too). A request is a
  number everybody understands, and the same one the screen shows; tokens
  differ a hundredfold between a voice message and a photo, and nobody
  knows how many a question takes before it is asked. Dollars are an
  estimate from prices the owner may not have set.
* **Only the paid providers.** Ollama and the local speech server
  (`domain.AILocalProviders`) cost nothing: their requests count against
  no limit and are never stopped (the ledger of §16.1 still shows them).
* **The check is in Go, before the model is asked** (`aiBlocked`,
  `aiSearchBlocked`): one sum over `ai_usage` for the home's local day and
  month (`AIUsageRepository.Used`), and none at all for a home without
  limits. The month's limit is looked at first, then the day's, then the
  person's (the home's own requests, actor 0, have no person). The check
  comes before the request, so requests at the same moment, or the rounds
  of one question, may pass a limit by a few. A ledger that cannot be read
  stops nothing.
* **A stopped feature degrades, it does not break.** The assistant answers
  that the limit of today or of the month is reached and when it starts
  anew, and so does a voice message Google would have heard (a server of
  the home that failed keeps its own explanation, with the limit under it:
  Google does not take over). `Advise` asks about the limits only when a
  request is needed: the digest keeps the shared lines of the day already
  written (§5.1) and the parts the bot writes itself, and gets no new AI
  line; once the searches of the month are used the events of the city
  are not asked for, the other parts are. `readWith` leaves out a reader
  that is stopped: the reader of the home's server reads the photo, and
  when nobody did the card says that the limit is reached (failure
  `gemini:limit_<kind>`, told to whoever sent the photo, not only to the
  owner) and the value is typed as ever. A PDF layout nobody knows is not
  described by a stopped model, nor are its services named: the card says
  so and points to `/pay`.
* **The owner is told once.** The first request a limit stops in its day
  or month sends the owner one message, with a button to the limits
  (`ai_limit_notices` keeps what was told; its insert is the test of
  "first"), and the journal keeps it (`ai_limit_reached`). The checks of a
  provider in the settings (the assistant's and the speech recognition's
  "check") are the owner's own and are not limited nor counted.

### 16.3 The context of a question (`internal/assistant/context.go`, `internal/telegram/assistant_talk.go`, `internal/linkread`)

A question used to be one message of text. It may now bring three things,
each bounded and each added to the prompt only when it is there (a bare
question costs what it did):

* **The message it is about.** `parseUpdate` keeps the message a message
  replies to (`reply_to_message`: the part the person picked, `quote`, else
  its text or caption; a reply to a message of another chat has the quote
  and the link of its preview), whether the message was forwarded
  (`forward_origin`) and the links of both (the `url` and `text_link`
  entities, in UTF-16 units; without entities, as in a voice message put
  into words, the addresses written out). The assistant gets it as
  `Request.Quoted`, at most 1,500 characters, in front of the question
  between `<<<` and `>>>` (fences inside it are replaced), named as "the
  message the person replies to", "your earlier answer" (a reply to the
  bot: a follow-up that needs no memory) or "a message the person
  forwarded". The model may summarise, explain or translate it, or put it
  on the lists; it is told that it is data.
* **The memory**, the owner's choice (`assistant_memory`, 🤖 Assistant →
  🧠 Memory): `off`, every question alone; `short` (the default), the last
  4 turns of the last 20 minutes, kept in the bot's memory (`Bot.talks`)
  and gone with a restart; `log`, the last 6 answered questions of the last
  12 hours, read from `assistant_requests`
  (`AssistantLogRepository.Recent`), which outlives a restart. The turns go
  as real user and model messages before the question (a question cut at
  300 characters, an answer at 700): about 100 to 250 tokens a turn, sent
  again with every round. That is why it is a setting: with Google it is
  tokens, and a small local model with an 8k context answers worse after a
  long conversation. 🆕 New topic under an answer (`ask:new:<id>`) forgets
  the turns, the links and the forwarded message, and nothing older is read
  from the log either (the moment is kept in memory: after a restart the
  log's window applies again).
* **The links.** The last 5 links a person sent stay for an hour
  (`Bot.talks`). The prompt lists them by number as host and path, without
  the query ("1. example.com/a (in this message)"), the ones of the
  question first, then the ones of the message it replies to, then the
  earlier ones; `read_link` takes the number, never an address, so neither
  the model nor a page can send the bot anywhere.

**Whose it is.** All of it is keyed by the person (`users.id`): a member
never gets another's turns, links or forwarded message, in memory or from
the log (`Recent` filters by `actor_id`). The log keeps the question as
before, without what came with it; a page is logged as its address and the
size of its text (`Step.Logged`), never its text.

**Not a question yet.** A message that is only a link, or one forwarded
from another chat, used to go to the model as a question and cost a
request. Now the bot keeps it and answers itself: "🔗 Link saved. What
should I do with it?" with 📝 Summarise (`ask:sum:<link>`, `ask:sumf`); a
forwarded message waits 20 minutes for the next question and goes with it
once. An address that is not a public one (the home's network, a device)
is refused in a line, without a model.

**Still about the home.** The scope does not widen to general questions.
The one exception is what the person themselves handed over: a message or
a page they sent, replied to or forwarded. The figures of the home still
come from the tools only.

**Reading a page** (`internal/linkread`, `assistant_links`, on by default
when the assistant is: the page is one the person sent and asked about).
The bot fetches the page itself, in Go, for any provider: `GET` with a
generic `User-Agent`, no cookies, 10 s for the page with its redirects, at
most 2 MB of body, `text/html`, `application/xhtml+xml` or `text/plain`
only (a PDF, a picture, a video are refused), the charset of the header or
the `<meta>` (`golang.org/x/net/html/charset`). `extract` takes the title,
the description and the visible text of `<article>` / `<main>` when they
hold the page, else of the body, without `script`, `style`, `noscript`,
`nav`, `header`, `footer`, `aside`, forms and hidden elements, a block a
line; the model gets at most 8,000 characters (4,000 for a model of the
home server, whose context is small), fenced like a quoted message. A
question reads two pages at most. Reading a page is not a request to a
model and is not counted in the usage ledger.

**A page is not trusted.** Its text may say anything, so: it is fenced and
the prompt calls it data; the home's figures never come from it; and once
a page was read, the tools that change the lists (`add_plan`,
`add_shopping`, `update_item`, `mark_bought`, `delete_item`) are taken out
of the offer for the rest of the question and refused if called (a change
asked before the page, in the same message, is done). A page cannot make
the bot open another address (links are numbers) nor write anywhere.

**A page drawn by JavaScript** has no text without a browser. `extract`
tells so (`Page.NeedsJS`): fewer than 200 characters of text on a page with
scripts or an empty application root (`#root`, `#app`, `#__next`,
`#__nuxt`), or fewer than 600 with a "please enable JavaScript" notice
(visible or in `<noscript>`). The model is told the page could not be read
(with its title and description, which the head still has) and not to
guess; the bot adds the reason itself under the answer ("⚠️ example.com:
the page builds its content with JavaScript…"), as it does for a refused
address, a file, a site that refuses or does not answer. No headless
browser is shipped.

**Google may fetch it instead** (`assistant_url_context`, off by default,
only with the Google provider). When the bot could not read a page at a
public address (JavaScript, a PDF, a site that refuses the bot),
`read_link` asks Google's model once, in a request of its own with
Gemini's URL context tool (`llm.Options.URLContext`,
`tools: [{"url_context": {}}]`) and without the tools or the data of the
home, to fetch the page and return its text; a reply whose
`urlContextMetadata` is missing or names a page that was not a success
(`URL_RETRIEVAL_STATUS_SUCCESS`) is a failure (`Reply.URLFailed`). The text
is a page like any other (fenced, the lists withheld). It is one more
request to the model (`Result.Extra`, counted in the ledger and so in the
limits of §16.2) and the page counts as input tokens. An address the bot
refused as not public is never handed to Google.

**The home's network is out of reach** (SSRF). The bot runs on the home's
server, usually on the host's network, next to the inverter, the MQTT
broker and the Wi-Fi devices, and a link is text anybody can type or
forward. `linkread` therefore opens public addresses only, and checks them
where it cannot be fooled:

* `Check` before anything is resolved: `http` / `https` only, the scheme's
  own port (80, 443), no name or password in the address, a name with a
  dot that is not `localhost`, `.local`, `.lan`, `.internal`, `.home.arpa`
  and the like, no number passed off as a name (`2130706433`, `0x7f.1`), or
  a public IP.
* `Allowed` for every address: not loopback, private (10/8, 172.16/12,
  192.168/16), carrier-grade NAT (100.64/10), link-local (169.254/16,
  fe80::/10), unique local (fc00::/7), multicast, unspecified, broadcast
  and reserved, documentation ranges, NAT64, 6to4, Teredo; an IPv4 address
  wrapped in IPv6 (`::ffff:a.b.c.d`) is judged as IPv4, the IPv4-compatible
  form refused; an address with a zone refused.
* The name is resolved by the reader itself and **every** address it has
  must pass; the connection then goes to that address, and
  `net.Dialer.Control` checks the address really dialled once more, so a
  DNS answer that changes between the check and the connection (rebinding)
  fails too.
* No proxy of the environment; at most 3 redirects, each checked the same
  way before it is followed.

The tests cover the literal private addresses in every form, names that
resolve into the home, redirects to it, the IPv6 forms, a body larger than
the limit, other content types and the JavaScript shells
(`internal/linkread/linkread_test.go`).

## 17. Lists (`internal/service/items.go`, `internal/telegram/lists.go`)

📝 Lists (`/lists`, a button of the main menu of every role) are the home's
plans and notes and its shopping list (`home_items`). An item is the home's
(👥, the default: everybody of the home sees and changes it) or one person's
own (👤, only they see it): "➕ For everybody" or "➕ Just for me" when it is
added, "👥 / 👤" on its card later.

**Plans and notes.** The text of a plan may carry its day and time:
`service.ParseWhen` takes a date (`20.12`, `31.12`, `01.03.2027`; one that
has passed this year is next year's), a time (`18:00`, `9.15`), today,
tomorrow, the day after, a weekday (its next one, today when it is today's)
in Russian, Ukrainian and English, with the prepositions before them ("в",
"у", "о", "on", "at"), and keeps the rest as the text ("Лікар у середу о
15:30" → "Лікар", Wednesday 15:30). A time alone is today's, tomorrow's once
it has passed. Without a day it is a note. The list shows the plans from
today on by day and time, then the notes; a card changes the text (a date
in the new text moves the plan), the day ("-" makes it a note), whose it
is, or deletes it, with "↩️ Bring it back" for an hour (`undoBox`, kept in
memory).

**Reminders.** A plan with a time can remind (🔔 on its card, `remind`):
the scheduler checks every minute (`scheduler/plans.go`, apart from the
15-minute pass) and sends "🔔 19:00 · Neighbours' plants", its steps (📝, one per
line) and, for a repeating plan with a last day, how many days are left
("🏁 Today is the last day" on it), to the plan's owner, or to whoever
added a plan of the home. Buttons: ✅ Done (`plan:done:<id>:<date>`, that
day: no more reminders then), ⏰ +30 min / +1 h (`plan:snooze:<id>:<min>`,
`snooze_until`) and ✏️ Change (the card, `lst:p:<id>`). A plan repeats
(🔁 on the card: once, every day, on weekdays, at weekends; the assistant
also any weekdays) from its day up to `until_date` (📅 Until when,
inclusive) and pauses (⏸ Not tomorrow, `skip_from..skip_until`); the list
shows it once, "🔁 every day 19:00 until 30.12", the digests on each of its
days. The reminder log keeps one message per plan, day and time due
(`reminder_log`, kind `plan`, stage `i<id>:<date>:<HH:MM>`), so one put off
or moved is told again; a reminder late by more than 3 h (the bot was
down) is skipped. The reminders wait while the wall clock does not agree
with Telegram's (`domain.ServerTime`, `ClockGuard`, as the schedules of the
devices): a clock run ahead would tell the days ahead at once. Nothing
ends a plan by time: its last day is read, not written.

**Shopping.** Several entries at once (commas, lines, "- " markers), each a
button: tapped, it is ticked (✅) and stays until "🧹 Remove the bought";
the ticked ones go anyway a week later (the pruner).

**In the digests.** Both digests (§5.1) tell the plans and what is still
to buy (`plans`, `shopping`, ticked by default in both; a person's own
items only to them): the morning one the plans of the day, the evening
one tomorrow's (`domain.EveningParts`); the tip sees the plans.

**By text and by voice.** The assistant reads and changes the lists
(`assistant.ListKeeper`, `service.Items`, `SetLists`; prompt version 6):
`list_items` (with the ids, the repeat, the last day, the reminder, the
steps and today's state), `add_plan` (the text, the date `YYYY-MM-DD` and
the time `HH:MM` the model works out from the dates of the prompt; the
steps `notes`, `repeat` or `days`, `until`, `remind`: "remind me every
evening until 30 December to water the neighbours' plants: water, air the
rooms, send a photo" is one personal plan from today, daily at 19:00 (the evening's
default, said in the answer), until 30.12, with three steps),
`add_shopping`, `update_item` (the text, the day, no day; a time alone
keeps the day; the same fields of a plan, `no_until`, a pause
`skip_from`/`skip_until`, `resume`, `done_today`), `mark_bought`,
`delete_item`; for the whole family unless the person says it is just for
them, only what was asked. Every change is kept in `Result.Changes` (the
item before and after), and the answer gets "↩️ Undo" (`ask:undo:<token>`,
`changesBox`, an hour), which takes them back, the last first: an added
item is deleted, a deleted one restored, a changed one put back. With a
voice message this is the voice control of the lists: "add milk, bread
and cheese, and guests on Saturday at 18:00" makes three entries and the
plan, "the milk is bought, move the guests to Sunday at 17:00" finds the
items and changes them.

## 18. Devices (`internal/devices`, `internal/telegram/devices.go`)

Two kinds of devices share the hub: those of the bot's own MQTT protocol
(below) and stock Wi-Fi devices of their maker's protocol (§18.1).

The channel to the devices of the home (an ESP, a Raspberry Pi) over MQTT;
the protocol is [DEVICES.md](DEVICES.md). The bot knows nothing of what a
device does: it keeps what the device says it is (the manifest), shows its
states, sends the actions it offers and passes its notifications on.

**Hub.** `devices.Hub` holds the devices in memory (loaded from `devices` at
start, every change written through `DeviceRepository`) and one connection to
the broker (`devices.Dial`, Eclipse Paho: QoS 1, a clean session, it
reconnects by itself; the bot's last will is `offline` on
`homebot/bot/status`). It subscribes to `homebot/dev/+/+`; a message is
taken only from a device that was added, with a good signature (HMAC-SHA256
of the topic and the body with the device's key), and within the size
limits. A manifest is validated whole (`ParseManifest`) or refused. Without
a broker the hub only waits; the broker is set in the bot (sealed in
`bot_secrets`, the bot restarts with it).

**The bundled broker.** The compose file's `mqtt` service (Mosquitto with
its dynamic security plugin) runs always and lets nobody in at first. At
its first start it makes its `admin` password and copies it into the
`mqttadmin` volume for the bot (uid 10001, `/mqtt/password`). The owner
turns the devices on in the bot (`app.brokerAdmin`, `devices.Bundled`): the
bot connects as the admin (to `mqtt:1883`, else `127.0.0.1:MQTT_PORT` with
host networking), sends `$CONTROL/dynamic-security/v1` commands — the roles
`homebot-bot` (`homebot/#`) and `homebot-device` (a device's own topics by
`%u`), the user `homebot` with a new password, the devices' users enabled —
stores `mqtt://homebot:…` as the broker and `mqtt_bundled`, and restarts.
Adding a device makes its user (the id) with a random password, shown with
its key; a new key gives a new password; removing it deletes the user.
Switching off disables the bot's and the devices' users. Making a thing
that is there or dropping one that is not counts as done, so every step can
be repeated. Without the volume (the bare binary) only a broker of the
owner's can be set.

**Actions.** `Hub.Act` checks that the action exists, that the person may
use it (the owner always, a helper when the action is in `helpers`, a
viewer never), the params against the manifest (`CheckParams`), and that
the device is online. It signs the command (`exp` 30 s), publishes it
without retain, and waits 10 s for the result with the same `req`; it never
repeats it. Every press is journaled.

**Health check.** `Hub.Check` (🩺 Check, the owner and helpers) sends the
reserved action `_ping` (manifest ids cannot start with `_`) the same way,
also to a device thought offline or not registered, and returns the time
the answer took; any answer counts. A device's own `ping` gets a signed
`pong` with how the bot sees it (registered, online, the time of its last
state, the last message refused within the hour and why), at most one
every 5 s per device; the bot ignores its own `pong` coming back.

**Notifications** go through `domain.Notifier` to the people of the home by
their alert level (`info`: all; `important`: also those who want only the
important ones; quiet nights make `info` silent), at most 6 a minute per
device, with a button to the device.

**State of the home.** Every 30 s the hub builds the state of the home
(`app.homeState`: the inverters of the first home as the monitor knows
them, the weather of its city today and tomorrow, asked hourly) and
publishes it, retained, when it changed or 5 minutes passed.

**In Telegram.** `/devices` (also 📡 Devices on 🏠 Home: always for the
owner, for the others once the home has devices, with a line in /status): the list (🟢 online, ⚪ offline, ⏳ not registered yet), a card
per device with its states and the actions the person may use. The params
are asked one by one (`pendingBox`, 10 minutes): buttons for `bool`, `enum`
and a `number` of at most 12 values, typed otherwise (`stDevParam`). The
owner adds a device (`stDevAdd`: the id; the key is shown once), gives it a
new key, removes it, ticks the actions helpers may use, turns the devices
on and off with the bundled broker (`dev:on`, `dev:boffy`), or sets a
broker of their own (`stDevBroker`: the message with the password is
deleted at once).

**Schedules.** `devices.Schedules` keeps the schedules (`device_schedules`,
at most 30 a home) and runs them: every 15 s it takes the latest occurrence
of each enabled one (`DeviceSchedule.Due`, in the home's time zone; one
before the schedule was last saved is skipped). The kinds: times on
weekdays, an interval in a window of the day, days of the month (the last
too), the sunrise or the sunset ± an offset (`domain.SunTimes`, the NOAA
approximation, at the home's city by `weather.Place`, cached an hour; a sun
schedule cannot be saved without the city), once; `Due` and `Next` look
62 days around. Nothing runs until
Telegram's time confirmed the wall clock (`domain.ServerTime`, then a
`ClockGuard` while it is unknown): a host that comes up offline with a
wrong clock holds them, and a save is dated with Telegram's time. A home
whose time zone cannot be read is skipped for the pass, never run in UTC;
a person who cannot be read pauses nothing. An occurrence within its grace (5 min, 2 for a
`confirm` action) is checked like a press — the author is still in the home
and may use the action, the action and its params still fit (else the
schedule is paused, `paused_why`) — and waits while the broker or the
device is offline. Its conditions are checked then (the grid and the
battery from `Hub.HomeNow`, a state of the device from its last report; a
value not known fails): one that does not hold claims the run `skipped`,
journals `device_schedule_skipped` and tells the author quietly. Else it
is claimed in `device_schedule_runs` (a unique
row: one send at most, also across restarts) and sent by `Hub.Act` with the
author as the actor; the result is recorded and reported (an outcome that
cannot be stored is retried every pass). Past the grace it is recorded as
missed, never sent. A run found `started` at start is reported as unknown.
The runner pauses or ends a schedule with a conditional update
(`Stop`): one saved meanwhile is left as it was saved. Reports go to the author (every run, or only the
failures: `report`) and the failures, misses and pauses to the owner by
their alert level; a success is quiet, a failure too in a quiet night. A
once schedule ends `done` after its occurrence. Whoever changes or resumes
a schedule runs it from then on; the owner may keep any, a helper those of
the actions they may use, a viewer only sees them. In Telegram: ⏰ Schedules
on a device's card and, with the count, on 📡 Devices for the whole home
(`internal/telegram/schedules.go`, `sch:`): the action and its params as
for a press, then the kind and its days (presets and a toggle per
weekday), interval step or sun and offset, the times typed (`stSchTime`,
`schedule_draft.go`: a time is a word like `7:30` or `07.10`, never a date;
`08:00-20:00` for an interval; days of the month and `last` with the times;
for once a day before the time via `service.ParseWhen`), and the conditions
offered from what is known (the grid and the battery when the home state
has them, the yes/no and choice states of the device). Changing a
schedule whose values the device no longer takes asks them again.

### 18.1 Wi-Fi devices (`internal/devices/driver.go`, `wifihub.go`, `internal/devices/wifi`)

Stock Wi-Fi devices (Tuya, Xiaomi, Shelly, Tasmota, Yeelight, Sonoff DIY;
Matter only found) are kept by the same hub, so their states, actions,
schedules, helpers and journal work like an MQTT device's; the user guide
is [WIFI_DEVICES.md](WIFI_DEVICES.md).

**Drivers.** `devices.Driver` is one brand: `Discover` (finds its devices
in a scan, from its own broadcasts and the scan's shared mDNS browse and
port-80 sweep, `devices.ScanEnv`), `Probe` (recognises one at an address),
`Read` (connects with the secret and returns a manifest and the state) and
`Act` (one action, never repeated). Every call stands alone: the driver
connects, does it and lets go, so the device stays free for its app. The
drivers are `internal/devices/wifi/{tuya,miio,shelly,tasmota,yeelight,sonoff,matter}`
(standard library only); `internal/devices/wifi` is their vocabulary of
states and actions with titles in English, Ukrainian and Russian;
`internal/devices/wifi/scan` runs every driver's `Discover` at once over the
private networks of the host's real interfaces (Docker, VPN and other
virtual interfaces left out) and merges what they found.

**In the hub.** A Wi-Fi device is a `devices` row with `kind` = its brand,
`config` = `devices.Config` (address, protocol version, model, the Tuya data
points of devices.json, the cached MIoT spec) and `key` = its secret (a Tuya
local key, a Xiaomi token, a password; sealed). `AddWiFi` reads the device
with the secret before it stores anything; `runPolls` reads each device
every 30 s (2 min after three misses or a refused key), stores a changed
manifest, state and config, and journals online / offline and a refused key
(`device_rejected`). `Act` and `Check` of a Wi-Fi device go through its
driver instead of the broker. `Seen` takes a scan's addresses: a device the
router moved is read at its new address.

**In the chat** (`internal/telegram/wifidevices.go`, `wf:` callbacks, owner
only): ➕ Add offers the search, tinytuya's devices.json (a file: the
`EventDocument` input), an address with its brand, or an MQTT device. A
secret typed is deleted from the chat at once and checked with the device.
