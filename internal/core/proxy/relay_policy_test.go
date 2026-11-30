package proxy

import (
	"context"
	"crypto/tls"
	"net"
	"testing"

	"digitdns/internal/database"
)

type blockingRelayPolicy struct{}

func (blockingRelayPolicy) Enabled() bool { return true }
func (blockingRelayPolicy) ForClient(net.IP) (RelayHostPolicy, bool) {
	return blockingHostPolicy{}, true
}

type blockingHostPolicy struct{}

func (blockingHostPolicy) HubID() string           { return "test" }
func (blockingHostPolicy) AllowsHost(string) bool  { return false }
func (blockingHostPolicy) AddBytes(uint64, uint64) {}

func TestRelayClientRefusesHostOutsideHubCatalogue(t *testing.T) {
	s := NewServer(database.SNIProxySettings{}, "127.0.0.1", "", nil)
	s.SetRelayPolicy(blockingRelayPolicy{}, nil)

	hello := clientHello(t, &tls.Config{ServerName: "not-approved.example", MinVersion: tls.VersionTLS12})
	client, server := net.Pipe()
	defer client.Close()
	go func() {
		_, _ = client.Write(hello)
		_ = client.Close()
	}()

	s.handleConnection(context.Background(), server, true, 443)

	if got := s.refusedRelayHost.Load(); got != 1 {
		t.Fatalf("refusedRelayHost = %d, want 1: a hub relay client must not reach an unapproved host", got)
	}
}

type allowingRelayPolicy struct{}

func (allowingRelayPolicy) Enabled() bool { return true }
func (allowingRelayPolicy) ForClient(net.IP) (RelayHostPolicy, bool) {
	return nil, false
}

func TestNonRelayClientKeepsLocalPath(t *testing.T) {
	// A local client is not in the hub list, so the relay host check must not
	// apply to it. With no access provider and no meter, the connection proceeds
	// to the guard; a malformed numeric host is a convenient terminal decision.
	s := NewServer(database.SNIProxySettings{}, "127.0.0.1", "", nil)
	s.SetRelayPolicy(allowingRelayPolicy{}, nil)

	hello := clientHello(t, &tls.Config{ServerName: "2130706433", MinVersion: tls.VersionTLS12})
	client, server := net.Pipe()
	defer client.Close()
	go func() {
		_, _ = client.Write(hello)
		_ = client.Close()
	}()

	s.handleConnection(context.Background(), server, true, 443)

	if got := s.refusedRelayHost.Load(); got != 0 {
		t.Fatalf("refusedRelayHost = %d, want 0: local clients are not governed by the hub host list", got)
	}
}

func TestLocalProxiedPolicySeparatesCardTraffic(t *testing.T) {
	s := NewServer(database.SNIProxySettings{}, "127.0.0.1", "", nil)
	s.SetRelayPolicy(nil, func(host string) bool {
		return host == "game.example"
	})
	if !s.IsLocalProxied("game.example") {
		t.Fatal("a local Proxy-routed host must count as proxied")
	}
	if s.IsLocalProxied("direct.example") {
		t.Fatal("a direct host must not count as proxied")
	}
}

func TestRelayCounterSubsetsAreIndependent(t *testing.T) {
	s := NewServer(database.SNIProxySettings{}, "127.0.0.1", "", nil)

	// A hub relay client that is not locally proxied must count only in the
	// relay-client subset.
	release := s.beginRelay(true, false)
	if active, total := s.GetRelayClientStats(); active != 1 || total != 1 {
		t.Fatalf("relay-client stats = %d/%d, want 1/1", active, total)
	}
	if active, total := s.GetProxiedStats(); active != 0 || total != 0 {
		t.Fatalf("proxied stats = %d/%d, want 0/0", active, total)
	}
	if active, total, _, _ := s.GetStats(); active != 1 || total != 1 {
		t.Fatalf("all-relay stats = %d/%d, want 1/1", active, total)
	}
	release()
	if active, total := s.GetRelayClientStats(); active != 0 || total != 1 {
		t.Fatalf("after release relay-client stats = %d/%d, want 0/1", active, total)
	}

	// A local proxied connection must not leak into the relay-client subset.
	release = s.beginRelay(false, true)
	if active, total := s.GetProxiedStats(); active != 1 || total != 1 {
		t.Fatalf("proxied stats = %d/%d, want 1/1", active, total)
	}
	if active, total := s.GetRelayClientStats(); active != 0 || total != 1 {
		t.Fatalf("relay-client stats = %d/%d, want 0/1", active, total)
	}
	release()
}

func TestDualRoleClientCanUseLocalProxiedHost(t *testing.T) {
	// A client that is both a hub relay client and a local client keeps access
	// to this instance's own proxied hosts. The hub host list stays authoritative
	// for hub-only clients, but coexistence must not break local domains.
	s := NewServer(database.SNIProxySettings{}, "127.0.0.1", "", nil)
	s.SetRelayPolicy(blockingRelayPolicy{}, func(host string) bool {
		return host == "2130706433"
	})

	hello := clientHello(t, &tls.Config{ServerName: "2130706433", MinVersion: tls.VersionTLS12})
	client, server := net.Pipe()
	defer client.Close()
	go func() {
		_, _ = client.Write(hello)
		_ = client.Close()
	}()

	s.handleConnection(context.Background(), server, true, 443)

	if got := s.refusedRelayHost.Load(); got != 0 {
		t.Fatalf("refusedRelayHost = %d, want 0: a dual-role client keeps local proxied hosts", got)
	}
}

func TestCardGuardStatsExcludeSelfAndFlood(t *testing.T) {
	s := NewServer(database.SNIProxySettings{}, "127.0.0.1", "", nil)
	s.refused.Add(20)
	s.refusedBlocked.Add(3)
	s.refusedResolve.Add(5)
	s.refusedSelf.Add(5)
	s.refusedFlood.Add(7)
	s.unreadable.Add(10)
	s.knownUnreadable.Add(2)

	refused, unreadable := s.GetCardGuardStats()
	if refused != 8 {
		t.Fatalf("card refused = %d, want 8 (blocked 3 + resolve 5; self and flood excluded)", refused)
	}
	if unreadable != 2 {
		t.Fatalf("card unreadable = %d, want 2 (known clients only)", unreadable)
	}
}
