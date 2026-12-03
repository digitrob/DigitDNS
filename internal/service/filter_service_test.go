package service

import (
	"path/filepath"
	"testing"
	"time"

	"digitdns/internal/core/matcher"
	"digitdns/internal/crypto"
	"digitdns/internal/database"
)

func openFilterTestDB(t *testing.T) *database.DB {
	t.Helper()
	dir := t.TempDir()
	cipher, err := crypto.LoadOrGenerateMasterKey(filepath.Join(dir, "filter.key"))
	if err != nil {
		t.Fatalf("cipher: %v", err)
	}
	db, err := database.Open(filepath.Join(dir, "filter.db"), cipher)
	if err != nil {
		t.Fatalf("database: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

func TestFilterServiceCompilesAndAppliesPolicy(t *testing.T) {
	db := openFilterTestDB(t)
	m := matcher.NewMatcher()
	f := NewFilterService(db, m)

	list := database.FilterList{ID: "one", Name: "Test list", Enabled: true}
	if err := db.SaveFilterList(list); err != nil {
		t.Fatalf("save list: %v", err)
	}
	if err := db.SaveFilterSource("one", "||tracker.example^\n"); err != nil {
		t.Fatalf("save source: %v", err)
	}
	f.rebuild()

	if action, rule, _ := m.MatchDetail("tracker.example"); action != matcher.ActionBlock || rule != "Blocklist: Test list" {
		t.Fatalf("blocked = (%v, %q)", action, rule)
	}

	settings := database.DefaultFilteringSettings()
	settings.Allowlist = []string{"tracker.example"}
	if err := f.SaveSettings(settings); err != nil {
		t.Fatalf("save settings: %v", err)
	}
	f.rebuild()
	if action, _, _ := m.MatchDetail("tracker.example"); action != matcher.ActionDirect {
		t.Fatal("allowlist did not suppress the list")
	}

	settings.Enabled = false
	if err := f.SaveSettings(settings); err != nil {
		t.Fatalf("save disabled settings: %v", err)
	}
	f.rebuild()
	if action, _, _ := m.MatchDetail("tracker.example"); action != matcher.ActionDirect {
		t.Fatal("disabled filtering still blocked")
	}

	settings.Enabled = true
	settings.BlockMode = database.FilterBlockNXDOMAIN
	settings.BlockTTL = 42
	if err := f.SaveSettings(settings); err != nil {
		t.Fatalf("save nxdomain settings: %v", err)
	}
	mode, ttl := f.BlockPolicy()
	if mode != database.FilterBlockNXDOMAIN || ttl != 42 {
		t.Fatalf("block policy = %q/%d", mode, ttl)
	}
	// SaveSettings publishes the policy and rebuilds in the background; let that
	// goroutine finish before t.Cleanup closes the database.
	time.Sleep(50 * time.Millisecond)
}

func TestFilterServiceKeepsRewriteOnlyCustomRulesInTheIndex(t *testing.T) {
	db := openFilterTestDB(t)
	m := matcher.NewMatcher()
	f := NewFilterService(db, m)

	settings := database.DefaultFilteringSettings()
	settings.CustomRules = "||rewrite.example^$dnsrewrite=192.0.2.44"
	if err := db.SaveFilteringSettings(settings); err != nil {
		t.Fatalf("save settings: %v", err)
	}
	f.rebuild()

	if ip, ok := m.GetCustomRecord("child.rewrite.example"); !ok || ip != "192.0.2.44" {
		t.Fatalf("custom rewrite = (%q, %v), want (192.0.2.44, true)", ip, ok)
	}
	status, err := f.Status()
	if err != nil {
		t.Fatalf("status: %v", err)
	}
	if status.TotalRules == 0 || status.TotalDomains == 0 {
		t.Fatalf("rewrite-only index was discarded: rules=%d domains=%d", status.TotalRules, status.TotalDomains)
	}

	settings.Enabled = false
	if err := db.SaveFilteringSettings(settings); err != nil {
		t.Fatalf("disable settings: %v", err)
	}
	f.rebuild()
	if ip, ok := m.GetCustomRecord("child.rewrite.example"); ok {
		t.Fatalf("disabled filtering still rewrites to %q", ip)
	}
}

func TestFilterServiceRejectsPrivateURLs(t *testing.T) {
	if err := validateListURL("https://127.0.0.1/list.txt"); err == nil {
		t.Fatal("private URL was accepted")
	}
	if err := validateListURL("http://example.com/list.txt"); err == nil {
		t.Fatal("plain HTTP URL was accepted")
	}
}

func TestGithubRawMirror(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{
			in:   "https://raw.githubusercontent.com/hagezi/dns-blocklists/main/adblock/pro.txt",
			want: "https://cdn.jsdelivr.net/gh/hagezi/dns-blocklists@main/adblock/pro.txt",
		},
		{
			in:   "https://example.com/list.txt",
			want: "",
		},
		{
			in:   "https://raw.githubusercontent.com/owner/repo",
			want: "",
		},
	}
	for _, tc := range cases {
		if got := githubRawMirror(tc.in); got != tc.want {
			t.Errorf("githubRawMirror(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestAllowlistSourceToggleControlsAllowOnlyProfile(t *testing.T) {
	db := openFilterTestDB(t)
	m := matcher.NewMatcher()
	f := NewFilterService(db, m)

	profile := database.FilterProfile{ID: "kid", Name: "Kid", Enabled: true, AllowOnly: true}
	if err := db.SaveFilterProfile(profile); err != nil {
		t.Fatalf("save profile: %v", err)
	}
	source, _, err := f.AddAllowlistSource("kid", "School", "", "school.example\n")
	if err != nil {
		t.Fatalf("add allowlist source: %v", err)
	}
	f.rebuild()

	if action, _, _ := m.MatchDetailLowerQForProfile("school.example", 1, "kid"); action != matcher.ActionDirect {
		t.Fatalf("enabled allowlist did not allow school.example: %v", action)
	}
	if action, _, _ := m.MatchDetailLowerQForProfile("other.example", 1, "kid"); action != matcher.ActionBlock {
		t.Fatalf("allow-only profile did not block other.example: %v", action)
	}

	if err := f.SetAllowlistSourceEnabled(source.ID, false); err != nil {
		t.Fatalf("disable allowlist source: %v", err)
	}
	f.rebuild()
	if action, _, _ := m.MatchDetailLowerQForProfile("school.example", 1, "kid"); action != matcher.ActionBlock {
		t.Fatalf("disabled allowlist still allowed school.example: %v", action)
	}

	if err := f.SetAllowlistSourceEnabled(source.ID, true); err != nil {
		t.Fatalf("enable allowlist source: %v", err)
	}
	f.rebuild()
	if action, _, _ := m.MatchDetailLowerQForProfile("school.example", 1, "kid"); action != matcher.ActionDirect {
		t.Fatalf("re-enabled allowlist did not allow school.example: %v", action)
	}
}

func TestAddListForProfilePreservesAllowOnly(t *testing.T) {
	db := openFilterTestDB(t)
	m := matcher.NewMatcher()
	f := NewFilterService(db, m)

	profile := database.FilterProfile{ID: "kid", Name: "Kid", Enabled: true, AllowOnly: true}
	if err := db.SaveFilterProfile(profile); err != nil {
		t.Fatalf("save profile: %v", err)
	}
	if _, err := f.AddListForProfile("kid", "School", "", "school.example\n", ""); err != nil {
		t.Fatalf("add list for profile: %v", err)
	}
	stored, err := db.GetFilterProfile("kid")
	if err != nil || stored == nil {
		t.Fatalf("reload profile: %v", err)
	}
	if !stored.AllowOnly {
		t.Fatal("attaching a blocklist dropped allow_only")
	}
}
