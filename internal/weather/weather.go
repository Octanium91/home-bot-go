// Package weather tells today's weather in the city of a home for the
// morning digest, from Open-Meteo (open-meteo.com): free, without a key.
// The city name is turned into coordinates once (the geocoding API) and the
// day's forecast is asked for at most once an hour per place. Only the city
// leaves the bot, never the address.
package weather

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
)

// The Open-Meteo endpoints.
const (
	DefaultGeocodingURL = "https://geocoding-api.open-meteo.com/v1/search"
	DefaultForecastURL  = "https://api.open-meteo.com/v1/forecast"
)

const (
	requestTimeout = 15 * time.Second
	forecastTTL    = time.Hour
	maxBody        = 1 << 20
)

// ErrUnknownCity is returned when the geocoding finds no place of that name.
var ErrUnknownCity = errors.New("weather: unknown city")

// Place is a city found by its name.
type Place struct {
	Name     string
	Country  string
	Lat, Lon float64
}

// Forecast is the weather of one day in a place.
type Forecast struct {
	Place Place
	// Code is the WMO weather code of the day (the most severe), NowCode
	// and NowTempC the weather at the moment it was asked.
	Code             int
	TempMinC         float64
	TempMaxC         float64
	PrecipitationPct int
	// WindMaxMS is the strongest wind of the day, m/s.
	WindMaxMS float64
	NowTempC  float64
	NowCode   int
	// Hours are the hours of the day (local to the place), for a tip such
	// as "rain from 12 to 15".
	Hours []Hour
}

// Hour is the forecast of one hour.
type Hour struct {
	Hour             int
	TempC            float64
	PrecipitationPct int
	Code             int
}

// Client asks Open-Meteo. It is safe for concurrent use.
type Client struct {
	geoURL, forecastURL string
	http                *http.Client
	now                 func() time.Time

	mu        sync.Mutex
	places    map[string]Place
	forecasts map[string]cached
}

type cached struct {
	days []*Forecast
	at   time.Time
}

// forecastDays is how many days a forecast asks for: today and tomorrow
// (the evening digest).
const forecastDays = 2

// New creates a client of the public Open-Meteo endpoints.
func New() *Client {
	return &Client{
		geoURL: DefaultGeocodingURL, forecastURL: DefaultForecastURL,
		http: &http.Client{Timeout: requestTimeout}, now: time.Now,
		places: map[string]Place{}, forecasts: map[string]cached{},
	}
}

// WithURLs returns a client of other endpoints (tests).
func (c *Client) WithURLs(geo, forecast string) *Client {
	cp := New()
	cp.geoURL, cp.forecastURL, cp.http, cp.now = geo, forecast, c.http, c.now
	return cp
}

// Today returns today's forecast for the city. The day is the place's own
// (timezone=auto).
func (c *Client) Today(ctx context.Context, city string) (*Forecast, error) {
	return c.Day(ctx, city, 0)
}

// Day returns the forecast of today (offset 0) or tomorrow (1) for the
// city.
func (c *Client) Day(ctx context.Context, city string, offset int) (*Forecast, error) {
	if offset < 0 || offset >= forecastDays {
		return nil, fmt.Errorf("weather: no forecast %d days ahead", offset)
	}
	city = strings.TrimSpace(city)
	if city == "" {
		return nil, ErrUnknownCity
	}
	place, err := c.lookup(ctx, city)
	if err != nil {
		return nil, err
	}
	key := fmt.Sprintf("%.3f,%.3f", place.Lat, place.Lon)
	c.mu.Lock()
	if hit, ok := c.forecasts[key]; ok && c.now().Sub(hit.at) < forecastTTL && offset < len(hit.days) {
		c.mu.Unlock()
		f := *hit.days[offset]
		f.Place = place
		return &f, nil
	}
	c.mu.Unlock()
	days, err := c.forecast(ctx, place)
	if err != nil {
		return nil, err
	}
	c.mu.Lock()
	c.forecasts[key] = cached{days: days, at: c.now()}
	c.mu.Unlock()
	if offset >= len(days) {
		return nil, fmt.Errorf("weather: no forecast %d days ahead", offset)
	}
	return days[offset], nil
}

// geoLanguages are the languages a city name is looked up in, in turn:
// the search matches names by their beginning, so the name of a city
// typed in Ukrainian, looked up in Russian, finds a village whose Russian
// name starts like it ("Березань" -> "Березанка").
var geoLanguages = []string{"uk", "ru", "en"}

// Place returns where a city is (cached once found).
func (c *Client) Place(ctx context.Context, city string) (Place, error) {
	return c.lookup(ctx, city)
}

// lookup finds the coordinates of a city, once per name: the most
// populous place of exactly that name in the first language that has one,
// otherwise the most populous place the first language found.
func (c *Client) lookup(ctx context.Context, city string) (Place, error) {
	key := normalize(city)
	c.mu.Lock()
	p, ok := c.places[key]
	c.mu.Unlock()
	if ok {
		return p, nil
	}
	type result struct {
		Name       string  `json:"name"`
		Country    string  `json:"country"`
		Latitude   float64 `json:"latitude"`
		Longitude  float64 `json:"longitude"`
		Population int     `json:"population"`
	}
	var best, fallback *result
	for _, lang := range geoLanguages {
		q := url.Values{"name": {city}, "count": {"10"}, "language": {lang}, "format": {"json"}}
		var body struct {
			Results []result `json:"results"`
		}
		if err := c.get(ctx, c.geoURL+"?"+q.Encode(), &body); err != nil {
			return Place{}, fmt.Errorf("weather: find %q: %w", city, err)
		}
		var most *result
		for i := range body.Results {
			r := &body.Results[i]
			if normalize(r.Name) == key && (best == nil || r.Population > best.Population) {
				best = r
			}
			if most == nil || r.Population > most.Population {
				most = r
			}
		}
		if best != nil {
			break
		}
		if fallback == nil {
			fallback = most
		}
	}
	if best == nil {
		best = fallback
	}
	if best == nil {
		return Place{}, ErrUnknownCity
	}
	p = Place{Name: best.Name, Country: best.Country, Lat: best.Latitude, Lon: best.Longitude}
	c.mu.Lock()
	c.places[key] = p
	c.mu.Unlock()
	return p, nil
}

// normalize folds a city name for comparison.
func normalize(s string) string {
	return strings.ReplaceAll(strings.ToLower(strings.TrimSpace(s)), "ё", "е")
}

// forecast asks for the weather of today and tomorrow at a place.
func (c *Client) forecast(ctx context.Context, p Place) ([]*Forecast, error) {
	q := url.Values{
		"latitude":        {fmt.Sprintf("%.4f", p.Lat)},
		"longitude":       {fmt.Sprintf("%.4f", p.Lon)},
		"daily":           {"weather_code,temperature_2m_max,temperature_2m_min,precipitation_probability_max,wind_speed_10m_max"},
		"current":         {"temperature_2m,weather_code"},
		"hourly":          {"temperature_2m,precipitation_probability,weather_code"},
		"timezone":        {"auto"},
		"forecast_days":   {strconv.Itoa(forecastDays)},
		"wind_speed_unit": {"ms"},
	}
	var body struct {
		Current struct {
			Temp float64 `json:"temperature_2m"`
			Code int     `json:"weather_code"`
		} `json:"current"`
		Hourly struct {
			Time   []string   `json:"time"`
			Temp   []*float64 `json:"temperature_2m"`
			Precip []*float64 `json:"precipitation_probability"`
			Code   []*float64 `json:"weather_code"`
		} `json:"hourly"`
		Daily struct {
			Time   []string   `json:"time"`
			Code   []*float64 `json:"weather_code"`
			Max    []*float64 `json:"temperature_2m_max"`
			Min    []*float64 `json:"temperature_2m_min"`
			Precip []*float64 `json:"precipitation_probability_max"`
			Wind   []*float64 `json:"wind_speed_10m_max"`
		} `json:"daily"`
	}
	if err := c.get(ctx, c.forecastURL+"?"+q.Encode(), &body); err != nil {
		return nil, fmt.Errorf("weather: forecast: %w", err)
	}
	at := func(v []*float64, i int) (float64, bool) {
		if i >= len(v) || v[i] == nil {
			return 0, false
		}
		return *v[i], true
	}
	d, h := body.Daily, body.Hourly
	var days []*Forecast
	for n := 0; n < len(d.Time) && n < forecastDays; n++ {
		f := &Forecast{Place: p, NowTempC: body.Current.Temp, NowCode: body.Current.Code, Code: body.Current.Code}
		lo, okLo := at(d.Min, n)
		hi, okHi := at(d.Max, n)
		if !okLo || !okHi {
			break
		}
		f.TempMinC, f.TempMaxC = lo, hi
		if v, ok := at(d.Code, n); ok {
			f.Code = int(v)
		}
		if v, ok := at(d.Wind, n); ok {
			f.WindMaxMS = v
		}
		if v, ok := at(d.Precip, n); ok {
			f.PrecipitationPct = int(math.Round(v))
		}
		for i, ts := range h.Time {
			if !strings.HasPrefix(ts, d.Time[n]) {
				continue
			}
			t, err := time.Parse("2006-01-02T15:04", ts)
			if err != nil {
				continue
			}
			temp, ok := at(h.Temp, i)
			if !ok {
				continue
			}
			hr := Hour{Hour: t.Hour(), TempC: temp}
			if v, ok := at(h.Precip, i); ok {
				hr.PrecipitationPct = int(math.Round(v))
			}
			if v, ok := at(h.Code, i); ok {
				hr.Code = int(v)
			}
			f.Hours = append(f.Hours, hr)
		}
		days = append(days, f)
	}
	if len(days) == 0 {
		return nil, errors.New("weather: forecast: no temperatures for today")
	}
	return days, nil
}

// get fetches a JSON document.
func (c *Client) get(ctx context.Context, u string, into any) error {
	ctx, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "application/json")
	resp, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxBody))
	if err != nil {
		return err
	}
	if resp.StatusCode != http.StatusOK {
		var e struct {
			Reason string `json:"reason"`
		}
		_ = json.Unmarshal(data, &e)
		return fmt.Errorf("HTTP %d: %s", resp.StatusCode, e.Reason)
	}
	return json.Unmarshal(data, into)
}

// Kind groups the WMO weather codes into what people are told: the name
// of the weather (a key of the catalogues, "clear", "rain", ...) and its
// icon.
func Kind(code int) (key, icon string) {
	switch {
	case code == 0:
		return "clear", "☀️"
	case code == 1 || code == 2:
		return "partly_cloudy", "🌤"
	case code == 3:
		return "overcast", "☁️"
	case code == 45 || code == 48:
		return "fog", "🌫"
	case code >= 51 && code <= 57:
		return "drizzle", "🌦"
	case code == 66 || code == 67:
		return "freezing_rain", "🧊"
	case code >= 61 && code <= 65, code >= 80 && code <= 82:
		return "rain", "🌧"
	case code >= 71 && code <= 77, code == 85 || code == 86:
		return "snow", "🌨"
	case code >= 95:
		return "thunderstorm", "⛈"
	}
	return "unknown", "🌡"
}
