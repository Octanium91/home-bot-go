//go:build loadtest

package simmqtt

import (
	"context"
	"encoding/json"
	"os"
	"sync"
	"testing"
	"time"

	mqtt "github.com/eclipse/paho.mqtt.golang"

	"github.com/Octanium91/home-bot-go/internal/devices"
)

// TestBroker runs a boiler against a real broker. It needs
// HB_LOAD_MQTT (e.g. tcp://127.0.0.1:18831) and a device login
// HB_LOAD_MQTT_USER (a device id) / HB_LOAD_MQTT_PASSWORD. With the bot's
// login HB_LOAD_MQTT_BOT_USER / HB_LOAD_MQTT_BOT_PASSWORD the test plays
// the bot too: it checks the manifest, sends a command and home states
// (not retained).
func TestBroker(t *testing.T) {
	addr, user := os.Getenv("HB_LOAD_MQTT"), os.Getenv("HB_LOAD_MQTT_USER")
	if addr == "" || user == "" {
		t.Skip("HB_LOAD_MQTT and HB_LOAD_MQTT_USER not set")
	}
	key, _ := devices.NewKey()
	seed := uint64(1)
	for Unanswered(seed, 0) {
		seed++
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	d, err := Start(ctx, Spec{ID: user, Class: ClassBoiler, Key: key, Password: os.Getenv("HB_LOAD_MQTT_PASSWORD"), Broker: addr, Seed: seed})
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	st := d.Stats()
	if !st.Connected || st.StatesSent < 1 || st.PingsSent < 1 || st.PublishErrors != 0 {
		t.Fatalf("after start: %+v", st)
	}

	botUser := os.Getenv("HB_LOAD_MQTT_BOT_USER")
	if botUser == "" {
		return
	}
	var mu sync.Mutex
	got := map[string][]byte{}
	opts := mqtt.NewClientOptions().AddBroker(addr).SetClientID("simmqtt-test-bot").
		SetUsername(botUser).SetPassword(os.Getenv("HB_LOAD_MQTT_BOT_PASSWORD")).SetCleanSession(true)
	bot := mqtt.NewClient(opts)
	if tok := bot.Connect(); !tok.WaitTimeout(10*time.Second) || tok.Error() != nil {
		t.Fatalf("bot connect: %v", tok.Error())
	}
	defer bot.Disconnect(100)
	tok := bot.Subscribe("homebot/dev/"+user+"/+", 1, func(_ mqtt.Client, m mqtt.Message) {
		_, kind, _ := devices.ParseTopic(m.Topic())
		mu.Lock()
		got[kind] = append([]byte(nil), m.Payload()...)
		mu.Unlock()
	})
	if !tok.WaitTimeout(10*time.Second) || tok.Error() != nil {
		t.Fatalf("bot subscribe: %v", tok.Error())
	}
	waitFor(t, "the manifest", func() bool {
		mu.Lock()
		defer mu.Unlock()
		body, ok := devices.Open(key, devices.Topic(user, devices.KindManifest), got[devices.KindManifest])
		if !ok {
			return false
		}
		_, err := devices.ParseManifest(body)
		return err == nil
	})

	// A retained home state of the broker may say anything: start from a
	// grid that is on.
	sendHome := func(grid bool) {
		hs, _ := json.Marshal(devices.HomeState{V: 1, TS: time.Now().Unix(), Grid: &grid})
		bot.Publish(devices.TopicHomeState, 1, false, hs).WaitTimeout(5 * time.Second)
	}
	sendHome(true)
	waitFor(t, "the home state", func() bool {
		hs := d.Stats().HomeStates
		return len(hs) > 0 && hs[len(hs)-1].Grid != nil && *hs[len(hs)-1].Grid
	})

	now := time.Now()
	cmd, _ := json.Marshal(devices.Command{V: 1, Req: "test0001", Action: "power", Params: map[string]any{"on": false},
		TS: now.Unix(), Exp: now.Add(30 * time.Second).Unix(), By: "owner"})
	topic := devices.Topic(user, devices.KindCmd)
	bot.Publish(topic, 1, false, devices.Sign(key, topic, cmd)).WaitTimeout(5 * time.Second)
	waitFor(t, "the result", func() bool {
		mu.Lock()
		defer mu.Unlock()
		body, ok := devices.Open(key, devices.Topic(user, devices.KindResult), got[devices.KindResult])
		var r devices.Result
		return ok && json.Unmarshal(body, &r) == nil && r.Req == "test0001" && r.OK
	})
	if st := d.Stats(); len(st.Commands) != 1 || !st.Commands[0].Answered || st.Heating {
		t.Fatalf("after the command: %+v", st)
	}

	// On again, then the grid goes and comes back.
	now = time.Now()
	cmd, _ = json.Marshal(devices.Command{V: 1, Req: "test0002", Action: "power", Params: map[string]any{"on": true},
		TS: now.Unix(), Exp: now.Add(30 * time.Second).Unix(), By: "owner"})
	bot.Publish(topic, 1, false, devices.Sign(key, topic, cmd)).WaitTimeout(5 * time.Second)
	waitFor(t, "heating on", func() bool { return d.Stats().Heating })
	base := len(d.Stats().Switches)
	for i, grid := range []bool{false, true} {
		sendHome(grid)
		waitFor(t, "the switch", func() bool {
			st := d.Stats()
			return len(st.Switches) == base+i+1 && !st.Switches[base+i].Published.IsZero() && st.Heating == grid
		})
	}
}

func waitFor(t *testing.T, what string, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if ok() {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("no %s in 10 s", what)
}
