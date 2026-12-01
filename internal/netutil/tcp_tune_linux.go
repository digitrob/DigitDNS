//go:build linux

package netutil

import (
	"net"
	"os"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

var (
	tcpTuneOnce sync.Once
	tcpRcvBuf   int
	tcpSndBuf   int
	tcpFastOpen bool
)

func loadTCPTune() {
	tcpTuneOnce.Do(func() {
		tcpRcvBuf = envInt("DIGITDNS_TCP_RCVBUF")
		tcpSndBuf = envInt("DIGITDNS_TCP_SNDBUF")
		value := strings.ToLower(strings.TrimSpace(os.Getenv("DIGITDNS_TCP_FASTOPEN")))
		tcpFastOpen = value == "1" || value == "true" || value == "yes"
	})
}

func envInt(key string) int {
	n, _ := strconv.Atoi(strings.TrimSpace(os.Getenv(key)))
	return n
}

// TuneTCP applies low-latency TCP settings to an established relay socket.
// QuickACK and not-sent-lowat are Linux-only; other platforms keep the
// cross-platform Nagle and keepalive settings.
func TuneTCP(conn net.Conn) {
	tc, ok := conn.(*net.TCPConn)
	if !ok {
		return
	}
	_ = tc.SetNoDelay(true)
	_ = tc.SetKeepAlive(true)
	_ = tc.SetKeepAlivePeriod(30 * time.Second)

	loadTCPTune()
	if tcpRcvBuf > 0 {
		_ = tc.SetReadBuffer(tcpRcvBuf)
	}
	if tcpSndBuf > 0 {
		_ = tc.SetWriteBuffer(tcpSndBuf)
	}
	raw, err := tc.SyscallConn()
	if err != nil {
		return
	}
	_ = raw.Control(func(fd uintptr) {
		_ = unix.SetsockoptInt(int(fd), unix.IPPROTO_TCP, unix.TCP_QUICKACK, 1)
		_ = unix.SetsockoptInt(int(fd), unix.IPPROTO_TCP, unix.TCP_NOTSENT_LOWAT, 16*1024)
	})
}

// DialControl prepares an outbound socket before connect. Fast Open is opt-in
// because some middleboxes mishandle it; socket buffers are opt-in so the
// default stays close to the kernel's autotuning.
func DialControl(network, address string, c syscall.RawConn) error {
	loadTCPTune()
	return c.Control(func(fd uintptr) {
		if tcpFastOpen {
			_ = unix.SetsockoptInt(int(fd), unix.IPPROTO_TCP, unix.TCP_FASTOPEN_CONNECT, 1)
		}
		if tcpRcvBuf > 0 {
			_ = unix.SetsockoptInt(int(fd), unix.SOL_SOCKET, unix.SO_RCVBUF, tcpRcvBuf)
		}
		if tcpSndBuf > 0 {
			_ = unix.SetsockoptInt(int(fd), unix.SOL_SOCKET, unix.SO_SNDBUF, tcpSndBuf)
		}
	})
}
