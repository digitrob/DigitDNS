package web

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"digitdns/internal/database"
)

func TestRelayHubViewReportsUniqueCatalogueDomains(t *testing.T) {
	ws := newAgentWebServer(t)
	hubs := []database.RelayHubSettings{{
		ID: "hub-1", HubURL: "https://hub.example:8080",
		Hosts: []string{"example.com", "*.example.com", "*.other.example.net"},
	}}
	if err := ws.db.SetSetting("relay_hubs", hubs); err != nil {
		t.Fatalf("seed relay hubs: %v", err)
	}

	rec := doJSON(t, ws.handleRelayMode, http.MethodGet, "/api/relay-mode", "", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("relay mode list = %d %s", rec.Code, rec.Body.String())
	}
	var body struct {
		Hubs []struct {
			Hosts   int `json:"hosts"`
			Domains int `json:"domains"`
		} `json:"relay_hubs"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if len(body.Hubs) != 1 || body.Hubs[0].Hosts != 3 || body.Hubs[0].Domains != 2 {
		t.Fatalf("catalogue counts = %+v, want hosts=3 domains=2", body.Hubs)
	}
}

func TestRelayModeSaveMasksAgentKey(t *testing.T) {
	ws := newAgentWebServer(t)
	rec := doJSON(t, ws.handleRelayMode, http.MethodPost, "/api/relay-mode",
		`{"enabled":true,"hub_url":"https://hub.example:8080","agent_key":"agt_uk:secret"}`, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("save relay mode = %d %s", rec.Code, rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), "secret") {
		t.Fatalf("relay mode response leaked the agent key: %s", rec.Body.String())
	}
	var body struct {
		RelayMode struct {
			Enabled     bool   `json:"enabled"`
			HubURL      string `json:"hub_url"`
			AgentID     string `json:"agent_id"`
			AgentKeySet bool   `json:"agent_key_set"`
		} `json:"relay_mode"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if !body.RelayMode.Enabled || body.RelayMode.HubURL != "https://hub.example:8080" ||
		body.RelayMode.AgentID != "agt_uk" || !body.RelayMode.AgentKeySet {
		t.Fatalf("view = %+v", body.RelayMode)
	}

	var stored database.RelayModeSettings
	if err := ws.db.GetSetting("relay_mode", &stored); err != nil {
		t.Fatal(err)
	}
	if stored.AgentKey != "agt_uk:secret" {
		t.Fatal("the key was not persisted")
	}

	rec = doJSON(t, ws.handleRelayMode, http.MethodGet, "/api/relay-mode", "", nil)
	if rec.Code != http.StatusOK || strings.Contains(rec.Body.String(), "secret") {
		t.Fatalf("get relay mode = %d %s", rec.Code, rec.Body.String())
	}
}

func TestRelayModeValidation(t *testing.T) {
	ws := newAgentWebServer(t)
	for _, body := range []string{
		`{"enabled":true,"hub_url":"ftp://hub.example","agent_key":"agt:secret"}`,
		`{"enabled":true,"hub_url":"https://hub.example"}`,
		`{"enabled":true,"hub_url":"https://hub.example","agent_key":"not-a-key"}`,
	} {
		rec := doJSON(t, ws.handleRelayMode, http.MethodPost, "/api/relay-mode", body, nil)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("body %s = %d, want 400 (%s)", body, rec.Code, rec.Body.String())
		}
	}
}

// The copy button fetches the stored key on demand; the list response keeps
// masking it, so an operator can reuse the same relay on another hub without
// the key being present in every list payload.
func TestRelayHubKeyEndpointReturnsTheStoredKey(t *testing.T) {
	ws := newAgentWebServer(t)
	hubs := []database.RelayHubSettings{{
		ID: "hub-1", HubURL: "https://hub.example:8080", AgentKey: "agt_uk:secret",
	}}
	if err := ws.db.SetSetting("relay_hubs", hubs); err != nil {
		t.Fatalf("seed relay hubs: %v", err)
	}

	rec := doJSON(t, ws.handleRelayModeByID, http.MethodGet, "/api/relay-mode/hub-1/key", "", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("key endpoint = %d %s", rec.Code, rec.Body.String())
	}
	if got := rec.Header().Get("Cache-Control"); got != "no-store" {
		t.Fatalf("Cache-Control = %q, want no-store", got)
	}
	var body struct {
		AgentKey string `json:"agent_key"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if body.AgentKey != "agt_uk:secret" {
		t.Fatalf("agent_key = %q", body.AgentKey)
	}

	missing := doJSON(t, ws.handleRelayModeByID, http.MethodGet, "/api/relay-mode/nope/key", "", nil)
	if missing.Code != http.StatusNotFound {
		t.Fatalf("unknown hub = %d, want 404", missing.Code)
	}
}
