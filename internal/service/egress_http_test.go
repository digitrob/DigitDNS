package service

import (
	"bufio"
	"context"
	"encoding/base64"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"

	"digitdns/internal/database"
)

func TestHTTPProxyAddressParsing(t *testing.T) {
	cases := []struct {
		in       string
		addr     string
		useTLS   bool
		server   string
		wantFail bool
	}{
		{"proxy.example:8080", "proxy.example:8080", false, "proxy.example", false},
		{"http://proxy.example:8080", "proxy.example:8080", false, "proxy.example", false},
		{"https://proxy.example:8443", "proxy.example:8443", true, "proxy.example", false},
		{"[2001:db8::1]:8080", "[2001:db8::1]:8080", false, "2001:db8::1", false},
		{"", "", false, "", true},
		{"proxy.example", "", false, "", true},
		{"http://proxy.example:0", "", false, "", true},
	}
	for _, tc := range cases {
		got, err := parseHTTPProxyAddress(tc.in)
		if tc.wantFail {
			if err == nil {
				t.Errorf("%q parsed unexpectedly: %+v", tc.in, got)
			}
			continue
		}
		if err != nil {
			t.Errorf("%q: %v", tc.in, err)
			continue
		}
		if got.addr != tc.addr || got.useTLS != tc.useTLS || got.serverName != tc.server {
			t.Errorf("%q = %+v, want addr=%s tls=%v server=%s", tc.in, got, tc.addr, tc.useTLS, tc.server)
		}
	}
}

func TestHTTPConnectCarriesTunnelAndAuth(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	requests := make(chan string, 1)
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		req, err := http.ReadRequest(bufio.NewReader(conn))
		if err != nil {
			requests <- "bad request: " + err.Error()
			return
		}
		requests <- req.Method + " " + req.Host + " " + req.Header.Get("Proxy-Authorization")
		_, _ = conn.Write([]byte("HTTP/1.1 200 Connection established\r\n\r\n"))
		buf := make([]byte, 5)
		if _, err := io.ReadFull(conn, buf); err != nil {
			return
		}
		_, _ = conn.Write(buf)
	}()

	cfg := egressConfig{
		Kind:     database.EgressKindHTTPConnect,
		Address:  ln.Addr().String(),
		Username: "alice",
		Password: "hunter2",
	}
	conn, err := dialHTTPConnect(context.Background(), cfg, "example.com", nil, 443)
	if err != nil {
		t.Fatalf("dialHTTPConnect: %v", err)
	}
	defer conn.Close()
	if _, err := io.WriteString(conn, "hello"); err != nil {
		t.Fatalf("write through tunnel: %v", err)
	}
	buf := make([]byte, 5)
	if _, err := io.ReadFull(conn, buf); err != nil {
		t.Fatalf("read through tunnel: %v", err)
	}
	if string(buf) != "hello" {
		t.Fatalf("echo = %q, want hello", buf)
	}

	select {
	case got := <-requests:
		wantAuth := "Basic " + base64.StdEncoding.EncodeToString([]byte("alice:hunter2"))
		if !strings.Contains(got, "CONNECT example.com:443") || !strings.Contains(got, wantAuth) {
			t.Fatalf("proxy request = %q", got)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("proxy did not receive the CONNECT request")
	}
}

func TestHTTPConnectLocalResolveSendsVettedAddress(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	requests := make(chan string, 1)
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		req, err := http.ReadRequest(bufio.NewReader(conn))
		if err != nil {
			requests <- "bad request: " + err.Error()
			return
		}
		requests <- req.Host
		_, _ = conn.Write([]byte("HTTP/1.1 200 Connection established\r\n\r\n"))
		// Keep the tunnel open until the client closes.
		_, _ = io.Copy(io.Discard, conn)
	}()

	cfg := egressConfig{
		Kind:    database.EgressKindHTTPConnect,
		Address: ln.Addr().String(),
		Resolve: "local",
	}
	conn, err := dialHTTPConnect(context.Background(), cfg, "example.com", []net.IP{net.ParseIP("203.0.113.5")}, 8443)
	if err != nil {
		t.Fatalf("dialHTTPConnect: %v", err)
	}
	defer conn.Close()

	select {
	case got := <-requests:
		if got != "203.0.113.5:8443" {
			t.Fatalf("CONNECT host = %q, want 203.0.113.5:8443", got)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("proxy did not receive the CONNECT request")
	}
}

func TestHTTPConnectRefusesNon2xx(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		_, _ = http.ReadRequest(bufio.NewReader(conn))
		_, _ = fmt.Fprint(conn, "HTTP/1.1 407 Proxy Authentication Required\r\nContent-Length: 0\r\n\r\n")
	}()

	cfg := egressConfig{Kind: database.EgressKindHTTPConnect, Address: ln.Addr().String()}
	conn, err := dialHTTPConnect(context.Background(), cfg, "example.com", nil, 443)
	if err == nil {
		conn.Close()
		t.Fatal("dialHTTPConnect accepted a 407 response")
	}
	if !strings.Contains(err.Error(), "407") {
		t.Fatalf("error = %v, want the 407 status", err)
	}
}
