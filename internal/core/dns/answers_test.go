package dns

import (
	"encoding/json"
	"net"
	"strings"
	"testing"

	"digitdns/internal/database"
	"github.com/miekg/dns"
)

// The live-log tooltip shows the resolver's answer section in wire order. That
// only works if the extraction walks resp.Answer and reads each record's own
// header, so this pins the CNAME→A chain the tooltip is meant to display.
func TestExtractAnswersPreservesOrderAndTTL(t *testing.T) {
	resp := new(dns.Msg)
	resp.Answer = []dns.RR{
		&dns.CNAME{
			Hdr:    dns.RR_Header{Name: "www.example.com.", Rrtype: dns.TypeCNAME, Ttl: 261},
			Target: "tls130rtt.spotifycdn.map.fastly.net.",
		},
		&dns.A{
			Hdr: dns.RR_Header{Name: "tls130rtt.spotifycdn.map.fastly.net.", Rrtype: dns.TypeA, Ttl: 21},
			A:   net.ParseIP("199.232.210.251"),
		},
		&dns.A{
			Hdr: dns.RR_Header{Name: "tls130rtt.spotifycdn.map.fastly.net.", Rrtype: dns.TypeA, Ttl: 21},
			A:   net.ParseIP("199.232.214.251"),
		},
	}

	got := extractAnswers(resp)
	want := []struct {
		typ, value string
		ttl        uint32
	}{
		{"CNAME", "tls130rtt.spotifycdn.map.fastly.net.", 261},
		{"A", "199.232.210.251", 21},
		{"A", "199.232.214.251", 21},
	}
	if len(got) != len(want) {
		t.Fatalf("extractAnswers returned %d records, want %d: %+v", len(got), len(want), got)
	}
	for i, w := range want {
		if got[i].Type != w.typ || got[i].Value != w.value || got[i].TTL != w.ttl {
			t.Fatalf("record %d = %+v, want %s %s ttl=%d", i, got[i], w.typ, w.value, w.ttl)
		}
	}

	ips := answersToIPs(got)
	if len(ips) != 2 || ips[0] != "199.232.210.251" || ips[1] != "199.232.214.251" {
		t.Fatalf("answersToIPs = %v, want the two A records", ips)
	}
}

// The web and Android live logs read "answers" from the SSE frame, so the wire
// name is part of the contract: a rename would silently empty every tooltip.
func TestQueryLogItemAnswersWireShape(t *testing.T) {
	item := database.QueryLogItem{
		Domain:  "www.example.com",
		Answers: []database.DNSAnswer{{Type: "CNAME", Value: "cdn.example.net.", TTL: 261}, {Type: "A", Value: "199.232.210.251", TTL: 21}},
	}
	raw, err := json.Marshal(item)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	s := string(raw)
	for _, want := range []string{`"answers":[`, `"type":"CNAME"`, `"value":"cdn.example.net."`, `"ttl":261`} {
		if !strings.Contains(s, want) {
			t.Fatalf("JSON %s does not contain %s", s, want)
		}
	}
}

func TestExtractAnswersEmpty(t *testing.T) {
	if got := extractAnswers(nil); got != nil {
		t.Fatalf("extractAnswers(nil) = %+v, want nil", got)
	}
	if got := extractAnswers(new(dns.Msg)); got != nil {
		t.Fatalf("extractAnswers(empty) = %+v, want nil", got)
	}
}

// The DNS-response card flags an address with the country of that IP. The
// annotation must touch nothing but A/AAAA records, leave private and
// unparseable addresses empty, and do nothing at all without a database.
func TestAnnotateAnswerCountries(t *testing.T) {
	countries := map[string]string{
		"104.16.0.1":   "US",
		"2606:4700::1": "NL",
	}
	h := &Handler{geoCountry: func(ip net.IP) string { return countries[ip.String()] }}
	answers := []database.DNSAnswer{
		{Type: "CNAME", Value: "edge.example.net."},
		{Type: "A", Value: "104.16.0.1"},
		{Type: "AAAA", Value: "2606:4700::1"},
		{Type: "A", Value: "192.168.1.5"},
		{Type: "TXT", Value: "v=spf1 -all"},
		{Type: "A", Value: "not-an-ip"},
	}
	want := []string{"", "US", "NL", "", "", ""}
	got := h.annotateAnswerCountries(answers)
	for i, w := range want {
		if got[i].Country != w {
			t.Fatalf("answer %d (%s %s) country = %q, want %q", i, got[i].Type, got[i].Value, got[i].Country, w)
		}
	}

	var bare Handler
	untouched := []database.DNSAnswer{{Type: "A", Value: "104.16.0.1"}}
	if got := bare.annotateAnswerCountries(untouched); got[0].Country != "" {
		t.Fatalf("country without a database = %q, want empty", got[0].Country)
	}
}

// The country code is optional on the wire: an install with no GeoIP database
// must produce the same answer payload as before the field existed.
func TestAnswerCountryWireShape(t *testing.T) {
	with := database.DNSAnswer{Type: "A", Value: "104.16.0.1", TTL: 30, Country: "US"}
	raw, err := json.Marshal(with)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if !strings.Contains(string(raw), `"country":"US"`) {
		t.Fatalf("JSON %s does not carry the country", raw)
	}
	without := database.DNSAnswer{Type: "A", Value: "104.16.0.1", TTL: 30}
	raw, err = json.Marshal(without)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if strings.Contains(string(raw), `"country"`) {
		t.Fatalf("JSON %s should omit an empty country", raw)
	}
}
