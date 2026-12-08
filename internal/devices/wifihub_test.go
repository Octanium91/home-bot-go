package devices

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/Octanium91/home-bot-go/internal/domain"
)

// fakeDriver is a Wi-Fi brand whose one device is a plug.
type fakeDriver struct {
	mu     sync.Mutex
	secret string
	on     bool
	down   bool
	silent bool
	reads  int
	acts   []string
	addrs  []string
}

func (f *fakeDriver) Brand() string { return BrandShelly }

func (f *fakeDriver) Discover(context.Context, *ScanEnv) ([]Found, error) { return nil, nil }

func (f *fakeDriver) Probe(context.Context, string) (Found, error) { return Found{}, ErrNotThis }

func (f *fakeDriver) Read(_ context.Context, cfg *Config, secret string) (*Manifest, map[string]any, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.reads++
	f.addrs = append(f.addrs, cfg.Addr)
	if f.down {
		return nil, nil, ErrUnreachable
	}
	if f.silent {
		return nil, nil, ErrSilent
	}
	if secret != f.secret {
		return nil, nil, ErrAuth
	}
	cfg.Version = "2"
	m := &Manifest{V: Version, Name: "Plug", Model: "SNPL", States: []StateDef{{ID: "on", Title: "On", Type: TypeBool}},
		Actions: []ActionDef{{ID: "turn_on", Title: "Turn on"}, {ID: "turn_off", Title: "Turn off"}}}
	return m, map[string]any{"on": f.on}, nil
}

func (f *fakeDriver) Act(_ context.Context, _ *Config, secret, action string, _ map[string]any) (Result, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.silent {
		return Result{}, ErrSilent
	}
	if secret != f.secret {
		return Result{}, ErrAuth
	}
	f.acts = append(f.acts, action)
	f.on = action == "turn_on"
	return Result{OK: true}, nil
}

func (f *fakeDriver) set(down bool) {
	f.mu.Lock()
	f.down = down
	f.mu.Unlock()
}

func (r *rig) addPlug(t *testing.T, drv *fakeDriver) View {
	t.Helper()
	r.hub.SetDrivers(drv)
	v, err := r.hub.AddWiFi(context.Background(), homeID,
		Config{Brand: BrandShelly, ID: "shellyplug-AB12", Addr: "10.0.0.5", Model: "SNPL"}, "pw", r.owner.ID)
	if err != nil {
		t.Fatal(err)
	}
	return v
}

func TestWiFiAdd(t *testing.T) {
	r := newRig(t)
	drv := &fakeDriver{secret: "pw"}
	r.hub.SetDrivers(drv)
	_, err := r.hub.AddWiFi(context.Background(), homeID, Config{Brand: BrandShelly, ID: "x1", Addr: "10.0.0.5"}, "wrong", r.owner.ID)
	if !errors.Is(err, ErrAuth) {
		t.Fatalf("a wrong secret: %v, want ErrAuth", err)
	}
	if len(r.devs.rows) != 0 {
		t.Fatal("a device refused was stored")
	}
	v := r.addPlug(t, drv)
	if v.DeviceID != "shelly-shellyplug-ab12" || !v.WiFi() || v.Kind != BrandShelly || v.Addr != "10.0.0.5" {
		t.Fatalf("view %+v", v)
	}
	if v.Manifest == nil || v.Manifest.Name != "Plug" || !v.Online || v.State["on"] != false {
		t.Fatalf("not read at once: %+v", v)
	}
	row := r.devs.rows[v.ID]
	var cfg Config
	if err := json.Unmarshal(row.Config, &cfg); err != nil || cfg.Version != "2" || row.Kind != BrandShelly || row.Key != "pw" {
		t.Fatalf("stored %+v / %s", row, row.Config)
	}
	if _, err := r.hub.AddWiFi(context.Background(), homeID, Config{Brand: BrandShelly, ID: "shellyplug-ab12", Addr: "10.0.0.9"}, "pw", r.owner.ID); !errors.Is(err, ErrTaken) {
		t.Fatalf("added twice: %v", err)
	}
	if _, err := r.hub.AddWiFi(context.Background(), homeID, Config{Brand: BrandTuya, ID: "x"}, "", r.owner.ID); !errors.Is(err, ErrUnsupported) {
		t.Fatalf("a brand without a driver: %v", err)
	}
	types := r.journal.types()
	if !slices.Contains(types, domain.EntryDeviceAdded) || !slices.Contains(types, domain.EntryDeviceOnline) {
		t.Fatalf("journal %v", types)
	}
}

func TestWiFiActAndPoll(t *testing.T) {
	r := newRig(t)
	drv := &fakeDriver{secret: "pw"}
	v := r.addPlug(t, drv)
	if _, err := r.hub.Act(context.Background(), r.helper, homeID, v.ID, "turn_on", nil); !errors.Is(err, ErrNotAllowed) {
		t.Fatalf("a helper without the right: %v", err)
	}
	res, err := r.hub.Act(context.Background(), r.owner, homeID, v.ID, "turn_on", nil)
	if err != nil || !res.OK {
		t.Fatalf("act: %+v %v", res, err)
	}
	got, _ := r.hub.Get(homeID, v.ID)
	if got.State["on"] != true {
		t.Fatalf("not read after the action: %v", got.State)
	}
	if len(r.broker.on(Topic(v.DeviceID, KindCmd))) != 0 {
		t.Fatal("a Wi-Fi action went to the broker")
	}

	// Three reads in a row fail: offline; one answers: online again.
	drv.set(true)
	for i := 0; i < offlineAfter; i++ {
		r.now = r.now.Add(pollOffline)
		r.hub.pollDue(context.Background())
		waitFor(t, "a poll", func() bool {
			r.hub.mu.Lock()
			defer r.hub.mu.Unlock()
			return !r.hub.devs[v.DeviceID].wifi.polling
		})
	}
	// The offline status is recorded right after the last poll clears
	// polling, outside the lock.
	waitFor(t, "offline after the reads failed", func() bool {
		got, _ := r.hub.Get(homeID, v.ID)
		return !got.Online
	})
	if _, _, err := r.hub.Check(context.Background(), r.owner, homeID, v.ID); !errors.Is(err, ErrNoAnswer) {
		t.Fatalf("check of a device down: %v", err)
	}
	drv.set(false)
	if res, _, err := r.hub.Check(context.Background(), r.helper, homeID, v.ID); err != nil || !res.OK {
		t.Fatalf("check: %+v %v", res, err)
	}
	if got, _ := r.hub.Get(homeID, v.ID); !got.Online {
		t.Fatal("not online after a check answered")
	}
	if _, err := r.hub.RenewKey(context.Background(), homeID, v.ID); !errors.Is(err, ErrUnsupported) {
		t.Fatalf("renew the key of a Wi-Fi device: %v", err)
	}
}

func TestWiFiSecretAndAddress(t *testing.T) {
	r := newRig(t)
	drv := &fakeDriver{secret: "pw"}
	v := r.addPlug(t, drv)
	drv.mu.Lock()
	drv.secret = "new"
	drv.mu.Unlock()
	r.now = r.now.Add(pollEvery)
	r.hub.pollDue(context.Background())
	waitFor(t, "the poll", func() bool {
		got, _ := r.hub.Get(homeID, v.ID)
		return !got.Online
	})
	if !slices.Contains(r.journal.types(), domain.EntryDeviceRejected) {
		t.Fatal("a refused key is not journaled")
	}
	if err := r.hub.SetSecret(context.Background(), homeID, v.ID, "bad"); !errors.Is(err, ErrAuth) {
		t.Fatalf("a wrong new secret: %v", err)
	}
	if err := r.hub.SetSecret(context.Background(), homeID, v.ID, "new"); err != nil {
		t.Fatal(err)
	}
	if r.devs.rows[v.ID].Key != "new" {
		t.Fatal("the new secret is not stored")
	}

	r.hub.Seen(context.Background(), []Found{{Brand: BrandShelly, ID: "shellyplug-AB12", Addr: "10.0.0.77"}, {Brand: BrandTuya, ID: "zz", Addr: "10.0.0.8"}})
	if got, _ := r.hub.Get(homeID, v.ID); got.Addr != "10.0.0.77" {
		t.Fatalf("address %q after a scan", got.Addr)
	}
	var cfg Config
	_ = json.Unmarshal(r.devs.rows[v.ID].Config, &cfg)
	if cfg.Addr != "10.0.0.77" {
		t.Fatalf("stored address %q", cfg.Addr)
	}

	// After a restart the device comes back from the database.
	h2 := New(r.repos, r.tr, nil, nil, nil, nil)
	h2.SetDrivers(drv)
	if err := h2.Load(context.Background()); err != nil {
		t.Fatal(err)
	}
	got, ok := h2.Get(homeID, v.ID)
	if !ok || !got.WiFi() || got.Addr != "10.0.0.77" || got.Manifest == nil {
		t.Fatalf("loaded %+v", got)
	}
	if err := h2.Remove(context.Background(), homeID, v.ID); err != nil {
		t.Fatal(err)
	}
}

// A device that answers its address but not the call (a lost answer, or a
// Xiaomi token that changed) is a wrong key only after offlineAfter reads
// in a row, or at once where a key was just typed.
func TestWiFiSilent(t *testing.T) {
	r := newRig(t)
	drv := &fakeDriver{secret: "pw"}
	v := r.addPlug(t, drv)
	poll := func() {
		r.now = r.now.Add(pollOffline)
		r.hub.pollDue(context.Background())
		waitFor(t, "a poll", func() bool {
			r.hub.mu.Lock()
			defer r.hub.mu.Unlock()
			return !r.hub.devs[v.DeviceID].wifi.polling
		})
	}
	drv.mu.Lock()
	drv.silent = true
	drv.mu.Unlock()
	poll()
	r.hub.mu.Lock()
	next := r.hub.devs[v.DeviceID].wifi.next.Sub(r.now)
	r.hub.mu.Unlock()
	if got, _ := r.hub.Get(homeID, v.ID); !got.Online || slices.Contains(r.journal.types(), domain.EntryDeviceRejected) || next != pollEvery {
		t.Fatalf("one silent read: online %v, journal %v, next in %v", got.Online, r.journal.types(), next)
	}
	if _, err := r.hub.Act(context.Background(), r.owner, homeID, v.ID, "turn_on", nil); !errors.Is(err, ErrNoAnswer) {
		t.Fatalf("act on a silent device: %v", err)
	}
	if err := r.hub.SetSecret(context.Background(), homeID, v.ID, "typed"); !errors.Is(err, ErrAuth) {
		t.Fatalf("a typed key the device is silent to: %v", err)
	}
	for i := 1; i < offlineAfter; i++ {
		poll()
	}
	// The poll is done once polling is cleared; the rejection and the
	// offline status are recorded right after it, outside the lock.
	waitFor(t, "the device rejected and offline", func() bool {
		got, _ := r.hub.Get(homeID, v.ID)
		return !got.Online && slices.Contains(r.journal.types(), domain.EntryDeviceRejected)
	})
}

func TestWiFiDeviceID(t *testing.T) {
	for in, want := range map[[2]string]string{
		{"tuya", "bf1234567890abcdefgh12"}:     "tuya-bf1234567890abcdefgh12",
		{"shelly", "ShellyPlus1-A8032AB12345"}: "shelly-shellyplus1-a8032ab12345",
		{"xiaomi", "123456789"}:                "xiaomi-123456789",
		{"tasmota", "AA:BB:CC:DD:EE:FF"}:       "tasmota-aa-bb-cc-dd-ee-ff",
		{"yeelight", "0x000000000f1e2d3c"}:     "yeelight-0x000000000f1e2d3c",
		{"sonoff", "--10000abcde--"}:           "sonoff-10000abcde",
	} {
		got := WiFiDeviceID(in[0], in[1])
		if got != want || !ValidID(got) {
			t.Errorf("WiFiDeviceID(%q, %q) = %q, want %q", in[0], in[1], got, want)
		}
	}
	// Too long: the start and a hash; ids that differ only in the last
	// digit of a MAC stay apart.
	a, b := WiFiDeviceID("shelly", "shellyplus1pm-a8032ab12340"), WiFiDeviceID("shelly", "shellyplus1pm-a8032ab12341")
	if a == b || len(a) != 32 || !ValidID(a) || !ValidID(b) || !strings.HasPrefix(a, "shelly-shellyplus1pm-a8-") {
		t.Errorf("long ids %q, %q", a, b)
	}
	if again := WiFiDeviceID("shelly", "shellyplus1pm-a8032ab12340"); again != a {
		t.Errorf("not stable: %q, %q", a, again)
	}
}
