//go:build !unix && !windows

package tuya

import "syscall"

// reuseControl does nothing where sockets have no options to share.
func reuseControl(_, _ string, _ syscall.RawConn) error { return nil }
