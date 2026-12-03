package matcher

import (
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"unicode"

	"digitdns/internal/blocklist"
)

type Action int

const (
	ActionDirect Action = iota
	ActionProxy
	ActionBlock
)

func (a Action) String() string {
	switch a {
	case ActionProxy:
		return "PROXY"
	case ActionBlock:
		return "BLOCK"
	default:
		return "DIRECT"
	}
}

// Rule names for the operator's own three lists. These are admin-wide: a domain
// typed into one of them applies to every client.
const (
	RuleCustomDirect = "Custom Direct"
	RuleCustomBlock  = "Custom Block"
	RuleCustomProxy  = "Custom Proxy"
)

// Rule names for decisions made from the live log. They are the operator's most
// specific statement of intent: a name they just clicked Direct/Proxy/Block on
// must not be overridden by a blocklist, a forced-direct rule, a custom record or
// a broader custom-list entry. The marker is persisted separately from the list
// membership, so the action follows the list the domain currently lives in.
const (
	RuleManualDirect = "Manual Direct (Live Log)"
	RuleManualBlock  = "Manual Block (Live Log)"
	RuleManualProxy  = "Manual Proxy (Live Log)"
)

// Rule names for the forced-direct plane described in realtime.go: names the SNI
// proxy has no path for, which are answered directly no matter what. Neither is a
// category, neither can be switched off, and both apply to every client. They
// appear in the query log so an operator who expects a name to be proxied can see
// which rule answered it directly instead — and which of the two reasons applied.
const (
	RuleRealtimeDirect    = "Realtime Media"
	RuleUnproxyableDirect = "Unproxyable Port"
)

// ruleSet indexes rule domains for one action. exact holds names that match
// themselves; wildcard holds parent domains that match any strict subdomain. A
// plain rule ("riotgames.com") is indexed in both, a wildcard rule
// ("*.riotgames.com") only in wildcard — so "*.foo.com" never matches "foo.com".
//
// Precedence inside a set is longest-suffix-wins: the exact map is probed first,
// then the label walk from most specific parent to least.
type ruleSet struct {
	exact    map[string]string
	wildcard map[string]string
}

func newRuleSet() *ruleSet {
	return &ruleSet{
		exact:    make(map[string]string),
		wildcard: make(map[string]string),
	}
}

// index adds one rule domain. It accepts "foo.com", "*.foo.com" and trailing dots.
func (rs *ruleSet) index(domain, ruleName string) {
	d := normalizeDomain(domain)
	wild := strings.HasPrefix(d, "*.")
	if wild {
		d = d[2:]
	}
	// A pattern the index cannot honor is dropped rather than stored under a
	// literal "*" label, where it would silently never match.
	if d == "" || strings.Contains(d, "*") {
		return
	}
	if !wild {
		rs.exact[d] = ruleName
	}
	rs.wildcard[d] = ruleName
}

// unindex removes one rule domain, accepting the same forms index does. It exists
// so a domain can be lifted out of the forced-direct set when an operator's own
// Custom Proxy entry covers it.
//
// It removes only the exact pattern given: unindexing "voice.example.com" leaves a
// "example.com" entry in place.
func (rs *ruleSet) unindex(domain string) {
	d := normalizeDomain(domain)
	wild := strings.HasPrefix(d, "*.")
	if wild {
		d = d[2:]
	}
	if d == "" || strings.Contains(d, "*") {
		return
	}
	if !wild {
		delete(rs.exact, d)
	}
	delete(rs.wildcard, d)
}

// lookup returns the rule matching d, walking from the most specific candidate to
// the least.
// lookupPattern is lookup plus the pattern that matched: the exact host, or
// "*.base" for a wildcard. The query log needs the pattern to show whether a
// host or a parent wildcard applied; the rule label alone cannot say.
func (rs *ruleSet) lookupPattern(d string) (name, pattern string, ok bool) {
	if name, ok := rs.exact[d]; ok {
		return name, d, true
	}
	// An empty set is the normal state for the operator's custom lists, and the
	// label walk is the expensive half of a lookup — skip it rather than probe an
	// empty map once per label of every queried name.
	if len(rs.wildcard) == 0 {
		return "", "", false
	}
	// Probe each parent domain in turn: for "a.b.riotgames.com" that is
	// "b.riotgames.com", then "riotgames.com", then "com". The substrings share
	// d's backing array, so the walk allocates nothing.
	for i := 0; i < len(d); {
		dot := strings.IndexByte(d[i:], '.')
		if dot < 0 {
			break
		}
		i += dot + 1
		if i >= len(d) {
			break
		}
		if name, ok := rs.wildcard[d[i:]]; ok {
			return name, "*." + d[i:], true
		}
	}
	return "", "", false
}

// ruleHit is one match inside a rule set. The support-facing explanation needs
// every match, not just the winner: an operator who added a name to two lists
// must be able to see both, including the parent wildcard that lost to an exact
// entry in the same list.
type ruleHit struct {
	name    string
	pattern string
}

// lookupAll returns every matching entry in most-specific-first order: an exact
// host first, then wildcard parents from the closest to the broadest. It is used
// only by the explanation path; the DNS hot path keeps the allocation-free
// lookupPattern.
func (rs *ruleSet) lookupAll(d string) []ruleHit {
	if rs == nil || d == "" {
		return nil
	}
	out := make([]ruleHit, 0, 2)
	if name, ok := rs.exact[d]; ok {
		out = append(out, ruleHit{name: name, pattern: d})
	}
	for i := 0; i < len(d); {
		dot := strings.IndexByte(d[i:], '.')
		if dot < 0 {
			break
		}
		i += dot + 1
		if i >= len(d) {
			break
		}
		if name, ok := rs.wildcard[d[i:]]; ok {
			out = append(out, ruleHit{name: name, pattern: "*." + d[i:]})
		}
	}
	return out
}

// size is the number of distinct rule domains indexed. Every indexed domain writes
// the wildcard map, so its length is the count.
func (rs *ruleSet) size() int {
	return len(rs.wildcard)
}

// matcherSnapshot is the immutable view a query reads. Rule rebuilds happen
// under mu and publish a whole new snapshot, so the query path never takes a
// lock: it loads the current pointer once and works from it.
type matcherSnapshot struct {
	direct         *ruleSet
	realtime       *ruleSet
	blocked        *ruleSet
	proxied        *ruleSet
	manualDirect   *ruleSet
	manualBlocked  *ruleSet
	manualProxied  *ruleSet
	customRecords  map[string]string // domain -> IP override
	blockIndex     *blocklist.Index
	filterProfiles map[string]FilterProfileIndex
}

// FilterProfileIndex is one non-default filtering policy: the per-list indexes
// it consults plus its allow indexes. The Default profile keeps using the single
// merged blockIndex, so existing installs pay exactly what they did before.
type FilterProfileIndex struct {
	Lists     []*blocklist.Index
	Allow     []*blocklist.Index
	AllowOnly bool
}

// Matcher resolves a domain to an action against four indexed rule sets. Reads
// are lock-free against an immutable snapshot; writers serialize on mu and swap
// the snapshot when the rebuild is complete.
type Matcher struct {
	mu            sync.Mutex
	snapshot      atomic.Pointer[matcherSnapshot]
	direct        *ruleSet
	realtime      *ruleSet
	blocked       *ruleSet
	proxied       *ruleSet
	manualDirect  *ruleSet
	manualBlocked *ruleSet
	manualProxied *ruleSet
	customRecords map[string]string // domain -> IP override

	// The operator's custom rule state, held so it survives a group change:
	// rebuildLocked re-applies groups, then these. Groups first, then the flat
	// lists, so a bare Custom Proxied/Blocked/Direct entry the operator typed still
	// wins over a group — the flat lists are the most specific statement of intent.
	customProxied []string
	customBlocked []string
	customDirect  []string
	customGroups  []CustomGroup

	// manualPatterns are the domains the operator acted on from the live log.
	// They are indexed into a separate, highest-priority tier above every other
	// rule. A wildcard pattern here is an exception for its whole subtree.
	manualPatterns []string

	// blockIndex is the compiled adblock-list snapshot. It is immutable and
	// swapped whole by the filter service, so the read path never waits on a
	// download or a parse. filterProfiles holds the non-default policies, which
	// share the same per-list indexes rather than duplicating merged maps.
	blockIndex     *blocklist.Index
	filterProfiles map[string]FilterProfileIndex

	// verdicts caches matchDetailLower per published snapshot.
	verdicts atomic.Pointer[matcherVerdicts]
}

// matcherVerdicts bounds the per-snapshot decision cache. The blocklist walk and
// four ruleset lookups are cheap individually but run for every query; repeat
// traffic (the same handful of names) is most of what a home resolver sees.
// Resetting the map when it fills is deliberately crude: it costs one allocation
// per 8192 distinct names and keeps memory bounded without an LRU lock.
const matcherVerdictCap = 8192

type matcherVerdict struct {
	action  Action
	rule    string
	pattern string
}

type matcherVerdicts struct {
	snap    *matcherSnapshot
	mu      sync.RWMutex
	entries map[verdictKey]matcherVerdict
}

// verdictKey includes the query type: a $dnstype blocklist rule makes the
// verdict for one name differ between A and HTTPS, so a name-only key would
// serve the wrong action to one of them.
type verdictKey struct {
	name    string
	qtype   uint16
	profile string
}

func (m *Matcher) verdictsFor(snap *matcherSnapshot) *matcherVerdicts {
	if cached := m.verdicts.Load(); cached != nil && cached.snap == snap {
		return cached
	}
	next := &matcherVerdicts{snap: snap, entries: make(map[verdictKey]matcherVerdict, 256)}
	m.verdicts.Store(next)
	return next
}

func (c *matcherVerdicts) get(d string, qtype uint16, profile string) (matcherVerdict, bool) {
	c.mu.RLock()
	v, ok := c.entries[verdictKey{name: d, qtype: qtype, profile: profile}]
	c.mu.RUnlock()
	return v, ok
}

func (c *matcherVerdicts) put(d string, qtype uint16, profile string, v matcherVerdict) {
	c.mu.Lock()
	if len(c.entries) >= matcherVerdictCap {
		c.entries = make(map[verdictKey]matcherVerdict, 256)
	}
	c.entries[verdictKey{name: d, qtype: qtype}] = v
	c.mu.Unlock()
}

// CustomGroup is an operator-defined named policy: a bundle of domains that resolve
// to one action, toggled as a unit. It is the structured form of the flat Custom
// Proxied/Blocked/Direct lists — same precedence tier as its action, but named,
// individually switchable, and editable at runtime. It is decoupled from the
// database row on purpose, so the matcher package keeps no storage dependency.
type CustomGroup struct {
	Name    string
	Action  Action
	Domains []string
	Enabled bool
}

func NewMatcher() *Matcher {
	m := &Matcher{
		direct:        newRuleSet(),
		realtime:      newRuleSet(),
		blocked:       newRuleSet(),
		proxied:       newRuleSet(),
		manualDirect:  newRuleSet(),
		manualBlocked: newRuleSet(),
		manualProxied: newRuleSet(),
		customRecords: make(map[string]string),
	}
	m.rebuildLocked()
	return m
}

// rebuildLocked reindexes every rule set from scratch and publishes the new
// immutable snapshot. Caller holds mu.
func (m *Matcher) rebuildLocked() {
	m.direct = newRuleSet()
	m.realtime = newRuleSet()
	m.blocked = newRuleSet()
	m.proxied = newRuleSet()
	m.manualDirect = newRuleSet()
	m.manualBlocked = newRuleSet()
	m.manualProxied = newRuleSet()

	for _, g := range forcedDirectGroups {
		for _, d := range g.domains {
			m.realtime.index(d, g.rule)
		}
	}

	m.applyCustomGroupsLocked()
	m.applyCustomListsLocked()
	m.applyManualOverridesLocked()
	m.publishLocked()
}

// publishLocked stores the current rule sets as the snapshot readers use. The
// rule sets, customRecords map and block index are immutable after this point:
// every writer replaces them with a new value rather than mutating them.
func (m *Matcher) publishLocked() {
	m.snapshot.Store(&matcherSnapshot{
		direct:         m.direct,
		realtime:       m.realtime,
		blocked:        m.blocked,
		proxied:        m.proxied,
		manualDirect:   m.manualDirect,
		manualBlocked:  m.manualBlocked,
		manualProxied:  m.manualProxied,
		customRecords:  m.customRecords,
		blockIndex:     m.blockIndex,
		filterProfiles: m.filterProfiles,
	})
}

// applyCustomGroupsLocked indexes every enabled custom group into the ruleset for
// its action. Caller holds mu and has already rebuilt the base indexes.
func (m *Matcher) applyCustomGroupsLocked() {
	for _, g := range m.customGroups {
		if !g.Enabled {
			continue
		}
		name := "Custom Group: " + g.Name
		var target *ruleSet
		switch g.Action {
		case ActionBlock:
			target = m.blocked
		case ActionDirect:
			target = m.direct
		default:
			target = m.proxied
		}
		for _, d := range g.Domains {
			target.index(d, name)
			if g.Action == ActionProxy {
				// Same override the flat Custom Proxied list performs: a proxied
				// group name must beat the forced-direct guard.
				m.realtime.unindex(d)
			}
		}
	}
}

// applyCustomListsLocked indexes the flat Custom Proxied/Blocked/Direct lists.
// Caller holds mu; the sets were reset by rebuildLocked.
func (m *Matcher) applyCustomListsLocked() {
	for _, d := range m.customDirect {
		m.direct.index(d, RuleCustomDirect)
	}
	for _, d := range m.customBlocked {
		m.blocked.index(d, RuleCustomBlock)
	}
	for _, d := range m.customProxied {
		m.proxied.index(d, RuleCustomProxy)
		m.realtime.unindex(d)
	}
}

// applyManualOverridesLocked indexes the live-log decisions into their own tier.
// The marker says the operator chose the domain manually; the action comes from
// the list that currently holds it, so a later status edit cannot leave a stale
// action behind. Caller holds mu and has already rebuilt the base indexes.
func (m *Matcher) applyManualOverridesLocked() {
	for _, raw := range m.manualPatterns {
		d := normalizeDomain(raw)
		if d == "" {
			continue
		}
		// A marker is only meaningful while the domain is still in one of the
		// routing lists. Paused domains are deliberately not overrides: they are
		// a display state, not a routing decision.
		switch {
		case containsPattern(m.customBlocked, d):
			m.manualBlocked.index(d, RuleManualBlock)
		case containsPattern(m.customDirect, d):
			m.manualDirect.index(d, RuleManualDirect)
		case containsPattern(m.customProxied, d):
			m.manualProxied.index(d, RuleManualProxy)
		}
	}
}

// containsPattern reports whether list holds pattern after the same normalisation
// index applies. It compares the full pattern, including a leading "*.": an
// override of "*.example.com" is not an override of "example.com".
func containsPattern(list []string, pattern string) bool {
	for _, entry := range list {
		if normalizeDomain(entry) == pattern {
			return true
		}
	}
	return false
}

// normalizeDomain lowercases a name and strips the trailing root label. DNS names
// are case-insensitive, and the rule index is keyed without the root dot.
func normalizeDomain(domain string) string {
	d := strings.TrimSuffix(strings.TrimSpace(domain), ".")
	return strings.ToLower(d)
}

// SplitDomainEntries flattens a list that may carry several names in one entry.
// The dashboard's single-line "Add" box used to store a pasted list as one
// space-separated string, which the matcher could never match — every domain in
// it stayed unblocked and the Domains page showed one meaningless row. Splitting
// here repairs those records on load and keeps every client honest.
func SplitDomainEntries(list []string) []string {
	out := make([]string, 0, len(list))
	for _, entry := range list {
		for _, d := range strings.FieldsFunc(entry, func(r rune) bool {
			return r == ',' || r == ';' || unicode.IsSpace(r)
		}) {
			if d != "" {
				out = append(out, d)
			}
		}
	}
	return out
}

// Match resolves a domain against the global rule set.
func (m *Matcher) Match(domain string) (Action, string) {
	return m.match(domain, nil)
}

// MatchDetail returns the action, rule label and the pattern that matched (the
// exact host or "*.base"). It is the query log's entry point; Match keeps the
// two-value form every other caller uses.
func (m *Matcher) MatchDetail(domain string) (Action, string, string) {
	return m.matchDetail(domain, nil)
}

// MatchForClient resolves a domain on behalf of a client. The per-client policy
// selection is accepted for API compatibility but no longer narrows the result:
// the only rules this build indexes are the operator's own admin-wide lists and
// groups, which apply to every client.
func (m *Matcher) MatchForClient(domain string, clientPolicies []string) (Action, string) {
	return m.match(domain, clientPolicies)
}

// match is the single implementation behind both entry points, so the global and
// per-client paths cannot drift apart in precedence or in rule handling.
func (m *Matcher) match(domain string, policies []string) (Action, string) {
	action, rule, _ := m.matchDetail(domain, policies)
	return action, rule
}

func (m *Matcher) matchDetail(domain string, _ []string) (Action, string, string) {
	return m.matchDetailLower(normalizeDomain(domain), 0)
}

// MatchDetailLower is MatchDetail for a name the resolver has already
// normalised: lower case, trimmed and with the trailing dot removed. It skips
// the second normalisation pass on the query path. It is the query-type-agnostic
// form; a $dnstype rule never matches through it.
func (m *Matcher) MatchDetailLower(d string) (Action, string, string) {
	return m.matchDetailLower(d, 0)
}

// MatchDetailLowerQ is MatchDetailLower for one DNS query type, so a blocklist
// rule compiled with $dnstype applies only to the type it names.
func (m *Matcher) MatchDetailLowerQ(d string, qtype uint16) (Action, string, string) {
	return m.matchDetailLower(d, qtype)
}

// MatchDetailLowerQForProfile resolves one name for a specific filtering
// profile. Empty or "default" uses the existing merged index; unknown ids fall
// back to Default so a deleted profile cannot disable a client's protection.
func (m *Matcher) MatchDetailLowerQForProfile(d string, qtype uint16, profile string) (Action, string, string) {
	return m.matchDetailLowerFor(d, qtype, strings.TrimSpace(profile))
}

// ManualMatch reports the live-log decision for a domain, if any. The resolver
// consults it before custom records so a manual decision cannot be shadowed by an
// A/CNAME override; matchDetailLower and Explain consult it first as well.
func (m *Matcher) ManualMatch(domain string) (Action, string, string, bool) {
	return m.manualMatchLower(normalizeDomain(domain))
}

// ManualMatchLower is ManualMatch for a name the resolver already normalised.
func (m *Matcher) ManualMatchLower(d string) (Action, string, string, bool) {
	return m.manualMatchLower(d)
}

func (m *Matcher) manualMatchLower(d string) (Action, string, string, bool) {
	if d == "" {
		return ActionDirect, "", "", false
	}
	snap := m.snapshot.Load()
	if snap == nil {
		return ActionDirect, "", "", false
	}
	return snap.lookupManual(d)
}

// lookupManual finds the most specific live-log rule. Exact hosts are checked
// before wildcard parents, and both walks go from the queried name outward, so an
// exact manual rule beats a broader manual wildcard regardless of which action
// each chose. A manual wildcard is an exception for every host in its subtree.
func (s *matcherSnapshot) lookupManual(d string) (Action, string, string, bool) {
	// The live-log override plane is almost always empty. Every query used to
	// walk all of its labels against three rule sets even then; a three-map
	// length check is cheaper than the first label probe.
	if s.manualDirect.size()+s.manualBlocked.size()+s.manualProxied.size() == 0 {
		return ActionDirect, "", "", false
	}
	type set struct {
		action Action
		rs     *ruleSet
	}
	sets := [...]set{
		{ActionDirect, s.manualDirect},
		{ActionBlock, s.manualBlocked},
		{ActionProxy, s.manualProxied},
	}

	// Exact matches, from the queried name up through its parents.
	for candidate := d; candidate != ""; {
		for _, entry := range sets {
			if name, ok := entry.rs.exact[candidate]; ok {
				return entry.action, name, candidate, true
			}
		}
		dot := strings.IndexByte(candidate, '.')
		if dot < 0 {
			break
		}
		candidate = candidate[dot+1:]
	}

	// Wildcard matches, most specific parent first.
	for i := 0; i < len(d); {
		dot := strings.IndexByte(d[i:], '.')
		if dot < 0 {
			break
		}
		i += dot + 1
		if i >= len(d) {
			break
		}
		parent := d[i:]
		for _, entry := range sets {
			if name, ok := entry.rs.wildcard[parent]; ok {
				return entry.action, name, "*." + parent, true
			}
		}
	}
	return ActionDirect, "", "", false
}

func (m *Matcher) matchDetailLower(d string, qtype uint16) (Action, string, string) {
	return m.matchDetailLowerFor(d, qtype, "")
}

func (m *Matcher) matchDetailLowerFor(d string, qtype uint16, profile string) (Action, string, string) {
	if d == "" {
		return ActionDirect, "Direct", ""
	}
	snap := m.snapshot.Load()
	if snap == nil {
		return ActionDirect, "Direct", ""
	}
	cache := m.verdictsFor(snap)
	if v, ok := cache.get(d, qtype, profile); ok {
		return v.action, v.rule, v.pattern
	}
	action, rule, pattern := matchDetailSnap(snap, d, qtype, profile)
	cache.put(d, qtype, profile, matcherVerdict{action: action, rule: rule, pattern: pattern})
	return action, rule, pattern
}

// blockMatch consults the effective profile. Default keeps the single merged
// index; a non-default profile checks its allow indexes, then each selected list.
func (snap *matcherSnapshot) blockMatch(profile, d string, qtype uint16) (bool, string, string) {
	if profile == "" || profile == "default" {
		if snap.blockIndex == nil {
			return false, "", ""
		}
		return snap.blockIndex.MatchNormalizedQ(d, qtype)
	}
	p, ok := snap.filterProfiles[profile]
	if !ok {
		if snap.blockIndex == nil {
			return false, "", ""
		}
		return snap.blockIndex.MatchNormalizedQ(d, qtype)
	}
	for _, allow := range p.Allow {
		if _, _, matched := allow.AllowMatchNormalizedQ(d, qtype); matched {
			return false, "", ""
		}
	}
	for _, list := range p.Lists {
		if _, _, matched := list.AllowMatchNormalizedQ(d, qtype); matched {
			return false, "", ""
		}
		if blocked, source, pattern := list.BlockMatchNormalizedQ(d, qtype); blocked {
			return true, source, pattern
		}
	}
	return false, "", ""
}

// allowOnlyDecision reports whether a profile is in allowlist-only mode and,
// when it is, whether this name is allowed. An unknown or Default profile is
// never closed.
func (snap *matcherSnapshot) allowOnlyDecision(profile, d string, qtype uint16) (closed, allowed bool) {
	if profile == "" || profile == "default" {
		return false, false
	}
	p, ok := snap.filterProfiles[profile]
	if !ok || !p.AllowOnly {
		return false, false
	}
	for _, allow := range p.Allow {
		if _, _, matched := allow.AllowMatchNormalizedQ(d, qtype); matched {
			return true, true
		}
	}
	return true, false
}

// matchDetailSnap is the uncached precedence walk.
func matchDetailSnap(snap *matcherSnapshot, d string, qtype uint16, profile string) (Action, string, string) {
	// The live-log decision is the operator's most specific statement of intent.
	// It outranks custom records, blocklists, forced-direct rules and every
	// custom list, including a broader wildcard in a lower tier.
	if action, rule, pattern, ok := snap.lookupManual(d); ok {
		return action, rule, pattern
	}

	// A profile in allowlist-only mode is a closed list. Nothing outside the
	// global/profile allowlist is reachable, and allowlisted names bypass every
	// blocklist and custom routing rule. Manual live-log decisions above still win.
	if closed, allowed := snap.allowOnlyDecision(profile, d, qtype); closed {
		if allowed {
			return ActionDirect, "Allowlist", ""
		}
		return ActionBlock, "Profile allowlist", ""
	}

	// Precedence: the operator's whitelist, then blocks, then the forced-direct
	// real-time plane, then proxy rules.
	//
	// Blocks outrank the real-time set on purpose. An operator who typed a name
	// into Custom Block asked for it to stop resolving, which is a stronger
	// statement than "do not proxy this".
	if name, pattern, ok := snap.direct.lookupPattern(d); ok {
		return ActionDirect, name, pattern
	}
	if name, pattern, ok := snap.blocked.lookupPattern(d); ok {
		return ActionBlock, name, pattern
	}
	// List blocks sit below the operator's own rules. A list exception returns
	// blocked=false here, so it can suppress a list block without overriding an
	// explicit Custom Block above or a proxy rule below.
	if blocked, source, pattern := snap.blockMatch(profile, d, qtype); blocked {
		return ActionBlock, "Blocklist: " + source, pattern
	}
	if name, pattern, ok := snap.realtime.lookupPattern(d); ok {
		return ActionDirect, name, pattern
	}
	if name, pattern, ok := snap.proxied.lookupPattern(d); ok {
		return ActionProxy, name, pattern
	}
	return ActionDirect, "Direct", ""
}

// RuleMatch is one rule or list that matched a name. Matches are ordered by
// resolver precedence, so a tester can show not only the winner but also the
// competing instruction that lost to it.
type RuleMatch struct {
	Action   string `json:"action"`
	Rule     string `json:"rule"`
	Pattern  string `json:"pattern,omitempty"`
	Source   string `json:"source,omitempty"`
	Priority int    `json:"priority"`
}

// Explanation is the ordered decision behind a name: which stage answered, the
// rule and pattern that matched, and whether an allowlist suppressed a blocklist
// rule. It is the support-facing counterpart to MatchDetail, which only carries
// what the query log needs.
type Explanation struct {
	Action            string      `json:"action"`
	Rule              string      `json:"rule"`
	Pattern           string      `json:"pattern,omitempty"`
	Source            string      `json:"source,omitempty"`
	BlocklistSource   string      `json:"blocklist_source,omitempty"`
	BlocklistPattern  string      `json:"blocklist_pattern,omitempty"`
	AllowSource       string      `json:"allow_source,omitempty"`
	AllowPattern      string      `json:"allow_pattern,omitempty"`
	SuppressedSource  string      `json:"suppressed_source,omitempty"`
	SuppressedPattern string      `json:"suppressed_pattern,omitempty"`
	CustomRecord      string      `json:"custom_record,omitempty"`
	Matches           []RuleMatch `json:"matches,omitempty"`
	// Conflict explains when two operator instructions disagree and which one
	// the resolver actually applies, for example a rewrite on a proxied name.
	Conflict string `json:"conflict,omitempty"`
}

const (
	qtypeA    uint16 = 1
	qtypeAAAA uint16 = 28
)

// Explain returns the same precedence the resolver uses, plus the allowlist,
// custom-record and competing-rule detail that MatchDetail deliberately leaves
// out. Keep this in step with matchDetailSnap: it is the one place the operator
// can see the whole decision chain.
func (m *Matcher) Explain(domain string) Explanation {
	return m.ExplainQ(domain, qtypeA)
}

// ExplainQ is Explain for one DNS query type. A nonzero qtype makes $dnstype
// rules visible and honours the resolver's rule that a proxied name's address
// answer outranks a custom record.
func (m *Matcher) ExplainQ(domain string, qtype uint16) Explanation {
	d := normalizeDomain(domain)
	snap := m.snapshot.Load()
	if snap == nil {
		return Explanation{Action: "DIRECT", Rule: "Direct", Source: "default"}
	}

	out := Explanation{}
	appendSetMatches(&out.Matches, d, ActionDirect, qtype, snap.manualDirect, "manual", 1)
	appendSetMatches(&out.Matches, d, ActionBlock, qtype, snap.manualBlocked, "manual", 1)
	appendSetMatches(&out.Matches, d, ActionProxy, qtype, snap.manualProxied, "manual", 1)

	record, recordSource := "", ""
	if ip, ok := snap.customRecords[d]; ok && ip != "" {
		record, recordSource = ip, "custom"
	}
	if record == "" && snap.blockIndex != nil {
		if ip, ok := snap.blockIndex.MatchRewriteNormalized(d); ok && ip != "" {
			record, recordSource = ip, "blocklist"
		}
	}
	if record != "" {
		label := "Custom Record"
		if recordSource == "blocklist" {
			label = "$dnsrewrite"
		}
		out.CustomRecord = record
		out.Matches = append(out.Matches, RuleMatch{
			Action: "CUSTOM", Rule: label, Pattern: d, Source: recordSource, Priority: 2,
		})
	}

	appendSetMatches(&out.Matches, d, ActionDirect, qtype, snap.direct, "custom", 3)
	appendSetMatches(&out.Matches, d, ActionBlock, qtype, snap.blocked, "custom", 4)

	allowSource, allowPattern, allowed := snap.blockIndex.AllowMatchNormalizedQ(d, qtype)
	blocked, blockSource, blockPattern := snap.blockIndex.BlockMatchNormalizedQ(d, qtype)
	if allowed {
		out.AllowSource, out.AllowPattern = allowSource, allowPattern
		out.Matches = append(out.Matches, RuleMatch{
			Action: "ALLOW", Rule: "Allowlist: " + allowSource, Pattern: allowPattern,
			Source: "blocklist", Priority: 5,
		})
	}
	if blocked {
		out.Matches = append(out.Matches, RuleMatch{
			Action: "BLOCK", Rule: "Blocklist: " + blockSource, Pattern: blockPattern,
			Source: "blocklist", Priority: 5,
		})
		if allowed {
			out.SuppressedSource, out.SuppressedPattern = blockSource, blockPattern
		} else {
			out.BlocklistSource, out.BlocklistPattern = blockSource, blockPattern
		}
	}

	appendSetMatches(&out.Matches, d, ActionDirect, qtype, snap.realtime, "realtime", 6)
	appendSetMatches(&out.Matches, d, ActionProxy, qtype, snap.proxied, "custom", 7)

	// Resolve the action with the same walk the resolver uses. A competing
	// instruction must never change the verdict shown to the operator; it is
	// reported in Matches instead.
	ruleAction, ruleName, rulePattern := matchDetailSnap(snap, d, qtype, "")
	action, rule, pattern, source := ruleAction.String(), ruleName, rulePattern, "default"
	if _, _, _, manualHit := snap.lookupManual(d); manualHit {
		source = "manual"
	}
	proxyOwnsAnswer := ruleAction == ActionProxy && (qtype == qtypeA || qtype == qtypeAAAA)
	if record != "" && source != "manual" && !proxyOwnsAnswer {
		action, rule, pattern, source = "CUSTOM", "Custom Record", d, recordSource
		if recordSource == "blocklist" {
			rule = "$dnsrewrite"
		}
	} else if record != "" && proxyOwnsAnswer {
		note := "custom record is ignored for A/AAAA because the name is proxied"
		if recordSource == "blocklist" {
			note = "a $dnsrewrite is ignored for A/AAAA because the name is proxied"
		}
		out.Conflict = note
	} else {
		for _, m := range out.Matches {
			if m.Action == action {
				source = m.Source
				break
			}
		}
	}

	out.Action, out.Rule, out.Pattern, out.Source = action, rule, pattern, source
	if out.Conflict == "" {
		out.Conflict = competingRulesText(action, out.Matches)
	}
	return out
}

// appendSetMatches records every match in one ruleset. The action argument is
// that set's action; qtype is accepted for signature symmetry with the qtype-
// aware blocklist calls and does not affect the operator's own indexed lists.
func appendSetMatches(dst *[]RuleMatch, d string, action Action, _ uint16, rs *ruleSet, source string, priority int) {
	for _, hit := range rs.lookupAll(d) {
		*dst = append(*dst, RuleMatch{
			Action: action.String(), Rule: hit.name, Pattern: hit.pattern,
			Source: source, Priority: priority,
		})
	}
}

// competingRulesText names the lower-precedence instructions that also matched,
// without changing the winner. It only speaks when the actions disagree: two
// Custom Block entries for the same name are not a conflict an operator needs to
// resolve.
func competingRulesText(action string, matches []RuleMatch) string {
	if len(matches) < 2 {
		return ""
	}
	winner := ""
	losers := []string{}
	seen := map[string]bool{}
	for _, m := range matches {
		if seen[m.Rule] {
			continue
		}
		seen[m.Rule] = true
		switch m.Action {
		case action:
			if winner == "" {
				winner = m.Rule
			}
		default:
			if !seen[m.Action] {
				losers = append(losers, m.Rule)
				seen[m.Action] = true
			}
		}
	}
	if winner == "" || len(losers) == 0 {
		return ""
	}
	return winner + " wins; " + strings.Join(losers, ", ") + " also matched"
}

// GetCustomRecord returns the custom DNS answer configured for a domain, if any.
func (m *Matcher) GetCustomRecord(domain string) (string, bool) {
	return m.GetCustomRecordLower(normalizeDomain(domain))
}

// GetCustomRecordLower is GetCustomRecord for a name the resolver already
// normalised, so the query hot path does not lower-case it twice.
func (m *Matcher) GetCustomRecordLower(d string) (string, bool) {
	snap := m.snapshot.Load()
	if snap == nil {
		return "", false
	}
	if ip, ok := snap.customRecords[d]; ok {
		return ip, true
	}
	if snap.blockIndex != nil {
		if ip, ok := snap.blockIndex.MatchRewriteNormalized(d); ok {
			return ip, true
		}
	}
	return "", false
}

// RuleCounts is the number of distinct rule domains indexed per action.
func (m *Matcher) RuleCounts() (direct, blocked, proxied int) {
	snap := m.snapshot.Load()
	if snap == nil {
		return 0, 0, 0
	}
	return snap.direct.size() + snap.realtime.size(), snap.blocked.size(), snap.proxied.size()
}

// SetCustomRules atomically rebuilds the operator's custom rule lists and custom A
// records. Safe for concurrent use and can be called repeatedly at runtime.
func (m *Matcher) SetCustomRules(customProxied, customBlocked, customDirect []string, customRecords map[string]string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.setCustomRulesLocked(customProxied, customBlocked, customDirect, customRecords, m.manualPatterns)
	m.rebuildLocked()
}

// SetCustomRulesAndManualOverrides replaces both the routing lists and the set of
// live-log markers in one rebuild. The panel uses this on save so a rule edit and
// its override marker become visible in the same published snapshot.
func (m *Matcher) SetCustomRulesAndManualOverrides(customProxied, customBlocked, customDirect []string, customRecords map[string]string, manual []string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.setCustomRulesLocked(customProxied, customBlocked, customDirect, customRecords, manual)
	m.rebuildLocked()
}

// SetManualOverrides replaces the live-log marker set without touching the lists.
func (m *Matcher) SetManualOverrides(manual []string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.manualPatterns = SplitDomainEntries(manual)
	m.rebuildLocked()
}

func (m *Matcher) setCustomRulesLocked(customProxied, customBlocked, customDirect []string, customRecords map[string]string, manual []string) {
	m.customProxied = SplitDomainEntries(customProxied)
	m.customBlocked = SplitDomainEntries(customBlocked)
	m.customDirect = SplitDomainEntries(customDirect)
	m.manualPatterns = SplitDomainEntries(manual)

	m.customRecords = make(map[string]string, len(customRecords))
	for d, ip := range customRecords {
		// The lookup side normalizes the queried name, so the key must be
		// normalized the same way: a configured "pin.example." never matched.
		d = normalizeDomain(d)
		ip = strings.TrimSpace(ip)
		if d != "" && ip != "" {
			m.customRecords[d] = ip
		}
	}
}

// SetBlockIndex publishes a compiled blocklist snapshot. The index is immutable;
// rebuilding happens off the query path and this pointer swap is the only write.
func (m *Matcher) SetBlockIndex(index *blocklist.Index) {
	m.SetFilterIndexes(index, nil)
}

// SetFilterIndexes publishes the Default merged index plus the non-default
// profiles. The profile map is immutable after publication; the filter service
// replaces it whole on every blocklist/profile rebuild.
func (m *Matcher) SetFilterIndexes(index *blocklist.Index, profiles map[string]FilterProfileIndex) {
	m.mu.Lock()
	m.blockIndex = index
	m.filterProfiles = profiles
	m.publishLocked()
	m.mu.Unlock()
}

// SetCustomGroups replaces the operator's named custom policy groups and reindexes.
func (m *Matcher) SetCustomGroups(groups []CustomGroup) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.customGroups = make([]CustomGroup, len(groups))
	for i, g := range groups {
		m.customGroups[i] = CustomGroup{
			Name:    g.Name,
			Action:  g.Action,
			Domains: slices.Clone(g.Domains),
			Enabled: g.Enabled,
		}
	}
	m.rebuildLocked()
}
