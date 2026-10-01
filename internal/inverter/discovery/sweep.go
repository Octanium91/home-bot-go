package discovery

import (
	"context"
	"net"
	"net/netip"
	"strconv"
	"sync"

	"golang.org/x/sync/errgroup"
)

// endpoint is one host:port pair of the sweep.
type endpoint struct {
	host netip.Addr
	port int
}

// String returns "host:port".
func (e endpoint) String() string {
	return net.JoinHostPort(e.host.String(), strconv.Itoa(e.port))
}

// endpointsOf builds the host x port matrix in host-major order.
func endpointsOf(hosts []netip.Addr, ports []int) []endpoint {
	out := make([]endpoint, 0, len(hosts)*len(ports))
	for _, h := range hosts {
		for _, p := range ports {
			out = append(out, endpoint{host: h, port: p})
		}
	}
	return out
}

// sweep tries a TCP connect to every endpoint with at most s.concurrency
// dials in flight and returns the endpoints that accepted the connection.
// It stops early and returns ctx.Err() when ctx is cancelled.
func (s *Scanner) sweep(ctx context.Context, eps []endpoint) ([]endpoint, error) {
	g, gctx := errgroup.WithContext(ctx)
	g.SetLimit(s.concurrency)
	var (
		mu   sync.Mutex
		open []endpoint
	)
	for _, ep := range eps {
		if gctx.Err() != nil {
			// Do not queue more work once cancelled; Go would block on the
			// limit otherwise.
			break
		}
		g.Go(func() error {
			if err := gctx.Err(); err != nil {
				return err
			}
			if s.isOpen(gctx, ep.String()) {
				mu.Lock()
				open = append(open, ep)
				mu.Unlock()
			}
			return nil
		})
	}
	if err := g.Wait(); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return open, nil
}

// isOpen reports whether a TCP connection to addr succeeds within the
// configured timeout. The connection is closed immediately; identification
// happens later through the real protocol driver.
func (s *Scanner) isOpen(ctx context.Context, addr string) bool {
	conn, err := s.dial(ctx, addr)
	if err != nil {
		return false
	}
	_ = conn.Close()
	return true
}

// dial opens a TCP connection bounded by both ctx and the per-connection
// timeout.
func (s *Scanner) dial(ctx context.Context, addr string) (net.Conn, error) {
	d := net.Dialer{Timeout: s.timeout}
	return d.DialContext(ctx, "tcp", addr)
}
