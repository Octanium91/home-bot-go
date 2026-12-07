package devices

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	mqtt "github.com/eclipse/paho.mqtt.golang"

	"github.com/Octanium91/home-bot-go/internal/domain"
	"github.com/Octanium91/home-bot-go/internal/i18n"
)

// TestMQTTIntegration runs the hub against a real broker: the mqtt service
// of docker-compose.yml, whose admin's password is given:
//
//	TEST_MQTT_ADMIN=mqtt://admin:<password>@127.0.0.1:1883
//
// The bot turns the bundled broker on and makes the device's login, the
// device registers, the bot sends a command and gets the result, the role
// keeps the device off another device's topics, and switched off the
// broker lets nobody in.
func TestMQTTIntegration(t *testing.T) {
	adminURL := os.Getenv("TEST_MQTT_ADMIN")
	if adminURL == "" {
		t.Skip("TEST_MQTT_ADMIN not set")
	}
	admin, err := ParseBroker(adminURL)
	if err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(t.TempDir(), "password")
	if err := os.WriteFile(file, []byte(admin.Password), 0o600); err != nil {
		t.Fatal(err)
	}
	bundled := NewBundled(file, []string{"nowhere.invalid:1883", admin.Host})
	const id = "gate-1"
	botURL, err := bundled.Enable(context.Background(), []string{id})
	if err != nil {
		t.Fatalf("Enable: %v", err)
	}
	bot, err := ParseBroker(botURL)
	if err != nil {
		t.Fatal(err)
	}
	devPassword, err := bundled.SetDevice(context.Background(), id)
	if err != nil {
		t.Fatalf("SetDevice: %v", err)
	}
	devBroker := Broker{Server: "tcp://" + admin.Host, Host: admin.Host, User: id, Password: devPassword}
	defer func() { _ = bundled.RemoveDevice(context.Background(), id) }()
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

	v, enc, err := hub.Add(ctx, 1, id, 1)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = hub.Remove(context.Background(), 1, v.ID) }()
	key, _ := DecodeKey(enc)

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

	// The device may not read another device's commands.
	spy := mqtt.NewClient(mqtt.NewClientOptions().AddBroker(devBroker.Server).SetClientID(id + "-spy").
		SetUsername(id).SetPassword(devPassword))
	if tok := spy.Connect(); !tok.WaitTimeout(10*time.Second) || tok.Error() != nil {
		t.Fatalf("spy connect: %v", tok.Error())
	}
	spied := make(chan string, 1)
	spy.Subscribe(Topic("gate-9", KindCmd), 1, func(_ mqtt.Client, m mqtt.Message) { spied <- m.Topic() }).Wait()
	sender := mqtt.NewClient(mqtt.NewClientOptions().AddBroker(bot.Server).SetClientID("homebot-test").
		SetUsername(bot.User).SetPassword(bot.Password))
	if tok := sender.Connect(); !tok.WaitTimeout(10*time.Second) || tok.Error() != nil {
		t.Fatalf("sender connect: %v", tok.Error())
	}
	sender.Publish(Topic("gate-9", KindCmd), 1, false, []byte("x")).Wait()
	sender.Disconnect(100)
	select {
	case topic := <-spied:
		t.Errorf("the device read %s", topic)
	case <-time.After(500 * time.Millisecond):
	}
	spy.Disconnect(100)

	// Switched off, the broker lets neither the device nor the bot in; a
	// new password of the device locks the old one out.
	login := func(user, password string) error {
		c := mqtt.NewClient(mqtt.NewClientOptions().AddBroker(devBroker.Server).SetClientID(user + "-try").
			SetUsername(user).SetPassword(password).SetConnectRetry(false).SetAutoReconnect(false))
		tok := c.Connect()
		if !tok.WaitTimeout(10 * time.Second) {
			return errors.New("timed out")
		}
		if tok.Error() == nil {
			c.Disconnect(100)
		}
		return tok.Error()
	}
	if err := bundled.Disable(context.Background(), []string{id}); err != nil {
		t.Fatal(err)
	}
	if login(id, devPassword) == nil || login(BotUser, bot.Password) == nil {
		t.Error("logged in while switched off")
	}
	if _, err := bundled.Enable(context.Background(), []string{id}); err != nil {
		t.Fatal(err)
	}
	if err := login(id, devPassword); err != nil {
		t.Errorf("the device after switching on: %v", err)
	}
	newPassword, err := bundled.SetDevice(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	if login(id, devPassword) == nil || login(id, newPassword) != nil {
		t.Error("the old password still works or the new one does not")
	}
}
