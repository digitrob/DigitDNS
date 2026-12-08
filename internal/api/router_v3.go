// API v3: the full-parity contract.
//
// v1 grew by accretion and v2 redesigned the client/policy core, but neither
// reaches the whole dashboard: TLS/ACME issuance, subscription settings, 2FA
// enrollment, custom groups, self-update, diagnostics-target management and the
// live log stream were only ever reachable from the session-authenticated panel.
// v3 exists so the forthcoming Android companion app — and any other operator
// tool — can drive every capability the dashboard exposes, without a browser.
//
// Auth is the one place v3 makes a genuinely new promise. v1 and v2 accept the
// master REST key and nothing else; the dashboard accepts a dashboard session
// and nothing else. v3 accepts both, so a companion app can log in with the
// operator's username and password (plus a TOTP code when two-factor is on) and
// hold a real, revocable session — the same digitdns_session_ token the panel
// mints — while existing scripts keep using the key unchanged.
//
// v3 keeps every v2 convention, so a caller that learned v2 already knows v3:
//   - errors are RFC 9457 application/problem+json;
//   - lists answer {items, next_cursor} with a bounded limit;
//   - resource DTOs use symmetric field names;
//   - sub-resource verbs are POST /{resource}/{id}/actions/{action};
//   - unknown JSON fields are refused.
//
// The dashboard-coupled features are delegated to the web layer through
// V3Backend rather than re-implemented: one implementation per feature means
// the REST answer can never drift from the button it mirrors.
package api

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"

	"digitdns/internal/httpx"
	"digitdns/internal/netutil"
	"digitdns/internal/service"
	"digitdns/internal/version"
)

// peerIP is the immediate transport peer, deliberately not the forwarded client:
// an exposure rule must judge the connection, not a header a caller controls.
func peerIP(r *http.Request) string { return netutil.PeerIP(r) }

// V3Backend exposes the dashboard-coupled operations v3 needs but this package
// cannot import the web layer to reach. Every method is the web server's own
// handler logic, so the REST surface and the panel cannot disagree about what a
// save or an issuance means. The web server implements this and injects it via
// SetV3Backend; when it is nil (bare harnesses) the routes that depend on it
// answer 503 rather than pretending the feature exists.
type V3Backend interface {
	// Login verifies a username/password/TOTP triple through the same KDF gate,
	// lockout tracker and replay guard the dashboard login uses, and mints a
	// digitdns_session_ token on success. err is non-nil on any failure; the
	// returned bool reports whether the failure was "second factor required".
	Login(r *http.Request, username, password, code string) (token string, twoFactorRequired bool, err error)
	// PairExchange consumes a one-time phone-pairing ticket and returns a session
	// plus the connection coordinates to save. Unauthenticated by design: the
	// ticket is the credential.
	PairExchange(r *http.Request, ticket, device string) (map[string]any, error)
	// Logout revokes the presented session token.
	Logout(token string)
	// AuthSnapshot returns the read-only auth state (2FA on/off/enrolling).
	AuthSnapshot() map[string]any
	// Setup2FA/Enable2FA/Disable2FA mirror the dashboard enrollment endpoints.
	Setup2FA(r *http.Request, username, currentPassword string) (map[string]any, error)
	Enable2FA(r *http.Request, username, currentPassword, code string) (map[string]any, error)
	Disable2FA(r *http.Request, username, currentPassword, code string) (map[string]any, error)
	// Cancel2FA discards an enrollment that was started but never confirmed.
	Cancel2FA(r *http.Request) (map[string]any, error)
	// Unlock clears login lockouts (empty ip clears all).
	Unlock(r *http.Request, ip string) (map[string]any, error)
	// SSETicket mints a one-time stream ticket bound to the caller's session key.
	SSETicket(sessionKey string) (map[string]any, error)
	// TicketAuthorized reports whether the request carries a live, unconsumed
	// one-time stream ticket (the ?ticket= EventSource path).
	TicketAuthorized(r *http.Request) bool

	// Config / settings.
	Config() map[string]any
	AccessConfig() map[string]any
	SaveAccess(r *http.Request, body map[string]any) (map[string]any, error)
	Rules() map[string]any
	SaveRules(r *http.Request, body map[string]any) (map[string]any, error)
	// AdGuard coverage sync. The web layer owns parsing and rule application;
	// the router only authenticates, decodes and delegates. Every method returns
	// data-only DTOs so a source URL's credentials and pasted config never enter
	// an error message.
	AdGuardSyncSources() (any, error)
	SaveAdGuardSyncSource(r *http.Request, body map[string]any) (any, error)
	DeleteAdGuardSyncSource(id string) (any, error)
	RefreshAdGuardSyncSource(r *http.Request, id string) (any, error)
	ExportAdGuardSyncSource(id string) (any, error)
	PreviewAdGuardSync(r *http.Request, body map[string]any) (any, error)
	ApplyAdGuardSync(r *http.Request, body map[string]any) (any, error)
	Settings() (map[string]any, error)
	SaveSettings(r *http.Request, body map[string]any) (map[string]any, error)
	TransportSettings() (map[string]any, error)
	SaveTransportSettings(r *http.Request, body map[string]any) (map[string]any, error)
	RegenerateAPIKey(r *http.Request, currentPassword, code string) (map[string]any, error)
	RegenerateAdminPath(r *http.Request, confirm bool) (map[string]any, error)
	Subscription() map[string]any
	SaveSubscription(r *http.Request, body map[string]any) (map[string]any, error)
	// GeoIP database status and a manual refresh (the same download the daily
	// loop performs). Both are admin-only.
	GeoIPStatus() (map[string]any, error)
	GeoIPUpdate(r *http.Request) (map[string]any, error)

	// TLS / ACME.
	IssueTLS(r *http.Request, body map[string]any) (map[string]any, error)
	TLSCertDetails() map[string]any
	InstallTLSCert(r *http.Request, body map[string]any) (map[string]any, error)
	TLSAutoRenew(r *http.Request, body map[string]any) (map[string]any, error)
	ACMEStatus() map[string]any

	// Why-blocked explanation for one domain and optional client IP.
	Explain(domain, clientIP, qtype string) (map[string]any, error)
	// Optional persistent query history.
	QueryLog(r *http.Request) (map[string]any, error)
	QueryLogSettings() map[string]any
	SaveQueryLogSettings(r *http.Request, body map[string]any) (map[string]any, error)
	ClearQueryLog() error
	// Alert configuration and delivery test.
	AlertSettings() (map[string]any, error)
	SaveAlertSettings(r *http.Request, body map[string]any) (map[string]any, error)
	TestAlerts(r *http.Request) (map[string]any, error)
	// Diagnostics targets (the run itself is data-only and lives in the router).
	DiagnosticsTargets() map[string]any
	AddDiagnosticsTarget(r *http.Request, body map[string]any) (map[string]any, error)
	DeleteDiagnosticsTarget(r *http.Request, host string) (map[string]any, error)

	// Custom groups.
	CustomGroups() ([]map[string]any, error)
	CreateCustomGroup(r *http.Request, body map[string]any) (map[string]any, error)
	UpdateCustomGroup(r *http.Request, id string, body map[string]any) (map[string]any, error)
	DeleteCustomGroup(r *http.Request, id string) (map[string]any, error)

	// Relay agents. The clear key is returned only on create/rotate and through
	// AgentKey, never from the list.
	Agents() ([]map[string]any, error)
	CreateAgent(r *http.Request, body map[string]any) (map[string]any, error)
	UpdateAgent(r *http.Request, id string, body map[string]any) (map[string]any, error)
	DeleteAgent(r *http.Request, id string) (map[string]any, error)
	SetAgentEnabled(r *http.Request, id string, enabled bool) (map[string]any, error)
	RotateAgentKey(r *http.Request, id string) (map[string]any, error)
	AgentKey(r *http.Request, id string) (map[string]any, error)
	TestAgent(r *http.Request, id string) (map[string]any, error)

	// Hub-side egresses. Secrets (SOCKS5 password, WireGuard private key) are
	// accepted on write and never returned; the DTO reports *_set booleans.
	Egresses() ([]map[string]any, error)
	CreateEgress(r *http.Request, body map[string]any) (map[string]any, error)
	UpdateEgress(r *http.Request, id string, body map[string]any) (map[string]any, error)
	DeleteEgress(r *http.Request, id string) (map[string]any, error)
	SetEgressEnabled(r *http.Request, id string, enabled bool) (map[string]any, error)
	TestEgress(r *http.Request, id string) (map[string]any, error)

	// Engine switch and the bounded system log tail.
	EngineStatus() map[string]any
	SaveEngine(r *http.Request, body map[string]any) (map[string]any, error)
	SystemLog(limit int) (map[string]any, error)
	RelayMode() map[string]any
	SaveRelayMode(r *http.Request, body map[string]any) (map[string]any, error)
	SetRelayModeGlobal(r *http.Request, body map[string]any) (map[string]any, error)
	TestRelayMode(r *http.Request) (map[string]any, error)
	TestRelayModeHub(r *http.Request, id string) (map[string]any, error)

	// Self-update.
	UpdateCheck(r *http.Request) (map[string]any, error)
	UpdateApply(r *http.Request) (map[string]any, error)
	UpdateStatus() map[string]any
	UpdateMode(r *http.Request) (map[string]any, error)

	// IconSearch proxies the icon repository's search so the companion app can
	// offer the same choices as the dashboard with either credential mode.
	IconSearch(r *http.Request) (map[string]any, error)

	// Benchmark kick-off.
	Benchmark() (map[string]any, error)

	// PersistUpstreams writes the pool's current list into the DNS settings.
	// The v3 router mutates the pool directly; without this the settings view
	// (and the resolution card's encrypted gate) would keep the old list until a
	// restart. Returning an error must leave the pool untouched.
	PersistUpstreams(list []string) error

	// ResolutionSettings and SaveResolution mirror the dashboard's resolution
	// defaults and per-domain overrides. They live on the v3 router so a client
	// using the master API key can reach them: the panel's session-only gate
	// answers 401 to that credential.
	ResolutionSettings() (map[string]any, error)
	SaveResolution(r *http.Request, body map[string]any) (map[string]any, error)
	RunAdaptive() (map[string]any, error)

	// DnssecSettings and SaveDnssecSettings mirror the dashboard's startup-only
	// DNSSEC policy and trust-anchor list. Like resolution, they are mounted on
	// v3 because the companion app may authenticate with the master API key.
	DnssecSettings() (map[string]any, error)
	SaveDnssecSettings(r *http.Request, body map[string]any) (map[string]any, error)

	// ProxyLeakSettings and SaveProxyLeakSettings mirror the dashboard's live
	// proxy leak guard. The companion app may authenticate with the master API
	// key, so these live on v3 for the same reason as the DNSSEC pair.
	ProxyLeakSettings() (map[string]any, error)
	SaveProxyLeakSettings(r *http.Request, body map[string]any) (map[string]any, error)

	// Filtering status, settings and blocklists. These delegate to the dashboard
	// handlers so the REST view and the Ad Blocking page cannot disagree about a
	// list's state or a settings save. The list-add request is passed through
	// untouched so its 20 MB upload limit stays in force.
	FilteringStatus(r *http.Request) (map[string]any, error)
	SaveFilteringSettings(r *http.Request) (map[string]any, error)
	RefreshFiltering(r *http.Request) (map[string]any, error)
	FilteringPresets(r *http.Request) (map[string]any, error)
	FilterTest(r *http.Request) (map[string]any, error)
	AddFilteringList(r *http.Request) (map[string]any, error)
	FilteringListItem(r *http.Request, rest string) (map[string]any, error)
	FilteringProfiles(r *http.Request) (map[string]any, error)
	DeleteFilteringProfile(r *http.Request) (map[string]any, error)
	ImportFilteringAllowlist(r *http.Request) (map[string]any, error)
	DeleteFilteringAllowlist(r *http.Request) (map[string]any, error)
	ToggleFilteringAllowlist(r *http.Request) (map[string]any, error)
	FilterProfileExists(id string) bool
}

// SetV3Backend attaches the dashboard-coupled backend for the v3 routes. Called
// by the web server right after NewAPI, like SetTOTPGate.
func (a *API) SetV3Backend(b V3Backend) {
	a.v3Backend = b
}

// RegisterRoutesV3 attaches the /api/v3 endpoints. Every route is behind
// SecurityMiddlewareV3 except version (BindGate only) and login (BindGate +
// the backend's own lockout handling); SSE additionally accepts ?ticket=.
func (a *API) RegisterRoutesV3(mux *http.ServeMux) {
	mux.HandleFunc("/api/v3/version", a.BindGate(a.handleV3Version))
	mux.HandleFunc("/api/v3/status", a.SecurityMiddlewareV3(a.handleV3Status))

	// Auth.
	mux.HandleFunc("/api/v3/auth/login", a.BindGate(a.handleV3Login))
	mux.HandleFunc("/api/v3/auth/pair/exchange", a.BindGate(a.handleV3PairExchange))
	mux.HandleFunc("/api/v3/auth/logout", a.SecurityMiddlewareV3(a.handleV3Logout))
	mux.HandleFunc("/api/v3/auth/me", a.SecurityMiddlewareV3(a.handleV3Me))
	mux.HandleFunc("/api/v3/auth/unlock", a.SecurityMiddlewareV3MasterKey(a.handleV3Unlock))
	mux.HandleFunc("/api/v3/auth/2fa/status", a.SecurityMiddlewareV3(a.handleV32FAStatus))
	mux.HandleFunc("/api/v3/auth/2fa/setup", a.SecurityMiddlewareV3(a.handleV32FASetup))
	mux.HandleFunc("/api/v3/auth/2fa/enable", a.SecurityMiddlewareV3(a.handleV32FAEnable))
	mux.HandleFunc("/api/v3/auth/2fa/disable", a.SecurityMiddlewareV3(a.handleV32FADisable))
	mux.HandleFunc("/api/v3/auth/2fa/cancel", a.SecurityMiddlewareV3(a.handleV32FACancel))
	mux.HandleFunc("/api/v3/auth/sse-ticket", a.SecurityMiddlewareV3(a.handleV3SSETicket))

	// Clients.
	mux.HandleFunc("/api/v3/clients", a.SecurityMiddlewareV3(a.handleV3Clients))
	mux.HandleFunc("/api/v3/clients/query_counts", a.SecurityMiddlewareV3(a.handleV3ClientsQueryCounts))
	mux.HandleFunc("/api/v3/clients/", a.SecurityMiddlewareV3(a.handleV3ClientItem))

	// Policies & custom groups.
	mux.HandleFunc("/api/v3/policies", a.SecurityMiddlewareV3(a.handleV3Policies))
	mux.HandleFunc("/api/v3/custom-groups", a.SecurityMiddlewareV3(a.handleV3CustomGroups))
	mux.HandleFunc("/api/v3/custom-groups/", a.SecurityMiddlewareV3(a.handleV3CustomGroupItem))

	// Relay agents. The collection is GET/POST; the item is PUT/DELETE plus the
	// key/enable/disable/rotate-key/test actions.
	mux.HandleFunc("/api/v3/agents", a.SecurityMiddlewareV3(a.handleV3Agents))
	mux.HandleFunc("/api/v3/agents/", a.SecurityMiddlewareV3(a.handleV3AgentItem))

	// Hub-side egress options (SOCKS5 and WireGuard).
	mux.HandleFunc("/api/v3/egresses", a.SecurityMiddlewareV3(a.handleV3Egresses))
	mux.HandleFunc("/api/v3/egresses/", a.SecurityMiddlewareV3(a.handleV3EgressItem))

	// Global engine switch and the in-process system log tail.
	mux.HandleFunc("/api/v3/engine", a.SecurityMiddlewareV3(a.handleV3Engine))
	mux.HandleFunc("/api/v3/system-log", a.SecurityMiddlewareV3(a.handleV3SystemLog))
	mux.HandleFunc("/api/v3/relay-mode", a.SecurityMiddlewareV3(a.handleV3RelayMode))
	mux.HandleFunc("/api/v3/relay-mode/test", a.SecurityMiddlewareV3(a.handleV3RelayModeTest))
	mux.HandleFunc("/api/v3/relay-mode/global", a.SecurityMiddlewareV3(a.handleV3RelayModeGlobal))
	// Android targets a specific hub with POST /{id}/test. A prefix handler is
	// needed because Go's ServeMux cannot express a wildcard segment in a literal
	// pattern; the exact routes above still win over this one.
	mux.HandleFunc("/api/v3/relay-mode/", a.SecurityMiddlewareV3(a.handleV3RelayModeItem))

	// Rules & access.
	mux.HandleFunc("/api/v3/rules", a.SecurityMiddlewareV3(a.handleV3Rules))
	mux.HandleFunc("/api/v3/access", a.SecurityMiddlewareV3(a.handleV3Access))
	mux.HandleFunc("/api/v3/access/mode", a.SecurityMiddlewareV3(a.handleV3AccessMode))

	// AdGuard ↔ DigitDNS coverage sync. The first version is dashboard-facing;
	// the companion app can consume the same DTOs when it grows a sync screen.
	mux.HandleFunc("/api/v3/sync/adguard/sources", a.SecurityMiddlewareV3(a.handleV3AdGuardSources))
	mux.HandleFunc("/api/v3/sync/adguard/sources/", a.SecurityMiddlewareV3(a.handleV3AdGuardSourceItem))
	mux.HandleFunc("/api/v3/sync/adguard/preview", a.SecurityMiddlewareV3(a.handleV3AdGuardPreview))
	mux.HandleFunc("/api/v3/sync/adguard/apply", a.SecurityMiddlewareV3(a.handleV3AdGuardApply))

	// Upstreams.
	mux.HandleFunc("/api/v3/upstreams", a.SecurityMiddlewareV3(a.handleV3Upstreams))
	mux.HandleFunc("/api/v3/upstreams/stats", a.SecurityMiddlewareV3(a.handleV3UpstreamStats))
	mux.HandleFunc("/api/v3/upstreams/presets", a.SecurityMiddlewareV3(a.handleV3UpstreamPresets))
	mux.HandleFunc("/api/v3/upstreams/", a.SecurityMiddlewareV3(a.handleV3UpstreamItem))

	// Ad blocking / blocklists.
	mux.HandleFunc("/api/v3/filtering", a.SecurityMiddlewareV3(a.handleV3Filtering))
	mux.HandleFunc("/api/v3/filtering/settings", a.SecurityMiddlewareV3(a.handleV3FilteringSettings))
	mux.HandleFunc("/api/v3/filtering/refresh", a.SecurityMiddlewareV3(a.handleV3FilteringRefresh))
	mux.HandleFunc("/api/v3/filtering/presets", a.SecurityMiddlewareV3(a.handleV3FilteringPresets))
	mux.HandleFunc("/api/v3/filter/test", a.SecurityMiddlewareV3(a.handleV3FilterTest))
	mux.HandleFunc("/api/v3/icons/search", a.SecurityMiddlewareV3(a.handleV3IconSearch))
	mux.HandleFunc("/api/v3/filtering/lists", a.SecurityMiddlewareV3(a.handleV3FilteringLists))
	mux.HandleFunc("/api/v3/filtering/lists/", a.SecurityMiddlewareV3(a.handleV3FilteringListItem))
	mux.HandleFunc("/api/v3/filtering/profiles", a.SecurityMiddlewareV3(a.handleV3FilteringProfiles))
	mux.HandleFunc("/api/v3/filtering/profiles/delete", a.SecurityMiddlewareV3(a.handleV3FilteringProfileDelete))
	mux.HandleFunc("/api/v3/filtering/allowlist/import", a.SecurityMiddlewareV3(a.handleV3FilteringAllowlistImport))
	mux.HandleFunc("/api/v3/filtering/allowlist/delete", a.SecurityMiddlewareV3(a.handleV3FilteringAllowlistDelete))
	mux.HandleFunc("/api/v3/filtering/allowlist/toggle", a.SecurityMiddlewareV3(a.handleV3FilteringAllowlistToggle))

	// Settings.
	mux.HandleFunc("/api/v3/settings", a.SecurityMiddlewareV3(a.handleV3Settings))
	mux.HandleFunc("/api/v3/settings/resolution", a.SecurityMiddlewareV3(a.handleV3Resolution))
	mux.HandleFunc("/api/v3/settings/resolution/run-adaptive", a.SecurityMiddlewareV3(a.handleV3AdaptiveRun))
	mux.HandleFunc("/api/v3/settings/dnssec", a.SecurityMiddlewareV3(a.handleV3DnssecSettings))
	mux.HandleFunc("/api/v3/settings/transports", a.SecurityMiddlewareV3(a.handleV3TransportSettings))
	mux.HandleFunc("/api/v3/settings/proxy-leak", a.SecurityMiddlewareV3(a.handleV3ProxyLeakSettings))
	mux.HandleFunc("/api/v3/settings/subscription", a.SecurityMiddlewareV3(a.handleV3Subscription))
	mux.HandleFunc("/api/v3/settings/regenerate-api-key", a.SecurityMiddlewareV3(a.handleV3RegenerateAPIKey))
	mux.HandleFunc("/api/v3/settings/regenerate-admin-path", a.SecurityMiddlewareV3(a.handleV3RegenerateAdminPath))
	mux.HandleFunc("/api/v3/settings/geoip", a.SecurityMiddlewareV3(a.handleV3GeoIPStatus))
	mux.HandleFunc("/api/v3/settings/geoip/update", a.SecurityMiddlewareV3(a.handleV3GeoIPUpdate))

	// TLS / ACME.
	mux.HandleFunc("/api/v3/tls/issue", a.SecurityMiddlewareV3(a.handleV3TLSIssue))
	mux.HandleFunc("/api/v3/tls/cert", a.SecurityMiddlewareV3(a.handleV3TLSCert))
	mux.HandleFunc("/api/v3/tls/auto-renew", a.SecurityMiddlewareV3(a.handleV3TLSAutoRenew))
	mux.HandleFunc("/api/v3/tls/acme/status", a.SecurityMiddlewareV3(a.handleV3ACMEStatus))

	// Stats & live stream.
	mux.HandleFunc("/api/v3/stats", a.SecurityMiddlewareV3(a.handleV3Stats))
	mux.HandleFunc("/api/v3/stats/summary", a.SecurityMiddlewareV3(a.handleV3StatsSummary))
	mux.HandleFunc("/api/v3/stats/series", a.SecurityMiddlewareV3(a.handleV3StatsSeries))
	mux.HandleFunc("/api/v3/stats/top", a.SecurityMiddlewareV3(a.handleV3StatsTop))
	mux.HandleFunc("/api/v3/stats/history", a.SecurityMiddlewareV3(a.handleV3StatsHistory))
	mux.HandleFunc("/api/v3/stats/export", a.SecurityMiddlewareV3(a.handleV3StatsExport))
	mux.HandleFunc("/api/v3/stats/settings", a.SecurityMiddlewareV3(a.handleV3StatsSettings))
	mux.HandleFunc("/api/v3/events/stream", a.SecurityMiddlewareV3Stream(a.handleV3Stream))

	// Diagnostics.
	mux.HandleFunc("/api/v3/diagnostics/targets", a.SecurityMiddlewareV3(a.handleV3DiagnosticsTargets))
	mux.HandleFunc("/api/v3/diagnostics/run", a.SecurityMiddlewareV3(a.handleV3DiagnosticsRun))
	mux.HandleFunc("/api/v3/explain", a.SecurityMiddlewareV3(a.handleV3Explain))
	mux.HandleFunc("/api/v3/alerts", a.SecurityMiddlewareV3(a.handleV3Alerts))
	mux.HandleFunc("/api/v3/alerts/test", a.SecurityMiddlewareV3(a.handleV3AlertsTest))
	mux.HandleFunc("/api/v3/query-log", a.SecurityMiddlewareV3(a.handleV3QueryLog))
	mux.HandleFunc("/api/v3/query-log/settings", a.SecurityMiddlewareV3(a.handleV3QueryLogSettings))
	mux.HandleFunc("/api/v3/query-log/clear", a.SecurityMiddlewareV3(a.handleV3QueryLogClear))

	// Cache, config & self-update.
	mux.HandleFunc("/api/v3/cache/flush", a.SecurityMiddlewareV3(a.handleV3FlushCache))
	mux.HandleFunc("/api/v3/config", a.SecurityMiddlewareV3(a.handleV3Config))
	mux.HandleFunc("/api/v3/benchmark", a.SecurityMiddlewareV3(a.handleV3Benchmark))
	mux.HandleFunc("/api/v3/update/check", a.SecurityMiddlewareV3(a.handleV3UpdateCheck))
	mux.HandleFunc("/api/v3/update/apply", a.SecurityMiddlewareV3(a.handleV3UpdateApply))
	mux.HandleFunc("/api/v3/update/status", a.SecurityMiddlewareV3(a.handleV3UpdateStatus))
	mux.HandleFunc("/api/v3/update/mode", a.SecurityMiddlewareV3(a.handleV3UpdateMode))

	// Docs.
	mux.HandleFunc("/api/v3/docs", a.BindGateDocs(a.handleDocsV3))
	mux.HandleFunc("/api/v3/openapi.json", a.BindGateDocs(a.handleOpenAPIV3))
}

// SecurityMiddlewareV3 is the v3 auth gate: the same APIBind exposure rule v2
// enforces, then a credential that is either the master REST key OR a live
// dashboard session. That union is the whole point of v3 — a companion app holds
// a session, a script holds the key, and both reach the same routes.
func (a *API) SecurityMiddlewareV3(next http.HandlerFunc) http.HandlerFunc {
	return a.securityV3(next, false, false)
}

// SecurityMiddlewareV3MasterKey is the recovery variant mounted on exactly one
// route — /auth/unlock — the lockout lifeline: an operator locked out of login
// must still be able to clear the lockout with the master key, or a
// fat-fingered password would be permanent short of an SSH restart. It is the
// same reachability rule the dashboard's requireAuthWithMasterKey applies.
func (a *API) SecurityMiddlewareV3MasterKey(next http.HandlerFunc) http.HandlerFunc {
	return a.securityV3(next, true, false)
}

// SecurityMiddlewareV3Stream is SecurityMiddlewareV3 plus ?ticket=, which only
// EventSource needs because it cannot send headers.
func (a *API) SecurityMiddlewareV3Stream(next http.HandlerFunc) http.HandlerFunc {
	return a.securityV3(next, false, true)
}

func (a *API) securityV3(next http.HandlerFunc, allowMasterKey, allowTicket bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Access-Control-Allow-Origin", "*")
		w.Header().Set("Access-Control-Allow-Methods", "GET, POST, PUT, PATCH, DELETE, OPTIONS")
		w.Header().Set("Access-Control-Allow-Headers", "Content-Type, Authorization, X-API-Key")

		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusOK)
			return
		}

		if list, single := a.settings.GetAPIExposure(); !apiExposureAllows(list, single, peerIP(r)) {
			httpx.WriteJSONError(w, http.StatusForbidden,
				"REST API is not exposed to this address. Set api_bind to 0.0.0.0 or a matching IP/CIDR in Settings to allow remote access.")
			return
		}

		if allowTicket && a.v3Backend != nil && a.v3Backend.TicketAuthorized(r) {
			next(w, r)
			return
		}

		token := bearerToken(r)
		if token == "" {
			writeProblemAt(w, r, http.StatusUnauthorized, "unauthorized", "Unauthorized: provide the API key or a dashboard session token")
			return
		}
		if !a.v3Authorized(token, allowMasterKey) {
			writeProblemAt(w, r, http.StatusUnauthorized, "unauthorized", "Unauthorized: invalid or expired credential")
			return
		}
		next(w, r)
	}
}

// v3Authorized reports whether a token is acceptable on a v3 route: a live
// dashboard session always, and the master REST key unless the route is
// session-only. The key comparison is constant-time via the settings helper.
func (a *API) v3Authorized(token string, allowMasterKey bool) bool {
	if a.sessions != nil && a.sessions.Validate(token) {
		return true
	}
	if strings.HasPrefix(token, service.SessionTokenPrefix) {
		// A session-shaped token that is not live is never the master key.
		return false
	}
	// The master key is accepted wherever a script is the caller. Unlock keeps
	// it too (allowMasterKey is true there and this path already accepts it).
	return a.masterKeyMatches(token)
}

// handleV3Version carries the build metadata and the contract version.
func (a *API) handleV3Version(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		httpx.WriteMethodNotAllowed(w, "GET, HEAD")
		return
	}
	w.Header().Set("Content-Type", "application/json")
	info := version.Get()
	_ = json.NewEncoder(w).Encode(map[string]any{
		"version":     info.Version,
		"display":     info.Display,
		"hash":        info.Hash,
		"commit":      info.Commit,
		"api":         "v3",
		"api_version": "3.1",
	})
}

func (a *API) handleV3Status(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		writeProblemAt(w, r, http.StatusMethodNotAllowed, "method_not_allowed", "GET or HEAD only")
		return
	}
	stats := a.stats.GetLiveStats()
	publicIP, apiBind := a.settings.Endpoint()
	list, single := a.settings.GetAPIExposure()
	_ = json.NewEncoder(w).Encode(map[string]any{
		"status":        "healthy",
		"version":       version.Get(),
		"telemetry":     stats,
		"public_ip":     publicIP,
		"api_bind":      apiBind,
		"api_bind_list": list,
		"api_exposure":  apiExposureLabel(list, single),
	})
}

// v3Limit reads and validates the bounded pagination window. It returns the
// limit, the resolved start offset and whether the caller asked for a page at
// all. It mirrors the v2 contract exactly (v2LimitMax / v2LimitDefault).
func v3Limit(r *http.Request) (limit, start int, errDetail string) {
	limit = v2LimitDefault
	if raw := strings.TrimSpace(r.URL.Query().Get("limit")); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 1 {
			return 0, 0, "limit must be a positive integer"
		}
		if n > v2LimitMax {
			return 0, 0, "limit must be at most " + strconv.Itoa(v2LimitMax)
		}
		limit = n
	}
	if cursor := strings.TrimSpace(r.URL.Query().Get("cursor")); cursor != "" {
		n, err := strconv.Atoi(cursor)
		if err != nil || n < 0 {
			return 0, 0, "cursor is not valid"
		}
		start = n
	}
	return limit, start, ""
}

// v3Body reads the request body as a generic JSON object for the routes that
// forward to the web backend, which owns its own field validation. The 1 MiB
// cap matches the dashboard's maxRequestBody.
func v3Body(r *http.Request) (map[string]any, bool) {
	r.Body = http.MaxBytesReader(nil, r.Body, 1<<20)
	var body map[string]any
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		return nil, false
	}
	return body, true
}

// v3BackendUnavailable answers every backend-dependent route when the web layer
// did not inject a backend (a bare test harness). A 503 is honest: the feature
// exists in the contract but is not wired in this build.
func v3BackendUnavailable(w http.ResponseWriter, r *http.Request) bool {
	writeProblemAt(w, r, http.StatusServiceUnavailable, "unavailable", "this operation is unavailable in this build")
	return false
}

// Sentinel errors a V3Backend implementation may return to steer the problem
// status. They wrap no domain error — the web layer maps its own errors onto
// these before returning, so the router stays ignorant of web/database types.
// They are exported so the web backend can reference them.
var (
	ErrV3Unauthorized = errors.New("unauthorized")
	ErrV3NotFound     = errors.New("not found")
	ErrV3Conflict     = errors.New("conflict")
	ErrV3Unavailable  = errors.New("unavailable")
)

// V3Error wraps a message with one of the sentinel categories so a backend can
// return a precise status without importing anything from this package's
// problem helpers.
func V3Error(kind error, msg string) error { return fmt.Errorf("%w: %s", kind, msg) }

// errorsIs reports whether err wraps target.
func errorsIs(err, target error) bool { return errors.Is(err, target) }

// aliases keep the handler-file references readable.
var (
	errV3Unauthorized = ErrV3Unauthorized
	errV3NotFound     = ErrV3NotFound
	errV3Conflict     = ErrV3Conflict
	errV3Unavailable  = ErrV3Unavailable
)
