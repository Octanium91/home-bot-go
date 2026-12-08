// esp32-gate: an ESP32 that joins the home bot over MQTT (docs/DEVICES.md).
//
// What it drives: a relay for the light, a relay that pulses the gate
// opener (like pressing its button) and a reed switch that tells whether
// the gate is open. Change the manifest and doAction() for your own device:
// the protocol part stays the same.
//
// Board: ESP32 (Arduino core 4.x, Boards Manager "esp32" by Espressif).
// Libraries (Library Manager): PubSubClient by Nick O'Leary (2.8),
// ArduinoJson by Benoit Blanchon (7.x). HMAC-SHA256 (the Hash library) and
// base64 (mbedtls) come with the ESP32 core.
//
// In the bot: /devices -> Add -> Own device (MQTT), send the id (DEVICE_ID below). It answers
// with the device key and, with the bundled broker, the MQTT password: put
// both below. The broker is the server of the bot, port 1883
// (MQTT_PORT in its .env if changed).

#include <WiFi.h>
#include <PubSubClient.h>
#include <ArduinoJson.h>
#include <time.h>
#include <sys/time.h>
#include <HMACBuilder.h>
#include <SHA2Builder.h>
#include "mbedtls/base64.h"

// ---- Settings -------------------------------------------------------------
const char* WIFI_SSID     = "my-wifi";
const char* WIFI_PASSWORD = "wifi-password";
const char* MQTT_HOST     = "192.168.1.10";  // the server of the bot
const uint16_t MQTT_PORT  = 1883;
const char* DEVICE_ID     = "gate-1";        // the id given in the bot; also the MQTT user
const char* MQTT_PASSWORD = "the password the bot showed";
const char* DEVICE_KEY    = "the key the bot showed (base64)";

const int PIN_LIGHT = 26;  // relay of the light
const int PIN_GATE  = 27;  // relay that pulses the gate opener
const int PIN_DOOR  = 33;  // reed switch to GND: closed contact = gate closed
const int RELAY_ON  = HIGH;  // many relay modules switch on LOW: then LOW
const unsigned long PULSE_MS = 500;
const unsigned long LEFT_OPEN_MS = 10UL * 60 * 1000;

// The manifest (§4): what the device is and can do. The bot shows the
// titles; uk and ru translations are optional. Keep it under the buffer
// size below.
const char MANIFEST[] = R"json({"v":1,"name":"Gate","model":"ESP32 relay board","fw":"1.0.0",
"i18n":{"uk":{"name":"Ворота"},"ru":{"name":"Ворота"}},
"states":[
 {"id":"door","title":"Gate","type":"enum","values":["open","closed"],
  "i18n":{"uk":{"title":"Ворота","values":{"open":"відчинені","closed":"зачинені"}},
          "ru":{"title":"Ворота","values":{"open":"открыты","closed":"закрыты"}}}},
 {"id":"light","title":"Light","type":"bool","i18n":{"uk":{"title":"Світло"},"ru":{"title":"Свет"}}},
 {"id":"rssi","title":"Wi-Fi","type":"number","unit":"dBm"}],
"actions":[
 {"id":"pulse","title":"Open / close","confirm":true,"i18n":{"uk":{"title":"Відчинити / зачинити"},"ru":{"title":"Открыть / закрыть"}}},
 {"id":"light","title":"Light","params":[{"id":"on","type":"bool"}],"i18n":{"uk":{"title":"Світло"},"ru":{"title":"Свет"}}}],
"notifications":[
 {"id":"opened","title":"The gate opened","level":"info","i18n":{"uk":{"title":"Ворота відчинилися"},"ru":{"title":"Ворота открылись"}}},
 {"id":"left_open","title":"The gate is open for 10 minutes","level":"important","i18n":{"uk":{"title":"Ворота відчинені вже 10 хвилин"},"ru":{"title":"Ворота открыты уже 10 минут"}}}]})json";

// ---- The protocol ---------------------------------------------------------
WiFiClient net;
PubSubClient mqtt(net);
uint8_t key[32];
String base;  // "homebot/dev/<id>/"

bool light = false, doorOpen = false, leftOpenTold = false;
unsigned long gateUntil = 0, doorSince = 0, doorChangedAt = 0, lastTry = 0, lastPing = 0;
String seen[16];  // the last command ids, so a repeated one is ignored
int seenNext = 0;

String topicOf(const char* kind) { return base + kind; }

// sign returns "<hmac hex>.<body>": HMAC-SHA256 of topic + "\n" + body
// with the device key (§10).
String hmacHex(const String& topic, const String& body) {
  SHA256Builder sha;
  HMACBuilder hmac(&sha);
  hmac.setKey(key, sizeof key);
  hmac.begin();
  hmac.add((const uint8_t*)topic.c_str(), topic.length());
  hmac.add((const uint8_t*)"\n", 1);
  hmac.add((const uint8_t*)body.c_str(), body.length());
  hmac.calculate();
  return hmac.toString();  // lowercase hex
}

void publishBody(const char* kind, const String& body, bool retain) {
  String topic = topicOf(kind);
  String payload = hmacHex(topic, body) + "." + body;
  if (!mqtt.publish(topic.c_str(), (const uint8_t*)payload.c_str(), payload.length(), retain)) {
    Serial.printf("publish %s failed (%u bytes: raise setBufferSize?)\n", kind, payload.length());
  }
}

void publishJson(const char* kind, JsonDocument& doc, bool retain) {
  String body;
  serializeJson(doc, body);
  publishBody(kind, body, retain);
}

// verified returns the body of a signed payload, "" if the signature is
// not the device key's. The comparison takes the same time either way.
String verified(const String& topic, const String& payload) {
  if (payload.length() < 66 || payload[64] != '.') return "";
  String body = payload.substring(65);
  String good = hmacHex(topic, body);
  uint8_t diff = 0;
  for (int i = 0; i < 64; i++) diff |= payload[i] ^ good[i];
  return diff == 0 ? body : "";
}

void publishState() {
  JsonDocument s;
  s["v"] = 1;
  s["door"] = doorOpen ? "open" : "closed";
  s["light"] = light;
  s["rssi"] = WiFi.RSSI();
  publishJson("state", s, true);
}

void notify(const char* id, const String& text) {
  JsonDocument n;
  n["v"] = 1;
  n["id"] = id;
  if (text.length()) n["text"] = text;
  publishJson("notify", n, false);
}

// publishAll says online, the manifest and the state: after connecting and
// when the bot comes back.
void publishAll() {
  mqtt.publish(topicOf("status").c_str(), "online", true);
  publishBody("manifest", String(MANIFEST), true);
  publishState();
}

void ping() {
  JsonDocument p;
  p["v"] = 1;
  p["req"] = String(millis());
  publishJson("ping", p, false);
  lastPing = millis();
}

bool clockSet() { return time(nullptr) > 1700000000; }

bool seenBefore(const String& req) {
  for (const String& s : seen) {
    if (s == req) return true;
  }
  seen[seenNext] = req;
  seenNext = (seenNext + 1) % 16;
  return false;
}

// doAction does an action of the manifest; text goes back to the bot.
bool doAction(const String& action, JsonVariantConst params, String& text) {
  if (action == "_ping") {  // 🩺 Check in the bot
    text = "uptime " + String(millis() / 60000) + " min, Wi-Fi " + String(WiFi.RSSI()) + " dBm";
    return true;
  }
  if (action == "light") {
    light = params["on"] | false;
    digitalWrite(PIN_LIGHT, light ? RELAY_ON : !RELAY_ON);
    text = light ? "Light on" : "Light off";
    return true;
  }
  if (action == "pulse") {
    if (gateUntil) {
      text = "Busy: the last pulse is still on";
      return false;
    }
    digitalWrite(PIN_GATE, RELAY_ON);
    gateUntil = millis() + PULSE_MS;
    text = doorOpen ? "Closing" : "Opening";
    return true;
  }
  text = "Unknown action";
  return false;
}

// onCommand checks a command (§6) and answers it once.
void onCommand(const String& body) {
  JsonDocument cmd;
  if (deserializeJson(cmd, body)) return;
  String req = cmd["req"] | "";
  uint32_t ts = cmd["ts"] | 0UL, exp = cmd["exp"] | 0UL;
  if (!clockSet()) {
    Serial.println("command ignored: the clock is not set yet");
    return;
  }
  uint32_t now = (uint32_t)time(nullptr);
  if (req.isEmpty() || now > exp || ts > now + 60 || seenBefore(req)) return;

  String text;
  bool ok = doAction(cmd["action"] | "", cmd["params"], text);
  JsonDocument res;
  res["v"] = 1;
  res["req"] = req;
  res["ok"] = ok;
  res["text"] = text;
  publishJson("result", res, false);
  publishState();
}

// onPong (§9): how the bot sees the device; its time sets a clock that
// NTP could not.
void onPong(const String& body) {
  JsonDocument p;
  if (deserializeJson(p, body)) return;
  if (!clockSet() && (p["ts"] | 0UL) > 0) {
    struct timeval tv = {(time_t)(p["ts"] | 0UL), 0};
    settimeofday(&tv, nullptr);
  }
  const char* problem = p["problem"] | "";
  Serial.printf("pong: registered %d, online %d%s%s\n", (bool)(p["registered"] | false),
                (bool)(p["online"] | false), *problem ? ", the bot refused: " : "", problem);
}

void onMessage(char* t, byte* data, unsigned int n) {
  String topic(t), payload;
  payload.reserve(n);
  for (unsigned int i = 0; i < n; i++) payload += (char)data[i];  // copy: publishing reuses the buffer
  if (topic == "homebot/bot/status") {
    if (payload == "online") publishAll();  // the bot restarted
    return;
  }
  if (topic == "homebot/home/state") {
    // The state of the home (§11), not signed: e.g. JsonDocument h;
    // deserializeJson(h, payload); bool grid = h["grid"] | true;
    return;
  }
  String body = verified(topic, payload);
  if (body.isEmpty()) {
    Serial.printf("bad signature on %s: another key?\n", t);
    return;
  }
  if (topic == topicOf("cmd")) onCommand(body);
  else if (topic == topicOf("pong")) onPong(body);
}

bool connectMqtt() {
  String status = topicOf("status");
  if (!mqtt.connect(DEVICE_ID, DEVICE_ID, MQTT_PASSWORD, status.c_str(), 1, true, "offline")) {
    Serial.printf("MQTT connect failed: %d (4/5: wrong login)\n", mqtt.state());
    return false;
  }
  mqtt.subscribe(topicOf("cmd").c_str(), 1);
  mqtt.subscribe(topicOf("pong").c_str(), 1);
  mqtt.subscribe("homebot/bot/status", 1);
  mqtt.subscribe("homebot/home/state", 1);
  publishAll();
  ping();
  Serial.println("MQTT connected");
  return true;
}

void setup() {
  Serial.begin(115200);
  pinMode(PIN_LIGHT, OUTPUT);
  pinMode(PIN_GATE, OUTPUT);
  digitalWrite(PIN_LIGHT, !RELAY_ON);
  digitalWrite(PIN_GATE, !RELAY_ON);
  pinMode(PIN_DOOR, INPUT_PULLUP);
  doorOpen = digitalRead(PIN_DOOR) == HIGH;
  doorSince = millis();

  size_t len = 0;
  if (mbedtls_base64_decode(key, sizeof key, &len, (const uint8_t*)DEVICE_KEY, strlen(DEVICE_KEY)) != 0 ||
      len != sizeof key) {
    Serial.println("DEVICE_KEY is not the 32-byte base64 key the bot showed");
    while (true) delay(1000);
  }
  base = String("homebot/dev/") + DEVICE_ID + "/";

  WiFi.mode(WIFI_STA);
  WiFi.setAutoReconnect(true);
  WiFi.begin(WIFI_SSID, WIFI_PASSWORD);
  configTime(0, 0, "pool.ntp.org", "time.google.com");  // UTC: the protocol uses unix time

  mqtt.setServer(MQTT_HOST, MQTT_PORT);
  mqtt.setCallback(onMessage);
  mqtt.setBufferSize(4096);  // the default 256 bytes is too small for the manifest
  mqtt.setKeepAlive(30);
}

void loop() {
  unsigned long now = millis();

  if (WiFi.status() == WL_CONNECTED) {
    if (!mqtt.connected()) {
      if (now - lastTry > 5000) {
        lastTry = now;
        connectMqtt();
      }
    } else {
      mqtt.loop();
      if (now - lastPing > 60000) ping();
    }
  }

  // The end of a pulse: the safety of the gate is the opener's own.
  if (gateUntil && (long)(now - gateUntil) >= 0) {
    digitalWrite(PIN_GATE, !RELAY_ON);
    gateUntil = 0;
  }

  // The reed switch, with 50 ms against bounce.
  bool open = digitalRead(PIN_DOOR) == HIGH;
  if (open != doorOpen && now - doorChangedAt > 50) {
    doorChangedAt = now;
    doorOpen = open;
    doorSince = now;
    leftOpenTold = false;
    if (mqtt.connected()) {
      publishState();
      if (open) notify("opened", "");
    }
  }
  if (doorOpen && !leftOpenTold && now - doorSince > LEFT_OPEN_MS && mqtt.connected()) {
    notify("left_open", "");
    leftOpenTold = true;
  }
}
