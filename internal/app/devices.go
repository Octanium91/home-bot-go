package app

import (
	"context"
	"errors"
	"log/slog"
	"math"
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
					if st.Grid == nil {
						grid, soc, bat, load, pv := l.GridPresent, l.BatterySOC, l.BatteryPowerW, l.LoadPowerW, l.PVPowerW
						st.Grid, st.BatterySOC, st.BatteryW, st.LoadW, st.PVW = &grid, &soc, &bat, &load, &pv
					}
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
