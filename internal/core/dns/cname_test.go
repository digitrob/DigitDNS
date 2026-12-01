package dns

import (
	"testing"
	"time"

	"digitdns/internal/core/cache"
	"digitdns/internal/core/matcher"
	"digitdns/internal/core/upstream"
	"github.com/miekg/dns"
)

func newRewriteHandler(t *testing.T, proxied []string, records map[string]string) *Handler {
	t.Helper()
	c := cache.NewCache(1000, 60, 3600)
	t.Cleanup(c.Close)
	m := matcher.NewMatcher()
	m.SetCustomRules(proxied, nil, nil, records)
	u := upstream.NewUpstreamPool([]string{"1.1.1.1:53"}, time.Second, true, "")
	return NewHandler(&dummyAccess{}, c, m, u, nil, "198.51.100.1")
}

func TestCNAMEChainCompletesLocalAddress(t *testing.T) {
	h := newRewriteHandler(t, nil, map[string]string{
		"alias.home":   "storage.home",
		"storage.home": "10.0.0.5",
	})

	req := new(dns.Msg)
	req.SetQuestion("alias.home.", dns.TypeA)
	resp := h.ProcessQuery(req, "127.0.0.1")
	if resp == nil || resp.Rcode != dns.RcodeSuccess {
		t.Fatalf("response = %#v, want NOERROR", resp)
	}
	if len(resp.Answer) != 2 {
		t.Fatalf("answers = %v, want the alias and the address", resp.Answer)
	}
	cname, ok := resp.Answer[0].(*dns.CNAME)
	if !ok || cname.Target != "storage.home." {
		t.Fatalf("first answer = %#v, want CNAME storage.home.", resp.Answer[0])
	}
	a, ok := resp.Answer[1].(*dns.A)
	if !ok || a.A.String() != "10.0.0.5" || a.Hdr.Name != "storage.home." {
		t.Fatalf("second answer = %#v, want storage.home. A 10.0.0.5", resp.Answer[1])
	}
}

func TestCNAMEChainStopsAtExternalTarget(t *testing.T) {
	h := newRewriteHandler(t, nil, map[string]string{
		"alias.home": "cdn.example.net",
	})

	req := new(dns.Msg)
	req.SetQuestion("alias.home.", dns.TypeA)
	resp := h.ProcessQuery(req, "127.0.0.1")
	if resp == nil || resp.Rcode != dns.RcodeSuccess {
		t.Fatalf("response = %#v, want NOERROR", resp)
	}
	// The external target is deliberately not chased: the client re-queries it
	// through this resolver, where proxy and block rules still apply.
	if len(resp.Answer) != 1 {
		t.Fatalf("answers = %v, want the single CNAME", resp.Answer)
	}
	if cname, ok := resp.Answer[0].(*dns.CNAME); !ok || cname.Target != "cdn.example.net." {
		t.Fatalf("answer = %#v", resp.Answer[0])
	}
}

func TestCNAMEQueryReturnsOneAlias(t *testing.T) {
	h := newRewriteHandler(t, nil, map[string]string{
		"alias.home":   "storage.home",
		"storage.home": "10.0.0.5",
	})
	req := new(dns.Msg)
	req.SetQuestion("alias.home.", dns.TypeCNAME)
	resp := h.ProcessQuery(req, "127.0.0.1")
	if resp == nil || len(resp.Answer) != 1 {
		t.Fatalf("response = %#v, want one CNAME", resp)
	}
	if cname, ok := resp.Answer[0].(*dns.CNAME); !ok || cname.Target != "storage.home." {
		t.Fatalf("answer = %#v", resp.Answer[0])
	}
}

func TestCNAMELoopFailsInsteadOfHanging(t *testing.T) {
	h := newRewriteHandler(t, nil, map[string]string{
		"a.home": "b.home",
		"b.home": "a.home",
	})
	req := new(dns.Msg)
	req.SetQuestion("a.home.", dns.TypeA)
	resp := h.ProcessQuery(req, "127.0.0.1")
	if resp == nil {
		t.Fatal("no response")
	}
	if resp.Rcode != dns.RcodeServerFailure {
		t.Fatalf("rcode = %d, want SERVFAIL for a loop", resp.Rcode)
	}
}

func TestCNAMESelfReferenceFails(t *testing.T) {
	h := newRewriteHandler(t, nil, map[string]string{"self.home": "self.home"})
	req := new(dns.Msg)
	req.SetQuestion("self.home.", dns.TypeA)
	resp := h.ProcessQuery(req, "127.0.0.1")
	if resp == nil || resp.Rcode != dns.RcodeServerFailure {
		t.Fatalf("response = %#v, want SERVFAIL", resp)
	}
}

func TestCNAMEChainDoesNotBypassProxy(t *testing.T) {
	// alias.home points at a name that is both proxied and has a custom A. A
	// direct query for proxied.home answers the relay address, so completing the
	// chain with the custom address would leak the origin.
	h := newRewriteHandler(t, []string{"proxied.home"}, map[string]string{
		"alias.home":   "proxied.home",
		"proxied.home": "192.0.2.77",
	})
	req := new(dns.Msg)
	req.SetQuestion("alias.home.", dns.TypeA)
	resp := h.ProcessQuery(req, "127.0.0.1")
	if resp == nil || resp.Rcode != dns.RcodeSuccess {
		t.Fatalf("response = %#v, want NOERROR with the chain", resp)
	}
	if len(resp.Answer) != 1 {
		t.Fatalf("answers = %v, want only the CNAME", resp.Answer)
	}
	if cname, ok := resp.Answer[0].(*dns.CNAME); !ok || cname.Target != "proxied.home." {
		t.Fatalf("answer = %#v", resp.Answer[0])
	}
}

func TestCNAMEChainOtherFamilyIsNODATA(t *testing.T) {
	h := newRewriteHandler(t, nil, map[string]string{
		"alias.home":   "storage.home",
		"storage.home": "2001:db8::5",
	})
	req := new(dns.Msg)
	req.SetQuestion("alias.home.", dns.TypeA)
	resp := h.ProcessQuery(req, "127.0.0.1")
	if resp == nil || resp.Rcode != dns.RcodeSuccess {
		t.Fatalf("response = %#v, want NOERROR", resp)
	}
	if len(resp.Answer) != 1 {
		t.Fatalf("answers = %v, want the CNAME only", resp.Answer)
	}
}
