package weather

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

func servers(t *testing.T, geo, forecast func(w http.ResponseWriter, r *http.Request)) *Client {
	t.Helper()
	g := httptest.NewServer(http.HandlerFunc(geo))
	f := httptest.NewServer(http.HandlerFunc(forecast))
	t.Cleanup(g.Close)
	t.Cleanup(f.Close)
	return New().WithURLs(g.URL, f.URL)
}

func TestToday(t *testing.T) {
	var geoCalls, fcCalls atomic.Int32
	c := servers(t, func(w http.ResponseWriter, r *http.Request) {
		geoCalls.Add(1)
		if r.URL.Query().Get("name") != "Київ" || r.URL.Query().Get("language") != "uk" || r.URL.Query().Get("count") != "10" {
			t.Errorf("geocoding query = %v", r.URL.Query())
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"results": []any{
			map[string]any{"name": "Київщина", "country": "Україна", "latitude": 1, "longitude": 1, "population": 9000000},
			map[string]any{"name": "Київ", "country": "Україна", "latitude": 50.4501, "longitude": 30.5234, "population": 2900000},
		}})
	}, func(w http.ResponseWriter, r *http.Request) {
		fcCalls.Add(1)
		q := r.URL.Query()
		if q.Get("latitude") != "50.4501" || q.Get("timezone") != "auto" || q.Get("wind_speed_unit") != "ms" || q.Get("forecast_days") != "2" {
			t.Errorf("forecast query = %v", q)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"current": map[string]any{"temperature_2m": -1.4, "weather_code": 3},
			"hourly": map[string]any{"time": []any{"2026-12-05T00:00", "2026-12-05T13:00"}, "temperature_2m": []any{-3.1, 0.8},
				"precipitation_probability": []any{10, 70}, "weather_code": []any{3, 71}},
			"daily": map[string]any{"time": []any{"2026-12-05", "2026-12-06"}, "weather_code": []any{71, 0},
				"temperature_2m_max": []any{1.2, 4}, "temperature_2m_min": []any{-3.6, -1},
				"precipitation_probability_max": []any{65, 5}, "wind_speed_10m_max": []any{7.3, 2}},
		})
	})
	now := time.Date(2026, 12, 5, 8, 0, 0, 0, time.UTC)
	c.now = func() time.Time { return now }
	f, err := c.Today(context.Background(), " Київ ")
	if err != nil {
		t.Fatal(err)
	}
	if f.Place.Name != "Київ" || f.Code != 71 || f.TempMinC != -3.6 || f.TempMaxC != 1.2 || f.PrecipitationPct != 65 ||
		f.WindMaxMS != 7.3 || f.NowTempC != -1.4 || f.NowCode != 3 || len(f.Hours) != 2 ||
		f.Hours[1] != (Hour{Hour: 13, TempC: 0.8, PrecipitationPct: 70, Code: 71}) {
		t.Errorf("forecast = %+v", f)
	}
	// Cached: the place for good, the forecast for an hour.
	if _, err := c.Today(context.Background(), "київ"); err != nil || geoCalls.Load() != 1 || fcCalls.Load() != 1 {
		t.Errorf("second call: %v, geo %d, forecast %d", err, geoCalls.Load(), fcCalls.Load())
	}
	now = now.Add(61 * time.Minute)
	if _, err := c.Today(context.Background(), "Київ"); err != nil || geoCalls.Load() != 1 || fcCalls.Load() != 2 {
		t.Errorf("an hour later: %v, geo %d, forecast %d", err, geoCalls.Load(), fcCalls.Load())
	}
}

func TestTodayErrors(t *testing.T) {
	c := servers(t, func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{})
	}, func(w http.ResponseWriter, _ *http.Request) {})
	if _, err := c.Today(context.Background(), "Nowhere"); !errors.Is(err, ErrUnknownCity) {
		t.Errorf("unknown city: %v", err)
	}
	if _, err := c.Today(context.Background(), " "); !errors.Is(err, ErrUnknownCity) {
		t.Errorf("no city: %v", err)
	}
	c = servers(t, func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"results": []any{map[string]any{"name": "X", "latitude": 1, "longitude": 2}}})
	}, func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"error":true,"reason":"bad variable"}`))
	})
	if _, err := c.Today(context.Background(), "X"); err == nil {
		t.Error("a refused forecast gave no error")
	}
}

func TestLookupPrefersTheExactName(t *testing.T) {
	// The Russian search of a Ukrainian name finds a village that starts
	// like it; Ukrainian finds the city: the first language with the exact
	// name wins, only the first answer of a language counts as a fallback.
	var langs []string
	c := servers(t, func(w http.ResponseWriter, r *http.Request) {
		lang := r.URL.Query().Get("language")
		langs = append(langs, lang)
		res := []any{}
		switch lang {
		case "uk":
			res = append(res, map[string]any{"name": "Березанка", "latitude": 49.8, "longitude": 26.9, "population": 300})
		case "ru":
			res = append(res, map[string]any{"name": "Березань", "latitude": 50.31, "longitude": 31.47, "population": 220000})
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"results": res})
	}, func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"daily": map[string]any{"time": []any{"2026-12-05"}, "weather_code": []any{0},
			"temperature_2m_max": []any{1}, "temperature_2m_min": []any{0}}})
	})
	f, err := c.Today(context.Background(), "Березань")
	if err != nil || f.Place.Lat != 50.31 || len(langs) != 2 {
		t.Errorf("place = %+v, %v, languages asked %v", f, err, langs)
	}

	// Nowhere the exact name: the most populous of the first language.
	c = servers(t, func(w http.ResponseWriter, r *http.Request) {
		res := []any{}
		if r.URL.Query().Get("language") == "ru" {
			res = append(res, map[string]any{"name": "Abc-1", "latitude": 1, "longitude": 1, "population": 10},
				map[string]any{"name": "Abc-2", "latitude": 2, "longitude": 2, "population": 99})
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"results": res})
	}, func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"daily": map[string]any{"time": []any{"2026-12-05"}, "weather_code": []any{0},
			"temperature_2m_max": []any{1}, "temperature_2m_min": []any{0}}})
	})
	if f, err := c.Today(context.Background(), "Abc"); err != nil || f.Place.Lat != 2 {
		t.Errorf("fallback = %+v, %v", f, err)
	}
}

func TestKind(t *testing.T) {
	for code, want := range map[int]string{0: "clear", 2: "partly_cloudy", 3: "overcast", 45: "fog", 53: "drizzle",
		63: "rain", 81: "rain", 67: "freezing_rain", 73: "snow", 86: "snow", 95: "thunderstorm", 42: "unknown"} {
		if got, _ := Kind(code); got != want {
			t.Errorf("Kind(%d) = %s, want %s", code, got, want)
		}
	}
}

func TestTomorrow(t *testing.T) {
	c := servers(t, func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"results": []any{map[string]any{"name": "X", "latitude": 1, "longitude": 2}}})
	}, func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"hourly": map[string]any{"time": []any{"2026-12-05T13:00", "2026-12-06T13:00"}, "temperature_2m": []any{1, 7},
				"precipitation_probability": []any{0, 90}, "weather_code": []any{0, 63}},
			"daily": map[string]any{"time": []any{"2026-12-05", "2026-12-06"}, "weather_code": []any{0, 63},
				"temperature_2m_max": []any{2, 8}, "temperature_2m_min": []any{-1, 3}},
		})
	})
	f, err := c.Day(context.Background(), "X", 1)
	if err != nil || f.Code != 63 || f.TempMaxC != 8 || len(f.Hours) != 1 || f.Hours[0].PrecipitationPct != 90 {
		t.Errorf("tomorrow = %+v, %v", f, err)
	}
	if _, err := c.Day(context.Background(), "X", 2); err == nil {
		t.Error("a forecast 2 days ahead")
	}
}
