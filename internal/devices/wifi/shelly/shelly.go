// Package shelly is the driver of Shelly devices on the home network:
// Gen1 over its HTTP API (GET /status, /relay/N, /roller/N, /light/N with
// basic auth), Gen2 and later over JSON-RPC (POST /rpc with SHA-256 digest
// auth). Both answer GET /shelly without auth, which tells them apart.
//
// Docs: https://shelly-api-docs.shelly.cloud/gen1/ and
// https://shelly-api-docs.shelly.cloud/gen2/.
//
// The secret is the device's password. Gen2 devices have one user,
// "admin"; a Gen1 device's user is set by its owner, so for Gen1 a secret
// "user:password" names the user too (a secret without ":" is the
// password of "admin").
package shelly

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Octanium91/home-bot-go/internal/devices"
)

// Driver talks to Shelly devices.
type Driver struct {
	client *http.Client
	// probeTimeout bounds one /shelly of a scan.
	probeTimeout time.Duration
	// webPort is where the hosts of ScanEnv.WebHosts are asked.
	webPort int
	// parallel bounds the hosts probed at once.
	parallel int
}

// New returns the driver.
func New() *Driver {
	return &Driver{client: &http.Client{}, probeTimeout: 1500 * time.Millisecond, webPort: 80, parallel: 32}
}

// Brand returns devices.BrandShelly.
func (d *Driver) Brand() string { return devices.BrandShelly }

// callTimeout bounds a call whose ctx has no deadline.
const callTimeout = 8 * time.Second

func bound(ctx context.Context) (context.Context, context.CancelFunc) {
	if _, ok := ctx.Deadline(); ok {
		return context.WithCancel(ctx)
	}
	return context.WithTimeout(ctx, callTimeout)
}

// maxBody bounds what is read of an answer.
const maxBody = 1 << 20

// ident is the answer of GET /shelly of both generations.
type ident struct {
	// Gen2+.
	ID     string `json:"id"`
	Gen    int    `json:"gen"`
	Model  string `json:"model"`
	Ver    string `json:"ver"`
	App    string `json:"app"`
	AuthEn bool   `json:"auth_en"`
	Name   string `json:"name"`
	// Gen1.
	Type string `json:"type"`
	Auth bool   `json:"auth"`
	FW   string `json:"fw"`
	// Both.
	MAC string `json:"mac"`
}

// identify asks addr's /shelly.
func (d *Driver) identify(ctx context.Context, addr string) (devices.Found, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+addr+"/shelly", nil)
	if err != nil {
		return devices.Found{}, devices.ErrNotThis
	}
	resp, err := d.client.Do(req)
	if err != nil {
		return devices.Found{}, unreachable(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, maxBody))
	if resp.StatusCode != http.StatusOK {
		return devices.Found{}, devices.ErrNotThis
	}
	var id ident
	if json.Unmarshal(body, &id) != nil {
		return devices.Found{}, devices.ErrNotThis
	}
	f := devices.Found{Brand: devices.BrandShelly, Addr: addr}
	switch {
	case id.Gen >= 2 && id.ID != "":
		f.ID, f.Model, f.Name, f.Version = id.ID, id.Model, id.Name, id.Ver
		if f.Model == "" {
			f.Model = id.App
		}
		f.Extra = map[string]string{"gen": strconv.Itoa(id.Gen)}
		if id.AuthEn {
			f.Need = devices.NeedPassword
		}
	case id.Type != "" && id.MAC != "":
		f.ID, f.Model, f.Version = id.MAC, id.Type, id.FW
		f.Extra = map[string]string{"gen": "1"}
		if id.Auth {
			f.Need = devices.NeedPassword
		}
	default:
		return devices.Found{}, devices.ErrNotThis
	}
	return f, nil
}

// unreachable tells a device that did not answer from the ctx ending.
func unreachable(err error) error {
	if errors.Is(err, context.Canceled) {
		return err
	}
	return fmt.Errorf("%w: %v", devices.ErrUnreachable, err)
}

// Probe tells whether a Shelly answers at addr.
func (d *Driver) Probe(ctx context.Context, addr string) (devices.Found, error) {
	ctx, cancel := bound(ctx)
	defer cancel()
	return d.identify(ctx, strings.TrimSpace(addr))
}

// Discover finds the Shellies mDNS announced and those of the hosts with
// port 80 open that answer /shelly.
func (d *Driver) Discover(ctx context.Context, env *devices.ScanEnv) ([]devices.Found, error) {
	var (
		mu    sync.Mutex
		found []devices.Found
		ids   = map[string]bool{}
		addrs = map[string]bool{}
	)
	add := func(f devices.Found) {
		mu.Lock()
		defer mu.Unlock()
		if ids[f.ID] {
			return
		}
		ids[f.ID] = true
		addrs[f.Addr] = true
		found = append(found, f)
	}
	if env != nil && env.Services != nil {
		var cands []string
		for _, s := range env.Services(ctx) {
			if !s.Addr.IsValid() || !strings.HasPrefix(strings.ToLower(s.Instance), "shelly") {
				continue
			}
			if s.Type != "_shelly._tcp" && s.Type != "_http._tcp" {
				continue
			}
			a := s.Addr.String()
			if s.Port != 0 && s.Port != 80 {
				a = net.JoinHostPort(a, strconv.Itoa(s.Port))
			}
			cands = append(cands, a)
		}
		d.probeAll(ctx, dedupe(cands), add)
	}
	if env != nil && env.WebHosts != nil {
		var cands []string
		for _, h := range env.WebHosts(ctx) {
			a := d.webAddr(h)
			mu.Lock()
			seen := addrs[a]
			mu.Unlock()
			if !seen {
				cands = append(cands, a)
			}
		}
		d.probeAll(ctx, dedupe(cands), add)
	}
	return found, ctx.Err()
}

func (d *Driver) webAddr(h netip.Addr) string {
	if d.webPort == 80 {
		return h.String()
	}
	return net.JoinHostPort(h.String(), strconv.Itoa(d.webPort))
}

func dedupe(s []string) []string {
	seen := map[string]bool{}
	out := s[:0]
	for _, x := range s {
		if !seen[x] {
			seen[x] = true
			out = append(out, x)
		}
	}
	return out
}

// probeAll identifies addrs in parallel, each within probeTimeout.
func (d *Driver) probeAll(ctx context.Context, addrs []string, add func(devices.Found)) {
	sem := make(chan struct{}, max(d.parallel, 1))
	var wg sync.WaitGroup
	for _, a := range addrs {
		if ctx.Err() != nil {
			break
		}
		wg.Add(1)
		sem <- struct{}{}
		go func() {
			defer wg.Done()
			defer func() { <-sem }()
			c, cancel := context.WithTimeout(ctx, d.probeTimeout)
			defer cancel()
			if f, err := d.identify(c, a); err == nil {
				add(f)
			}
		}()
	}
	wg.Wait()
}

// gen returns the generation of cfg's device, asking /shelly when the
// config does not tell it (the hub keeps what it learns in Extra).
func (d *Driver) gen(ctx context.Context, cfg *devices.Config) (int, error) {
	if g, err := strconv.Atoi(cfg.Extra["gen"]); err == nil && g >= 1 {
		return g, nil
	}
	f, err := d.identify(ctx, cfg.Addr)
	if err != nil {
		return 0, err
	}
	if cfg.Extra == nil {
		cfg.Extra = map[string]string{}
	}
	cfg.Extra["gen"] = f.Extra["gen"]
	if cfg.Version == "" {
		cfg.Version = f.Version
	}
	return strconv.Atoi(f.Extra["gen"])
}

// Read returns what the device is and its state now.
func (d *Driver) Read(ctx context.Context, cfg *devices.Config, secret string) (*devices.Manifest, map[string]any, error) {
	ctx, cancel := bound(ctx)
	defer cancel()
	g, err := d.gen(ctx, cfg)
	if err != nil {
		return nil, nil, err
	}
	var b *built
	if g == 1 {
		b, err = d.build1(ctx, cfg, secret)
	} else {
		b, err = d.build2(ctx, cfg, secret)
	}
	if err != nil {
		return nil, nil, err
	}
	return b.m, b.values, nil
}

// Act sends one action of the manifest. It reads the device first, so
// the action is found the way Read built it.
func (d *Driver) Act(ctx context.Context, cfg *devices.Config, secret, action string, params map[string]any) (devices.Result, error) {
	ctx, cancel := bound(ctx)
	defer cancel()
	g, err := d.gen(ctx, cfg)
	if err != nil {
		return devices.Result{}, err
	}
	var b *built
	if g == 1 {
		b, err = d.build1(ctx, cfg, secret)
	} else {
		b, err = d.build2(ctx, cfg, secret)
	}
	if err != nil {
		return devices.Result{}, err
	}
	run, ok := b.run[action]
	if !ok {
		return devices.Result{}, fmt.Errorf("shelly: no action %q", action)
	}
	return run(ctx, params)
}

// num reads a number param.
func num(params map[string]any, id string) (float64, error) {
	v, ok := params[id].(float64)
	if !ok {
		return 0, fmt.Errorf("shelly: param %q is not a number", id)
	}
	return v, nil
}
