//go:build loadtest

package simmqtt

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"strings"
	"time"

	"github.com/Octanium91/home-bot-go/internal/devices"
)

// Trigger runs a bad citizen's event for dur (or until ctx or the device
// ends) and returns when it is over; for the other classes it returns at
// once. After a wrong-key event the device publishes its manifest and
// state again with the right key.
func (d *Device) Trigger(ctx context.Context, dur time.Duration) {
	if d.spec.Class != ClassBad || dur <= 0 {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, dur)
	defer cancel()
	stop := context.AfterFunc(d.ctx, cancel)
	defer stop()
	d.mu.Lock()
	d.st.Triggers++
	d.mu.Unlock()
	switch d.spec.Bad {
	case BadFlood:
		d.every(ctx, FloodEvery, d.flood)
	case BadWrongKey:
		d.mu.Lock()
		d.wrong = true
		d.mu.Unlock()
		n := 0
		d.every(ctx, BadEvery, func() {
			n++
			d.wrongKeyOnce(n)
		})
		d.mu.Lock()
		d.wrong = false
		d.mu.Unlock()
		if d.ctx.Err() == nil {
			d.publishAll()
		}
	case BadOversize:
		n := 0
		d.every(ctx, BadEvery, func() {
			n++
			d.oversizeOnce(n)
		})
	case BadForeignResult:
		d.every(ctx, ForeignEvery, d.foreignResult)
	case BadNotifyStorm:
		d.every(ctx, StormEvery, func() {
			d.notify("alarm", "Storm")
			d.badSent()
		})
	}
}

// every runs f at once and then every interval until ctx is done; a slow
// f drops ticks rather than queueing them.
func (d *Device) every(ctx context.Context, interval time.Duration, f func()) {
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		f()
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

func (d *Device) badSent() {
	d.mu.Lock()
	d.st.BadSent++
	d.mu.Unlock()
}

// flood publishes the next state of the sequence.
func (d *Device) flood() {
	d.mu.Lock()
	body := d.m.nextSeq()
	d.mu.Unlock()
	_ = d.publishState(body)
	d.badSent()
}

// wrongKeyOnce publishes a state signed with the wrong key (every third
// one unsigned), and every fifth time a ping signed with it.
func (d *Device) wrongKeyOnce(n int) {
	d.mu.Lock()
	body := d.m.state()
	d.mu.Unlock()
	topic := devices.Topic(d.spec.ID, devices.KindState)
	payload := devices.Sign(d.key(), topic, body)
	if n%3 == 0 {
		payload = body
	}
	_ = d.send(topic, true, payload)
	d.badSent()
	if n%5 == 1 {
		d.ping()
		d.badSent()
	}
}

// OversizeBody is a body of kind over devices.MaxMessageBytes: valid JSON
// of that kind with a long "pad" field.
func OversizeBody(kind string, n int) []byte {
	pad := strings.Repeat("x", devices.MaxMessageBytes+256)
	var v any
	switch kind {
	case devices.KindNotify:
		v = map[string]any{"v": devices.Version, "id": "alarm", "text": "oversize", "pad": pad}
	case devices.KindResult:
		v = map[string]any{"v": devices.Version, "req": randomReq(), "ok": true, "pad": pad}
	default:
		v = map[string]any{"v": devices.Version, "relay": false, "seq": n, "pad": pad}
	}
	b, _ := json.Marshal(v)
	return b
}

// oversizeOnce sends an oversized state, notification or result in turn.
func (d *Device) oversizeOnce(n int) {
	kind := []string{devices.KindState, devices.KindNotify, devices.KindResult}[n%3]
	_ = d.signed(kind, false, OversizeBody(kind, n))
	d.badSent()
}

// foreignResult publishes a result for a command the device never got.
func (d *Device) foreignResult() {
	body, _ := json.Marshal(devices.Result{V: devices.Version, Req: randomReq(), OK: true, Text: "not yours"})
	_ = d.signed(devices.KindResult, false, body)
	d.badSent()
}

// randomReq is a req like the bot's: 8 random bytes in hex.
func randomReq() string {
	b := make([]byte, 8)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}
