//go:build loadtest

package scenario

import (
	"context"
	"fmt"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Octanium91/home-bot-go/internal/loadtest/faketg"
)

// chat plays the people through the stand-in (the dialogue steps of
// e2e/e2e_test.go): it queues their messages and button presses and waits
// for what the bot answers.
type chat struct {
	tg *faketg.Server
	// mid numbers the messages a press is made on: a callback may name any
	// message, and a fresh number per press lets the bot's edits be told
	// apart.
	mid atomic.Int64

	mu     sync.Mutex
	errors []string
}

func newChat(tg *faketg.Server) *chat {
	c := &chat{tg: tg}
	c.mid.Store(50_000_000)
	return c
}

func (c *chat) note(format string, args ...any) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.errors) < 200 {
		c.errors = append(c.errors, fmt.Sprintf(format, args...))
	}
}

// Problems are the steps of the people that did not go as expected.
func (c *chat) Problems() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]string(nil), c.errors...)
}

// wait returns the first entry after since for chat that matches.
func (c *chat) wait(ctx context.Context, since int, chatID int64, timeout time.Duration, match func(faketg.Entry) bool) (faketg.Entry, error) {
	deadline := time.Now().Add(timeout)
	seen := since
	for {
		for _, e := range c.tg.Log(seen) {
			seen = e.Seq
			if e.ChatID == chatID && e.Status == 200 && match(e) {
				return e, nil
			}
		}
		if time.Now().After(deadline) {
			return faketg.Entry{}, fmt.Errorf("no answer within %s", timeout)
		}
		select {
		case <-ctx.Done():
			return faketg.Entry{}, ctx.Err()
		case <-time.After(100 * time.Millisecond):
		}
	}
}

func sent(e faketg.Entry) bool { return e.Method == "sendMessage" }

func editOf(mid int) func(faketg.Entry) bool {
	return func(e faketg.Entry) bool {
		return strings.HasPrefix(e.Method, "editMessage") && e.MessageID == mid
	}
}

// send sends text from a person and waits for a new message of the bot.
func (c *chat) send(ctx context.Context, from int64, text string, timeout time.Duration, match func(faketg.Entry) bool) (faketg.Entry, error) {
	since := c.tg.Seq()
	c.tg.Send(from, text, "en")
	if match == nil {
		match = sent
	}
	return c.wait(ctx, since, from, timeout, match)
}

// press presses data on a fresh message and waits for the bot's edit of
// it (or another entry when match is given).
func (c *chat) press(ctx context.Context, from int64, data string, timeout time.Duration, match func(faketg.Entry) bool) (faketg.Entry, int, error) {
	mid := int(c.mid.Add(1))
	since := c.tg.Seq()
	c.tg.Press(from, mid, data, "en")
	if match == nil {
		match = editOf(mid)
	}
	e, err := c.wait(ctx, since, from, timeout, match)
	return e, mid, err
}

// pressOn presses data on message mid.
func (c *chat) pressOn(ctx context.Context, from int64, mid int, data string, timeout time.Duration, match func(faketg.Entry) bool) (faketg.Entry, error) {
	since := c.tg.Seq()
	c.tg.Press(from, mid, data, "en")
	if match == nil {
		match = editOf(mid)
	}
	return c.wait(ctx, since, from, timeout, match)
}

var (
	reKey      = regexp.MustCompile(`Its key:\s+(\S+)`)
	rePassword = regexp.MustCompile(`password:\s+(\S+)`)
)

// addMQTT adds an own device through the chat (📡 Devices → ➕ → own
// device → its id) and returns the key and the broker password the bot
// shows once.
func (c *chat) addMQTT(ctx context.Context, owner int64, id string) (key, password string, err error) {
	if _, _, err := c.press(ctx, owner, "wf:mqtt", 30*time.Second, nil); err != nil {
		return "", "", fmt.Errorf("add %s: the prompt: %w", id, err)
	}
	e, err := c.send(ctx, owner, id, 30*time.Second, func(e faketg.Entry) bool {
		return sent(e) && strings.Contains(e.Text, "Its key:")
	})
	if err != nil {
		return "", "", fmt.Errorf("add %s: %w", id, err)
	}
	k, p := reKey.FindStringSubmatch(e.Text), rePassword.FindStringSubmatch(e.Text)
	if k == nil || p == nil {
		return "", "", fmt.Errorf("add %s: no key or password in the answer", id)
	}
	return k[1], p[1], nil
}

// addByAddress adds a Wi-Fi device by its address: the brand, the address,
// then its secret when the bot asks for one. It returns the bot's last
// text.
func (c *chat) addByAddress(ctx context.Context, owner int64, brand, addr, secretValue string) (string, error) {
	if _, _, err := c.press(ctx, owner, "wf:pb:"+brand, 30*time.Second, nil); err != nil {
		return "", fmt.Errorf("the address prompt: %w", err)
	}
	card, err := c.send(ctx, owner, addr, 60*time.Second, func(e faketg.Entry) bool {
		_, a := e.Find("wf:a:")
		_, k := e.Find("wf:k:")
		return strings.HasPrefix(e.Method, "editMessage") && (a || k || strings.Contains(e.Text, "answered"))
	})
	if err != nil {
		return "", fmt.Errorf("the probe of %s: %w", addr, err)
	}
	if b, ok := card.Find("wf:a:"); ok {
		e, err := c.pressOn(ctx, owner, card.MessageID, b.Data, 60*time.Second, func(e faketg.Entry) bool {
			return e.MessageID == card.MessageID && !strings.Contains(e.Text, "⏳") && e.Text != card.Text
		})
		if err == nil && !strings.Contains(e.Text, "is added") {
			err = fmt.Errorf("%s at %s not added: %s", brand, addr, firstLine(e.Text))
		}
		return e.Text, err
	}
	b, ok := card.Find("wf:k:")
	if !ok {
		return card.Text, fmt.Errorf("%s at %s: %s", brand, addr, firstLine(card.Text))
	}
	if _, err := c.pressOn(ctx, owner, card.MessageID, b.Data, 30*time.Second, nil); err != nil {
		return "", fmt.Errorf("the secret prompt: %w", err)
	}
	e, err := c.send(ctx, owner, secretValue, 60*time.Second, func(e faketg.Entry) bool {
		return strings.HasPrefix(e.Method, "editMessage") && !strings.Contains(e.Text, "⏳")
	})
	if err != nil {
		return "", fmt.Errorf("adding %s: %w", addr, err)
	}
	if !strings.Contains(e.Text, "is added") {
		return e.Text, fmt.Errorf("%s at %s not added: %s", brand, addr, firstLine(e.Text))
	}
	return e.Text, nil
}

// tuyaImport sends tinytuya's devices.json (as text) and returns the bot's
// summary.
func (c *chat) tuyaImport(ctx context.Context, owner int64, data string) (string, error) {
	if _, _, err := c.press(ctx, owner, "wf:tuya", 30*time.Second, nil); err != nil {
		return "", fmt.Errorf("the devices.json prompt: %w", err)
	}
	e, err := c.send(ctx, owner, data, 90*time.Second, func(e faketg.Entry) bool {
		return strings.Contains(e.Text, "devices.json is taken")
	})
	if err != nil {
		return "", err
	}
	return e.Text, nil
}

// setSecret gives a device of the home another secret.
func (c *chat) setSecret(ctx context.Context, owner int64, dbID int64, value string) (string, error) {
	if _, _, err := c.press(ctx, owner, fmt.Sprintf("wf:sec:%d", dbID), 30*time.Second, nil); err != nil {
		return "", fmt.Errorf("the key prompt: %w", err)
	}
	e, err := c.send(ctx, owner, value, 60*time.Second, func(e faketg.Entry) bool {
		return strings.HasPrefix(e.Method, "editMessage") && !strings.Contains(e.Text, "⏳")
	})
	if err != nil {
		return "", err
	}
	return e.Text, nil
}

func firstLine(s string) string {
	s, _, _ = strings.Cut(s, "\n")
	if len(s) > 120 {
		s = s[:120]
	}
	return s
}
