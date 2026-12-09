package dns

import (
	"testing"

	"github.com/miekg/dns"
)

// RFC 9462 discovery must point at this server's own DoH listener, including a
// non-443 port and DoH3 only when it is actually serving.
func TestDDRAdvertisesOwnDoH(t *testing.T) {
	h := &Handler{}
	h.SetDDRHost("dot.example.com")
	h.SetDDRTransport(true, 8443, true)

	req := new(dns.Msg)
	req.SetQuestion("_dns.resolver.arpa.", dns.TypeSVCB)
	m, handled := h.ddrReply(req, req.Question[0])
	if !handled {
		t.Fatal("ddrReply did not handle _dns.resolver.arpa")
	}
	if len(m.Answer) != 1 {
		t.Fatalf("answers = %v, want one SVCB record", m.Answer)
	}
	svcb, ok := m.Answer[0].(*dns.SVCB)
	if !ok {
		t.Fatalf("answer type = %T, want *dns.SVCB", m.Answer[0])
	}
	if svcb.Priority != 1 || svcb.Target != "dot.example.com." {
		t.Fatalf("SVCB = priority %d target %q, want 1 dot.example.com.", svcb.Priority, svcb.Target)
	}
	var (
		alpn []string
		port int
		path string
	)
	for _, kv := range svcb.Value {
		switch v := kv.(type) {
		case *dns.SVCBAlpn:
			alpn = v.Alpn
		case *dns.SVCBPort:
			port = int(v.Port)
		case *dns.SVCBDoHPath:
			path = v.Template
		}
	}
	if len(alpn) != 2 || alpn[0] != "h2" || alpn[1] != "h3" {
		t.Fatalf("alpn = %v, want [h2 h3]", alpn)
	}
	if port != 8443 {
		t.Fatalf("port = %d, want 8443", port)
	}
	if path != "/dns-query{?dns}" {
		t.Fatalf("dohpath = %q, want /dns-query{?dns}", path)
	}
}

func TestDDRHTTPSQueryUsesHTTPSRecord(t *testing.T) {
	h := &Handler{}
	h.SetDDRHost("dot.example.com")
	h.SetDDRTransport(true, 8443, false)

	req := new(dns.Msg)
	req.SetQuestion("_dns.resolver.arpa.", dns.TypeHTTPS)
	m, handled := h.ddrReply(req, req.Question[0])
	if !handled || len(m.Answer) != 1 {
		t.Fatalf("handled=%v answers=%v, want one HTTPS record", handled, m.Answer)
	}
	if _, ok := m.Answer[0].(*dns.HTTPS); !ok {
		t.Fatalf("answer type = %T, want *dns.HTTPS", m.Answer[0])
	}
}

// With no configured endpoint the answer is a deliberate NODATA, and its
// synthetic SOA carries the short policy negative TTL so a later configuration
// change is picked up quickly.
func TestDDRDisabledIsNODATAWithShortNegativeTTL(t *testing.T) {
	h := &Handler{}
	h.SetDDRHost("dot.example.com")
	h.SetDDRTransport(false, 8443, false)

	req := new(dns.Msg)
	req.SetQuestion("_dns.resolver.arpa.", dns.TypeSVCB)
	m, handled := h.ddrReply(req, req.Question[0])
	if !handled {
		t.Fatal("ddrReply did not handle _dns.resolver.arpa")
	}
	if len(m.Answer) != 0 {
		t.Fatalf("answers = %v, want NODATA", m.Answer)
	}
	h.finalizeReply(req, m)
	if len(m.Ns) != 1 {
		t.Fatalf("authority = %v, want one synthetic SOA", m.Ns)
	}
	soa, ok := m.Ns[0].(*dns.SOA)
	if !ok {
		t.Fatalf("authority type = %T, want *dns.SOA", m.Ns[0])
	}
	if soa.Hdr.Ttl != policyNegativeTTL || soa.Minttl != policyNegativeTTL {
		t.Fatalf("SOA ttl=%d minttl=%d, want %d", soa.Hdr.Ttl, soa.Minttl, policyNegativeTTL)
	}
}

func TestDDRLeavesOtherNamesAlone(t *testing.T) {
	h := &Handler{}
	req := new(dns.Msg)
	req.SetQuestion("example.com.", dns.TypeSVCB)
	if _, handled := h.ddrReply(req, req.Question[0]); handled {
		t.Fatal("ddrReply handled a normal SVCB query")
	}
}
