package journal

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"sync"
	"testing"
	"time"

	"github.com/Octanium91/home-bot-go/internal/domain"
)

// fakeRepo records journal calls.
type fakeRepo struct {
	mu      sync.Mutex
	entries []domain.JournalEntry
	addErr  error
	prunes  []time.Time
	removed int64
}

func (f *fakeRepo) Add(ctx context.Context, e *domain.JournalEntry) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	if f.addErr != nil {
		return f.addErr
	}
	f.entries = append(f.entries, *e)
	return nil
}

func (f *fakeRepo) List(context.Context, int64, time.Time, time.Time, ...string) ([]*domain.JournalEntry, error) {
	return nil, nil
}

func (f *fakeRepo) Prune(_ context.Context, now time.Time) (int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.prunes = append(f.prunes, now)
	return f.removed, nil
}

func TestRecord(t *testing.T) {
	// A nil repository is a no-op.
	Record(context.Background(), nil, domain.JournalEntry{Type: "x"})

	repo := &fakeRepo{}
	entry := domain.JournalEntry{UserID: 7, Category: domain.JournalFinance, Type: domain.EntryRentPaid,
		Details: map[string]any{"period": "2026-10"}}
	// The write outlives a context the caller has already given up on.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	Record(ctx, repo, entry)
	if len(repo.entries) != 1 || repo.entries[0].Type != domain.EntryRentPaid || repo.entries[0].UserID != 7 {
		t.Fatalf("entries = %+v", repo.entries)
	}

	// A failing journal never fails the caller: Record has no error to return.
	repo.addErr = errors.New("db down")
	Record(context.Background(), repo, entry)
	if len(repo.entries) != 1 {
		t.Errorf("failed write stored: %+v", repo.entries)
	}
}

func TestPrunerWaitsAndStops(t *testing.T) {
	repo := &fakeRepo{removed: 3}
	at := time.Date(2026, 10, 1, 12, 0, 0, 0, time.UTC)
	server := &domain.ServerTime{}
	server.Observe(at)
	p := NewPruner(repo, server, slog.New(slog.NewTextHandler(io.Discard, nil)))
	p.first, p.interval = 10*time.Millisecond, 10*time.Millisecond
	p.now = func() time.Time { return at }

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- p.Run(ctx) }()
	deadline := time.Now().Add(2 * time.Second)
	for {
		repo.mu.Lock()
		n := len(repo.prunes)
		repo.mu.Unlock()
		if n > 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("no second prune")
		}
		time.Sleep(5 * time.Millisecond)
	}
	cancel()
	if err := <-done; err != nil {
		t.Errorf("Run = %v, want nil on cancellation", err)
	}
	if !repo.prunes[0].Equal(at) {
		t.Errorf("pruned as of %v, want %v", repo.prunes[0], at)
	}
}

// TestPrunerChecksTheClock: a round prunes only by a wall clock that agrees
// with Telegram's time; without it, or with a clock that ran ahead (as it
// did for hours on 2026-10-07), nothing is deleted.
func TestPrunerChecksTheClock(t *testing.T) {
	repo := &fakeRepo{}
	server := &domain.ServerTime{}
	p := NewPruner(repo, server, slog.New(slog.NewTextHandler(io.Discard, nil)))
	right := time.Date(2026, 10, 7, 19, 0, 0, 0, time.UTC)
	var wall time.Time
	p.now = func() time.Time { return wall }

	wall = right
	p.prune(context.Background())
	if len(repo.prunes) != 0 {
		t.Fatal("pruned without Telegram's time")
	}
	server.Observe(right)
	wall = time.Date(2028, 3, 10, 4, 13, 0, 0, time.UTC)
	p.prune(context.Background())
	if len(repo.prunes) != 0 {
		t.Fatal("pruned by a clock 17 months ahead")
	}
	wall = right.Add(3 * time.Minute)
	p.prune(context.Background())
	if len(repo.prunes) != 1 || !repo.prunes[0].Equal(wall) {
		t.Errorf("pruned as of %v, want %v", repo.prunes, wall)
	}
}
