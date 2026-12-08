package agent

import (
	"encoding/binary"
	"net"
	"testing"
	"time"
)

// testQUICInitial is a minimal valid long-header QUIC Initial: the same shape
// the hub's guard parses, padded to the 1200-byte minimum.
func testQUICInitial(dcid, scid []byte) []byte {
	pkt := make([]byte, 0, 1200)
	pkt = append(pkt, 0xc0)
	pkt = binary.BigEndian.AppendUint32(pkt, 1)
	pkt = append(pkt, byte(len(dcid)))
	pkt = append(pkt, dcid...)
	pkt = append(pkt, byte(len(scid)))
	pkt = append(pkt, scid...)
	pkt = append(pkt, make([]byte, 1200-len(pkt))...)
	return pkt
}

func boolPtr(v bool) *bool { return &v }

func startGuardAgent(t *testing.T, enabled bool) *Server {
	t.Helper()
	srv := NewServer(Config{
		Listen:     "127.0.0.1:0",
		QUICReject: boolPtr(enabled),
	})
	if err := srv.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() { _ = srv.Close() })
	return srv
}

func TestAgentQUICGuardAnswersAnInitial(t *testing.T) {
	srv := startGuardAgent(t, true)
	conn := srv.quicConn
	if conn == nil {
		t.Fatal("QUIC guard did not bind")
	}

	client, err := net.DialUDP("udp", nil, conn.LocalAddr().(*net.UDPAddr))
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()

	dcid := []byte{1, 2, 3, 4, 5, 6, 7, 8}
	scid := []byte{9, 10, 11, 12}
	if _, err := client.Write(testQUICInitial(dcid, scid)); err != nil {
		t.Fatal(err)
	}
	_ = client.SetReadDeadline(time.Now().Add(2 * time.Second))
	buf := make([]byte, 1500)
	n, err := client.Read(buf)
	if err != nil {
		t.Fatalf("no Version Negotiation reply: %v", err)
	}
	reply := buf[:n]
	if binary.BigEndian.Uint32(reply[1:5]) != 0 {
		t.Fatal("reply is not a Version Negotiation packet")
	}
	if got := int(reply[5]); got != len(scid) {
		t.Fatalf("reply destination CID length = %d, want %d", got, len(scid))
	}
	if rejected, _, _ := srv.QUICStats(); rejected != 1 {
		t.Fatalf("rejected = %d, want 1", rejected)
	}
}

func TestAgentQUICGuardIgnoresSmallPackets(t *testing.T) {
	srv := startGuardAgent(t, true)
	conn := srv.quicConn
	if conn == nil {
		t.Fatal("QUIC guard did not bind")
	}
	client, err := net.DialUDP("udp", nil, conn.LocalAddr().(*net.UDPAddr))
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()

	if _, err := client.Write([]byte{0xc0, 0, 0, 0, 1, 0, 0}); err != nil {
		t.Fatal(err)
	}
	_ = client.SetReadDeadline(time.Now().Add(200 * time.Millisecond))
	if n, _, err := client.ReadFromUDP(make([]byte, 1500)); err == nil {
		t.Fatalf("small datagram was answered with %d bytes", n)
	}
	if _, ignored, _ := srv.QUICStats(); ignored != 1 {
		t.Fatalf("ignored = %d, want 1", ignored)
	}
}

func TestAgentQUICGuardIsDisabled(t *testing.T) {
	srv := startGuardAgent(t, false)
	if srv.quicConn != nil {
		t.Fatal("QUIC guard bound while disabled")
	}
}

func TestQUICRejectEnabledDefault(t *testing.T) {
	if !(Config{}).QUICRejectEnabled() {
		t.Fatal("an absent quic_reject must default to enabled")
	}
	if (Config{QUICReject: boolPtr(false)}).QUICRejectEnabled() {
		t.Fatal("quic_reject=false must disable the guard")
	}
}

func TestQUICListenAddressPrefers443(t *testing.T) {
	host, port, ok := quicListenAddress(":80,:443", false)
	if !ok || host != "0.0.0.0" || port != 443 {
		t.Fatalf("quicListenAddress = (%q, %d, %v), want (0.0.0.0, 443, true)", host, port, ok)
	}
}

func TestQUICListenAddressFallsBackToFirst(t *testing.T) {
	host, port, ok := quicListenAddress("127.0.0.1:18443", true)
	if !ok || host != "127.0.0.1" || port != 18443 {
		t.Fatalf("quicListenAddress = (%q, %d, %v), want (127.0.0.1, 18443, true)", host, port, ok)
	}
}

func TestQUICListenAddressPrefersTLSOverHTTP(t *testing.T) {
	host, port, ok := quicListenAddress(":80,:18443", false)
	if !ok || host != "0.0.0.0" || port != 18443 {
		t.Fatalf("quicListenAddress = (%q, %d, %v), want (0.0.0.0, 18443, true)", host, port, ok)
	}
}
