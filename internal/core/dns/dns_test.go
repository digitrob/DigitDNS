package dns

import (
	"testing"
	"time"

	"digitdns/internal/blocklist"
	"digitdns/internal/core/cache"
	"digitdns/internal/core/matcher"
	"digitdns/internal/core/upstream"
	"digitdns/internal/database"
	"github.com/miekg/dns"
)

type dummyAccess struct{}

func (d *dummyAccess) IsIPAllowed(ip string) (*database.Client, bool) {
	return &database.Client{Name: "VIP Gamer"}, true
}
func (d *dummyAccess) IsAllowAll() bool { return true }

func TestDNSHandler_ProcessQuery(t *testing.T) {
	c := cache.NewCache(1000, 60, 3600)
	defer c.Close()
	m := matcher.NewMatcher()
	m.SetCustomRules([]string{"playvalorant.com"}, nil, nil, nil)
	u := upstream.NewUpstreamPool([]string{"1.1.1.1:53", "8.8.8.8:53"}, 2*time.Second, true, "")

	handler := NewHandler(&dummyAccess{}, c, m, u, nil, "198.51.100.1")

	req := new(dns.Msg)
	req.SetQuestion("playvalorant.com.", dns.TypeA)

	resp := handler.ProcessQuery(req, "127.0.0.1")
	if resp == nil {
		t.Fatalf("expected non-nil response")
	}

	if len(resp.Answer) == 0 {
		t.Fatalf("expected answer for playvalorant.com")
	}

	aRecord, ok := resp.Answer[0].(*dns.A)
	if !ok || aRecord.A.String() != "198.51.100.1" {
		t.Errorf("expected A record to rewrite to 198.51.100.1, got %v", resp.Answer[0])
	}
}

// TestDNSHandler_ServesImportedCustomRewrites pins the shapes the importer now
// writes into custom_records: an IPv4 address, an IPv6 address and a CNAME
// hostname. The handler picks the record type from the value, so a migrated
// Pi-hole/AdGuard rewrite is served without a separate store.
// TestDNSHandler_ProxyBeatsCustomRecord pins the precedence fix: a Custom A
// Record (or an imported $dnsrewrite) must not silently take a proxied name off
// the relay. The panel showed the domain as proxied while the client was handed
// the rewrite's real address, so the traffic left without the relay and the
// bypass was invisible in the UI.
func TestDNSHandler_ProxyBeatsCustomRecord(t *testing.T) {
	c := cache.NewCache(1000, 60, 3600)
	defer c.Close()
	m := matcher.NewMatcher()
	m.SetCustomRules(
		[]string{"proxied.example"},
		nil,
		nil,
		map[string]string{
			"proxied.example": "192.0.2.55",
			"plain.example":   "192.0.2.56",
		},
	)
	u := upstream.NewUpstreamPool([]string{"1.1.1.1:53"}, time.Second, true, "")
	handler := NewHandler(&dummyAccess{}, c, m, u, nil, "198.51.100.1")

	// A proxied name answers the relay address even though a rewrite exists.
	req := new(dns.Msg)
	req.SetQuestion("proxied.example.", dns.TypeA)
	resp := handler.ProcessQuery(req, "127.0.0.1")
	if resp == nil || len(resp.Answer) != 1 {
		t.Fatalf("proxied.example A response = %#v", resp)
	}
	a, ok := resp.Answer[0].(*dns.A)
	if !ok || a.A.String() != "198.51.100.1" {
		t.Errorf("proxied.example A = %v, want the relay address 198.51.100.1", resp.Answer[0])
	}

	// A name that is not proxied keeps its rewrite.
	req = new(dns.Msg)
	req.SetQuestion("plain.example.", dns.TypeA)
	resp = handler.ProcessQuery(req, "127.0.0.1")
	if resp == nil || len(resp.Answer) != 1 {
		t.Fatalf("plain.example A response = %#v", resp)
	}
	a, ok = resp.Answer[0].(*dns.A)
	if !ok || a.A.String() != "192.0.2.56" {
		t.Errorf("plain.example A = %v, want the rewrite 192.0.2.56", resp.Answer[0])
	}
}

// TestDNSHandler_ReplyEnvelope pins the envelope every reply shares: recursion
// is advertised, a client that sent EDNS0 gets an OPT back, and a sinkhole
// NODATA carries an SOA so a resolver can negative-cache it. A refusal stays
// minimal instead: no records at all, or it becomes a reflector with a rate
// limit.
func TestDNSHandler_ReplyEnvelope(t *testing.T) {
	c := cache.NewCache(1000, 60, 3600)
	defer c.Close()
	m := matcher.NewMatcher()
	m.SetCustomRules([]string{"relay.example"}, nil, nil, nil)
	u := upstream.NewUpstreamPool([]string{"1.1.1.1:53"}, time.Second, true, "")
	handler := NewHandler(&dummyAccess{}, c, m, u, nil, "198.51.100.1")

	req := new(dns.Msg)
	req.SetQuestion("a.relay.example.", dns.TypeAAAA)
	req.SetEdns0(1232, true)
	resp := handler.ProcessQuery(req, "127.0.0.1")
	if resp == nil {
		t.Fatal("no reply")
	}
	if !resp.RecursionAvailable {
		t.Error("RA is clear; a forwarding resolver may treat this server as non-recursive")
	}
	opt := resp.IsEdns0()
	if opt == nil || opt.UDPSize() != 1232 || !opt.Do() {
		t.Errorf("OPT = %v, want the client's 1232-byte DO footprint echoed", opt)
	}
	if len(resp.Answer) != 0 || len(resp.Ns) != 1 {
		t.Fatalf("sink reply has %d answers and %d authority records, want 0 and 1", len(resp.Answer), len(resp.Ns))
	}
	soa, ok := resp.Ns[0].(*dns.SOA)
	if !ok || soa.Hdr.Name != "relay.example." {
		t.Errorf("authority = %v, want one SOA owned by relay.example.", resp.Ns[0])
	}

	// A refusal is still minimal: no OPT, no SOA, no answers.
	ref := new(dns.Msg)
	ref.SetQuestion("anything.example.", dns.TypeANY)
	ref.SetEdns0(4096, false)
	out := handler.ProcessQuery(ref, "127.0.0.1")
	if out == nil || out.Rcode != dns.RcodeRefused {
		t.Fatalf("ANY reply = %#v, want REFUSED", out)
	}
	if n := len(out.Answer) + len(out.Ns) + len(out.Extra); n != 0 {
		t.Errorf("refusal carries %d record(s); it must stay smaller than the query", n)
	}
}

func TestDNSHandler_ServesImportedCustomRewrites(t *testing.T) {
	c := cache.NewCache(1000, 60, 3600)
	defer c.Close()
	m := matcher.NewMatcher()
	m.SetCustomRules(nil, nil, nil, map[string]string{
		"static-v4.example":    "192.0.2.55",
		"static-v6.example":    "2001:db8::55",
		"static-cname.example": "alias.target.example",
	})
	u := upstream.NewUpstreamPool([]string{"1.1.1.1:53"}, time.Second, true, "")
	handler := NewHandler(&dummyAccess{}, c, m, u, nil, "198.51.100.1")

	for _, tc := range []struct {
		name  string
		qtype uint16
		want  string
	}{
		{"static-v4.example.", dns.TypeA, "192.0.2.55"},
		{"static-v6.example.", dns.TypeAAAA, "2001:db8::55"},
		{"static-cname.example.", dns.TypeA, "alias.target.example."},
		{"static-cname.example.", dns.TypeCNAME, "alias.target.example."},
	} {
		req := new(dns.Msg)
		req.SetQuestion(tc.name, tc.qtype)
		resp := handler.ProcessQuery(req, "127.0.0.1")
		if resp == nil || resp.Rcode != dns.RcodeSuccess {
			t.Fatalf("%s type=%d response = %#v, want NOERROR", tc.name, tc.qtype, resp)
		}
		if len(resp.Answer) != 1 {
			t.Fatalf("%s type=%d answer count = %d, want 1", tc.name, tc.qtype, len(resp.Answer))
		}
		var got string
		switch rr := resp.Answer[0].(type) {
		case *dns.A:
			got = rr.A.String()
		case *dns.AAAA:
			got = rr.AAAA.String()
		case *dns.CNAME:
			got = rr.Target
		default:
			t.Fatalf("%s type=%d answer type = %T", tc.name, tc.qtype, resp.Answer[0])
		}
		if got != tc.want {
			t.Errorf("%s type=%d answer = %q, want %q", tc.name, tc.qtype, got, tc.want)
		}
	}
}

func TestDNSHandler_ServesAdGuardDNSRewrite(t *testing.T) {
	c := cache.NewCache(1000, 60, 3600)
	defer c.Close()
	m := matcher.NewMatcher()
	index, _ := blocklist.Build([]blocklist.Source{{
		Name:    "custom rules",
		Enabled: true,
		Text: "||rewrite-v4.example^$dnsrewrite=192.0.2.44\n" +
			"||rewrite-v6.example^$dnsrewrite=2001:db8::44\n" +
			"||rewrite-cname.example^$dnsrewrite=alias.target.example\n",
	}}, nil)
	m.SetBlockIndex(index)
	u := upstream.NewUpstreamPool([]string{"1.1.1.1:53"}, time.Second, true, "")
	handler := NewHandler(&dummyAccess{}, c, m, u, nil, "198.51.100.1")

	for _, tc := range []struct {
		name   string
		qtype  uint16
		wantIP string
		wantRR bool
	}{
		{"rewrite-v4.example.", dns.TypeA, "192.0.2.44", true},
		{"child.rewrite-v4.example.", dns.TypeA, "192.0.2.44", true},
		{"rewrite-v6.example.", dns.TypeAAAA, "2001:db8::44", true},
		{"rewrite-cname.example.", dns.TypeA, "alias.target.example.", true},
		{"rewrite-cname.example.", dns.TypeCNAME, "alias.target.example.", true},
		// A rewrite for the other address family is a successful NODATA response,
		// not a fall-through to the upstream's real address.
		{"rewrite-v4.example.", dns.TypeAAAA, "", false},
		{"rewrite-v4.example.", dns.TypeCNAME, "", false},
	} {
		req := new(dns.Msg)
		req.SetQuestion(tc.name, tc.qtype)
		resp := handler.ProcessQuery(req, "127.0.0.1")
		if resp == nil || resp.Rcode != dns.RcodeSuccess {
			t.Fatalf("%s type=%d response = %#v, want NOERROR", tc.name, tc.qtype, resp)
		}
		if !tc.wantRR {
			if len(resp.Answer) != 0 {
				t.Errorf("%s type=%d returned unexpected records: %v", tc.name, tc.qtype, resp.Answer)
			}
			continue
		}
		if len(resp.Answer) != 1 {
			t.Fatalf("%s type=%d answer count = %d, want 1", tc.name, tc.qtype, len(resp.Answer))
		}
		got := resp.Answer[0].Header().Name
		switch rr := resp.Answer[0].(type) {
		case *dns.A:
			got = rr.A.String()
		case *dns.AAAA:
			got = rr.AAAA.String()
		case *dns.CNAME:
			got = rr.Target
		default:
			t.Fatalf("%s type=%d answer type = %T", tc.name, tc.qtype, resp.Answer[0])
		}
		if got != tc.wantIP {
			t.Errorf("%s type=%d answer = %q, want %q", tc.name, tc.qtype, got, tc.wantIP)
		}
	}
}
