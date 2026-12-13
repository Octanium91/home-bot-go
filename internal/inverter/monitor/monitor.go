// Package monitor polls every enabled inverter, runs each telemetry sample
// through a persisted event FSM and turns state changes (grid lost, battery
// low, prolonged overheat, ...) into notifications.
//
// Structure:
//
//   - evaluator.go holds the pure decision logic (Evaluate / EvaluateFailure)
//     so every rule can be unit-tested with a fake clock and no I/O.
//   - poller.go runs one goroutine per inverter: read, evaluate, persist,
//     notify, with reconnects and exponential backoff while offline.
//   - notify.go resolves the per-inverter alert toggles and the owner's
//     language / chat and formats the alert text.
//   - status.go renders the human-readable status summary shown by the
//     Telegram /status command and the Status button under alerts.
//   - monitor.go (this file) owns the set of pollers and reconciles it with
//     the database on Reload.
package monitor

import (
	"context"
	"fmt"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Octanium91/home-bot-go/internal/domain"
	"github.com/Octanium91/home-bot-go/internal/i18n"
)

// reloadInterval is how often Run re-reads the inverter list on its own, so
// changes made outside the Telegram handlers (or a failed initial load) are
// picked up without a restart.
const reloadInterval = time.Minute

// Monitor supervises one poller per enabled inverter.
//
// It is safe for concurrent use: Reload, State, Refresh and SetNotifier may
// be called from Telegram handlers while Run is blocking.
type Monitor struct {
	repos  *domain.Repositories
	tr     *i18n.Translator
	open   domain.DriverFactory
	cfg    domain.MonitorConfig
	logger *slog.Logger

	notifierMu sync.RWMutex
	notifier   domain.Notifier
	// server is Telegram's time, which the pollers check the wall clock
	// against before they date the history and the days by it.
	server atomic.Pointer[domain.ServerTime]

	mu      sync.Mutex
	pollers map[int64]*poller
	// closed is set once Run has shut the pollers down; later Reload calls
	// become no-ops so nothing is leaked during shutdown.
	closed bool

	// capacity is the energy of one percent of each battery, learnt from
	// the history (capacity.go).
	capMu    sync.Mutex
	capacity map[int64]capacityEstimate
}

// New creates a Monitor. cfg zero fields are replaced by defaults
// (domain.MonitorConfig.WithDefaults); the notifier is attached later with
// SetNotifier because the Telegram bot that implements it needs the Monitor
// itself as a dependency.
func New(repos *domain.Repositories, tr *i18n.Translator, open domain.DriverFactory, cfg domain.MonitorConfig, logger *slog.Logger) *Monitor {
	if logger == nil {
		logger = slog.Default()
	}
	return &Monitor{
		repos:   repos,
		tr:      tr,
		open:    open,
		cfg:     cfg.WithDefaults(),
		logger:  logger,
		pollers: make(map[int64]*poller),
	}
}

// SetNotifier attaches (or replaces) the delivery channel for alerts. Until
// it is set, events are evaluated and stored but not sent.
func (m *Monitor) SetNotifier(n domain.Notifier) {
	m.notifierMu.Lock()
	defer m.notifierMu.Unlock()
	m.notifier = n
}

// SetServerTime attaches the time the pollers check the wall clock against
// (domain.ServerTime, filled in by the Telegram bot).
func (m *Monitor) SetServerTime(s *domain.ServerTime) { m.server.Store(s) }

// getNotifier returns the current notifier (nil when none is set).
func (m *Monitor) getNotifier() domain.Notifier {
	m.notifierMu.RLock()
	defer m.notifierMu.RUnlock()
	return m.notifier
}

// Config returns the effective (defaulted) configuration.
func (m *Monitor) Config() domain.MonitorConfig { return m.cfg }

// Run performs an initial Reload, then blocks until ctx is cancelled,
// re-reconciling the poller set every reloadInterval. It stops every poller
// before returning and always returns nil on cancellation: a failed initial
// load is logged (and retried by the periodic reload) rather than taking
// the whole application down.
func (m *Monitor) Run(ctx context.Context) error {
	if err := m.Reload(ctx); err != nil {
		m.logger.Error("monitor: initial reload failed", "err", err)
	}
	ticker := time.NewTicker(reloadInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			m.stopAll()
			return nil
		case <-ticker.C:
			if err := m.Reload(ctx); err != nil {
				m.logger.Warn("monitor: periodic reload failed", "err", err)
			}
		}
	}
}

// Reload reconciles the running pollers with repos.Inverters.ListEnabled:
// it starts pollers for new inverters, stops those whose row disappeared or
// was disabled and restarts those whose connection or threshold settings
// changed (a restart reloads the persisted state, so timers are kept).
// Alert toggles are read per event and never need a restart.
//
// Reload is safe to call concurrently; calls are serialised.
func (m *Monitor) Reload(ctx context.Context) error {
	invs, err := m.repos.Inverters.ListEnabled(ctx)
	if err != nil {
		return fmt.Errorf("monitor: list enabled inverters: %w", err)
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return nil
	}

	want := make(map[int64]*domain.Inverter, len(invs))
	for _, inv := range invs {
		if inv == nil || !inv.Enabled {
			continue
		}
		want[inv.ID] = inv
	}

	for id, p := range m.pollers {
		inv, keep := want[id]
		if keep && !inverterChanged(p.inverter(), inv) {
			continue
		}
		reason := "removed or disabled"
		if keep {
			reason = "settings changed"
		}
		m.logger.Info("monitor: stopping poller", "inverter", id, "reason", reason)
		p.stop()
		delete(m.pollers, id)
	}
	for id, inv := range want {
		if _, running := m.pollers[id]; running {
			continue
		}
		p := newPoller(m, inv)
		m.pollers[id] = p
		p.start()
		m.logger.Info("monitor: started poller", "inverter", id, "address", inv.Address(), "protocol", inv.Protocol)
	}
	return nil
}

// State returns a copy of the current FSM state of an inverter, or false
// when no poller is running for it.
func (m *Monitor) State(inverterID int64) (*domain.InverterState, bool) {
	m.mu.Lock()
	p, ok := m.pollers[inverterID]
	m.mu.Unlock()
	if !ok {
		return nil, false
	}
	return p.snapshot(), true
}

// Refresh forces an immediate read and evaluation of the inverter (used by
// /status so the user sees live values). It returns the fresh sample, or
// the read error; domain.ErrNotFound is returned when no poller runs for the
// id. Events detected by the forced sample are handled exactly like
// scheduled ones.
func (m *Monitor) Refresh(ctx context.Context, inverterID int64) (*domain.Telemetry, error) {
	m.mu.Lock()
	p, ok := m.pollers[inverterID]
	m.mu.Unlock()
	if !ok {
		return nil, fmt.Errorf("monitor: inverter %d is not monitored: %w", inverterID, domain.ErrNotFound)
	}
	return p.refresh(ctx)
}

// stopAll stops every poller and marks the monitor closed.
func (m *Monitor) stopAll() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.closed = true
	for id, p := range m.pollers {
		p.stop()
		delete(m.pollers, id)
	}
}

// inverterChanged reports whether the fields that influence polling or
// evaluation differ between two versions of an inverter row. UpdatedAt and
// LastSeenAt are deliberately ignored: the monitor itself touches
// last_seen_at on every successful read, and restarting on that would
// reset the connection every Reload.
func inverterChanged(a, b *domain.Inverter) bool {
	return a.Name != b.Name ||
		a.Model != b.Model ||
		a.Host != b.Host ||
		a.Port != b.Port ||
		a.Protocol != b.Protocol ||
		a.LoggerSerial != b.LoggerSerial ||
		a.UnitID != b.UnitID ||
		a.RatedPowerW != b.RatedPowerW ||
		a.BatteryLowPct != b.BatteryLowPct ||
		a.OverheatTempC != b.OverheatTempC ||
		a.Enabled != b.Enabled ||
		a.Mode != b.Mode ||
		a.GridTrace != b.GridTrace
}
