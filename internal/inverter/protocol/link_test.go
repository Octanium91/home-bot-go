package protocol

import (
	"context"
	"io"
	"net"
	"testing"
	"time"
)

// startEchoServer starts a loopback TCP server that echoes every byte it
// receives, one byte per request, until the client disconnects.
func startEchoServer(t *testing.T) net.Listener {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer conn.Close()
				var b [1]byte
				for {
					if _, err := io.ReadFull(conn, b[:]); err != nil {
						return
					}
					if _, err := conn.Write(b[:]); err != nil {
						return
					}
				}
			}()
		}
	}()
	return ln
}

// echoOnce writes one byte and reads it back; it is the fn passed to
// link.exchange in the tests below.
func echoOnce(conn net.Conn, v byte) error {
	if _, err := conn.Write([]byte{v}); err != nil {
		return err
	}
	var b [1]byte
	if _, err := io.ReadFull(conn, b[:]); err != nil {
		return err
	}
	return nil
}

// TestExchangeContextDoneAfterSuccessfulRead loses the cancellation race on
// purpose: the context becomes done after fn's last successful read and
// before exchange gets to stop the AfterFunc hook. The completed exchange
// must still succeed, and the deadline hook must not fire later on the kept
// connection and time out the next, healthy exchange.
func TestExchangeContextDoneAfterSuccessfulRead(t *testing.T) {
	ln := startEchoServer(t)
	l := newLink(ln.Addr().String(), 5*time.Second, "test")
	defer l.Close()

	for i := 0; i < 200; i++ {
		ctx, cancel := context.WithCancel(context.Background())
		err := l.exchange(ctx, func(conn net.Conn) error {
			if err := echoOnce(conn, byte(i)); err != nil {
				return err
			}
			// The data is in; now the context is done before fn returns.
			cancel()
			return nil
		})
		if err != nil {
			t.Fatalf("iteration %d: completed exchange failed: %v", i, err)
		}
		if l.conn == nil {
			t.Fatalf("iteration %d: connection dropped after a successful exchange", i)
		}

		// A follow-up exchange with a live context must see a usable socket.
		err = l.exchange(context.Background(), func(conn net.Conn) error {
			return echoOnce(conn, byte(i))
		})
		if err != nil {
			t.Fatalf("iteration %d: exchange after lost cancellation race: %v", i, err)
		}
	}
}

// TestExchangeCancelledContextIsRejected keeps the existing contract: a
// context that is already done is rejected before any I/O.
func TestExchangeCancelledContextIsRejected(t *testing.T) {
	ln := startEchoServer(t)
	l := newLink(ln.Addr().String(), time.Second, "test")
	defer l.Close()

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	called := false
	err := l.exchange(ctx, func(net.Conn) error { called = true; return nil })
	if err != context.Canceled {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
	if called {
		t.Fatal("fn ran with a cancelled context")
	}
}
