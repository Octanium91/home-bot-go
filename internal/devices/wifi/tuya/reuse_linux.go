package tuya

import (
	"runtime"
	"strings"
	"syscall"
)

// soReusePort is SO_REUSEPORT of Linux, which package syscall lacks: 15 but
// on MIPS, where it is 0x200.
func soReusePort() int {
	if strings.HasPrefix(runtime.GOARCH, "mips") {
		return 0x200
	}
	return 15
}

// reuseControl shares the address and the port of a listening socket.
func reuseControl(_, _ string, c syscall.RawConn) error {
	return c.Control(func(fd uintptr) {
		_ = syscall.SetsockoptInt(int(fd), syscall.SOL_SOCKET, syscall.SO_REUSEADDR, 1)
		_ = syscall.SetsockoptInt(int(fd), syscall.SOL_SOCKET, soReusePort(), 1)
	})
}
