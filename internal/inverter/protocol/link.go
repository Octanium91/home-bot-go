package protocol

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"sync"
	"time"
)

// DefaultTimeout is used when a transport is created with a non-positive
// timeout.
const DefaultTimeout = 5 * time.Second

// link is the connection management shared by ModbusTCP and SolarmanV5:
// a lazily dialled TCP connection guarded by a mutex, per-call deadlines
// derived from the transport timeout and the context, and automatic
// teardown on any error so the next call re-dials.
type link struct {
	addr    string
	timeout time.Duration
	log     *slog.Logger

	mu   sync.Mutex
	conn net.Conn
}

func newLink(addr string, timeout time.Duration, name string) link {
	if timeout <= 0 {
		timeout = DefaultTimeout
	}
	return link{
		addr:    addr,
		timeout: timeout,
		log:     slog.Default().With("transport", name, "addr", addr),
	}
}

// exchange runs fn with an open connection while holding the mutex.
//
// A deadline of min(ctx deadline, now+timeout) is applied to the socket for
// the whole exchange; cancelling ctx also interrupts a blocked read or
// write. When fn returns an error the connection is closed so that a
// desynchronised stream or a dead peer never survives into the next call.
// A context that becomes done only after fn has completed does not fail the
// exchange: the data already arrived and the connection stays usable.
func (l *link) exchange(ctx context.Context, fn func(conn net.Conn) error) error {
	l.mu.Lock()
	defer l.mu.Unlock()

	if err := ctx.Err(); err != nil {
		return err
	}
	if l.conn == nil {
		d := net.Dialer{Timeout: l.timeout}
		conn, err := d.DialContext(ctx, "tcp", l.addr)
		if err != nil {
			return fmt.Errorf("dial %s: %w", l.addr, err)
		}
		l.log.Debug("connected")
		l.conn = conn
	}
	conn := l.conn

	deadline := time.Now().Add(l.timeout)
	if d, ok := ctx.Deadline(); ok && d.Before(deadline) {
		deadline = d
	}
	if err := conn.SetDeadline(deadline); err != nil {
		l.drop()
		return fmt.Errorf("set deadline: %w", err)
	}
	// Interrupt blocking I/O when the context is cancelled before the deadline.
	hookDone := make(chan struct{})
	stop := context.AfterFunc(ctx, func() {
		defer close(hookDone)
		_ = conn.SetDeadline(time.Now())
	})
	err := fn(conn)
	if !stop() {
		// The context became done while fn was running (or in the instant
		// after its last read) and the hook is already on its way. Wait for
		// it: otherwise it may expire the kept connection after the mutex is
		// released and time out the next, perfectly healthy exchange. The
		// next exchange re-arms the deadline above, so a hook that has
		// finished is harmless.
		<-hookDone
	}
	if err != nil {
		l.drop()
		// Prefer the context error so callers can test errors.Is(err,
		// context.DeadlineExceeded / context.Canceled).
		if cerr := ctx.Err(); cerr != nil {
			return fmt.Errorf("%w (%v)", cerr, err)
		}
		var nerr net.Error
		// The connection's deadline is the context's when that comes
		// first, and it may expire an instant before the context's own
		// timer marks it done: that timeout is the context's.
		if dl, ok := ctx.Deadline(); ok && !time.Now().Before(dl) && errors.As(err, &nerr) && nerr.Timeout() {
			return fmt.Errorf("%w (%v)", context.DeadlineExceeded, err)
		}
		if errors.As(err, &nerr) && nerr.Timeout() {
			return fmt.Errorf("timeout after %s: %w", l.timeout, err)
		}
		return err
	}
	return nil
}

// drop closes the current connection (if any). Must be called with mu held.
func (l *link) drop() {
	if l.conn != nil {
		l.log.Debug("closing connection")
		_ = l.conn.Close()
		l.conn = nil
	}
}

// Close closes the current connection; the next call re-dials.
func (l *link) Close() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.conn == nil {
		return nil
	}
	err := l.conn.Close()
	l.conn = nil
	return err
}

// Addr returns the "host:port" the transport talks to.
func (l *link) Addr() string { return l.addr }

// writeAll writes buf fully to conn.
func writeAll(conn net.Conn, buf []byte) error {
	for len(buf) > 0 {
		n, err := conn.Write(buf)
		if err != nil {
			return fmt.Errorf("write: %w", err)
		}
		buf = buf[n:]
	}
	return nil
}
