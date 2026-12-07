package dnssec

import (
	"context"
	"fmt"
	"net/netip"
	"strings"
	"testing"
	"time"

	"github.com/miekg/dns"
)

func reverse6(addr string) string {
	ip := netip.MustParseAddr(addr).As16()
	labels := make([]string, 0, 32)
	for i := len(ip) - 1; i >= 0; i-- {
		labels = append(labels, fmt.Sprintf("%x", ip[i]&0x0f))
		labels = append(labels, fmt.Sprintf("%x", ip[i]>>4))
	}
	return strings.Join(labels, ".") + ".ip6.arpa."
}

func TestSpecialUseName(t *testing.T) {
	tests := []struct {
		name string
		want bool
	}{
		// RFC 1918 / loopback / link-local / CGNAT.
		{"1.2.168.192.in-addr.arpa.", true},
		{"44.2.168.192.in-addr.arpa.", true},
		{"168.192.in-addr.arpa.", true}, // the partial name a DS walk asks for
		{"5.5.5.10.in-addr.arpa.", true},
		{"10.in-addr.arpa.", true},
		{"1.0.0.127.in-addr.arpa.", true},
		{"1.1.254.169.in-addr.arpa.", true},
		{"1.2.16.172.in-addr.arpa.", true},
		{"1.2.31.172.in-addr.arpa.", true},
		{"1.2.32.172.in-addr.arpa.", false},
		{"1.0.0.100.in-addr.arpa.", false}, // 100.0.0.1 is not CGNAT, only 100.64/10 is
		{"1.0.64.100.in-addr.arpa.", true}, // 100.64.0.1
		{"1.128.100.in-addr.arpa.", false},
		// Documentation and benchmark ranges.
		{"2.0.0.192.in-addr.arpa.", true},
		{"100.100.51.198.in-addr.arpa.", true},
		{"113.0.203.in-addr.arpa.", true},
		{"1.0.18.198.in-addr.arpa.", true},
		{"255.255.255.255.in-addr.arpa.", true},
		// Public reverse names keep validation.
		{"4.4.8.8.in-addr.arpa.", false},
		{"1.1.1.1.in-addr.arpa.", false},
		{"1.in-addr.arpa.", false},
		{"in-addr.arpa.", false},
		// IPv6: ULA, link-local, loopback, documentation.
		{reverse6("fd00::1"), true},
		{reverse6("fc00::1"), true},
		{"d.f.ip6.arpa.", true},
		{reverse6("fe80::1"), true},
		{reverse6("2001:db8::1"), true},
		{reverse6("::1"), true},
		// Public IPv6 reverse keeps validation.
		{reverse6("2606:4700::1111"), false},
		{"ip6.arpa.", false},
		// Ordinary names are untouched.
		{"example.com.", false},
		{"", false},
	}
	for _, test := range tests {
		if got := SpecialUseName(test.name); got != test.want {
			t.Errorf("SpecialUseName(%q) = %v, want %v", test.name, got, test.want)
		}
	}
}

// A private reverse name is answered insecure without walking the chain: the
// fetcher would fail the test if the validator asked it for a DS record.
func TestValidateSkipsSpecialUseNames(t *testing.T) {
	fetcher := &failingFetcher{t: t}
	v := New(fetcher)
	v.now = func() time.Time { return time.Unix(1_800_000_000, 0).UTC() }

	q := dns.Question{Name: "1.2.168.192.in-addr.arpa.", Qtype: dns.TypePTR, Qclass: dns.ClassINET}
	resp := new(dns.Msg)
	resp.SetReply(&dns.Msg{Question: []dns.Question{q}})
	resp.Rcode = dns.RcodeNameError

	if got := v.Validate(context.Background(), q, resp); got.Status != Insecure {
		t.Fatalf("Validate(%s) status = %v (%s), want insecure", q.Name, got.Status, got.Reason)
	}
}

// A zone can be delegated below a name that has no DS and no NS of its own
// (an empty non-terminal). Google's public reverse zones are the real-world
// case: 4.8.8.in-addr.arpa hangs off 8.in-addr.arpa, while 8.8.in-addr.arpa
// exists only as an ENT. The walk must keep descending instead of concluding
// that the target lives in the parent zone.
func TestWalkFindsDelegationBelowEmptyNonTerminal(t *testing.T) {
	f := &fakeFetcher{answers: make(map[string]*dns.Msg)}
	root := newTestZone(t, ".")
	parent := newTestZone(t, "a.")

	rootKeys := []dns.RR{dnskeyRR(root)}
	f.put(".", dns.TypeDNSKEY, dns.RcodeSuccess, append(rootKeys, root.sign(t, rootKeys, ".")...), nil)
	dsParent := []dns.RR{dsRR(parent)}
	f.put("a.", dns.TypeDS, dns.RcodeSuccess, append(dsParent, root.sign(t, dsParent, ".")...), nil)
	parentKeys := []dns.RR{dnskeyRR(parent)}
	f.put("a.", dns.TypeDNSKEY, dns.RcodeSuccess, append(parentKeys, parent.sign(t, parentKeys, "a.")...), nil)

	// x.a. is an empty non-terminal: no DS, no NS.
	nsecX := mustRR(t, "a. 300 IN NSEC z.a. NS SOA RRSIG DNSKEY NSEC3PARAM")
	f.put("x.a.", dns.TypeDS, dns.RcodeNameError, nil, append([]dns.RR{nsecX}, parent.sign(t, []dns.RR{nsecX}, "a.")...))
	f.put("x.a.", dns.TypeNS, dns.RcodeSuccess, nil, nil)

	// y.x.a. is an unsigned delegation below that ENT.
	nsecY := mustRR(t, "y.x.a. 300 IN NSEC zzz.x.a. NS RRSIG NSEC")
	f.put("y.x.a.", dns.TypeDS, dns.RcodeSuccess, nil, append([]dns.RR{nsecY}, parent.sign(t, []dns.RR{nsecY}, "a.")...))
	nsResp := new(dns.Msg)
	nsResp.SetQuestion("y.x.a.", dns.TypeNS)
	nsResp.Response = true
	nsResp.Answer = []dns.RR{mustRR(t, "y.x.a. 300 IN NS ns.y.x.a.")}
	f.answers[fetchKey("y.x.a.", dns.TypeNS)] = nsResp

	v := New(f)
	v.SetTrustAnchors([]string{
		fmt.Sprintf(". 3600 IN DS %d %d %d %s", root.ds.KeyTag, root.ds.Algorithm, root.ds.DigestType, root.ds.Digest),
	})
	_, zone, status, err := v.walk(context.Background(), "host.y.x.a.")
	if err != nil {
		t.Fatalf("walk: %v", err)
	}
	if status != Insecure {
		t.Fatalf("walk status = %v in zone %q, want insecure", status, zone)
	}
}

type failingFetcher struct{ t *testing.T }

func (f *failingFetcher) Fetch(_ context.Context, name string, qtype uint16) (*dns.Msg, error) {
	f.t.Errorf("validator fetched %s/%s for a special-use name", name, dns.TypeToString[qtype])
	return nil, nil
}
