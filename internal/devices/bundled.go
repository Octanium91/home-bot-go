package devices

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	mqtt "github.com/eclipse/paho.mqtt.golang"
)

// Bundled is the MQTT broker that comes with the bot (the mqtt service of
// docker-compose.yml): the bot keeps its users over the broker's dynamic
// security API ($CONTROL/dynamic-security/v1) as its admin, whose password
// the broker writes at its start into a file only the bot reads. The bot
// logs in as BotUser with the role BotRole (everything under homebot/);
// every device as its id with DeviceRole (its own topics only, §10 of
// docs/DEVICES.md).
type Bundled struct {
	// PasswordFile holds the admin's password.
	PasswordFile string
	// Addrs are where the broker may be (host:port), tried in order: the
	// service's name on the compose network, the loopback with host
	// networking.
	Addrs []string
	// connect opens an admin connection (tests replace it).
	connect func(ctx context.Context, addr, password string) (controller, error)
}

// The names the bot keeps in the bundled broker.
const (
	AdminUser  = "admin"
	BotUser    = "homebot"
	BotRole    = "homebot-bot"
	DeviceRole = "homebot-device"
)

// ErrNoBundled: the bundled broker is not there (no password file) or does
// not answer.
var ErrNoBundled = errors.New("devices: the bundled broker is not available")

// NewBundled is the bundled broker whose admin password is in file.
func NewBundled(file string, addrs []string) *Bundled {
	return &Bundled{PasswordFile: file, Addrs: addrs, connect: dialControl}
}

// Available reports whether the bundled broker's password is there.
func (b *Bundled) Available() bool {
	_, err := b.password()
	return err == nil
}

func (b *Bundled) password() (string, error) {
	if b == nil || b.PasswordFile == "" {
		return "", ErrNoBundled
	}
	raw, err := os.ReadFile(b.PasswordFile)
	if err != nil {
		return "", fmt.Errorf("%w: %v", ErrNoBundled, err)
	}
	pw := strings.TrimSpace(string(raw))
	if pw == "" {
		return "", ErrNoBundled
	}
	return pw, nil
}

// admin connects as the admin to the first address that answers.
func (b *Bundled) admin(ctx context.Context) (controller, string, error) {
	pw, err := b.password()
	if err != nil {
		return nil, "", err
	}
	var errs []error
	for _, addr := range b.Addrs {
		c, err := b.connect(ctx, addr, pw)
		if err == nil {
			return c, addr, nil
		}
		errs = append(errs, fmt.Errorf("%s: %w", addr, err))
	}
	return nil, "", fmt.Errorf("%w: %w", ErrNoBundled, errors.Join(errs...))
}

// The ACLs of the roles. publishClientReceive and unsubscribe are allowed
// by default, publishClientSend and subscribe denied.
var (
	botACLs = []dynACL{
		{"publishClientSend", "homebot/#"},
		{"subscribePattern", "homebot/#"},
	}
	deviceACLs = []dynACL{
		{"publishClientSend", "homebot/dev/%u/" + KindManifest},
		{"publishClientSend", "homebot/dev/%u/" + KindState},
		{"publishClientSend", "homebot/dev/%u/" + KindStatus},
		{"publishClientSend", "homebot/dev/%u/" + KindResult},
		{"publishClientSend", "homebot/dev/%u/" + KindNotify},
		{"publishClientSend", "homebot/dev/%u/" + KindPing},
		{"subscribePattern", "homebot/dev/%u/" + KindCmd},
		{"subscribePattern", "homebot/dev/%u/" + KindPong},
		{"subscribePattern", TopicHomeState},
		{"subscribePattern", TopicBotStatus},
	}
)

type dynACL struct{ kind, topic string }

// roleCommands create a role and its ACLs (both kept if there).
func roleCommands(role string, acls []dynACL) []dynCmd {
	cmds := []dynCmd{{"command": "createRole", "rolename": role}}
	for _, a := range acls {
		cmds = append(cmds, dynCmd{"command": "addRoleACL", "rolename": role, "acltype": a.kind,
			"topic": a.topic, "allow": true, "priority": 0})
	}
	return cmds
}

// clientCommands make user a client with password and role, enabled,
// whether or not it was there.
func clientCommands(user, password, role string) []dynCmd {
	roles := []map[string]any{{"rolename": role, "priority": 0}}
	return []dynCmd{
		{"command": "createClient", "username": user, "password": password, "roles": roles},
		// One that was there: its password and its role set anew (adding
		// a role it has is an error).
		{"command": "modifyClient", "username": user, "password": password, "roles": roles},
		{"command": "enableClient", "username": user},
	}
}

// Enable makes the roles and the bot's user with a new password, lets the
// devices log in again, and returns the address the bot logs in with
// (mqtt://homebot:<password>@host:port).
func (b *Bundled) Enable(ctx context.Context, deviceIDs []string) (string, error) {
	c, addr, err := b.admin(ctx)
	if err != nil {
		return "", err
	}
	defer c.close()
	pw, err := newPassword(24)
	if err != nil {
		return "", err
	}
	cmds := roleCommands(BotRole, botACLs)
	cmds = append(cmds, roleCommands(DeviceRole, deviceACLs)...)
	cmds = append(cmds, clientCommands(BotUser, pw, BotRole)...)
	for _, id := range deviceIDs {
		cmds = append(cmds, dynCmd{"command": "enableClient", "username": id})
	}
	if err := run(ctx, c, cmds); err != nil {
		return "", err
	}
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return "", err
	}
	return "mqtt://" + BotUser + ":" + pw + "@" + net.JoinHostPort(host, port), nil
}

// Disable keeps the bot and the devices out of the bundled broker (those
// connected are dropped); Enable lets them in again.
func (b *Bundled) Disable(ctx context.Context, deviceIDs []string) error {
	c, _, err := b.admin(ctx)
	if err != nil {
		return err
	}
	defer c.close()
	cmds := []dynCmd{{"command": "disableClient", "username": BotUser}}
	for _, id := range deviceIDs {
		cmds = append(cmds, dynCmd{"command": "disableClient", "username": id})
	}
	return run(ctx, c, cmds)
}

// SetDevice makes the device's user with a new password (the old one, if
// any, stops working) and returns the password.
func (b *Bundled) SetDevice(ctx context.Context, deviceID string) (string, error) {
	c, _, err := b.admin(ctx)
	if err != nil {
		return "", err
	}
	defer c.close()
	pw, err := newPassword(16)
	if err != nil {
		return "", err
	}
	cmds := roleCommands(DeviceRole, deviceACLs)
	cmds = append(cmds, clientCommands(deviceID, pw, DeviceRole)...)
	if err := run(ctx, c, cmds); err != nil {
		return "", err
	}
	return pw, nil
}

// RemoveDevice deletes the device's user; one that is not there is fine.
func (b *Bundled) RemoveDevice(ctx context.Context, deviceID string) error {
	c, _, err := b.admin(ctx)
	if err != nil {
		return err
	}
	defer c.close()
	return run(ctx, c, []dynCmd{{"command": "deleteClient", "username": deviceID}})
}

// newPassword is n random bytes, URL-safe base64.
func newPassword(n int) (string, error) {
	buf := make([]byte, n)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(buf), nil
}

// dynCmd is one command of the dynamic security API.
type dynCmd map[string]any

// dynResult is the broker's answer to a command ("" error: done).
type dynResult struct {
	Command     string `json:"command"`
	Error       string `json:"error"`
	Correlation string `json:"correlationData"`
}

// controller sends commands to the dynamic security API.
type controller interface {
	do(ctx context.Context, cmds []dynCmd) ([]dynResult, error)
	close()
}

// run sends cmds; an error is one the commands are not meant to meet: a
// thing to make that is there already, a thing to drop or let in that is
// not.
func run(ctx context.Context, c controller, cmds []dynCmd) error {
	results, err := c.do(ctx, cmds)
	if err != nil {
		return err
	}
	for _, r := range results {
		if r.Error == "" || harmless(r) {
			continue
		}
		return fmt.Errorf("devices: the broker refused %s: %s", r.Command, r.Error)
	}
	return nil
}

func harmless(r dynResult) bool {
	e := strings.ToLower(r.Error)
	switch r.Command {
	case "createRole", "createClient", "addRoleACL":
		return strings.Contains(e, "already")
	case "enableClient", "disableClient", "deleteClient":
		return strings.Contains(e, "not found")
	}
	return false
}

// The topics of the dynamic security API.
const (
	dynTopic     = "$CONTROL/dynamic-security/v1"
	dynResponses = dynTopic + "/response"
)

// controlTimeout bounds a connection and an answer of the broker.
const controlTimeout = 10 * time.Second

// pahoControl is an admin connection of the Eclipse Paho client.
type pahoControl struct {
	c       mqtt.Client
	mu      sync.Mutex
	waiting map[string]chan []dynResult
	seq     int
	prefix  string
}

// dialControl connects as the admin and listens to the answers.
func dialControl(ctx context.Context, addr, password string) (controller, error) {
	id, err := newPassword(6)
	if err != nil {
		return nil, err
	}
	p := &pahoControl{waiting: map[string]chan []dynResult{}, prefix: "homebot-" + id + "-"}
	opts := mqtt.NewClientOptions().
		AddBroker("tcp://" + addr).
		SetClientID("homebot-admin-" + id).
		SetUsername(AdminUser).
		SetPassword(password).
		SetCleanSession(true).
		SetAutoReconnect(false).
		SetConnectRetry(false).
		SetConnectTimeout(controlTimeout)
	p.c = mqtt.NewClient(opts)
	if err := wait(ctx, p.c.Connect()); err != nil {
		return nil, err
	}
	if err := wait(ctx, p.c.Subscribe(dynResponses, 1, p.answer)); err != nil {
		p.c.Disconnect(100)
		return nil, err
	}
	return p, nil
}

// wait waits for a token within controlTimeout and ctx.
func wait(ctx context.Context, t mqtt.Token) error {
	select {
	case <-t.Done():
		return t.Error()
	case <-time.After(controlTimeout):
		return errors.New("devices: the broker did not answer")
	case <-ctx.Done():
		return ctx.Err()
	}
}

// answer hands a response to the request it answers (by the correlation
// data of its first command; another admin's are not ours).
func (p *pahoControl) answer(_ mqtt.Client, m mqtt.Message) {
	var body struct {
		Responses []dynResult `json:"responses"`
	}
	if json.Unmarshal(m.Payload(), &body) != nil || len(body.Responses) == 0 {
		return
	}
	key, _, _ := strings.Cut(body.Responses[0].Correlation, ":")
	p.mu.Lock()
	ch := p.waiting[key]
	delete(p.waiting, key)
	p.mu.Unlock()
	if ch != nil {
		ch <- body.Responses
	}
}

// do sends the commands as one request and waits for its answer.
func (p *pahoControl) do(ctx context.Context, cmds []dynCmd) ([]dynResult, error) {
	p.mu.Lock()
	p.seq++
	key := p.prefix + strconv.Itoa(p.seq)
	ch := make(chan []dynResult, 1)
	p.waiting[key] = ch
	p.mu.Unlock()
	defer func() {
		p.mu.Lock()
		delete(p.waiting, key)
		p.mu.Unlock()
	}()
	for i, c := range cmds {
		c["correlationData"] = key + ":" + strconv.Itoa(i)
	}
	payload, err := json.Marshal(map[string]any{"commands": cmds})
	if err != nil {
		return nil, err
	}
	if err := wait(ctx, p.c.Publish(dynTopic, 1, false, payload)); err != nil {
		return nil, err
	}
	select {
	case r := <-ch:
		return r, nil
	case <-time.After(controlTimeout):
		return nil, errors.New("devices: the broker did not answer the commands")
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (p *pahoControl) close() { p.c.Disconnect(100) }
