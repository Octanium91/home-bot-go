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
	// firstPrune is how long after start-up the first round runs: by then
	// the bot has asked Telegram, whose time the wall clock is checked
	// against.
	firstPrune = 5 * time.Minute
	// clockTolerance is how far the wall clock may be off Telegram's time
	// for a round to prune.
	clockTolerance = 10 * time.Minute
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

// Pruner removes the history older than the owners' retention, and what a
// wall clock that ran ahead dated in the future.
type Pruner struct {
	repo     domain.JournalRepository
	logger   *slog.Logger
	first    time.Duration
	interval time.Duration
	// now is the wall clock, which dates the cutoffs; server is the time it
	// is checked against.
	now    func() time.Time
	server *domain.ServerTime
}

// NewPruner creates a Pruner that prunes by the wall clock while it agrees
// with server (Telegram's time); the logger may be nil (slog.Default).
func NewPruner(repo domain.JournalRepository, server *domain.ServerTime, logger *slog.Logger) *Pruner {
	if logger == nil {
		logger = slog.Default()
	}
	return &Pruner{
		repo: repo, logger: logger.With("component", "journal"), first: firstPrune, interval: PruneInterval,
		now: time.Now, server: server,
	}
}

// Run prunes firstPrune after start-up and then every PruneInterval until
// ctx is cancelled. It returns nil on cancellation; failures are logged and
// retried on the next round.
func (p *Pruner) Run(ctx context.Context) error {
	timer := time.NewTimer(p.first)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-timer.C:
			p.prune(ctx)
			timer.Reset(p.interval)
		}
	}
}

// prune runs one round, only with a wall clock that agrees with Telegram's
// time: pruning deletes by the clock, and one that ran ahead would take the
// whole history with it (it did 17 months ahead, for hours, on 2026-10-07;
// a guard of the clock against itself takes such a step for the time once
// it holds). Without Telegram's time (no answer lately) the round waits for
// the next one. A checked clock also deletes what a jump dated in the future
// (domain.JournalRepository.Prune).
func (p *Pruner) prune(ctx context.Context) {
	now := p.now()
	agrees, known := p.server.Check(now, clockTolerance)
	switch {
	case !known:
		p.logger.Info("journal: Telegram's time is not known, pruning waits", "now", now.Round(0))
		return
	case !agrees:
		server, _ := p.server.Now()
		p.logger.Warn("journal: the wall clock is off Telegram's time, pruning skipped",
			"now", now.Round(0), "telegram", server.Round(time.Second))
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
