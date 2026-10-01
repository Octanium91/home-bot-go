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
	now      func() time.Time
}

// NewPruner creates a Pruner; the logger may be nil (slog.Default).
func NewPruner(repo domain.JournalRepository, logger *slog.Logger) *Pruner {
	if logger == nil {
		logger = slog.Default()
	}
	return &Pruner{repo: repo, logger: logger.With("component", "journal"), interval: PruneInterval, now: time.Now}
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

// prune runs one round.
func (p *Pruner) prune(ctx context.Context) {
	removed, err := p.repo.Prune(ctx, p.now())
	switch {
	case err != nil && ctx.Err() == nil:
		p.logger.Warn("journal: prune history", "removed", removed, "err", err)
	case removed > 0:
		p.logger.Info("journal: pruned history", "removed", removed)
	}
}
