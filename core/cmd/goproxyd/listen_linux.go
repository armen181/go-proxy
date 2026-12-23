package main

import (
	"context"
	"net"
	"syscall"
	"time"
)

// adminUserTimeout is how long data to a client of the admin port may stay
// without an answer. A phone that left the Wi-Fi says no goodbye; the system
// keeps its event stream for a quarter of an hour otherwise, and there is a
// limited number of them.
var adminUserTimeout = 90 * time.Second

const tcpUserTimeout = 0x12 // TCP_USER_TIMEOUT, not in package syscall

// listenAdmin opens the admin port. Accepted connections inherit the limit.
func listenAdmin(addr string) (net.Listener, error) {
	lc := net.ListenConfig{Control: func(_, _ string, c syscall.RawConn) error {
		return c.Control(func(fd uintptr) {
			// Best effort: without it a dead client is only found later.
			_ = syscall.SetsockoptInt(int(fd), syscall.IPPROTO_TCP, tcpUserTimeout, int(adminUserTimeout.Milliseconds()))
		})
	}}
	lc.SetMultipathTCP(false) // Go's default; its connections do not inherit the limit
	return lc.Listen(context.Background(), "tcp", addr)
}
