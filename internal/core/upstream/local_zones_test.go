package upstream

import (
	"net"
	"testing"
	"time"

	"digitdns/internal/core/resolution"
	"github.com/miekg/dns"
)

func serveUDPAnswers(t *testing.T, answers map[string]string) (addr string, stop func()) {
	t.Helper()
	pc, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := &dns.Server{PacketConn: pc, Handler: dns.HandlerFunc(func(w dns.ResponseWriter, req *dns.Msg) {
		m := new(dns.Msg)
		m.SetReply(req)
		if ip, ok := answers[req.Question[0].Name]; ok {
			rr, _ := dns.NewRR(req.Question[0].Name + " 60 IN A " + ip)
			if rr != nil {
				m.Answer = append(m.Answer, rr)
			}
		}
		_ = w.WriteMsg(m)
	})}
	go func() { _ = srv.ActivateAndServe() }()
	return pc.LocalAddr().String(), func() { _ = srv.Shutdown() }
}

func TestLocalZonePinsSuffixAndDoesNotFallBack(t *testing.T) {
	normalAddr, stopNormal := serveUDPAnswers(t, map[string]string{
		"other.example.": "192.0.2.1",
		"nas.home.arpa.": "192.0.2.99",
	})
	defer stopNormal()
	localAddr, stopLocal := serveUDPAnswers(t, map[string]string{
		"nas.home.arpa.": "10.0.0.9",
	})
	defer stopLocal()

	pool := NewUpstreamPool([]string{normalAddr}, time.Second, false, "")
	pool.SetPolicy(Policy{LocalZones: []resolution.LocalZone{{
		Suffix: "home.arpa", Upstream: localAddr, Enabled: true,
	}}})

	req := new(dns.Msg)
	req.SetQuestion("nas.home.arpa.", dns.TypeA)
	resp, _, used, err := pool.ExchangeFor(req, "nas.home.arpa")
	if err != nil {
		t.Fatalf("ExchangeFor: %v", err)
	}
	if len(resp.Answer) != 1 || resp.Answer[0].(*dns.A).A.String() != "10.0.0.9" {
		t.Fatalf("answer = %v, want the local server's 10.0.0.9", resp.Answer)
	}
	if used != localAddr {
		t.Fatalf("used upstream %q, want local %q", used, localAddr)
	}
	if !pool.IsLocalZone("deep.nas.home.arpa") {
		t.Fatal("IsLocalZone missed a subdomain of a local zone")
	}

	req2 := new(dns.Msg)
	req2.SetQuestion("other.example.", dns.TypeA)
	resp2, _, _, err := pool.ExchangeFor(req2, "other.example")
	if err != nil {
		t.Fatalf("ExchangeFor other: %v", err)
	}
	if len(resp2.Answer) != 1 || resp2.Answer[0].(*dns.A).A.String() != "192.0.2.1" {
		t.Fatalf("other answer = %v, want the normal upstream", resp2.Answer)
	}
	if pool.IsLocalZone("other.example") {
		t.Fatal("IsLocalZone matched an unrelated name")
	}
}
