// Package miio is the driver of Xiaomi (Mi Home) Wi-Fi devices: it speaks
// the miIO protocol on UDP port 54321 with the device's token and learns
// what a model can do from its MIoT spec on miot-spec.org, which it keeps
// in Config.Mapping. Legacy devices without a MIoT spec are found but not
// controlled.
package miio

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Octanium91/home-bot-go/internal/devices"
)

// defaultWait bounds a call whose ctx has no deadline.
const defaultWait = 8 * time.Second

// batch is how many properties one get_properties asks for.
const batch = 15

// Driver talks to Xiaomi devices over miIO.
type Driver struct {
	specBase string
	client   *http.Client
	// port and limited are where Discover sends Hello: port on every
	// broadcast address of the scan, and on limited when it is valid.
	port    int
	limited netip.Addr
}

// New returns the driver.
func New() *Driver {
	return &Driver{
		specBase: "https://miot-spec.org/miot-spec-v2",
		client:   &http.Client{Timeout: 30 * time.Second},
		port:     Port,
		limited:  netip.AddrFrom4([4]byte{255, 255, 255, 255}),
	}
}

var _ devices.Driver = (*Driver)(nil)

// Brand returns devices.BrandXiaomi.
func (d *Driver) Brand() string { return devices.BrandXiaomi }

func bounded(ctx context.Context) (context.Context, context.CancelFunc) {
	if _, ok := ctx.Deadline(); ok {
		return context.WithCancel(ctx)
	}
	return context.WithTimeout(ctx, defaultWait)
}

// Discover broadcasts Hello a few times and collects the answers until
// ctx ends, and names the devices the scan's mDNS found as _miio._udp.
func (d *Driver) Discover(ctx context.Context, env *devices.ScanEnv) ([]devices.Found, error) {
	ctx, cancel := bounded(ctx)
	defer cancel()
	conn, err := net.ListenUDP("udp4", &net.UDPAddr{})
	if err != nil {
		return nil, err
	}
	defer conn.Close()

	var targets []*net.UDPAddr
	seenTarget := map[netip.Addr]bool{}
	addTarget := func(a netip.Addr) {
		if a.Is4() && !seenTarget[a] {
			seenTarget[a] = true
			targets = append(targets, &net.UDPAddr{IP: a.AsSlice(), Port: d.port})
		}
	}
	if env != nil {
		for _, b := range env.Broadcasts {
			addTarget(b.Unmap())
		}
	}
	addTarget(d.limited)

	var wg sync.WaitGroup
	var services []devices.Service
	if env != nil && env.Services != nil {
		wg.Add(1)
		go func() {
			defer wg.Done()
			services = env.Services(ctx)
		}()
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; i < 3; i++ {
			for _, t := range targets {
				conn.WriteToUDP(hello, t)
			}
			select {
			case <-ctx.Done():
				return
			case <-time.After(700 * time.Millisecond):
			}
		}
	}()
	go func() {
		<-ctx.Done()
		conn.SetReadDeadline(time.Now())
	}()

	found := map[string]*devices.Found{}
	buf := make([]byte, maxPacket)
	for ctx.Err() == nil {
		n, from, err := conn.ReadFromUDPAddrPort(buf)
		if err != nil {
			if ctx.Err() != nil {
				break
			}
			continue
		}
		h, ok := parseHeader(buf[:n])
		if !ok || h.Length != headerSize || h.DID == 0 || h.DID == 0xffffffff {
			continue
		}
		id := strconv.FormatUint(uint64(h.DID), 10)
		addr := from.Addr().Unmap().String()
		if from.Port() != Port {
			addr = net.JoinHostPort(addr, strconv.Itoa(int(from.Port())))
		}
		found[id] = &devices.Found{Brand: devices.BrandXiaomi, ID: id, Addr: addr, Need: devices.NeedToken}
	}
	wg.Wait()

	for _, s := range services {
		if s.Type != "_miio._udp" {
			continue
		}
		model, id, ok := parseInstance(s.Instance)
		if !ok {
			continue
		}
		f := found[id]
		if f == nil && s.Addr.IsValid() {
			for _, x := range found {
				if x.Addr == s.Addr.Unmap().String() {
					f = x
					break
				}
			}
		}
		if f == nil {
			if !s.Addr.IsValid() {
				continue
			}
			f = &devices.Found{Brand: devices.BrandXiaomi, ID: id, Addr: s.Addr.Unmap().String(), Need: devices.NeedToken}
			found[id] = f
		}
		f.Model = model
	}

	out := make([]devices.Found, 0, len(found))
	for _, f := range found {
		out = append(out, *f)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Addr < out[j].Addr })
	return out, nil
}

// parseInstance reads an mDNS instance name of a device,
// "yeelink-light-color1_miio12345678", as its model and did.
func parseInstance(name string) (model, did string, ok bool) {
	i := strings.LastIndex(name, "_miio")
	if i <= 0 {
		return "", "", false
	}
	n, err := strconv.ParseUint(name[i+5:], 10, 32)
	if err != nil || n == 0 {
		return "", "", false
	}
	parts := strings.SplitN(name[:i], "-", 3)
	if len(parts) != 3 {
		return "", "", false
	}
	return strings.Join(parts, "."), strconv.FormatUint(n, 10), true
}

// Probe says Hello to addr; a device that answers is a Xiaomi device.
func (d *Driver) Probe(ctx context.Context, addr string) (devices.Found, error) {
	ctx, cancel := bounded(ctx)
	defer cancel()
	s, err := dial(ctx, addr, nil)
	if err != nil {
		return devices.Found{}, devices.ErrNotThis
	}
	s.Close()
	return devices.Found{
		Brand: devices.BrandXiaomi,
		ID:    strconv.FormatUint(uint64(s.did), 10),
		Addr:  strings.TrimSpace(addr),
		Need:  devices.NeedToken,
	}, nil
}

// open says Hello to the device of cfg and checks it is the one cfg is of.
func open(ctx context.Context, cfg *devices.Config, token string) (*session, error) {
	keys, err := parseToken(token)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", devices.ErrAuth, err)
	}
	s, err := dial(ctx, cfg.Addr, keys)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", devices.ErrUnreachable, err)
	}
	id := strconv.FormatUint(uint64(s.did), 10)
	if cfg.ID != "" && cfg.ID != id {
		s.Close()
		return nil, fmt.Errorf("%w: device %s answers at %s, not %s", devices.ErrUnreachable, id, cfg.Addr, cfg.ID)
	}
	cfg.ID = id
	return s, nil
}

// info is the answer to miIO.info.
type info struct {
	Model string `json:"model"`
	FW    string `json:"fw_ver"`
}

// readInfo asks the device what it is; a device that answered Hello and
// does not answer this has another token.
func readInfo(ctx context.Context, s *session, cfg *devices.Config) (info, error) {
	var in info
	err := s.call(ctx, "miIO.info", nil, &in)
	if errors.Is(err, errChecksum) {
		return in, fmt.Errorf("%w: miIO.info answered with another token", devices.ErrAuth)
	}
	if errors.Is(err, errNoAnswer) {
		return in, fmt.Errorf("%w: no answer to miIO.info", devices.ErrSilent)
	}
	if err != nil {
		return in, err
	}
	if in.Model == "" {
		return in, errors.New("miio: miIO.info without a model")
	}
	cfg.Model = in.Model
	if in.FW != "" {
		cfg.Version = in.FW
	}
	return in, nil
}

// modelOf returns the manifest of the device by its spec.
func (d *Driver) modelOf(ctx context.Context, cfg *devices.Config, model, fw string) (*model, error) {
	sp, err := d.specOf(ctx, cfg, model)
	if err != nil {
		return nil, err
	}
	if sp.Type == "" {
		return nil, fmt.Errorf("%w: %s has no MIoT spec (a legacy miIO device)", devices.ErrUnsupported, model)
	}
	return build(sp, cfg, fw), nil
}

// propRef is one property asked for in get_properties.
type propRef struct {
	DID  string `json:"did"`
	SIID int    `json:"siid"`
	PIID int    `json:"piid"`
}

// propValue is one property in set_properties.
type propValue struct {
	DID   string `json:"did"`
	SIID  int    `json:"siid"`
	PIID  int    `json:"piid"`
	Value any    `json:"value"`
}

// Read asks the device what it is (miIO.info), takes the MIoT spec of its
// model (cached in cfg.Mapping, else fetched) and reads every state.
func (d *Driver) Read(ctx context.Context, cfg *devices.Config, secret string) (*devices.Manifest, map[string]any, error) {
	ctx, cancel := bounded(ctx)
	defer cancel()
	s, err := open(ctx, cfg, secret)
	if err != nil {
		return nil, nil, err
	}
	defer s.Close()
	in, err := readInfo(ctx, s, cfg)
	if err != nil {
		return nil, nil, err
	}
	md, err := d.modelOf(ctx, cfg, in.Model, in.FW)
	if err != nil {
		return nil, nil, err
	}

	did := strconv.FormatUint(uint64(s.did), 10)
	ids := sortedIDs(md.states)
	byKey := map[[2]int]string{}
	state := map[string]any{}
	for start := 0; start < len(ids); start += batch {
		end := min(start+batch, len(ids))
		ask := make([]propRef, 0, end-start)
		for _, id := range ids[start:end] {
			t := md.states[id]
			ask = append(ask, propRef{DID: did, SIID: t.siid, PIID: t.iid})
			byKey[[2]int{t.siid, t.iid}] = id
		}
		var got []struct {
			SIID  int `json:"siid"`
			PIID  int `json:"piid"`
			Code  int `json:"code"`
			Value any `json:"value"`
		}
		if err := s.call(ctx, "get_properties", ask, &got); err != nil {
			if errors.Is(err, errNoAnswer) {
				return nil, nil, fmt.Errorf("%w: no answer to get_properties", devices.ErrUnreachable)
			}
			return nil, nil, err
		}
		for _, g := range got {
			id, ok := byKey[[2]int{g.SIID, g.PIID}]
			if !ok || g.Code != 0 {
				continue
			}
			if v, ok := stateValue(md.states[id].p, g.Value); ok {
				state[id] = v
			}
		}
	}
	return md.m, state, nil
}

// Act sets a property or runs a MIoT action. A code of 0 (done) or 1
// (taken, being done) is OK.
func (d *Driver) Act(ctx context.Context, cfg *devices.Config, secret, act string, params map[string]any) (devices.Result, error) {
	ctx, cancel := bounded(ctx)
	defer cancel()
	s, err := open(ctx, cfg, secret)
	if err != nil {
		return devices.Result{}, err
	}
	defer s.Close()

	var md *model
	var sp spec
	if json.Unmarshal(cfg.Mapping, &sp) == nil && sp.Model != "" && sp.Type != "" && (cfg.Model == "" || sp.Model == cfg.Model) {
		md = build(&sp, cfg, cfg.Version)
	} else {
		in, err := readInfo(ctx, s, cfg)
		if err != nil {
			return devices.Result{}, err
		}
		if md, err = d.modelOf(ctx, cfg, in.Model, in.FW); err != nil {
			return devices.Result{}, err
		}
	}
	t, ok := md.actions[act]
	if !ok {
		return devices.Result{}, fmt.Errorf("miio: no action %q", act)
	}

	did := strconv.FormatUint(uint64(s.did), 10)
	var code int
	switch t.kind {
	case actOn, actOff, actSet:
		var value any = t.kind == actOn
		if t.kind == actSet {
			if value, err = wireValue(t.p, params["value"]); err != nil {
				return devices.Result{}, err
			}
		}
		var got []struct {
			Code int `json:"code"`
		}
		err = s.call(ctx, "set_properties", []propValue{{DID: did, SIID: t.siid, PIID: t.iid, Value: value}}, &got)
		if err == nil {
			if len(got) == 0 {
				return devices.Result{OK: false, Text: "no result"}, nil
			}
			code = got[0].Code
		}
	case actRun:
		var got struct {
			Code int `json:"code"`
		}
		err = s.call(ctx, "action", map[string]any{"did": did, "siid": t.siid, "aiid": t.iid, "in": []any{}}, &got)
		code = got.Code
	}
	var rpc *rpcError
	switch {
	case errors.As(err, &rpc):
		return devices.Result{OK: false, Text: fmt.Sprintf("code %d %s", rpc.Code, devices.Clean(rpc.Message, 100))}, nil
	case errors.Is(err, errChecksum):
		return devices.Result{}, fmt.Errorf("%w: %s answered with another token", devices.ErrAuth, act)
	case errors.Is(err, errNoAnswer):
		// It answered Hello and not the call: another token, or the answer
		// was lost.
		return devices.Result{}, fmt.Errorf("%w: no answer to %s", devices.ErrSilent, act)
	case err != nil:
		return devices.Result{}, err
	}
	if code != 0 && code != 1 {
		return devices.Result{OK: false, Text: fmt.Sprintf("code %d", code)}, nil
	}
	return devices.Result{OK: true}, nil
}
