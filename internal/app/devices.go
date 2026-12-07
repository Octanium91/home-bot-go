package app

import (
	"context"
	"errors"
	"log/slog"
	"math"
	"net"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Octanium91/home-bot-go/internal/devices"
	"github.com/Octanium91/home-bot-go/internal/domain"
	"github.com/Octanium91/home-bot-go/internal/inverter/monitor"
	"github.com/Octanium91/home-bot-go/internal/repository/postgres"
	"github.com/Octanium91/home-bot-go/internal/secret"
	"github.com/Octanium91/home-bot-go/internal/weather"
)

// mqttSecret is the name of the broker's address among the secrets of the
// bot (it carries the password): sealed.
const mqttSecret = "mqtt_broker"

// weatherEvery is how often the weather for the devices is asked again.
const weatherEvery = time.Hour

// loadBroker reads the broker of the devices (nil: none set).
func loadBroker(ctx context.Context, secrets *postgres.Secrets, box *secret.Box, logger *slog.Logger) *devices.Broker {
	sealed, err := secrets.Get(ctx, mqttSecret)
	if errors.Is(err, domain.ErrNotFound) {
		return nil
	}
	if err != nil {
		logger.Warn("app: read the broker of the devices", "err", err)
		return nil
	}
	plain, err := box.Unseal(mqttSecret, sealed)
	if err != nil || plain == "" {
		if err != nil {
			logger.Warn("app: open the broker of the devices", "err", err)
		}
		return nil
	}
	b, err := devices.ParseBroker(plain)
	if err != nil {
		logger.Warn("app: the broker of the devices", "err", err)
		return nil
	}
	return &b
}

// saveBroker stores the broker of the devices, sealed; "" forgets it.
// The address must parse.
func saveBroker(ctx context.Context, secrets *postgres.Secrets, box *secret.Box, address string) error {
	if address != "" {
		if _, err := devices.ParseBroker(address); err != nil {
			return err
		}
	}
	sealed, err := box.Seal(mqttSecret, address)
	if err != nil {
		return err
	}
	return secrets.Set(ctx, mqttSecret, sealed)
}

// mqttBundledSecret marks that the broker of the devices is the bundled one
// ("1"), whose users the bot keeps.
const mqttBundledSecret = "mqtt_bundled"

// The bundled broker (the mqtt service of docker-compose.yml): the file
// with its admin's password (the mqttadmin volume) and its port on this
// machine with host networking; both may be changed in the environment.
const (
	bundledPasswordFile = "/mqtt/password"
	bundledPasswordEnv  = "MQTT_ADMIN_FILE"
	bundledPortEnv      = "MQTT_PORT"
)

// newBundled is the bundled broker: on the compose network as mqtt, with
// host networking on the loopback.
func newBundled() *devices.Bundled {
	file := strings.TrimSpace(os.Getenv(bundledPasswordEnv))
	if file == "" {
		file = bundledPasswordFile
	}
	return devices.NewBundled(file, []string{"mqtt:1883", net.JoinHostPort("127.0.0.1", bundledPort())})
}

// bundledPort is the port devices reach the bundled broker on.
func bundledPort() string {
	if p := strings.TrimSpace(os.Getenv(bundledPortEnv)); p != "" {
		if _, err := strconv.Atoi(p); err == nil {
			return p
		}
	}
	return devices.DefaultPort
}

// brokerAdmin sets the broker of the devices: the bundled one, which the
// bot turns on and off and keeps a user per device in, or one of the
// owner's. A change takes effect when the bot restarts.
type brokerAdmin struct {
	bundled *devices.Bundled
	secrets *postgres.Secrets
	box     *secret.Box
	repos   *domain.Repositories
	// active: the bot started with the bundled broker.
	active bool
	log    *slog.Logger
}

func newBrokerAdmin(ctx context.Context, bundled *devices.Bundled, secrets *postgres.Secrets, box *secret.Box,
	repos *domain.Repositories, logger *slog.Logger) *brokerAdmin {
	a := &brokerAdmin{bundled: bundled, secrets: secrets, box: box, repos: repos, log: logger}
	v, err := secrets.Get(ctx, mqttBundledSecret)
	if err != nil && !errors.Is(err, domain.ErrNotFound) {
		logger.Warn("app: read whether the broker is the bundled one", "err", err)
	}
	a.active = v == "1"
	return a
}

// Bundled implements telegram.BrokerAdmin.
func (a *brokerAdmin) Bundled() bool { return a.bundled.Available() }

// Active implements telegram.BrokerAdmin.
func (a *brokerAdmin) Active() bool { return a.active }

// Port implements telegram.BrokerAdmin.
func (a *brokerAdmin) Port() string { return bundledPort() }

func (a *brokerAdmin) deviceIDs(ctx context.Context) ([]string, error) {
	devs, err := a.repos.Devices.ListAll(ctx)
	if err != nil {
		return nil, err
	}
	ids := make([]string, 0, len(devs))
	for _, d := range devs {
		ids = append(ids, d.DeviceID)
	}
	return ids, nil
}

func (a *brokerAdmin) setBundled(ctx context.Context, on bool) error {
	v := ""
	if on {
		v = "1"
	}
	return a.secrets.Set(ctx, mqttBundledSecret, v)
}

// Enable implements telegram.BrokerAdmin: the bundled broker gets the
// bot's user with a new password and lets the devices in again.
func (a *brokerAdmin) Enable(ctx context.Context) error {
	ids, err := a.deviceIDs(ctx)
	if err != nil {
		return err
	}
	address, err := a.bundled.Enable(ctx, ids)
	if err != nil {
		return err
	}
	if err := saveBroker(ctx, a.secrets, a.box, address); err != nil {
		return err
	}
	return a.setBundled(ctx, true)
}

// Disable implements telegram.BrokerAdmin: the bot forgets the broker, and
// the bundled one lets nobody in.
func (a *brokerAdmin) Disable(ctx context.Context) error {
	a.shut(ctx)
	if err := saveBroker(ctx, a.secrets, a.box, ""); err != nil {
		return err
	}
	return a.setBundled(ctx, false)
}

// shut keeps the bot and the devices out of the bundled broker when the
// bot used it; a failure is logged, the change goes on.
func (a *brokerAdmin) shut(ctx context.Context) {
	if !a.active {
		return
	}
	ids, err := a.deviceIDs(ctx)
	if err == nil {
		err = a.bundled.Disable(ctx, ids)
	}
	if err != nil {
		a.log.Warn("app: shut the bundled broker", "err", err)
	}
}

// SetOwn implements telegram.BrokerAdmin: a broker of the owner's.
func (a *brokerAdmin) SetOwn(ctx context.Context, address string) error {
	if address != "" {
		if _, err := devices.ParseBroker(address); err != nil {
			return err
		}
	}
	a.shut(ctx)
	if err := saveBroker(ctx, a.secrets, a.box, address); err != nil {
		return err
	}
	return a.setBundled(ctx, false)
}

// DevicePassword implements telegram.BrokerAdmin: a new password of the
// device's user in the bundled broker ("" with another broker).
func (a *brokerAdmin) DevicePassword(ctx context.Context, deviceID string) (string, error) {
	if !a.active {
		return "", nil
	}
	return a.bundled.SetDevice(ctx, deviceID)
}

// RemoveDevice implements telegram.BrokerAdmin.
func (a *brokerAdmin) RemoveDevice(ctx context.Context, deviceID string) error {
	if !a.active {
		return nil
	}
	return a.bundled.RemoveDevice(ctx, deviceID)
}

// homeState builds the state of the home the devices read: the inverters
// of the first home as the monitor knows them, the weather of its city
// today and tomorrow (asked once an hour).
func homeState(repos *domain.Repositories, mon *monitor.Monitor, wx *weather.Client) devices.HomeSource {
	var (
		mu      sync.Mutex
		days    map[string]*devices.HomeWeather
		askedAt time.Time
		city    string
	)
	return func(ctx context.Context) *devices.HomeState {
		homes, err := repos.Users.ListHomes(ctx)
		if err != nil {
			return nil
		}
		var home *domain.User
		for _, u := range homes {
			if u.Role == domain.RoleSuperuser {
				home = u
				break
			}
		}
		if home == nil {
			return nil
		}
		st := &devices.HomeState{}
		if invs, err := repos.Inverters.ListByUser(ctx, home.ID); err == nil {
			for _, inv := range invs {
				if !inv.Enabled {
					continue
				}
				s, ok := mon.State(inv.ID)
				hi := devices.HomeInverter{Name: inv.Name}
				if ok && s != nil && s.Online && s.Last != nil {
					l := s.Last
					hi = devices.HomeInverter{Name: inv.Name, Online: true, Grid: l.GridPresent, BatterySOC: l.BatterySOC,
						BatteryW: l.BatteryPowerW, LoadW: l.LoadPowerW, PVW: l.PVPowerW}
					addHomeInverter(st, l)
				}
				st.Inverters = append(st.Inverters, hi)
			}
		}
		if wx != nil {
			if loc, err := repos.Locations.Get(ctx, home.ID); err == nil && loc.City != "" {
				mu.Lock()
				stale := city != loc.City || time.Since(askedAt) >= weatherEvery
				mu.Unlock()
				if stale {
					fresh := map[string]*devices.HomeWeather{}
					for i, name := range []string{"today", "tomorrow"} {
						f, err := wx.Day(ctx, loc.City, i)
						if err != nil {
							continue
						}
						fresh[name] = &devices.HomeWeather{
							MinC: int(math.Round(f.TempMinC)), MaxC: int(math.Round(f.TempMaxC)), Code: f.Code,
							PrecipitationPct: f.PrecipitationPct, WindMS: math.Round(f.WindMaxMS*10) / 10,
						}
					}
					mu.Lock()
					if len(fresh) > 0 {
						days = fresh
					}
					city, askedAt = loc.City, time.Now()
					mu.Unlock()
				}
				mu.Lock()
				st.Weather = days
				mu.Unlock()
			}
		}
		return st
	}
}

// homePlace tells where a home is: its city (⚙️ Settings) as the weather
// finds it; devices.ErrNoPlace without a city.
func homePlace(repos *domain.Repositories, wx *weather.Client) func(ctx context.Context, homeID int64) (float64, float64, error) {
	return func(ctx context.Context, homeID int64) (float64, float64, error) {
		loc, err := repos.Locations.Get(ctx, homeID)
		if errors.Is(err, domain.ErrNotFound) || err == nil && strings.TrimSpace(loc.City) == "" {
			return 0, 0, devices.ErrNoPlace
		}
		if err != nil {
			return 0, 0, err
		}
		p, err := wx.Place(ctx, loc.City)
		if err != nil {
			return 0, 0, err
		}
		return p.Lat, p.Lon, nil
	}
}

// addHomeInverter adds the sample of one inverter that answers to the
// state of the home: the grid is off when any inverter lost it, the
// battery is the lowest charge of those with a battery (one reads some
// voltage) and the powers are their sums.
func addHomeInverter(st *devices.HomeState, l *domain.Telemetry) {
	if st.Grid == nil {
		grid, bat, load, pv := l.GridPresent, l.BatteryPowerW, l.LoadPowerW, l.PVPowerW
		st.Grid, st.BatteryW, st.LoadW, st.PVW = &grid, &bat, &load, &pv
	} else {
		*st.Grid = *st.Grid && l.GridPresent
		*st.BatteryW += l.BatteryPowerW
		*st.LoadW += l.LoadPowerW
		*st.PVW += l.PVPowerW
	}
	if l.BatteryVoltage <= 0 && l.BatterySOC == 0 {
		return
	}
	if st.BatterySOC == nil {
		soc := l.BatterySOC
		st.BatterySOC = &soc
		return
	}
	*st.BatterySOC = min(*st.BatterySOC, l.BatterySOC)
}
