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

func (f *fakeRepo) List(context.Context, int64, time.Time, time.Time) ([]*domain.JournalEntry, error) {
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

func TestPrunerRunsAtStartAndStops(t *testing.T) {
	repo := &fakeRepo{removed: 3}
	p := NewPruner(repo, slog.New(slog.NewTextHandler(io.Discard, nil)))
	at := time.Date(2026, 10, 1, 12, 0, 0, 0, time.UTC)
	p.now = func() time.Time { return at }

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- p.Run(ctx) }()
	deadline := time.Now().Add(2 * time.Second)
	for {
		repo.mu.Lock()
		n := len(repo.prunes)
		repo.mu.Unlock()
		if n > 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("no prune at start")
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

// TestPrunerSkipsAClockJump: a round whose wall clock moved away from the
// elapsed time prunes nothing, whichever way it jumped; once the clock is
// back in line the rounds prune again.
func TestPrunerSkipsAClockJump(t *testing.T) {
	repo := &fakeRepo{}
	p := NewPruner(repo, slog.New(slog.NewTextHandler(io.Discard, nil)))
	start := time.Date(2026, 10, 3, 0, 0, 0, 0, time.UTC)
	var (
		wall time.Time
		ran  time.Duration
	)
	p.now = func() time.Time { return wall }
	p.elapsed = func() time.Duration { return ran }
	round := func(w time.Time, e time.Duration) {
		wall, ran = w, e
		p.prune(context.Background())
	}
	round(start, 0)
	round(start.Add(6*time.Hour), 6*time.Hour)
	round(time.Date(2028, 3, 10, 4, 8, 0, 0, time.UTC), 6*time.Hour+time.Minute)
	round(time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC), 7*time.Hour)
	round(start.Add(12*time.Hour+3*time.Minute), 12*time.Hour)

	want := []time.Time{start, start.Add(6 * time.Hour), start.Add(12*time.Hour + 3*time.Minute)}
	if len(repo.prunes) != len(want) {
		t.Fatalf("pruned as of %v, want %v", repo.prunes, want)
	}
	for i := range want {
		if !repo.prunes[i].Equal(want[i]) {
			t.Errorf("round %d pruned as of %v, want %v", i, repo.prunes[i], want[i])
		}
	}
}
