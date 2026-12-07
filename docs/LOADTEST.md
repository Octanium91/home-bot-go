# Load test: 20 inverters, 30 MQTT devices, 450 Wi-Fi devices

> **Status: draft of the method.** Nothing here has been run yet. Sections 1
> to 8 are the design; section 9 (results) and section 10 (fixes) are
> placeholders to fill after the first run. Everything said about the bot's
> behaviour under load in section 3 is a **prediction from reading the
> code**, not a measurement.

The test runs on one Windows machine against synthetic devices. The deployed
bot is not touched, nothing goes to the real Telegram API, and the load-test
stack has its own database, broker, settings directory and ports.

Contents: 1 goal and scope · 2 what the bot supports at this scale ·
3 predicted bottlenecks · 4 architecture · 5 simulators · 6 how devices get
into the bot · 7 scenario · 8 measurements and pass/fail · 9 results ·
10 fixes · 11 code layout · 12 open decisions.

## 1. Goal and scope

Find where the bot breaks, lags or loses something when one home has far
more equipment than the bot was built for:

| Class | Count | Protocol |
|---|---|---|
| Inverters with solar | 10 | Deye registers over Modbus TCP / Solarman V5 |
| Inverters on backup | 10 | the same |
| Own devices (ESP / Raspberry Pi style) | 30 | the signed MQTT protocol of [DEVICES.md](DEVICES.md) |
| Wi-Fi devices, controlled | 430 | Tuya, Xiaomi miIO, Shelly, Tasmota, Yeelight, Sonoff DIY |
| Wi-Fi devices, found only | 20 | Matter (mDNS) |

All of them are in the bot, keep reporting and changing state; the bot
polls, stores, journals, runs schedules with conditions, reacts to inverter
events and tells the people over (a stand-in for) Telegram.

Out of scope: the money side of the bot, photos and OCR, the assistant
(no model is configured), the weather (no city is set, so nothing calls
Open-Meteo; schedules of kind `sun` are therefore not used).

## 2. What the bot supports today at this scale

### 2.1 Inverters

* **Several inverters per home work.** The monitor runs one poller goroutine
  per enabled inverter and reconciles the set every minute
  (`internal/inverter/monitor/monitor.go:136-178`, `poller.go:177-207`).
  No cap on their number was found in `internal/service/inverters.go`
  (`AddDiscovered` only refuses a duplicate host and port, lines 127-135).
  One bot instance has one home (the first Telegram user becomes its
  superuser), so all 20 inverters belong to that home.
* **Only Deye register maps.** `driver.Open` always wraps the transport in
  the Deye driver (`internal/inverter/driver/driver.go:71-83`); three
  profiles ship (`internal/inverter/deye/profiles.go:416`: single-phase LV,
  three-phase LV, three-phase HV) over two transports (Modbus TCP, Solarman
  V5). An inverter of another maker cannot be read: a device type the driver
  does not know falls back to the single-phase profile with a warning
  (`internal/inverter/deye/driver.go:95-98`) and would decode nonsense.
* **The home has one "grid" and one "battery".** The state of the home
  (`homebot/home/state`, and the `grid` / `battery_min` / `battery_max`
  conditions of schedules) takes the power fields of the *first inverter
  that answers* (`internal/app/devices.go:262-270`,
  `internal/devices/schedule.go:757-795`). With 20 inverters, a grid loss on
  inverter 7 changes no condition unless inverter 1 is offline.
* Each inverter alerts on its own: a grid loss seen by 10 backup inverters
  in the same 10 seconds is 10 messages per person
  (`poller.go:379-418`, `notify.go:33-116`).
* Timings: a read every 10 s (`internal/config/config.go:108`), a history
  row every minute, the day roll-up every 15 minutes
  (`poller.go:24`, `internal/domain/events.go:300`). Per sample: one
  `TouchLastSeen` and one `InverterStates.Save` (`poller.go:253,267`).

**Recommendation for the "20 inverters of different makers" request**
(to be confirmed, see section 12): run all 20 in **one bot instance** as
Deye-protocol devices, mixed across the three profiles, both transports and
the three modes (`solar`, `backup`, `auto`). Several bot instances would
test twenty small bots, not one loaded one. Other makers cannot be simulated
meaningfully because the bot has no driver for them; two "foreign" Modbus
devices (a register map that is not Deye's) are added on top as a negative
case to see what the bot says about them. Writing drivers for other makers
is a feature, not part of this test.

### 2.2 Wi-Fi devices

* One ticker looks every 5 s for devices due a read and starts **one
  goroutine per due device with no limit on how many run at once**
  (`internal/devices/wifihub.go:92-131`). A device that answered is due
  again 30 s after its read *finished*, one that failed three times or
  refused the key after 2 minutes (`wifihub.go:21-35, 133-166`). So the real
  period is 30 s + up to 5 s of the tick + the read itself: the target to
  measure against is "every device read at least every 35 to 40 s", not 30.
* A read is bounded by 15 s (`wifihub.go:30,178`). Every call connects anew
  and disconnects (`internal/devices/driver.go:171-173`): a TCP connection
  and handshake per Tuya read, a UDP exchange per Xiaomi read, HTTP for
  Shelly, Tasmota and Sonoff, TCP for Yeelight.
* Per successful read the hub marshals and parses the manifest, compares it
  (`hub.go:536-563`, `925-929`), and writes the state **only when its bytes
  changed** (`hub.go:565-587`), the config only when the driver changed it
  (`wifihub.go:200-217`), the status and a journal row only on an
  online/offline change (`hub.go:506-534`).
* Every driver takes `host` or `host:port` as the address
  (`tuya/session.go:70-77`, `miio/proto.go:238-254`,
  `yeelight/yeelight.go:168-170`, the HTTP drivers by URL), so simulated
  devices need not sit on the brands' fixed ports once they are added. Only
  the network search needs the fixed ports and multicast groups.
* Matter is found and named, never added: `Read` and `Act` return
  `ErrUnsupported` (`internal/devices/wifi/matter/matter.go:120-132`). It
  puts load on the search only.
* A Xiaomi device needs the MIoT spec of its model the first time it is
  read; the driver fetches it from miot-spec.org unless it is cached in the
  device's config (`internal/devices/wifi/miio/miio.go:44,283-300`).

### 2.3 Own devices over MQTT

* One connection to the broker, subscribed to `homebot/dev/+/+` at QoS 1
  with `SetOrderMatters(false)` (`internal/devices/broker.go:99-141`): the
  client runs **each message in its own goroutine**, unbounded, and two
  messages of one device may be handled out of order.
* A state message is verified (HMAC) and stored when its bytes changed, one
  `UPDATE` per message (`hub.go:374-449, 565-587`). **There is no rate limit
  on state messages**; notifications are limited to 6 a minute per device
  (`hub.go:34, 591-606`), pings to one per 5 s, journal rows of refused
  messages to one per hour per kind (`hub.go:481-494`).
* A command waits up to 10 s for its result (`hub.go:26, 873-922`) and
  writes one journal row.
* The state of the home is rebuilt every 30 s with three queries and
  published when it changed (`hub.go:274-286, 334-371`,
  `internal/app/devices.go:239-275`). Its `inverters` array grows with the
  number of inverters.

### 2.4 Schedules

* At most **30 schedules per home** (`internal/domain/schedule.go:82`,
  enforced in `Schedules.Add`, `internal/devices/schedule.go:361-367`), at
  most 3 conditions each, an interval of at least 15 minutes
  (`internal/domain/schedule.go:84,87`).
* Schedules are **time-triggered only** (`weekly`, `once`, `interval`,
  `monthly`, `sun`). There is no "when the grid is lost, do X" trigger: an
  action after an inverter event is an interval or weekly schedule with a
  `grid` or battery condition, or the device's own reaction to
  `homebot/home/state`. The test uses both.
* All schedules are looked at every 15 s; the runs of one pass go out
  concurrently and the pass waits for them (`schedule.go:35, 548-584`). A
  run is claimed in the database before its command goes out. Nothing runs
  until Telegram confirmed the wall clock (`schedule.go:514-535`).
* Every run is reported to its author unless set to failures only
  (`schedule.go:945-994`): one Telegram message per run.

### 2.5 Journal

`journal.Record` is one synchronous `INSERT` per entry with a 10 s timeout
(`internal/journal/journal.go:35-48`). At this scale the volume comes from
device actions (one row each), online/offline changes, schedule runs and
inverter events; an ordinary poll writes nothing. `/status` reads **every
journal row of the last 30 days** of the home to find the last connection
outage (`internal/telegram/status.go:25, 158`).

### 2.6 Telegram

* **No limiter on outgoing messages.** `Bot.Send` sends at once
  (`internal/telegram/bot.go:448-463`). A notification is kept for later
  only when the failure is a network error; an answer "429 Too Many
  Requests" is returned to the caller as an error, and the callers log it
  and move on (`notify.go:98-103`, `schedule.go:989-991`,
  `hub.go:653-655`). 429 is waited out only while the kept notifications
  are flushed (`internal/telegram/link.go:550-590`).
* The device list sends **one button row per device, without pages**
  (`internal/telegram/devices.go:195-198`).
* `/status` with refresh reads the inverters **one after another**, 30 s at
  most each, inside a 3-minute handler (`status.go:21, 86-99`,
  `bot.go:61`).
* The Bot API address is fixed: the library's default in `telegram.New`
  (`bot.go:302-320`) and in `internal/setup/setup.go:70`, and
  `telegramAPI` in `internal/app/token.go:40`. The existing stand-in
  (`e2e/faketg`) works by resolving `api.telegram.org` to itself inside
  Docker with its own certificate.

### 2.7 Database

`pgxpool` with its defaults (`internal/repository/postgres/db.go:42-47`):
the pool holds at most `max(4, NumCPU)` connections, 32 on the test
machine, fewer on the server the bot is deployed on. Every write is its own statement;
nothing is batched.

### 2.8 Observability

None: no pprof, expvar or metrics anywhere in `internal/` or `cmd/`. The
web panel shows only whether the database and Telegram answer and how many
inverters do.

## 3. Predicted bottlenecks and failure modes

Ranked by how likely they are to show and how much they matter. Each is a
hypothesis the run confirms or drops.

1. **Telegram bursts lose notifications.** A grid loss on 10 backup
   inverters, or 30 schedules due in one minute, sends tens of messages to
   the same chats within a second or two. Real Telegram allows roughly 30
   messages a second overall and about one a second per chat; beyond that it
   answers 429, which the bot treats as a failed send and does not retry
   (2.6). Expected: lost alerts, `notified = false` on inverter events,
   schedule reports missing.
2. **The device list cannot be shown.** 480 button rows in one message is
   far beyond what Telegram accepts for a keyboard (about 100 buttons; the
   exact limit is not in the Bot API reference, the stand-in makes it a
   setting). Expected: `/devices` fails for the owner as soon as the home
   has more than about a hundred devices.
3. **Poll bursts against a small pool.** After a start every Wi-Fi device
   is due at once: 430 goroutines, 430 connections, and for a first read
   about five statements per device (manifest, "registered", state, online,
   "online"), around 2,000 statements against at most 32 connections. Later
   the devices stay phase-locked to the 5 s tick, so reads keep arriving in
   bursts rather than 15 a second evenly. Expected: pool waits, a first
   round much longer than 30 s, CPU spikes; steady state probably fine on
   32 threads, less sure on the smaller server the bot is deployed on.
4. **Schedules of Wi-Fi devices depend on the MQTT broker.** `consider`
   makes every schedule wait while the broker is not connected
   (`schedule.go:673-676`), also for a Wi-Fi device, whose actions do not go
   through the broker. Expected: with the broker down (or never set up) the
   Wi-Fi schedules are missed with `why = broker`. This looks like a plain
   bug, independent of scale; the broker-outage event of the scenario
   checks it.
5. **`/status` with several inverters offline times out.** Reading 20
   inverters in sequence is quick while they answer; with 10 of them
   stalled each read waits for its timeouts, and the sum passes the
   3-minute handler limit.
6. **Home-level conditions follow the wrong inverter** (2.1): the grid-loss
   scenario on backup inverters does not trigger `grid = off` schedules
   unless the first inverter is among them. A design limit rather than a
   load problem; the scenario shows it.
7. **An MQTT flood.** A device publishing state 50 times a second gets a
   goroutine and an `UPDATE` per message, with no ordering: goroutines and
   pool waits grow, and the stored state may end up older than the last one
   received.
8. **Journal growth slows `/status`.** A day of actions and flaps at this
   scale is tens of thousands of rows; `/status` reads 30 days of them on
   every call.
9. **`homebot/home/state` grows with the inverters.** With 20 it is around
   2 to 3 KB, more than the default buffer of the usual ESP MQTT libraries;
   a device with firmware of the examples would silently stop reading it.
   Measured as the payload size; the consequence is on the device side.
10. **Memory and goroutines over hours.** Per-device maps (`rejected`,
    `notified`), the schedule maps (`waiting`, `settled`), idle HTTP
    connections of 190 HTTP devices. Not expected to leak; the soak run
    checks it.

Risks of the simulation itself, not of the bot:

* **Fixed ports.** Tuya 6668, miIO 54321, Yeelight 55443, Sonoff 8081,
  Shelly and Tasmota 80: one device per address. The whole of 127.0.0.0/8 is
  loopback on Windows, so each simulated device gets its own address
  (`127.<brand>.<hi>.<lo>`) on its brand's port. Port 80 may be held on all
  addresses by another program (IIS, a web server): the preflight checks,
  and those brands fall back to `address:8080`, which the drivers accept.
* **The network search.** It listens on UDP 6666/6667 on all addresses,
  sends to the limited broadcast and to the multicast groups
  239.255.255.250:1982 and 224.0.0.251:5353, and scans only the real
  interfaces (`internal/devices/wifi/scan/nets.go:26-48`, loopback is left
  out). Run as it is, it would probe the real home network and list the real
  devices of the house. The search is therefore tested apart, pointed at
  loopback (5.6, 7).
* **Windows multicast on loopback** is not certain to deliver; the
  preflight sends one mDNS and one SSDP exchange and the search phase is
  skipped with a note when they do not arrive.
* **No race detector locally** (no cgo). A short run with `-race` in a
  Linux container is a separate step (7.6).
* Listeners bind loopback addresses only, so Windows Firewall does not ask.

## 4. Architecture

```
            ┌──────────────────────── Windows host ────────────────────────┐
            │                                                              │
 loadtest   │  faketg (HTTP)  ◄──── Bot API ────  homebot.exe (-tags       │
 run  ──────┼─► control API                        loadtest), own settings │
 (scenario, │                                      dir, debug listener     │
  checks,   │  sim: 22 Modbus/Solarman servers ◄── inverter pollers        │
  report)   │  sim: 430 Wi-Fi devices         ◄── hub polls and actions    │
            │  sim: mDNS/SSDP/beacon responder ◄── network search          │
            │  sim: 30 MQTT device clients ──┐                             │
            │                                ▼                             │
            │  Docker: mosquitto 2.1.4 (127.0.0.1:18830) ◄── hub           │
            │  Docker: postgres 18.7  (127.0.0.1:55432)  ◄── repositories  │
            └──────────────────────────────────────────────────────────────┘
```

* **The bot** runs as a native Windows process built from the working tree
  with the `loadtest` build tag (11.2), with `-settings` in a scratch
  directory and `-web-addr 127.0.0.1:18081`. Native, not in Docker, because
  a container on Docker Desktop cannot reach the host's many loopback
  addresses.
* **PostgreSQL and Mosquitto** are the images of `docker-compose.yml`, in a
  compose project of their own (`homebot-loadtest`) with their own volumes
  and ports. The broker keeps its dynamic-security set-up, so the bot's
  bundled-broker path (a login per device) is exercised; the admin password
  file is bind-mounted and given to the bot with `MQTT_ADMIN_FILE`.
* **The simulators and the Telegram stand-in** run in one separate process
  (`loadtest sim`), so the bot's CPU and memory are its own.
* **The scenario driver** (`loadtest run`) plays the people through the
  stand-in's control API, changes the simulators through theirs, samples the
  bot's debug listener and the database, and writes the report.

## 5. Simulators

### 5.1 Telegram stand-in

`e2e/faketg` extended (plain HTTP when started with an address; its HTTPS
mode for the e2e test stays): `getUpdates`, `getMe`, `sendMessage`,
`editMessage*`, `answerCallbackQuery`, `deleteMessage`, `getFile`, the rest
answered `true`. The `Date` header is the real time (the schedules need
it). Added for the load test:

* **Limits, switchable.** `strict`: 30 messages a second overall and one a
  second per chat with a burst of 3, answered with 429 and `retry_after`;
  text over 4096 characters and a keyboard over 100 buttons refused with
  400. `lenient`: everything accepted, the same figures only counted.
* **Latency**: a delay per call (default 50 ms, as a nearby data centre).
* **Outage**: connections refused for a period (the bot's delivery outbox).
* **Counters**: calls by method and chat, 429 and 400 answers, the largest
  text and keyboard, the time of every call (for the latency measurements).

### 5.2 Inverters (22)

`modbustest.Server` behind a constructor that needs no `testing.TB`. Each
has its own serial (the bot moves an inverter it recognises by serial) and
a small model that advances once a second:

| Group | Count | Profile and transport | Behaviour |
|---|---|---|---|
| Solar | 10 | 4 single-phase, 4 three-phase LV, 2 three-phase HV; half Modbus TCP, half Solarman V5 | PV follows a compressed "day" of 40 minutes, the battery charges and discharges, export to the grid, energy counters grow |
| Backup | 10 | 6 single-phase, 4 three-phase LV; half and half | no PV, battery full on the grid; on a grid loss it discharges at the load, SOC falls about 1% a minute |
| Foreign | 2 | Modbus TCP, a register map that is not Deye's | negative case |

The first inverter of the home (lowest id) is a backup one on purpose, so
home-level conditions see the grid loss; a later variant makes it a solar
one to show limit 6 of section 3.

### 5.3 Own devices over MQTT (30)

Go clients (Paho) using `devices.Sign`, `devices.Open` and the message
types of `internal/devices/protocol.go`, each with its own login of the
bundled broker and its own key, a last will, a retained manifest:

* 10 "gates and relays": 2 states, 3 actions (one with confirmation), a
  notification; state on change and every 60 s;
* 10 "sensors": 4 numeric states published every 5 s, no actions;
* 5 "boilers": react to `homebot/home/state` (off when the grid is lost)
  and report it; this is the device-side reaction to inverter events;
* 5 "bad citizens", quiet until their event: a flood (50 states a second),
  a wrong key, messages over the size limit, results for commands of
  others, a notification storm.

Commands are answered after 50 to 500 ms; 2% are not answered at all.

### 5.4 Wi-Fi devices (430 controlled)

| Brand | Count | Mix |
|---|---|---|
| Tuya | 140 | protocols 3.3 / 3.4 / 3.5; plugs with power metering, switches, dimmers |
| Xiaomi | 60 | 3 MIoT models (plug, lamp, purifier) |
| Shelly | 90 | 30 generation 1, 60 generation 2+; 10 with a password |
| Tasmota | 60 | relays, 20 with an energy meter, 5 with a web password |
| Yeelight | 40 | white and colour lamps |
| Sonoff | 40 | DIY mode |

Behaviour of each: answers after 5 to 80 ms (2% after 1 to 3 s);
**half report something that changes on every read** (power, temperature),
so the state is written every time, the other half only when switched; an
action changes the state the next read returns; a Tuya device takes one
connection at a time. Every device counts its reads and actions with
their times: that is where poll lag is measured (8.1).

The Tuya and miIO codecs are unexported, so those two simulators live in
their driver's package behind the build tag, built from the existing test
fakes (`tuya/fake_test.go`, `miio/miio_test.go`); the others speak HTTP or
JSON lines and live with the tool.

### 5.5 Faults

Switchable per device or group through the simulator's control API: offline
(connection refused), stalled (accepts, never answers: holds a read for its
15 s), slow, wrong key (Tuya key or Xiaomi token changed, Shelly password
changed), another address (the "router gave it another one" case), garbage
answers.

### 5.6 Network search (20 Matter and a sample of every brand)

One responder answers as many devices: mDNS records for `_matter._tcp`,
`_matterc._udp`, `_shelly._tcp`, `_ewelink._tcp`, `_miio._udp`; SSDP
replies for Yeelight; Tuya beacons to UDP 6667; miIO hello replies. With
the `loadtest` tag the bot's search takes its networks and mDNS address
from the environment (the knobs the unit tests already use,
`scan/scan.go:44-50`), so it looks at `127.77.0.0/24` and not at the house.
The Yeelight search and the miIO limited broadcast have their addresses in
the driver and still send three packets each to the real network, as the
bot does in normal use; real devices that answer are ignored by the check.

## 6. How devices get into the bot

**Recommendation: seed the bulk, add a sample through the chat.**

Adding 480 devices through the dialogues is thousands of updates handled
one at a time per person; it would measure the stand-in more than the bot,
take most of an hour and break on every wording change. But the dialogues
are part of what a "total test" should cover, and the MQTT logins of the
bundled broker are only made there.

| What | How | Why |
|---|---|---|
| The owner, a helper, a viewer | seeded with the repositories (`postgres.NewRepositories`) before the first start | deterministic; three people so every notification fans out |
| Bot token, database address | `TELEGRAM_BOT_TOKEN` of the environment (taken over at the first start) and the settings file | no set-up dialogue |
| 20 + 2 inverters | 18 seeded, 2 solar and the 2 foreign ones through the wizard's manual entry | the wizard runs under load |
| 400 Wi-Fi devices | seeded: `devices` rows with kind, config (address, and for Xiaomi the cached spec) and the sealed secret, written with the bot's own repository and key file | the first poll then fills manifest and state, as after a restart |
| 30 Wi-Fi devices | through the chat: 5 per brand by address with their key, plus the Tuya `devices.json` import of 20 of the seeded ones' keys | the add path under load |
| 30 MQTT devices | through the chat: turn the devices on, then add each (the stand-in's log gives the key and the password shown once) | the only path that makes the broker logins |
| 30 schedules | 6 through the chat, 24 with the repository | within the limit of the home |
| 20 Matter | the search phase | found, not added |

## 7. Scenario

One run is about 100 minutes; the soak adds hours.

### 7.1 Preflight (before anything starts)

Ports free; loopback addresses bindable on the brands' ports; multicast
loopback works; Docker answers; the database and the settings directory are
empty; the build has the tag. A failed check stops the run with what to do.

### 7.2 Ramp-up (0 to 15 min)

1. Seed, start the simulators, start the bot. **Measure the cold start**:
   time until every seeded device has a manifest and is online, peak
   goroutines, pool waits (bottleneck 3).
2. Chat: turn the devices on, add the MQTT devices, the sample of Wi-Fi
   devices, the wizard inverters, the schedules.
3. Restart the bot once (a warm start with everything known).

### 7.3 Steady state (15 to 45 min)

Nothing but reporting: the baseline of poll intervals, CPU, memory,
goroutines, pool, database growth. People act at a human pace: a helper
opens a device card and presses an action every 10 s, the owner opens
`/status`, `/devices` and the schedules every minute.

### 7.4 Events (45 to 95 min), one at a time with 3 to 5 quiet minutes between

| # | Event | Expected of the bot |
|---|---|---|
| E1 | Grid loss on all 10 backup inverters within 10 s; back after 12 min | 10 alerts per person within a poll interval, none lost; boilers switch off by the home state; `grid = off` schedules run, `grid = on` ones are skipped; "grid restored" afterwards |
| E2 | Mass firing: all 30 schedules due in the same minute (20 Wi-Fi, 10 MQTT; 10 with conditions) | every run claimed once, sent within the grace, reported; none twice |
| E3 | 100 Wi-Fi devices offline for 5 min, 30 of them stalled instead of refused | offline after 3 misses, read every 2 min meanwhile, online again within 2 min of their return; the other devices keep their rhythm |
| E4 | Wrong keys: 20 Tuya, 5 Xiaomi, 5 Shelly | offline at once (a Xiaomi device after three silent reads, see 10), one journal row each, no retry storm; then the right key given in the chat for 3 of them |
| E5 | 4 inverters stalled, then 10; `/status` with refresh during it | an answer within the handler limit (bottleneck 5) |
| E6 | Action burst: 3 people press 200 actions in a minute across the brands | every action reaches its device once; latency |
| E7 | MQTT bad citizens: the flood, the notification storm, oversized and unsigned messages | refused and limited; the stored state is the last one sent |
| E8 | Broker down for 3 min during a schedule minute | MQTT schedules wait or are missed with `broker`; **Wi-Fi schedules run** (bottleneck 4) |
| E9 | Telegram: 2 min outage during E1-like alerts, then `strict` limits for the rest | kept and delivered as a digest; under 429 nothing silently lost |
| E10 | Database restarted | errors logged, nothing stuck, schedules not run twice |
| E11 | Bot killed (not stopped) and started during a schedule minute | runs left "started" told as unknown, none repeated |
| E12 | Network search on the loopback network with the Matter devices | all simulated devices listed with the right mark, within the search time |

E1 is run twice: with a backup inverter first in the home, and with a
solar one first (limit 6).

### 7.5 Soak (optional, 8 hours, overnight)

Steady state with E3 and E6 every 30 minutes. Looks for growth: memory,
goroutines, connections, table sizes, the duration of `/status`.

### 7.6 Race pass (optional, 15 minutes)

The same harness and a shortened scenario with the bot built `-race`, all
in one Linux container (the bot, the simulators and the stand-in share its
loopback), database and broker beside it. Only data races are looked for;
timings of this pass are not results.

### 7.7 Beyond the limits (optional)

300 schedules written straight to the table (the limit of 30 is only in
`Schedules.Add`) and 2,000 Wi-Fi devices, to find where it actually stops.
Reported apart: the bot does not promise this.

## 8. Measurements and pass/fail

### 8.1 What is measured and where

| Measure | Source |
|---|---|
| Interval between reads of each Wi-Fi device (p50 / p95 / p99 / max), reads a second | the simulators' own counters: no change to the bot |
| Interval between reads of each inverter | the Modbus servers' counters |
| Action latency: button pressed → command at the device → message edited | stand-in log and simulator log, joined by device |
| Schedule lateness: due → command at the device; runs by status | simulator log; `device_schedule_runs` |
| Alert latency: register changed → `sendMessage`; alerts expected against sent | simulator and stand-in logs; `inverter_events.notified` |
| Telegram: calls by method, 429, 400, largest text and keyboard | stand-in counters |
| CPU, heap, goroutines, GC pauses | the bot's debug listener (`/debug/vars`, `/debug/pprof`), sampled every 5 s; CPU and heap profiles at the cold start, in steady state and in E1, E3, E6 |
| Database pool: acquired, waits, wait time | `pgxpool.Stat` published on the debug listener |
| Database: statements a second, table sizes, journal rows by type, slowest statements | `pg_stat_database`, `pg_stat_statements`, counts at the end of each phase |
| Broker: messages a second, the size of `homebot/home/state` | `$SYS` topics, a subscriber of the harness |
| Errors | the bot's log at `warn` and above, grouped by message; every group is explained or is a finding |

### 8.2 Pass/fail

A run **passes** when all of these hold; every miss is a finding for
section 9 with its fix or the reason it is accepted.

* **Correctness (hard):** no panic; no action or schedule run sent twice;
  no run left `started`; no expected alert missing while Telegram is
  `lenient`; under `strict` and after the outage every alert and report
  arrives eventually; every screen the people open is answered; no state
  stored older than the last one sent; no warning in the log without an
  explanation.
* **Wi-Fi polling:** in steady state p99 of the read interval ≤ 40 s and no
  device beyond 60 s; during E3 the healthy devices stay within the same
  bounds; the cold start reads every device within 60 s.
* **Inverters:** p99 of the read interval ≤ 12 s; alert latency ≤ 15 s.
* **Actions:** p95 ≤ 2 s and p99 ≤ 5 s from the button to the device, in
  steady state and in E6.
* **Schedules:** every run within 30 s of its time (one pass plus the
  command), in E2 as well.
* **Resources (the 32-thread test machine):** steady CPU under one core on
  average; heap under 300 MB; goroutines back to the steady level within a
  minute of every event; pool wait time under 1% of the time, no wait over
  1 s outside the cold start.
* **Soak:** heap, goroutines and connections flat after the first hour
  (under 5% an hour); `/status` not slower at the end than at the start by
  more than a half.

The figures are first targets, set before any measurement; the first run
may show that some are wrong, and the results say so instead of moving
them silently. Figures of the test machine are not figures of the
server the bot is deployed on: a second run there, or with the bot
limited to a few cores (`GOMAXPROCS`) and the pool to match, is what tells
about it.

## 9. Results

Two full runs on the test machine (Windows 11, 32 threads, Go 1.27.4,
PostgreSQL 18.7, Mosquitto 2.1.4), 2026-12-07, each 2 h 34 min:
`go run -tags loadtest ./cmd/loadtest -scenario full`.

* **Baseline**: commit 22d4f38 with the harness only.
* **After**: the fixes of section 10, except the last two (replies paced
  with the notifications, the outage-aware screen check). Those were made
  after this run and checked with a smoke run.

The fleet in both: 22 inverters (20 Deye of three profiles over Modbus TCP
and Solarman V5, 2 foreign devices), 30 own devices over MQTT added through
the chat, 430 Wi-Fi devices of six brands (7 more added by address, 5 from
a devices.json), 20 Matter devices for the search; 50 schedules, 3 people.
The load is simulated (section 5), not real devices.

### 9.1 The checks of 8.2

| Check | Target | Baseline | After |
|---|---|---|---|
| No panic, no crash | 0 | 0 | 0 |
| No action sent twice | 0 | **1** (a Xiaomi plug) | 0 |
| No schedule run twice | 0 | 0 | 0 |
| No run left `started` | 0 | 0 | 0 |
| No alert missing (E1, lenient) | all | 30 of 30 | 30 of 30 |
| Every alert told eventually (after E9, strict) | 0 not told | 0 | 0 |
| Every screen answered | 0 | **30 of 608** (`/devices`: keyboard of 463 buttons refused) | 2 of 604, both while Telegram was down (E9)¹ |
| Stored state is the last sent (E7 flood) | equal | 3000 = 3000 | 3000 = 3000 |
| Schedules as expected (ran / skipped / unknown) | all | all | all |
| Wi-Fi: steady p99 read interval | ≤ 40 s | 36.7 s | 36.7 s |
| Wi-Fi: steady max read interval | ≤ 60 s | **160 s** | 38.0 s |
| Wi-Fi: E3 healthy devices p99 / max | ≤ 40 / 60 s | 36.8 / 37.9 s | 36.8 / 37.9 s |
| Wi-Fi: E3 back online | ≤ 120 s | 112 s | 112 s |
| Wi-Fi: cold start reads every device | ≤ 60 s | 2.6 s | 2.7 s |
| Inverters: steady p99 read interval | ≤ 12 s | 10.0 s | 10.0 s |
| Inverters: alert latency (E1) | ≤ 15 s | 9.6 s | 10.6 s² |
| Actions: button → device p95 / p99 | ≤ 2 / 5 s | 0.21 / 2.18 s | 0.22 / 2.53 s |
| Actions: E6 burst p95 / p99 | ≤ 2 / 5 s | 0.20 / 0.26 s | 0.23 / 1.57 s |
| Schedules: every run within 30 s | ≤ 30 s | **max 172 s** (E8) | max 0.93 s |
| CPU, steady average | < 1 core | 0.046 | 0.017 |
| Heap | < 300 MB | 46 MB | 46 MB |
| Pool wait (steady) / largest | < 1 % / < 1 s | 0 % / 12 ms | 0 % / 9 ms |
| Goroutines back to steady after events | ≤ 1.2 × steady + 20 | yes | yes |
| **Passed** | | **20 of 24** | **23 of 24**, the miss explained¹ |

¹ With Telegram down for 2 minutes nobody can be answered; the check now
counts such steps apart (section 10, last row).

² Paced: 30 alerts to 3 chats within 10 s go out at Telegram's pace (a
message a second per chat after a burst of 3) instead of at once, and
none is refused.

Telegram stand-in, baseline → after:
* `400` (refused): 30 → 0;
* largest keyboard: 463 → 32 buttons;
* calls over the per-chat limit: 530 → 449;
* `429` answers: 10 → 19, all in the strict part after E9.

The after run did not pace replies yet, only notifications, hence the
remaining calls over the limit.

Steady state, per second:
* 12.3 Wi-Fi reads;
* 17 database statements;
* 2 MQTT messages in and 3.3 out.

At most 12 of the 32 pool connections were in use (at the cold start).
`homebot/home/state` with 20 inverters is 2.5 KB at most.

### 9.2 The predictions of section 3

1. **Telegram bursts lose notifications: confirmed, in part.** Under strict
   limits the bot did not retry a 429, and replies to buttons were lost
   with it. In lenient mode 30 of 30 alerts arrived, because the stand-in
   only counted the calls over the limit. Fixed (10).
2. **The device list cannot be shown: confirmed.** `/devices` was refused
   every time (463 buttons). Fixed (10).
3. **Poll bursts against a small pool: not seen.** The first round of 400
   devices took 2.7 s with at most 12 connections. In steady state the pool
   never waited. (The test machine has 32 threads; the server has fewer.)
4. **Wi-Fi schedules depend on the broker: confirmed.** They ran 172 s late
   with the broker down. Fixed (10).
5. **`/status` times out with inverters offline: partly.** It answered
   within the limit, but took 70 s with 10 inverters stalled. Fixed
   (parallel refresh): 5 s.
6. **Home conditions follow the wrong inverter: confirmed** in the smoke
   runs. Fixed (decision 12.2): E1 and E1b now switch the boilers off
   whichever inverter is first.
7. **MQTT flood: not seen.** The stored state was the last of 3,000 sent;
   goroutines stayed flat.
8. **Journal growth slows `/status`: confirmed** in the soak (9.4). The
   home status read a month of the whole journal to find one type of entry.
   Fixed (10).
9. **`homebot/home/state` grows: confirmed, harmless.** 2.5 KB fits the
   4 KB buffer the example sketch sets.
10. **Memory and goroutines over hours: not seen** in the soak (9.4): heap,
    goroutines and database connections were flat for 8 hours.

### 9.3 Findings not predicted

* **A lost Xiaomi answer was taken for a wrong token.** miIO is UDP. A
  device given a wrong token answers Hello and then stays silent, and the
  driver took any silence after Hello for that. Three times in steady
  state, with nobody touching a key, a plug was journaled "key refused",
  marked offline and left unread for 2 minutes: the 160 s gap. On a real
  Wi-Fi network UDP answers get lost too.
* **The Xiaomi driver sent an action twice.** It waited 1.5 s, then sent
  again with a new id, and ignored the late answer to the first try. For a
  toggle that undoes the action.
* **A reply to a button was lost on a 429.** The edit was retried as a new
  message, which was refused the same way.
* **Wi-Fi device ids could collide.** Ids were cut to 32 characters. A
  Shelly Plus 1PM / 2PM id (`shelly-shellyplus1pm-<12 hex>`) is 33, so the
  last MAC digit was lost, and two devices from one batch got the same id.
* **A Yeelight added by its address gets another id than the search gives
  it** (`yeelight-127-14-0-3-55443` against `yeelight-0x…`). Neither the
  bulb's TCP protocol nor the probe tells its id. Accepted as a known
  limit: add Yeelight bulbs from 🔍 Find on the network. By address, the
  search offers the same bulb again, and a new DHCP address makes it
  another device.
* Seen once in a smoke run, not in the full runs: a Xiaomi plug got its
  scheduled action three times around E10 and E11. Both full runs had no
  schedule run twice, and E11's run was told as unknown, not repeated. Not
  reproduced; the check stays in the scenario.

Warnings left in the log of the after run, all explained:
* "a message refused": E4 (30 wrong keys) and E7 (6 bad devices);
* "store the state": E10, the database restarted;
* "update polling error" and "Telegram unreachable": E9;
* "rated power register implausible": the foreign Modbus device (the
  negative case);
* "the broker connection is lost": E8;
* "show a device's answer": three replies refused just after E9's outage
  (since paced, section 10).

### 9.4 Soak

`-scenario soak` on 2026-12-07 at commit 5831377: ramp-up, 30 minutes of
steady state, then 8 hours with E3 (100 devices offline) and E6 (200
actions in a minute) every 30 minutes, 16 rounds of each; 8 h 34 min in
all. 23 checks of 8.2 pass, 1 fails, 4 are not measured (no E1 or
schedules in this scenario; warnings reviewed below).

| Hour | heap (lowest), MB | goroutines (fewest) | database connections (most) | tables, MB | `/status` median, s |
|---|---|---|---|---|---|
| 0 | 15.1 | 98 | 32 | 4.7 | 0.10 |
| 1 | 15.5 | 203 | 24 | 5.2 | 0.10 |
| 2 | 16.0 | 209 | 21 | 6.8 | 0.10 |
| 3 | 15.0 | 205 | 22 | 6.8 | 0.10 |
| 4 | 15.3 | 209 | 26 | 7.5 | 0.10 |
| 5 | 15.3 | 201 | 21 | 7.8 | 0.20 |
| 6 | 15.1 | 197 | 21 | 8.5 | 0.20 |
| 7 | 16.0 | 207 | 22 | 8.9 | 0.20 |

Growth per hour after the first: heap −0.03 %, goroutines −0.28 %,
database connections −1.11 %: no leak. CPU stayed at 0.01 to 0.02 of a
core, the heap below 46 MB. Wi-Fi reads p99 36.8 s, inverters p99 10.0 s,
every E3 back online within 114 s, 0 of 2,044 screens unanswered, no
action or schedule twice, no 429 and no 400 from the stand-in.

The failed check: **`/status` got slower, 15 % an hour.** The stand-in
answers in steps of 0.1 s; the median crossed from 0.1 to 0.2 s in hour
5. The database said why: the journal query of `/status` averaged 14 ms
and reached 77 ms, the costliest statement after the device state
updates, while `event_log` grew from 1,214 to 10,905 rows (6,190 of them
device actions). For the line "internet last dropped" the status read
every entry of the last 30 days and kept those of one type. In a home
with 480 devices a month holds hundreds of thousands of entries. Fixed
(10): the query asks for that type only, with an index on (type, time).

E6 in the soak, after the fix of the paced "sending" line (10): button to
device p95 0.17 s, p99 1.71 s, in every round. A 12-minute soak trial
before that fix had p95 19 s.

Warnings in the log: "rated power register implausible" (the foreign
device, three starts) and one "update polling error" (the warm restart).

## 10. Fixes

| Finding | Cause | Fix | Before → after |
|---|---|---|---|
| `/devices` refused with many devices | one button row per device, 480 rows | pages of 20 with ◀️ ▶️, the card goes back to its page (`telegram/devices.go`) | 30 refused screens, 463 buttons → 0, 32 buttons |
| Home conditions and the devices follow the first inverter only | the home state was read from one inverter | the state of all inverters online: grid off when any lost it, the lowest battery charge, powers summed (`app/devices.go`, DEVICES.md) | E1b: boilers did not switch → switched in 20 s |
| Wi-Fi schedules wait for the broker | every schedule waited while the broker was down | only MQTT devices wait (`devices/schedule.go`) | 172 s late → 0.9 s |
| Notifications lost on 429, bursts over the limit | no retry, no pacing | a per-chat and global pacer (1 a second per chat after 3, 30 a second in all), sent again after `retry_after` (`telegram/pace.go`) | E1: 30 of 30 in both; under strict limits after E9 every alert told, 0 lost |
| `/status` slow with inverters offline | refreshed one after another | refreshed in parallel (`telegram/status.go`) | E5, 10 stalled: 70 s → 5 s |
| Two Shelly devices with the same id | ids cut to 32 characters | a long id keeps its start and gets a hash of the whole (`devices.WiFiDeviceID`) | collision → distinct ids |
| Xiaomi action sent twice | retried with a new id, a late answer ignored | an action goes once and is waited for longer; a set is retried; an answer to either try counts (`miio/proto.go`) | 1 action twice → 0 |
| A lost Xiaomi answer taken for a wrong token | silence after Hello was ErrAuth | `devices.ErrSilent`: a missed read; a wrong key after three in a row, or at once where a key was just typed (`devices/wifihub.go`) | 3 false "key refused", 160 s gap → 0, 38 s |
| Replies to buttons lost on 429 | no retry; a refused edit sent as a new message | sent again after a short `retry_after`; a refused edit is not sent anew (`telegram/bot.go`) | 30 lost → 3, just after the outage |
| Replies and notifications burst into one chat after an outage | only notifications were paced | replies and edits wait their turn in the same pacer | 3 refused edits after E9 → none in the smoke run (one 429 in all, 0 unanswered screens) |
| The test counted screens opened during the Telegram outage as unanswered; the viewer's refusal not seen | the stand-in logged `answerCallbackQuery` without its chat | the stand-in keeps the chat of each callback; steps during E9's outage are counted apart | — |
| Device commands of a burst waited behind the chat's queued replies | the "⏳ sending" edit waited its turn in the pacer before the command went | with the chat's messages queued, a command goes without that line; the answer follows (`telegram/devices.go`) | E6 button to device p95 19 s → 0.17 s |
| `/status` slower as the journal grows | the internet line read 30 days of every journal entry and kept one type | `JournalRepository.List` takes types; index `event_log_type_time_idx` (migration 00023) | journal query mean 14 ms, max 77 ms at 11,000 rows; now reads only Telegram outages |
| The smoke scenario's grid came back before its schedules were due; an MQTT schedule waiting for the broker in E8 was counted as late | the smoke outage of 90 s; the lateness check took every run | the smoke grid outage is 4 min; the MQTT runs of E8 are not lateness (they wait by design) | — |

A smoke run after the last two fixes (`-scenario smoke`, a twentieth of
the fleet, 43 min) passed every check but the two that row describes.
Neither was a fault of the bot: the schedules ran by the grid as it was at
their time, and the MQTT run came 98 s late, when the broker was back.

The user-visible fixes are in the changelog (entries 27 and 28).

## 11. Code layout

### 11.1 The tool

As built (the design's layout is kept where it worked; 11.5 lists the
departures):

```
cmd/loadtest/main.go          //go:build loadtest; run (default) | preflight | down
internal/loadtest/            //go:build loadtest
    plan/                     the fleet: who exists, addresses, keys, behaviour (one seeded source of truth)
    faketg/                   the Telegram stand-in (a copy of e2e/faketg grown for 5.1; e2e is unchanged)
    simnet/                   listeners, the faults of 5.5, latency, per-device counters
    siminv/                   inverter models on modbustest (Deye profiles and two foreign devices)
    simmqtt/                  the MQTT devices, the bad ones included
    simwifi/                  Shelly, Tasmota, Sonoff, Yeelight
    simscan/                  the mDNS / SSDP responder and the Tuya beacons
    scenario/                 the stack (Docker), the seed, the people, phases and events of section 7, the report
    measure/                  samplers, distributions, the checks of 8.2, the log reader
internal/devices/wifi/tuya/sim_loadtest.go    the fake Tuya device, exported
internal/devices/wifi/miio/sim_loadtest.go    the fake Xiaomi device and a canned spec
```

Everything of the tool is behind the `loadtest` tag, so `go build ./...`,
`go vet ./...` and the release image do not see it.

### 11.2 Changes to the bot

Kept to seams; a release build behaves exactly as before.

**Needed**

1. **The Bot API address can be set.** `telegram.New` and
   `setup.Run` pass `bot.WithServerURL` when an address is given; the
   existing `telegramAPI` of `internal/app/token.go` takes the same value.
   Where the value comes from is behind the tag
   (`internal/app/loadtest.go`: `HOMEBOT_TELEGRAM_API`), so a release build
   cannot be pointed elsewhere by its environment. Decision 12.3.
2. **A debug listener.** `internal/app/loadtest.go` (tagged) starts
   `net/http/pprof` and `expvar` on `HOMEBOT_DEBUG_ADDR` (loopback only)
   and publishes `pgxpool.Stat`; `serve` calls a hook that is a no-op
   without the tag.
3. **The search takes its options from a hook** (`wifiTools.Scan`,
   `internal/app/wifi.go:32-34`): without the tag as today, with it the
   networks and the mDNS address from the environment. Needs an exported
   way to set the test knobs of `scan.Options`, in a tagged file of the
   package.
4. **`modbustest` without `testing.TB`**: a constructor returning an error
   (a test helper package, not the bot proper).
5. **The Xiaomi spec address** settable under the tag (for the devices
   added through the chat; the seeded ones carry the spec).

**Useful, not needed** (the simulators measure the same from outside)

6. Counters in the hub (reads started / done / failed, read duration, how
   late a read started, MQTT messages in, goroutines in flight) and in the
   Telegram layer (sends, errors by kind), shown on the debug listener.
   Worth keeping afterwards for the web panel.

Fixes for what the test finds are separate changes, listed in section 10.

### 11.3 Fakes reused

| Existing | Use |
|---|---|
| `e2e/faketg` | the base of the stand-in |
| `internal/inverter/protocol/modbustest` | the inverters, both transports |
| `internal/devices/wifi/tuya/fake_test.go` | the Tuya device (all protocol versions), promoted to the tagged file |
| `internal/devices/wifi/miio/miio_test.go` (`fakeDevice`, `specServer`) | the Xiaomi device and its spec |
| the handlers in `shelly_test.go`, `tasmota_test.go`, `sonoff_test.go`, the `light` of `yeelight_test.go` | models for the HTTP and Yeelight simulators (plain protocols, rewritten in the tool) |
| `internal/devices` (`Sign`, `Open`, `Topic`, the message types, `NewKey`) | the MQTT devices |
| `internal/devices/bundled.go` | nothing extra: the bot makes the logins itself |
| the dialogue steps of `e2e/e2e_test.go` | the people's scripts |

### 11.4 How to run

Needs Docker Desktop running, Go, and the ports of 7.1 free. Run from the
repository root:

```
# Check only: Docker, the ports, the loopback addresses, no earlier containers
go run -tags loadtest ./cmd/loadtest preflight

# Smoke: a twentieth of the fleet, 2 minutes of steady state, every event
# shortened; about 40 minutes
go run -tags loadtest ./cmd/loadtest -scenario smoke

# Full: section 7 (ramp-up, 30 minutes steady, E1 to E12); about 2 hours
go run -tags loadtest ./cmd/loadtest -scenario full

# Soak: 7.5, the full fleet, 30 minutes steady, then E3 and E6 every 30
# minutes for 8 hours (-soak 2h for less); about 9 hours
go run -tags loadtest ./cmd/loadtest -scenario soak

# Remove the hb-load- containers left by an interrupted run or by -keep
go run -tags loadtest ./cmd/loadtest down
```

Flags: `-duration 45m` (length of the steady state), `-out DIR` (default
`loadtest-results/<timestamp>`, ignored by git), `-work DIR` (the bot's
binary and settings; default `<out>/work`), `-keep` (leave the containers).

The run builds the bot with the tag (`work/homebot-loadtest.exe`), starts
`hb-load-pg` (postgres:18.7-alpine, 127.0.0.1:55435) and `hb-load-mqtt`
(eclipse-mosquitto:2.1.4-alpine, 127.0.0.1:18831, the dynamic-security
set-up of `docker-compose.yml`), seeds, plays the scenario and removes the
containers. The Telegram stand-in listens on 127.0.0.1:18090, the bot's
debug listener on 127.0.0.1:18082.

`-out` gets:

* `results.json`: everything of 8.1 and the checks of 8.2 with pass, fail
  or n/a;
* `summary.txt`: the same, short, for people;
* `samples.json`, `actions.json`: the 5-second samples and every action;
* the soak's probes (database connections and table sizes every 10
  minutes) in `results.json` under `soak`, and `status_times.json`, the
  owner's `/status` times;
* `bot.log` (the bot's own log), `progress.log` (the scenario's).

### 11.5 Where the build departs from the design

* **One process.** The simulators run inside `loadtest run`, not as a
  separate `loadtest sim`; the subcommands are `run`, `preflight` and
  `down`.
* **Containers through the docker CLI,** not a compose project under
  `deploy/loadtest/`; the mosquitto configuration is written from the
  same text as the repository's compose set-up (plus `sys_interval 5` for
  the broker counters).
* **faketg is a copy,** grown with the strict mode, the outage, the log
  and the counters; `e2e/faketg` is untouched.
* **Inverters are seeded,** not added through the wizard: the wizard's
  discovery sends a Solarman broadcast to the real LAN (decision 12.6).
  `ScanSubnets` points at an empty loopback network in case anybody starts
  it.
* **Schedules are made through the repository** shortly before they fall
  due (the bot reads them every 15 s), not through the chat; the people's
  chat steps cover devices, keys, the search, the screens and actions.
* **The search is confined to loopback** (decision 12.6): mDNS goes as
  unicast to the responder on 127.77.0.1:15353 (Windows holds 5353 for
  its own mDNS), the web sweep covers 127.77.0.0/24.
* **E1b** is the "first inverter keeps the grid" variant of E1: the backup
  inverter the home state reads first keeps the grid while the others lose
  it, to measure what the home state reports (decision 12.2).
* **Windows has no graceful stop** of another process: the warm restart and
  E11 kill the bot.
* **Shelly ids in the plan** keep their last MAC digit at 0: see the
  finding on `devices.WiFiDeviceID` in section 9.

## 12. Decisions

All six are decided (2026-12-07).

1. **Inverters:** 20 simulated Deye units in one bot instance (10 solar,
   10 backup) across the three profiles, both transports (Modbus TCP and
   Solarman V5) and the modes solar / backup / auto, plus two foreign Modbus
   devices as a negative case.
2. **The home's grid with many inverters:** will change later to "off if any
   backup inverter lost it; the battery is the lowest SOC across the
   inverters with batteries". Not part of this work: the test only measures
   the condition and home-state behaviour (E1 and E1b), so that the change
   can be compared before and after.
3. **The Bot API address:** redirectable only under the `loadtest` build tag;
   release builds are unchanged.
4. **Telegram limits in the stand-in:** as in 5.1.
5. **Reference figures:** from the development machine only.
6. **The network search sends nothing to the real network.** The Yeelight
   search goes to the loopback responder (`HOMEBOT_YEELIGHT_SEARCH`), the
   miIO hello to one simulated device (`HOMEBOT_MIIO_HELLO`), mDNS as
   unicast to the responder (`HOMEBOT_SCAN_MDNS`), and the sweep covers
   `127.77.0.0/24` only (`HOMEBOT_SCAN_NETS`). No brand is skipped in E12.
