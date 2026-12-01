//go:build !linux

package netutil

import (
	"net"
	"syscall"
	"time"
)

// TuneTCP applies the cross-platform relay socket settings. Linux adds
// QuickACK/not-sent-lowat in the platform-specific file.
func TuneTCP(conn net.Conn) {
	tc, ok := conn.(*net.TCPConn)
	if !ok {
		return
	}
	_ = tc.SetNoDelay(true)
	_ = tc.SetKeepAlive(true)
	_ = tc.SetKeepAlivePeriod(30 * time.Second)
}

// DialControl is a no-op outside Linux; it exists so every dialer can install
// the same Control hook without platform ifdefs at the call site.
func DialControl(network, address string, c syscall.RawConn) error {
	return nil
}
