package dnssec

import (
	"net/netip"
	"strings"
)

// special-use reverse space. No public zone signs these names, and several
// recursive resolvers deliberately answer a DS query for them with a bare
// NXDOMAIN (no NSEC/NSEC3). The validator reads that as a stripped proof and
// reports Bogus, which is why ordinary LAN reverse lookups ("1.2.168.192.
// in-addr.arpa") filled the system log on installs whose pool resolves through
// Cloudflare, Google or Quad9. Skipping validation here is the standards-sane
// reading: there is no signed zone to validate.
var specialUseIPv4 = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"),
	netip.MustParsePrefix("10.0.0.0/8"),
	netip.MustParsePrefix("100.64.0.0/10"),  // CGNAT
	netip.MustParsePrefix("127.0.0.0/8"),    // loopback
	netip.MustParsePrefix("169.254.0.0/16"), // link-local
	netip.MustParsePrefix("172.16.0.0/12"),
	netip.MustParsePrefix("192.0.0.0/24"),   // IETF protocol assignments
	netip.MustParsePrefix("192.0.2.0/24"),   // TEST-NET-1
	netip.MustParsePrefix("192.88.99.0/24"), // 6to4 relay anycast (deprecated)
	netip.MustParsePrefix("192.168.0.0/16"),
	netip.MustParsePrefix("198.18.0.0/15"),   // benchmarking
	netip.MustParsePrefix("198.51.100.0/24"), // TEST-NET-2
	netip.MustParsePrefix("203.0.113.0/24"),  // TEST-NET-3
	netip.MustParsePrefix("240.0.0.0/4"),     // reserved, incl. broadcast
}

var specialUseIPv6 = []netip.Prefix{
	netip.MustParsePrefix("::/128"),        // unspecified
	netip.MustParsePrefix("::1/128"),       // loopback
	netip.MustParsePrefix("::ffff:0:0/96"), // IPv4-mapped
	netip.MustParsePrefix("100::/64"),      // discard-only
	netip.MustParsePrefix("2001:db8::/32"), // documentation
	netip.MustParsePrefix("fc00::/7"),      // unique local
	netip.MustParsePrefix("fe80::/10"),     // link-local
	netip.MustParsePrefix("ff00::/8"),      // multicast
}

// SpecialUseName reports whether name belongs to a private, link-local,
// documentation or otherwise special-use reverse namespace that no public zone
// signs. Partial names (for example the "168.192.in-addr.arpa" a DS walk asks
// for) are recognised by their prefix, so the whole subtree is skipped.
func SpecialUseName(name string) bool {
	name = strings.ToLower(strings.TrimSuffix(strings.TrimSpace(name), "."))
	if name == "" {
		return false
	}
	if prefix, ok := reverseIPv4Prefix(name); ok {
		return prefixInAny(prefix, specialUseIPv4)
	}
	if prefix, ok := reverseIPv6Prefix(name); ok {
		return prefixInAny(prefix, specialUseIPv6)
	}
	return false
}

func prefixInAny(prefix netip.Prefix, list []netip.Prefix) bool {
	for _, special := range list {
		// A prefix shorter than the special-use block (for example "0.in-addr.arpa"
		// against 10/8) is not wholly inside it; only equal-or-longer matches count.
		if prefix.Bits() >= special.Bits() && special.Contains(prefix.Addr()) {
			return true
		}
	}
	return false
}

// reverseIPv4Prefix rebuilds the network prefix encoded by a name such as
// "1.2.168.192.in-addr.arpa" (192.168.2.0/24). Missing octets are zero-filled,
// which is exactly the prefix a partial name denotes.
func reverseIPv4Prefix(name string) (netip.Prefix, bool) {
	const suffix = ".in-addr.arpa"
	if name == "in-addr.arpa" || !strings.HasSuffix(name, suffix) {
		return netip.Prefix{}, false
	}
	labels := strings.Split(strings.TrimSuffix(name, suffix), ".")
	if len(labels) == 0 || len(labels) > 4 {
		return netip.Prefix{}, false
	}
	var octets [4]byte
	for i, label := range labels {
		value, ok := parseOctet(label)
		if !ok {
			return netip.Prefix{}, false
		}
		// Labels are least-significant first: "1.2.168.192" is 192.168.2.1.
		octets[len(labels)-1-i] = value
	}
	return netip.PrefixFrom(netip.AddrFrom4(octets), 8*len(labels)), true
}

// reverseIPv6Prefix rebuilds the network prefix encoded by a name such as
// "8.b.d.0.1.0.0.2.ip6.arpa" (2001:db8::/32).
func reverseIPv6Prefix(name string) (netip.Prefix, bool) {
	const suffix = ".ip6.arpa"
	if name == "ip6.arpa" || !strings.HasSuffix(name, suffix) {
		return netip.Prefix{}, false
	}
	labels := strings.Split(strings.TrimSuffix(name, suffix), ".")
	if len(labels) == 0 || len(labels) > 32 {
		return netip.Prefix{}, false
	}
	var raw [16]byte
	for i, label := range labels {
		if len(label) != 1 {
			return netip.Prefix{}, false
		}
		nibble, ok := parseHexNibble(label[0])
		if !ok {
			return netip.Prefix{}, false
		}
		// Labels are least-significant first, and a partial name covers only the
		// most significant nibbles of the address: "d.f" is fd00::/8, not the
		// low nibbles of a 32-label address.
		position := len(labels) - 1 - i
		if position%2 == 0 {
			raw[position/2] |= nibble << 4
		} else {
			raw[position/2] |= nibble
		}
	}
	return netip.PrefixFrom(netip.AddrFrom16(raw), 4*len(labels)), true
}

func parseOctet(label string) (byte, bool) {
	if label == "" || len(label) > 3 {
		return 0, false
	}
	value := 0
	for _, r := range label {
		if r < '0' || r > '9' {
			return 0, false
		}
		value = value*10 + int(r-'0')
	}
	if value > 255 {
		return 0, false
	}
	return byte(value), true
}

func parseHexNibble(r byte) (byte, bool) {
	switch {
	case r >= '0' && r <= '9':
		return r - '0', true
	case r >= 'a' && r <= 'f':
		return r - 'a' + 10, true
	default:
		return 0, false
	}
}
