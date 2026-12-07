// Package tuya controls Tuya (Smart Life) Wi-Fi devices on the home network
// with their local protocol, versions 3.1 to 3.5, as tinytuya
// (github.com/jasonacox/tinytuya) speaks it. A device is known by its id and
// its local key, which come from tinytuya's devices.json (ParseDevicesJSON)
// or, for the id, from a scan; the key is the secret of the device.
package tuya

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/Octanium91/home-bot-go/internal/devices"
)

// Driver is the driver of Tuya devices.
type Driver struct {
	now   func() time.Time
	nonce func(n int) []byte
}

// New returns the driver.
func New() *Driver { return &Driver{now: time.Now, nonce: randomBytes} }

// Brand returns devices.BrandTuya.
func (d *Driver) Brand() string { return devices.BrandTuya }

// Probe always returns devices.ErrNotThis: a Tuya device tells nothing at
// its address without its id and local key, which come from devices.json or
// a scan.
func (d *Driver) Probe(_ context.Context, _ string) (devices.Found, error) {
	return devices.Found{}, devices.ErrNotThis
}

// The keys of Config.Extra the driver uses.
const (
	extraVersion  = "version"  // the protocol version, when Config.Version has none
	extraCategory = "category" // the Tuya category ("cz", "dj", ...)
	extraProduct  = "product_id"
	extraDevType  = "dev_type" // "device22" for devices that want the data points named
	extraDPS      = "dps"      // the data points a device22 has, "1,2,3"
)

// The versions tried, in order, when a device's version is unknown.
var tryVersions = []string{"3.3", "3.4", "3.5", "3.1"}

// version returns the protocol version of cfg, "" when unknown.
func version(cfg *devices.Config) string {
	v := strings.TrimSpace(cfg.Version)
	if v == "" && cfg.Extra != nil {
		v = strings.TrimSpace(cfg.Extra[extraVersion])
	}
	if f, err := strconv.ParseFloat(v, 64); err == nil {
		v = strconv.FormatFloat(f, 'f', 1, 64)
	}
	return v
}

func setExtra(cfg *devices.Config, k, v string) {
	if cfg.Extra == nil {
		cfg.Extra = map[string]string{}
	}
	cfg.Extra[k] = v
}

// open connects to the device of cfg with the secret. When its version is
// unknown the versions are tried in turn and the one that works is kept in
// cfg.Version.
func (d *Driver) open(ctx context.Context, cfg *devices.Config, secret string, do func(*session) error) error {
	if _, ok := ctx.Deadline(); !ok {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, defaultTimeout)
		defer cancel()
	}
	if strings.TrimSpace(cfg.Addr) == "" {
		return fmt.Errorf("tuya: no address: %w", devices.ErrUnreachable)
	}
	dev22 := cfg.Extra != nil && cfg.Extra[extraDevType] == "device22"
	v := version(cfg)
	if v != "" {
		if !supported(v) {
			return fmt.Errorf("tuya: protocol %s: %w", v, devices.ErrUnsupported)
		}
		return d.attempt(ctx, cfg, v, secret, dev22, do)
	}
	var auth error
	err := errors.New("tuya: no protocol version answered")
	for i, v := range tryVersions {
		dl, _ := ctx.Deadline()
		left := time.Until(dl) / time.Duration(len(tryVersions)-i)
		actx, cancel := context.WithTimeout(ctx, left)
		err = d.attempt(actx, cfg, v, secret, dev22, do)
		cancel()
		if err == nil {
			cfg.Version = v
			return nil
		}
		if errors.Is(err, devices.ErrAuth) && auth == nil {
			auth = err
		}
		if ctx.Err() != nil || !errors.Is(err, devices.ErrAuth) && !errors.Is(err, devices.ErrUnreachable) {
			break
		}
		if errors.Is(err, errConnect) {
			// The address takes no connection at all.
			break
		}
	}
	if auth != nil {
		return auth
	}
	return err
}

func (d *Driver) attempt(ctx context.Context, cfg *devices.Config, v, secret string, dev22 bool, do func(*session) error) error {
	s, err := d.dial(ctx, cfg.Addr, cfg.ID, v, secret, dev22)
	if err != nil {
		return err
	}
	defer s.close()
	return do(s)
}

// The ranges of data points asked of a device22 without a mapping, as
// tinytuya's detect_available_dps asks them.
var dev22Ranges = [][2]int{{2, 11}, {11, 21}, {21, 31}, {50, 61}, {61, 71}, {100, 111}, {111, 121}, {121, 131}, {131, 141}}

// readDPS queries the data points, switching to the device22 way when the
// device asks for it.
func (d *Driver) readDPS(s *session, cfg *devices.Config) (map[string]any, error) {
	if !s.dev22 {
		dps, err := s.query(nil)
		if !errors.Is(err, errDevice22) {
			return dps, err
		}
		s.dev22 = true
		setExtra(cfg, extraDevType, "device22")
	}
	var want []string
	if m := parseMapping(cfg.Mapping); len(m) > 0 {
		for _, x := range m {
			want = append(want, x.dp)
		}
	} else if cfg.Extra != nil && cfg.Extra[extraDPS] != "" {
		want = strings.Split(cfg.Extra[extraDPS], ",")
	}
	if len(want) > 0 {
		return s.query(want)
	}
	// Ask range by range, with data point 1 every time.
	all := map[string]any{}
	for _, r := range dev22Ranges {
		w := []string{"1"}
		for i := r[0]; i < r[1]; i++ {
			w = append(w, strconv.Itoa(i))
		}
		dps, err := s.query(w)
		if err != nil {
			return nil, err
		}
		for k, v := range dps {
			all[k] = v
		}
	}
	nums := dpNums(all)
	list := make([]string, len(nums))
	for i, n := range nums {
		list[i] = strconv.Itoa(n)
	}
	setExtra(cfg, extraDPS, strings.Join(list, ","))
	return all, nil
}

// Read connects with the local key and returns what the device is and its
// state.
func (d *Driver) Read(ctx context.Context, cfg *devices.Config, secret string) (*devices.Manifest, map[string]any, error) {
	var dps map[string]any
	err := d.open(ctx, cfg, secret, func(s *session) error {
		var err error
		dps, err = d.readDPS(s, cfg)
		return err
	})
	if err != nil {
		return nil, nil, err
	}
	p, err := planFor(cfg, dps)
	if err != nil {
		return nil, nil, err
	}
	return p.manifest(cfg), p.values(dps), nil
}

// Act sets the data points of an action of the manifest Read made. A device
// without a mapping is queried first, so the manifest is made as Read made
// it.
func (d *Driver) Act(ctx context.Context, cfg *devices.Config, secret, action string, params map[string]any) (devices.Result, error) {
	mapped := len(parseMapping(cfg.Mapping)) > 0
	err := d.open(ctx, cfg, secret, func(s *session) error {
		var dps map[string]any
		if !mapped {
			var err error
			if dps, err = d.readDPS(s, cfg); err != nil {
				return err
			}
		}
		p, err := planFor(cfg, dps)
		if err != nil {
			return err
		}
		a, ok := p.action(action)
		if !ok {
			return fmt.Errorf("tuya: no action %q: %w", action, devices.ErrParam)
		}
		return s.control(a.set(params))
	})
	if err != nil {
		return devices.Result{}, err
	}
	return devices.Result{OK: true}, nil
}
