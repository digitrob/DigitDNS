package service

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"digitdns/internal/agent"
	"digitdns/internal/core/proxy"
	"digitdns/internal/database"
)

func TestRelayModeHubTestUsesConditionalCatalogueAndKeepsError(t *testing.T) {
	fail := false
	var sawETag string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/agent/catalogue" {
			t.Errorf("test requested %s, want /agent/catalogue", r.URL.Path)
		}
		sawETag = r.Header.Get("If-None-Match")
		if fail {
			http.Error(w, "temporary failure", http.StatusInternalServerError)
			return
		}
		w.Header().Set("ETag", `"catalogue-7"`)
		w.WriteHeader(http.StatusNotModified)
	}))
	defer srv.Close()

	m := &RelayModeManager{
		hubs: map[string]*relayHub{
			"hub-1": {settings: database.RelayHubSettings{
				ID: "hub-1", Enabled: true, HubURL: srv.URL,
				AgentKey: "id01:secret", CatalogueETag: `"catalogue-7"`,
			}},
		},
		order: []string{"hub-1"},
	}

	latency, err := m.TestHub(context.Background(), "hub-1")
	if err != nil {
		t.Fatalf("conditional test = %v, want success", err)
	}
	if latency <= 0 {
		t.Fatalf("latency = %v, want a measured RTT", latency)
	}
	if sawETag != `"catalogue-7"` {
		t.Fatalf("If-None-Match = %q, want the stored catalogue revision", sawETag)
	}
	if got := m.Statuses()[0]; got.LastTestError != "" || got.LastTestMs <= 0 {
		t.Fatalf("status after success = %+v, want no error and a retained latency", got)
	}

	fail = true
	if _, err := m.TestHub(context.Background(), "hub-1"); err == nil {
		t.Fatal("failed test = nil, want the catalogue error")
	}
	got := m.Statuses()[0]
	if got.LastTestError == "" {
		t.Fatal("failed test did not record last_test_error")
	}
	if got.LastTestMs <= 0 {
		t.Fatal("failed test discarded the last successful latency")
	}
}

func policyForHubClients(t *testing.T, clients ...[]string) *multiRelayPolicy {
	t.Helper()
	m := &RelayModeManager{globalEnabled: true, hubs: map[string]*relayHub{}}
	for i, list := range clients {
		id := "hub-" + string(rune('a'+i))
		m.order = append(m.order, id)
		m.hubs[id] = &relayHub{settings: database.RelayHubSettings{
			Enabled: true,
			Hosts:   []string{"example.com"},
			Clients: append([]string(nil), list...),
		}}
	}
	m.rebuildPolicyLocked()
	return m.policy
}

func TestMultiRelayPolicyAnyClient(t *testing.T) {
	policy := policyForHubClients(t, []string{"any"})
	hub, ok := policy.ForClient(net.ParseIP("203.0.113.9"))
	if !ok || hub.HubID() != "hub-a" {
		t.Fatalf("allow-all client was not attributed to the default hub: hub=%v ok=%v", hub, ok)
	}
}

func TestMultiRelayPolicyExplicitClientWinsOverAny(t *testing.T) {
	policy := policyForHubClients(t, []string{"192.0.2.10"}, []string{"any"})
	hub, ok := policy.ForClient(net.ParseIP("192.0.2.10"))
	if !ok || hub.HubID() != "hub-a" {
		t.Fatalf("explicit client lost to the any hub: hub=%v ok=%v", hub, ok)
	}
	hub, ok = policy.ForClient(net.ParseIP("203.0.113.9"))
	if !ok || hub.HubID() != "hub-b" {
		t.Fatalf("unmatched client did not use the any hub: hub=%v ok=%v", hub, ok)
	}
}

func TestMultiRelayPolicyAmbiguousAnyRefused(t *testing.T) {
	policy := policyForHubClients(t, []string{"any"}, []string{"any"})
	if hub, ok := policy.ForClient(net.ParseIP("203.0.113.9")); ok {
		t.Fatalf("ambiguous any hubs must be refused, got %s", hub.HubID())
	}
}

func TestCatalogueDomainCount(t *testing.T) {
	got := CatalogueDomainCount([]string{
		"example.com", "*.example.com", "EXAMPLE.COM.", "wild.example.net",
		"*.wild.example.net", "*.only.example.org", "", "  ",
	})
	if got != 3 {
		t.Fatalf("unique catalogue domains = %d, want 3", got)
	}
}

func TestRelayModeManagerSyncsAndHeartbeats(t *testing.T) {
	hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/agent/catalogue":
			if r.URL.Query().Get("wait") != "" {
				time.Sleep(40 * time.Millisecond)
			}
			w.Header().Set("ETag", `"v1"`)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"country":      "DE",
				"hosts":        []string{"example.com"},
				"clients":      []string{"127.0.0.1"},
				"ipv6_enabled": false,
			})
		case "/agent/heartbeat":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"ipv6_enabled":    false,
				"config_revision": `"v1"`,
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer hub.Close()

	db := egressTestDB(t)
	settings := database.RelayModeSettings{
		Enabled:  true,
		HubURL:   hub.URL,
		AgentKey: "agt_uk:secret",
		AgentID:  "agt_uk",
	}
	if err := db.SetSetting("relay_mode", settings); err != nil {
		t.Fatal(err)
	}

	sni := proxy.NewServer(database.SNIProxySettings{}, "127.0.0.1", "", nil)
	manager := NewRelayModeManager(db, sni, 443, func() string { return "" }, nil)
	if err := manager.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	defer manager.Stop()

	deadline := time.Now().Add(3 * time.Second)
	for {
		view := manager.Status()
		if view.Online && view.Hosts == 1 && view.Domains == 1 && view.Clients == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("relay mode did not sync/heartbeat: %+v", view)
		}
		time.Sleep(10 * time.Millisecond)
	}

	manager.mu.Lock()
	policy := manager.policy
	manager.mu.Unlock()
	if policy == nil || !policy.AllowsHost("example.com") || !policy.AllowsClient(net.ParseIP("127.0.0.1")) {
		t.Fatal("the synced catalogue was not applied to the proxy policy")
	}

	latency, err := manager.Test(context.Background())
	if err != nil {
		t.Fatalf("relay mode test: %v", err)
	}
	if latency <= 0 {
		t.Fatalf("relay mode test latency = %v, want a measured duration", latency)
	}
	view := manager.Status()
	if view.LastTestMs <= 0 || view.LastTestAt.IsZero() {
		t.Fatalf("relay mode test was not retained for the card: %+v", view)
	}

	// A cancelled panel request must not leak into the catalogue fetch. The
	// server test used to surface as "context canceled" when the UI repainted.
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := manager.Test(cancelled); err != nil {
		t.Fatalf("relay mode test with cancelled caller context: %v", err)
	}
}

func TestRelayModeMirrorsHealthyLocalAgentsToLinkedHub(t *testing.T) {
	type heartbeat struct {
		key      string
		version  string
		publicIP string
		revision string
		mirrored bool
	}
	var (
		mu   sync.Mutex
		seen []heartbeat
	)
	remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/agent/heartbeat" {
			http.NotFound(w, r)
			return
		}
		var body struct {
			Version           string `json:"version"`
			PublicIP          string `json:"public_ip"`
			CatalogueRevision string `json:"catalogue_revision"`
			Mirrored          bool   `json:"mirrored"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		mu.Lock()
		seen = append(seen, heartbeat{
			key: r.Header.Get("X-Agent-Key"), version: body.Version,
			publicIP: body.PublicIP, revision: body.CatalogueRevision,
			mirrored: body.Mirrored,
		})
		mu.Unlock()
		_ = json.NewEncoder(w).Encode(map[string]any{"config_revision": `"v1"`})
	}))
	defer remote.Close()

	db := egressTestDB(t)
	live, key, err := db.CreateAgent("DE", "Germany")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.TouchAgent(live.ID, "v5.14.1-stable", "77.90.63.9", "", 443, 12, 34, `"v-local"`); err != nil {
		t.Fatal(err)
	}
	// An agent that never checked in must not be reported as alive elsewhere.
	if _, _, err := db.CreateAgent("FR", "Never seen"); err != nil {
		t.Fatal(err)
	}
	// A heartbeat already forwarded by another hub must stop here, otherwise an
	// outage would ping-pong between linked hubs and never look offline.
	forwarded, _, err := db.CreateAgent("IT", "Forwarded")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.TouchAgent(forwarded.ID, "v5.14.2-stable", "198.51.100.4", "", 443, 1, 1, "", true); err != nil {
		t.Fatal(err)
	}

	manager := NewRelayModeManager(db, nil, 443, func() string { return "" }, nil)
	manager.mirrorAgentHeartbeats(context.Background(), agent.NewHub(remote.URL))

	mu.Lock()
	defer mu.Unlock()
	if len(seen) != 1 {
		t.Fatalf("mirrored %d heartbeats, want 1: %+v", len(seen), seen)
	}
	if seen[0].key != key {
		t.Fatalf("mirrored key = %q, want %q", seen[0].key, key)
	}
	if seen[0].version != "v5.14.1-stable" {
		t.Fatalf("mirrored version = %q", seen[0].version)
	}
	if seen[0].publicIP != "77.90.63.9" {
		t.Fatalf("mirrored public IP = %q, want the agent's own address", seen[0].publicIP)
	}
	if seen[0].revision != "" {
		t.Fatalf("mirrored catalogue revision = %q, want empty", seen[0].revision)
	}
	if !seen[0].mirrored {
		t.Fatal("mirrored heartbeat was not marked, so the remote would forward it again")
	}
}
