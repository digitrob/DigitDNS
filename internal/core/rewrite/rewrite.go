// Package rewrite parses and validates the values an operator stores in
// custom_records. The value decides the record type, so the dashboard, the
// resolver and the importer all agree on what a line means:
//
//	192.0.2.10              A
//	2001:db8::10            AAAA
//	nas.lab                 CNAME
//	TXT "hello"             TXT (AdGuard $dnsrewrite)
//	NXDOMAIN|REFUSED|SERVFAIL  synthetic response
//
// Values are stored normalised (lower-case hostnames, canonical IP text) so a
// rewrite written by the web panel, Android or an importer compares equal.
package rewrite

import (
	"fmt"
	"net"
	"sort"
	"strings"

	"golang.org/x/net/idna"
)

// Kind is the record type a custom_records value produces.
type Kind int

const (
	KindInvalid Kind = iota
	KindA
	KindAAAA
	KindCNAME
	KindTXT
	KindNXDOMAIN
	KindRefused
	KindServfail
)

// String returns the label the dashboard and query log show.
func (k Kind) String() string {
	switch k {
	case KindA:
		return "A"
	case KindAAAA:
		return "AAAA"
	case KindCNAME:
		return "CNAME"
	case KindTXT:
		return "TXT"
	case KindNXDOMAIN:
		return "NXDOMAIN"
	case KindRefused:
		return "REFUSED"
	case KindServfail:
		return "SERVFAIL"
	default:
		return ""
	}
}

// IsAddress reports whether the record answers an A/AAAA question.
func (k Kind) IsAddress() bool {
	return k == KindA || k == KindAAAA
}

// IsSpecial reports whether the record is a synthetic response code.
func (k Kind) IsSpecial() bool {
	return k == KindNXDOMAIN || k == KindRefused || k == KindServfail
}

// Record is one parsed custom_records value.
type Record struct {
	Kind  Kind
	Value string
}

const (
	txtPrefix    = "TXT "
	maxCNAMEHops = 16
)

// Parse classifies a raw custom_records value. An unparseable value returns
// KindInvalid; callers decide whether to reject it (the save path does) or fall
// through to the normal resolver path (legacy data).
func Parse(raw string) Record {
	v := strings.TrimSpace(raw)
	if v == "" {
		return Record{Kind: KindInvalid}
	}
	switch strings.ToUpper(v) {
	case "NXDOMAIN":
		return Record{Kind: KindNXDOMAIN, Value: "NXDOMAIN"}
	case "REFUSED":
		return Record{Kind: KindRefused, Value: "REFUSED"}
	case "SERVFAIL":
		return Record{Kind: KindServfail, Value: "SERVFAIL"}
	}
	if len(v) >= len(txtPrefix) && strings.EqualFold(v[:len(txtPrefix)], txtPrefix) {
		text := strings.TrimSpace(v[len(txtPrefix):])
		text = strings.TrimSpace(strings.Trim(text, `"`))
		if text == "" {
			return Record{Kind: KindInvalid}
		}
		return Record{Kind: KindTXT, Value: text}
	}
	if ip := net.ParseIP(v); ip != nil {
		if ip.To4() != nil {
			return Record{Kind: KindA, Value: ip.String()}
		}
		return Record{Kind: KindAAAA, Value: ip.String()}
	}
	// A four-part all-numeric value is an address the operator mistyped, not a
	// hostname: turning "999.1.1.1" into a CNAME would send queries to a name
	// nobody owns instead of surfacing the typo.
	if looksLikeBrokenIPv4(v) {
		return Record{Kind: KindInvalid}
	}
	host, ok := NormalizeHostname(v)
	if !ok {
		return Record{Kind: KindInvalid}
	}
	return Record{Kind: KindCNAME, Value: host}
}

func looksLikeBrokenIPv4(value string) bool {
	parts := strings.Split(value, ".")
	if len(parts) != 4 {
		return false
	}
	for _, part := range parts {
		if part == "" {
			return false
		}
		for _, r := range part {
			if r < '0' || r > '9' {
				return false
			}
		}
	}
	return true
}

// NormalizeHostname lower-cases a hostname, drops one trailing dot and rejects
// names the resolver could never key. Single-label names such as "nas" are
// accepted: they are the point of local DNS.
func NormalizeHostname(raw string) (string, bool) {
	h := strings.TrimSuffix(strings.ToLower(strings.TrimSpace(raw)), ".")
	if h == "" || strings.Contains(h, "*") {
		return "", false
	}
	ascii, err := idna.Lookup.ToASCII(h)
	if err != nil {
		return "", false
	}
	ascii = strings.TrimSuffix(strings.ToLower(ascii), ".")
	if ascii == "" || len(ascii) > 253 {
		return "", false
	}
	for _, label := range strings.Split(ascii, ".") {
		if label == "" || len(label) > 63 || strings.HasPrefix(label, "-") || strings.HasSuffix(label, "-") {
			return "", false
		}
	}
	return ascii, true
}

// NormalizeMap validates a complete custom_records map and returns it in the
// canonical form the matcher stores. A rejected entry is reported with the
// reason names the operator typed so the panel can point at the line; the
// returned map never contains an entry that was rejected.
//
// The whole map is checked because a CNAME loop is a property of several
// entries: "a -> b" is valid alone and a loop once "b -> a" is added.
func NormalizeMap(records map[string]string) (map[string]string, []string) {
	out := make(map[string]string, len(records))
	problems := make([]string, 0)
	keys := make([]string, 0, len(records))
	for host := range records {
		keys = append(keys, host)
	}
	sort.Strings(keys)

	for _, host := range keys {
		h, ok := NormalizeHostname(host)
		if !ok {
			problems = append(problems, fmt.Sprintf("%q is not a valid hostname", host))
			continue
		}
		rec := Parse(records[host])
		if rec.Kind == KindInvalid {
			problems = append(problems, fmt.Sprintf("%s: %q is not an address, CNAME target, TXT value or NXDOMAIN/REFUSED/SERVFAIL", h, strings.TrimSpace(records[host])))
			continue
		}
		if rec.Kind == KindCNAME && rec.Value == h {
			problems = append(problems, fmt.Sprintf("%s: a CNAME cannot point at itself", h))
			continue
		}
		if _, exists := out[h]; exists {
			problems = append(problems, fmt.Sprintf("%s: duplicate hostname", h))
			continue
		}
		out[h] = rec.Value
	}

	// Detect loops among the entries that survived individual validation. The
	// members of a cycle are removed together, because keeping "b -> a" after
	// dropping "a -> b" would leave a chain pointing at a name that no longer
	// has a local answer.
	reported := make(map[string]bool)
	for _, start := range keys {
		h, ok := NormalizeHostname(start)
		if !ok {
			continue
		}
		if _, ok := out[h]; !ok || reported[h] {
			continue
		}
		seen := map[string]bool{h: true}
		cur := h
		var cycle []string
		for hop := 0; hop < maxCNAMEHops; hop++ {
			rec := Parse(out[cur])
			if rec.Kind != KindCNAME {
				break
			}
			cur = rec.Value
			if seen[cur] {
				cycle = append(cycle, cur)
				break
			}
			seen[cur] = true
		}
		if len(cycle) == 0 {
			continue
		}
		members := make([]string, 0, len(seen))
		for member := range seen {
			if _, ok := out[member]; ok {
				members = append(members, member)
			}
		}
		sort.Strings(members)
		problems = append(problems, fmt.Sprintf("%s: CNAME loop (%s)", h, strings.Join(members, " -> ")))
		for _, member := range members {
			delete(out, member)
			reported[member] = true
		}
	}
	return out, problems
}
