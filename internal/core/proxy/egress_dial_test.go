package proxy

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"testing"
	"time"

	"digitdns/internal/database"
)

type fakeEgressDialer struct {
	called bool
	conn   net.Conn
	err    error
}

func (f *fakeEgressDialer) Dial(context.Context, string, string, []netip.Addr, int) (net.Conn, error) {
	f.called = true
	return f.conn, f.err
}

func TestDialTargetFailClosedEgressRefuses(t *testing.T) {
	s := NewServer(database.SNIProxySettings{}, "127.0.0.1", "", nil)
	dialer := &fakeEgressDialer{}
	s.SetRelayTarget(func(string, string) RelayDialTarget {
		return RelayDialTarget{
			Kind: "egress", EgressID: "e1", EgressName: "NL",
			FailClosed: true, Healthy: false,
		}
	}, dialer)

	_, _, err := s.dialTarget(context.Background(), "example.com", []netip.Addr{netip.MustParseAddr("203.0.113.10")}, 443, "198.51.100.7")
	if err == nil {
		t.Fatal("a fail-closed offline egress must refuse the relay")
	}
	if dialer.called {
		t.Fatal("the egress dialer must not be called when the egress is known offline")
	}
}

func TestDialTargetHealthyEgressIsUsed(t *testing.T) {
	s := NewServer(database.SNIProxySettings{}, "127.0.0.1", "", nil)
	server, client := net.Pipe()
	defer server.Close()
	dialer := &fakeEgressDialer{conn: client}
	s.SetRelayTarget(func(string, string) RelayDialTarget {
		return RelayDialTarget{
			Kind: "egress", EgressID: "e1", EgressName: "NL",
			FailClosed: true, Healthy: true,
		}
	}, dialer)

	conn, viaEgress, err := s.dialTarget(context.Background(), "example.com", []netip.Addr{netip.MustParseAddr("203.0.113.10")}, 443, "198.51.100.7")
	if err != nil {
		t.Fatalf("dialTarget: %v", err)
	}
	_ = conn.Close()
	if !dialer.called {
		t.Fatal("a healthy egress must carry the dial")
	}
	if !viaEgress {
		t.Fatal("a dial through an egress must be reported as such")
	}
}

func TestDialTargetFailOpenEgressFallsBack(t *testing.T) {
	// A local listener stands in for the direct path. The egress dial fails, so
	// a fail-open target must reach the listener instead of refusing.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	accepted := make(chan struct{})
	go func() {
		conn, err := ln.Accept()
		if err == nil {
			_ = conn.Close()
			close(accepted)
		}
	}()
	addr := ln.Addr().(*net.TCPAddr)

	s := NewServer(database.SNIProxySettings{}, "127.0.0.1", "", nil)
	dialer := &fakeEgressDialer{err: errors.New("egress down")}
	s.SetRelayTarget(func(string, string) RelayDialTarget {
		return RelayDialTarget{
			Kind: "egress", EgressID: "e1", EgressName: "NL",
			FailClosed: false, Healthy: true,
		}
	}, dialer)

	ip, _ := netip.AddrFromSlice(addr.IP)
	conn, viaEgress, err := s.dialTarget(context.Background(), "example.com", []netip.Addr{ip}, addr.Port, "198.51.100.7")
	if err != nil {
		t.Fatalf("dialTarget fallback: %v", err)
	}
	_ = conn.Close()
	if viaEgress {
		t.Fatal("a fail-open fallback to the direct path must not be reported as an egress dial")
	}
	select {
	case <-accepted:
	case <-time.After(2 * time.Second):
		t.Fatal("the fail-open fallback did not dial the direct path")
	}
}

// writeRecorder is a net.Conn that only counts writes, so a test can tell one
// unfragmented handshake write from a long series of chunks.
type writeRecorder struct {
	writes int
	bytes  int
}

func (w *writeRecorder) Write(p []byte) (int, error) {
	w.writes++
	w.bytes += len(p)
	return len(p), nil
}
func (w *writeRecorder) Read([]byte) (int, error)    { return 0, errors.New("no reads") }
func (w *writeRecorder) Close() error                { return nil }
func (w *writeRecorder) LocalAddr() net.Addr         { return &net.TCPAddr{} }
func (w *writeRecorder) RemoteAddr() net.Addr        { return &net.TCPAddr{} }
func (w *writeRecorder) SetDeadline(time.Time) error { return nil }
func (w *writeRecorder) SetReadDeadline(time.Time) error {
	return nil
}
func (w *writeRecorder) SetWriteDeadline(time.Time) error { return nil }

// TestWriteHandshakeSkipsFragmentationOnEgress is the regression test for a
// SOCKS5 egress where CONNECT succeeded but the TLS handshake never completed:
// a 1.5 KiB ClientHello split into 64 chunks over ~300 ms was dropped, while the
// same record in one write was relayed immediately. Fragmentation buys nothing
// behind a proxy that terminates TCP, so an egress dial must not use it, while a
// direct TLS dial must keep the DPI-evasion behaviour.
func TestWriteHandshakeSkipsFragmentationOnEgress(t *testing.T) {
	settings := database.SNIProxySettings{
		EnableFragmentation: true,
		FragmentSize:        2,
		FragmentDelayMs:     0,
	}
	s := NewServer(settings, "127.0.0.1", "", nil)
	payload := make([]byte, 512)

	egress := &writeRecorder{}
	if err := s.writeHandshake(egress, payload, true, true); err != nil {
		t.Fatalf("egress handshake: %v", err)
	}
	if egress.writes != 1 || egress.bytes != len(payload) {
		t.Fatalf("egress handshake used %d writes / %d bytes, want one write of %d",
			egress.writes, egress.bytes, len(payload))
	}

	direct := &writeRecorder{}
	if err := s.writeHandshake(direct, payload, true, false); err != nil {
		t.Fatalf("direct handshake: %v", err)
	}
	if direct.writes < 2 {
		t.Fatalf("direct TLS handshake used %d writes, want fragmentation", direct.writes)
	}
	if direct.bytes != len(payload) {
		t.Fatalf("direct handshake wrote %d bytes, want %d", direct.bytes, len(payload))
	}

	plain := &writeRecorder{}
	if err := s.writeHandshake(plain, payload, false, false); err != nil {
		t.Fatalf("HTTP handshake: %v", err)
	}
	if plain.writes != 1 {
		t.Fatalf("HTTP handshake used %d writes, want one", plain.writes)
	}
}
