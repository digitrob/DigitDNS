package blocklist

import "testing"

func TestParseAllowlistAcceptsTxtHostsAndAdGuardRules(t *testing.T) {
	domains, stats := ParseAllowlist(`! comment
plain.example
0.0.0.0 hosts.example
@@||adguard.example^
||*.wild.example^
@@||scoped.example^$client=192.0.2.1
@@||typed.example^$dnstype=AAAA
`)
	want := []string{"plain.example", "hosts.example", "adguard.example", "*.wild.example"}
	if len(domains) != len(want) {
		t.Fatalf("domains = %v, want %v", domains, want)
	}
	for i := range want {
		if domains[i] != want[i] {
			t.Errorf("domains[%d] = %q, want %q", i, domains[i], want[i])
		}
	}
	if stats.Parsed != 4 || stats.Skipped != 2 {
		t.Errorf("stats = %+v, want parsed=4 skipped=2", stats)
	}
}
