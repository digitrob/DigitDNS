package database

import (
	"digitdns/internal/core/resolution"
	"slices"
	"sync"
	"time"
)

// Client represents a subscriber account with UUID, strict 1-IP binding, traffic limit and expiration.
type Client struct {
	ID               string    `json:"id"`
	UUID             string    `json:"uuid"`
	Name             string    `json:"name"`
	Token            string    `json:"token"`
	AllowedIPs       []string  `json:"allowed_ips"`
	TrafficLimitGB   float64   `json:"traffic_limit_gb"` // 0 = Unlimited
	TrafficUsedBytes uint64    `json:"traffic_used_bytes"`
	ExpiresAt        time.Time `json:"expires_at"`
	CreatedAt        time.Time `json:"created_at"`
	LastSeen         time.Time `json:"last_seen"`
	TotalQueries     uint64    `json:"total_queries"`
	Enabled          bool      `json:"enabled"`
	Note             string    `json:"note"`
	CustomPolicies   []string  `json:"custom_policies"` // empty = inherit global policies
	// DefaultEgress is where this account's proxied names exit when neither a
	// domain override nor a service default names a target. Empty means this
	// server; otherwise an agent ID or "egress:<id>".
	DefaultEgress string `json:"default_egress,omitempty"`

	// MaxDevices is how many source IPs this subscription may hold at once
	// (v2.5). The registration path evicts the oldest bound address when a new
	// one arrives past a positive limit. -1 means unlimited, 0 is the legacy
	// value for one device, and any positive integer is accepted.
	MaxDevices int `json:"max_devices,omitempty"`

	// DeviceTracking is the per-account LAN device policy: "", "off", "auto" or
	// "manual". Empty means the service's default (auto for a small LAN, off for a
	// single address or a large range). DeviceNames maps a device's source IP to
	// the operator's friendly name; only explicitly named devices get an entry.
	DeviceTracking string            `json:"device_tracking,omitempty"`
	DeviceNames    map[string]string `json:"device_names,omitempty"`
	// DeviceKinds maps a LAN device IP to its pictogram key (pc, laptop, phone,
	// ...). Only an explicit choice gets an entry; a missing key falls back to
	// the generic device icon. Sealed like DeviceNames: an address plus its type
	// still describes a household device.
	DeviceKinds map[string]string `json:"device_kinds,omitempty"`
	// FilterProfileID is the account-level adblock policy. Empty means Default.
	FilterProfileID string `json:"filter_profile_id,omitempty"`
	// DeviceProfiles maps a LAN device IP to a FilterProfileID override. A
	// missing or empty entry inherits FilterProfileID.
	DeviceProfiles map[string]string `json:"device_profiles,omitempty"`
	// Icon is the pictogram shown beside this account in the Users roster. It is
	// a catalog key (user, phone, laptop, ...), not personal data, so it is kept
	// in the clear beside FilterProfileID. Empty means the default person icon.
	Icon string `json:"icon,omitempty"`

	// RegisterSecret is the second credential the subscriber's IP-registration
	// API (/ip/<token>) demands on top of the token in the path (v2.1.0 Phase B,
	// Mantis C-03). The token travels inside a link that gets pasted into group
	// chats and unfurled by crawlers; the secret travels out-of-band — shown to
	// the operator at creation and regenerable from the panel — so a leaked link
	// alone can read the portal but can never move the account's allowed
	// address. Encrypted at rest beside the token.
	//
	// A record written before this field existed decodes with "", and the
	// client service backfills one at startup (ClientService.ensureRegisterSecrets).
	RegisterSecret string `json:"register_secret"`

	// TrafficResetCycle turns the quota into a recurring allowance instead of a
	// one-off one: "" never resets, and "daily", "weekly" and "monthly" return the
	// usage counter to zero at each boundary. Every account written before this
	// field existed decodes with the empty string, which is exactly the behaviour
	// it already had, so no stored record has to be rewritten.
	TrafficResetCycle string `json:"traffic_reset_cycle"`

	// TrafficResetAnchor is the fixed origin the cycle is measured from, and it is
	// never moved. Boundaries are computed as anchor-plus-N-periods rather than by
	// advancing a mutable "last reset" timestamp, because a monthly cycle anchored
	// on the 31st has to fall back to the 28th in February and then return to the
	// 31st in March. Moving the anchor to each clamped date would make that
	// fallback permanent: a subscription sold on the 31st would renew three days
	// earlier every year, and the subscriber would lose those days for good.
	TrafficResetAnchor time.Time `json:"traffic_reset_anchor"`

	// TrafficResetCount is how many boundaries have been crossed. It is the cycle
	// index the anchor arithmetic needs, and it doubles as the figure that lets the
	// panel say a quota is recurring rather than spent.
	TrafficResetCount uint64 `json:"traffic_reset_count"`

	// TrafficPrevCycleBytes is what the cycle that just ended consumed, kept so a
	// subscriber can be shown last month beside this month without the daemon
	// storing a usage history per account.
	TrafficPrevCycleBytes uint64 `json:"traffic_prev_cycle_bytes"`
}

// Policy is one stored rule entry: a key plus the domains it carries.
type Policy struct {
	Key           string   `json:"key"`      // e.g. "custom_proxied", "custom_blocked"
	Name          string   `json:"name"`     // optional display label
	Category      string   `json:"category"` // optional grouping; "custom" for the built-in lists
	Enabled       bool     `json:"enabled"`
	CustomDomains []string `json:"custom_domains"` // the domains this entry carries
}

// DNSAnswer is one record from a resolver's answer section. Type is the RR
// mnemonic ("A", "AAAA", "CNAME", ...), Value is the record data rendered the way
// dig prints it, and TTL is the record's remaining time to live in seconds.
type DNSAnswer struct {
	Type  string `json:"type"`
	Value string `json:"value"`
	TTL   uint32 `json:"ttl"`
	// Country is the ISO 3166-1 alpha-2 country of an A/AAAA record's address,
	// resolved from the local GeoIP database when one is installed. It is empty
	// for non-address records, private or unresolvable addresses, and installs
	// without a database, so a consumer that ignores it sees the old payload.
	Country string `json:"country,omitempty"`
}

// QueryLogItem represents a real-time DNS telemetry record
type QueryLogItem struct {
	ID          uint64    `json:"id"`
	Timestamp   time.Time `json:"timestamp"`
	ClientIP    string    `json:"client_ip"`
	AccountName string    `json:"account_name"`
	// DeviceName is the operator's friendly name for this account's LAN device,
	// when one is configured for the source address. Empty for accounts without
	// device naming, and the panel falls back to the account name.
	DeviceName  string  `json:"device_name,omitempty"`
	Protocol    string  `json:"protocol"` // "UDP", "TCP", "DoT", "DoH"
	Domain      string  `json:"domain"`
	RuleMatched string  `json:"rule_matched"` // e.g. "Riot Games", "Direct", "Block"
	Action      string  `json:"action"`       // "PROXY", "DIRECT", "BLOCK"
	LatencyMs   float64 `json:"latency_ms"`
	Cached      bool    `json:"cached"`
	// QType and Rcode are the DNS question type and response code. They are
	// omitted when zero so existing live-log consumers keep their shape; the
	// aggregate stats reader treats zero as UNKNOWN/NOERROR.
	QType uint16 `json:"qtype,omitempty"`
	Rcode int    `json:"rcode,omitempty"`
	// Answers is the resolver's answer section in wire order — the CNAME chain
	// followed by the address records — with each record's TTL. Empty for
	// NXDOMAIN, a block, or a cache miss with no address answer. Omitted from
	// JSON when empty so existing consumers see no change.
	Answers []DNSAnswer `json:"answers,omitempty"`
	// ResolvedIPs is the A/AAAA subset of Answers, kept for consumers that only
	// want addresses. Omitted from JSON when nil.
	ResolvedIPs []string `json:"resolved_ips,omitempty"`
	// Upstream is the resolver that produced the answer: empty for a blocked,
	// proxied or locally-answered name, "cache" for a RAM hit, and the racer's
	// winning address otherwise. Omitted from JSON when empty so existing
	// consumers see no change.
	Upstream string `json:"upstream,omitempty"`
	// UpstreamProtocol is how that resolver was queried (UDP/TCP/DoT/DoH/DoQ/
	// DoH3/DNSCrypt), derived from the winning address. Empty when no upstream
	// answered (cache, blocked, proxied or local), in which case a client should
	// fall back to Protocol — the client-facing transport.
	UpstreamProtocol string `json:"upstream_protocol,omitempty"`
	// MatchedPattern is the rule pattern that decided the action: the exact host,
	// or "*.base" when a wildcard matched. Empty for the built-in direct fallback
	// and the early refusal paths.
	MatchedPattern string `json:"matched_pattern,omitempty"`
	// RelayAgent* describe a proxied query answered with a geo agent's address.
	// They stay empty for the local relay, so existing consumers see no change.
	RelayAgentID   string `json:"relay_agent_id,omitempty"`
	RelayAgentName string `json:"relay_agent_name,omitempty"`
	RelayCountry   string `json:"relay_country,omitempty"`

	// RelayEgress* describe a query routed through a hub-side egress. The
	// client reached the hub; only the outbound dial used SOCKS5 or WireGuard.
	RelayEgressID   string `json:"relay_egress_id,omitempty"`
	RelayEgressName string `json:"relay_egress_name,omitempty"`
	RelayEgressKind string `json:"relay_egress_kind,omitempty"`
	// RelayFallbackReason explains why a proxied name did not use its assigned
	// egress (for example, it was offline or fail-closed).
	RelayFallbackReason string `json:"relay_fallback_reason,omitempty"`
}

// ServerSettings holds core daemon & network binding settings.
//
// One instance is shared by pointer between main, the DNS handler, the web panel,
// the REST API and the TUI, and six of its fields are rewritten while the daemon
// is serving requests. Those six are guarded by mu and must be reached through the
// accessors in settings_access.go — see the comment there for why a plain field
// read is not safe. BindHost and WebPort are fixed at startup and may be read
// directly.
type ServerSettings struct {
	// mu guards the fields mutated at runtime: PublicIP, PublicIPv6,
	// ProxyIPv6Enabled, APIBind, APIKey, AdminUsername, AdminPassword and
	// AdminPasswordWeak. It is unexported, so encoding/json skips it and it never
	// reaches the database record.
	mu sync.RWMutex

	PublicIP string `json:"public_ip"`
	// PublicIPv6 is the server's reachable IPv6, used for proxied AAAA answers
	// when ProxyIPv6Enabled is true. Empty keeps the IPv4-forcing behaviour:
	// AAAA on a proxied name is sunk so the client uses the A record. Set it only
	// when the SNI proxy is actually reachable over IPv6.
	PublicIPv6 string `json:"public_ipv6"`
	// ProxyIPv6Enabled turns IPv6 advertising for proxied names on or off. It is
	// live. While false, proxied AAAA answers are withheld and the HTTPS/SVCB
	// sink is forced even if proxy leak protection was explicitly disabled, so a
	// client cannot learn or reach an origin over IPv6.
	ProxyIPv6Enabled bool   `json:"proxy_ipv6_enabled"`
	BindHost         string `json:"bind_host"`
	WebPort          int    `json:"web_port"`
	// PanelExposure records how the first-run wizard deliberately exposed the
	// dashboard: "" or "loopback" keeps the fail-closed loopback policy,
	// "public-http" is an explicit operator choice from the wizard, and a
	// configured TLS domain still forces HTTPS.
	PanelExposure string `json:"panel_exposure,omitempty"`
	AdminUsername string `json:"admin_username"`

	// AdminPassword holds a PBKDF2-HMAC-SHA256 verifier in the encoded form
	// produced by crypto.HashPassword, never the plaintext. Records written by
	// releases before v1.5.0 hold plaintext; main.go converts them in place on
	// the next start, so both forms must be assumed on read.
	AdminPassword string `json:"admin_password"`

	// AdminPasswordWeak records that the password in force was accepted before
	// the current strength policy existed (or came from a config file that
	// bypasses it). Once hashed, the password itself can no longer be inspected,
	// so this flag is what tells the dashboard to keep asking for a replacement.
	AdminPasswordWeak bool `json:"admin_password_weak"`

	APIKey  string `json:"api_key"`
	APIBind string `json:"api_bind"` // "127.0.0.1" (default) or "0.0.0.0" or "100.64.0.0/10" (CIDR)

	// APIBindList is the multi-CIDR successor to APIBind (v3.1.0): an ordered set
	// of rules, any one of which may admit a REST peer. When it is non-empty it
	// takes precedence over the single APIBind field, which is kept beside it so a
	// record written by an older release still gates correctly and so a rollback to
	// a pre-v3.1.0 binary keeps working — that binary ignores this field and reads
	// APIBind, so a downgrade narrows access to the last single rule rather than
	// dropping the gate entirely. netutil.ParseAPIBindList owns the meaning.
	APIBindList []string `json:"api_bind_list"`

	// AdminPath is a randomly generated hexadecimal string that obscures the admin
	// interface to reduce casual discovery. Exactly 16 lowercase hex characters.
	// Generated once on first run and persisted; regenerable via Settings.
	// Empty string indicates not yet generated (first-boot state).
	AdminPath string `json:"admin_path"`

	// SessionIdleMinutes is the dashboard session idle timeout in minutes
	// (Phase D). The default 15 matches the panel's flowchart contract; the
	// accessor clamps the stored value into [5, 1440] so a hand-edited config
	// cannot disable the timeout entirely. Zero means "not configured" and
	// keeps the default — a settings record from before this field existed
	// decodes with it, which is exactly the pre-existing behaviour.
	SessionIdleMinutes int `json:"session_idle_minutes"`

	// HideLANReverseLogs suppresses private reverse-DNS noise (RFC1918, CGNAT,
	// loopback, link-local and IPv6 ULA/link-local) from the in-memory system-log
	// view and export. The raw log buffer is untouched, so the setting only
	// changes what the diagnostics surfaces show.
	HideLANReverseLogs bool `json:"hide_lan_reverse_logs,omitempty"`

	// TrustedProxyCIDRs is the operator-declared list of proxy addresses (single
	// IPs or CIDR blocks) that may set X-Forwarded-For/X-Real-IP on behalf of a
	// client. Empty means headers are NEVER trusted and every client is its
	// immediate peer — the fail-closed default (v2.1.0 remediation A-01: private
	// ranges alone are not trustworthy, since a compromised private hop could
	// otherwise rewrite the address the lockout, rate limiter, DoH access and
	// portal binding all key on).
	TrustedProxyCIDRs []string `json:"trusted_proxy_cidrs"`
}

// DNSSettings holds DNS server parameters.
//
// CacheSize and ServeStaleSeconds are startup-only: main.go passes CacheSize to
// cache.NewCache and ServeStaleSeconds to Cache.SetStaleWindow once, during boot,
// and nothing re-applies either afterwards. Editing them in config.json therefore
// takes effect on the next restart. Nothing exposes them for live editing — the
// dashboard has no field for either, and the only DNS mutation the API offers is
// adding or removing an upstream — so there is no request that silently answers
// 200 for a change the resolver never picks up. A future handler that writes them
// has to resize the cache and reset the stale window itself, or say out loud that
// a restart is needed.
type DNSSettings struct {
	Enabled bool `json:"enabled"`
	Port    int  `json:"port"`
	// EngineDisabled turns the DNS policy engine off without stopping the
	// resolver. When true, queries bypass custom records, the rule matcher
	// (block/proxy/direct), service/agent assignments and ad blocking, and are
	// answered directly from the upstream pool. Access control and quota still
	// apply. The negative form keeps the zero value "engine on" for every
	// database written before the switch existed.
	EngineDisabled bool `json:"engine_disabled"`
	// Plain DNS and DoH are on unless explicitly disabled, so old records and
	// the zero value keep serving after an upgrade. The API exposes the
	// positive enabled form.
	PlainDNSDisabled bool `json:"plain_dns_disabled"`
	DoHDisabled      bool `json:"doh_disabled"`
	DoTPort          int  `json:"dot_port"`
	DoHPort          int  `json:"doh_port"`
	// Client-facing QUIC transports. Both are opt-in: a fresh install keeps
	// only UDP/TCP, DoT and DoH until the operator enables them. DoQAuth is
	// "ip" (client allowlist) or "sni-token" (the leftmost SNI label names a
	// token; the certificate must cover the token hostnames).
	DoQEnabled     bool   `json:"doq_enabled"`
	DoQPort        int    `json:"doq_port"`
	DoQAuth        string `json:"doq_auth"`
	DoQTokenDomain string `json:"doq_token_domain"`
	DoH3Enabled    bool   `json:"doh3_enabled"`
	// DoH3Disabled is the negative form of the DoH3 switch. It is the
	// authoritative value: zero keeps DoH3 on for every record written before
	// the switch existed, while an explicit save can turn it off. DoH3 also
	// requires DoH, so DoHDisabled wins over this field.
	DoH3Disabled bool `json:"doh3_disabled"`
	// DNSCrypt is the third opt-in client transport. Its provider/resolver keys
	// live in the separate "dnscrypt" setting; these fields carry only the
	// operator-visible policy.
	DNSCryptEnabled      bool   `json:"dnscrypt_enabled"`
	DNSCryptPort         int    `json:"dnscrypt_port"`
	DNSCryptProviderName string `json:"dnscrypt_provider_name"`
	// DoT stays on unless explicitly disabled. The stored field is negative so
	// every pre-existing database, and the Go zero value, keeps serving DoT
	// after an upgrade; the API exposes the positive dot_enabled form.
	DoTDisabled bool `json:"dot_disabled"`
	// DoT authentication: "ip" (the client allowlist) or "sni-token".
	DoTAuth        string   `json:"dot_auth"`
	DoTTokenDomain string   `json:"dot_token_domain"`
	DoTTokens      []string `json:"dot_tokens"`
	// mTLS is an additional listener gate for DoT/DoH/DoQ. DoH enforces it only
	// on /dns-query so the subscriber portal on the same listener stays reachable.
	MTLSEnabled bool     `json:"mtls_enabled"`
	MTLSCAPEM   string   `json:"mtls_ca_pem"`
	Upstreams   []string `json:"upstreams"`
	// BootstrapDNS resolves encrypted upstream hostnames (DoH/DoT/DoQ/DoH3).
	// Empty uses the system resolver, which loops when the box points at itself.
	BootstrapDNS []string `json:"bootstrap_dns,omitempty"`
	// FallbackDNS is a last-resort plain-DNS pool. It is consulted only after
	// every eligible primary resolver failed, including an explicit single-server
	// pin. Empty keeps the historical behaviour: retry the pool.
	FallbackDNS []string `json:"fallback_dns,omitempty"`
	// KeepWarmMode selects which encrypted upstream connections the background
	// loop refreshes: "off", "active", "active_next" (default) or "all".
	KeepWarmMode string `json:"keep_warm_mode,omitempty"`
	// KeepWarmSeconds is the refresh interval. Zero uses the built-in 20 s.
	KeepWarmSeconds int `json:"keep_warm_seconds,omitempty"`
	// HedgeMode tunes the Adaptive hedge delay: "balanced" (default) or
	// "aggressive". The actual delay is derived from the active resolver's own
	// median, so this is a policy hint rather than a fixed number.
	HedgeMode string `json:"hedge_mode,omitempty"`
	// CircuitCooldownSeconds is how long a resolver that failed repeatedly is
	// skipped before it is probed again. Zero uses the built-in 30 s.
	CircuitCooldownSeconds int `json:"circuit_cooldown_seconds,omitempty"`
	// WarmCacheDisabled is the negative form of "warm the cache on startup", so
	// records written before the setting existed keep the recommended default.
	WarmCacheDisabled bool `json:"warm_cache_disabled,omitempty"`
	// WarmCacheTop is how many popular names from history are pre-resolved.
	// Zero uses the built-in 100; the aggregate store caps a Top query at 100.
	WarmCacheTop  int           `json:"warm_cache_top,omitempty"`
	CacheSize     int           `json:"cache_size"`
	CacheMinTTL   uint32        `json:"cache_min_ttl"`
	CacheMaxTTL   uint32        `json:"cache_max_ttl"`
	QueryTimeout  time.Duration `json:"query_timeout"`
	FastestRacing bool          `json:"fastest_racing"`
	ECSClientIP   string        `json:"ecs_client_ip"`

	// ServeStaleSeconds is how long past its expiry an answer may still be served
	// while a fresh one is fetched behind it (RFC 8767). Zero turns serve-stale off
	// and leaves prefetch running. Read once at startup — see the type comment.
	//
	// This key is new in v1.5.0. GetSetting unmarshals into an already-populated
	// struct, so a "dns" record written by an older release simply has no such key
	// and the built-in default survives — nothing needs converting on disk, and a
	// stored 0 means an operator turned the feature off rather than "never set".
	ServeStaleSeconds uint32 `json:"serve_stale_seconds"`

	// DNSSECValidation turns on full chain validation in the hub. False keeps the
	// historical behaviour (the upstream's AD bit is passed through); true makes
	// this server walk DS/DNSKEY to the root, verify answer signatures and NSEC/
	// NSEC3 denial proofs, set AD only on validated data, and answer SERVFAIL for
	// a bogus zone. It is read once at startup, so a change needs a restart.
	DNSSECValidation bool `json:"dnssec_validation"`

	// DNSSECTrustAnchors overrides the built-in IANA root trust anchors. Each
	// entry is a DS or DNSKEY record in zone-file form. Empty uses the built-in
	// anchors, which is what almost every deployment should do.
	DNSSECTrustAnchors []string `json:"dnssec_trust_anchors,omitempty"`

	// ProxyLeakProtection withholds HTTPS and SVCB answers for proxied names.
	// Those records can advertise QUIC and the origin's real IPv4/IPv6 hints,
	// letting a browser bypass the SNI relay. It is enabled by default; a record
	// written before this field existed decodes with the built-in true default
	// when the daemon loads it, so only an explicit false disables the guard.
	ProxyLeakProtection bool `json:"proxy_leak_protection"`

	// Transport is the global transport choice: "any", "encrypted"
	// (DoT/DoH/DoQ/DoH3/DNSCrypt) or "regular" (plain UDP/TCP). A per-domain
	// profile can override it. Empty means "any".
	Transport string `json:"transport,omitempty"`
	// Transports is the authoritative global protocol set (plain, dot, doh,
	// doh3, doq, dnscrypt). Transport above is the legacy single-value spelling
	// kept for older clients and derived from this set on every save.
	Transports []string `json:"resolution_transports,omitempty"`
	// EncryptedOnly is the pre-transport switch. It is read for records written
	// by 3.4.11 and earlier and rewritten as Transport on the next save.
	EncryptedOnly bool `json:"encrypted_only,omitempty"`
	// DefaultUpstream pins resolution to one resolver for every name without a
	// profile. Empty means "use the configured pool".
	DefaultUpstream string `json:"resolution_default_upstream,omitempty"`
	// DefaultStrategy is the global resolution strategy. Empty is the legacy
	// form and reads as the adaptive default; explicit choices are preserved.
	DefaultStrategy string `json:"resolution_default_strategy,omitempty"`
	// AdaptiveIntervalMinutes is how often the Adaptive strategy re-benchmarks
	// the pool. It is only meaningful while DefaultStrategy is "adaptive".
	AdaptiveIntervalMinutes int `json:"resolution_adaptive_interval_minutes,omitempty"`
	// AdaptiveLastRun, AdaptiveCurrent and the two result fields are the
	// scheduler's persisted state. Storing them means a restart does not
	// re-benchmark immediately or forget which resolver is in use.
	AdaptiveLastRun       string  `json:"resolution_adaptive_last_run,omitempty"`
	AdaptiveCurrent       string  `json:"resolution_adaptive_current,omitempty"`
	AdaptiveLastLatencyMs float64 `json:"resolution_adaptive_last_latency_ms,omitempty"`
	AdaptiveLastNote      string  `json:"resolution_adaptive_last_note,omitempty"`
	// Profiles carries the per-domain resolution overrides, limited to names in
	// the proxied lists. A missing map means every name follows the defaults.
	Profiles map[string]resolution.Profile `json:"resolution_profiles,omitempty"`
	// LocalZones forward LAN suffixes (home.arpa, lan, private reverse zones) to
	// the router that owns the DHCP leases. They are checked before Profiles and
	// never fall back to the public pool.
	LocalZones []resolution.LocalZone `json:"resolution_local_zones,omitempty"`
}

// DNSCryptSettings is the persisted key material for the DNSCrypt server. It is
// stored separately from the "dns" policy record so the dashboard view can read
// the policy without ever decoding the provider private key. The database layer
// encrypts setting values with the master key.
type DNSCryptSettings struct {
	ProviderName string `json:"provider_name"`
	PublicKey    string `json:"public_key"`
	PrivateKey   string `json:"private_key"`
	ResolverPk   string `json:"resolver_public"`
	ResolverSk   string `json:"resolver_secret"`
	EsVersion    int    `json:"es_version"`
	CertNotAfter int64  `json:"cert_not_after"`
}

// Bounds for the advanced upstream settings. They are deliberately narrow: a
// keep-warm loop or a benchmark is real network traffic, and a free-form value
// would let an operator turn either into a query amplifier.
const (
	DefaultKeepWarmSeconds        = 20
	MinKeepWarmSeconds            = 5
	MaxKeepWarmSeconds            = 600
	DefaultCircuitCooldownSeconds = 30
	MinCircuitCooldownSeconds     = 5
	MaxCircuitCooldownSeconds     = 300
	DefaultWarmCacheTop           = 100
	MinWarmCacheTop               = 1
	MaxWarmCacheTop               = 100 // aggregate.Top's own limit
	DefaultFallbackMax            = 8
)

// EffectiveKeepWarmMode maps the stored value onto an offered scope. Empty is
// the recommended active-plus-next default.
func (s DNSSettings) EffectiveKeepWarmMode() string {
	return resolution.NormalizeKeepWarm(s.KeepWarmMode)
}

// EffectiveKeepWarmSeconds bounds the stored interval, using 20 s when unset.
func (s DNSSettings) EffectiveKeepWarmSeconds() int {
	return clampSeconds(s.KeepWarmSeconds, DefaultKeepWarmSeconds, MinKeepWarmSeconds, MaxKeepWarmSeconds)
}

// EffectiveHedgeMode maps the stored value onto an offered mode.
func (s DNSSettings) EffectiveHedgeMode() string {
	return resolution.NormalizeHedge(s.HedgeMode)
}

// EffectiveCircuitCooldownSeconds bounds the stored cooldown, using 30 s when
// unset.
func (s DNSSettings) EffectiveCircuitCooldownSeconds() int {
	return clampSeconds(s.CircuitCooldownSeconds, DefaultCircuitCooldownSeconds, MinCircuitCooldownSeconds, MaxCircuitCooldownSeconds)
}

// EffectiveWarmCacheTop bounds how many popular names are warmed at startup.
func (s DNSSettings) EffectiveWarmCacheTop() int {
	n := s.WarmCacheTop
	if n <= 0 {
		return DefaultWarmCacheTop
	}
	if n < MinWarmCacheTop {
		return MinWarmCacheTop
	}
	if n > MaxWarmCacheTop {
		return MaxWarmCacheTop
	}
	return n
}

// WarmCacheOnStart reports the positive form of the startup cache warm switch.
func (s DNSSettings) WarmCacheOnStart() bool {
	return !s.WarmCacheDisabled
}

func clampSeconds(value, def, min, max int) int {
	if value <= 0 {
		return def
	}
	if value < min {
		return min
	}
	if value > max {
		return max
	}
	return value
}

// DoH3Active reports whether HTTP/3 is actually served. DoH3 shares the DoH
// listener, so a disabled DoH listener also means no DoH3, regardless of the
// dedicated switch.
func (s DNSSettings) DoH3Active() bool {
	return !s.DoHDisabled && !s.DoH3Disabled
}

// EffectiveTransport collapses the legacy encrypted_only switch into the
// transport choice. An empty Transport plus EncryptedOnly=false reads as "any",
// which is exactly the pre-3.4.12 behaviour.
func (s DNSSettings) EffectiveTransport() string {
	if s.Transport != "" {
		return resolution.NormalizeTransport(s.Transport)
	}
	if s.EncryptedOnly {
		return resolution.TransportEncrypted
	}
	return resolution.TransportAny
}

// NormalizeResolution rewrites retired strategy spellings and fills the
// adaptive interval default. It reports whether anything changed so the caller
// can persist the migrated record once instead of rewriting it on every boot.
func (s *DNSSettings) NormalizeResolution() bool {
	if s == nil {
		return false
	}
	changed := false
	normalized := resolution.NormalizeStrategy(s.DefaultStrategy)
	if normalized != s.DefaultStrategy {
		s.DefaultStrategy = normalized
		changed = true
	}
	if s.DefaultStrategy == resolution.StrategyAdaptive {
		interval := resolution.NormalizeAdaptiveInterval(s.AdaptiveIntervalMinutes)
		if interval != s.AdaptiveIntervalMinutes {
			s.AdaptiveIntervalMinutes = interval
			changed = true
		}
	}
	transports := s.Transports
	if len(transports) == 0 {
		transports = resolution.ProtocolsForTransport(s.EffectiveTransport())
	}
	normalizedTransports := resolution.NormalizeProtocols(transports)
	if !slices.Equal(normalizedTransports, s.Transports) {
		s.Transports = normalizedTransports
		changed = true
	}
	legacyTransport := resolution.LegacyTransportFor(normalizedTransports)
	if s.Transport != legacyTransport {
		s.Transport = legacyTransport
		changed = true
	}
	encryptedOnly := legacyTransport == resolution.TransportEncrypted
	if s.EncryptedOnly != encryptedOnly {
		s.EncryptedOnly = encryptedOnly
		changed = true
	}
	for key, profile := range s.Profiles {
		normalizedProfile := resolution.NormalizeProfileStrategy(profile.Strategy)
		if normalizedProfile != profile.Strategy {
			profile.Strategy = normalizedProfile
			s.Profiles[key] = profile
			changed = true
		}
	}
	return changed
}

// SNIProxySettings holds reverse proxy and fragmentation parameters
type SNIProxySettings struct {
	Enabled   bool `json:"enabled"`
	HTTPPort  int  `json:"http_port"`
	HTTPSPort int  `json:"https_port"`

	// GameChatTLSPort / GameChatXMPPPort / RiotRTMPort / RiotPatcherPort are
	// the four extra listeners the relay opens for games whose control traffic
	// rides a non-443 port (XMPP chat, Riot's RTM and patcher). They were
	// hardcoded literals until v2.2.0; the values here are the historical
	// defaults so an existing config keeps its ports. Zero disables a listener
	// individually — the same convention HTTPPort already had.
	GameChatTLSPort  int `json:"game_chat_tls_port"`
	GameChatXMPPPort int `json:"game_chat_xmpp_port"`
	RiotRTMPort      int `json:"riot_rtm_port"`
	RiotPatcherPort  int `json:"riot_patcher_port"`

	Timeout             time.Duration `json:"timeout"`
	EnableFragmentation bool          `json:"enable_fragmentation"`
	FragmentSize        int           `json:"fragment_size"`
	FragmentDelayMs     int           `json:"fragment_delay_ms"`

	// ResolveServers pins the nameservers the relay resolves target hostnames
	// with. Empty means "race the host's own resolv.conf entries", which is the
	// right default on a clean host. A configured list is for a box whose
	// resolv.conf carries a dead stub (a Tailscale node with DNS disabled) or a
	// resolver the operator does not want on the relay path. All entries are
	// queried concurrently and the first answer wins.
	ResolveServers []string `json:"resolve_servers,omitempty"`

	// QUICRejectDisabled is the negative form of the fast-fail QUIC responder.
	// The relay speaks TCP only, so a client that resolves a proxied name to this
	// server and then opens QUIC to the same address waits for a handshake that
	// can never complete. Answering its first packet with a Version Negotiation
	// packet that lists no version the client supports makes it abandon QUIC at
	// once and retry over TCP through the relay, instead of stalling until the
	// firewall or its own timeout gives up.
	//
	// Inverted so the zero value — every record written before this field
	// existed — keeps the guard on. Disabling it is the explicit opt-out for a
	// host that runs a real HTTP/3 service on the same port.
	QUICRejectDisabled bool `json:"quic_reject_disabled,omitempty"`
}

// QUICRejectEnabled reports whether the relay should answer QUIC attempts with
// a fast-fail Version Negotiation packet.
func (s SNIProxySettings) QUICRejectEnabled() bool {
	return !s.QUICRejectDisabled
}

// TLSSettings holds the custom domain and the ACME (Let's Encrypt) contact.
//
// Domain and Email are rewritten while the daemon is serving, by /api/tls/issue,
// and read from other goroutines: /api/config and /api/status serialise them into
// responses. They are guarded by mu and must be reached through the accessors in
// tls_access.go — see the note at the top of settings_access.go for why a plain
// field read of a string another goroutine may be writing is not safe. CertPath,
// KeyPath and AutoRenewACME are fixed at startup and may be read directly.
type TLSSettings struct {
	// mu guards Domain, Email, DoTDomain and NoDotAutoRenewACME. It is
	// unexported, so encoding/json skips it and it never reaches the stored
	// record.
	mu sync.RWMutex

	Domain        string `json:"domain"`
	Email         string `json:"email"` // ACME registration contact (certbot -m)
	CertPath      string `json:"cert_path"`
	KeyPath       string `json:"key_path"`
	AutoRenewACME bool   `json:"auto_renew_acme"`

	// DoTDomain is the custom hostname the DoT (853) and DoH (8443) listeners
	// serve a certificate for, when they should not ride the panel domain —
	// typically the name subscribers type into Android's Private DNS field.
	// Empty means "use the panel domain" (v2.2.0). Guarded by mu like Domain:
	// /api/tls/issue rewrites it while the daemon serves.
	DoTDomain string `json:"dot_domain"`

	// NoDotAutoRenewACME opts the DoH/DoT certificate out of the daily
	// renewal loop. It is inverted — false, the zero value and the value
	// every record written before this field existed decodes to, means
	// renewal keeps running — so adding the field changed no behaviour for
	// existing installs. Guarded by mu like Domain: the dashboard's
	// auto-renew toggle rewrites it while the daemon serves.
	NoDotAutoRenewACME bool `json:"no_dot_auto_renew_acme"`

	// NoPanelAutoRenewACME is the same inverted switch for the admin panel's
	// own certificate. Zero keeps the historical always-renew behaviour.
	NoPanelAutoRenewACME bool `json:"no_panel_auto_renew_acme"`

	// PanelHTTPS makes the dashboard listener serve TLS instead of plain HTTP on
	// WebPort. It is fixed at startup (it therefore sits outside mu, like the
	// certificate paths) and a restart is what makes a toggle take effect.
	PanelHTTPS bool `json:"panel_https"`
	// RedirectPort, when non-zero, binds an extra plain-HTTP listener that
	// answers GET/HEAD with a redirect to the HTTPS panel. Zero disables it. The
	// value is the literal port alongside the panel listener, so 80 is the
	// natural choice on a host where the SNI relay does not own it.
	RedirectPort int `json:"redirect_port"`
}

// DiagnosticTarget is one operator-defined endpoint the Diagnostic Suite
// dials. Name is the operator's label; Host is the address the probe connects to,
// either a bare host (which the runner widens to :443) or an explicit host:port.
// The list is wholly operator-owned — v3.1.0 removed the built-in game presets —
// so the operator measures the routes they actually care about.
type DiagnosticTarget struct {
	Name string `json:"name"`
	Host string `json:"host"`
}

// DiagnosticSettings holds the operator's diagnostic endpoints (v3.1.0). It is a
// standalone settings record (key "diagnostics") rather than a ServerSettings
// field because the target list is read and rewritten on its own from the
// dashboard, with no coupling to the REST gate or the credential fields.
//
// Targets is rewritten while the daemon serves — the dashboard adds and removes
// endpoints, and a run reads the list to dial it — so it is guarded by mu and
// reached through the accessors in diagnostics_access.go. Copying the slice on
// every accessor is deliberate: a caller that ranged over the live slice while a
// save replaced it would otherwise dial a half-written list.
type DiagnosticSettings struct {
	mu      sync.RWMutex
	Targets []DiagnosticTarget `json:"targets"`
}

// SubscriptionSettings describes the public subscriber surface (v2.1): the
// origin subscriber links are built from, the title the portal shows, and the
// certificate material to use when that origin is not the panel's own.
//
// In this build the subscription pages are served by the panel listener with
// host-aware routing (the plan's preferred mode: no duplicate binds, no second
// certificate to rotate unless the operator chooses a different domain). The
// Domain/Port/CertPath fields therefore describe the origin that generated
// links advertise, and — when it differs from the panel's — the certificate
// that origin must present. Every field is displayable; none is a secret.
type SubscriptionSettings struct {
	// mu guards every field: any of them can be rewritten by a settings
	// handler while portal pages are being rendered, and the same tearing
	// argument as settings_access.go applies to each string.
	mu sync.RWMutex

	// Enabled turns the whole subscriber surface off: the portal routes answer
	// with the same 404 an unknown path gets, and no link is generated. A
	// reseller who stops selling can retire the pages without tearing down DNS.
	Enabled bool `json:"enabled"`

	// ListenIP is reserved for a future dedicated listener. Empty means "share
	// the panel listener", which is the only mode this build implements.
	ListenIP string `json:"listen_ip"`

	// Domain is the hostname subscriber links are built from. Empty falls back
	// to the panel's TLS domain, then to the public IP.
	Domain string `json:"domain"`

	// Port is the port subscriber links advertise. It is the panel port in this
	// build; a distinct value is stored so the settings UI can already collect
	// the operator's intent before a dedicated listener exists.
	Port int `json:"port"`

	// URIPath is the mount point of the portal pages. "/sub" is the default and
	// the only value this build serves: /sub/<token> and /ip/<token> are fixed
	// routes with years of subscriber links behind them. The field exists so a
	// future custom mount migrates without another schema change.
	URIPath string `json:"uri_path"`

	// Title is the brand line on the portal. Default "DigitDNS".
	Title string `json:"title"`

	// ThemeCSS is the operator's stylesheet injected after the built-in portal
	// CSS. Bounded and sanitised on save (Phase 7); empty means none.
	ThemeCSS string `json:"theme_css"`

	// ThemeCSSSource selects where the portal's custom CSS comes from (v2.4):
	// "" or "inline" uses ThemeCSS above; "local" reads ThemeCSSPath off the
	// server's disk and inlines it; "url" emits a <link> to ThemeCSSURL that the
	// subscriber's browser fetches. The three are mutually exclusive.
	ThemeCSSSource string `json:"theme_css_source"`
	// ThemeCSSPath is a server-local CSS file (e.g. /root/css/sub.css), read
	// only, used when ThemeCSSSource is "local".
	ThemeCSSPath string `json:"theme_css_path"`
	// ThemeCSSURL is an http(s) stylesheet URL the browser loads directly, used
	// when ThemeCSSSource is "url".
	ThemeCSSURL string `json:"theme_css_url"`

	// CertPath/KeyPath name the certificate pair for a subscription origin that
	// is NOT the panel's. Ignored while UsePanelCertificate is true.
	CertPath string `json:"cert_path"`
	KeyPath  string `json:"key_path"`

	// UsePanelCertificate is the default mode: the subscription origin is the
	// panel origin, panel domain and panel certificate included.
	UsePanelCertificate bool `json:"use_panel_certificate"`

	// PortExplicit records that the operator deliberately set a portal port
	// of their own. The dashboard sets it whenever a save names a port that
	// is neither 0 nor the panel's current port, and clears it when the port
	// returns to the panel's. The boot-time port-drift repair and the live
	// panel-port copy-follow read this: a stale seeded copy of the panel port
	// must follow the panel when it moves, but a port the operator chose must
	// survive it. Records written before the field existed decode as false —
	// seeded behaviour — which is the correct reading for everything except
	// pre-marker deliberate ports, and one re-save of the card marks those
	// permanently.
	PortExplicit bool `json:"port_explicit"`

	// NoAutoRenewACME opts the subscription origin's certificate out of the
	// daily renewal loop. Inverted like TLSSettings.NoDotAutoRenewACME: the
	// zero value — and every record written before this field existed —
	// decodes to false, which keeps renewal running, so no migration is
	// needed to preserve the always-renew behaviour this build shipped with.
	// Guarded by mu: the settings card's toggle rewrites it while the daemon
	// serves.
	NoAutoRenewACME bool `json:"no_auto_renew_acme"`
}
