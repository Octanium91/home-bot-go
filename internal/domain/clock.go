package domain

import (
	"sync"
	"time"
)

// The host cannot tell a wrong wall clock by itself: its time sync took the
// time of a broken server and ran 17 months ahead on 2026-10-03, for 24
// minutes, and again on 2026-10-07, for hours, "synchronized" all along.
// The wall clock dates what is stored (history rows, the days of the home)
// and the cutoffs of pruning, so it is checked first: against the time of
// Telegram's servers (ServerTime) and, while that is not known, against
// itself (ClockGuard).

// ServerTimeFresh is how long an answer of the server tells its time; the
// bot asks Telegram every 30 s while it is reachable.
const ServerTimeFresh = 10 * time.Minute

// monoStart is the origin of the monotonic readings of ServerTime.
var monoStart = time.Now()

// ServerTime keeps the time of a server the bot trusts, Telegram's (the Date
// header of its answers), against the monotonic clock. Safe for concurrent
// use; the zero value, and a nil one, know nothing.
type ServerTime struct {
	mu    sync.Mutex
	at    time.Time     // the server's time when it was seen
	seen  time.Duration // when it was seen, on the monotonic clock
	known bool
	// mono is the time on a clock that does not jump (tests replace it).
	mono func() time.Duration
}

func (s *ServerTime) elapsed() time.Duration {
	if s.mono != nil {
		return s.mono()
	}
	return time.Since(monoStart)
}

// Observe records t, the server's time now.
func (s *ServerTime) Observe(t time.Time) {
	if s == nil || t.IsZero() {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.at, s.seen, s.known = t.Round(0), s.elapsed(), true
}

// Now returns the server's time now; false when the server told none within
// ServerTimeFresh.
func (s *ServerTime) Now() (time.Time, bool) {
	if s == nil {
		return time.Time{}, false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.known {
		return time.Time{}, false
	}
	age := s.elapsed() - s.seen
	if age < 0 || age > ServerTimeFresh {
		return time.Time{}, false
	}
	return s.at.Add(age), true
}

// Check compares wall with the server's time: agrees when they are within
// tolerance; known is false (and agrees too) when the server's time is not
// known.
func (s *ServerTime) Check(wall time.Time, tolerance time.Duration) (agrees, known bool) {
	t, ok := s.Now()
	if !ok {
		return false, false
	}
	return absDuration(wall.Round(0).Sub(t)) <= tolerance, true
}

// ClockGuard notices the wall clock jumping against the monotonic one while
// nothing better is known: Check compares how far the wall clock moved since
// the anchor with the time that elapsed, and a drift beyond Tolerance is a
// jump. It never takes a jump for the new time by itself (a wrong time can
// last for hours): Anchor, with a wall clock confirmed by ServerTime, does.
// Not safe for concurrent use.
type ClockGuard struct {
	Tolerance time.Duration

	anchorWall time.Time
	anchorMono time.Duration
}

// Anchor takes wall, known to be right, as the time at mono.
func (g *ClockGuard) Anchor(wall time.Time, mono time.Duration) {
	g.anchorWall, g.anchorMono = wall.Round(0), mono
}

// Check reports whether wall, the wall clock now, agrees with mono, the
// time elapsed by a clock that does not jump; the first call anchors.
func (g *ClockGuard) Check(wall time.Time, mono time.Duration) bool {
	if g.anchorWall.IsZero() {
		g.Anchor(wall, mono)
		return true
	}
	drift := wall.Round(0).Sub(g.anchorWall) - (mono - g.anchorMono)
	return absDuration(drift) <= g.Tolerance
}

func absDuration(d time.Duration) time.Duration {
	if d < 0 {
		return -d
	}
	return d
}
