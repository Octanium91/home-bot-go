# Wi-Fi devices: Tuya, Xiaomi, Shelly, Tasmota, Yeelight, Sonoff, Matter

Besides the devices of its own protocol ([DEVICES.md](DEVICES.md): an ESP or
a Raspberry Pi with firmware written for the bot), the bot controls stock
Wi-Fi devices over their maker's own local protocol: smart plugs, switches,
relays, lamps, sensors and appliances that are already in Smart Life, Mi
Home or their own app. Nothing is flashed; the device stays in its app too.

A Wi-Fi device appears in 📡 **Devices** like any other: its states, a
button per action, schedules, helpers' rights, the journal. The bot reads it
every 30 seconds (every 2 minutes while it does not answer) and after each
action.

## Adding one

📡 Devices → ➕ Add:

* **🔍 Find on the network.** The bot searches the home network for about 20
  seconds and lists what it found, each with its brand, model and address,
  and what it needs:
  * ✅ added already;
  * ➕ needs nothing: one tap adds it (Shelly and Tasmota without a password,
    Yeelight, Sonoff in DIY mode);
  * 🔑 needs a key, a token or a password (Tuya, Xiaomi, a Shelly or Tasmota
    with a password): the card says where to get it;
  * ℹ️ found, but the bot can only name it (Matter, a Sonoff with its stock
    firmware): the card says why and what can be done.
* **📄 Tuya devices.json.** Send the file the tinytuya wizard writes: the bot
  finds the devices in it on the network and adds them all with their keys.
  Sent again later, it gives devices added already their new key.
* **✏️ By address.** Pick the brand and type the IP address, when the search
  does not see the device.
* **🛠 Own device (MQTT).** A device of the bot's own protocol.

A key, token or password typed in the chat is deleted from it at once and
kept sealed, like the keys of the MQTT devices. The bot checks it with the
device before it adds anything. 🔑 Change the key (⚙️ Manage of the device)
takes a new one: a Tuya key and a Xiaomi token change when the device is
paired anew in its app.

## How the bot tells which device is which

| Brand | How it is found | What identifies it |
|---|---|---|
| Tuya (Smart Life) | the UDP broadcasts every Tuya device sends (ports 6666, 6667; 7000 wakes protocol 3.5) | its device id and protocol version in the broadcast |
| Xiaomi (Mi Home) | the miIO "hello" on UDP 54321, mDNS `_miio._udp` | its device id; the model from mDNS or, with the token, from the device |
| Shelly | mDNS `_shelly._tcp` / `_http._tcp`, `GET /shelly` on hosts with port 80 open | its id, model, generation, whether it has a password |
| Tasmota | `GET /cm?cmnd=Status` on hosts with port 80 open | its MAC, module and version; whether it has a web password |
| Yeelight | SSDP `M-SEARCH` to 239.255.255.250:1982 | its id, model, firmware, what it supports |
| Sonoff | mDNS `_ewelink._tcp` | its id and type; `encrypt` tells the stock firmware from DIY mode |
| Matter | mDNS `_matter._tcp`, `_matterc._udp` | its vendor and product ids, device type and name |

The search needs the bot on the host's network (`network_mode: host` in
docker-compose.yml): in a container's own network it sees no broadcasts,
and only ✏️ By address works. It searches the private networks of the
host's real interfaces (Docker and VPN interfaces are left out), at most a
/24 each.

## Per brand

### Tuya (Smart Life, Tuya Smart)

Protocols 3.1, 3.3, 3.4 and 3.5 (the bot finds which one a device speaks). A device needs
its **local key**: 16 characters Tuya gives it when it is paired and that
Smart Life does not show. Get it once with
[tinytuya](https://github.com/jasonacox/tinytuya):

1. A free account at [iot.tuya.com](https://iot.tuya.com) (Account Type:
   skip).
2. Cloud → Create Cloud Project, with the data center of your Smart Life
   account (Europe: Central Europe; when no devices show up later, try
   another one). Keep the Access ID and Access Secret.
3. In the project: Devices → Link Tuya App Account → Add App Account, and
   scan the QR code with Smart Life (Me → the `[..]` button).
4. Service API: IoT Core and Authorization subscribed (the free trial is
   enough: the keys are fetched once).
5. `pip install tinytuya`, then `python -m tinytuya wizard`: it asks for the
   Access ID, Secret and region and writes `devices.json` with every device,
   its key and its data points.

Send `devices.json` to the bot (📄 Tuya devices.json). With its data points
the bot names the states and actions properly (`switch_1`, `cur_power`,
`bright_value` …); without them it knows the usual plug, switch, lamp and
dimmer layouts and shows other data points by number.

Limits: a Tuya device takes one local connection at a time (the bot
connects for each read and lets go); devices on batteries sleep and are not
on the network; devices behind a Tuya hub (Zigbee, Bluetooth) are not
supported yet. A device of protocol 3.3 given a wrong key may just stay
silent, so the bot says it did not answer rather than that the key is
wrong.

### Xiaomi (Mi Home)

miIO with the MIoT spec. A device needs its **token** (32 hex digits). Get
the tokens of all devices at once with
[Xiaomi Cloud Tokens Extractor](https://github.com/PiotrMachowski/Xiaomi-cloud-tokens-extractor)
(`token_extractor.exe` on Windows, `run.sh` on Linux): it logs in to your
Mi Home account — the password goes to Xiaomi only, never to the bot — and
lists each device with its IP address and token.

What a device can do comes from its model's description on
[miot-spec.org](https://miot-spec.org) (Xiaomi's public catalogue): the bot
fetches it once when the device is added and keeps it, so it needs the
internet only then. Older models without a MIoT description are found but
not controlled. Bluetooth and Zigbee devices without a gateway are not on
the network.

A device given a wrong token does not say so: it answers the bot's Hello
and stays silent to everything else, just like a device whose answer got
lost on the way. So the bot takes the token for wrong when a token was just
typed (adding the device, 🔑 Change the key) or when the device stays
silent three reads in a row; one lost answer is only a missed read. An
action (a toggle) is sent once and never repeated, since a second one
would undo it.

### Shelly

Generation 1 (HTTP) and 2+ (JSON-RPC). No key; a device with a password
(Settings → Authentication) needs it: user `admin`, or `user:password` for a
first-generation one with another user. Relays, covers (with confirmation),
lights, inputs, power meters, temperature and humidity.

### Tasmota

Over its HTTP commands. A device with a web password (`WebPassword`) needs
it. Relays (`POWERn`), dimmer, colour temperature, the energy meter and
temperature / humidity sensors.

### Yeelight

The Yeelight LAN protocol. Turn on **LAN Control** for each lamp in the
Yeelight app (the lamp → ⚙️ → LAN Control); without it the lamp does not
answer. On / off, brightness, colour temperature.

### Sonoff (eWeLink)

**DIY mode** only: its local REST API needs no key. A Sonoff with the stock
firmware encrypts its local traffic with a key only the eWeLink cloud has:
the bot names it and suggests DIY mode (where the model has it) or
flashing Tasmota.

### Matter

Found and named (vendor, product, device type, name), not controlled yet:
controlling a Matter device means joining its fabric as another controller,
which comes later. Many Matter devices of Tuya, Xiaomi or Shelly also speak
their maker's protocol and then show up under that brand as well.

## For developers

`internal/devices/driver.go` is the seam: a `Driver` per brand finds its
devices (`Discover`), recognises one at an address (`Probe`), reads one
(`Read`: what it is as a manifest, and its state) and sends it an action
(`Act`). The drivers are in `internal/devices/wifi/<brand>`, the search in
`internal/devices/wifi/scan`, the shared vocabulary of states and actions
(titles in English, Ukrainian and Russian) in `internal/devices/wifi`. The
hub (`internal/devices/wifihub.go`) keeps the Wi-Fi devices next to the MQTT
ones: `devices.kind` is the brand, `devices.config` what the driver keeps
(address, protocol version, data points, the cached MIoT spec), `devices.key`
the secret, sealed.
