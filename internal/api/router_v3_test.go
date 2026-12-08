package api

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"digitdns/internal/database"
	"digitdns/internal/service"
)

// fakeV3Backend is a stand-in for the web-layer backend so the router's
// delegation contract can be tested without constructing a whole web server.
type fakeV3Backend struct {
	loginToken      string
	loginTwoFA      bool
	loginErr        error
	loggedOut       string
	ticket          string
	persisted       [][]string
	resolution      map[string]any
	savedResolution map[string]any
	dnssec          map[string]any
	savedDnssec     map[string]any
	proxyLeak       map[string]any
	savedProxyLeak  map[string]any
	iconQuery       string
	adGuardSyncOps  []string
	adGuardSyncBody map[string]any
}

func (f *fakeV3Backend) Login(r *http.Request, username, password, code string) (string, bool, error) {
	if f.loginErr != nil {
		return "", f.loginTwoFA, f.loginErr
	}
	return f.loginToken, false, nil
}
func (f *fakeV3Backend) PairExchange(r *http.Request, ticket, device string) (map[string]any, error) {
	return map[string]any{"token": "digitdns_session_paired", "origin": "https://example", "admin_path": "abc", "username": "admin"}, nil
}
func (f *fakeV3Backend) Logout(token string) { f.loggedOut = token }
func (f *fakeV3Backend) PersistUpstreams(list []string) error {
	f.persisted = append(f.persisted, append([]string(nil), list...))
	return nil
}

func (f *fakeV3Backend) ResolutionSettings() (map[string]any, error) {
	if f.resolution == nil {
		return map[string]any{"transport": "any"}, nil
	}
	return f.resolution, nil
}

func (f *fakeV3Backend) SaveResolution(r *http.Request, body map[string]any) (map[string]any, error) {
	f.savedResolution = body
	return f.resolution, nil
}

func (f *fakeV3Backend) RunAdaptive() (map[string]any, error) {
	return f.resolution, nil
}

func (f *fakeV3Backend) DnssecSettings() (map[string]any, error) {
	if f.dnssec == nil {
		return map[string]any{"enabled": false}, nil
	}
	return f.dnssec, nil
}

func (f *fakeV3Backend) SaveDnssecSettings(r *http.Request, body map[string]any) (map[string]any, error) {
	f.savedDnssec = body
	return f.dnssec, nil
}

func (f *fakeV3Backend) TransportSettings() (map[string]any, error) {
	return map[string]any{}, nil
}

func (f *fakeV3Backend) SaveTransportSettings(r *http.Request, body map[string]any) (map[string]any, error) {
	return body, nil
}

func (f *fakeV3Backend) ProxyLeakSettings() (map[string]any, error) {
	if f.proxyLeak == nil {
		return map[string]any{"enabled": true, "recommended": true}, nil
	}
	return f.proxyLeak, nil
}

func (f *fakeV3Backend) SaveProxyLeakSettings(r *http.Request, body map[string]any) (map[string]any, error) {
	f.savedProxyLeak = body
	return f.proxyLeak, nil
}
func (f *fakeV3Backend) AuthSnapshot() map[string]any { return map[string]any{"totp_enabled": false} }
func (f *fakeV3Backend) Setup2FA(r *http.Request, u, p string) (map[string]any, error) {
	return map[string]any{"secret": "ABC", "otpauth_uri": "otpauth://x"}, nil
}
func (f *fakeV3Backend) Enable2FA(r *http.Request, u, p, c string) (map[string]any, error) {
	return map[string]any{"success": true}, nil
}
func (f *fakeV3Backend) Disable2FA(r *http.Request, u, p, c string) (map[string]any, error) {
	return map[string]any{"success": true}, nil
}
func (f *fakeV3Backend) Cancel2FA(r *http.Request) (map[string]any, error) {
	return map[string]any{"success": true}, nil
}
func (f *fakeV3Backend) Unlock(r *http.Request, ip string) (map[string]any, error) {
	return map[string]any{"success": true, "cleared": 1}, nil
}
func (f *fakeV3Backend) SSETicket(sessionKey string) (map[string]any, error) {
	return map[string]any{"ticket": f.ticket, "expires_in": 60}, nil
}
func (f *fakeV3Backend) TicketAuthorized(r *http.Request) bool {
	return r.URL.Query().Get("ticket") == f.ticket
}
func (f *fakeV3Backend) Config() map[string]any       { return map[string]any{"version": "x"} }
func (f *fakeV3Backend) AccessConfig() map[string]any { return map[string]any{"allow_all": true} }
func (f *fakeV3Backend) SaveAccess(r *http.Request, b map[string]any) (map[string]any, error) {
	return map[string]any{"success": true}, nil
}
func (f *fakeV3Backend) Rules() map[string]any { return map[string]any{"custom_proxied": []string{}} }
func (f *fakeV3Backend) SaveRules(r *http.Request, b map[string]any) (map[string]any, error) {
	return map[string]any{"success": true}, nil
}

func (f *fakeV3Backend) adGuardSync(op string, body map[string]any) (any, error) {
	f.adGuardSyncOps = append(f.adGuardSyncOps, op)
	f.adGuardSyncBody = body
	return map[string]any{"success": true, "op": op}, nil
}

func (f *fakeV3Backend) AdGuardSyncSources() (any, error) {
	return f.adGuardSync("list", nil)
}
func (f *fakeV3Backend) SaveAdGuardSyncSource(r *http.Request, body map[string]any) (any, error) {
	return f.adGuardSync("save", body)
}
func (f *fakeV3Backend) DeleteAdGuardSyncSource(id string) (any, error) {
	return f.adGuardSync("delete:"+id, nil)
}
func (f *fakeV3Backend) RefreshAdGuardSyncSource(r *http.Request, id string) (any, error) {
	return f.adGuardSync("refresh:"+id, nil)
}
func (f *fakeV3Backend) ExportAdGuardSyncSource(id string) (any, error) {
	return f.adGuardSync("export:"+id, nil)
}
func (f *fakeV3Backend) PreviewAdGuardSync(r *http.Request, body map[string]any) (any, error) {
	return f.adGuardSync("preview", body)
}
func (f *fakeV3Backend) ApplyAdGuardSync(r *http.Request, body map[string]any) (any, error) {
	return f.adGuardSync("apply", body)
}

func (f *fakeV3Backend) Settings() (map[string]any, error) {
	return map[string]any{"api_key": "k"}, nil
}
func (f *fakeV3Backend) SaveSettings(r *http.Request, b map[string]any) (map[string]any, error) {
	return map[string]any{"api_key": "k"}, nil
}
func (f *fakeV3Backend) RegenerateAPIKey(r *http.Request, p, c string) (map[string]any, error) {
	return map[string]any{"api_key": "new"}, nil
}
func (f *fakeV3Backend) RegenerateAdminPath(r *http.Request, c bool) (map[string]any, error) {
	return map[string]any{"admin_path": "deadbeef"}, nil
}
func (f *fakeV3Backend) Subscription() map[string]any { return map[string]any{"enabled": false} }
func (f *fakeV3Backend) SaveSubscription(r *http.Request, b map[string]any) (map[string]any, error) {
	return map[string]any{"success": true}, nil
}
func (f *fakeV3Backend) GeoIPStatus() (map[string]any, error) {
	return map[string]any{"available": true, "country": "NL", "database_date": "2026-10-22"}, nil
}
func (f *fakeV3Backend) GeoIPUpdate(r *http.Request) (map[string]any, error) {
	return map[string]any{"available": true, "country": "NL"}, nil
}

func (f *fakeV3Backend) IssueTLS(r *http.Request, b map[string]any) (map[string]any, error) {
	return map[string]any{"success": true, "issuing": false}, nil
}
func (f *fakeV3Backend) TLSCertDetails() map[string]any {
	return map[string]any{"certificates": map[string]any{}}
}
func (f *fakeV3Backend) InstallTLSCert(r *http.Request, b map[string]any) (map[string]any, error) {
	return map[string]any{"success": true}, nil
}
func (f *fakeV3Backend) TLSAutoRenew(r *http.Request, b map[string]any) (map[string]any, error) {
	return map[string]any{"success": true}, nil
}
func (f *fakeV3Backend) ACMEStatus() map[string]any { return map[string]any{"running": false} }
func (f *fakeV3Backend) Explain(domain, clientIP, qtype string) (map[string]any, error) {
	return map[string]any{"domain": domain, "client_ip": clientIP, "qtype": qtype, "action": "DIRECT"}, nil
}

func (f *fakeV3Backend) SetRelayModeGlobal(r *http.Request, body map[string]any) (map[string]any, error) {
	return map[string]any{"global_enabled": true}, nil
}

func (f *fakeV3Backend) QueryLog(r *http.Request) (map[string]any, error) {
	return map[string]any{"items": []any{}, "count": 0}, nil
}
func (f *fakeV3Backend) QueryLogSettings() map[string]any {
	return map[string]any{"settings": map[string]any{}}
}
func (f *fakeV3Backend) SaveQueryLogSettings(r *http.Request, body map[string]any) (map[string]any, error) {
	return map[string]any{"settings": body}, nil
}
func (f *fakeV3Backend) ClearQueryLog() error { return nil }

func (f *fakeV3Backend) AlertSettings() (map[string]any, error) {
	return map[string]any{"alerts": map[string]any{}}, nil
}

func (f *fakeV3Backend) SaveAlertSettings(r *http.Request, body map[string]any) (map[string]any, error) {
	return map[string]any{"alerts": body}, nil
}

func (f *fakeV3Backend) TestAlerts(r *http.Request) (map[string]any, error) {
	return map[string]any{"ok": true, "errors": []string{}}, nil
}

func (f *fakeV3Backend) DiagnosticsTargets() map[string]any {
	return map[string]any{"targets": []any{}}
}
func (f *fakeV3Backend) AddDiagnosticsTarget(r *http.Request, b map[string]any) (map[string]any, error) {
	return map[string]any{"targets": []any{}}, nil
}
func (f *fakeV3Backend) DeleteDiagnosticsTarget(r *http.Request, h string) (map[string]any, error) {
	return map[string]any{"targets": []any{}}, nil
}
func (f *fakeV3Backend) CustomGroups() ([]map[string]any, error) {
	return []map[string]any{{"id": "g1"}}, nil
}
func (f *fakeV3Backend) CreateCustomGroup(r *http.Request, b map[string]any) (map[string]any, error) {
	return map[string]any{"id": "g2"}, nil
}
func (f *fakeV3Backend) UpdateCustomGroup(r *http.Request, id string, b map[string]any) (map[string]any, error) {
	return map[string]any{"id": id}, nil
}
func (f *fakeV3Backend) DeleteCustomGroup(r *http.Request, id string) (map[string]any, error) {
	return map[string]any{"success": true}, nil
}
func (f *fakeV3Backend) Agents() ([]map[string]any, error) {
	return []map[string]any{{"id": "a1", "name": "Agent"}}, nil
}
func (f *fakeV3Backend) CreateAgent(r *http.Request, b map[string]any) (map[string]any, error) {
	return map[string]any{"agent": map[string]any{"id": "a2"}, "key": "a2:secret"}, nil
}
func (f *fakeV3Backend) UpdateAgent(r *http.Request, id string, b map[string]any) (map[string]any, error) {
	return map[string]any{"agent": map[string]any{"id": id}}, nil
}
func (f *fakeV3Backend) DeleteAgent(r *http.Request, id string) (map[string]any, error) {
	return map[string]any{"success": true}, nil
}
func (f *fakeV3Backend) SetAgentEnabled(r *http.Request, id string, enabled bool) (map[string]any, error) {
	return map[string]any{"success": true}, nil
}
func (f *fakeV3Backend) RotateAgentKey(r *http.Request, id string) (map[string]any, error) {
	return map[string]any{"key": id + ":new"}, nil
}
func (f *fakeV3Backend) AgentKey(r *http.Request, id string) (map[string]any, error) {
	return map[string]any{"key": id + ":secret"}, nil
}
func (f *fakeV3Backend) TestAgent(r *http.Request, id string) (map[string]any, error) {
	return map[string]any{"ok": true, "ping_ms": 1.2, "agent": map[string]any{"id": id}}, nil
}

func (f *fakeV3Backend) EngineStatus() map[string]any { return map[string]any{"enabled": true} }
func (f *fakeV3Backend) SaveEngine(r *http.Request, body map[string]any) (map[string]any, error) {
	return map[string]any{"enabled": true}, nil
}
func (f *fakeV3Backend) RelayMode() map[string]any {
	return map[string]any{"relay_mode": map[string]any{"enabled": false}}
}
func (f *fakeV3Backend) TestRelayMode(r *http.Request) (map[string]any, error) {
	return map[string]any{"ok": true, "latency_ms": 8.0}, nil
}
func (f *fakeV3Backend) TestRelayModeHub(r *http.Request, id string) (map[string]any, error) {
	return map[string]any{"ok": true, "id": id, "latency_ms": 9.0}, nil
}

func (f *fakeV3Backend) SaveRelayMode(r *http.Request, body map[string]any) (map[string]any, error) {
	return map[string]any{"relay_mode": map[string]any{"enabled": true}}, nil
}

func (f *fakeV3Backend) SystemLog(limit int) (map[string]any, error) {
	return map[string]any{"lines": []string{"line one"}}, nil
}

func (f *fakeV3Backend) Egresses() ([]map[string]any, error) {
	return []map[string]any{{"id": "egress-1", "kind": "socks5", "name": "NL"}}, nil
}
func (f *fakeV3Backend) CreateEgress(r *http.Request, body map[string]any) (map[string]any, error) {
	return map[string]any{"egress": map[string]any{"id": "egress-1", "kind": "socks5"}}, nil
}
func (f *fakeV3Backend) UpdateEgress(r *http.Request, id string, body map[string]any) (map[string]any, error) {
	return map[string]any{"egress": map[string]any{"id": id}}, nil
}
func (f *fakeV3Backend) DeleteEgress(r *http.Request, id string) (map[string]any, error) {
	return map[string]any{"success": true}, nil
}
func (f *fakeV3Backend) SetEgressEnabled(r *http.Request, id string, enabled bool) (map[string]any, error) {
	return map[string]any{"success": true}, nil
}
func (f *fakeV3Backend) TestEgress(r *http.Request, id string) (map[string]any, error) {
	return map[string]any{"ok": true, "latency_ms": 12.0}, nil
}

func (f *fakeV3Backend) UpdateCheck(r *http.Request) (map[string]any, error) {
	return map[string]any{"update_available": false}, nil
}
func (f *fakeV3Backend) UpdateApply(r *http.Request) (map[string]any, error) {
	return map[string]any{"started": true}, nil
}
func (f *fakeV3Backend) UpdateStatus() map[string]any { return map[string]any{"running": false} }
func (f *fakeV3Backend) Benchmark() (map[string]any, error) {
	return map[string]any{"started": true}, nil
}

func v3Request(mux *http.ServeMux, method, path, key string, body any) *httptest.ResponseRecorder {
	var rdr *bytes.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rdr = bytes.NewReader(b)
	} else {
		rdr = bytes.NewReader(nil)
	}
	req := httptest.NewRequest(method, path, rdr)
	if key != "" {
		req.Header.Set("X-API-Key", key)
	}
	req.RemoteAddr = "127.0.0.1:12345"
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, req)
	return w
}

func TestV3_RequiresCredential(t *testing.T) {
	apiInst, _, _, cleanup := setupTestAPI(t)
	defer cleanup()
	mux := http.NewServeMux()
	apiInst.RegisterRoutes(mux)

	// No credential: 401.
	w := v3Request(mux, http.MethodGet, "/api/v3/clients", "", nil)
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("v3 clients without credential = %d, want 401", w.Code)
	}
	// The master key works.
	w = v3Request(mux, http.MethodGet, "/api/v3/clients", "digitdns_live_testkey123", nil)
	if w.Code != http.StatusOK {
		t.Fatalf("v3 clients with key = %d, want 200: %s", w.Code, w.Body.String())
	}
}

func TestV3IconSearchWorksWithMasterKey(t *testing.T) {
	apiInst, _, _, cleanup := setupTestAPI(t)
	defer cleanup()
	backend := &fakeV3Backend{}
	apiInst.SetV3Backend(backend)
	mux := http.NewServeMux()
	apiInst.RegisterRoutes(mux)

	w := v3Request(mux, http.MethodGet, "/api/v3/icons/search?q=netflix", testKey, nil)
	if w.Code != http.StatusOK {
		t.Fatalf("v3 icon search = %d, want 200: %s", w.Code, w.Body.String())
	}
	if got := strings.TrimSpace(w.Body.String()); got != `{"icons":["logos:netflix"]}` {
		t.Fatalf("v3 icon search body = %s", got)
	}
	if backend.iconQuery != "netflix" {
		t.Fatalf("delegated query = %q, want netflix", backend.iconQuery)
	}

	w = v3Request(mux, http.MethodPost, "/api/v3/icons/search?q=netflix", testKey, nil)
	if w.Code != http.StatusMethodNotAllowed {
		t.Fatalf("v3 icon search POST = %d, want 405", w.Code)
	}
}

func TestV3_VersionNoAuthLoopbackOnly(t *testing.T) {
	apiInst, _, _, cleanup := setupTestAPI(t)
	defer cleanup()
	mux := http.NewServeMux()
	apiInst.RegisterRoutes(mux)

	// Non-loopback caller on a localhost bind: 403.
	req := httptest.NewRequest(http.MethodGet, "/api/v3/version", nil)
	req.RemoteAddr = "203.0.113.9:5555"
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, req)
	if w.Code != http.StatusForbidden {
		t.Fatalf("v3 version from non-loopback = %d, want 403", w.Code)
	}

	req = httptest.NewRequest(http.MethodGet, "/api/v3/version", nil)
	req.RemoteAddr = "127.0.0.1:5555"
	w = httptest.NewRecorder()
	mux.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("v3 version from loopback = %d, want 200", w.Code)
	}
	var body map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &body)
	if body["api"] != "v3" {
		t.Errorf("api field = %v, want v3", body["api"])
	}
	if body["api_version"] != "3.1" {
		t.Errorf("api_version = %v, want 3.1", body["api_version"])
	}
}

func TestV3_LoginMintsSessionAndAcceptsIt(t *testing.T) {
	apiInst, _, _, cleanup := setupTestAPI(t)
	defer cleanup()
	// Wire a real session manager so a minted session validates, exactly as the
	// web build does. The fake's Login returns a token this manager already
	// holds, standing in for the web layer creating the session itself.
	mgr := service.NewSessionManager(time.Hour)
	apiInst.sessions = mgr
	token := mgr.Create()
	fake := &fakeV3Backend{loginToken: token}
	apiInst.SetV3Backend(fake)
	mux := http.NewServeMux()
	apiInst.RegisterRoutes(mux)

	w := v3Request(mux, http.MethodPost, "/api/v3/auth/login", "", map[string]any{
		"username": "admin", "password": "pw",
	})
	if w.Code != http.StatusOK {
		t.Fatalf("login = %d, want 200: %s", w.Code, w.Body.String())
	}
	var resp map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &resp)
	if resp["token"] != token {
		t.Fatalf("login token = %v, want %q", resp["token"], token)
	}

	// The minted session authenticates a v3 route.
	if w := v3Request(mux, http.MethodGet, "/api/v3/auth/me", token, nil); w.Code != http.StatusOK {
		t.Fatalf("me with session = %d, want 200: %s", w.Code, w.Body.String())
	}

	// Logout revokes it: the second call with the same token is 401.
	w = v3Request(mux, http.MethodPost, "/api/v3/auth/logout", token, nil)
	if w.Code != http.StatusOK {
		t.Fatalf("logout = %d, want 200: %s", w.Code, w.Body.String())
	}
	if mgr.Validate(token) {
		t.Error("logout did not revoke the session")
	}
}

func TestV3_LoginTwoFactorRequired(t *testing.T) {
	apiInst, _, _, cleanup := setupTestAPI(t)
	defer cleanup()
	apiInst.SetV3Backend(&fakeV3Backend{loginTwoFA: true, loginErr: V3Error(ErrV3Unauthorized, "invalid credentials")})
	mux := http.NewServeMux()
	apiInst.RegisterRoutes(mux)

	w := v3Request(mux, http.MethodPost, "/api/v3/auth/login", "", map[string]any{
		"username": "admin", "password": "pw",
	})
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("2FA-required login = %d, want 401", w.Code)
	}
	var body map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &body)
	if body["twofactor_required"] != true {
		t.Errorf("twofactor_required = %v, want true", body["twofactor_required"])
	}
}

func TestV3_LoginStrictDecode(t *testing.T) {
	apiInst, _, _, cleanup := setupTestAPI(t)
	defer cleanup()
	apiInst.SetV3Backend(&fakeV3Backend{loginToken: "x"})
	mux := http.NewServeMux()
	apiInst.RegisterRoutes(mux)

	w := v3Request(mux, http.MethodPost, "/api/v3/auth/login", "", map[string]any{
		"username": "admin", "password": "pw", "typo_field": 1,
	})
	if w.Code != http.StatusBadRequest {
		t.Fatalf("login with unknown field = %d, want 400", w.Code)
	}
}

func TestV3_BackendDependentRoutesUnavailableWithoutBackend(t *testing.T) {
	apiInst, _, _, cleanup := setupTestAPI(t)
	defer cleanup()
	mux := http.NewServeMux()
	apiInst.RegisterRoutes(mux)

	routes := []struct {
		method, path string
		body         any
	}{
		{http.MethodGet, "/api/v3/config", nil},
		{http.MethodGet, "/api/v3/access", nil},
		{http.MethodGet, "/api/v3/rules", nil},
		{http.MethodGet, "/api/v3/settings", nil},
		{http.MethodGet, "/api/v3/tls/acme/status", nil},
		{http.MethodGet, "/api/v3/diagnostics/targets", nil},
		{http.MethodGet, "/api/v3/custom-groups", nil},
		{http.MethodGet, "/api/v3/sync/adguard/sources", nil},
		{http.MethodPost, "/api/v3/sync/adguard/preview", map[string]any{"text": "[/x.example/]1.1.1.1"}},
		{http.MethodGet, "/api/v3/update/status", nil},
	}
	for _, rt := range routes {
		w := v3Request(mux, rt.method, rt.path, "digitdns_live_testkey123", rt.body)
		if w.Code != http.StatusServiceUnavailable {
			t.Errorf("%s %s without backend = %d, want 503", rt.method, rt.path, w.Code)
		}
	}
}

func TestV3_DelegatedRoutesUseBackend(t *testing.T) {
	apiInst, _, _, cleanup := setupTestAPI(t)
	defer cleanup()
	fake := &fakeV3Backend{ticket: "tick123"}
	apiInst.SetV3Backend(fake)
	mux := http.NewServeMux()
	apiInst.RegisterRoutes(mux)

	key := "digitdns_live_testkey123"

	if w := v3Request(mux, http.MethodGet, "/api/v3/custom-groups", key, nil); w.Code != http.StatusOK {
		t.Fatalf("custom-groups = %d, want 200: %s", w.Code, w.Body.String())
	}
	if w := v3Request(mux, http.MethodPost, "/api/v3/custom-groups", key, map[string]any{"name": "g"}); w.Code != http.StatusCreated {
		t.Fatalf("create custom-group = %d, want 201", w.Code)
	}
	if w := v3Request(mux, http.MethodPut, "/api/v3/custom-groups/g1", key, map[string]any{"name": "g"}); w.Code != http.StatusOK {
		t.Fatalf("update custom-group = %d, want 200", w.Code)
	}
	if w := v3Request(mux, http.MethodDelete, "/api/v3/custom-groups/g1", key, nil); w.Code != http.StatusOK {
		t.Fatalf("delete custom-group = %d, want 200", w.Code)
	}
	if w := v3Request(mux, http.MethodGet, "/api/v3/agents", key, nil); w.Code != http.StatusOK {
		t.Fatalf("agents = %d, want 200: %s", w.Code, w.Body.String())
	}
	if w := v3Request(mux, http.MethodPost, "/api/v3/agents", key, map[string]any{"country": "DE"}); w.Code != http.StatusCreated {
		t.Fatalf("create agent = %d, want 201: %s", w.Code, w.Body.String())
	}
	if w := v3Request(mux, http.MethodPost, "/api/v3/agents/a1/test", key, nil); w.Code != http.StatusOK {
		t.Fatalf("test agent = %d, want 200: %s", w.Code, w.Body.String())
	}
	if w := v3Request(mux, http.MethodGet, "/api/v3/egresses", key, nil); w.Code != http.StatusOK {
		t.Fatalf("egresses = %d, want 200: %s", w.Code, w.Body.String())
	}
	if w := v3Request(mux, http.MethodPost, "/api/v3/egresses", key, map[string]any{"kind": "socks5", "name": "NL"}); w.Code != http.StatusCreated {
		t.Fatalf("create egress = %d, want 201: %s", w.Code, w.Body.String())
	}
	if w := v3Request(mux, http.MethodGet, "/api/v3/egresses/egress-1", key, nil); w.Code != http.StatusOK {
		t.Fatalf("get egress = %d, want 200: %s", w.Code, w.Body.String())
	}
	if w := v3Request(mux, http.MethodPost, "/api/v3/egresses/egress-1/test", key, nil); w.Code != http.StatusOK {
		t.Fatalf("test egress = %d, want 200: %s", w.Code, w.Body.String())
	}
	if w := v3Request(mux, http.MethodPost, "/api/v3/egresses/egress-1/disable", key, nil); w.Code != http.StatusOK {
		t.Fatalf("disable egress = %d, want 200: %s", w.Code, w.Body.String())
	}
	if w := v3Request(mux, http.MethodGet, "/api/v3/engine", key, nil); w.Code != http.StatusOK {
		t.Fatalf("engine = %d, want 200: %s", w.Code, w.Body.String())
	}
	if w := v3Request(mux, http.MethodPost, "/api/v3/engine", key, map[string]any{"enabled": false}); w.Code != http.StatusOK {
		t.Fatalf("save engine = %d, want 200: %s", w.Code, w.Body.String())
	}
	if w := v3Request(mux, http.MethodGet, "/api/v3/system-log?limit=10", key, nil); w.Code != http.StatusOK {
		t.Fatalf("system log = %d, want 200: %s", w.Code, w.Body.String())
	}
	if w := v3Request(mux, http.MethodGet, "/api/v3/explain?domain=a.example&qtype=HTTPS", key, nil); w.Code != http.StatusOK {
		t.Fatalf("explain = %d, want 200: %s", w.Code, w.Body.String())
	} else {
		var body map[string]any
		if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
			t.Fatal(err)
		}
		if body["qtype"] != "HTTPS" {
			t.Fatalf("explain qtype = %v, want HTTPS", body["qtype"])
		}
	}
	if w := v3Request(mux, http.MethodGet, "/api/v3/relay-mode", key, nil); w.Code != http.StatusOK {
		t.Fatalf("relay mode = %d, want 200: %s", w.Code, w.Body.String())
	}
	if w := v3Request(mux, http.MethodPost, "/api/v3/relay-mode", key, map[string]any{"enabled": false}); w.Code != http.StatusOK {
		t.Fatalf("save relay mode = %d, want 200: %s", w.Code, w.Body.String())
	}
	if w := v3Request(mux, http.MethodPost, "/api/v3/relay-mode/test", key, nil); w.Code != http.StatusOK {
		t.Fatalf("test relay mode = %d, want 200: %s", w.Code, w.Body.String())
	}
	hubTest := v3Request(mux, http.MethodPost, "/api/v3/relay-mode/hub-1/test", key, nil)
	if hubTest.Code != http.StatusOK {
		t.Fatalf("test relay hub = %d, want 200: %s", hubTest.Code, hubTest.Body.String())
	}
	var hubBody map[string]any
	if err := json.Unmarshal(hubTest.Body.Bytes(), &hubBody); err != nil {
		t.Fatal(err)
	}
	if hubBody["id"] != "hub-1" {
		t.Fatalf("test relay hub id = %v, want hub-1", hubBody["id"])
	}
	if w := v3Request(mux, http.MethodGet, "/api/v3/relay-mode/hub-1/test", key, nil); w.Code != http.StatusMethodNotAllowed {
		t.Fatalf("GET relay hub test = %d, want 405", w.Code)
	}
	if w := v3Request(mux, http.MethodGet, "/api/v3/agents/a1/key", key, nil); w.Code != http.StatusOK {
		t.Fatalf("agent key = %d, want 200: %s", w.Code, w.Body.String())
	}
	if w := v3Request(mux, http.MethodPost, "/api/v3/tls/issue", key, map[string]any{"domain": "x.example.com"}); w.Code != http.StatusOK {
		t.Fatalf("tls issue = %d, want 200", w.Code)
	}
	if w := v3Request(mux, http.MethodGet, "/api/v3/update/check", key, nil); w.Code != http.StatusOK {
		t.Fatalf("update check = %d, want 200", w.Code)
	}

	syncCases := []struct {
		method, path string
		body         any
		wantOp       string
	}{
		{http.MethodGet, "/api/v3/sync/adguard/sources", nil, "list"},
		{http.MethodPost, "/api/v3/sync/adguard/sources", map[string]any{"name": "AdGuard"}, "save"},
		{http.MethodDelete, "/api/v3/sync/adguard/sources/src1", nil, "delete:src1"},
		{http.MethodPost, "/api/v3/sync/adguard/sources/src1/refresh", nil, "refresh:src1"},
		{http.MethodGet, "/api/v3/sync/adguard/sources/src1/export", nil, "export:src1"},
		{http.MethodPost, "/api/v3/sync/adguard/preview", map[string]any{"text": "[/x.example/]1.1.1.1"}, "preview"},
		{http.MethodPost, "/api/v3/sync/adguard/apply", map[string]any{"text": "[/x.example/]1.1.1.1"}, "apply"},
	}
	for _, tc := range syncCases {
		w := v3Request(mux, tc.method, tc.path, key, tc.body)
		if w.Code != http.StatusOK {
			t.Fatalf("%s %s = %d, want 200: %s", tc.method, tc.path, w.Code, w.Body.String())
		}
		var body map[string]any
		_ = json.Unmarshal(w.Body.Bytes(), &body)
		if body["op"] != tc.wantOp {
			t.Errorf("%s %s delegated op = %v, want %q", tc.method, tc.path, body["op"], tc.wantOp)
		}
	}
	if len(fake.adGuardSyncOps) != len(syncCases) {
		t.Errorf("sync backend calls = %d, want %d", len(fake.adGuardSyncOps), len(syncCases))
	}

	// SSE ticket: POST mints, then the stream route accepts ?ticket= (but streams
	// forever, so we only check the ticket mint here).
	w := v3Request(mux, http.MethodPost, "/api/v3/auth/sse-ticket", key, nil)
	if w.Code != http.StatusOK {
		t.Fatalf("sse-ticket = %d, want 200: %s", w.Code, w.Body.String())
	}
	var tk map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &tk)
	if tk["ticket"] != "tick123" {
		t.Errorf("ticket = %v, want tick123", tk["ticket"])
	}
}

func TestV3_ClientCRUD(t *testing.T) {
	apiInst, _, _, cleanup := setupTestAPI(t)
	defer cleanup()
	mux := http.NewServeMux()
	apiInst.RegisterRoutes(mux)
	key := "digitdns_live_testkey123"

	w := v3Request(mux, http.MethodPost, "/api/v3/clients", key, map[string]any{
		"name": "v3-sub", "validity_days": 30, "allowed_ips": []string{"198.51.100.5"},
	})
	if w.Code != http.StatusCreated {
		t.Fatalf("create client = %d, want 201: %s", w.Code, w.Body.String())
	}
	var created v3ClientDTO
	_ = json.Unmarshal(w.Body.Bytes(), &created)
	if created.ID == "" {
		t.Fatal("created client has no id")
	}
	if len(created.AllowedIPs) != 1 {
		t.Errorf("allowed_ips = %v, want one entry", created.AllowedIPs)
	}

	// PATCH rename.
	w = v3Request(mux, http.MethodPatch, "/api/v3/clients/"+created.ID, key, map[string]any{"name": "renamed"})
	if w.Code != http.StatusOK {
		t.Fatalf("patch client = %d, want 200: %s", w.Code, w.Body.String())
	}
	var patched v3ClientDTO
	_ = json.Unmarshal(w.Body.Bytes(), &patched)
	if patched.DisplayName != "renamed" {
		t.Errorf("name = %q, want renamed", patched.DisplayName)
	}

	// Actions.
	if w := v3Request(mux, http.MethodPost, "/api/v3/clients/"+created.ID+"/actions/renew", key, map[string]any{"extend_days": 10}); w.Code != http.StatusOK {
		t.Fatalf("renew = %d, want 200: %s", w.Code, w.Body.String())
	}
	if w := v3Request(mux, http.MethodPost, "/api/v3/clients/"+created.ID+"/actions/toggle", key, map[string]any{"enabled": false}); w.Code != http.StatusOK {
		t.Fatalf("toggle = %d, want 200", w.Code)
	}
	if w := v3Request(mux, http.MethodPost, "/api/v3/clients/"+created.ID+"/actions/add_ip", key, map[string]any{"ip": "203.0.113.5"}); w.Code != http.StatusOK {
		t.Fatalf("add_ip = %d, want 200", w.Code)
	}
	if w := v3Request(mux, http.MethodPost, "/api/v3/clients/"+created.ID+"/actions/remove_ip", key, map[string]any{"ip": "203.0.113.5"}); w.Code != http.StatusOK {
		t.Fatalf("remove_ip = %d, want 200", w.Code)
	}
	if w := v3Request(mux, http.MethodPost, "/api/v3/clients/"+created.ID+"/actions/regenerate-uuid", key, nil); w.Code != http.StatusOK {
		t.Fatalf("regen-uuid = %d, want 200", w.Code)
	}
	if w := v3Request(mux, http.MethodPost, "/api/v3/clients/"+created.ID+"/actions/bogus", key, nil); w.Code != http.StatusNotFound {
		t.Fatalf("unknown action = %d, want 404", w.Code)
	}

	// Delete.
	if w := v3Request(mux, http.MethodDelete, "/api/v3/clients/"+created.ID, key, nil); w.Code != http.StatusNoContent {
		t.Fatalf("delete = %d, want 204: %s", w.Code, w.Body.String())
	}
}

// TestV3_ClientsContract31 pins the additive API 3.1 surface: absolute expiry
// on create and PATCH (including the zero-timestamp "lifetime" sentinel), an
// editable UUID, and the usage figures the web client card has always shown.
func TestV3_ClientsContract31(t *testing.T) {
	apiInst, _, _, cleanup := setupTestAPI(t)
	defer cleanup()
	mux := http.NewServeMux()
	apiInst.RegisterRoutes(mux)
	key := "digitdns_live_testkey123"

	expiry := time.Date(2031, 3, 4, 5, 6, 7, 0, time.UTC)
	w := v3Request(mux, http.MethodPost, "/api/v3/clients", key, map[string]any{
		"name": "api31", "expires_at": expiry.Format(time.RFC3339), "traffic_reset_cycle": "monthly",
	})
	if w.Code != http.StatusCreated {
		t.Fatalf("create = %d, want 201: %s", w.Code, w.Body.String())
	}
	var created v3ClientDTO
	_ = json.Unmarshal(w.Body.Bytes(), &created)
	if created.ExpiresAt != expiry.Format(timeFormatRFC3339) {
		t.Errorf("expires_at = %q, want %q", created.ExpiresAt, expiry.Format(timeFormatRFC3339))
	}
	if created.NextTrafficReset == "" {
		t.Error("next_traffic_reset empty for a monthly cycle")
	}

	// An absolute expiry wins over validity_days, exactly as the service documents.
	w = v3Request(mux, http.MethodPost, "/api/v3/clients", key, map[string]any{
		"name": "both", "validity_days": 1, "expires_at": expiry.Format(time.RFC3339),
	})
	if w.Code != http.StatusCreated {
		t.Fatalf("create with both = %d: %s", w.Code, w.Body.String())
	}
	var both v3ClientDTO
	_ = json.Unmarshal(w.Body.Bytes(), &both)
	if both.ExpiresAt != expiry.Format(timeFormatRFC3339) {
		t.Errorf("absolute expiry lost to validity_days: %q", both.ExpiresAt)
	}

	// UUID edit.
	w = v3Request(mux, http.MethodPatch, "/api/v3/clients/"+created.ID, key, map[string]any{
		"uuid": "11111111-2222-3333-4444-555555555555",
	})
	if w.Code != http.StatusOK {
		t.Fatalf("patch uuid = %d, want 200: %s", w.Code, w.Body.String())
	}
	var patched v3ClientDTO
	_ = json.Unmarshal(w.Body.Bytes(), &patched)
	if patched.UUID != "11111111-2222-3333-4444-555555555555" {
		t.Errorf("uuid = %q, want the patched value", patched.UUID)
	}

	// Zero timestamp clears the expiry (lifetime).
	w = v3Request(mux, http.MethodPatch, "/api/v3/clients/"+created.ID, key, map[string]any{
		"expires_at": "0001-01-01T00:00:00Z",
	})
	if w.Code != http.StatusOK {
		t.Fatalf("clear expiry = %d, want 200: %s", w.Code, w.Body.String())
	}
	var cleared v3ClientDTO
	_ = json.Unmarshal(w.Body.Bytes(), &cleared)
	if cleared.ExpiresAt != "" {
		t.Errorf("expires_at = %q after clear, want empty", cleared.ExpiresAt)
	}

	// A malformed timestamp is a 400, not a silent lifetime account.
	w = v3Request(mux, http.MethodPatch, "/api/v3/clients/"+created.ID, key, map[string]any{
		"expires_at": "not-a-date",
	})
	if w.Code != http.StatusBadRequest {
		t.Errorf("bad expires_at = %d, want 400", w.Code)
	}

	// The list carries the new usage fields; a fresh account has no page views.
	w = v3Request(mux, http.MethodGet, "/api/v3/clients", key, nil)
	if w.Code != http.StatusOK {
		t.Fatalf("list = %d", w.Code)
	}
	var page struct {
		Items []v3ClientDTO `json:"items"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &page)
	if len(page.Items) == 0 {
		t.Fatal("list is empty")
	}
	for _, item := range page.Items {
		if item.ID == created.ID && item.TotalQueries != 0 {
			t.Errorf("total_queries = %d for a fresh account, want 0", item.TotalQueries)
		}
	}
}

func TestV3_ClientsListPagination(t *testing.T) {
	apiInst, _, _, cleanup := setupTestAPI(t)
	defer cleanup()
	mux := http.NewServeMux()
	apiInst.RegisterRoutes(mux)
	key := "digitdns_live_testkey123"

	for i := 0; i < 3; i++ {
		w := v3Request(mux, http.MethodPost, "/api/v3/clients", key, map[string]any{"name": "c"})
		if w.Code != http.StatusCreated {
			t.Fatalf("seed create = %d", w.Code)
		}
	}
	w := v3Request(mux, http.MethodGet, "/api/v3/clients?limit=2", key, nil)
	if w.Code != http.StatusOK {
		t.Fatalf("list = %d", w.Code)
	}
	var page struct {
		Items      []v3ClientDTO `json:"items"`
		NextCursor string        `json:"next_cursor"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &page)
	if len(page.Items) != 2 {
		t.Errorf("page size = %d, want 2", len(page.Items))
	}
	if page.NextCursor == "" {
		t.Errorf("next_cursor empty, want a cursor")
	}

	// Bad limit.
	w = v3Request(mux, http.MethodGet, "/api/v3/clients?limit=0", key, nil)
	if w.Code != http.StatusBadRequest {
		t.Errorf("limit=0 = %d, want 400", w.Code)
	}
}

func TestV3_UpstreamsAddReorderRemove(t *testing.T) {
	apiInst, _, _, cleanup := setupTestAPI(t)
	defer cleanup()
	recorder := &fakeV3Backend{}
	apiInst.SetV3Backend(recorder)
	mux := http.NewServeMux()
	apiInst.RegisterRoutes(mux)
	key := "digitdns_live_testkey123"

	w := v3Request(mux, http.MethodPost, "/api/v3/upstreams", key, map[string]any{"address": "8.8.8.8"})
	if w.Code != http.StatusCreated {
		t.Fatalf("add upstream = %d, want 201: %s", w.Code, w.Body.String())
	}
	// Duplicate.
	if w := v3Request(mux, http.MethodPost, "/api/v3/upstreams", key, map[string]any{"address": "8.8.8.8"}); w.Code != http.StatusConflict {
		t.Fatalf("dup upstream = %d, want 409", w.Code)
	}
	// Reorder with the exact set.
	w = v3Request(mux, http.MethodGet, "/api/v3/upstreams", key, nil)
	var list struct {
		Items []string `json:"items"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &list)
	if w := v3Request(mux, http.MethodPost, "/api/v3/upstreams/reorder", key, map[string]any{"order": list.Items}); w.Code != http.StatusOK {
		t.Fatalf("reorder = %d, want 200: %s", w.Code, w.Body.String())
	}
	// Reorder with a wrong set.
	if w := v3Request(mux, http.MethodPost, "/api/v3/upstreams/reorder", key, map[string]any{"order": []string{"8.8.8.8"}}); w.Code != http.StatusBadRequest {
		t.Fatalf("bad reorder = %d, want 400", w.Code)
	}
	// Remove the added upstream.
	w = v3Request(mux, http.MethodPost, "/api/v3/upstreams/delete", key, map[string]any{"address": "8.8.8.8"})
	if w.Code != http.StatusOK {
		t.Fatalf("delete upstream = %d, want 200: %s", w.Code, w.Body.String())
	}
	var after struct {
		Items []string `json:"items"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &after)
	for _, u := range after.Items {
		if u == "8.8.8.8:53" || u == "8.8.8.8" {
			t.Fatalf("deleted upstream still present: %v", after.Items)
		}
	}
	// Removing it again is a 404: it is no longer in the pool.
	if w := v3Request(mux, http.MethodPost, "/api/v3/upstreams/delete", key, map[string]any{"address": "8.8.8.8"}); w.Code != http.StatusNotFound {
		t.Fatalf("re-delete = %d, want 404", w.Code)
	}

	// Every mutation must reach the settings record, or the resolution card's
	// upstream list and encrypted gate never see a resolver added from Android.
	if len(recorder.persisted) < 3 {
		t.Fatalf("upstream mutations were not persisted: %v", recorder.persisted)
	}
	found := false
	for _, u := range recorder.persisted[0] {
		if u == "8.8.8.8:53" {
			found = true
		}
	}
	if !found {
		t.Fatalf("added resolver missing from the persisted list: %v", recorder.persisted[0])
	}
}

// A companion app may authenticate with the master API key. The resolution card
// used to live on the panel mux, whose session-only gate answered 401, leaving
// the card's dropdowns stuck on their defaults. The v3 route must accept the key.
func TestV3_ResolutionSettingsAcceptsAPIKey(t *testing.T) {
	apiInst, _, _, cleanup := setupTestAPI(t)
	defer cleanup()
	backend := &fakeV3Backend{resolution: map[string]any{
		"transport":           "encrypted",
		"encrypted_available": true,
		"upstreams":           []string{"tls://dns.google:853"},
	}}
	apiInst.SetV3Backend(backend)
	mux := http.NewServeMux()
	apiInst.RegisterRoutes(mux)
	key := "digitdns_live_testkey123"

	w := v3Request(mux, http.MethodGet, "/api/v3/settings/resolution", key, nil)
	if w.Code != http.StatusOK {
		t.Fatalf("GET resolution = %d, want 200: %s", w.Code, w.Body.String())
	}
	var got map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &got)
	if got["transport"] != "encrypted" {
		t.Fatalf("GET resolution transport = %v, want encrypted", got["transport"])
	}

	w = v3Request(mux, http.MethodPost, "/api/v3/settings/resolution", key,
		map[string]any{"transport": "regular", "profiles": map[string]any{}})
	if w.Code != http.StatusOK {
		t.Fatalf("POST resolution = %d, want 200: %s", w.Code, w.Body.String())
	}
	if backend.savedResolution["transport"] != "regular" {
		t.Fatalf("save body transport = %v, want regular", backend.savedResolution["transport"])
	}
}

// The Android settings screen reads the same DNSSEC policy as the panel card.
// It authenticates with the master API key, so the v3 route must accept it.
func TestV3_DnssecSettingsAcceptsAPIKey(t *testing.T) {
	apiInst, _, _, cleanup := setupTestAPI(t)
	defer cleanup()
	backend := &fakeV3Backend{dnssec: map[string]any{
		"enabled":          true,
		"trust_anchors":    []string{},
		"default_anchors":  []string{". 172800 IN DS 20326 8 2 E06D"},
		"running":          true,
		"restart_required": false,
	}}
	apiInst.SetV3Backend(backend)
	mux := http.NewServeMux()
	apiInst.RegisterRoutes(mux)
	key := "digitdns_live_testkey123"

	w := v3Request(mux, http.MethodGet, "/api/v3/settings/dnssec", key, nil)
	if w.Code != http.StatusOK {
		t.Fatalf("GET dnssec = %d, want 200: %s", w.Code, w.Body.String())
	}
	var got map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &got)
	if got["enabled"] != true || got["running"] != true {
		t.Fatalf("GET dnssec = %v, want enabled and running", got)
	}

	w = v3Request(mux, http.MethodPost, "/api/v3/settings/dnssec", key,
		map[string]any{"enabled": true, "trust_anchors": []string{". 172800 IN DS 38696 8 2 ABCD"}})
	if w.Code != http.StatusOK {
		t.Fatalf("POST dnssec = %d, want 200: %s", w.Code, w.Body.String())
	}
	if backend.savedDnssec["enabled"] != true {
		t.Fatalf("save body enabled = %v, want true", backend.savedDnssec["enabled"])
	}
}

// The Android DNSSEC/Proxy Leak page toggles the live guard through the same
// v3 credential path as the DNSSEC card.
func TestV3_ProxyLeakSettingsAcceptsAPIKey(t *testing.T) {
	apiInst, _, _, cleanup := setupTestAPI(t)
	defer cleanup()
	backend := &fakeV3Backend{proxyLeak: map[string]any{
		"enabled":     true,
		"recommended": true,
	}}
	apiInst.SetV3Backend(backend)
	mux := http.NewServeMux()
	apiInst.RegisterRoutes(mux)
	key := "digitdns_live_testkey123"

	w := v3Request(mux, http.MethodGet, "/api/v3/settings/proxy-leak", key, nil)
	if w.Code != http.StatusOK {
		t.Fatalf("GET proxy-leak = %d, want 200: %s", w.Code, w.Body.String())
	}
	var got map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &got)
	if got["enabled"] != true || got["recommended"] != true {
		t.Fatalf("GET proxy-leak = %v, want enabled and recommended", got)
	}

	w = v3Request(mux, http.MethodPost, "/api/v3/settings/proxy-leak", key,
		map[string]any{"enabled": false})
	if w.Code != http.StatusOK {
		t.Fatalf("POST proxy-leak = %d, want 200: %s", w.Code, w.Body.String())
	}
	if backend.savedProxyLeak["enabled"] != false {
		t.Fatalf("save body enabled = %v, want false", backend.savedProxyLeak["enabled"])
	}
}

func TestV3_PoliciesAndAccess(t *testing.T) {
	apiInst, _, _, cleanup := setupTestAPI(t)
	defer cleanup()
	fake := &fakeV3Backend{}
	apiInst.SetV3Backend(fake)
	mux := http.NewServeMux()
	apiInst.RegisterRoutes(mux)
	key := "digitdns_live_testkey123"

	if w := v3Request(mux, http.MethodGet, "/api/v3/policies", key, nil); w.Code != http.StatusOK {
		t.Fatalf("policies list = %d, want 200", w.Code)
	}
	if w := v3Request(mux, http.MethodPost, "/api/v3/policies", key, map[string]any{"key": "custom_proxied"}); w.Code != http.StatusCreated {
		t.Fatalf("policies post = %d, want 201: %s", w.Code, w.Body.String())
	}
	if w := v3Request(mux, http.MethodPost, "/api/v3/access/mode", key, map[string]any{"allow_all": false}); w.Code != http.StatusOK {
		t.Fatalf("access mode = %d, want 200: %s", w.Code, w.Body.String())
	}
	if w := v3Request(mux, http.MethodGet, "/api/v3/access", key, nil); w.Code != http.StatusOK {
		t.Fatalf("access get = %d, want 200", w.Code)
	}
}

// A v3 problem must name the v3 route it came from: writeProblem used to
// hardcode instance "/api/v2", so a v3 401 claimed to be a v2 problem.
func TestV3_ProblemInstancePointsAtTheV3Route(t *testing.T) {
	apiInst, _, _, cleanup := setupTestAPI(t)
	defer cleanup()
	mux := http.NewServeMux()
	apiInst.RegisterRoutes(mux)

	// Unauthenticated /api/v3/clients => 401 with the request path as instance.
	w := v3Request(mux, http.MethodGet, "/api/v3/clients", "", nil)
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("want 401, got %d", w.Code)
	}
	var prob map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &prob); err != nil {
		t.Fatalf("problem is not JSON: %v", err)
	}
	if prob["instance"] != "/api/v3/clients" {
		t.Errorf("instance = %v, want /api/v3/clients", prob["instance"])
	}

	// The v2 route still reports its own prefix.
	// A v2 writeProblem route still reports its own prefix (the fix left the
	// shared helper's v2 default in place). A bad limit with a valid key gives a
	// v2 400 built by writeProblem.
	req := httptest.NewRequest(http.MethodGet, "/api/v2/clients?limit=0", nil)
	req.Header.Set("X-API-Key", "digitdns_live_testkey123")
	req.RemoteAddr = "127.0.0.1:12345"
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	var v2prob map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &v2prob); err != nil {
		t.Fatalf("v2 problem is not JSON (%d): %v", rec.Code, err)
	}
	if v2prob["instance"] != "/api/v2" {
		t.Errorf("v2 instance = %v, want /api/v2", v2prob["instance"])
	}
}

func TestV3_OpenAPIServed(t *testing.T) {
	apiInst, _, _, cleanup := setupTestAPI(t)
	defer cleanup()
	mux := http.NewServeMux()
	apiInst.RegisterRoutes(mux)

	req := httptest.NewRequest(http.MethodGet, "/api/v3/openapi.json", nil)
	req.RemoteAddr = "127.0.0.1:1234"
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("openapi = %d, want 200", w.Code)
	}
	var spec map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &spec); err != nil {
		t.Fatalf("openapi is not JSON: %v", err)
	}
	if spec["openapi"] == "" {
		t.Errorf("openapi spec missing version key")
	}
	paths, _ := spec["paths"].(map[string]any)
	for _, want := range []string{
		"/api/v3/auth/login", "/api/v3/clients", "/api/v3/settings", "/api/v3/tls/issue",
		"/api/v3/stats/summary", "/api/v3/stats/series", "/api/v3/stats/top", "/api/v3/stats/history",
		"/api/v3/stats/export",
		"/api/v3/stats/settings",
	} {
		if _, ok := paths[want]; !ok {
			t.Errorf("openapi spec missing path %s", want)
		}
	}
	schemas, _ := spec["components"].(map[string]any)["schemas"].(map[string]any)
	for _, want := range []string{"StatsSummary", "StatsSeries", "StatsTop", "StatsExport", "StatsSettings"} {
		if _, ok := schemas[want]; !ok {
			t.Errorf("openapi spec missing schema %s", want)
		}
	}
}

// The Android dashboard reads the upstream rows from /stats; the field must be
// present even when no pool is wired, or the app keeps stale rows forever.
func TestV3StatsCarriesUpstreams(t *testing.T) {
	apiInst, _, _, cleanup := setupTestAPI(t)
	defer cleanup()
	mux := http.NewServeMux()
	apiInst.RegisterRoutes(mux)

	w := v3Request(mux, http.MethodGet, "/api/v3/stats", testKey, nil)
	if w.Code != http.StatusOK {
		t.Fatalf("stats = %d: %s", w.Code, w.Body.String())
	}
	var body map[string]json.RawMessage
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatalf("stats JSON: %v", err)
	}
	if _, ok := body["upstreams"]; !ok {
		t.Fatal("/api/v3/stats has no upstreams field; the Android poll would keep stale rows")
	}
}

func TestV3_DocsServed(t *testing.T) {
	apiInst, _, _, cleanup := setupTestAPI(t)
	defer cleanup()
	mux := http.NewServeMux()
	apiInst.RegisterRoutes(mux)

	req := httptest.NewRequest(http.MethodGet, "/api/v3/docs", nil)
	req.RemoteAddr = "127.0.0.1:1234"
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("docs = %d, want 200", w.Code)
	}
	if !bytes.Contains(w.Body.Bytes(), []byte("/api/v3/openapi.json")) {
		t.Errorf("docs page does not reference the v3 spec")
	}
}

func (f *fakeV3Backend) FilteringStatus(r *http.Request) (map[string]any, error) {
	return map[string]any{"total_domains": 3}, nil
}
func (f *fakeV3Backend) SaveFilteringSettings(r *http.Request) (map[string]any, error) {
	return map[string]any{"enabled": true}, nil
}
func (f *fakeV3Backend) RefreshFiltering(r *http.Request) (map[string]any, error) {
	return map[string]any{"success": true}, nil
}
func (f *fakeV3Backend) UpdateMode(r *http.Request) (map[string]any, error) {
	return map[string]any{"mode": "image", "container": true}, nil
}

func (f *fakeV3Backend) FilterTest(r *http.Request) (map[string]any, error) {
	return map[string]any{"domain": "example.com", "action": "DIRECT"}, nil
}

func (f *fakeV3Backend) IconSearch(r *http.Request) (map[string]any, error) {
	f.iconQuery = r.URL.Query().Get("q")
	return map[string]any{"icons": []string{"logos:netflix"}}, nil
}

func (f *fakeV3Backend) FilteringPresets(r *http.Request) (map[string]any, error) {
	if r.Method == http.MethodPost {
		return map[string]any{"added": []any{}, "skipped": []any{}, "failed": []any{}}, nil
	}
	return map[string]any{"presets": []any{}}, nil
}
func (f *fakeV3Backend) AddFilteringList(r *http.Request) (map[string]any, error) {
	return map[string]any{"id": "new-list", "name": "Custom"}, nil
}
func (f *fakeV3Backend) FilteringListItem(r *http.Request, rest string) (map[string]any, error) {
	return map[string]any{"success": true, "rest": rest, "method": r.Method}, nil
}
func (f *fakeV3Backend) FilteringProfiles(r *http.Request) (map[string]any, error) {
	return map[string]any{"profiles": []any{}, "lists": []any{}, "presets": []any{}}, nil
}
func (f *fakeV3Backend) DeleteFilteringProfile(r *http.Request) (map[string]any, error) {
	return map[string]any{"deleted": true}, nil
}
func (f *fakeV3Backend) ImportFilteringAllowlist(r *http.Request) (map[string]any, error) {
	return map[string]any{"source": map[string]any{"id": "al_test"}}, nil
}
func (f *fakeV3Backend) DeleteFilteringAllowlist(r *http.Request) (map[string]any, error) {
	return map[string]any{"deleted": true}, nil
}
func (f *fakeV3Backend) ToggleFilteringAllowlist(r *http.Request) (map[string]any, error) {
	return map[string]any{"enabled": true}, nil
}
func (f *fakeV3Backend) FilterProfileExists(id string) bool { return true }

func TestV3ClientDTOIncludesDefaultEgress(t *testing.T) {
	dto := v3ViewToDTO(service.ClientView{Client: database.Client{
		ID:            "c1",
		Name:          "Alex",
		DefaultEgress: "egress:egress-abc",
	}})
	if dto.DefaultEgress != "egress:egress-abc" {
		t.Fatalf("default_egress = %q, want the stored value", dto.DefaultEgress)
	}
}

func TestV3_ClientDevicesListAndRename(t *testing.T) {
	apiInst, _, _, cleanup := setupTestAPI(t)
	defer cleanup()
	mux := http.NewServeMux()
	apiInst.RegisterRoutes(mux)
	key := "digitdns_live_testkey123"

	client, err := apiInst.clients.ProvisionClient(service.CreateClientRequest{
		Name:           "LAN",
		IPs:            []string{"192.168.90.0/24"},
		DeviceTracking: service.DeviceTrackingManual,
	})
	if err != nil {
		t.Fatalf("ProvisionClient: %v", err)
	}

	w := v3Request(mux, http.MethodPost, "/api/v3/clients/"+client.ID+"/devices/name", key,
		map[string]any{"ip": "192.168.90.19", "name": "MacBook"})
	if w.Code != http.StatusOK {
		t.Fatalf("rename device = %d — %s", w.Code, w.Body.String())
	}

	w = v3Request(mux, http.MethodPost, "/api/v3/clients/"+client.ID+"/devices/profile", key,
		map[string]any{"ip": "192.168.90.19", "profile": "none"})
	if w.Code != http.StatusOK {
		t.Fatalf("device profile = %d — %s", w.Code, w.Body.String())
	}

	w = v3Request(mux, http.MethodGet, "/api/v3/clients/"+client.ID+"/devices?range=24h", key, nil)
	if w.Code != http.StatusOK {
		t.Fatalf("devices = %d — %s", w.Code, w.Body.String())
	}
	if !bytes.Contains(w.Body.Bytes(), []byte(`"profile":"none"`)) {
		t.Fatalf("device profile missing from roster: %s", w.Body.String())
	}
	var body struct {
		Eligible bool   `json:"eligible"`
		Tracking string `json:"tracking"`
		Devices  []struct {
			IP   string `json:"ip"`
			Name string `json:"name"`
		} `json:"devices"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if !body.Eligible || body.Tracking != service.DeviceTrackingManual {
		t.Errorf("eligible/tracking = %v/%q", body.Eligible, body.Tracking)
	}
	if len(body.Devices) != 1 || body.Devices[0].IP != "192.168.90.19" || body.Devices[0].Name != "MacBook" {
		t.Errorf("devices = %+v, want the named device", body.Devices)
	}
}
