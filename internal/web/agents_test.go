package web

import (
	"bytes"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"digitdns/internal/database"
)

// createAgent exercises the panel flow: one POST returns the record and the
// clear key once. The key is the credential the agent starts with.
func createAgent(t *testing.T, ws *WebServer, country, name string) (string, string) {
	t.Helper()
	rec := doJSON(t, ws.handleAgents, http.MethodPost, "/api/agents",
		`{"country":"`+country+`","name":"`+name+`"}`, nil)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create agent: %d %s", rec.Code, rec.Body.String())
	}
	var created struct {
		Key   string `json:"key"`
		Agent struct {
			ID string `json:"id"`
		} `json:"agent"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil {
		t.Fatalf("decode create: %v", err)
	}
	if created.Key == "" || created.Agent.ID == "" {
		t.Fatalf("create response missing key or id: %s", rec.Body.String())
	}
	return created.Agent.ID, created.Key
}

func TestAgentImportKey(t *testing.T) {
	ws := newAgentWebServer(t)
	const key = "sharedagent001:agk_sharedsecret"

	rec := doJSON(t, ws.handleAgents, http.MethodPost, "/api/agents",
		`{"country":"GB","name":"Norwich","agent_key":"`+key+`"}`, nil)
	if rec.Code != http.StatusCreated {
		t.Fatalf("import agent: %d %s", rec.Code, rec.Body.String())
	}
	var created struct {
		Key   string `json:"key"`
		Agent struct {
			ID      string `json:"id"`
			Country string `json:"country"`
		} `json:"agent"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil {
		t.Fatalf("decode import: %v", err)
	}
	if created.Key != key || created.Agent.ID != "sharedagent001" || created.Agent.Country != "GB" {
		t.Fatalf("import response = %+v", created)
	}

	// The same key works as agent auth on this hub too, so one box can relay for
	// both servers without rotating its credential.
	hb := doJSON(t, ws.handleAgentHeartbeat, http.MethodPost, "/agent/heartbeat",
		`{"version":"1.0.2","relay_port":443,"bytes_in":10,"bytes_out":20}`,
		map[string]string{agentKeyHeader: key})
	if hb.Code != http.StatusOK {
		t.Fatalf("heartbeat with imported key: %d %s", hb.Code, hb.Body.String())
	}

	// A second paste of the same key is harmless; a different secret for that id
	// is a conflict rather than a silent credential swap.
	again := doJSON(t, ws.handleAgents, http.MethodPost, "/api/agents",
		`{"country":"GB","name":"Norwich","agent_key":"`+key+`"}`, nil)
	if again.Code != http.StatusCreated {
		t.Fatalf("repeat import: %d %s", again.Code, again.Body.String())
	}
	conflict := doJSON(t, ws.handleAgents, http.MethodPost, "/api/agents",
		`{"country":"GB","name":"Other","agent_key":"sharedagent001:agk_other"}`, nil)
	if conflict.Code != http.StatusConflict {
		t.Fatalf("conflicting import = %d, want 409: %s", conflict.Code, conflict.Body.String())
	}

	bad := doJSON(t, ws.handleAgents, http.MethodPost, "/api/agents",
		`{"country":"GB","name":"Bad","agent_key":"not-a-key"}`, nil)
	if bad.Code != http.StatusBadRequest {
		t.Fatalf("malformed import = %d, want 400: %s", bad.Code, bad.Body.String())
	}
}

func TestAgentCreateHeartbeatCatalogueLoop(t *testing.T) {
	ws := newAgentWebServer(t)
	agentID, key := createAgent(t, ws, "DE", "DE-1")
	auth := map[string]string{agentKeyHeader: key}

	rec := doJSON(t, ws.handleAgentHeartbeat, http.MethodPost, "/agent/heartbeat",
		`{"version":"1.0.1","relay_port":443,"bytes_in":10,"bytes_out":20,"public_ipv6":"2001:db8::20"}`, auth)
	if rec.Code != http.StatusOK {
		t.Fatalf("heartbeat: %d %s", rec.Code, rec.Body.String())
	}
	var hb struct {
		IPv6Enabled bool `json:"ipv6_enabled"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &hb); err != nil {
		t.Fatalf("decode heartbeat reply: %v", err)
	}
	// The agent starts with the per-agent opt-in off, so the effective policy
	// is false even though it reported an address.
	if hb.IPv6Enabled {
		t.Fatal("heartbeat enabled IPv6 without the per-agent opt-in")
	}
	agent, err := ws.db.GetAgent(agentID)
	if err != nil {
		t.Fatal(err)
	}
	if agent.PublicIP != "203.0.113.9" || agent.PublicIPv6 != "2001:db8::20" || agent.LastSeen.IsZero() {
		t.Fatalf("heartbeat did not record address/liveness: %+v", agent)
	}

	rec = doJSON(t, ws.handleAgentCatalogue, http.MethodGet, "/agent/catalogue", "", auth)
	if rec.Code != http.StatusOK {
		t.Fatalf("catalogue: %d %s", rec.Code, rec.Body.String())
	}
	var cat agentCatalogue
	if err := json.Unmarshal(rec.Body.Bytes(), &cat); err != nil {
		t.Fatalf("decode catalogue: %v", err)
	}
	if cat.Country != "DE" || cat.AgentID != agentID {
		t.Fatalf("catalogue identifies the wrong agent: %+v", cat)
	}

	rec = doJSON(t, ws.handleAgentCatalogue, http.MethodGet, "/agent/catalogue", "", nil)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("catalogue without a key must be refused, got %d", rec.Code)
	}
}

// The hub's per-agent opt-in is necessary but not sufficient: the global Proxy
// IPv6 switch must also be on, and the agent is told the effective value so it
// can stop listening on IPv6.
func TestAgentIPv6EffectiveRequiresBothSwitches(t *testing.T) {
	ws := newAgentWebServer(t)
	agentID, key := createAgent(t, ws, "DE", "DE-1")
	auth := map[string]string{agentKeyHeader: key}
	if err := ws.db.UpdateAgentDetails(agentID, "DE-1", "DE", "203.0.113.9", "2001:db8::30", true); err != nil {
		t.Fatal(err)
	}

	heartbeatPolicy := func() bool {
		rec := doJSON(t, ws.handleAgentHeartbeat, http.MethodPost, "/agent/heartbeat",
			`{"version":"1.0.0","relay_port":443,"bytes_in":0,"bytes_out":0}`, auth)
		if rec.Code != http.StatusOK {
			t.Fatalf("heartbeat: %d %s", rec.Code, rec.Body.String())
		}
		var out struct {
			IPv6Enabled bool `json:"ipv6_enabled"`
		}
		_ = json.Unmarshal(rec.Body.Bytes(), &out)
		return out.IPv6Enabled
	}
	cataloguePolicy := func() bool {
		rec := doJSON(t, ws.handleAgentCatalogue, http.MethodGet, "/agent/catalogue", "", auth)
		if rec.Code != http.StatusOK {
			t.Fatalf("catalogue: %d %s", rec.Code, rec.Body.String())
		}
		var out agentCatalogue
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatal(err)
		}
		return out.IPv6Enabled
	}

	ws.settings.ProxyIPv6Enabled = false
	if heartbeatPolicy() || cataloguePolicy() {
		t.Fatal("IPv6 was effective while the global switch was off")
	}
	ws.settings.ProxyIPv6Enabled = true
	if !heartbeatPolicy() || !cataloguePolicy() {
		t.Fatal("IPv6 was not effective with both switches on")
	}
}

func TestAgentConnectionTestRecordsPing(t *testing.T) {
	ws := newAgentWebServer(t)
	agentID, _ := createAgent(t, ws, "DE", "DE-1")

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	port, _ := strconv.Atoi(strings.Split(ln.Addr().String(), ":")[1])
	if _, err := ws.db.TouchAgent(agentID, "1.0.0", "127.0.0.1", "", port, 0, 0, ""); err != nil {
		t.Fatal(err)
	}

	rec := doJSON(t, ws.handleAgentByID, http.MethodPost, "/api/agents/"+agentID+"/test", "", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("test: %d %s", rec.Code, rec.Body.String())
	}
	var out struct {
		OK     bool    `json:"ok"`
		PingMs float64 `json:"ping_ms"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	if !out.OK || out.PingMs <= 0 {
		t.Fatalf("test result = %+v", out)
	}
	agent, _ := ws.db.GetAgent(agentID)
	if agent.PingAt.IsZero() || agent.PingMs <= 0 {
		t.Fatalf("ping not stored: %+v", agent)
	}
}

func TestAgentKeyCannotBeForged(t *testing.T) {
	ws := newAgentWebServer(t)
	agentID, _ := createAgent(t, ws, "DE", "DE-1")

	rec := doJSON(t, ws.handleAgentCatalogue, http.MethodGet, "/agent/catalogue", "",
		map[string]string{agentKeyHeader: agentID + ":not-the-secret"})
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("a forged key must be refused, got %d", rec.Code)
	}
}

func TestAgentCatalogueOnlyCarriesAssignedDomains(t *testing.T) {
	ws := newAgentWebServer(t)
	deID, deKey := createAgent(t, ws, "DE", "DE-1")
	usID, usKey := createAgent(t, ws, "US", "US-1")

	rules := `{
		"custom_proxied": ["direct.example", "service.example"],
		"services": {"tv": "TV"},
		"domain_services": {"service.example": "tv"},
		"domain_agents": {"direct.example": "` + deID + `"},
		"service_agents": {"tv": "` + deID + `"}
	}`
	if rec := doJSON(t, ws.handleConfigRules, http.MethodPost, "/api/config/rules", rules, nil); rec.Code != http.StatusOK {
		t.Fatalf("save rules: %d %s", rec.Code, rec.Body.String())
	}

	rec := doJSON(t, ws.handleAgentCatalogue, http.MethodGet, "/agent/catalogue", "",
		map[string]string{agentKeyHeader: deKey})
	var cat agentCatalogue
	_ = json.Unmarshal(rec.Body.Bytes(), &cat)
	joined := strings.Join(cat.Hosts, ",")
	for _, want := range []string{"direct.example", "*.direct.example", "service.example", "*.service.example"} {
		if !strings.Contains(joined, want) {
			t.Errorf("catalogue hosts %q missing %q", joined, want)
		}
	}

	rec = doJSON(t, ws.handleAgentCatalogue, http.MethodGet, "/agent/catalogue", "",
		map[string]string{agentKeyHeader: usKey})
	var usCat agentCatalogue
	_ = json.Unmarshal(rec.Body.Bytes(), &usCat)
	if len(usCat.Hosts) != 0 {
		t.Errorf("unassigned agent %s hosts = %v, want none", usID, usCat.Hosts)
	}
}

func TestAgentEditReplacesPastedKey(t *testing.T) {
	ws := newAgentWebServer(t)
	oldID, oldKey := createAgent(t, ws, "DE", "DE-1")
	if err := ws.db.SavePolicy(database.Policy{
		Key: "domain_agents", Name: "Domain Relay Agents", Category: "custom", Enabled: true,
		CustomDomains: []string{"example.de=" + oldID},
	}); err != nil {
		t.Fatal(err)
	}

	const newKey = "sharedagent003:agk_web"
	rec := doJSON(t, ws.handleAgentByID, http.MethodPut, "/api/agents/"+oldID,
		`{"name":"Frankfurt 3","country":"DE","public_ip":"203.0.113.30","agent_key":"`+newKey+`"}`, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("replace key: %d %s", rec.Code, rec.Body.String())
	}
	var replaced struct {
		Key   string `json:"key"`
		Agent struct {
			ID   string `json:"id"`
			Name string `json:"name"`
		} `json:"agent"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &replaced); err != nil {
		t.Fatalf("decode replace: %v", err)
	}
	if replaced.Key != newKey || replaced.Agent.ID != "sharedagent003" || replaced.Agent.Name != "Frankfurt 3" {
		t.Fatalf("replace response = %+v", replaced)
	}

	hb := doJSON(t, ws.handleAgentHeartbeat, http.MethodPost, "/agent/heartbeat",
		`{"version":"1.0.2","relay_port":443}`, map[string]string{agentKeyHeader: newKey})
	if hb.Code != http.StatusOK {
		t.Fatalf("new key rejected: %d %s", hb.Code, hb.Body.String())
	}
	hb = doJSON(t, ws.handleAgentHeartbeat, http.MethodPost, "/agent/heartbeat",
		`{"version":"1.0.2","relay_port":443}`, map[string]string{agentKeyHeader: oldKey})
	if hb.Code != http.StatusUnauthorized {
		t.Fatalf("old key still works: %d", hb.Code)
	}
	policy, err := ws.db.GetPolicy("domain_agents")
	if err != nil {
		t.Fatal(err)
	}
	if len(policy.CustomDomains) != 1 || policy.CustomDomains[0] != "example.de=sharedagent003" {
		t.Fatalf("assignment did not follow the pasted key: %v", policy.CustomDomains)
	}

	otherID, _ := createAgent(t, ws, "GB", "Other")
	conflict := doJSON(t, ws.handleAgentByID, http.MethodPut, "/api/agents/sharedagent003",
		`{"country":"DE","agent_key":"`+otherID+`:agk_taken"}`, nil)
	if conflict.Code != http.StatusConflict {
		t.Fatalf("conflicting id = %d, want 409: %s", conflict.Code, conflict.Body.String())
	}
	bad := doJSON(t, ws.handleAgentByID, http.MethodPut, "/api/agents/sharedagent003",
		`{"country":"DE","agent_key":"not-a-key"}`, nil)
	if bad.Code != http.StatusBadRequest {
		t.Fatalf("malformed key = %d, want 400: %s", bad.Code, bad.Body.String())
	}
}

func TestAgentEditAndRotateKey(t *testing.T) {
	ws := newAgentWebServer(t)
	agentID, oldKey := createAgent(t, ws, "DE", "DE-1")

	rec := doJSON(t, ws.handleAgentByID, http.MethodGet, "/api/agents/"+agentID+"/key", "", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("copy key: %d %s", rec.Code, rec.Body.String())
	}
	var copied struct {
		Key string `json:"key"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &copied)
	if copied.Key != oldKey {
		t.Fatalf("copied key = %q, want %q", copied.Key, oldKey)
	}

	rec = doJSON(t, ws.handleAgentByID, http.MethodPut, "/api/agents/"+agentID,
		`{"name":"Frankfurt 2","country":"US","public_ip":"203.0.113.20","public_ipv6":"2001:db8::20","ipv6_enabled":true}`, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("edit: %d %s", rec.Code, rec.Body.String())
	}
	agent, err := ws.db.GetAgent(agentID)
	if err != nil {
		t.Fatal(err)
	}
	if agent.Name != "Frankfurt 2" || agent.Country != "US" || agent.PublicIP != "203.0.113.20" ||
		agent.PublicIPv6 != "2001:db8::20" || !agent.IPv6Enabled {
		t.Fatalf("agent after edit = %+v", agent)
	}

	rec = doJSON(t, ws.handleAgentByID, http.MethodPost, "/api/agents/"+agentID+"/rotate-key", "", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("rotate: %d %s", rec.Code, rec.Body.String())
	}
	var rotated struct {
		Key string `json:"key"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &rotated)
	if rotated.Key == "" || rotated.Key == oldKey {
		t.Fatalf("rotate returned %q, old %q", rotated.Key, oldKey)
	}
	rec = doJSON(t, ws.handleAgentByID, http.MethodGet, "/api/agents/"+agentID+"/key", "", nil)
	var copiedAfter struct {
		Key string `json:"key"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &copiedAfter)
	if copiedAfter.Key != rotated.Key {
		t.Fatalf("copied key after rotate = %q, want %q", copiedAfter.Key, rotated.Key)
	}

	// The old key is dead; the new one authenticates.
	rec = doJSON(t, ws.handleAgentCatalogue, http.MethodGet, "/agent/catalogue", "",
		map[string]string{agentKeyHeader: oldKey})
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("old key still works: %d", rec.Code)
	}
	rec = doJSON(t, ws.handleAgentCatalogue, http.MethodGet, "/agent/catalogue", "",
		map[string]string{agentKeyHeader: rotated.Key})
	if rec.Code != http.StatusOK {
		t.Fatalf("new key rejected: %d %s", rec.Code, rec.Body.String())
	}
}

func TestLegacyEnrolTokenStillWorks(t *testing.T) {
	ws := newAgentWebServer(t)
	token, _, err := ws.db.CreateEnrolmentToken("DE", "Legacy")
	if err != nil {
		t.Fatal(err)
	}
	rec := doJSON(t, ws.handleAgentEnrol, http.MethodPost, "/agent/enrol",
		`{"token":"`+token+`","version":"1.0.0"}`, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("enrol: %d %s", rec.Code, rec.Body.String())
	}
	var enrolled struct {
		Key string `json:"key"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &enrolled)
	if enrolled.Key == "" {
		t.Fatal("enrol returned no key")
	}
}

// newAgentWebServer reuses the package harness, which already opens a real
// database and a real client service - the two things the agent routes need.
func newAgentWebServer(t *testing.T) *WebServer {
	t.Helper()
	ws, _, cleanup := setupTestWebServer(t)
	t.Cleanup(cleanup)
	return ws
}

func TestAgentCatalogueETagAndLongPoll(t *testing.T) {
	ws := newAgentWebServer(t)
	_, key := createAgent(t, ws, "DE", "DE-1")
	auth := map[string]string{agentKeyHeader: key}

	rec := doJSON(t, ws.handleAgentCatalogue, http.MethodGet, "/agent/catalogue", "", auth)
	if rec.Code != http.StatusOK {
		t.Fatalf("catalogue: %d %s", rec.Code, rec.Body.String())
	}
	etag := rec.Header().Get("ETag")
	if etag == "" {
		t.Fatal("catalogue carried no ETag")
	}

	rec = doJSON(t, ws.handleAgentCatalogue, http.MethodGet, "/agent/catalogue", "",
		map[string]string{agentKeyHeader: key, "If-None-Match": etag})
	if rec.Code != http.StatusNotModified {
		t.Fatalf("conditional catalogue = %d, want 304", rec.Code)
	}
	if rec.Body.Len() != 0 {
		t.Fatalf("304 carried %d body bytes", rec.Body.Len())
	}

	// A long-poll parked on the current revision must wake when config changes.
	done := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		done <- doJSON(t, ws.handleAgentCatalogue, http.MethodGet, "/agent/catalogue?wait=2", "",
			map[string]string{agentKeyHeader: key, "If-None-Match": etag})
	}()
	time.Sleep(50 * time.Millisecond)
	ws.agentConfigChanged()

	select {
	case rec = <-done:
		if rec.Code != http.StatusOK {
			t.Fatalf("long-poll woke with %d, want 200", rec.Code)
		}
		if next := rec.Header().Get("ETag"); next == "" || next == etag {
			t.Fatalf("long-poll ETag = %q, want a changed revision", next)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("long-poll did not wake on a config change")
	}
}

func TestAgentListComputesOnlineAndSync(t *testing.T) {
	ws := newAgentWebServer(t)
	_, key := createAgent(t, ws, "DE", "DE-1")

	rec := doJSON(t, ws.handleAgentHeartbeat, http.MethodPost, "/agent/heartbeat",
		`{"version":"5.2.6","relay_port":443,"bytes_in":1,"bytes_out":2,"catalogue_revision":"v123"}`, map[string]string{agentKeyHeader: key})
	if rec.Code != http.StatusOK {
		t.Fatalf("heartbeat: %d %s", rec.Code, rec.Body.String())
	}
	var hb struct {
		ConfigRevision string `json:"config_revision"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &hb)
	if hb.ConfigRevision == "" {
		t.Fatal("heartbeat reply carried no config revision")
	}

	rec = doJSON(t, ws.handleAgents, http.MethodGet, "/api/agents", "", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("agents: %d %s", rec.Code, rec.Body.String())
	}
	var list struct {
		Agents []struct {
			Online            bool   `json:"online"`
			CatalogueRevision string `json:"catalogue_revision"`
			SyncAgeSeconds    int64  `json:"sync_age_seconds"`
		} `json:"agents"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &list); err != nil {
		t.Fatal(err)
	}
	if len(list.Agents) != 1 || !list.Agents[0].Online {
		t.Fatalf("agent list = %+v, want one online agent", list.Agents)
	}
	if list.Agents[0].CatalogueRevision != "v123" {
		t.Fatalf("catalogue revision = %q", list.Agents[0].CatalogueRevision)
	}
	if list.Agents[0].SyncAgeSeconds < 0 {
		t.Fatalf("sync age = %d", list.Agents[0].SyncAgeSeconds)
	}
}

func TestAgentViewWithoutCatalogueSyncReportsUnknownAge(t *testing.T) {
	ws := &WebServer{}
	view := ws.agentView(database.Agent{Enabled: true, LastSeen: time.Now()})
	if view.SyncAgeSeconds != -1 {
		t.Fatalf("sync age with no catalogue sync = %d, want -1", view.SyncAgeSeconds)
	}
}

func TestMirroredHeartbeatIsMarkedAndDirectOneClearsIt(t *testing.T) {
	ws := newAgentWebServer(t)
	id, key := createAgent(t, ws, "DE", "DE-1")
	auth := map[string]string{agentKeyHeader: key}

	rec := doJSON(t, ws.handleAgentHeartbeat, http.MethodPost, "/agent/heartbeat",
		`{"version":"5.14.1","mirrored":true,"public_ip":"198.51.100.77"}`, auth)
	if rec.Code != http.StatusOK {
		t.Fatalf("mirrored heartbeat: %d %s", rec.Code, rec.Body.String())
	}
	agent, err := ws.db.GetAgent(id)
	if err != nil {
		t.Fatal(err)
	}
	if !agent.HeartbeatMirrored {
		t.Fatal("mirrored heartbeat was not marked on the agent")
	}
	if agent.PublicIP != "198.51.100.77" {
		t.Fatalf("mirrored public IP = %q, want the agent's reported address", agent.PublicIP)
	}

	rec = doJSON(t, ws.handleAgentHeartbeat, http.MethodPost, "/agent/heartbeat",
		`{"version":"5.14.2"}`, auth)
	if rec.Code != http.StatusOK {
		t.Fatalf("direct heartbeat: %d %s", rec.Code, rec.Body.String())
	}
	agent, err = ws.db.GetAgent(id)
	if err != nil {
		t.Fatal(err)
	}
	if agent.HeartbeatMirrored {
		t.Fatal("a direct heartbeat did not clear the mirrored marker")
	}
}

func doJSON(t *testing.T, h http.HandlerFunc, method, path, body string, headers map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	var r *http.Request
	if body == "" {
		r = httptest.NewRequest(method, path, nil)
	} else {
		r = httptest.NewRequest(method, path, bytes.NewBufferString(body))
	}
	r.RemoteAddr = "203.0.113.9:4242"
	for k, v := range headers {
		r.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	h(rec, r)
	return rec
}
