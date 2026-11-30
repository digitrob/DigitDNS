package web

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"

	"digitdns/internal/httpx"

	"github.com/miekg/dns"
)

// RuleTestMatch is one matching rule/list in the tester's answer. The order is
// resolver precedence, so a name in both Custom Direct and Custom Block shows
// both rules and names the winner instead of silently hiding the conflict.
type RuleTestMatch struct {
	Action   string `json:"action"`
	Rule     string `json:"rule"`
	Pattern  string `json:"pattern,omitempty"`
	Source   string `json:"source,omitempty"`
	Priority int    `json:"priority"`
}

// RuleTestResult is the answer to "what would the resolver do with this name?"
// for one query type. It mirrors Explain's fields so the panel and Android can
// show the same decision, every matching list, and any conflict.
type RuleTestResult struct {
	Domain            string          `json:"domain"`
	Action            string          `json:"action"`
	Rule              string          `json:"rule"`
	Pattern           string          `json:"pattern,omitempty"`
	Source            string          `json:"source,omitempty"`
	QType             string          `json:"qtype"`
	Engine            bool            `json:"engine"`
	CustomRecord      string          `json:"custom_record,omitempty"`
	AllowSource       string          `json:"allow_source,omitempty"`
	AllowPattern      string          `json:"allow_pattern,omitempty"`
	SuppressedSource  string          `json:"suppressed_source,omitempty"`
	SuppressedPattern string          `json:"suppressed_pattern,omitempty"`
	Conflict          string          `json:"conflict,omitempty"`
	Matches           []RuleTestMatch `json:"matches,omitempty"`
}

// parseRuleTestQType maps the tester's qtype parameter to a DNS type code. An
// absent parameter means A: that is the query most operators are debugging and
// it lets $dnstype rules be tested without extra typing. "any"/0 deliberately
// keeps the type-agnostic behaviour of the original tester.
func parseRuleTestQType(raw string) (uint16, string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return 1, "A", nil
	}
	if strings.EqualFold(raw, "any") || raw == "0" {
		return 0, "ANY", nil
	}
	name := strings.ToUpper(raw)
	if qtype, ok := dns.StringToType[name]; ok {
		return qtype, name, nil
	}
	return 0, "", fmt.Errorf("unknown qtype %q", raw)
}

// handleFilterTest answers GET /api/filter/test?domain=…&qtype=A from the live
// matcher. It is read-only: no rule is added, removed or recompiled.
func (ws *WebServer) handleFilterTest(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		httpx.WriteMethodNotAllowed(w, "GET, HEAD")
		return
	}
	if ws.matcher == nil {
		httpx.WriteJSONError(w, http.StatusServiceUnavailable, "the filter matcher is unavailable")
		return
	}
	domain := strings.TrimSpace(r.URL.Query().Get("domain"))
	if domain == "" {
		httpx.WriteJSONError(w, http.StatusBadRequest, "domain is required")
		return
	}
	// A DNS name cannot exceed 253 characters in presentation form. Refusing an
	// oversized value here keeps the matcher's label walk bounded by the same
	// limit the resolver enforces.
	if len(domain) > 253 {
		httpx.WriteJSONError(w, http.StatusBadRequest, "domain is longer than 253 characters")
		return
	}
	qtype, qtypeName, err := parseRuleTestQType(r.URL.Query().Get("qtype"))
	if err != nil {
		httpx.WriteJSONError(w, http.StatusBadRequest, "unknown qtype")
		return
	}

	out := RuleTestResult{Domain: domain, QType: qtypeName, Engine: true}
	if ws.engineState != nil {
		out.Engine = ws.engineState()
	}
	if !out.Engine {
		out.Action = "DIRECT"
		out.Rule = "Engine off"
		out.Source = "engine"
	} else {
		exp := ws.matcher.ExplainQ(domain, qtype)
		out.Action, out.Rule, out.Pattern, out.Source = exp.Action, exp.Rule, exp.Pattern, exp.Source
		out.CustomRecord = exp.CustomRecord
		out.AllowSource, out.AllowPattern = exp.AllowSource, exp.AllowPattern
		out.SuppressedSource, out.SuppressedPattern = exp.SuppressedSource, exp.SuppressedPattern
		out.Conflict = exp.Conflict
		for _, m := range exp.Matches {
			out.Matches = append(out.Matches, RuleTestMatch{
				Action: m.Action, Rule: m.Rule, Pattern: m.Pattern,
				Source: m.Source, Priority: m.Priority,
			})
		}
	}

	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	_ = json.NewEncoder(w).Encode(out)
}
