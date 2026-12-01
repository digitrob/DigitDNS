package web

import (
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"digitdns/internal/blocklist"
	"digitdns/internal/core/matcher"
)

// rulesFullSave is a save of the shape the dashboard sends: every key present.
const rulesFullSave = `{
	"enable_riot": true,
	"custom_proxied": ["Proxy.example.com"],
	"custom_blocked": ["ads.example.com"],
	"custom_direct": ["intranet.example.test"],
	"custom_records": {"pin.example.com": "203.0.113.9", "old.example.com": "203.0.113.10"}
}`

func TestToStringSliceAcceptsBothShapes(t *testing.T) {
	want := []string{"valorant.com", "ea.com"}
	// []any is what a decoded request body yields; []string is what
	// loadRulesConfig hands back. Both are real callers, and asserting only the
	// first is the bug the handler test below pins.
	for _, in := range []any{
		[]any{"Valorant.com", " EA.com ", ""},
		[]string{"Valorant.com", " EA.com ", ""},
	} {
		if got := toStringSlice(in); !slices.Equal(got, want) {
			t.Errorf("toStringSlice(%T) = %v, want %v", in, got, want)
		}
	}
	// Anything that is not a list carries no domains, and nil is how the caller
	// learns that, so it can keep whatever it already had.
	for _, in := range []any{nil, "riot.com", 42, map[string]any{"a": "b"}} {
		if got := toStringSlice(in); got != nil {
			t.Errorf("toStringSlice(%#v) = %v, want nil", in, got)
		}
	}
}

// rulesFromConfig reads the effective rule state back the way the dashboard does.
func rulesFromConfig(t *testing.T, h http.Handler, tok string) map[string]any {
	t.Helper()
	w := authedGet(t, h, "/api/config", tok)
	if w.Code != http.StatusOK {
		t.Fatalf("GET /api/config = %d — %s", w.Code, w.Body.String())
	}
	rules, ok := decodeBody(t, w)["rules"].(map[string]any)
	if !ok {
		t.Fatal("/api/config carries no rules object")
	}
	return rules
}

// domainsAt pulls one custom domain list out of a decoded /api/config document.
// It decodes by hand rather than through toStringSlice, because the function
// under test must not also be the assertion.
func domainsAt(t *testing.T, rules map[string]any, key string) []string {
	t.Helper()
	raw, ok := rules[key].([]any)
	if !ok {
		t.Fatalf("rules[%q] = %#v, want a JSON list", key, rules[key])
	}
	out := make([]string, 0, len(raw))
	for _, v := range raw {
		s, isStr := v.(string)
		if !isStr {
			t.Fatalf("rules[%q] contains %#v, want strings only", key, v)
		}
		out = append(out, s)
	}
	slices.Sort(out)
	return out
}

// TestConfigRulesPartialSaveKeepsCustomLists covers the whole point of the
// "start from the persisted state" fallback: a payload that carries only an
// unknown key must not touch the custom domain lists. Before toStringSlice
// accepted []string it silently returned nil for all three, and this save wrote
// three empty lists over the operator's domains — in the database and in the
// live matcher.
func TestConfigRulesPartialSaveKeepsCustomLists(t *testing.T) {
	ws, h, tok, cleanup := authedServer(t)
	defer cleanup()

	if w := postJSON(t, h, "/api/config/rules", rulesFullSave, tok); w.Code != http.StatusOK {
		t.Fatalf("full save = %d — %s", w.Code, w.Body.String())
	}

	// A body with nothing but an unknown key: any non-dashboard API client, or
	// the dashboard before currentConfig has loaded.
	if w := postJSON(t, h, "/api/config/rules", `{"some_unknown_key":false}`, tok); w.Code != http.StatusOK {
		t.Fatalf("unknown-key save = %d — %s", w.Code, w.Body.String())
	}

	rules := rulesFromConfig(t, h, tok)
	for key, want := range map[string]string{
		"custom_proxied": "proxy.example.com",
		"custom_blocked": "ads.example.com",
		"custom_direct":  "intranet.example.test",
	} {
		if got := domainsAt(t, rules, key); !slices.Equal(got, []string{want}) {
			t.Errorf("after an unknown-key save, rules[%q] = %v, want [%s]", key, got, want)
		}
	}
	recs, _ := rules["custom_records"].(map[string]any)
	if recs["pin.example.com"] != "203.0.113.9" {
		t.Errorf("custom_records = %#v, want pin.example.com preserved", rules["custom_records"])
	}

	// The matcher has to agree with what was persisted; the wipe hit both.
	if action, rule := ws.matcher.Match("proxy.example.com"); action != matcher.ActionProxy {
		t.Errorf("Match(proxy.example.com) = %v/%s, want ActionProxy", action, rule)
	}
	if action, rule := ws.matcher.Match("ads.example.com"); action != matcher.ActionBlock {
		t.Errorf("Match(ads.example.com) = %v/%s, want ActionBlock", action, rule)
	}
	if ip, ok := ws.matcher.GetCustomRecord("pin.example.com"); !ok || ip != "203.0.113.9" {
		t.Errorf("GetCustomRecord(pin.example.com) = %q,%v, want 203.0.113.9,true", ip, ok)
	}
}

func TestConfigRulesPersistsManualLiveLogOverride(t *testing.T) {
	ws, h, tok, cleanup := authedServer(t)
	defer cleanup()

	index, _ := blocklist.Build([]blocklist.Source{{
		Name:    "Test list",
		Enabled: true,
		Text:    "||ads.example^\n",
	}}, nil)
	ws.matcher.SetBlockIndex(index)

	payload := `{
		"custom_proxied": ["ads.example"],
		"custom_blocked": [],
		"custom_direct": [],
		"custom_records": {"ads.example": "203.0.113.9"},
		"manual_overrides": ["ads.example"]
	}`
	w := postJSON(t, h, "/api/config/rules", payload, tok)
	if w.Code != http.StatusOK {
		t.Fatalf("save = %d — %s", w.Code, w.Body.String())
	}
	body := decodeBody(t, w)
	rules, _ := body["rules"].(map[string]any)
	if rules == nil {
		t.Fatal("save response carries no rules object for the client to repaint from")
	}
	if got := domainsAt(t, rules, "manual_overrides"); !slices.Equal(got, []string{"ads.example"}) {
		t.Fatalf("echoed manual_overrides = %v", got)
	}
	if action, rule := ws.matcher.Match("ads.example"); action != matcher.ActionProxy || rule != matcher.RuleManualProxy {
		t.Fatalf("matcher = (%v, %q), want the live-log proxy", action, rule)
	}
	if action, _, _ := ws.matcher.MatchDetail("ads.example"); action != matcher.ActionProxy {
		t.Fatalf("MatchDetail = %v, want proxy", action)
	}

	// The marker survives a read-back and is visible to the Domains page.
	loaded := rulesFromConfig(t, h, tok)
	if got := domainsAt(t, loaded, "manual_overrides"); !slices.Equal(got, []string{"ads.example"}) {
		t.Fatalf("persisted manual_overrides = %v", got)
	}

	// Removing the marker returns the domain to ordinary custom-list precedence.
	if w := postJSON(t, h, "/api/config/rules", `{
		"custom_proxied": ["ads.example"],
		"manual_overrides": []
	}`, tok); w.Code != http.StatusOK {
		t.Fatalf("marker removal = %d — %s", w.Code, w.Body.String())
	}
	if _, rule, _, ok := ws.matcher.ManualMatch("ads.example"); ok {
		t.Fatalf("manual marker survived removal: %q", rule)
	}

	// A marker for a paused domain is not an override and is pruned.
	if w := postJSON(t, h, "/api/config/rules", `{
		"custom_proxied_disabled": ["paused.example"],
		"manual_overrides": ["paused.example"]
	}`, tok); w.Code != http.StatusOK {
		t.Fatalf("paused marker save = %d — %s", w.Code, w.Body.String())
	}
	loaded = rulesFromConfig(t, h, tok)
	if got := domainsAt(t, loaded, "manual_overrides"); len(got) != 0 {
		t.Fatalf("paused marker was persisted: %v", got)
	}

	// A marker that appears in two routing lists is reduced to one action, so the
	// matcher cannot be ambiguous. Proxy is the first choice, matching the menu.
	if w := postJSON(t, h, "/api/config/rules", `{
		"custom_proxied": ["both.example"],
		"custom_blocked": ["both.example"],
		"manual_overrides": ["both.example"]
	}`, tok); w.Code != http.StatusOK {
		t.Fatalf("duplicate marker save = %d — %s", w.Code, w.Body.String())
	}
	if action, rule := ws.matcher.Match("both.example"); action != matcher.ActionProxy || rule != matcher.RuleManualProxy {
		t.Fatalf("duplicate marker = (%v, %q), want proxy", action, rule)
	}
}

// A partial save must preserve the service maps too. They are labels rather than
// routing lists, but they are stored as map policies like custom_records; before
// they were loaded from the persisted state, any domain toggle wrote empty
// service policies and every label silently disappeared.
func TestConfigRulesPartialSaveKeepsServices(t *testing.T) {
	_, h, tok, cleanup := authedServer(t)
	defer cleanup()

	seed := `{
		"custom_proxied": ["example.com"],
		"services": {"bbc": "BBC"},
		"domain_services": {"example.com": "bbc"},
		"service_icons": {"bbc": "https://icons.duckduckgo.com/ip3/bbc.co.uk.ico"}
	}`
	if w := postJSON(t, h, "/api/config/rules", seed, tok); w.Code != http.StatusOK {
		t.Fatalf("seed save = %d — %s", w.Code, w.Body.String())
	}
	if w := postJSON(t, h, "/api/config/rules", `{"custom_proxied":["example.com","other.example"]}`, tok); w.Code != http.StatusOK {
		t.Fatalf("partial save = %d — %s", w.Code, w.Body.String())
	}

	rules := rulesFromConfig(t, h, tok)
	services, _ := rules["services"].(map[string]any)
	if services["bbc"] != "BBC" {
		t.Errorf("services = %#v, want bbc preserved", rules["services"])
	}
	links, _ := rules["domain_services"].(map[string]any)
	if links["example.com"] != "bbc" {
		t.Errorf("domain_services = %#v, want example.com preserved", rules["domain_services"])
	}
	icons, _ := rules["service_icons"].(map[string]any)
	if icons["bbc"] != "https://icons.duckduckgo.com/ip3/bbc.co.uk.ico" {
		t.Errorf("service_icons = %#v, want bbc preserved", rules["service_icons"])
	}
}

// Relay assignments are routing data, so losing them on a partial save is worse
// than losing a label: the domain would silently start exiting from the hub
// instead of its assigned agent.
func TestConfigRulesPartialSaveKeepsRelayAssignments(t *testing.T) {
	_, h, tok, cleanup := authedServer(t)
	defer cleanup()

	seed := `{
		"custom_proxied": ["example.de"],
		"services": {"german-tv": "German TV"},
		"domain_services": {"example.de": "german-tv"},
		"domain_agents": {"example.de": "agt_de"},
		"service_agents": {"german-tv": "agt_de"}
	}`
	if w := postJSON(t, h, "/api/config/rules", seed, tok); w.Code != http.StatusOK {
		t.Fatalf("seed save = %d — %s", w.Code, w.Body.String())
	}
	if w := postJSON(t, h, "/api/config/rules", `{"custom_proxied":["example.de","other.example"]}`, tok); w.Code != http.StatusOK {
		t.Fatalf("partial save = %d — %s", w.Code, w.Body.String())
	}

	rules := rulesFromConfig(t, h, tok)
	domains, _ := rules["domain_agents"].(map[string]any)
	if domains["example.de"] != "agt_de" {
		t.Errorf("domain_agents = %#v, want example.de preserved", rules["domain_agents"])
	}
	services, _ := rules["service_agents"].(map[string]any)
	if services["german-tv"] != "agt_de" {
		t.Errorf("service_agents = %#v, want german-tv preserved", rules["service_agents"])
	}
}

// TestConfigRulesExplicitEmptyClears is the other half of the contract. Keeping
// absent keys must not become keeping everything: a list the operator emptied has
// to come back empty, and a record they deleted has to disappear rather than be
// merged back in from the persisted state.
func TestConfigRulesExplicitEmptyClears(t *testing.T) {
	ws, h, tok, cleanup := authedServer(t)
	defer cleanup()

	if w := postJSON(t, h, "/api/config/rules", rulesFullSave, tok); w.Code != http.StatusOK {
		t.Fatalf("full save = %d — %s", w.Code, w.Body.String())
	}
	body := `{"custom_proxied":[],"custom_records":{"pin.example.com":"203.0.113.9"}}`
	if w := postJSON(t, h, "/api/config/rules", body, tok); w.Code != http.StatusOK {
		t.Fatalf("clearing save = %d — %s", w.Code, w.Body.String())
	}

	rules := rulesFromConfig(t, h, tok)
	if got := domainsAt(t, rules, "custom_proxied"); len(got) != 0 {
		t.Errorf("custom_proxied = %v, want empty after an explicit []", got)
	}
	if got := domainsAt(t, rules, "custom_blocked"); !slices.Equal(got, []string{"ads.example.com"}) {
		t.Errorf("custom_blocked = %v, want it untouched by an unrelated save", got)
	}
	recs, _ := rules["custom_records"].(map[string]any)
	if _, still := recs["old.example.com"]; still {
		t.Error("a custom record left out of the payload survived the save")
	}
	if recs["pin.example.com"] != "203.0.113.9" {
		t.Errorf("custom_records = %#v, want pin.example.com kept", recs)
	}
	if action, rule := ws.matcher.Match("proxy.example.com"); action == matcher.ActionProxy {
		t.Errorf("the live matcher still proxies a cleared domain (%v/%s)", action, rule)
	}
	if ip, ok := ws.matcher.GetCustomRecord("old.example.com"); ok {
		t.Errorf("the live matcher kept a deleted custom record (%q)", ip)
	}
}

// TestConfigRulesProxiedDisabledList pins the per-domain switch on the proxied
// page. A switched-off domain is kept in custom_proxied_disabled (so it survives a
// reload and can be flipped back on), echoed back by /api/config, and — the point
// of the whole feature — never handed to the live matcher, so it resolves normally
// instead of being proxied.
func TestConfigRulesProxiedDisabledList(t *testing.T) {
	ws, h, tok, cleanup := authedServer(t)
	defer cleanup()

	body := `{
		"custom_proxied": ["live.example.com"],
		"custom_proxied_disabled": ["paused.example.com"]
	}`
	if w := postJSON(t, h, "/api/config/rules", body, tok); w.Code != http.StatusOK {
		t.Fatalf("save = %d — %s", w.Code, w.Body.String())
	}

	rules := rulesFromConfig(t, h, tok)
	if got := domainsAt(t, rules, "custom_proxied"); !slices.Equal(got, []string{"live.example.com"}) {
		t.Errorf("custom_proxied = %v, want [live.example.com]", got)
	}
	if got := domainsAt(t, rules, "custom_proxied_disabled"); !slices.Equal(got, []string{"paused.example.com"}) {
		t.Errorf("custom_proxied_disabled = %v, want [paused.example.com]", got)
	}

	// The live matcher proxies the enabled domain and nothing else.
	if action, rule := ws.matcher.Match("live.example.com"); action != matcher.ActionProxy {
		t.Errorf("Match(live.example.com) = %v/%s, want ActionProxy", action, rule)
	}
	if action, rule := ws.matcher.Match("paused.example.com"); action == matcher.ActionProxy {
		t.Errorf("a switched-off domain is still proxied (Match(paused.example.com) = %v/%s)", action, rule)
	}

	// A partial save that carries neither key keeps both lists, disabled included.
	if w := postJSON(t, h, "/api/config/rules", `{"some_unknown_key":false}`, tok); w.Code != http.StatusOK {
		t.Fatalf("unknown-key save = %d — %s", w.Code, w.Body.String())
	}
	rules = rulesFromConfig(t, h, tok)
	if got := domainsAt(t, rules, "custom_proxied_disabled"); !slices.Equal(got, []string{"paused.example.com"}) {
		t.Errorf("after an unknown-key save, custom_proxied_disabled = %v, want [paused.example.com]", got)
	}
}

func TestConfigRulesGuards(t *testing.T) {
	_, h, tok, cleanup := authedServer(t)
	defer cleanup()

	if w := authedGet(t, h, "/api/config/rules", tok); w.Code != http.StatusMethodNotAllowed {
		t.Errorf("GET /api/config/rules = %d, want 405", w.Code)
	}
	if w := postJSON(t, h, "/api/config/rules", rulesFullSave, ""); w.Code != http.StatusUnauthorized {
		t.Errorf("unauthenticated save = %d, want 401", w.Code)
	}
	if w := postJSON(t, h, "/api/config/rules", `{"custom_proxied":`, tok); w.Code != http.StatusBadRequest {
		t.Errorf("truncated JSON = %d, want 400", w.Code)
	}
}

// A scope rename keeps its "Added" position: the dashboard sends the stamp map with
// the save, and the handler honours entries for keys that are actually in the saved
// lists. Unknown keys and unparsable values are dropped rather than persisted.
func TestConfigRulesKeepsProvidedAddedStamps(t *testing.T) {
	_, h, tok, cleanup := authedServer(t)
	defer cleanup()

	const stamp = "2026-01-02T03:04:05Z"
	body := `{
		"custom_proxied": ["*.keep.example", "fresh.example"],
		"custom_domain_added": {
			"*.keep.example": "` + stamp + `",
			"unknown.example": "` + stamp + `",
			"bad.example": "not-a-time"
		}
	}`
	if w := postJSON(t, h, "/api/config/rules", body, tok); w.Code != http.StatusOK {
		t.Fatalf("save = %d — %s", w.Code, w.Body.String())
	}

	rules := rulesFromConfig(t, h, tok)
	added, ok := rules["custom_domain_added"].(map[string]any)
	if !ok {
		t.Fatalf("custom_domain_added = %#v, want an object", rules["custom_domain_added"])
	}
	if got := added["*.keep.example"]; got != stamp {
		t.Errorf("stamp for the renamed wildcard = %v, want %s", got, stamp)
	}
	if _, ok := added["unknown.example"]; ok {
		t.Error("unknown.example kept a stamp for a domain that is not in any list")
	}
	if _, ok := added["bad.example"]; ok {
		t.Error("bad.example kept an unparsable stamp")
	}
	if got, _ := added["fresh.example"].(string); got == "" {
		t.Error("fresh.example has no seeded stamp")
	}
}

// A pasted list used to be accepted as one entry: the Domains page showed one
// row and the matcher never blocked any of the names in it. A save must split
// the blob into the individual domains, in the database and in the live matcher.
func TestConfigRulesSplitsPastedDomainBlob(t *testing.T) {
	ws, h, tok, cleanup := authedServer(t)
	defer cleanup()

	body := `{"custom_blocked":["ads.one.example ads.two.example,ads.three.example;ads.four.example"]}`
	if w := postJSON(t, h, "/api/config/rules", body, tok); w.Code != http.StatusOK {
		t.Fatalf("save = %d — %s", w.Code, w.Body.String())
	}

	rules := rulesFromConfig(t, h, tok)
	want := []string{"ads.four.example", "ads.one.example", "ads.three.example", "ads.two.example"}
	if got := domainsAt(t, rules, "custom_blocked"); !slices.Equal(got, want) {
		t.Errorf("custom_blocked = %v, want %v", got, want)
	}
	for _, domain := range []string{"ads.one.example", "ads.two.example", "ads.three.example", "ads.four.example"} {
		if action, _ := ws.matcher.Match(domain); action != matcher.ActionBlock {
			t.Errorf("Match(%q) = %v, want ActionBlock", domain, action)
		}
	}
}

// A CNAME is stored like an address rewrite — the value decides the record
// type — but it must be canonicalised so the panel, Android and an importer
// compare the same entry, and it must reach the live matcher immediately.
func TestConfigRulesNormalizesCNAMERewrites(t *testing.T) {
	ws, h, tok, cleanup := authedServer(t)
	defer cleanup()

	body := `{"custom_records":{"Alias.Example.":"NAS.Example.","nas.example":"10.0.0.5","v6.example":"2001:DB8::5"}}`
	if w := postJSON(t, h, "/api/config/rules", body, tok); w.Code != http.StatusOK {
		t.Fatalf("save = %d — %s", w.Code, w.Body.String())
	}

	rules := rulesFromConfig(t, h, tok)
	recs, _ := rules["custom_records"].(map[string]any)
	if recs["alias.example"] != "nas.example" {
		t.Errorf("alias.example = %#v, want the normalised CNAME target", recs["alias.example"])
	}
	if recs["v6.example"] != "2001:db8::5" {
		t.Errorf("v6.example = %#v, want canonical IPv6 text", recs["v6.example"])
	}
	if target, ok := ws.matcher.GetCustomRecord("ALIAS.example"); !ok || target != "nas.example" {
		t.Errorf("GetCustomRecord(ALIAS.example) = %q,%v", target, ok)
	}
}

// The save path rejects the three rewrite mistakes the resolver cannot safely
// guess at: a self-reference, a loop across entries, and a target that is
// neither an address nor a hostname. Nothing is persisted when one is found.
func TestConfigRulesRejectsUnsafeCNAMERewrites(t *testing.T) {
	_, h, tok, cleanup := authedServer(t)
	defer cleanup()

	if w := postJSON(t, h, "/api/config/rules", `{"custom_records":{"ok.example":"10.0.0.1"}}`, tok); w.Code != http.StatusOK {
		t.Fatalf("seed save = %d — %s", w.Code, w.Body.String())
	}

	for _, body := range []string{
		`{"custom_records":{"self.example":"self.example"}}`,
		`{"custom_records":{"a.example":"b.example","b.example":"a.example"}}`,
		`{"custom_records":{"bad.example":"not a host"}}`,
		`{"custom_records":{"bad.example":"999.1.1.1"}}`,
	} {
		if w := postJSON(t, h, "/api/config/rules", body, tok); w.Code != http.StatusBadRequest {
			t.Errorf("save %s = %d, want 400 — %s", body, w.Code, w.Body.String())
		}
	}

	rules := rulesFromConfig(t, h, tok)
	recs, _ := rules["custom_records"].(map[string]any)
	if len(recs) != 1 || recs["ok.example"] != "10.0.0.1" {
		t.Errorf("custom_records = %#v, want the seed record untouched", recs)
	}
}

// /api/v3/rules documents PUT (operationId putRules) and forwards the method to
// this handler. The handler accepted only POST, so the documented call failed
// before reading the body.
func TestConfigRulesAcceptsPUT(t *testing.T) {
	_, h, tok, cleanup := authedServer(t)
	defer cleanup()

	req := httptest.NewRequest(http.MethodPut, "/api/config/rules", strings.NewReader(`{"custom_records":{"put.example":"10.0.0.9"}}`))
	req.Header.Set("Content-Type", "application/json")
	req.RemoteAddr = "203.0.113.7:5555"
	req.Header.Set("Authorization", "Bearer "+tok)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("PUT /api/config/rules = %d — %s", w.Code, w.Body.String())
	}
	rules := rulesFromConfig(t, h, tok)
	recs, _ := rules["custom_records"].(map[string]any)
	if recs["put.example"] != "10.0.0.9" {
		t.Errorf("custom_records = %#v, want put.example saved", recs)
	}
}
