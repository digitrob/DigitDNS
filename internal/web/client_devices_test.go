package web

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"digitdns/internal/aggregate"
	"digitdns/internal/database"
	"digitdns/internal/service"
)

type clientDevicesResponse struct {
	Devices []struct {
		IP      string `json:"ip"`
		Name    string `json:"name"`
		Queries uint64 `json:"queries"`
	} `json:"devices"`
	Seen []struct {
		IP string `json:"ip"`
	} `json:"seen"`
	Tracking    string `json:"tracking"`
	Approximate bool   `json:"approximate"`
	Unavailable bool   `json:"unavailable"`
	Eligible    bool   `json:"eligible"`
	AccountOnly bool   `json:"proxied_traffic_account_only"`
}

func TestClientDevicesEndpointListsNamedDevicesWithRangeCounts(t *testing.T) {
	ws, h, tok, cleanup := authedServer(t)
	defer cleanup()

	client, err := ws.clients.ProvisionClient(service.CreateClientRequest{
		Name:           "Home LAN",
		IPs:            []string{"192.168.77.0/24"},
		DeviceTracking: service.DeviceTrackingManual,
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
	for i := 0; i < 3; i++ {
		agg.RecordTotal(now)
		agg.RecordDetail(database.QueryLogItem{
			Timestamp: now, ClientIP: "192.168.77.19", AccountName: "Home LAN",
			Protocol: "UDP", Domain: fmt.Sprintf("host%d.example.", i), Action: "DIRECT",
			QType: 1, Rcode: 0, Upstream: "1.1.1.1:53", LatencyMs: 4,
		})
	}

	rename := func(name string) {
		body := fmt.Sprintf(`{"id":%q,"ip":"192.168.77.19","name":%q}`, client.ID, name)
		req := httptest.NewRequest(http.MethodPost, "/api/clients/device_name", strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+tok)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			t.Fatalf("device_name = %d — %s", w.Code, w.Body.String())
		}
	}
	rename("MacBook")

	list := func() clientDevicesResponse {
		req := httptest.NewRequest(http.MethodGet,
			"/api/clients/devices?id="+client.ID+"&range=24h", nil)
		req.Header.Set("Authorization", "Bearer "+tok)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			t.Fatalf("devices = %d — %s", w.Code, w.Body.String())
		}
		var body clientDevicesResponse
		if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
			t.Fatalf("decode: %v", err)
		}
		return body
	}

	got := list()
	if !got.Eligible || got.Tracking != service.DeviceTrackingManual {
		t.Fatalf("eligible/tracking = %v/%q", got.Eligible, got.Tracking)
	}
	if !got.AccountOnly {
		t.Error("proxied_traffic_account_only = false, want true")
	}
	if len(got.Devices) != 1 {
		t.Fatalf("devices = %+v, want one named device", got.Devices)
	}
	if got.Devices[0].Name != "MacBook" || got.Devices[0].Queries != 3 {
		t.Errorf("device = %+v, want MacBook with 3 queries", got.Devices[0])
	}

	rename("")
	got = list()
	if len(got.Devices) != 0 {
		t.Errorf("devices after clear = %+v, want none in manual mode", got.Devices)
	}
	if len(got.Seen) != 1 || got.Seen[0].IP != "192.168.77.19" {
		t.Errorf("seen = %+v, want the observed address", got.Seen)
	}
}

func TestClientDevicesEndpointDiscoversUnnamedDevicesInAutoMode(t *testing.T) {
	ws, h, tok, cleanup := authedServer(t)
	defer cleanup()

	client, err := ws.clients.ProvisionClient(service.CreateClientRequest{
		Name: "Auto LAN", IPs: []string{"192.168.88.0/24"}, DeviceTracking: service.DeviceTrackingAuto,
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
	agg.RecordTotal(now)
	agg.RecordDetail(database.QueryLogItem{
		Timestamp: now, ClientIP: "192.168.88.31", AccountName: "Auto LAN",
		Protocol: "UDP", Domain: "console.example.", Action: "DIRECT",
		QType: 1, Rcode: 0, Upstream: "1.1.1.1:53", LatencyMs: 4,
	})

	req := httptest.NewRequest(http.MethodGet, "/api/clients/devices?id="+client.ID+"&range=24h", nil)
	req.Header.Set("Authorization", "Bearer "+tok)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("devices = %d — %s", w.Code, w.Body.String())
	}
	var body clientDevicesResponse
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(body.Devices) != 1 || body.Devices[0].IP != "192.168.88.31" || body.Devices[0].Name != "" {
		t.Fatalf("devices = %+v, want one unnamed discovered device", body.Devices)
	}
	if body.Devices[0].Queries != 1 {
		t.Errorf("queries = %d, want 1", body.Devices[0].Queries)
	}
}

func TestClientsAddIPAppendsACIDRRange(t *testing.T) {
	ws, h, tok, cleanup := authedServer(t)
	defer cleanup()

	client, err := ws.clients.ProvisionClient(service.CreateClientRequest{
		Name: "Mixed", IP: "203.0.113.77",
	})
	if err != nil {
		t.Fatalf("ProvisionClient: %v", err)
	}

	req := httptest.NewRequest(http.MethodPost, "/api/clients/add_ip",
		strings.NewReader(`{"id":"`+client.ID+`","ip":"192.168.99.0/24"}`))
	req.Header.Set("Authorization", "Bearer "+tok)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("add_ip = %d — %s", w.Code, w.Body.String())
	}

	got, err := ws.clients.GetClient(client.ID)
	if err != nil {
		t.Fatalf("GetClient: %v", err)
	}
	if len(got.AllowedIPs) != 2 {
		t.Fatalf("allowed addresses = %v, want the original host plus the CIDR", got.AllowedIPs)
	}
	if got.AllowedIPs[0] != "203.0.113.77" || got.AllowedIPs[1] != "192.168.99.0/24" {
		t.Errorf("allowed addresses = %v", got.AllowedIPs)
	}
}

func TestClientDevicesEndpointKeepsNamedDevicesOnTop(t *testing.T) {
	ws, h, tok, cleanup := authedServer(t)
	defer cleanup()

	client, err := ws.clients.ProvisionClient(service.CreateClientRequest{
		Name: "Named First", IPs: []string{"192.168.89.0/24"}, DeviceTracking: service.DeviceTrackingAuto,
	})
	if err != nil {
		t.Fatalf("ProvisionClient: %v", err)
	}
	if _, err := ws.clients.SetDeviceName(client.ID, "192.168.89.50", "Zeta"); err != nil {
		t.Fatalf("SetDeviceName: %v", err)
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
	for _, ip := range []string{"192.168.89.10", "192.168.89.20"} {
		agg.RecordTotal(now)
		agg.RecordDetail(database.QueryLogItem{
			Timestamp: now, ClientIP: ip, AccountName: "Named First",
			Protocol: "UDP", Domain: "host.example.", Action: "DIRECT",
			QType: 1, Rcode: 0, Upstream: "1.1.1.1:53", LatencyMs: 4,
		})
	}

	req := httptest.NewRequest(http.MethodGet, "/api/clients/devices?id="+client.ID+"&range=24h", nil)
	req.Header.Set("Authorization", "Bearer "+tok)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("devices = %d — %s", w.Code, w.Body.String())
	}
	var body struct {
		Devices []struct {
			IP   string `json:"ip"`
			Name string `json:"name"`
		} `json:"devices"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(body.Devices) != 3 {
		t.Fatalf("devices = %+v, want the named device plus two discovered", body.Devices)
	}
	if body.Devices[0].Name != "Zeta" || body.Devices[0].IP != "192.168.89.50" {
		t.Errorf("first device = %+v, want the named device on top", body.Devices[0])
	}
	if body.Devices[1].IP != "192.168.89.10" || body.Devices[2].IP != "192.168.89.20" {
		t.Errorf("unnamed devices = %+v, want sorted by address", body.Devices[1:])
	}
}
