package service

import (
	"bufio"
	"context"
	"crypto/tls"
	"encoding/base64"
	"fmt"
	"net"
	"net/textproto"
	"strconv"
	"strings"
	"time"

	"digitdns/internal/netutil"
)

// httpProxyAddr is a parsed HTTP/HTTPS CONNECT proxy endpoint. The scheme
// chooses whether the hub itself speaks TLS to the proxy; the CONNECT tunnel
// inside is always opaque.
type httpProxyAddr struct {
	addr       string
	serverName string
	useTLS     bool
}

func parseHTTPProxyAddress(raw string) (httpProxyAddr, error) {
	value := strings.TrimSpace(raw)
	if value == "" {
		return httpProxyAddr{}, fmt.Errorf("HTTP proxy address is empty")
	}
	lower := strings.ToLower(value)
	switch {
	case strings.HasPrefix(lower, "https://"):
		value = value[len("https://"):]
		lower = "https://"
	case strings.HasPrefix(lower, "http://"):
		value = value[len("http://"):]
		lower = "http://"
	default:
		lower = ""
	}
	host, port, err := net.SplitHostPort(value)
	if err != nil {
		return httpProxyAddr{}, fmt.Errorf("HTTP proxy address must be host:port, optionally prefixed with http:// or https://: %w", err)
	}
	host = strings.TrimSpace(host)
	if host == "" {
		return httpProxyAddr{}, fmt.Errorf("HTTP proxy host is empty")
	}
	n, err := strconv.Atoi(port)
	if err != nil || n < 1 || n > 65535 {
		return httpProxyAddr{}, fmt.Errorf("HTTP proxy port must be 1-65535")
	}
	return httpProxyAddr{
		addr:       net.JoinHostPort(host, port),
		serverName: host,
		useTLS:     lower == "https://",
	}, nil
}

// dialHTTPConnect opens an HTTP/HTTPS CONNECT tunnel. The destination is sent
// as a hostname by default so the proxy resolves it in its own country; local
// resolve mode sends the hub-vetted address instead.
func dialHTTPConnect(ctx context.Context, cfg egressConfig, host string, addrs []net.IP, port int) (net.Conn, error) {
	proxy, err := parseHTTPProxyAddress(cfg.Address)
	if err != nil {
		return nil, err
	}
	dialer := &net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second, Control: netutil.DialControl}
	conn, err := dialer.DialContext(ctx, "tcp", proxy.addr)
	if err != nil {
		return nil, fmt.Errorf("connect to HTTP proxy %s: %w", proxy.addr, err)
	}
	ok := false
	defer func() {
		if !ok {
			_ = conn.Close()
		}
	}()
	netutil.TuneTCP(conn)

	if deadline, has := ctx.Deadline(); has {
		_ = conn.SetDeadline(deadline)
	} else {
		_ = conn.SetDeadline(time.Now().Add(10 * time.Second))
	}

	if proxy.useTLS {
		tlsConn := tls.Client(conn, &tls.Config{
			ServerName: proxy.serverName,
			MinVersion: tls.VersionTLS12,
		})
		if err := tlsConn.HandshakeContext(ctx); err != nil {
			return nil, fmt.Errorf("TLS to HTTP proxy %s: %w", proxy.addr, err)
		}
		conn = tlsConn
	}

	targetHost := host
	if cfg.Resolve == "local" {
		if len(addrs) == 0 {
			return nil, fmt.Errorf("no vetted address for %s", host)
		}
		targetHost = addrs[0].String()
	}
	authority := net.JoinHostPort(targetHost, strconv.Itoa(port))

	var request strings.Builder
	fmt.Fprintf(&request, "CONNECT %s HTTP/1.1\r\n", authority)
	fmt.Fprintf(&request, "Host: %s\r\n", authority)
	if cfg.Username != "" || cfg.Password != "" {
		auth := base64.StdEncoding.EncodeToString([]byte(cfg.Username + ":" + cfg.Password))
		fmt.Fprintf(&request, "Proxy-Authorization: Basic %s\r\n", auth)
	}
	request.WriteString("User-Agent: DigitDNS\r\nProxy-Connection: Keep-Alive\r\n\r\n")
	if _, err := conn.Write([]byte(request.String())); err != nil {
		return nil, fmt.Errorf("HTTP CONNECT request: %w", err)
	}

	reader := bufio.NewReader(conn)
	tp := textproto.NewReader(reader)
	line, err := tp.ReadLine()
	if err != nil {
		return nil, fmt.Errorf("HTTP CONNECT response: %w", err)
	}
	parts := strings.SplitN(line, " ", 3)
	if len(parts) < 2 || !strings.HasPrefix(strings.ToUpper(parts[0]), "HTTP/") {
		return nil, fmt.Errorf("HTTP proxy returned %q", line)
	}
	code, err := strconv.Atoi(parts[1])
	if err != nil {
		return nil, fmt.Errorf("HTTP proxy status %q", line)
	}
	if code < 200 || code >= 300 {
		return nil, fmt.Errorf("HTTP CONNECT refused with status %d", code)
	}
	if _, err := tp.ReadMIMEHeader(); err != nil {
		return nil, fmt.Errorf("HTTP CONNECT headers: %w", err)
	}
	_ = conn.SetDeadline(time.Time{})
	ok = true
	return &httpTunnelConn{Conn: conn, reader: reader}, nil
}

// httpTunnelConn preserves bytes the header reader buffered after the blank
// line, and forwards CloseWrite so half-closing still reaches the proxy socket.
type httpTunnelConn struct {
	net.Conn
	reader *bufio.Reader
}

func (c *httpTunnelConn) Read(p []byte) (int, error) {
	return c.reader.Read(p)
}

func (c *httpTunnelConn) CloseWrite() error {
	if cw, ok := c.Conn.(interface{ CloseWrite() error }); ok {
		return cw.CloseWrite()
	}
	return nil
}

// probeHTTPConnect checks that the proxy carries data, not merely that it
// accepted CONNECT. A proxy can accept the request and then never connect
// upstream; a TLS handshake through the tunnel catches that.
func probeHTTPConnect(ctx context.Context, cfg egressConfig) (time.Duration, error) {
	start := time.Now()
	host := strings.TrimSpace(cfg.TestHost)
	if host == "" {
		host = "example.com"
	}
	port := 443
	if h, p, err := net.SplitHostPort(host); err == nil {
		host = h
		if parsed, err := strconv.Atoi(p); err == nil {
			port = parsed
		}
	}
	cfg.Resolve = "remote"
	conn, err := dialHTTPConnect(ctx, cfg, host, nil, port)
	if err != nil {
		return 0, err
	}
	defer conn.Close()

	if port == 443 {
		tlsConn := tls.Client(conn, &tls.Config{
			ServerName:         host,
			InsecureSkipVerify: true, //nolint:gosec // connectivity probe
			MinVersion:         tls.VersionTLS12,
		})
		if err := tlsConn.HandshakeContext(ctx); err != nil {
			return 0, fmt.Errorf("TLS handshake through HTTP egress: %w", err)
		}
	}
	return time.Since(start), nil
}
