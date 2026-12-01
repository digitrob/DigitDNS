package service

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"errors"
	"io"
	"math/big"
	"net"
	"testing"
	"time"
)

// fakeSOCKS5 accepts one connection, completes a no-auth SOCKS5 greeting and a
// CONNECT for any target, replies success, and then hands the tunnel to serve.
// It exists so the health probe can be tested against the two behaviours that
// matter: a tunnel that carries bytes and one that only pretends to.
func fakeSOCKS5(t *testing.T, serve func(net.Conn)) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })

	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer conn.Close()

		head := make([]byte, 2)
		if _, err := io.ReadFull(conn, head); err != nil {
			return
		}
		methods := make([]byte, int(head[1]))
		if _, err := io.ReadFull(conn, methods); err != nil {
			return
		}
		if _, err := conn.Write([]byte{0x05, 0x00}); err != nil {
			return
		}

		req := make([]byte, 4)
		if _, err := io.ReadFull(conn, req); err != nil {
			return
		}
		switch req[3] {
		case 0x01:
			_, _ = io.CopyN(io.Discard, conn, 4)
		case 0x04:
			_, _ = io.CopyN(io.Discard, conn, 16)
		case 0x03:
			l := make([]byte, 1)
			if _, err := io.ReadFull(conn, l); err != nil {
				return
			}
			_, _ = io.CopyN(io.Discard, conn, int64(l[0]))
		}
		_, _ = io.CopyN(io.Discard, conn, 2)

		// Success, bound address 0.0.0.0:0 — the usual reply shape.
		if _, err := conn.Write([]byte{0x05, 0x00, 0x00, 0x01, 0, 0, 0, 0, 0, 0}); err != nil {
			return
		}
		serve(conn)
	}()
	return ln.Addr().String()
}

// TestProbeSOCKS5FailsWhenTunnelCarriesNoData is the regression test for the
// egress that reported "online, 75 ms" while every relay through it timed out:
// the proxy answered CONNECT and then never spoke again. A probe that stops at
// the CONNECT reply cannot see that, so it must complete a TLS handshake.
func TestProbeSOCKS5FailsWhenTunnelCarriesNoData(t *testing.T) {
	addr := fakeSOCKS5(t, func(conn net.Conn) {
		_, _ = io.Copy(io.Discard, conn)
	})

	ctx, cancel := context.WithTimeout(context.Background(), 400*time.Millisecond)
	defer cancel()
	_, err := probeSOCKS5(ctx, egressConfig{Kind: "socks5", Address: addr, TestHost: "example.com"})
	if err == nil {
		t.Fatal("a tunnel that accepts CONNECT but carries no data must not probe healthy")
	}
}

func TestProbeSOCKS5PassesWhenTunnelCarriesTLS(t *testing.T) {
	cert := selfSignedCert(t)
	addr := fakeSOCKS5(t, func(conn net.Conn) {
		tc := tls.Server(conn, &tls.Config{Certificates: []tls.Certificate{cert}})
		_ = tc.Handshake()
		_ = tc.Close()
	})

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if _, err := probeSOCKS5(ctx, egressConfig{Kind: "socks5", Address: addr, TestHost: "example.com"}); err != nil {
		t.Fatalf("a tunnel that completes a TLS handshake must probe healthy: %v", err)
	}
}

func selfSignedCert(t *testing.T) tls.Certificate {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "probe.test"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}
}

func TestEgressHealthHysteresis(t *testing.T) {
	rt := &egressRuntime{}
	rt.health.Store("unknown")
	rt.lastError.Store("")

	// Unknown becomes online on the first good probe.
	rt.applyProbeResult(20*time.Millisecond, nil)
	if got := rt.health.Load(); got != "online" {
		t.Fatalf("health after first success = %v, want online", got)
	}

	// One failure is enough to stop advertising the path.
	rt.applyProbeResult(0, errors.New("down"))
	if got := rt.health.Load(); got != "offline" {
		t.Fatalf("health after failure = %v, want offline", got)
	}

	// One success after a failure is not enough to bring it back.
	rt.applyProbeResult(25*time.Millisecond, nil)
	if got := rt.health.Load(); got != "offline" {
		t.Fatalf("health after one recovery probe = %v, want offline", got)
	}

	// The second consecutive success restores it.
	rt.applyProbeResult(24*time.Millisecond, nil)
	if got := rt.health.Load(); got != "online" {
		t.Fatalf("health after two recovery probes = %v, want online", got)
	}
}
