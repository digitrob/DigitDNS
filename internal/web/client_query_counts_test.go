package web

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"digitdns/internal/aggregate"
	"digitdns/internal/database"
	"digitdns/internal/service"
)

func TestClientQueryCountsEndpointMapsTheSelectedRange(t *testing.T) {
	ws, h, tok, cleanup := authedServer(t)
	defer cleanup()

	client, err := ws.clients.ProvisionClient(service.CreateClientRequest{
		Name: "Ranged", IP: "203.0.113.55",
	})
	if err != nil {
		t.Fatalf("ProvisionClient: %v", err)
	}

	now := time.Now().UTC()
	agg, err := aggregate.Open(filepath.Join(t.TempDir(), "stats.db"), aggregate.Config{
		FlushInterval: time.Hour,
		CacheTTL:      -1,
		Now:           func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("aggregate.Open: %v", err)
	}
	defer agg.Close()
	ws.stats.SetAggregator(agg)

	for _, domain := range []string{"one.example.", "two.example."} {
		agg.RecordTotal(now)
		agg.RecordDetail(database.QueryLogItem{
			Timestamp: now, ClientIP: "203.0.113.55", AccountName: "Ranged",
			Protocol: "UDP", Domain: domain, Action: "DIRECT",
			QType: 1, Rcode: 0, Upstream: "1.1.1.1:53", LatencyMs: 4,
		})
	}

	req := httptest.NewRequest(http.MethodGet, "/api/clients/query_counts?range=24h", nil)
	req.Header.Set("Authorization", "Bearer "+tok)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("query_counts = %d — %s", w.Code, w.Body.String())
	}
	var body struct {
		Counts      map[string]uint64 `json:"counts"`
		Approximate bool              `json:"approximate"`
		Unavailable bool              `json:"unavailable"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if body.Unavailable {
		t.Fatal("unavailable = true, want false")
	}
	if body.Approximate {
		t.Fatal("approximate = true, want exact for a short leaderboard")
	}
	if body.Counts[client.ID] != 2 {
		t.Fatalf("count for %s = %d, want 2", client.ID, body.Counts[client.ID])
	}
}

func TestClientQueryCountsEndpointRejectsAnUnknownRange(t *testing.T) {
	ws, h, tok, cleanup := authedServer(t)
	defer cleanup()

	agg, err := aggregate.Open(filepath.Join(t.TempDir(), "stats.db"), aggregate.Config{
		FlushInterval: time.Hour,
		CacheTTL:      -1,
	})
	if err != nil {
		t.Fatalf("aggregate.Open: %v", err)
	}
	defer agg.Close()
	ws.stats.SetAggregator(agg)

	req := httptest.NewRequest(http.MethodGet, "/api/clients/query_counts?range=2y", nil)
	req.Header.Set("Authorization", "Bearer "+tok)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("unknown range = %d, want 400 — %s", w.Code, w.Body.String())
	}
}
