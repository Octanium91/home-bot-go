package devices

import (
	"context"
	"encoding/json"
	"os"
	"testing"
	"time"

	mqtt "github.com/eclipse/paho.mqtt.golang"

	"github.com/Octanium91/home-bot-go/internal/domain"
	"github.com/Octanium91/home-bot-go/internal/i18n"
)

// TestMQTTIntegration runs the hub against a real broker: the mqtt service
// of docker-compose.yml with a user homebot and a user gate-1.
//
//	TEST_MQTT_BOT=mqtt://homebot:<password>@127.0.0.1:1883
//	TEST_MQTT_DEVICE=mqtt://gate-1:<password>@127.0.0.1:1883
//
// The device registers, the bot sends a command and gets the result, and
// the ACL keeps the device off another device's topics.
func TestMQTTIntegration(t *testing.T) {
	botURL, devURL := os.Getenv("TEST_MQTT_BOT"), os.Getenv("TEST_MQTT_DEVICE")
	if botURL == "" || devURL == "" {
		t.Skip("TEST_MQTT_BOT / TEST_MQTT_DEVICE not set")
	}
	bot, err := ParseBroker(botURL)
	if err != nil {
		t.Fatal(err)
	}
	devBroker, err := ParseBroker(devURL)
	if err != nil {
		t.Fatal(err)
	}
	tr, err := i18n.New()
	if err != nil {
		t.Fatal(err)
	}
	devs := &memDevices{rows: map[int64]*domain.Device{}}
	journal := &memJournal{}
	grid := true
	hub := New(&domain.Repositories{Devices: devs, Journal: journal}, tr, &bot, Dial,
		func(context.Context) *HomeState { return &HomeState{Grid: &grid} }, nil)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { _ = hub.Run(ctx); close(done) }()
	defer func() { cancel(); <-done }()
	waitFor(t, "the bot to connect", func() bool { _, _, ok := hub.Broker(); return ok })

	v, enc, err := hub.Add(ctx, 1, devBroker.User, 1)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = hub.Remove(context.Background(), 1, v.ID) }()
	key, _ := DecodeKey(enc)
	id := devBroker.User

	// The device, as DEVICES.md tells it to behave.
	home := make(chan []byte, 4)
	opts := mqtt.NewClientOptions().AddBroker(devBroker.Server).SetClientID(id).
		SetUsername(devBroker.User).SetPassword(devBroker.Password).SetCleanSession(true).
		SetWill(Topic(id, KindStatus), StatusOffline, 1, true)
	dev := mqtt.NewClient(opts)
	if tok := dev.Connect(); !tok.WaitTimeout(10*time.Second) || tok.Error() != nil {
		t.Fatalf("device connect: %v", tok.Error())
	}
	defer dev.Disconnect(100)
	pub := func(kind string, retain bool, body []byte) {
		topic := Topic(id, kind)
		payload := body
		if kind != KindStatus {
			payload = Sign(key, topic, body)
		}
		if tok := dev.Publish(topic, 1, retain, payload); !tok.WaitTimeout(5*time.Second) || tok.Error() != nil {
			t.Fatalf("publish %s: %v", kind, tok.Error())
		}
	}
	dev.Subscribe(TopicHomeState, 1, func(_ mqtt.Client, m mqtt.Message) { home <- m.Payload() }).Wait()
	dev.Subscribe(Topic(id, KindCmd), 1, func(c mqtt.Client, m mqtt.Message) {
		body, ok := Open(key, m.Topic(), m.Payload())
		if !ok {
			return
		}
		var cmd Command
		_ = json.Unmarshal(body, &cmd)
		res, _ := json.Marshal(Result{V: 1, Req: cmd.Req, OK: true, Text: "pulsed"})
		topic := Topic(id, KindResult)
		c.Publish(topic, 1, false, Sign(key, topic, res))
	}).Wait()
	pub(KindStatus, true, []byte(StatusOnline))
	pub(KindManifest, true, []byte(gateManifest))
	pub(KindState, true, []byte(`{"v":1,"door":"closed"}`))
	waitFor(t, "the registration", func() bool {
		v, _ = hub.Get(1, v.ID)
		return v.Manifest != nil && v.Online && v.State["door"] == "closed"
	})

	select {
	case b := <-home:
		var st map[string]any
		if json.Unmarshal(b, &st) != nil || st["grid"] != true {
			t.Errorf("home state %s", b)
		}
	case <-time.After(5 * time.Second):
		t.Error("no home state (retained) for the device")
	}

	res, err := hub.Act(ctx, &domain.User{Role: domain.RoleSuperuser}, 1, v.ID, "pulse", nil)
	if err != nil || !res.OK || res.Text != "pulsed" {
		t.Fatalf("Act = %+v, %v", res, err)
	}

	// The test from the bot: the device answers it like any command.
	if res, _, err := hub.Check(ctx, &domain.User{Role: domain.RoleAdmin}, 1, v.ID); err != nil || res.Text != "pulsed" {
		t.Errorf("Check = %+v, %v", res, err)
	}

	// The device asks how the bot sees it.
	pongs := make(chan []byte, 2)
	dev.Subscribe(Topic(id, KindPong), 1, func(_ mqtt.Client, m mqtt.Message) { pongs <- m.Payload() }).Wait()
	pub(KindPing, false, []byte(`{"v":1,"req":"p1"}`))
	select {
	case b := <-pongs:
		body, ok := Open(key, Topic(id, KindPong), b)
		var p Pong
		if !ok || json.Unmarshal(body, &p) != nil || p.Req != "p1" || !p.Registered || !p.Online || p.StateAt == 0 {
			t.Errorf("pong %s (signed %v)", b, ok)
		}
	case <-time.After(5 * time.Second):
		t.Error("no pong")
	}

	// The ACL: the device may not write another device's state, nor the
	// state of the home. Mosquitto drops such a publish quietly.
	forged := Topic("gate-9", KindState)
	dev.Publish(forged, 1, false, Sign(key, forged, []byte(`{"v":1}`))).Wait()
	dev.Publish(TopicHomeState, 1, true, []byte(`{"v":1,"grid":false}`)).Wait()
	time.Sleep(300 * time.Millisecond)
	select {
	case b := <-home:
		t.Errorf("the device wrote the home state: %s", b)
	default:
	}

	// The last will: the device drops off, the bot sees it offline.
	dev.Disconnect(0) // a clean disconnect sends no will: say it the way the will would
	other := mqtt.NewClient(opts.SetClientID(id + "-x"))
	if tok := other.Connect(); tok.WaitTimeout(10*time.Second) && tok.Error() == nil {
		other.Publish(Topic(id, KindStatus), 1, true, StatusOffline).Wait()
		other.Disconnect(100)
	}
	waitFor(t, "offline", func() bool { v, _ = hub.Get(1, v.ID); return !v.Online })
}
