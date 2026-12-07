package devices

// wifihub.go keeps the Wi-Fi devices (driver.go): the hub polls each one
// through its brand's driver, stores what it is and its state like a
// device's own messages, and sends its actions through the driver.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/Octanium91/home-bot-go/internal/domain"
)

// Timings of the Wi-Fi devices.
const (
	// pollTick is how often the hub looks for devices due a poll.
	pollTick = 5 * time.Second
	// pollEvery is how often a device that answers is read; pollOffline
	// one that does not.
	pollEvery   = 30 * time.Second
	pollOffline = 2 * time.Minute
	// pollTimeout bounds one read; addTimeout the first one, which may
	// fetch the description of the model (a Xiaomi MIoT spec); actTimeout
	// one action.
	pollTimeout = 15 * time.Second
	addTimeout  = 40 * time.Second
	actTimeout  = ResultTimeout
	// offlineAfter is how many reads in a row may fail before the device
	// is offline (a refused key makes it offline at once).
	offlineAfter = 3
)

// wifiState is what the hub keeps of a Wi-Fi device besides its record.
type wifiState struct {
	cfg     Config
	secret  string
	misses  int
	next    time.Time
	polling bool
}

// SetDrivers sets the drivers of the Wi-Fi devices; call it before Load.
func (h *Hub) SetDrivers(drivers ...Driver) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.drivers = map[string]Driver{}
	for _, d := range drivers {
		h.drivers[d.Brand()] = d
	}
}

// Drivers returns the drivers, in the order of Brands.
func (h *Hub) Drivers() []Driver {
	h.mu.Lock()
	defer h.mu.Unlock()
	var out []Driver
	for _, b := range Brands {
		if d, ok := h.drivers[b]; ok {
			out = append(out, d)
		}
	}
	return out
}

func (h *Hub) driver(brand string) (Driver, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	d, ok := h.drivers[brand]
	return d, ok
}

// loadWiFi makes the hub's device of a stored Wi-Fi device.
func loadWiFi(d *domain.Device) (*device, error) {
	var cfg Config
	if len(d.Config) > 0 {
		if err := json.Unmarshal(d.Config, &cfg); err != nil {
			return nil, fmt.Errorf("devices: the config of %s: %w", d.DeviceID, err)
		}
	}
	if cfg.Brand == "" {
		cfg.Brand = d.Kind
	}
	return &device{d: d, rejected: map[string]time.Time{}, wifi: &wifiState{cfg: cfg, secret: d.Key}}, nil
}

// runPolls reads the Wi-Fi devices that are due until ctx is done.
func (h *Hub) runPolls(ctx context.Context) {
	t := time.NewTicker(pollTick)
	defer t.Stop()
	for {
		h.pollDue(ctx)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// pollDue starts a read of every Wi-Fi device due one and not being read.
func (h *Hub) pollDue(ctx context.Context) {
	now := h.now()
	var due []*device
	h.mu.Lock()
	for _, d := range h.devs {
		if w := d.wifi; w != nil && !w.polling && !now.Before(w.next) {
			w.polling = true
			due = append(due, d)
		}
	}
	h.mu.Unlock()
	for _, d := range due {
		go func() {
			defer func() {
				if r := recover(); r != nil {
					h.log.Error("devices: a driver panicked", "device", d.d.DeviceID, "panic", r)
					h.mu.Lock()
					d.wifi.polling, d.wifi.next = false, h.now().Add(pollOffline)
					h.mu.Unlock()
				}
			}()
			h.poll(ctx, d)
		}()
	}
}

// poll reads one Wi-Fi device and keeps what it read.
func (h *Hub) poll(ctx context.Context, dev *device) {
	_, _, err := h.readWiFi(ctx, dev)
	now := h.now()
	h.mu.Lock()
	w := dev.wifi
	w.polling = false
	if err == nil {
		w.misses = 0
		w.next = now.Add(pollEvery)
	} else {
		w.misses++
		w.next = now.Add(pollEvery)
		if errors.Is(err, ErrSilent) && w.misses >= offlineAfter {
			// Silent every time: the key, not a lost answer.
			err = typedKey(err)
		}
		if w.misses >= offlineAfter || errors.Is(err, ErrAuth) {
			w.next = now.Add(pollOffline)
		}
	}
	misses := w.misses
	h.mu.Unlock()
	switch {
	case err == nil:
		h.status(ctx, dev, StatusOnline)
	case errors.Is(err, ErrAuth):
		h.reject(ctx, dev, "read", "key refused")
		h.status(ctx, dev, StatusOffline)
	default:
		if ctx.Err() != nil {
			return
		}
		h.log.Debug("devices: a Wi-Fi device did not answer", "device", dev.d.DeviceID, "misses", misses, "err", err)
		if misses >= offlineAfter {
			h.status(ctx, dev, StatusOffline)
		}
	}
}

// readWiFi reads a Wi-Fi device with its driver and keeps the manifest,
// the state and the config when they changed.
func (h *Hub) readWiFi(ctx context.Context, dev *device) (*Manifest, map[string]any, error) {
	h.mu.Lock()
	cfg, secret := cloneConfig(dev.wifi.cfg), dev.wifi.secret
	h.mu.Unlock()
	drv, ok := h.driver(cfg.Brand)
	if !ok {
		return nil, nil, fmt.Errorf("devices: no driver for %q", cfg.Brand)
	}
	rctx, cancel := context.WithTimeout(ctx, pollTimeout)
	defer cancel()
	m, st, err := drv.Read(rctx, &cfg, secret)
	if err != nil {
		return nil, nil, err
	}
	h.keepConfig(ctx, dev, cfg)
	body, err := json.Marshal(m)
	if err != nil {
		return nil, nil, err
	}
	h.manifest(ctx, dev, body)
	if st == nil {
		st = map[string]any{}
	}
	if sb, err := json.Marshal(st); err == nil {
		h.state(ctx, dev, sb)
	}
	return m, st, nil
}

// keepConfig stores the config the driver changed.
func (h *Hub) keepConfig(ctx context.Context, dev *device, cfg Config) {
	body, err := json.Marshal(cfg)
	if err != nil {
		return
	}
	h.mu.Lock()
	same := bytes.Equal(body, dev.d.Config)
	if !same {
		dev.wifi.cfg, dev.d.Config = cfg, body
	}
	h.mu.Unlock()
	if same {
		return
	}
	if err := h.repos.Devices.SetConfig(ctx, dev.d.ID, body); err != nil {
		h.log.Warn("devices: store the config", "device", dev.d.DeviceID, "err", err)
	}
}

func cloneConfig(c Config) Config {
	out := c
	if c.Extra != nil {
		out.Extra = make(map[string]string, len(c.Extra))
		for k, v := range c.Extra {
			out.Extra[k] = v
		}
	}
	out.Mapping = slices.Clone(c.Mapping)
	return out
}

// AddWiFi adds a Wi-Fi device to the home: it reads it first with the
// secret, so a wrong key (ErrAuth) or a device that does not answer is
// told before anything is stored.
func (h *Hub) AddWiFi(ctx context.Context, homeID int64, cfg Config, secret string, by int64) (View, error) {
	drv, ok := h.driver(cfg.Brand)
	if !ok {
		return View{}, ErrUnsupported
	}
	taken := func(id string) bool {
		h.mu.Lock()
		defer h.mu.Unlock()
		_, ok := h.devs[WiFiDeviceID(cfg.Brand, id)]
		return ok
	}
	if cfg.ID != "" && taken(cfg.ID) {
		return View{}, ErrTaken
	}
	rctx, cancel := context.WithTimeout(ctx, addTimeout)
	defer cancel()
	work := cloneConfig(cfg)
	if _, _, err := drv.Read(rctx, &work, secret); err != nil {
		return View{}, typedKey(err)
	}
	// The id as the driver knows it once it read the device (a Tasmota
	// with a password tells its MAC only then).
	if work.ID == "" {
		work.ID = work.Addr
	}
	deviceID := WiFiDeviceID(work.Brand, work.ID)
	if !ValidID(deviceID) {
		return View{}, fmt.Errorf("%w: device id", domain.ErrValidation)
	}
	if work.ID != cfg.ID && taken(work.ID) {
		return View{}, ErrTaken
	}
	body, err := json.Marshal(work)
	if err != nil {
		return View{}, err
	}
	d := &domain.Device{HomeID: homeID, DeviceID: deviceID, Kind: cfg.Brand, Key: secret, Config: body, CreatedBy: by}
	if err := h.repos.Devices.Create(ctx, d); err != nil {
		if errors.Is(err, domain.ErrValidation) {
			return View{}, ErrTaken
		}
		return View{}, err
	}
	dev := &device{d: d, rejected: map[string]time.Time{}, wifi: &wifiState{cfg: work, secret: secret, polling: true}}
	h.mu.Lock()
	h.devs[deviceID] = dev
	h.mu.Unlock()
	h.record(ctx, dev, domain.EntryDeviceAdded, map[string]any{"brand": cfg.Brand, "model": Clean(work.Model, 40)})
	// The first read again, now that it is kept: manifest, state, online.
	h.poll(ctx, dev)
	h.mu.Lock()
	v := dev.view()
	h.mu.Unlock()
	return v, nil
}

// SetSecret gives a Wi-Fi device another secret (a new Tuya key after it
// was paired again, a new token or password), read with it first.
func (h *Hub) SetSecret(ctx context.Context, homeID, id int64, secret string) error {
	h.mu.Lock()
	dev := h.find(homeID, id)
	var cfg Config
	if dev != nil && dev.wifi != nil {
		cfg = cloneConfig(dev.wifi.cfg)
	}
	h.mu.Unlock()
	if dev == nil || dev.wifi == nil {
		return domain.ErrNotFound
	}
	drv, ok := h.driver(cfg.Brand)
	if !ok {
		return ErrUnsupported
	}
	rctx, cancel := context.WithTimeout(ctx, addTimeout)
	defer cancel()
	if _, _, err := drv.Read(rctx, &cfg, secret); err != nil {
		return typedKey(err)
	}
	if err := h.repos.Devices.SetKey(ctx, id, secret); err != nil {
		return err
	}
	h.mu.Lock()
	dev.wifi.secret, dev.d.Key = secret, secret
	dev.wifi.next = time.Time{}
	h.mu.Unlock()
	h.record(ctx, dev, domain.EntryDeviceKeyRenewed, nil)
	h.keepConfig(ctx, dev, cfg)
	return nil
}

// Seen takes what a scan found: a Wi-Fi device of the bot found at another
// address (the router gave it another one) is read there from now on.
func (h *Hub) Seen(ctx context.Context, found []Found) {
	for _, f := range found {
		if f.Addr == "" {
			continue
		}
		h.mu.Lock()
		dev := h.devs[WiFiDeviceID(f.Brand, f.ID)]
		var cfg Config
		moved := dev != nil && dev.wifi != nil && dev.wifi.cfg.Brand == f.Brand && dev.wifi.cfg.Addr != f.Addr
		if moved {
			cfg = cloneConfig(dev.wifi.cfg)
			cfg.Addr = f.Addr
			dev.wifi.next = time.Time{}
		}
		h.mu.Unlock()
		if moved {
			h.log.Info("devices: a Wi-Fi device has another address", "device", dev.d.DeviceID)
			h.keepConfig(ctx, dev, cfg)
		}
	}
}

// actWiFi sends an action to a Wi-Fi device through its driver and reads
// the device again after it.
func (h *Hub) actWiFi(ctx context.Context, dev *device, actor *domain.User, action string, values map[string]any) (Result, error) {
	h.mu.Lock()
	cfg, secret := cloneConfig(dev.wifi.cfg), dev.wifi.secret
	h.mu.Unlock()
	by := "helper"
	if actor.Role == domain.RoleSuperuser {
		by = "owner"
	}
	details := map[string]any{"action": action, "params": values, "by": by}
	if id := scheduleFrom(ctx); id != 0 {
		details["schedule"] = id
	}
	drv, ok := h.driver(cfg.Brand)
	if !ok {
		details["error"] = "no driver"
		h.record(ctx, dev, domain.EntryDeviceAction, details)
		return Result{}, ErrUnsupported
	}
	actx, cancel := context.WithTimeout(ctx, actTimeout)
	defer cancel()
	start := time.Now()
	r, err := drv.Act(actx, &cfg, secret, action, values)
	if err != nil {
		details["error"] = err.Error()
		h.record(ctx, dev, domain.EntryDeviceAction, details)
		if errors.Is(err, ErrAuth) {
			h.reject(ctx, dev, "act", "key refused")
		}
		if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, ErrUnreachable) || errors.Is(err, ErrSilent) {
			return Result{}, ErrNoAnswer
		}
		return Result{}, err
	}
	r.Text = Clean(r.Text, MaxText)
	details["ok"], details["text"], details["ms"] = r.OK, r.Text, time.Since(start).Milliseconds()
	h.record(ctx, dev, domain.EntryDeviceAction, details)
	h.keepConfig(ctx, dev, cfg)
	h.mu.Lock()
	polling := dev.wifi.polling
	if !polling {
		dev.wifi.polling = true
	}
	h.mu.Unlock()
	if !polling {
		// Read it now, so the card shows what the action did.
		h.poll(ctx, dev)
	}
	return r, nil
}

// checkWiFi is the test of a Wi-Fi device: one read, timed.
func (h *Hub) checkWiFi(ctx context.Context, dev *device) (Result, time.Duration, error) {
	start := time.Now()
	h.mu.Lock()
	mine := !dev.wifi.polling
	if mine {
		dev.wifi.polling = true
	}
	h.mu.Unlock()
	_, _, err := h.readWiFi(ctx, dev)
	if mine {
		h.mu.Lock()
		dev.wifi.polling = false
		if err == nil {
			dev.wifi.misses, dev.wifi.next = 0, h.now().Add(pollEvery)
		}
		h.mu.Unlock()
		if err == nil {
			h.status(ctx, dev, StatusOnline)
		}
	}
	took := time.Since(start)
	details := map[string]any{"ms": took.Milliseconds()}
	if err != nil {
		details["error"] = err.Error()
	} else {
		details["ok"] = true
	}
	h.record(ctx, dev, domain.EntryDeviceChecked, details)
	switch {
	case err == nil:
		return Result{OK: true}, took, nil
	case errors.Is(err, ErrAuth):
		return Result{}, 0, err
	case errors.Is(err, ErrUnreachable), errors.Is(err, ErrSilent), errors.Is(err, context.DeadlineExceeded):
		return Result{}, 0, ErrNoAnswer
	}
	return Result{}, 0, err
}

// typedKey makes a silent device a refused key where a key was just typed
// or the device stayed silent offlineAfter times in a row (ErrSilent).
func typedKey(err error) error {
	if errors.Is(err, ErrSilent) && !errors.Is(err, ErrAuth) {
		return fmt.Errorf("%w: %w", ErrAuth, err)
	}
	return err
}
