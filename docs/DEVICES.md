# Devices: connecting an ESP or a Raspberry Pi to the bot

> Protocol version 1. Changes to the protocol bump `"v"`.

The bot can talk to devices of the home (an ESP32 or ESP8266 board, a
Raspberry Pi, anything that speaks MQTT) through one small protocol:

* the device **registers** itself with a manifest: its states, its actions
  and the notifications it may send;
* the bot shows the device in 📡 **Devices**: its states, a button per action;
* a person presses an action, the bot sends a **signed command**, the device
  does it and answers with a **result**;
* a person may **schedule** an action: at times of chosen weekdays, every
  N minutes, on days of the month, at the sunrise or the sunset, or once,
  optionally only when the grid, the battery or a state of the device says
  so; the bot sends the same command then and reports the result;
* the device sends **notifications**, delivered like the inverter's alerts;
* the bot publishes the **state of the home** (power, battery, solar, the
  weather tomorrow) for devices that want to decide something by it.

The bot knows nothing about what a device does: a gate, a heater, a pump or
a weather station look the same to it. What a device does lives on the
device.

Example. A board drives the electric heating: when tomorrow is sunny it
heats today from the battery (the sun will charge it tomorrow), when tomorrow
is cloudy it keeps the battery. It reads `homebot/home/state` for the battery
and the forecast, publishes its mode as a state, offers "Heating: auto / on /
off" as an action, and notifies "Heating on from the battery until 06:00".

## 1. Requirements

* An MQTT 3.1.1 (or 5) broker on the home network. The bot's
  `docker-compose.yml` has a Mosquitto broker the bot runs itself; any other
  broker works too.
* On the device: an MQTT client, JSON, HMAC-SHA256, and the time (SNTP) to
  check how old a command is. ESP32 and ESP8266 (Arduino or ESP-IDF) and
  Python on a Pi have all of these.

## 2. Setting it up

1. **Turn the devices on.** `/devices` (also ⚙️ Settings → 🧰 More → 📡
   Devices) → ▶️ Turn on devices. With the compose file the broker is already
   running; the bot makes its own login in it and restarts to connect. Off
   (🔌 Broker → 🚫 Switch off) the broker lets nobody in.

   **Your own broker** instead: 🔌 Broker → ✏️ Own broker, one line with the
   bot's login: `mqtt://homebot:password@192.168.1.10:1883` (`mqtts://` for
   TLS, port 8883 by default). The message is deleted at once, the address
   is stored sealed like the Telegram token, and the bot restarts with it.
   There, make a user for the bot and one per device named like the device,
   with the rights of §10.
2. **Add the device in the bot.** 📡 Devices → ➕ Add, send its **device id**,
   e.g. `gate-1` (small Latin letters, digits and dashes, 3–32 characters, not
   starting or ending with a dash). The bot answers with the **device key**
   (32 random bytes in base64) and, with the bundled broker, the device's
   **MQTT login**: the user is the id, the password random. Both are shown
   once; 🔑 New key gives new ones (the old stop working), removing the
   device drops its login.
3. **Flash the device** with the broker address (this server in the home
   network, port `MQTT_PORT`, 1883 by default), its MQTT user and password,
   the device id and the device key.
4. The device connects and publishes its manifest. The bot checks the
   signature with the key: a message it cannot verify is ignored (and
   journaled at most once an hour), so a device nobody added cannot appear.
   Until then the device is ⏳ in the list.

The owner chooses in ⚙️ Manage which actions helpers may use (§7). The
notifications reach each person by their alert level, like the inverter's.

## 3. Topics

Everything lives under `homebot/`. `<id>` is the device id.

| Topic | Who publishes | Retained | Content |
|---|---|---|---|
| `homebot/dev/<id>/manifest` | device | yes | what the device is and can do (§4) |
| `homebot/dev/<id>/state` | device | yes | the current values of its states (§5) |
| `homebot/dev/<id>/status` | device (and its last will) | yes | `online` / `offline` |
| `homebot/dev/<id>/cmd` | bot | **never** | a command (§6) |
| `homebot/dev/<id>/result` | device | no | the answer to a command (§6) |
| `homebot/dev/<id>/notify` | device | no | a notification (§8) |
| `homebot/dev/<id>/ping` | device | no | the device asks how the bot sees it (§9) |
| `homebot/dev/<id>/pong` | bot | no | the answer to a ping (§9) |
| `homebot/home/state` | bot | yes | the state of the home (§11) |
| `homebot/bot/status` | bot (and its last will) | yes | `online` / `offline` |

A device sets its **last will** to `offline` on `homebot/dev/<id>/status`
(retained) and publishes `online` there after connecting, then its manifest
and its state. When `homebot/bot/status` becomes `online` (the bot restarted)
the device publishes its manifest and state again.

## 4. The manifest

```json
{
  "v": 1,
  "name": "Gate",
  "model": "ESP32 relay board",
  "fw": "1.2.0",
  "i18n": {"uk": {"name": "Ворота"}, "ru": {"name": "Ворота"}},
  "states": [
    {"id": "door", "title": "Door", "type": "enum", "values": ["open", "closed", "moving"],
     "i18n": {"uk": {"title": "Стулка"}, "ru": {"title": "Створка"}}},
    {"id": "temp", "title": "Temperature", "type": "number", "unit": "°C"}
  ],
  "actions": [
    {"id": "pulse", "title": "Open / close", "confirm": true},
    {"id": "light", "title": "Light", "params": [
      {"id": "on", "type": "bool"}
    ]},
    {"id": "heat_mode", "title": "Heating mode", "params": [
      {"id": "mode", "type": "enum", "values": ["auto", "on", "off"]}
    ]},
    {"id": "hold", "title": "Keep open", "params": [
      {"id": "minutes", "type": "number", "min": 1, "max": 120, "step": 1}
    ]}
  ],
  "notifications": [
    {"id": "left_open", "title": "The gate is open for 10 minutes", "level": "important"},
    {"id": "opened", "title": "The gate opened", "level": "info"}
  ]
}
```

* `id`s are `[a-z0-9_]`, up to 32 characters, not starting with `_` (kept for
  the bot, §9), unique within their list.
* `title`s are in English, 1 to 64 characters; `i18n` may carry `uk` and `ru`
  translations of `name` and `title`, up to 64 characters, values up to 32. Values of an `enum` are shown as they are, or translated
  through `i18n.<lang>.values` (`{"open": "відчинено"}`).
* State `type`: `number` (with an optional `unit`), `bool`, `enum`, `text`
  (up to 200 characters).
* Param `type`: `bool`, `enum`, `number` (`min`, `max`, `step` required,
  optional `unit`), `text` (`max_len` up to 200). A param may have a `title`
  (translated like the others); without one its `id` is shown. The bot asks
  for the params one by one after the press: buttons for `bool`, `enum` and a
  `number` of at most 12 values, typed otherwise.
* `confirm: true` makes the bot ask "Send it?" before sending. Use it for
  everything that moves, opens or heats.
* `level` of a notification: `info` or `important`, matched with each
  person's alert level (all / the important ones / none) and quiet nights.
* Limits: 32 states, 32 actions, 32 notifications, 16 KB per manifest.

A new manifest (after a firmware update) replaces the old one; the owner's
choices stay for the ids that remain.

## 5. States

```json
{"v": 1, "door": "closed", "temp": 21.5}
```

The whole state each time, retained, at most once a second. The bot shows the
values in the device's card (🏠 Home tells how many devices are online), and
keeps the time of the last change. States are not journaled one by one: what matters is told with a
notification.

## 6. Commands and results

The bot sends to `homebot/dev/<id>/cmd` (QoS 1, never retained):

```json
{"v": 1, "req": "6f1c2a9e", "action": "hold", "params": {"minutes": 15},
 "ts": 1765100000, "exp": 1765100030, "by": "owner"}
```

* `req`: a random id of the request; `ts`: when it was sent and `exp`: until
  when it is valid (unix seconds); `by`: the role of the person who pressed,
  `owner` or `helper`.
* The device **ignores** a command whose signature (§10) does not match, whose
  `exp` has passed or which is more than 60 s in the future, and a `req` it has
  already seen (keep the last 16).

The device answers on `homebot/dev/<id>/result` (QoS 1):

```json
{"v": 1, "req": "6f1c2a9e", "ok": true, "text": "Kept open until 18:40"}
```

`ok: false` with a `text` tells why not ("The door is blocked"). The bot shows
the answer with the device's card and journals it with who pressed. Without an
answer in 10 s the bot says the device did not answer in time and does **not**
repeat the command. A device that is offline gets no action at all (only the
check of §9). The device publishes its new state as usual after it.

A device must not do anything dangerous because a command repeats or arrives
late: keep the safety on the device (a pulse is a pulse, the motor stops on
its limits, a heater has its own thermostat).

## 7. Who may do what

* The owner may use every action. Helpers may use the actions the owner ticks
  in the device's ⚙️ Manage (none by default). Viewers only see the states.
* Each press, with its params, who pressed and the result, is recorded in the
  event journal.
* The assistant may show the states; when asked to do an action it only
  offers the button, the person presses it.

### Scheduled actions

In ⏰ Schedules of a device a person sets an action to run, in the home's
time:

* **📅 Days**: at one or several times (up to 12) on chosen weekdays;
* **🔁 Every…**: every 15 min to 12 h within hours of the day
  (`08:00-20:00`) on chosen weekdays;
* **🗓 Month**: on days of the month (1–31, or the last day; a month without
  the 31st skips it) at one or several times;
* **🌅 Sun**: at the sunrise or the sunset, up to 3 h before or after, at
  the city of the home (⚙️ Settings);
* **1️⃣ Once**: on a day at a time.

A schedule may have up to three **conditions**, all checked when it is due:
the grid on or off, the battery at least or at most some %, a yes/no or
choice state of the device being a value. When one does not hold, or is not
known, the time is **skipped**: nothing is sent, and the author is told
quietly which condition and its value then.

The bot sends the very same command
then, with `by` the role of the schedule's author, and checks everything a
press checks: the action is still in the manifest, the params still fit, the
author may still use it. A schedule that can no longer run is paused and the
author and the owner are told. Whoever changes or resumes a schedule becomes
its author: it runs with their rights and reports to them from then on.

* An occurrence goes out at most 5 minutes late (2 for an action with
  `confirm`); one that could not (the bot was down, the device or the broker
  was offline) is reported as missed and **never sent late**. A gate must
  not open hours after it was meant to.
* It goes out at most once: the bot records it before sending. If the bot
  stops in between, the result is reported as unknown and nothing is sent
  again.
* The bot runs schedules only on a wall clock Telegram's time confirms; a
  time missed while it could not is reported as such.
* **Other conditions belong on the device.** The bot checks only what it
  knows (the grid, the battery, the device's states). "Water at 06:00 unless
  it rained" is a schedule at 06:00 and a device that answers
  `{"ok": false, "text": "Skipped: it rained 4 mm"}` when it did. The author
  gets the text with the result.

## 8. Notifications

```json
{"v": 1, "id": "left_open", "text": "Open since 18:25"}
```

`id` is one of the manifest's notifications; `text` (optional, up to 200
characters) is added below its title. The bot sends it to the people whose
alert level takes it, records it in the journal, and keeps at most 6 per device
per minute. Text from a device is shown as plain text, never as markup.

## 9. Health check

Both sides can check the other at any time.

**From the bot.** 🩺 Check in the device's card (the owner and helpers) sends
an ordinary command with the reserved action `_ping`, no params:

```json
{"v": 1, "req": "1c0ffee5", "action": "_ping", "params": {}, "ts": 1765100000, "exp": 1765100030, "by": "owner"}
```

The device answers it like any command, `ok: true` and a short `text` about
itself if it likes (`"uptime 3 d, Wi-Fi -61 dBm"`). The bot shows how long the
answer took and the text, and journals the check. Any answer counts: firmware
that does not know `_ping` and answers `ok: false` is alive too. No answer in
10 s means the device is off, has no connection to the broker, or has another
key. The check is sent also when the bot thinks the device is offline, and
before it registered: it is the way to try out new firmware.

**From the device.** The device publishes on `homebot/dev/<id>/ping` (signed,
QoS 1, not retained):

```json
{"v": 1, "req": "a1"}
```

The bot answers on `homebot/dev/<id>/pong` (signed with the same key, not
retained) with the device as it sees it:

```json
{"v": 1, "req": "a1", "ts": 1765100000, "registered": true, "online": true,
 "state_at": 1765099990, "problem": "manifest: devices: bad manifest: state d: type \"colour\""}
```

* `registered`: the bot took a manifest of the device; `online`: the status it
  has of it; `state_at`: when it last took its state (left out: never).
* `problem`: the last message of the device the bot refused within the hour,
  and why. Left out when there is none.
* `ts` is the bot's time, for a device without a clock of its own.
* An answer means the bot runs, takes the device's messages and has its key.
  No answer in a few seconds: the bot is down (see `homebot/bot/status`), the
  device has another key, or it is not added in the bot.
* The bot answers at most one ping per device every 5 seconds. Once a minute
  or once after connecting is plenty.

## 10. Security

The broker keeps strangers out, the signature keeps out anybody who got into
the broker, and the bot decides who may press what.

**The broker.** A user per device and what each may do. The bundled broker
keeps them with Mosquitto's dynamic security plugin: the bot is the
`homebot` user with the role `homebot-bot` (everything under `homebot/`), a
device is its id with the role `homebot-device` (the rules below with `%u`,
its user name, for the id). With your own broker, e.g. Mosquitto's
`acl_file`:

```
user homebot
topic readwrite homebot/#

user gate-1
topic write homebot/dev/gate-1/manifest
topic write homebot/dev/gate-1/state
topic write homebot/dev/gate-1/status
topic write homebot/dev/gate-1/result
topic write homebot/dev/gate-1/notify
topic write homebot/dev/gate-1/ping
topic read  homebot/dev/gate-1/cmd
topic read  homebot/dev/gate-1/pong
topic read  homebot/home/state
topic read  homebot/bot/status
```

No anonymous access (`allow_anonymous false`). On the home network a password
and the ACL are the minimum; TLS (port 8883) is better where the device
supports it (ESP32 does, ESP8266 hardly). Keep the devices in a separate Wi-Fi
or VLAN if you can.

**The signature.** Every message on `manifest`, `state`, `cmd`, `result`,
`notify`, `ping` and `pong` is sent as:

```
<signature>.<json>
```

* `<json>`: the message as above, exactly the bytes that are signed;
* `<signature>`: HMAC-SHA256 with the device key over `topic + "\n" + json`,
  as 64 lowercase hex characters.

The topic is part of what is signed, so a message cannot be moved to another
device or kind. The bot ignores (and journals at most once an hour per device
and kind) messages with a wrong signature. The `status` topic is not signed: the broker publishes the
last will itself.

**The key.** It is made by the bot when the device is added and shown once.
⚙️ Manage → 🔑 New key gives a new one (the old key stops being trusted at
once). Removing the device in the bot forgets its key and clears its retained
topics.

## 11. The state of the home

The bot publishes on `homebot/home/state` (retained; it looks every 30
seconds and publishes when something changed, at least every 5 minutes, and
after every connection to the broker). It is not signed: devices
trust it through the ACL (only the bot may write it).

```json
{"v": 1, "ts": 1765100000,
 "grid": true, "battery_soc": 87, "battery_w": -1200, "load_w": 640, "pv_w": 0,
 "inverters": [{"name": "Deye", "grid": true, "battery_soc": 87}],
 "weather": {
   "today":    {"min_c": -9, "max_c": -1, "code": 73, "precipitation_pct": 25, "wind_ms": 1.6},
   "tomorrow": {"min_c": -6, "max_c": 2, "code": 1, "precipitation_pct": 5, "wind_ms": 3.1}
 }}
```

`code` is the WMO weather code (as Open-Meteo gives it). `weather` is there only
when the home has a city, asked once an hour. The power fields are of the
first inverter that answers; fields the bot does not know are left out.

## 12. Examples

### Raspberry Pi (Python, `paho-mqtt`)

```python
import base64, hashlib, hmac, json, os, time
import paho.mqtt.client as mqtt

DEV, KEY = "heater", base64.b64decode(os.environ["HOMEBOT_KEY"])  # the key the bot showed
T = f"homebot/dev/{DEV}"

def signed(topic, obj):
    body = json.dumps(obj, separators=(",", ":"))
    sig = hmac.new(KEY, f"{topic}\n{body}".encode(), hashlib.sha256).hexdigest()
    return f"{sig}.{body}"

def verified(topic, payload):
    sig, _, body = payload.decode().partition(".")
    good = hmac.new(KEY, f"{topic}\n{body}".encode(), hashlib.sha256).hexdigest()
    return json.loads(body) if hmac.compare_digest(sig, good) else None

MANIFEST = {"v": 1, "name": "Heating", "states": [
    {"id": "mode", "title": "Mode", "type": "enum", "values": ["auto", "on", "off"]}],
  "actions": [{"id": "heat_mode", "title": "Heating mode",
               "params": [{"id": "mode", "type": "enum", "values": ["auto", "on", "off"]}]}],
  "notifications": [{"id": "plan", "title": "Heating plan", "level": "info"}]}
mode, seen = "auto", []

def publish_all(c):
    c.publish(f"{T}/status", "online", qos=1, retain=True)
    c.publish(f"{T}/manifest", signed(f"{T}/manifest", MANIFEST), qos=1, retain=True)
    c.publish(f"{T}/state", signed(f"{T}/state", {"v": 1, "mode": mode}), qos=1, retain=True)

def on_connect(c, *_):
    c.subscribe([(f"{T}/cmd", 1), (f"{T}/pong", 1), ("homebot/bot/status", 1), ("homebot/home/state", 1)])
    publish_all(c)
    c.publish(f"{T}/ping", signed(f"{T}/ping", {"v": 1, "req": "hello"}), qos=1)

def on_message(c, _, m):
    global mode
    if m.topic == "homebot/bot/status" and m.payload == b"online":
        return publish_all(c)
    if m.topic == f"{T}/pong":
        pong = verified(m.topic, m.payload)
        if pong and pong.get("problem"):
            print("the bot refused a message:", pong["problem"])
        return
    if m.topic != f"{T}/cmd":
        return  # homebot/home/state: decide by it here
    cmd = verified(m.topic, m.payload)
    now = time.time()
    if not cmd or cmd["req"] in seen or not (now <= cmd["exp"] and cmd["ts"] <= now + 60):
        return
    seen[:] = (seen + [cmd["req"]])[-16:]
    if cmd["action"] == "_ping":  # 🩺 Check in the bot
        res = {"v": 1, "req": cmd["req"], "ok": True, "text": f"Mode: {mode}"}
        return c.publish(f"{T}/result", signed(f"{T}/result", res), qos=1)
    if cmd["action"] == "heat_mode":
        mode = cmd["params"]["mode"]
    res = {"v": 1, "req": cmd["req"], "ok": True, "text": f"Mode: {mode}"}
    c.publish(f"{T}/result", signed(f"{T}/result", res), qos=1)
    c.publish(f"{T}/state", signed(f"{T}/state", {"v": 1, "mode": mode}), qos=1, retain=True)

c = mqtt.Client(mqtt.CallbackAPIVersion.VERSION2, client_id=DEV)
c.username_pw_set(DEV, os.environ["MQTT_PASSWORD"])
c.will_set(f"{T}/status", "offline", qos=1, retain=True)
c.on_connect, c.on_message = on_connect, on_message
c.connect(os.environ.get("MQTT_HOST", "192.168.1.10"))
c.loop_forever()
```

### ESP32 (Arduino)

The same steps with `PubSubClient` (MQTT), `ArduinoJson` and `mbedtls/md.h`
(HMAC-SHA256, built into the ESP32 core); the time from `configTime()`:

```cpp
String sign(const String& topic, const String& body) {
  uint8_t mac[32];
  String msg = topic + "\n" + body;
  mbedtls_md_hmac(mbedtls_md_info_from_type(MBEDTLS_MD_SHA256),
                  KEY, sizeof(KEY), (const uint8_t*)msg.c_str(), msg.length(), mac);
  char hex[65];
  for (int i = 0; i < 32; i++) sprintf(hex + 2 * i, "%02x", mac[i]);
  return String(hex) + "." + body;
}
// connect(DEV, user, pass, "homebot/dev/<id>/status", 1, true, "offline"),
// then publish status, manifest and state; on cmd: split at the first '.',
// compare sign(topic, body) in constant time, check exp/ts/req, act, publish result.
```

## 13. Checklist for a device

- [ ] Last will `offline` on `…/status`, retained; `online` after connecting.
- [ ] Manifest and state published retained after connecting and when
      `homebot/bot/status` becomes `online`.
- [ ] Every message signed; every command verified, with `exp`, `ts` and `req`
      checked.
- [ ] One result per accepted command, within 10 s, `_ping` included.
- [ ] Optionally: a `ping` after connecting, its `problem` in the log.
- [ ] The safety of what it drives does not depend on the bot.
