//go:build unix && !linux

package tuya

import "syscall"

// reuseControl shares the address of a listening socket.
func reuseControl(_, _ string, c syscall.RawConn) error {
	return c.Control(func(fd uintptr) {
		_ = syscall.SetsockoptInt(int(fd), syscall.SOL_SOCKET, syscall.SO_REUSEADDR, 1)
	})
}
