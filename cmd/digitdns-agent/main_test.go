package main

import (
	"testing"

	"golang.org/x/net/http2"
)

func TestJitteredIntervalBounds(t *testing.T) {
	base := agentHeartbeatBase
	for i := 0; i < 200; i++ {
		d := jitteredInterval(base, 0)
		if d < base*4/5 || d > base*6/5 {
			t.Fatalf("jitteredInterval(%v, 0) = %v, want within ±20%%", base, d)
		}
	}
}

func TestHeartbeatBackoffCapsAtOneMinute(t *testing.T) {
	for i := 0; i < 200; i++ {
		d := jitteredIntervalCapped(agentHeartbeatBase, 100, agentHeartbeatMaxBackoff)
		if d < agentHeartbeatMaxBackoff*4/5 || d > agentHeartbeatMaxBackoff*6/5 {
			t.Fatalf("heartbeat backoff = %v, want around %v", d, agentHeartbeatMaxBackoff)
		}
	}
}

func TestGoAwayIsATransportDrop(t *testing.T) {
	if !isTransportDrop(http2.GoAwayError{}) {
		t.Fatal("HTTP/2 GOAWAY must re-arm the long-poll immediately")
	}
}

func TestParseHubURLsAcceptsMultipleHubs(t *testing.T) {
	got, err := parseHubURLs(" https://norwich.example/6fb7 , https://minsk.example/f054/ , https://norwich.example/6fb7/ ")
	if err != nil {
		t.Fatalf("parseHubURLs: %v", err)
	}
	want := []string{"https://norwich.example/6fb7", "https://minsk.example/f054"}
	if len(got) != len(want) {
		t.Fatalf("hubs = %q, want %q", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("hubs = %q, want %q", got, want)
		}
	}
	if firstHubURL(got) != want[0] {
		t.Fatalf("firstHubURL = %q", firstHubURL(got))
	}
}

func TestParseHubURLsRejectsInvalidValues(t *testing.T) {
	for _, raw := range []string{"ftp://hub.example", "hub.example", "https://hub.example/path?x=1", "https://hub.example/path#frag"} {
		if _, err := parseHubURLs(raw); err == nil {
			t.Fatalf("parseHubURLs(%q) should fail", raw)
		}
	}
	if got, err := parseHubURLs("  "); err != nil || len(got) != 0 {
		t.Fatalf("empty hub list = %q, %v", got, err)
	}
}

func TestJitteredIntervalBacksOff(t *testing.T) {
	base := agentSyncBase
	short := jitteredInterval(base, 0)
	long := jitteredInterval(base, 4)
	if long <= short {
		t.Fatalf("backoff did not grow: %v then %v", short, long)
	}
	// The cap is applied before jitter, so the result is bounded by the cap
	// plus the ±20% spread.
	capped := jitteredInterval(base, 100)
	if capped < agentSyncMaxBackoff*4/5 || capped > agentSyncMaxBackoff*6/5 {
		t.Fatalf("capped interval = %v, want around %v", capped, agentSyncMaxBackoff)
	}
}
