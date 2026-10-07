package monitor

import (
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/Octanium91/home-bot-go/internal/domain"
)

// TestClockSane: the history and the days are dated by a wall clock that
// agrees with Telegram's time, or, while that is not known, by one that has
// not jumped; back in line, the state forgets the times the jump left ahead.
func TestClockSane(t *testing.T) {
	m := &Monitor{}
	p := &poller{m: m, logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
		clock: domain.ClockGuard{Tolerance: clockTolerance}, state: &domain.InverterState{}}
	right := time.Now()
	ahead := right.Add(520 * 24 * time.Hour)

	// No Telegram (no internet): the clock against itself.
	if !p.clockSane(right, 0) || !p.clockSane(right.Add(time.Minute), time.Minute) {
		t.Fatal("a steady clock without Telegram's time")
	}
	if p.clockSane(ahead, 2*time.Minute) {
		t.Fatal("a jump without Telegram's time")
	}

	// Telegram's time: a clock off it is off, for as long as it is.
	server := &domain.ServerTime{}
	server.Observe(right)
	m.SetServerTime(server)
	p.state.LastHistoryAt = &ahead
	if p.clockSane(ahead, 5*time.Hour) {
		t.Fatal("17 months ahead of Telegram's time")
	}
	if !p.clockSane(right, 5*time.Hour) {
		t.Fatal("in line with Telegram's time")
	}
	if p.state.LastHistoryAt != nil {
		t.Errorf("the time left ahead is kept: %v", p.state.LastHistoryAt)
	}
	// Confirmed, the clock anchors the guard for when Telegram is gone.
	m.SetServerTime(nil)
	if !p.clockSane(right.Add(time.Minute), 5*time.Hour+time.Minute) {
		t.Error("the guard is not anchored at the confirmed time")
	}
}
