package web

import "testing"

// A nil *certHolder is a legal value for the type but not for a method that
// dereferences it. The DNS layer normalises a typed nil before installing one,
// and this guard makes a second path to the same state fail the handshake
// instead of panicking the process.
func TestNilCertHolderServesNoCertificate(t *testing.T) {
	var h *certHolder
	cert, err := h.GetCertificate(nil)
	if cert != nil || err != nil {
		t.Fatalf("nil holder GetCertificate() = (%v, %v), want (nil, nil)", cert, err)
	}
}
