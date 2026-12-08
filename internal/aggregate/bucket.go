package aggregate

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strings"
	"sync"

	"digitdns/internal/database"

	"github.com/miekg/dns"
)

const (
	// The 1h series is drawn from twelve five-minute slices of the current hour.
	chunkSlots   = 12
	chunkMinutes = 5
)

// Chunk is one five-minute slice of the current hour. It carries only the
// counters the 1h graph needs; the full dimensions stay in the hourly Bucket.
type Chunk struct {
	Queries      uint64  `json:"queries,omitempty"`
	Blocked      uint64  `json:"blocked,omitempty"`
	Proxied      uint64  `json:"proxied,omitempty"`
	Cached       uint64  `json:"cached,omitempty"`
	Failed       uint64  `json:"failed,omitempty"`
	LatencySumMs float64 `json:"latency_sum_ms,omitempty"`
	LatencyCount uint64  `json:"latency_count,omitempty"`

	// Relay and proxy totals are sampled from the SNI proxy's process counters
	// once a second, not from individual DNS queries. They live beside the query
	// counters because the same hourly/daily buckets answer both kinds of card.
	RelayConnections  uint64 `json:"relay_connections,omitempty"`
	RelayRefused      uint64 `json:"relay_refused,omitempty"`
	RelayUnreadable   uint64 `json:"relay_unreadable,omitempty"`
	RelayQUICRejected uint64 `json:"relay_quic_rejected,omitempty"`
	ProxyBytesSent    uint64 `json:"proxy_bytes_sent,omitempty"`
	ProxyBytesRecv    uint64 `json:"proxy_bytes_recv,omitempty"`
	RateLimited       uint64 `json:"rate_limited,omitempty"`
}

// Bucket is one hourly or daily aggregate. Queries is fed by RecordTotal so it
// counts every query the resolver saw; the remaining fields are fed by
// RecordDetail from the query-log entry. That split matters: the live log
// samples rate-limit refusals, but the total card must still count every packet.
type Bucket struct {
	// mu guards the maps and top-N tables below. Simple counters are updated
	// under it too, so a single lock covers the whole record; sharding by query
	// hash would move this lock per shard.
	mu sync.Mutex

	Queries uint64 `json:"queries"`
	Blocked uint64 `json:"blocked"`
	Proxied uint64 `json:"proxied"`
	Cached  uint64 `json:"cached"`
	Failed  uint64 `json:"failed"`

	// RelayConnections counts successful SNI/TCP relays. The remaining relay
	// counters mirror the live SNI card: actionable refusals (flood attempts
	// excluded), unreadable openings, QUIC fast-fails, bytes relayed in each
	// direction, and DNS queries dropped by the per-source rate limiter.
	RelayConnections  uint64 `json:"relay_connections,omitempty"`
	RelayRefused      uint64 `json:"relay_refused,omitempty"`
	RelayUnreadable   uint64 `json:"relay_unreadable,omitempty"`
	RelayQUICRejected uint64 `json:"relay_quic_rejected,omitempty"`
	ProxyBytesSent    uint64 `json:"proxy_bytes_sent,omitempty"`
	ProxyBytesRecv    uint64 `json:"proxy_bytes_recv,omitempty"`
	RateLimited       uint64 `json:"rate_limited,omitempty"`

	ByAction       map[string]uint64 `json:"by_action,omitempty"`
	ByProtocol     map[string]uint64 `json:"by_protocol,omitempty"`
	ByUpstream     map[string]uint64 `json:"by_upstream,omitempty"`
	ByRelayCountry map[string]uint64 `json:"by_relay_country,omitempty"`
	ByQType        map[string]uint64 `json:"by_qtype,omitempty"`
	ByRcode        map[string]uint64 `json:"by_rcode,omitempty"`

	TopDomains        Counts `json:"top_domains"`
	TopBlockedDomains Counts `json:"top_blocked_domains"`
	TopClients        Counts `json:"top_clients"`

	// ClientHLL holds the HyperLogLog registers used for an unbounded distinct
	// client count. It is absent on buckets written before the field existed;
	// those fall back to the bounded top-client table and report approx=true.
	// Complete is false when the registers were seeded from a legacy bucket's
	// bounded client table, so a mixed range never claims HLL precision.
	ClientHLL         []byte `json:"client_hll,omitempty"`
	ClientHLLComplete bool   `json:"client_hll_complete,omitempty"`

	LatencySumMs float64 `json:"latency_sum_ms"`
	LatencyCount uint64  `json:"latency_count"`
	// UncachedLatency* is the same distribution restricted to cache misses. The
	// history card labels its average "cache misses"; before these fields it was
	// actually averaging every query, which a high hit rate pulled far down.
	UncachedLatencySumMs float64 `json:"uncached_latency_sum_ms,omitempty"`
	UncachedLatencyCount uint64  `json:"uncached_latency_count,omitempty"`
	// ResolutionLatency* is the clean definition: only queries that actually
	// reached an upstream. UncachedLatency* also counts blocked, custom and
	// quota answers, which are logged uncached but finish in microseconds and
	// dragged the history average down to a number that described nothing.
	// Tracked distinguishes a bucket written after this definition from a
	// legacy bucket whose zero count means "not recorded".
	ResolutionLatencySumMs   float64 `json:"resolution_latency_sum_ms,omitempty"`
	ResolutionLatencyCount   uint64  `json:"resolution_latency_count,omitempty"`
	ResolutionLatencyTracked bool    `json:"resolution_latency_tracked,omitempty"`

	// Chunks is only populated on the current hour's bucket. The index is the
	// UTC minute divided by five, so slot 0 covers :00–:04 and slot 11 :55–:59.
	Chunks [chunkSlots]Chunk `json:"chunks"`
}

func newBucket() *Bucket {
	return &Bucket{
		ByAction:          make(map[string]uint64),
		ByProtocol:        make(map[string]uint64),
		ByUpstream:        make(map[string]uint64),
		ByRelayCountry:    make(map[string]uint64),
		ByQType:           make(map[string]uint64),
		ByRcode:           make(map[string]uint64),
		ClientHLL:         newHLL(),
		ClientHLLComplete: true,
	}
}

func (b *Bucket) ensureMaps() {
	if b.ByAction == nil {
		b.ByAction = make(map[string]uint64)
	}
	if b.ByProtocol == nil {
		b.ByProtocol = make(map[string]uint64)
	}
	if b.ByUpstream == nil {
		b.ByUpstream = make(map[string]uint64)
	}
	if b.ByRelayCountry == nil {
		b.ByRelayCountry = make(map[string]uint64)
	}
	if b.ByQType == nil {
		b.ByQType = make(map[string]uint64)
	}
	if b.ByRcode == nil {
		b.ByRcode = make(map[string]uint64)
	}
}

func (b *Bucket) recordTotal() {
	b.Queries++
}

func (b *Bucket) record(item database.QueryLogItem, cfg Config, clientSalt []byte) {
	b.ensureMaps()

	action := canonicalAction(item.Action)
	if action == "" {
		action = "UNKNOWN"
	}
	b.ByAction[action]++

	blocked := action == "BLOCK"
	proxied := action == "PROXY" || action == "PROXY_IPV6_SINK" || action == "PROXY_HTTPS_SINK"
	// Policy refusals are not resolver failures. A sinkhole is blocked, a
	// rate-limit/quota refusal is its own action, and only SERVFAIL/FORMERR-like
	// answers (including PROXY_FAILED) land in the failure counter.
	failed := strings.Contains(action, "FAILED") ||
		(failureRcode(item.Rcode) && action != "BLOCK" && action != "RATELIMIT" && action != "QUOTA")
	if blocked {
		b.Blocked++
	}
	if proxied {
		b.Proxied++
	}
	if item.Cached {
		b.Cached++
	}
	if failed {
		b.Failed++
	}

	proto := canonicalProtocol(item.Protocol)
	if proto == "" {
		proto = "UNKNOWN"
	}
	b.ByProtocol[proto]++

	if item.Upstream != "" {
		b.ByUpstream[item.Upstream]++
	}
	if proxied {
		country := strings.ToUpper(strings.TrimSpace(item.RelayCountry))
		if country == "" {
			country = "LOCAL"
		}
		b.ByRelayCountry[country]++
	}

	qtype := qtypeName(item.QType)
	b.ByQType[qtype]++

	rcode := rcodeName(item.Rcode)
	b.ByRcode[rcode]++

	domain := normalizeKey(item.Domain)
	if !isReverseDNSName(domain) {
		b.TopDomains.add(domain, 1, cfg.TopDomains)
		if blocked {
			b.TopBlockedDomains.add(domain, 1, cfg.TopDomains)
		}
	}

	rawIP := strings.TrimSpace(item.ClientIP)
	rawAccount := strings.TrimSpace(item.AccountName)
	client := rawClientKey(rawIP, rawAccount)
	// A per-client opt-out suppresses the identifier only. Totals, domains and
	// every other dimension stay accurate, but the excluded client never
	// reaches the top-client table or the distinct-client registers. Match both
	// the IP and the account name, because an operator may have entered either.
	if !cfg.excludesClient(client) && !cfg.excludesClient(rawIP) && !cfg.excludesClient(rawAccount) {
		key := anonymizeClient(client, clientSalt, cfg.AnonymizeClients)
		b.TopClients.add(key, 1, cfg.TopClients)
		if len(b.ClientHLL) != hllRegisters {
			b.ClientHLL = newHLL()
		}
		hllAdd(b.ClientHLL, key)
	}

	b.ResolutionLatencyTracked = true
	if item.LatencyMs > 0 {
		b.LatencySumMs += item.LatencyMs
		if !item.Cached {
			b.UncachedLatencySumMs += item.LatencyMs
			b.UncachedLatencyCount++
		}
		if !item.Cached && item.Upstream != "" {
			b.ResolutionLatencySumMs += item.LatencyMs
			b.ResolutionLatencyCount++
		}
	}
	b.LatencyCount++
}

// merge folds an hourly bucket into a daily bucket (or a recovered bucket into
// the one loaded at startup). Totals and maps are additive; top-N tables merge
// through their bounded add path so the daily table is still capped.
func (b *Bucket) merge(other *Bucket, cfg Config) {
	if other == nil {
		return
	}
	b.Queries += other.Queries
	b.Blocked += other.Blocked
	b.Proxied += other.Proxied
	b.Cached += other.Cached
	b.Failed += other.Failed
	b.RelayConnections += other.RelayConnections
	b.RelayRefused += other.RelayRefused
	b.RelayUnreadable += other.RelayUnreadable
	b.RelayQUICRejected += other.RelayQUICRejected
	b.ProxyBytesSent += other.ProxyBytesSent
	b.ProxyBytesRecv += other.ProxyBytesRecv
	b.RateLimited += other.RateLimited
	b.LatencySumMs += other.LatencySumMs
	b.LatencyCount += other.LatencyCount

	// Chunks hold the five-minute slices of the current hour. Shards each hold
	// part of an hour, so merging them must add the slices too, otherwise the
	// 1h graph loses everything outside shard 0.
	for i := range other.Chunks {
		b.Chunks[i].Queries += other.Chunks[i].Queries
		b.Chunks[i].Blocked += other.Chunks[i].Blocked
		b.Chunks[i].Proxied += other.Chunks[i].Proxied
		b.Chunks[i].Cached += other.Chunks[i].Cached
		b.Chunks[i].Failed += other.Chunks[i].Failed
		b.Chunks[i].RelayConnections += other.Chunks[i].RelayConnections
		b.Chunks[i].RelayRefused += other.Chunks[i].RelayRefused
		b.Chunks[i].RelayUnreadable += other.Chunks[i].RelayUnreadable
		b.Chunks[i].RelayQUICRejected += other.Chunks[i].RelayQUICRejected
		b.Chunks[i].ProxyBytesSent += other.Chunks[i].ProxyBytesSent
		b.Chunks[i].ProxyBytesRecv += other.Chunks[i].ProxyBytesRecv
		b.Chunks[i].RateLimited += other.Chunks[i].RateLimited
		b.Chunks[i].LatencySumMs += other.Chunks[i].LatencySumMs
		b.Chunks[i].LatencyCount += other.Chunks[i].LatencyCount
	}
	b.UncachedLatencySumMs += other.UncachedLatencySumMs
	b.UncachedLatencyCount += other.UncachedLatencyCount
	b.ResolutionLatencySumMs += other.ResolutionLatencySumMs
	b.ResolutionLatencyCount += other.ResolutionLatencyCount
	b.ResolutionLatencyTracked = b.ResolutionLatencyTracked || other.ResolutionLatencyTracked

	b.ensureMaps()
	mergeMap(b.ByAction, other.ByAction)
	mergeMap(b.ByProtocol, other.ByProtocol)
	mergeMap(b.ByUpstream, other.ByUpstream)
	mergeMap(b.ByRelayCountry, other.ByRelayCountry)
	mergeMap(b.ByQType, other.ByQType)
	mergeMap(b.ByRcode, other.ByRcode)

	b.TopDomains.merge(other.TopDomains, cfg.TopDomains)
	b.TopBlockedDomains.merge(other.TopBlockedDomains, cfg.TopDomains)
	b.TopClients.merge(other.TopClients, cfg.TopClients)
	// Prefer the registers when both sides have them. A legacy hourly bucket
	// cannot be merged register-wise, so seed from its bounded client keys;
	// that undercounts only if the old bucket already clipped at TopClients.
	if other.ClientHLLComplete && len(other.ClientHLL) == hllRegisters {
		if len(b.ClientHLL) != hllRegisters {
			b.ClientHLL = newHLL()
			b.ClientHLLComplete = false
		}
		hllMerge(b.ClientHLL, other.ClientHLL)
	} else if len(other.TopClients.Items) > 0 {
		if len(b.ClientHLL) != hllRegisters {
			b.ClientHLL = newHLL()
		}
		for key := range other.TopClients.Items {
			hllAdd(b.ClientHLL, key)
		}
		b.ClientHLLComplete = false
	}
}

func mergeMap(dst, src map[string]uint64) {
	for k, n := range src {
		dst[k] += n
	}
}

func (b *Bucket) compact(cfg Config) {
	b.ensureMaps()
	b.TopDomains.compact(cfg.TopDomains)
	b.TopBlockedDomains.compact(cfg.TopDomains)
	b.TopClients.compact(cfg.TopClients)
}

func (b *Bucket) clone() *Bucket {
	if b == nil {
		return nil
	}
	// The current bucket is recorded concurrently while flushes and query
	// snapshots take copies. Keep the copy on the same lock as record(), or its
	// maps and counters can be read while a resolver goroutine is changing them.
	b.mu.Lock()
	defer b.mu.Unlock()

	out := &Bucket{
		Queries:                  b.Queries,
		Blocked:                  b.Blocked,
		Proxied:                  b.Proxied,
		Cached:                   b.Cached,
		Failed:                   b.Failed,
		RelayConnections:         b.RelayConnections,
		RelayRefused:             b.RelayRefused,
		RelayUnreadable:          b.RelayUnreadable,
		RelayQUICRejected:        b.RelayQUICRejected,
		ProxyBytesSent:           b.ProxyBytesSent,
		ProxyBytesRecv:           b.ProxyBytesRecv,
		RateLimited:              b.RateLimited,
		LatencySumMs:             b.LatencySumMs,
		LatencyCount:             b.LatencyCount,
		UncachedLatencySumMs:     b.UncachedLatencySumMs,
		UncachedLatencyCount:     b.UncachedLatencyCount,
		ResolutionLatencySumMs:   b.ResolutionLatencySumMs,
		ResolutionLatencyCount:   b.ResolutionLatencyCount,
		ResolutionLatencyTracked: b.ResolutionLatencyTracked,
		Chunks:                   b.Chunks,
		TopDomains:               b.TopDomains.clone(),
		TopClients:               b.TopClients.clone(),
		TopBlockedDomains:        b.TopBlockedDomains.clone(),
		ClientHLL:                append([]byte(nil), b.ClientHLL...),
		ClientHLLComplete:        b.ClientHLLComplete,
	}
	out.ByAction = cloneMap(b.ByAction)
	out.ByProtocol = cloneMap(b.ByProtocol)
	out.ByUpstream = cloneMap(b.ByUpstream)
	out.ByRelayCountry = cloneMap(b.ByRelayCountry)
	out.ByQType = cloneMap(b.ByQType)
	out.ByRcode = cloneMap(b.ByRcode)
	return out
}

func cloneMap(src map[string]uint64) map[string]uint64 {
	if len(src) == 0 {
		return make(map[string]uint64)
	}
	out := make(map[string]uint64, len(src))
	for k, n := range src {
		out[k] = n
	}
	return out
}

func rawClientKey(ip, account string) string {
	key := strings.TrimSpace(ip)
	if key == "" {
		key = strings.TrimSpace(account)
	}
	if key == "" {
		return "unknown"
	}
	return key
}

func anonymizeClient(key string, salt []byte, anonymize bool) string {
	if !anonymize {
		return key
	}
	mac := hmac.New(sha256.New, salt)
	_, _ = mac.Write([]byte(key))
	return "anon:" + hex.EncodeToString(mac.Sum(nil))[:16]
}

func normalizeKey(s string) string {
	s = strings.TrimSpace(strings.ToLower(s))
	s = strings.TrimSuffix(s, ".")
	if s == "" {
		return "unknown"
	}
	return s
}

// isReverseDNSName reports whether name belongs to the IPv4 or IPv6 reverse DNS
// tree. PTR lookups are infrastructure chatter — a busy resolver can produce
// thousands of 192.0.2.12.in-addr.arpa names — and they bury the domains an
// operator actually wants to see. They still count toward Queries and ByQType;
// only the ranked domain tables skip them.
func isReverseDNSName(name string) bool {
	return name == "in-addr.arpa" ||
		strings.HasSuffix(name, ".in-addr.arpa") ||
		name == "ip6.arpa" ||
		strings.HasSuffix(name, ".ip6.arpa")
}

// canonicalAction normalizes an action label without the allocations that a
// ToUpper(TrimSpace(...)) pair costs on every logged query. The resolver emits a
// small fixed vocabulary, so the common case returns a constant. Anything else
// (an imported log line, a future action) falls back to the general form so two
// distinct labels can never be merged by accident.
func canonicalAction(s string) string {
	switch s {
	case "DIRECT", "BLOCK", "PROXY", "CACHED", "STALE",
		"RATELIMIT", "QUOTA", "PROXY_FAILED",
		"PROXY_IPV6_SINK", "PROXY_HTTPS_SINK":
		return s
	case "":
		return "UNKNOWN"
	}
	return strings.ToUpper(strings.TrimSpace(s))
}

// canonicalProtocol preserves the historical label spelling exactly: the buckets
// have always held upper-case protocol names ("DOT", "DOH"), and changing them
// would silently split every existing aggregate. Only the common values skip the
// allocation.
func canonicalProtocol(s string) string {
	switch s {
	case "UDP", "TCP":
		return s
	case "DoT", "DOT":
		return "DOT"
	case "DoH", "DOH":
		return "DOH"
	case "DoQ", "DOQ":
		return "DOQ"
	case "DoH3", "DOH3":
		return "DOH3"
	case "":
		return "UNKNOWN"
	}
	return strings.ToUpper(strings.TrimSpace(s))
}

func qtypeName(qtype uint16) string {
	if qtype == 0 {
		return "UNKNOWN"
	}
	if name, ok := dns.TypeToString[qtype]; ok {
		return name
	}
	return fmt.Sprintf("TYPE%d", qtype)
}

func rcodeName(rcode int) string {
	if rcode == 0 {
		return "NOERROR"
	}
	if name, ok := dns.RcodeToString[rcode]; ok {
		return name
	}
	return fmt.Sprintf("RCODE%d", rcode)
}

// failureRcode treats NXDOMAIN as a valid negative answer, not a failure. The
// cards separate "blocked" from "failed" on purpose: a sinkhole is policy, a
// SERVFAIL/REFUSED is a resolver problem.
func failureRcode(rcode int) bool {
	switch rcode {
	case dns.RcodeSuccess, dns.RcodeNameError:
		return false
	default:
		return true
	}
}
