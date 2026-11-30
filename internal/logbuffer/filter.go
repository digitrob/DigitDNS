package logbuffer

import (
	"net/netip"
	"strings"
)

var cgnat = netip.MustParsePrefix("100.64.0.0/10")

// IsPrivateReverseLine reports whether line names a private or local reverse-DNS
// zone. The system log receives DNSSEC validation warnings for LAN reverse
// lookups (for example 1.2.168.192.in-addr.arpa) that are correct but noisy;
// this predicate is the one switch that suppresses them.
func IsPrivateReverseLine(line string) bool {
	lower := strings.ToLower(line)
	if idx := strings.Index(lower, ".in-addr.arpa"); idx >= 0 {
		return privateIPv4Reverse(lower[:idx])
	}
	if idx := strings.Index(lower, ".ip6.arpa"); idx >= 0 {
		return privateIPv6Reverse(lower[:idx])
	}
	return false
}

// FilterPrivateReverse returns lines with private reverse-DNS noise removed.
// The input slice is not modified; callers that need the raw buffer keep it.
func FilterPrivateReverse(lines []string) []string {
	out := make([]string, 0, len(lines))
	for _, line := range lines {
		if !IsPrivateReverseLine(line) {
			out = append(out, line)
		}
	}
	return out
}

func privateIPv4Reverse(prefix string) bool {
	fields := strings.Fields(prefix)
	if len(fields) == 0 {
		return false
	}
	labels := strings.Split(fields[len(fields)-1], ".")
	if len(labels) < 4 {
		return false
	}
	last := labels[len(labels)-4:]
	for _, label := range last {
		if label == "" || len(label) > 3 {
			return false
		}
		for _, r := range label {
			if r < '0' || r > '9' {
				return false
			}
		}
	}
	addr, err := netip.ParseAddr(last[3] + "." + last[2] + "." + last[1] + "." + last[0])
	if err != nil {
		return false
	}
	return addr.IsPrivate() || addr.IsLoopback() || addr.IsLinkLocalUnicast() ||
		addr.IsUnspecified() || cgnat.Contains(addr)
}

func privateIPv6Reverse(prefix string) bool {
	fields := strings.Fields(prefix)
	if len(fields) == 0 {
		return false
	}
	labels := strings.Split(fields[len(fields)-1], ".")
	if len(labels) < 32 {
		return false
	}
	nibbles := labels[len(labels)-32:]
	var b strings.Builder
	b.Grow(39)
	for i := len(nibbles) - 1; i >= 0; i-- {
		if len(nibbles[i]) != 1 {
			return false
		}
		b.WriteString(nibbles[i])
		if (len(nibbles)-1-i)%4 == 3 && i > 0 {
			b.WriteByte(':')
		}
	}
	addr, err := netip.ParseAddr(b.String())
	if err != nil {
		return false
	}
	return addr.IsPrivate() || addr.IsLoopback() || addr.IsLinkLocalUnicast() || addr.IsUnspecified()
}
