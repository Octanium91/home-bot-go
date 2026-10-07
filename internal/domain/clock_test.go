package domain

import (
	"testing"
	"time"
)

func TestServerTime(t *testing.T) {
	var none *ServerTime
	if _, ok := none.Now(); ok {
		t.Error("a nil ServerTime knows a time")
	}
	none.Observe(time.Now()) // no panic

	var mono time.Duration
	s := &ServerTime{mono: func() time.Duration { return mono }}
	right := time.Date(2026, 10, 7, 19, 0, 0, 0, time.UTC)
	if agrees, known := s.Check(right, time.Minute); agrees || known {
		t.Errorf("nothing observed: %v %v", agrees, known)
	}
	mono = time.Hour
	s.Observe(right)
	mono += 5 * time.Minute
	if now, ok := s.Now(); !ok || !now.Equal(right.Add(5*time.Minute)) {
		t.Errorf("Now = %v %v, want the server's time moved by the elapsed one", now, ok)
	}
	wall := right.Add(5*time.Minute + 30*time.Second)
	if agrees, known := s.Check(wall, 2*time.Minute); !agrees || !known {
		t.Errorf("half a minute off: %v %v", agrees, known)
	}
	jumped := time.Date(2028, 3, 10, 4, 13, 0, 0, time.UTC)
	if agrees, known := s.Check(jumped, 2*time.Minute); agrees || !known {
		t.Errorf("17 months ahead: %v %v", agrees, known)
	}
	mono += ServerTimeFresh
	if agrees, known := s.Check(wall, 2*time.Minute); agrees || known {
		t.Errorf("an old answer: %v %v", agrees, known)
	}
}

func TestClockGuard(t *testing.T) {
	g := ClockGuard{Tolerance: 10 * time.Minute}
	start := time.Date(2026, 10, 3, 0, 0, 0, 0, time.UTC)
	steps := []struct {
		name string
		wall time.Time
		mono time.Duration
		want bool
	}{
		{"anchor", start, 0, true},
		{"in line", start.Add(30 * time.Minute), 30 * time.Minute, true},
		{"within the tolerance", start.Add(45 * time.Minute), 40 * time.Minute, true},
		{"ran ahead 17 months", time.Date(2028, 3, 10, 4, 8, 0, 0, time.UTC), 50 * time.Minute, false},
		{"still ahead, hours on", time.Date(2028, 3, 10, 9, 8, 0, 0, time.UTC), 5*time.Hour + 50*time.Minute, false},
		{"back in line", start.Add(6 * time.Hour), 6 * time.Hour, true},
		{"a step of 30 minutes stays a jump", start.Add(8*time.Hour + 30*time.Minute), 8 * time.Hour, false},
	}
	for _, s := range steps {
		if got := g.Check(s.wall, s.mono); got != s.want {
			t.Errorf("%s: %v, want %v", s.name, got, s.want)
		}
	}
	// Confirmed right, the step is the time.
	g.Anchor(start.Add(8*time.Hour+30*time.Minute), 8*time.Hour)
	if !g.Check(start.Add(9*time.Hour+30*time.Minute), 9*time.Hour) {
		t.Error("in line with the new anchor")
	}
}
