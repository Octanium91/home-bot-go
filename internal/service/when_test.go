package service

import (
	"testing"
	"time"
)

func TestParseWhen(t *testing.T) {
	// Saturday 5 December 2026, 17:30 local.
	now := time.Date(2026, 12, 5, 17, 30, 0, 0, time.UTC)
	day := func(m time.Month, d int) time.Time { return time.Date(2026, m, d, 0, 0, 0, 0, time.UTC) }
	cases := []struct {
		in, rest string
		date     time.Time
		minutes  int
	}{
		{"Гости 20.12 18:00", "Гости", day(12, 20), 18 * 60},
		{"Кино с гостями завтра в 19:00", "Кино с гостями", day(12, 6), 19 * 60},
		{"Лікар у середу о 15:30", "Лікар", day(12, 9), 15*60 + 30},
		{"Новый год у нас 31.12", "Новый год у нас", day(12, 31), -1},
		{"Day of the city 12.01", "Day of the city", time.Date(2027, 1, 12, 0, 0, 0, 0, time.UTC), -1},
		{"Встреча 01.03.2027 9:15", "Встреча", time.Date(2027, 3, 1, 0, 0, 0, 0, time.UTC), 9*60 + 15},
		{"в субботу генеральная уборка", "генеральная уборка", day(12, 5), -1},
		{"Позвонить маме в 16:00", "Позвонить маме", day(12, 6), 16 * 60},
		{"Купить ёлку", "Купить ёлку", time.Time{}, -1},
		{"Pay the bill 31.02", "Pay the bill 31.02", time.Time{}, -1},
		{"Гости послезавтра", "Гости", day(12, 7), -1},
	}
	for _, c := range cases {
		rest, w := ParseWhen(c.in, now)
		if rest != c.rest || !w.Date.Equal(c.date) || w.Minutes != c.minutes {
			t.Errorf("ParseWhen(%q) = %q, %v %d; want %q, %v %d", c.in, rest, w.Date.Format(time.DateOnly), w.Minutes,
				c.rest, c.date.Format(time.DateOnly), c.minutes)
		}
	}
}
