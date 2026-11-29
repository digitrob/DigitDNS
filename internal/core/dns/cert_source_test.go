package dns

import (
	"crypto/tls"
	"testing"
)

// testCertSource stands in for the web layer's *certHolder: a pointer type whose
// nil value still satisfies the CertSource interface.
type testCertSource struct {
	cert *tls.Certificate
}

func (s *testCertSource) GetCertificate(*tls.ClientHelloInfo) (*tls.Certificate, error) {
	return s.cert, nil
}

// A typed nil is not the same interface value as nil. The rebind callback in main
// passes a *certHolder-typed nil when the dedicated DoH/DoT domain is cleared;
// before this was normalised, the DNS server stored it, installed a method value
// bound to a nil receiver, and the next DoT handshake crashed the daemon.
func TestSetDOTCertSourceNormalisesTypedNil(t *testing.T) {
	s := &Server{}
	var typedNil *testCertSource
	s.SetDOTCertSource(typedNil)

	s.tlsMu.Lock()
	defer s.tlsMu.Unlock()
	if s.dotCertSource != nil {
		t.Fatalf("dotCertSource = %#v, want a nil interface", s.dotCertSource)
	}
}

func TestApplyDOTCertSourceIgnoresTypedNil(t *testing.T) {
	cfg := &tls.Config{}
	var typedNil *testCertSource
	applyDOTCertSource(cfg, typedNil)
	if cfg.GetCertificate != nil {
		t.Fatal("a typed-nil source installed GetCertificate; the next handshake would panic")
	}
}

func TestSetDOTCertSourceKeepsARealSource(t *testing.T) {
	s := &Server{}
	src := &testCertSource{}
	s.SetDOTCertSource(src)

	s.tlsMu.Lock()
	defer s.tlsMu.Unlock()
	if s.dotCertSource != src {
		t.Fatalf("dotCertSource = %#v, want the installed source", s.dotCertSource)
	}
}
