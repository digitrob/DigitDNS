package logbuffer

import (
	"fmt"
	"net/netip"
	"strings"
	"testing"
)

func reverseIPv6(addr string) string {
	ip := netip.MustParseAddr(addr).As16()
	labels := make([]string, 0, 32)
	for i := len(ip) - 1; i >= 0; i-- {
		labels = append(labels, fmt.Sprintf("%x", ip[i]&0x0f))
		labels = append(labels, fmt.Sprintf("%x", ip[i]>>4))
	}
	return strings.Join(labels, ".") + ".ip6.arpa"
}

func TestPrivateReverseFilter(t *testing.T) {
	tests := []struct {
		name string
		line string
		want bool
	}{
		{
			name: "rfc1918 192.168",
			line: `[DNSSEC] Bogus answer for 1.2.168.192.in-addr.arpa./PTR from upstream: no-DS proof`,
			want: true,
		},
		{
			name: "rfc1918 10",
			line: `[DNSSEC] Bogus answer for 1.0.0.10.in-addr.arpa./PTR`,
			want: true,
		},
		{
			name: "cgnat",
			line: `[DNSSEC] Bogus answer for lb._dns-sd._udp.117.195.68.100.in-addr.arpa./PTR`,
			want: true,
		},
		{
			name: "loopback",
			line: `[DNSSEC] Bogus answer for 1.0.0.127.in-addr.arpa./PTR`,
			want: true,
		},
		{
			name: "public ipv4 reverse",
			line: `[DNSSEC] Bogus answer for 4.4.8.8.in-addr.arpa./PTR`,
			want: false,
		},
		{
			name: "public ipv6 reverse",
			line: `[DNSSEC] Bogus answer for ` + reverseIPv6("2606:4700::1111") + `./PTR`,
			want: false,
		},
		{
			name: "ula ipv6 reverse",
			line: `[DNSSEC] Bogus answer for ` + reverseIPv6("fd12:3456::1") + `./PTR`,
			want: true,
		},
		{
			name: "non-reverse line",
			line: `[DNS] upstream failed for example.com`,
			want: false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := IsPrivateReverseLine(tt.line); got != tt.want {
				t.Errorf("IsPrivateReverseLine(%q) = %v, want %v", tt.line, got, tt.want)
			}
		})
	}
}

func TestFilterPrivateReverseKeepsPublicLines(t *testing.T) {
	lines := []string{
		`[DNSSEC] Bogus answer for 1.2.168.192.in-addr.arpa./PTR`,
		`[DNS] upstream failed for example.com`,
		`[DNSSEC] Bogus answer for 4.4.8.8.in-addr.arpa./PTR`,
	}
	got := FilterPrivateReverse(lines)
	if len(got) != 2 {
		t.Fatalf("filtered lines = %v, want 2", got)
	}
	if got[0] != lines[1] || got[1] != lines[2] {
		t.Fatalf("filtered lines = %v, want the public lines unchanged", got)
	}
}
