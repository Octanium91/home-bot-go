//go:build loadtest

package scenario

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"net"
	"net/http"
	"net/netip"
	"path/filepath"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Octanium91/home-bot-go/internal/devices"
	"github.com/Octanium91/home-bot-go/internal/devices/wifi/miio"
	"github.com/Octanium91/home-bot-go/internal/devices/wifi/tuya"
	"github.com/Octanium91/home-bot-go/internal/domain"
	"github.com/Octanium91/home-bot-go/internal/loadtest/plan"
	"github.com/Octanium91/home-bot-go/internal/loadtest/siminv"
	"github.com/Octanium91/home-bot-go/internal/loadtest/simnet"
	"github.com/Octanium91/home-bot-go/internal/loadtest/simscan"
	"github.com/Octanium91/home-bot-go/internal/loadtest/simwifi"
	"github.com/Octanium91/home-bot-go/internal/repository/postgres"
	"github.com/Octanium91/home-bot-go/internal/secret"
)

// WiFiSim is a simulated Wi-Fi device with what a seeded one stores.
type WiFiSim interface {
	simnet.Device
	Config() devices.Config
}

// Wifi is a Wi-Fi device of the plan with its simulator.
type Wifi struct {
	Plan plan.WiFi
	Sim  WiFiSim
	// BotSecret is the secret the bot was given (differs from the device's
	// during the wrong-key event).
	BotSecret string
	// DBID is its row in the bot's database once added.
	DBID int64
}

// Inv is an inverter of the plan with its simulator.
type Inv struct {
	Plan plan.Inverter
	Sim  *siminv.Inverter
	DBID int64
}

// World is every simulator of one run.
type World struct {
	Fleet     *plan.Fleet
	Invs      []*Inv
	Wifis     []*Wifi
	Responder *simscan.Responder
	SpecURL   string
	specSrv   *http.Server
	beacons   chan struct{}
}

func seedOf(s string) uint64 {
	h := fnv.New64a()
	h.Write([]byte(s))
	return h.Sum64()
}

// StartWorld starts the inverters, the Wi-Fi devices, the search
// responder, the MIoT spec stand-in and the Tuya beacons.
func StartWorld(f *plan.Fleet) (*World, error) {
	w := &World{Fleet: f, beacons: make(chan struct{})}
	fail := func(err error) (*World, error) {
		w.Close()
		return nil, err
	}
	for _, p := range f.Inverters {
		s, err := siminv.New(p.Spec)
		if err != nil {
			return fail(fmt.Errorf("inverter %s: %w", p.Spec.Name, err))
		}
		w.Invs = append(w.Invs, &Inv{Plan: p, Sim: s})
	}
	for _, p := range f.WiFi {
		var (
			sim WiFiSim
			err error
		)
		beh := simnet.NewBehaviour(simnet.DefaultLatency(seedOf(p.Name)))
		switch p.Brand {
		case devices.BrandTuya:
			sim, err = tuya.NewSim(tuya.SimOptions{Name: p.Name, ID: p.MakerID, Host: p.Host, Version: p.Version,
				Key: p.Secret, Kind: p.Variant, Changing: p.Changing, Behaviour: beh})
		case devices.BrandXiaomi:
			sim, err = miio.NewSim(miio.SimOptions{Name: p.Name, Host: p.Host, DID: p.DID, Token: p.Secret,
				Model: p.Variant, Changing: p.Changing, Behaviour: beh})
		default:
			spec := simwifi.Spec{Name: p.Name, Host: p.Host, Variant: p.Variant, Secret: p.Secret, Changing: p.Changing,
				ID: p.MakerID, Behaviour: beh}
			switch p.Brand {
			case devices.BrandShelly:
				sim, err = simwifi.NewShelly(spec)
			case devices.BrandTasmota:
				sim, err = simwifi.NewTasmota(spec)
			case devices.BrandYeelight:
				sim, err = simwifi.NewYeelight(spec)
			case devices.BrandSonoff:
				sim, err = simwifi.NewSonoff(spec)
			}
		}
		if err != nil {
			return fail(fmt.Errorf("wifi %s: %w", p.Name, err))
		}
		w.Wifis = append(w.Wifis, &Wifi{Plan: p, Sim: sim, BotSecret: p.Secret})
	}

	// The search: the responder announces the samples and the Matter
	// devices; every Tuya device beacons.
	r, err := simscan.Start(plan.ResponderHost)
	if err != nil {
		return fail(err)
	}
	w.Responder = r
	var beacons []simscan.Beacon
	for _, x := range w.Wifis {
		switch s := x.Sim.(type) {
		case *simwifi.Shelly:
			if x.Plan.Sample {
				r.AddService(s.Service())
			}
		case *simwifi.Sonoff:
			if x.Plan.Sample {
				r.AddService(s.Service())
			}
		case *simwifi.Yeelight:
			if x.Plan.Sample {
				r.AddBulb(simwifi.YeelightSearchReply(s))
			}
		case *tuya.Sim:
			if b, err := s.Beacon(); err == nil {
				beacons = append(beacons, simscan.Beacon{Host: x.Plan.Host, Payload: b})
			}
		}
	}
	for i := 0; i < f.Matter; i++ {
		r.AddService(simscan.Matter(i+1, netip.AddrFrom4([4]byte{127, 77, 0, byte(100 + i)})))
	}
	simscan.Beacons(beacons, 3*time.Second, w.beacons)

	// The stand-in for miot-spec.org (devices added through the chat).
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return fail(err)
	}
	w.specSrv = &http.Server{Handler: miio.SimSpecHandler(), ReadHeaderTimeout: 5 * time.Second}
	go w.specSrv.Serve(ln)
	w.SpecURL = "http://" + ln.Addr().String() + "/miot-spec-v2"
	return w, nil
}

// Sample returns the search sample of a brand.
func (w *World) Sample(brand string) *Wifi {
	for _, x := range w.Wifis {
		if x.Plan.Sample && x.Plan.Brand == brand {
			return x
		}
	}
	return nil
}

// Bot returns the Wi-Fi devices the bot gets (seeded and chat).
func (w *World) Bot() []*Wifi {
	var out []*Wifi
	for _, x := range w.Wifis {
		if !x.Plan.Sample {
			out = append(out, x)
		}
	}
	return out
}

// Close stops every simulator.
func (w *World) Close() {
	select {
	case <-w.beacons:
	default:
		close(w.beacons)
	}
	for _, i := range w.Invs {
		i.Sim.Close()
	}
	for _, x := range w.Wifis {
		x.Sim.Close()
	}
	if w.Responder != nil {
		w.Responder.Close()
	}
	if w.specSrv != nil {
		w.specSrv.Close()
	}
}

// People are the three people of the home, as the bot stores them.
type People struct {
	Owner, Helper, Viewer *domain.User
}

// Seed migrates the database and writes what section 6 seeds: the people,
// the inverters, and the Wi-Fi devices not added through the chat, with the
// bot's own repositories and key file.
func Seed(ctx context.Context, c *Config, pool *pgxpool.Pool, w *World) (*People, error) {
	if err := postgres.Migrate(ctx, pool); err != nil {
		return nil, err
	}
	box, err := secret.Open(filepath.Join(c.Work, "bot", secret.KeyFile))
	if err != nil {
		return nil, err
	}
	repos := postgres.NewRepositories(pool, postgres.WithSecrets(box))
	p := &People{
		Owner: &domain.User{TelegramID: plan.Owner, ChatID: plan.Owner, Language: domain.LangEN, Timezone: "UTC",
			Onboarded: true, Role: domain.RoleSuperuser, Name: "Owner"},
	}
	if err := repos.Users.Create(ctx, p.Owner); err != nil {
		return nil, fmt.Errorf("seed the owner: %w", err)
	}
	p.Helper = &domain.User{TelegramID: plan.Helper, ChatID: plan.Helper, Language: domain.LangEN, Timezone: "UTC",
		Onboarded: true, Role: domain.RoleAdmin, HomeID: p.Owner.ID, Name: "Helper", InvitedBy: p.Owner.ID}
	p.Viewer = &domain.User{TelegramID: plan.Viewer, ChatID: plan.Viewer, Language: domain.LangEN, Timezone: "UTC",
		Onboarded: true, Role: domain.RoleObserver, HomeID: p.Owner.ID, Name: "Viewer", InvitedBy: p.Owner.ID}
	for _, u := range []*domain.User{p.Helper, p.Viewer} {
		if err := repos.Users.Create(ctx, u); err != nil {
			return nil, fmt.Errorf("seed a member: %w", err)
		}
	}
	for _, u := range []*domain.User{p.Owner, p.Helper, p.Viewer} {
		if err := repos.Users.SetAlerts(ctx, u.ID, domain.AlertsAll, false); err != nil {
			return nil, fmt.Errorf("seed the alerts: %w", err)
		}
	}
	for _, i := range w.Invs {
		if i.Plan.Chat {
			continue
		}
		rec := i.Sim.Record()
		rec.UserID = p.Owner.ID
		rec.Mode = i.Plan.Mode
		if err := repos.Inverters.Create(ctx, &rec); err != nil {
			return nil, fmt.Errorf("seed inverter %s: %w", i.Plan.Spec.Name, err)
		}
		i.DBID = rec.ID
	}
	for _, x := range w.Bot() {
		if x.Plan.Chat {
			continue
		}
		cfg := x.Sim.Config()
		body, err := json.Marshal(cfg)
		if err != nil {
			return nil, err
		}
		d := &domain.Device{HomeID: p.Owner.ID, DeviceID: devices.WiFiDeviceID(cfg.Brand, cfg.ID), Kind: cfg.Brand,
			Key: x.Plan.Secret, Config: body, CreatedBy: p.Owner.ID}
		if err := repos.Devices.Create(ctx, d); err != nil {
			return nil, fmt.Errorf("seed %s: %w", x.Plan.Name, err)
		}
		x.DBID = d.ID
	}
	return p, nil
}

// errStop ends a phase early.
var errStop = errors.New("scenario: stopped")
