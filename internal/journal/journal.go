// Package journal writes the house event journal (domain.JournalRepository)
// and prunes the history to each owner's retention.
//
// Every package that observes or causes an event of the house records it
// with Record; docs/ARCHITECTURE.md §11 lists the categories and types, and a
// new kind of event must be added there as well.
package journal

import (
	"context"
	"log/slog"
	"time"

	"github.com/Octanium91/home-bot-go/internal/domain"
)

const (
	// writeTimeout bounds one journal write.
	writeTimeout = 10 * time.Second
	// PruneInterval is how often the history is pruned.
	PruneInterval = 6 * time.Hour
	// clockJump is how far the wall clock may move away from the elapsed
	// time before a pruning round is skipped.
	clockJump = 10 * time.Minute
)

// Record stores e in the journal. A nil repository (tests, minimal wiring)
// makes it a no-op, and a failure is only logged: the journal must never fail
// the action it records. The write outlives ctx (bounded by writeTimeout) so
// a handler giving up does not lose the entry.
func Record(ctx context.Context, repo domain.JournalRepository, e domain.JournalEntry) {
	if repo == nil {
		return
	}
	if e.ActorID == 0 {
		// Who caused the entry: the user whose request is being handled.
		e.ActorID = domain.ActorFrom(ctx)
	}
	wctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), writeTimeout)
	defer cancel()
	if err := repo.Add(wctx, &e); err != nil {
		slog.Warn("journal: record entry", "category", e.Category, "type", e.Type, "user_id", e.UserID, "err", err)
	}
}

// Pruner removes the history older than the owners' retention.
type Pruner struct {
	repo     domain.JournalRepository
	logger   *slog.Logger
	interval time.Duration
	// now is the wall clock, which dates the cutoffs; elapsed is the time
	// since the pruner was made by a clock that does not jump.
	now     func() time.Time
	elapsed func() time.Duration
	// anchor and anchorElapsed are both clocks at the first round.
	anchor        time.Time
	anchorElapsed time.Duration
}

// NewPruner creates a Pruner; the logger may be nil (slog.Default).
func NewPruner(repo domain.JournalRepository, logger *slog.Logger) *Pruner {
	if logger == nil {
		logger = slog.Default()
	}
	made := time.Now()
	return &Pruner{
		repo: repo, logger: logger.With("component", "journal"), interval: PruneInterval,
		now: time.Now, elapsed: func() time.Duration { return time.Since(made) },
	}
}

// Run prunes once right away and then every PruneInterval until ctx is
// cancelled. It returns nil on cancellation; failures are logged and retried
// on the next round.
func (p *Pruner) Run(ctx context.Context) error {
	p.prune(ctx)
	ticker := time.NewTicker(p.interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
			p.prune(ctx)
		}
	}
}

// prune runs one round, unless the wall clock moved away from the elapsed
// time since the first round: a clock running ahead would take the whole
// history with it (on 2026-10-03 the server's ran 17 months ahead for 24
// minutes). Rounds are skipped until the clock is back in line; a clock
// already wrong at the first round goes unnoticed.
func (p *Pruner) prune(ctx context.Context) {
	now, elapsed := p.now().Round(0), p.elapsed()
	if p.anchor.IsZero() {
		p.anchor, p.anchorElapsed = now, elapsed
	}
	if drift := now.Sub(p.anchor) - (elapsed - p.anchorElapsed); drift > clockJump || drift < -clockJump {
		p.logger.Warn("journal: the wall clock jumped, pruning skipped", "drift", drift.Round(time.Second))
		return
	}
	removed, err := p.repo.Prune(ctx, now)
	switch {
	case err != nil && ctx.Err() == nil:
		p.logger.Warn("journal: prune history", "removed", removed, "err", err)
	case removed > 0:
		p.logger.Info("journal: pruned history", "removed", removed)
	}
}
