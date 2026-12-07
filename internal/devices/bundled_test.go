package devices

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// fakeControl answers the commands as a broker would, with the errors
// given by command name.
type fakeControl struct {
	sent   [][]dynCmd
	errs   map[string]string
	closed int
}

func (f *fakeControl) do(_ context.Context, cmds []dynCmd) ([]dynResult, error) {
	f.sent = append(f.sent, cmds)
	out := make([]dynResult, 0, len(cmds))
	for _, c := range cmds {
		name, _ := c["command"].(string)
		out = append(out, dynResult{Command: name, Error: f.errs[name]})
	}
	return out, nil
}

func (f *fakeControl) close() { f.closed++ }

func newFakeBundled(t *testing.T, ctl *fakeControl, down ...string) (*Bundled, *[]string) {
	t.Helper()
	file := filepath.Join(t.TempDir(), "password")
	if err := os.WriteFile(file, []byte("adminpw\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	var tried []string
	b := &Bundled{PasswordFile: file, Addrs: []string{"mqtt:1883", "127.0.0.1:1883"},
		connect: func(_ context.Context, addr, pw string) (controller, error) {
			tried = append(tried, addr+" "+pw)
			for _, d := range down {
				if d == addr {
					return nil, errors.New("no such host")
				}
			}
			return ctl, nil
		}}
	return b, &tried
}

func commands(cmds []dynCmd, name string) []dynCmd {
	var out []dynCmd
	for _, c := range cmds {
		if c["command"] == name {
			out = append(out, c)
		}
	}
	return out
}

func TestBundledEnable(t *testing.T) {
	ctl := &fakeControl{errs: map[string]string{"createRole": "Role already exists", "createClient": "Client already exists",
		"addRoleACL": "ACL with this topic already exists", "enableClient": "Client not found"}}
	b, tried := newFakeBundled(t, ctl, "mqtt:1883")
	if !b.Available() {
		t.Fatal("not available")
	}
	addr, err := b.Enable(context.Background(), []string{"gate-1"})
	if err != nil {
		t.Fatal(err)
	}
	// With host networking the service's name does not resolve: the
	// loopback answers.
	if len(*tried) != 2 || (*tried)[1] != "127.0.0.1:1883 adminpw" {
		t.Errorf("tried %v", *tried)
	}
	br, err := ParseBroker(addr)
	if err != nil || br.User != BotUser || len(br.Password) < 30 || br.Host != "127.0.0.1:1883" {
		t.Errorf("address %q: %+v %v", addr, br, err)
	}
	cmds := ctl.sent[0]
	if roles := commands(cmds, "createRole"); len(roles) != 2 || roles[0]["rolename"] != BotRole || roles[1]["rolename"] != DeviceRole {
		t.Errorf("roles %v", roles)
	}
	var own bool
	for _, c := range commands(cmds, "addRoleACL") {
		if c["rolename"] == DeviceRole && c["topic"] == "homebot/dev/%u/state" && c["acltype"] == "publishClientSend" {
			own = true
		}
		if c["rolename"] == DeviceRole && strings.Contains(c["topic"].(string), "#") {
			t.Errorf("a device may use a wildcard: %v", c)
		}
	}
	if !own {
		t.Error("a device may not publish its state")
	}
	if pw := commands(cmds, "modifyClient"); len(pw) != 1 || pw[0]["username"] != BotUser || pw[0]["password"] != br.Password {
		t.Errorf("password %v", pw)
	}
	if en := commands(cmds, "enableClient"); len(en) != 2 || en[1]["username"] != "gate-1" {
		t.Errorf("enabled %v", en)
	}
	if ctl.closed != 1 {
		t.Errorf("closed %d", ctl.closed)
	}

	// A refusal that is not harmless is an error.
	ctl.errs["modifyClient"] = "Not authorised"
	if _, err := b.Enable(context.Background(), nil); err == nil || !strings.Contains(err.Error(), "modifyClient") {
		t.Errorf("refused: %v", err)
	}
}

func TestBundledDevices(t *testing.T) {
	ctl := &fakeControl{errs: map[string]string{"deleteClient": "Client not found"}}
	b, _ := newFakeBundled(t, ctl)
	ctx := context.Background()
	pw, err := b.SetDevice(ctx, "gate-1")
	if err != nil || len(pw) < 20 {
		t.Fatalf("SetDevice: %q %v", pw, err)
	}
	cmds := ctl.sent[0]
	if c := commands(cmds, "createClient"); len(c) != 1 || c[0]["username"] != "gate-1" || c[0]["password"] != pw {
		t.Errorf("client %v", c)
	}
	if r := commands(cmds, "modifyClient"); len(r) != 1 || r[0]["roles"].([]map[string]any)[0]["rolename"] != DeviceRole {
		t.Errorf("role %v", r)
	}
	if again, _ := b.SetDevice(ctx, "gate-1"); again == pw {
		t.Error("the same password twice")
	}
	if err := b.RemoveDevice(ctx, "gate-9"); err != nil {
		t.Errorf("remove one not there: %v", err)
	}
	if err := b.Disable(ctx, []string{"gate-1"}); err != nil {
		t.Fatal(err)
	}
	if d := commands(ctl.sent[len(ctl.sent)-1], "disableClient"); len(d) != 2 || d[0]["username"] != BotUser {
		t.Errorf("disabled %v", d)
	}
}

func TestBundledUnavailable(t *testing.T) {
	b := NewBundled(filepath.Join(t.TempDir(), "nope"), []string{"mqtt:1883"})
	if b.Available() {
		t.Error("available without the password")
	}
	if _, err := b.Enable(context.Background(), nil); !errors.Is(err, ErrNoBundled) {
		t.Errorf("Enable: %v", err)
	}
	ctl := &fakeControl{}
	down, _ := newFakeBundled(t, ctl, "mqtt:1883", "127.0.0.1:1883")
	if _, err := down.SetDevice(context.Background(), "gate-1"); !errors.Is(err, ErrNoBundled) {
		t.Errorf("down: %v", err)
	}
}
