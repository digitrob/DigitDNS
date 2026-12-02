package web

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"digitdns/internal/service"
)

func TestClientAssignIPEndpointAppendsAndMoves(t *testing.T) {
	ws, h, tok, cleanup := authedServer(t)
	defer cleanup()

	first, err := ws.clients.ProvisionClient(service.CreateClientRequest{Name: "First"})
	if err != nil {
		t.Fatalf("ProvisionClient first: %v", err)
	}
	second, err := ws.clients.ProvisionClient(service.CreateClientRequest{Name: "Second"})
	if err != nil {
		t.Fatalf("ProvisionClient second: %v", err)
	}

	assign := func(id string, move bool) *httptest.ResponseRecorder {
		t.Helper()
		body, _ := json.Marshal(map[string]any{"id": id, "ip": "203.0.113.77", "move": move})
		req := httptest.NewRequest(http.MethodPost, "/api/clients/assign_ip", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+tok)
		req.RemoteAddr = "203.0.113.7:5555"
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		return w
	}

	if w := assign(first.ID, false); w.Code != http.StatusOK {
		t.Fatalf("append = %d — %s", w.Code, w.Body.String())
	}
	if w := assign(second.ID, false); w.Code != http.StatusConflict {
		t.Fatalf("duplicate append = %d, want 409 — %s", w.Code, w.Body.String())
	}
	if w := assign(second.ID, true); w.Code != http.StatusOK {
		t.Fatalf("move = %d — %s", w.Code, w.Body.String())
	}

	firstAfter, err := ws.clients.GetClient(first.ID)
	if err != nil {
		t.Fatal(err)
	}
	secondAfter, err := ws.clients.GetClient(second.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(firstAfter.AllowedIPs) != 0 {
		t.Errorf("old owner kept %v", firstAfter.AllowedIPs)
	}
	if len(secondAfter.AllowedIPs) != 1 || secondAfter.AllowedIPs[0] != "203.0.113.77" {
		t.Errorf("new owner has %v", secondAfter.AllowedIPs)
	}
}
