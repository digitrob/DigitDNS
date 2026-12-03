package matcher

import (
	"testing"

	"digitdns/internal/blocklist"
)

func TestFilterProfilesSelectListsAndAllowlist(t *testing.T) {
	base, _ := blocklist.ParseSource(blocklist.Source{Name: "base", Enabled: true, Text: "||ads.example^\n"})
	kids, _ := blocklist.ParseSource(blocklist.Source{Name: "kids", Enabled: true, Text: "||kids.example^\n"})
	allow := blocklist.Merge(nil, []string{"kids.example"})
	closedAllow := blocklist.Merge(nil, []string{"school.example"})

	m := NewMatcher()
	m.SetFilterIndexes(base, map[string]FilterProfileIndex{
		"kids":   {Lists: []*blocklist.Index{base, kids}, Allow: []*blocklist.Index{allow}},
		"closed": {Lists: []*blocklist.Index{base, kids}, Allow: []*blocklist.Index{closedAllow}, AllowOnly: true},
		"none":   {},
	})

	if action, _, _ := m.MatchDetailLowerQForProfile("ads.example", 1, "kids"); action != ActionBlock {
		t.Errorf("kids profile did not inherit the base list: %v", action)
	}
	if action, _, _ := m.MatchDetailLowerQForProfile("kids.example", 1, ""); action != ActionDirect {
		t.Errorf("default profile saw the kids list: %v", action)
	}
	if action, _, _ := m.MatchDetailLowerQForProfile("kids.example", 1, "kids"); action != ActionDirect {
		t.Errorf("profile allowlist did not suppress the block: %v", action)
	}
	if action, _, _ := m.MatchDetailLowerQForProfile("ads.example", 1, "none"); action != ActionDirect {
		t.Errorf("none profile did not suppress the base list: %v", action)
	}
	if action, _, _ := m.MatchDetailLowerQForProfile("ads.example", 1, "missing"); action != ActionBlock {
		t.Errorf("unknown profile did not fall back to Default: %v", action)
	}
	if action, _, _ := m.MatchDetailLowerQForProfile("school.example", 1, "closed"); action != ActionDirect {
		t.Errorf("allowlist-only profile blocked an allowed domain: %v", action)
	}
	if action, rule, _ := m.MatchDetailLowerQForProfile("ads.example", 1, "closed"); action != ActionBlock || rule != "Profile allowlist" {
		t.Errorf("allowlist-only profile did not close the list: %v %q", action, rule)
	}
}
