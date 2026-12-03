package service

import (
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"net"
	"slices"
	"strings"
	"sync"
	"time"

	"digitdns/internal/database"
)

// ErrInvalidIP reports an address that an operator typed or pasted and that is not
// an IP at all. It is a sentinel so a handler can answer 400 rather than 500: bad
// input is not a server fault, and a 500 tells the dashboard to say "the server
// failed" when the honest answer is "that is not an address".
var ErrInvalidIP = errors.New("invalid IP address")

// ErrDuplicateIPConflict is database.ErrDuplicateIPConflict re-exported: the
// portal API answers it with 409 and never deactivates either account (C-04).
var ErrDuplicateIPConflict = database.ErrDuplicateIPConflict

// ErrInvalidTrafficCycle reports a quota cycle this daemon does not implement. It
// is a sentinel for the same reason ErrInvalidIP is: a rejected value the operator
// typed is a 400, and silently reading an unknown cycle as "never reset" would sell
// a recurring quota that never recurs.
var ErrInvalidTrafficCycle = errors.New("invalid traffic reset cycle")

// normalizeAllowedIP validates an operator-supplied address and returns it in the
// one form the resolver can actually match.
//
// Access control here is a string lookup for the common case, not an address
// comparison: indexLocked keys ipMap by this exact value and IsIPAllowed looks up
// the address the listener reports, which is always Go's canonical net.IP.String()
// form. Anything stored in another form silently whitelists nobody — and until now
// nothing checked, so " 203.0.113.9" with a pasted space, "::FFFF:203.0.113.9" in
// upper case, or the typo "203.0.113.999" were all accepted and displayed in the
// panel as the client's allowed IP while that client went on being refused. The
// operator's only symptom was a subscriber who could not resolve, with the
// dashboard insisting their address was whitelisted.
//
// A CIDR block ("203.0.113.0/24") is also accepted (v3.1.0) and stored in the
// canonical network form net.ParseCIDR returns, so the prefix match IsIPAllowed
// performs and the string the panel shows always agree.
//
// An empty string is valid and means "no address on file": both UpdateClient and
// SetClientIP use it to clear the list.
func normalizeAllowedIP(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", nil
	}
	// "203.0.113.9:53" and "[2001:db8::1]:853" are what an address looks like when
	// it is copied out of a log line, so take the host half rather than refusing it.
	if host, _, err := net.SplitHostPort(trimmed); err == nil && host != "" {
		trimmed = host
	}
	trimmed = strings.Trim(trimmed, "[]")
	if strings.Contains(trimmed, "/") {
		_, network, err := net.ParseCIDR(trimmed)
		if err != nil {
			return "", fmt.Errorf("%w: %q", ErrInvalidIP, raw)
		}
		return network.String(), nil
	}
	ip := net.ParseIP(trimmed)
	if ip == nil {
		return "", fmt.Errorf("%w: %q", ErrInvalidIP, raw)
	}
	// String() collapses a v4-mapped v6 address to its dotted quad, which is what a
	// dual-stack listener reports for an IPv4 peer, so no separate To4 branch is
	// needed to make the two sides agree.
	return ip.String(), nil
}

// isCIDRString reports whether a stored allowed-address entry is a prefix rather
// than a single host. Every CIDR normalizeAllowedIP writes carries a "/", and no
// canonical bare address does, so a substring test is exact.
func isCIDRString(s string) bool { return strings.Contains(s, "/") }

// hostAllowedIPs reports how many entries count toward MaxDevices: the bare host
// addresses, excluding operator CIDRs (v3.1.0). CIDRs name whole networks an
// operator attached, not the subscriber's own devices, so they are exempt from
// the device cap by decision.
func hostAllowedIPs(ips []string) []string {
	out := make([]string, 0, len(ips))
	for _, ip := range ips {
		if ip != "" && !isCIDRString(ip) {
			out = append(out, ip)
		}
	}
	return out
}

// trimHostIPs keeps every CIDR entry and at most limit host entries, dropping the
// oldest host bindings first. The host list is ordered most-recent-last, so the
// survivors are the most recent `limit`; the operator's CIDRs are always retained.
func trimHostIPs(ips []string, limit int) []string {
	hosts := hostAllowedIPs(ips)
	if len(hosts) > limit {
		hosts = hosts[len(hosts)-limit:]
	}
	keepHost := make(map[string]bool, len(hosts))
	for _, h := range hosts {
		keepHost[h] = true
	}
	out := make([]string, 0, len(ips))
	for _, ip := range ips {
		if isCIDRString(ip) || keepHost[ip] {
			out = append(out, ip)
		}
	}
	return out
}

type UpdateClientRequest struct {
	Name            *string    `json:"name"`
	UUID            *string    `json:"uuid"`
	AllowedIP       *string    `json:"allowed_ip"`
	AllowedIPs      *[]string  `json:"allowed_ips"`
	TrafficLimitGB  *float64   `json:"traffic_limit_gb"`
	ExpiresAt       *time.Time `json:"expires_at"`
	DaysToAdd       *int       `json:"days_to_add"`
	Enabled         *bool      `json:"enabled"`
	Note            *string    `json:"note"`
	CustomPolicies  *[]string  `json:"custom_policies"`
	MaxDevices      *int       `json:"max_devices"`
	DefaultEgress   *string    `json:"default_egress"`
	DeviceTracking  *string    `json:"device_tracking"`
	FilterProfileID *string    `json:"filter_profile_id"`

	// TrafficResetCycle is "", "daily", "weekly" or "monthly". Switching a cycle on
	// anchors it at the moment of the request, so the first rollover is a whole
	// period away instead of immediate.
	TrafficResetCycle *string `json:"traffic_reset_cycle"`
}

// cidrClientEntry binds one operator-added prefix to the account it belongs to.
// It is held in an ordered slice rather than a map because a source address has to
// be tested by containment, not equality, and the list only ever holds operator
// CIDRs — a handful at most, never the thousands of host entries ipMap is sized
// for.
type cidrClientEntry struct {
	network *net.IPNet
	client  *database.Client
}

type ClientService struct {
	db       *database.DB
	allowAll bool
	idMap    map[string]*database.Client // in-memory fast ID lookup
	ipMap    map[string]*database.Client // in-memory fast IP lookup
	tokenMap map[string]*database.Client // in-memory fast Token lookup
	uuidMap  map[string]*database.Client // in-memory fast UUID lookup
	// cidrClients holds the operator-added CIDR entries, consulted only after the
	// exact ipMap lookup misses. Overlapping prefixes resolve first-entry-wins.
	cidrClients []cidrClientEntry
	// allowCIDRs / allowCIDRStrings are the server-wide resolver allowlist: source
	// ranges served as an anonymous "Public" account while whitelist mode is on.
	// Parsed form for matching, canonical strings for read-back.
	allowCIDRs       []*net.IPNet
	allowCIDRStrings []string
	// bindMu serializes RegisterIP per token (v2.1.0 B-23 remediation): two
	// concurrent binds both read the cached record, both saved, and the
	// interleaving left the resolver index and the DB pointing at different
	// bindings until the next full reload.
	bindMu sync.Mutex
	bindWG map[string]*sync.Mutex
	mu     sync.RWMutex

	// traffic accumulates metered bytes between database writes; queries counts
	// answered lookups per account on the same schedule. flushMu serialises the
	// read-modify-write that persists them against the reset that zeroes traffic,
	// so neither can overwrite the other's result.
	traffic *trafficLedger
	queries *trafficLedger
	flushMu sync.Mutex
}

func NewClientService(db *database.DB, allowAll bool) *ClientService {
	s := &ClientService{
		db:       db,
		allowAll: allowAll,
		idMap:    make(map[string]*database.Client),
		ipMap:    make(map[string]*database.Client),
		tokenMap: make(map[string]*database.Client),
		uuidMap:  make(map[string]*database.Client),
		traffic:  newTrafficLedger(),
		queries:  newTrafficLedger(),
	}
	s.loadResolverAllowCIDRs()
	s.reloadCache()
	// Phase B (Mantis C-03) migration: records written before the registration
	// secret existed get one now, so every account is enrolable the moment the
	// daemon starts. Idempotent; the log line names how many legacy records it
	// upgraded.
	s.ensureRegisterSecrets()
	return s
}

// ensureRegisterSecrets gives every stored account that lacks one a registration
// secret, persisting the backfill. A record that already carries a secret is left
// exactly as it is, the same way ensureAdminPath never regenerates a chosen path.
// A failed write is skipped, not fatal: the record stays secretless and the next
// start retries, rather than the daemon refusing to boot over one bad record.
func (s *ClientService) ensureRegisterSecrets() {
	clients, err := s.db.ListClients()
	if err != nil {
		return
	}
	backfilled := 0
	for i := range clients {
		c := &clients[i]
		if c.RegisterSecret != "" {
			continue
		}
		c.RegisterSecret = GenerateRegisterSecret()
		if err := s.db.SaveClient(*c); err != nil {
			continue
		}
		s.mu.Lock()
		if cur, ok := s.idMap[c.ID]; ok {
			cur.RegisterSecret = c.RegisterSecret
		}
		s.mu.Unlock()
		backfilled++
	}
	if backfilled > 0 {
		log.Printf("[Main] Issued register secrets for %d existing subscriber account(s)", backfilled)
	}
}

// GenerateRegisterSecret returns the out-of-band half of the IP-registration
// credential: 24 hex characters (96 bits) from crypto/rand. It travels a
// different channel than the portal link — shown once at creation and
// regenerable from the panel — which is what makes a leaked link read-only
// (Mantis C-03).
func GenerateRegisterSecret() string {
	b := make([]byte, 12)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// reloadCache loads all clients from DB into in-memory fast lookup tables
func (s *ClientService) reloadCache() {
	clients, err := s.db.ListClients()
	if err != nil {
		return
	}

	// Build the complete replacement off-lock. The old code held the write lock
	// while decrypting and indexing every account, blocking IsIPAllowed on every
	// concurrent DNS query. The swap below is the only critical section.
	idMap := make(map[string]*database.Client, len(clients))
	ipMap := make(map[string]*database.Client, len(clients))
	tokenMap := make(map[string]*database.Client, len(clients))
	uuidMap := make(map[string]*database.Client, len(clients))
	cidrClients := make([]cidrClientEntry, 0)
	now := time.Now()
	for i := range clients {
		indexClient(idMap, ipMap, tokenMap, uuidMap, &cidrClients, &clients[i], now)
	}

	s.mu.Lock()
	s.idMap = idMap
	s.ipMap = ipMap
	s.tokenMap = tokenMap
	s.uuidMap = uuidMap
	s.cidrClients = cidrClients
	s.mu.Unlock()
}

// indexLocked files one account into every lookup table. Callers hold s.mu.
//
// The token and UUID indexes deliberately include disabled and expired accounts:
// the portal has to resolve their credential in order to tell the subscriber that
// the subscription has run out. Only ipMap is restricted to accounts the resolver
// should currently answer for.
func (s *ClientService) indexLocked(c *database.Client, now time.Time) {
	indexClient(s.idMap, s.ipMap, s.tokenMap, s.uuidMap, &s.cidrClients, c, now)
}

// indexClient files one account into caller-supplied maps. reloadCache builds a
// complete replacement set with this and swaps it under the lock; indexLocked
// uses the same code for the single-account fast path.
func indexClient(idMap, ipMap, tokenMap, uuidMap map[string]*database.Client, cidrClients *[]cidrClientEntry, c *database.Client, now time.Time) {
	if c == nil || c.ID == "" {
		return
	}
	idMap[c.ID] = c
	if c.Token != "" {
		tokenMap[c.Token] = c
	}
	if c.UUID != "" {
		uuidMap[c.UUID] = c
	}
	if !c.Enabled {
		return
	}
	if !c.ExpiresAt.IsZero() && now.After(c.ExpiresAt) {
		return
	}
	for _, ip := range c.AllowedIPs {
		if ip == "" {
			continue
		}
		if isCIDRString(ip) {
			if _, network, err := net.ParseCIDR(ip); err == nil {
				*cidrClients = append(*cidrClients, cidrClientEntry{network: network, client: c})
			}
			continue
		}
		ipMap[ip] = c
	}
}

// deindexLocked removes one previously indexed record. Callers hold s.mu.
//
// Every deletion is conditional on the entry still pointing at this exact record,
// so an account that has since claimed the same address — the normal case when a
// subscriber's address moves between two accounts — keeps its own entry.
func (s *ClientService) deindexLocked(old *database.Client) {
	if old == nil {
		return
	}
	if s.idMap[old.ID] == old {
		delete(s.idMap, old.ID)
	}
	if old.Token != "" && s.tokenMap[old.Token] == old {
		delete(s.tokenMap, old.Token)
	}
	if old.UUID != "" && s.uuidMap[old.UUID] == old {
		delete(s.uuidMap, old.UUID)
	}
	for _, ip := range old.AllowedIPs {
		if isCIDRString(ip) {
			for i := 0; i < len(s.cidrClients); {
				if s.cidrClients[i].client == old {
					s.cidrClients = append(s.cidrClients[:i], s.cidrClients[i+1:]...)
					continue
				}
				i++
			}
			continue
		}
		if s.ipMap[ip] == old {
			delete(s.ipMap, ip)
		}
	}
}

// refreshClientIndex re-files a single account without the full-database rescan
// reloadCache performs.
//
// The subscriber portal reaches RegisterIP on every visit, and rebuilding all
// three indexes there cost a decrypt of every stored record — measured at ~5.6ms
// and 2.4MB of garbage per request with a thousand accounts — held under the same
// write lock every DNS query needs in order to read. One subscriber refreshing a
// page stalled resolution for everybody.
func (s *ClientService) refreshClientIndex(c *database.Client) {
	if c == nil || c.ID == "" {
		return
	}

	// Index a private copy: the caller keeps its own pointer, and a later mutation
	// of the record it was handed must not silently rewrite what the resolver sees.
	stored := *c
	stored.AllowedIPs = slices.Clone(c.AllowedIPs)
	stored.CustomPolicies = slices.Clone(c.CustomPolicies)

	s.mu.Lock()
	defer s.mu.Unlock()
	s.deindexLocked(s.idMap[stored.ID])
	s.indexLocked(&stored, time.Now())
}

// IsIPAllowed resolves a source address to its subscriber account.
//
// It is one map lookup behind a read lock — measured at 15–18ns on a 1000-account
// index, allocation-free — which is the whole reason the index exists: the
// alternative is a decrypt of every stored record on every query. It is not
// lock-free, and concurrent callers do contend: the parallel figure is 30–32ns per
// lookup across 12 threads, i.e. worse per operation than serial, because readers
// share one RWMutex.
// Count returns the number of provisioned subscriber accounts, straight from
// the in-memory index — O(1), no database walk. The console header reads it
// on every redraw.
func (s *ClientService) Count() int {
	if s == nil {
		return 0
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	return len(s.idMap)
}

func (s *ClientService) IsIPAllowed(ip string) (*database.Client, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	if s.allowAll {
		client, _ := s.matchLocked(ip)
		return client, true
	}

	client, ok := s.matchLocked(ip)
	return client, ok
}

// matchLocked resolves a source address to its account. The exact-string ipMap is
// tried first — it is the whole reason the index exists and stays a single map
// lookup for the overwhelmingly common case of a host address. Only on a miss does
// it fall to the operator CIDRs (a linear prefix test over a handful of entries)
// and then the server-wide allowlist. Callers hold s.mu.
//
// An allowlisted source resolves to a nil client and reports true: it is served as
// the anonymous "Public" account the handler already renders for an unidentified
// source, unmetered and with no allowance — matching what public mode does.
func (s *ClientService) matchLocked(ip string) (*database.Client, bool) {
	if client, ok := s.ipMap[ip]; ok {
		return client, true
	}
	if len(s.cidrClients) == 0 && len(s.allowCIDRs) == 0 {
		return nil, false
	}
	parsed := net.ParseIP(ip)
	if parsed == nil {
		return nil, false
	}
	for _, entry := range s.cidrClients {
		if entry.network.Contains(parsed) {
			return entry.client, true
		}
	}
	if s.matchesResolverAllowLocked(parsed) {
		return nil, true
	}
	return nil, false
}

// matchesResolverAllowLocked reports whether ip falls inside the server-wide
// allowlist. Callers hold s.mu.
func (s *ClientService) matchesResolverAllowLocked(ip net.IP) bool {
	for _, network := range s.allowCIDRs {
		if network.Contains(ip) {
			return true
		}
	}
	return false
}

// loadResolverAllowCIDRs reads the trusted source ranges from the "access" record.
// It runs in the constructor, before the first request, and re-runs when the
// dashboard saves the access card. A malformed entry is dropped rather than
// failing the load, matching how the installers write these values by hand.
func (s *ClientService) loadResolverAllowCIDRs() {
	raw := struct {
		AllowedIPs []string `json:"allowed_ips"`
	}{}
	_ = s.db.GetSetting("access", &raw)
	var (
		nets  []*net.IPNet
		canon []string
	)
	for _, entry := range raw.AllowedIPs {
		entry = strings.TrimSpace(entry)
		if entry == "" {
			continue
		}
		_, network, err := net.ParseCIDR(entry)
		if err != nil {
			continue
		}
		nets = append(nets, network)
		canon = append(canon, network.String())
	}
	if canon == nil {
		canon = []string{}
	}
	s.mu.Lock()
	s.allowCIDRs = nets
	s.allowCIDRStrings = canon
	s.mu.Unlock()
}

// SetResolverAllowCIDRs replaces the server-wide resolver allowlist, persisting it
// into the "access" record FIRST so a failed write cannot leave the live gate
// open, then updating the in-memory prefixes. It preserves every other field of
// the shared "access" record, including the DoH token list the dashboard manages.
// It returns the canonical form it stored.
func (s *ClientService) SetResolverAllowCIDRs(cidrs []string) ([]string, error) {
	var (
		nets  []*net.IPNet
		canon []string
	)
	for _, entry := range cidrs {
		entry = strings.TrimSpace(entry)
		if entry == "" {
			continue
		}
		_, network, err := net.ParseCIDR(entry)
		if err != nil {
			return nil, fmt.Errorf("%w: %q", ErrInvalidIP, entry)
		}
		nets = append(nets, network)
		canon = append(canon, network.String())
	}
	if canon == nil {
		canon = []string{}
	}

	// Read-modify-write of the shared "access" record so the DoH tokens the
	// dashboard manages are preserved.
	acc := struct {
		AllowAll   *bool    `json:"allow_all,omitempty"`
		DoHTokens  []string `json:"doh_tokens"`
		DoQTokens  []string `json:"doq_tokens"`
		AllowedIPs []string `json:"allowed_ips"`
	}{}
	_ = s.db.GetSetting("access", &acc)
	acc.AllowedIPs = canon
	if err := s.db.SetSetting("access", acc); err != nil {
		return nil, fmt.Errorf("could not persist the resolver allowlist: %w", err)
	}

	s.mu.Lock()
	s.allowCIDRs = nets
	s.allowCIDRStrings = canon
	s.mu.Unlock()
	return canon, nil
}

// ResolverAllowCIDRs returns the canonical server-wide allowlist.
func (s *ClientService) ResolverAllowCIDRs() []string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return slices.Clone(s.allowCIDRStrings)
}

// AllowlistStats counts what the IP gate can currently match. accounts is the
// number of enabled, unexpired clients with at least one binding; entries is
// their exact-IP plus CIDR bindings (exact duplicates collapse, as they do in
// the resolver index); resolverEntries is the server-wide allowlist. allowAll
// is the live access mode, which decides whether any of that is consulted.
//
// The transport card uses this to explain where DoQ's IP authentication comes
// from and to warn when public mode has made the lists irrelevant.
func (s *ClientService) AllowlistStats() (accounts, entries, resolverEntries int, allowAll bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	seen := make(map[*database.Client]struct{}, len(s.ipMap))
	for _, client := range s.ipMap {
		seen[client] = struct{}{}
	}
	for _, entry := range s.cidrClients {
		seen[entry.client] = struct{}{}
	}
	return len(seen), len(s.ipMap) + len(s.cidrClients), len(s.allowCIDRs), s.allowAll
}

func (s *ClientService) IsAllowAll() bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.allowAll
}

// SetAllowAll switches the access mode. Persistence is authoritative and
// happens FIRST, and the in-memory flag is only updated once it has succeeded
// (audit fix, v2.8): the previous order set the live gate from the request and
// then discarded the SetSetting error, so a write that failed (disk full, I/O
// error, read-only mount) left the daemon running public while the store still
// said closed — and the next restart silently reopened the resolver.
//
// Returning the error means the handler answers 500 and the operator sees the
// failure instead of a green check on a change that did not stick.
func (s *ClientService) SetAllowAll(allow bool) error {
	if err := s.db.SetSetting("allow_all", allow); err != nil {
		return fmt.Errorf("could not persist the access mode: %w", err)
	}
	s.mu.Lock()
	s.allowAll = allow
	s.mu.Unlock()
	return nil
}

// CreateClientRequest is everything an operator can settle at the moment a
// subscriber account is created.
//
// It exists because both front-ends used to create the account and then
// immediately update it to attach the quota, the cycle, the note and the policies —
// two writes, with the second one's error swallowed so the request could still
// answer 201. A reseller who sold a 50 GB monthly plan and hit a write failure in
// that gap was handed a live account with no limit at all, which is worse than
// having been told the create failed. One write cannot half-succeed.
type CreateClientRequest struct {
	Name string
	Days int
	IP   string

	// IPs is the full allowed-address list an API create may attach (v3.1.0): a
	// mix of host addresses and operator CIDRs. When set it is used verbatim
	// (after normalisation) instead of the single IP above, which the legacy
	// front-ends still pass.
	IPs []string

	// ExpiresAt is the absolute moment the plan ends. Set, it wins over Days —
	// the panel's picker answers an exact date, and rounding it into whole days
	// would silently move the expiry. Zero keeps the Days behaviour.
	ExpiresAt time.Time

	// TrafficResetCycle is "", "daily", "weekly" or "monthly", validated here so a
	// typo writes nothing rather than leaving an account behind. A cycle is anchored
	// at creation, so the first rollover is a whole period away.
	TrafficLimitGB    float64
	TrafficResetCycle string

	Note            string
	CustomPolicies  []string
	MaxDevices      int
	DefaultEgress   string
	DeviceTracking  string
	FilterProfileID string
}

// ProvisionClient creates a subscriber account from a full plan in a single write.
func (s *ClientService) ProvisionClient(req CreateClientRequest) (*database.Client, error) {
	// Negative values read as their opposite here: a limit below zero failed
	// every comparison and behaved as unlimited, a negative validity ran
	// lifetime. A typo'd "-50" must not silently invert the plan's meaning.
	if req.Days < 0 {
		return nil, fmt.Errorf("validity days cannot be negative (omit or send 0 for an account that never expires)")
	}
	if req.TrafficLimitGB < 0 {
		return nil, fmt.Errorf("traffic limit cannot be negative (0 means unlimited)")
	}
	cycle, ok := NormalizeTrafficCycle(req.TrafficResetCycle)
	if !ok {
		return nil, fmt.Errorf("%w: %q (use daily, weekly, monthly, or an empty value for none)",
			ErrInvalidTrafficCycle, req.TrafficResetCycle)
	}

	// 32 bytes (64 hex chars) — the same entropy class as session tokens. The
	// 8-byte form gave the UUID an offline brute-force target of 2^64 once the
	// UUID was visible (v2.1.0 A-02 remediation), and the token IS the
	// credential, so its length should not be the weakest link anywhere.
	tokBytes := make([]byte, 32)
	_, _ = rand.Read(tokBytes)
	token := hex.EncodeToString(tokBytes)

	// The out-of-band half of the registration credential (Phase B, Mantis
	// C-03): shown once to the operator at creation, regenerable from the
	// panel, and required by /ip/<token> before it will move a binding.
	registerSecret := GenerateRegisterSecret()

	idBytes := make([]byte, 5)
	_, _ = rand.Read(idBytes)
	id := fmt.Sprintf("%d%s", time.Now().Unix()%100000, hex.EncodeToString(idBytes))

	now := time.Now()
	var expiresAt time.Time
	if !req.ExpiresAt.IsZero() {
		expiresAt = req.ExpiresAt
	} else if req.Days > 0 {
		expiresAt = now.Add(time.Duration(req.Days) * 24 * time.Hour)
	}

	// A cycle is anchored at creation rather than left zero: the sweep would anchor it
	// on its next pass anyway, and doing it here means the record is complete the
	// moment the operator sees it in the panel.
	var anchor time.Time
	if cycle != TrafficCycleNone {
		anchor = now
	}

	// Initialised, not nil: this slice is JSON-encoded straight to the dashboard, and a
	// subscriber created without an IP used to arrive as "allowed_ips": null. Every
	// clearing path below already writes []string{} for exactly that reason.
	ips := []string{}
	if len(req.IPs) > 0 {
		seen := map[string]bool{}
		for _, raw := range req.IPs {
			normalized, err := normalizeAllowedIP(raw)
			if err != nil {
				return nil, err
			}
			if normalized == "" || seen[normalized] {
				continue
			}
			seen[normalized] = true
			ips = append(ips, normalized)
		}
	} else {
		normalized, err := normalizeAllowedIP(req.IP)
		if err != nil {
			return nil, err
		}
		if normalized != "" {
			ips = []string{normalized}
		}
	}

	// Same reason as ips above: an omitted custom_policies must not come back as null.
	// unpackClient already normalises it on the way out, so without this the create
	// response and a later GET of the same record described the field two ways.
	policies := req.CustomPolicies
	if policies == nil {
		policies = []string{}
	}

	client := database.Client{
		ID:              id,
		UUID:            database.GenerateUUID(),
		Name:            req.Name,
		Token:           token,
		AllowedIPs:      ips,
		TrafficLimitGB:  req.TrafficLimitGB,
		ExpiresAt:       expiresAt,
		CreatedAt:       now,
		Enabled:         true,
		Note:            req.Note,
		CustomPolicies:  policies,
		MaxDevices:      database.NormalizeMaxDevices(req.MaxDevices),
		DefaultEgress:   strings.TrimSpace(req.DefaultEgress),
		DeviceTracking:  func() string { mode, _ := NormalizeDeviceTracking(req.DeviceTracking); return mode }(),
		FilterProfileID: strings.TrimSpace(req.FilterProfileID),

		RegisterSecret: registerSecret,

		TrafficResetCycle:  cycle,
		TrafficResetAnchor: anchor,
	}

	if err := s.db.SaveClient(client); err != nil {
		return nil, err
	}

	s.reloadCache()
	return &client, nil
}

// CreateClient provisions an account from nothing but a name, a duration and an
// optional address. It is the shape the TUI and the older callers ask for, and it is
// deliberately still here rather than replaced: most accounts are created with no
// quota at all, and those callers should not have to name a plan to say so.
func (s *ClientService) CreateClient(name string, days int, ip string) (*database.Client, error) {
	return s.ProvisionClient(CreateClientRequest{Name: name, Days: days, IP: ip})
}

func (s *ClientService) UpdateClient(id string, req UpdateClientRequest) (*database.Client, error) {
	// The whole read-modify-write runs inside ONE bbolt write transaction
	// (audit fix, v2.8): before, the record was read in its own View
	// transaction and saved in a second one, so a subscriber bind that
	// committed between the two was silently overwritten — the subscriber's
	// live address vanished and the freed address became claimable by another
	// account.
	var out *database.Client
	_, err := s.db.UpdateClient(id, func(client *database.Client) error {
		out = client
		if req.Name != nil && *req.Name != "" {
			client.Name = *req.Name
		}
		if req.UUID != nil && *req.UUID != "" {
			client.UUID = *req.UUID
		}
		if req.AllowedIPs != nil {
			normalized := make([]string, 0, len(*req.AllowedIPs))
			seen := map[string]bool{}
			for _, raw := range *req.AllowedIPs {
				value, err := normalizeAllowedIP(raw)
				if err != nil {
					return err
				}
				if value == "" || seen[value] {
					continue
				}
				seen[value] = true
				normalized = append(normalized, value)
			}
			client.AllowedIPs = normalized
		} else if req.AllowedIP != nil {
			normalized, err := normalizeAllowedIP(*req.AllowedIP)
			if err != nil {
				return err
			}
			if normalized == "" {
				client.AllowedIPs = []string{}
			} else {
				client.AllowedIPs = []string{normalized}
			}
		}
		if req.TrafficLimitGB != nil {
			if *req.TrafficLimitGB < 0 {
				return fmt.Errorf("traffic limit cannot be negative (0 means unlimited)")
			}
			client.TrafficLimitGB = *req.TrafficLimitGB
		}
		if req.TrafficResetCycle != nil {
			cycle, ok := NormalizeTrafficCycle(*req.TrafficResetCycle)
			if !ok {
				return fmt.Errorf("%w: %q (use daily, weekly, monthly, or an empty value for none)",
					ErrInvalidTrafficCycle, *req.TrafficResetCycle)
			}
			// Anchored only when the cycle actually changes. Re-sending the same cycle as
			// part of an unrelated edit must not restart the period, or a subscriber whose
			// note happens to be edited every month would never reach a rollover at all.
			if cycle != TrafficCycleNone && client.TrafficResetCycle != cycle {
				client.TrafficResetAnchor = time.Now()
				client.TrafficResetCount = 0
			}
			client.TrafficResetCycle = cycle
		}
		if req.ExpiresAt != nil {
			client.ExpiresAt = *req.ExpiresAt
		}
		if req.DaysToAdd != nil && *req.DaysToAdd != 0 {
			base := client.ExpiresAt
			if base.IsZero() || time.Now().After(base) {
				base = time.Now()
			}
			client.ExpiresAt = base.Add(time.Duration(*req.DaysToAdd) * 24 * time.Hour)
		}
		if req.Enabled != nil {
			client.Enabled = *req.Enabled
		}
		if req.Note != nil {
			client.Note = *req.Note
		}
		if req.CustomPolicies != nil {
			client.CustomPolicies = *req.CustomPolicies
		}
		if req.DefaultEgress != nil {
			client.DefaultEgress = strings.TrimSpace(*req.DefaultEgress)
		}
		if req.DeviceTracking != nil {
			mode, ok := NormalizeDeviceTracking(*req.DeviceTracking)
			if !ok {
				return fmt.Errorf("device_tracking must be off, auto or manual")
			}
			client.DeviceTracking = mode
		}
		if req.FilterProfileID != nil {
			client.FilterProfileID = strings.TrimSpace(*req.FilterProfileID)
		}
		if req.MaxDevices != nil {
			// Clamp on write so a stored record is always in range; the registration
			// path clamps again on read, so an out-of-range legacy value is harmless.
			client.MaxDevices = database.NormalizeMaxDevices(*req.MaxDevices)
			// Shrinking the limit trims the oldest host bindings immediately, so the
			// panel figure and the resolver agree without waiting for the next
			// registration. Operator CIDRs are exempt from the device count (v3.1.0)
			// and are never trimmed — they name networks, not the subscriber's own
			// devices, so one /24 cannot eat the whole allowance.
			if client.MaxDevices > 0 && len(hostAllowedIPs(client.AllowedIPs)) > client.MaxDevices {
				client.AllowedIPs = trimHostIPs(client.AllowedIPs, client.MaxDevices)
			}
		}

		return nil
	})
	if err != nil {
		return nil, err
	}

	s.reloadCache()
	return out, nil
}

func (s *ClientService) RegenerateUUID(id string) (string, error) {
	// Atomic read-modify-write (audit fix): the UUID is the client's identity in
	// links and API calls, so losing a concurrent bind to a stale whole-record
	// save here would silently re-map a subscriber's traffic.
	newUUID := database.GenerateUUID()
	if _, err := s.db.UpdateClient(id, func(client *database.Client) error {
		client.UUID = newUUID
		return nil
	}); err != nil {
		return "", err
	}
	s.reloadCache()
	return newUUID, nil
}

// SetClientIP replaces the client's allowed address with one supplied by an
// operator. It replaces rather than appends by design: the resolver identifies a
// subscriber by their current address, which moves whenever their ISP reassigns
// it, so the list holds at most one entry — see registerIP, which does the same
// thing when the subscriber's own portal visit reports a new address.
//
// The normalization runs before the transaction (it is validation of the
// operator's own argument, not of stored state); the read and the write inside
// UpdateClient are atomic, so a bind landing mid-write is not overwritten.
func (s *ClientService) SetClientIP(id string, ip string) error {
	normalized, err := normalizeAllowedIP(ip)
	if err != nil {
		return err
	}
	_, err = s.db.UpdateClient(id, func(client *database.Client) error {
		if normalized == "" {
			client.AllowedIPs = []string{}
		} else {
			client.AllowedIPs = []string{normalized}
		}
		client.LastSeen = time.Now()
		return nil
	})
	if err != nil {
		return err
	}
	s.reloadCache()
	return nil
}

// SetClientAllowedIPs replaces the whole allowed-address list, validating each
// entry through the same normalizeAllowedIP the single-address path uses. It is
// what the dashboard's client editor and the v2/v3 create can call to attach a set
// that mixes host addresses and operator CIDRs. An entry that is neither is
// refused before anything is written, so a typo cannot half-apply.
func (s *ClientService) SetClientAllowedIPs(id string, ips []string) (*database.Client, error) {
	normalized := make([]string, 0, len(ips))
	seen := map[string]bool{}
	for _, raw := range ips {
		value, err := normalizeAllowedIP(raw)
		if err != nil {
			return nil, err
		}
		if value == "" || seen[value] {
			continue
		}
		seen[value] = true
		normalized = append(normalized, value)
	}

	var out *database.Client
	if _, err := s.db.UpdateClient(id, func(client *database.Client) error {
		client.AllowedIPs = normalized
		out = client
		return nil
	}); err != nil {
		return nil, err
	}
	s.reloadCache()
	return out, nil
}

// ErrDeviceLimit reports that adding another host address would exceed the
// account's MaxDevices cap. It is a conflict, not a bad request: the address is
// valid, the plan is full.
var ErrDeviceLimit = errors.New("client has reached its device limit")

// IPConflictError reports an address already owned by another account. The
// handler answers 409 with the current owner so the dashboard can offer a move
// instead of silently duplicating the binding.
type IPConflictError struct {
	OwnerID   string
	OwnerName string
}

func (e *IPConflictError) Error() string {
	name := e.OwnerName
	if name == "" {
		name = e.OwnerID
	}
	return fmt.Sprintf("address is already assigned to %s", name)
}

// AssignClientIP appends rawIP to targetID's allowed addresses.
//
// move controls the duplicate case: with move=false an address owned by another
// account is a conflict, and with move=true it is removed from that account and
// appended to the target in the same bbolt transaction. An address already on
// the target is a no-op. The device cap counts host addresses only, matching the
// subscription registration path.
func (s *ClientService) AssignClientIP(targetID, rawIP string, move bool) (*database.Client, *database.Client, error) {
	ip, err := normalizeAllowedIP(rawIP)
	if err != nil {
		return nil, nil, err
	}
	if ip == "" {
		return nil, nil, ErrInvalidIP
	}

	// The in-memory index is the same one the resolver uses, so the owner this
	// reports is the account that would answer the query right now.
	s.mu.RLock()
	owner, _ := s.matchLocked(ip)
	s.mu.RUnlock()

	ids := []string{targetID}
	if owner != nil && owner.ID != targetID {
		ids = append(ids, owner.ID)
	}
	updated, err := s.db.UpdateClients(ids, func(clients map[string]*database.Client) error {
		target := clients[targetID]
		if target == nil {
			return database.ErrClientNotFound
		}
		var previous *database.Client
		if owner != nil && owner.ID != targetID {
			previous = clients[owner.ID]
		}
		if previous != nil {
			if !move {
				return &IPConflictError{OwnerID: previous.ID, OwnerName: previous.Name}
			}
			kept := make([]string, 0, len(previous.AllowedIPs))
			removed := false
			for _, existing := range previous.AllowedIPs {
				if existing == ip {
					removed = true
					continue
				}
				kept = append(kept, existing)
			}
			if !removed {
				// The previous account matched through a CIDR. Removing one host
				// from that prefix is not an address-list edit, so refuse rather
				// than leave the old account still matching after a "move".
				return fmt.Errorf("address %s is covered by a CIDR on %s; edit that prefix first", ip, previous.Name)
			}
			previous.AllowedIPs = kept
		}
		for _, existing := range target.AllowedIPs {
			if existing == ip {
				return nil
			}
		}
		if !isCIDRString(ip) {
			limit := database.NormalizeMaxDevices(target.MaxDevices)
			if limit > 0 && len(hostAllowedIPs(target.AllowedIPs)) >= limit {
				return ErrDeviceLimit
			}
		}
		target.AllowedIPs = append(target.AllowedIPs, ip)
		target.LastSeen = time.Now()
		return nil
	})
	if err != nil {
		return nil, nil, err
	}
	s.reloadCache()

	target := updated[targetID]
	var previous *database.Client
	if owner != nil && owner.ID != targetID {
		previous = updated[owner.ID]
	}
	return target, previous, nil
}

// RemoveClientIP drops one address from the client's list.
//
// The comparison is deliberately exact rather than normalised: records written
// before SetClientIP validated its input may hold a malformed entry, and this is
// the only route that can clear one. Normalising the argument would make those
// entries unremovable.
func (s *ClientService) RemoveClientIP(id string, ip string) error {
	_, err := s.db.UpdateClient(id, func(client *database.Client) error {
		// Non-nil even when it empties the list: a nil slice marshals as JSON null,
		// and the dashboard iterates this field. Every other write path here
		// stores []string{} for "no address", so this one should not be the odd
		// one out.
		newIPs := []string{}
		for _, cur := range client.AllowedIPs {
			if cur != ip {
				newIPs = append(newIPs, cur)
			}
		}
		client.AllowedIPs = newIPs
		return nil
	})
	if err != nil {
		return err
	}
	s.reloadCache()
	return nil
}

func (s *ClientService) RenewClient(id string, days int) error {
	// Atomic (audit fix): the renewal also re-enables the account, so a
	// non-atomic read-modify-write could resurrect a record an operator had
	// suspended in the same instant.
	_, err := s.db.UpdateClient(id, func(client *database.Client) error {
		base := client.ExpiresAt
		if base.IsZero() || time.Now().After(base) {
			base = time.Now()
		}
		client.ExpiresAt = base.Add(time.Duration(days) * 24 * time.Hour)
		client.Enabled = true
		return nil
	})
	if err != nil {
		return err
	}
	s.reloadCache()
	return nil
}

// GetClient returns a stored client with its live traffic total. The write paths
// deliberately read through s.db instead, so a save never persists a figure that
// the next flush would add to a second time.
func (s *ClientService) GetClient(id string) (*database.Client, error) {
	client, err := s.db.GetClient(id)
	if err != nil {
		return nil, err
	}
	client.TrafficUsedBytes += s.traffic.get(client.ID)
	client.TotalQueries += s.queries.get(client.ID)
	return client, nil
}

func (s *ClientService) FindClientByUUID(uuid string) (*database.Client, error) {
	s.mu.RLock()
	c, ok := s.uuidMap[uuid]
	s.mu.RUnlock()
	if ok && c != nil {
		return c, nil
	}
	return nil, errors.New("client not found by UUID")
}

// RegisterIP binds newIP to the subscription named by token, gated on the
// out-of-band register secret (Phase B, Mantis C-03). The secret comparison is
// constant-time and runs BEFORE any state changes; a wrong or missing secret is
// indistinguishable from an unknown token from the caller's side (both answer
// ErrClientNotFound at the HTTP layer), so a prober holding only a leaked link
// learns nothing by probing secrets against it.
func (s *ClientService) RegisterIP(token, secret, newIP string) (*database.Client, bool, error) {
	// Resolve through the in-memory token index. The database fallback has to
	// walk every stored record, so an unauthenticated caller submitting bogus
	// tokens would otherwise pay for a full bucket scan per request.
	s.mu.RLock()
	cached, ok := s.tokenMap[token]
	s.mu.RUnlock()
	if !ok || cached == nil {
		return nil, false, database.ErrClientNotFound
	}

	// Constant-time secret check, deliberately ahead of the IP normalization:
	// an attacker probing secrets must not get normalization feedback (a 400
	// vs 404 distinction) that tells them their token is live.
	if subtle.ConstantTimeCompare([]byte(cached.RegisterSecret), []byte(strings.TrimSpace(secret))) != 1 || cached.RegisterSecret == "" {
		return nil, false, database.ErrClientNotFound
	}

	// Quota gate FIRST against the LIVE figure (persisted + unflushed ledger),
	// the same number the resolver enforces against: a stored counter alone
	// reads zero for a subscriber whose bytes are still pending, and the gate
	// would wave them through (Mantis C-02 dynamic finding).
	if view := s.ViewClient(cached); view.QuotaExceeded {
		return nil, false, database.ErrQuotaExceeded
	}

	// Canonicalize before storing (v2.1.0 B-24 remediation): the self-service
	// path stored the raw header-derived string, and a non-canonical form such
	// as "::ffff:203.0.113.9" never matched the canonical ip.String() key the
	// listener reports — the bind silently failed. The operator path has run
	// this normalizer all along; the subscriber path now gets the same rules.
	normalized, err := normalizeAllowedIP(newIP)
	if err != nil {
		return nil, false, err
	}
	newIP = normalized

	// Serialize per token (v2.1.0 B-23 remediation): the read-modify-save plus
	// the index refresh below are one logical operation, and the interleaving
	// of two concurrent binds used to leave the index and the DB disagreeing
	// until the next full reload. Only binds for the SAME subscription wait;
	// different tokens never contend.
	lock := s.tokenBindLock(token)
	lock.Lock()
	defer lock.Unlock()

	client, alreadyPresent, err := s.db.RegisterIPForClient(cached.ID, newIP)
	// An expired account is disabled on disk by that call, so the index has to be
	// updated even though an error came back — otherwise ipMap keeps serving the
	// account until the next unrelated write. A targeted refresh rather than
	// reloadCache: this is a public endpoint, and a full rescan here let one
	// subscriber's page refreshes hold the write lock against every DNS query.
	if err == nil || errors.Is(err, database.ErrClientExpired) {
		s.refreshClientIndex(client)
	}
	return client, alreadyPresent, err
}

// RegenerateRegisterSecret replaces an account's registration secret and
// persists it, returning the new value. Every outstanding copy of the old
// secret stops working the moment this returns — that immediacy is what makes
// a circulated secret revocable.
func (s *ClientService) RegenerateRegisterSecret(id string) (string, error) {
	// Atomic (audit fix): a subscriber bind landing between the read and the
	// save would otherwise be overwritten by the stale whole-record write, and
	// the regenerated secret would be stored next to a lost binding.
	secret := GenerateRegisterSecret()
	if _, err := s.db.UpdateClient(id, func(client *database.Client) error {
		client.RegisterSecret = secret
		return nil
	}); err != nil {
		return "", err
	}
	s.mu.Lock()
	if cur, ok := s.idMap[id]; ok {
		cur.RegisterSecret = secret
	}
	s.mu.Unlock()
	return secret, nil
}

// RegisterSecretFor returns the current registration secret of one account,
// for the two places that may show it: the operator's panel and the
// subscriber's own portal page.
func (s *ClientService) RegisterSecretFor(id string) (string, error) {
	client, err := s.db.GetClient(id)
	if err != nil {
		return "", err
	}
	return client.RegisterSecret, nil
}

// LookupByToken resolves a subscription token without writing anything.
//
// It exists for the link-preview path. Opening a /sub/ link re-binds the account's
// allowed address, so when the fetch is a messenger's preview crawler or a browser
// prefetch rather than the subscriber, the page still has to render — a preview card
// reading "invalid link" is worse than no card — but the registration must not happen.
// See isLinkPreviewFetch in package web for what counts as one.
//
// An expired account comes back with ErrClientExpired and, unlike RegisterIP, is not
// disabled on disk: a crawler's fetch is not the event that should retire an account.
func (s *ClientService) LookupByToken(token string) (*database.Client, error) {
	s.mu.RLock()
	cached, ok := s.tokenMap[token]
	s.mu.RUnlock()
	if !ok || cached == nil {
		return nil, database.ErrClientNotFound
	}

	// A copy, because the index holds pointers into the cache the resolver reads on
	// every query and the caller is about to hand this to a template.
	client := *cached
	if !client.ExpiresAt.IsZero() && time.Now().After(client.ExpiresAt) {
		return &client, database.ErrClientExpired
	}
	return &client, nil
}

// ListClients returns every stored client with its live traffic total, so the
// dashboard shows usage as it accrues rather than as of the last flush.
func (s *ClientService) ListClients() ([]database.Client, error) {
	// The service already keeps every decoded client in idMap for the resolver's
	// hot path. Reading the database here meant decrypting every record on each
	// dashboard poll, even though the index holds the same records.
	s.mu.RLock()
	clients := make([]database.Client, 0, len(s.idMap))
	for _, c := range s.idMap {
		if c != nil {
			clients = append(clients, *c)
		}
	}
	s.mu.RUnlock()

	if len(clients) == 0 {
		// An empty index is either a genuinely empty install or a reload that
		// failed at startup. Fall back to the store so a failed index cannot
		// present the operator with an empty client list.
		var err error
		clients, err = s.db.ListClients()
		if err != nil {
			return nil, err
		}
	}

	// The store lists by client key; keep that stable order for the dashboard.
	slices.SortFunc(clients, func(a, b database.Client) int { return strings.Compare(a.ID, b.ID) })
	for i := range clients {
		clients[i].TrafficUsedBytes += s.traffic.get(clients[i].ID)
		clients[i].TotalQueries += s.queries.get(clients[i].ID)
	}
	return clients, nil
}

func (s *ClientService) DeleteClient(id string) error {
	err := s.db.DeleteClient(id)
	if err == nil {
		s.reloadCache()
	}
	return err
}

func (s *ClientService) ToggleClient(id string, enabled bool) (*database.Client, error) {
	// Atomic (audit fix): this is the operator's suspension switch. A bind in
	// flight used to be able to re-enable a suspended account by saving its
	// stale whole record over the operator's write.
	var out *database.Client
	if _, err := s.db.UpdateClient(id, func(c *database.Client) error {
		c.Enabled = enabled
		out = c
		return nil
	}); err != nil {
		return nil, err
	}
	s.reloadCache()
	return out, nil
}

// StartExpirationWatcher runs the periodic account sweep until the returned
// channel is closed.
func (s *ClientService) StartExpirationWatcher(interval time.Duration) chan struct{} {
	stopChan := make(chan struct{})
	go func() {
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-ticker.C:
				s.sweepClients(time.Now())
			case <-stopChan:
				return
			}
		}
	}()
	return stopChan
}

// sweepClients is one pass over every account: it deactivates the subscriptions
// that have run out and rolls over the quotas whose period has ended.
//
// Both jobs share the pass because both need the whole account list, and that list
// costs an AES-GCM open per stored record. Running them as two watchers would
// double that for no benefit — and would also mean two rebuilds of the resolver's
// index per tick, each one taking the write lock every DNS query needs to read.
//
// now is a parameter so the behaviour can be tested at a chosen date instead of
// only at whatever time the test happens to run.
func (s *ClientService) sweepClients(now time.Time) {
	clients, err := s.db.ListClients()
	if err != nil {
		return
	}
	changed := s.deactivateExpired(clients, now)
	changed += s.applyTrafficCycles(clients, now)
	if changed > 0 {
		s.reloadCache()
	}
}

// deactivateExpired disables the accounts whose expiry has passed and reports how
// many it wrote.
//
// Each record is re-read before it is written. The listed copy was decrypted at the
// top of the sweep, and an operator renewing an account in that window would
// otherwise have their renewal overwritten by a one-field update carrying every
// other field's stale value — including the expiry that made the account look
// expired in the first place.
func (s *ClientService) deactivateExpired(clients []database.Client, now time.Time) int {
	changed := 0
	for i := range clients {
		if c := &clients[i]; !c.Enabled || c.ExpiresAt.IsZero() || !now.After(c.ExpiresAt) {
			continue
		}
		id := clients[i].ID
		// One transaction per account: the gate (still enabled and expired) and
		// the disable commit together, so a renewal or a subscriber bind that
		// lands inside this window is never clobbered by a stale whole-record
		// write — which used to leave an account disabled with no self-heal.
		var name string
		dis, err := s.db.UpdateClient(id, func(stored *database.Client) error {
			if !stored.Enabled || stored.ExpiresAt.IsZero() || !now.After(stored.ExpiresAt) {
				return errSweepSkip
			}
			stored.Enabled = false
			name = stored.Name
			return nil
		})
		if err != nil {
			if !errors.Is(err, errSweepSkip) {
				log.Printf("[ClientService] Could not deactivate the expired account %s: %v", id, err)
			}
			continue
		}
		_ = dis
		changed++
		log.Printf("[ClientService] Deactivated expired account: %s (%s)", name, id)
	}
	return changed
}

// errSweepSkip is the sentinel a sweep's per-account mutation returns to mean
// "still valid, leave it alone". The transaction rolls back and the caller
// treats it as a skip rather than a failure.
var errSweepSkip = errors.New("sweep: account is no longer eligible, skipping")

func (s *ClientService) ResetClientTraffic(id string) error {
	s.flushMu.Lock()
	defer s.flushMu.Unlock()

	// Discard the unpersisted count first. Leaving it would let the next flush
	// add pre-reset bytes on top of the zero written here.
	s.traffic.reset(id)

	// Atomic (audit fix): resetting traffic while a bind is in flight must not
	// save a stale record that drops the subscriber's live address.
	if _, err := s.db.UpdateClient(id, func(client *database.Client) error {
		client.TrafficUsedBytes = 0
		return nil
	}); err != nil {
		return err
	}
	s.reloadCache()
	return nil
}

// tokenBindLock returns the per-token mutex that serializes IP registrations
// for one subscription, creating it on first use. The map itself grows by one
// entry per subscription — bounded by the subscriber count, not by traffic.
func (s *ClientService) tokenBindLock(token string) *sync.Mutex {
	s.bindMu.Lock()
	defer s.bindMu.Unlock()
	if s.bindWG == nil {
		s.bindWG = make(map[string]*sync.Mutex)
	}
	m, ok := s.bindWG[token]
	if !ok {
		m = &sync.Mutex{}
		s.bindWG[token] = m
	}
	return m
}
