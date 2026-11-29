package service

import (
	"bytes"
	"compress/zlib"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"strings"
	"testing"

	"digitdns/internal/database"
)

func testKey(fill byte) string {
	return base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{fill}, 32))
}

func testINI(extraInterface string) string {
	return `[Interface]
Address = 10.8.1.3/32
DNS = 9.9.9.9, 8.8.8.8
PrivateKey = ` + testKey(1) + `
` + extraInterface + `
[Peer]
PublicKey = ` + testKey(2) + `
PresharedKey = ` + testKey(3) + `
AllowedIPs = 0.0.0.0/0, ::/0
Endpoint = 203.0.113.9:51820
PersistentKeepalive = 25-35
`
}

// qCompress mirrors Qt's layout: a 4-byte big-endian uncompressed length and a
// zlib stream.
func qCompressForTest(t *testing.T, data []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	var header [4]byte
	binary.BigEndian.PutUint32(header[:], uint32(len(data)))
	buf.Write(header[:])
	w := zlib.NewWriter(&buf)
	if _, err := w.Write(data); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func linkFromEnvelope(t *testing.T, envelope any) string {
	t.Helper()
	raw, err := json.Marshal(envelope)
	if err != nil {
		t.Fatal(err)
	}
	return "vpn://" + base64.RawURLEncoding.EncodeToString(qCompressForTest(t, raw))
}

func TestParseAmneziaLinkWithConfig(t *testing.T) {
	last := map[string]any{
		"config":          testINI(""),
		"client_priv_key": testKey(4),
		"client_ip":       "10.8.1.3",
		"server_pub_key":  testKey(2),
		"allowed_ips":     []string{"0.0.0.0/0", "::/0"},
		"port":            51820,
	}
	lastJSON, _ := json.Marshal(last)
	envelope := map[string]any{
		"hostName": "203.0.113.9",
		"dns1":     "9.9.9.9",
		"containers": []map[string]any{{
			"container": "amnezia-awg2",
			"awg": map[string]any{
				"last_config": string(lastJSON),
				"port":        "51820",
			},
		}},
	}
	ini, err := ParseAmneziaLink(linkFromEnvelope(t, envelope))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if !strings.Contains(ini, "DNS = 9.9.9.9, 8.8.8.8") {
		t.Fatalf("placeholder DNS was not filled:\n%s", ini)
	}
	if _, err := parseWireGuardConf(ini); err != nil {
		t.Fatalf("parsed link is not a valid config: %v", err)
	}
}

func TestParseAmneziaLinkWithPlaceholders(t *testing.T) {
	config := strings.Replace(testINI(""), "PrivateKey = "+testKey(1), "PrivateKey = $WIREGUARD_CLIENT_PRIVATE_KEY", 1)
	config = strings.Replace(config, "DNS = 9.9.9.9, 8.8.8.8", "DNS = $PRIMARY_DNS, $SECONDARY_DNS", 1)
	last := map[string]any{"config": config, "client_priv_key": testKey(7)}
	lastJSON, _ := json.Marshal(last)
	envelope := map[string]any{
		"dns1":       "1.1.1.1",
		"dns2":       "1.0.0.1",
		"containers": []map[string]any{{"container": "amnezia-awg", "awg": map[string]any{"last_config": string(lastJSON)}}},
	}
	ini, err := ParseAmneziaLink(linkFromEnvelope(t, envelope))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if strings.Contains(ini, "$") {
		t.Fatalf("unsubstituted placeholder left in config:\n%s", ini)
	}
	if !strings.Contains(ini, testKey(7)) || !strings.Contains(ini, "DNS = 1.1.1.1, 1.0.0.1") {
		t.Fatalf("client key or DNS missing:\n%s", ini)
	}
}

func TestParseAmneziaLinkStructuredOnly(t *testing.T) {
	last := map[string]any{
		"client_priv_key":       testKey(1),
		"client_ip":             "10.8.1.3/32",
		"server_pub_key":        testKey(2),
		"psk_key":               testKey(3),
		"allowed_ips":           []string{"0.0.0.0/0", "::/0"},
		"mtu":                   "1280",
		"persistent_keep_alive": "25-35",
		"hostName":              "203.0.113.9",
		"port":                  51820,
		"Jc":                    "4",
		"Jmin":                  "10",
		"Jmax":                  "50",
		"S1":                    "12",
		"S2":                    "12",
		"S3":                    "12",
		"S4":                    "12",
		"H1":                    "1",
		"H2":                    "2",
		"H3":                    "3",
		"H4":                    "4",
		"I1":                    "<r 2><b 0x0100>",
		"RandomTrailers":        "on",
		"DisableCookies":        "on",
	}
	lastJSON, _ := json.Marshal(last)
	envelope := map[string]any{
		"dns1":       "9.9.9.9",
		"containers": []map[string]any{{"container": "amnezia-awg2", "awg": map[string]any{"last_config": string(lastJSON)}}},
	}
	ini, err := ParseAmneziaLink(linkFromEnvelope(t, envelope))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	conf, err := parseWireGuardConf(ini)
	if err != nil {
		t.Fatalf("rebuilt config is invalid: %v\n%s", err, ini)
	}
	if conf.awg.jc != 4 || conf.awg.h4 != "4" || conf.awg.i1 == "" {
		t.Fatalf("AWG params missing from rebuilt config: %+v", conf.awg)
	}
	if len(conf.peers) != 1 || conf.peers[0].endpoint != "203.0.113.9:51820" {
		t.Fatalf("peer endpoint missing: %+v", conf.peers)
	}
	if conf.peers[0].keepalive != "25-35" {
		t.Fatalf("keepalive range lost: %q", conf.peers[0].keepalive)
	}
}

func TestParseAmneziaLinkPlainINI(t *testing.T) {
	link := "vpn://" + base64.RawURLEncoding.EncodeToString([]byte(testINI("")))
	ini, err := ParseAmneziaLink(link)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if !strings.Contains(ini, "[Interface]") {
		t.Fatalf("plain INI link was not returned:\n%s", ini)
	}
}

func TestParseAmneziaLinkRejectsInstallLink(t *testing.T) {
	raw := []byte(`{"api_endpoint":"https://example.test/api","api_key":"secret"}`)
	link := "vpn://" + base64.RawURLEncoding.EncodeToString(qCompressForTest(t, raw))
	_, err := ParseAmneziaLink(link)
	if err == nil || !strings.Contains(err.Error(), "server installation link") {
		t.Fatalf("install link error = %v, want a server-installation message", err)
	}
}

func TestParseAmneziaLinkRejectsGarbage(t *testing.T) {
	for _, link := range []string{"vpn://", "vpn://not-base64!!!", "vpn://" + base64.RawURLEncoding.EncodeToString([]byte("hello"))} {
		if _, err := ParseAmneziaLink(link); err == nil {
			t.Fatalf("%q was accepted", link)
		}
	}
}

func TestAWGConfigAndUAPI(t *testing.T) {
	awg := `Jc = 4
Jmin = 10
Jmax = 50
S1 = 12
S2 = 12
S3 = 12
S4 = 12
H1 = 1
H2 = 2
H3 = 3
H4 = 4
I1 = <r 2><b 0x0100>
HeaderProtectionKey = ` + base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{0xab}, 32)) + `
RandomTrailers = on
DisableCookies = on
RekeyAfterTime = 100-120`
	conf, err := parseWireGuardConf(testINI(awg))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if conf.awg.jc != 4 || conf.awg.s4 != 12 || conf.awg.h1 != "1" || conf.awg.i1 == "" {
		t.Fatalf("AWG fields = %+v", conf.awg)
	}
	if conf.awg.randomTrailers != "true" || conf.awg.disableCookies != "true" {
		t.Fatalf("on/off not normalised: %+v", conf.awg)
	}
	if conf.awg.headerProtectionKey != strings.Repeat("ab", 32) {
		t.Fatalf("header protection key = %q", conf.awg.headerProtectionKey)
	}
	uapi, err := buildWireGuardUAPI(conf)
	if err != nil {
		t.Fatalf("uapi: %v", err)
	}
	for _, want := range []string{
		"jc=4\n", "jmin=10\n", "jmax=50\n", "s1=12\n", "s4=12\n",
		"h1=1\n", "h4=4\n", "i1=<r 2><b 0x0100>\n",
		"header_protection_key=" + strings.Repeat("ab", 32) + "\n",
		"random_trailers=true\n", "disable_cookies=true\n",
		"persistent_keepalive_interval=25-35\n",
	} {
		if !strings.Contains(uapi, want) {
			t.Fatalf("UAPI missing %q:\n%s", want, uapi)
		}
	}
	if strings.Index(uapi, "jc=4") > strings.Index(uapi, "public_key=") {
		t.Fatalf("AWG keys must be written before the first peer:\n%s", uapi)
	}
}

func TestAWGValidation(t *testing.T) {
	if _, err := parseWireGuardConf(testINI("Jc = 4\nJmin = 60\nJmax = 10")); err == nil {
		t.Fatal("Jmin > Jmax was accepted")
	}
	if _, err := parseWireGuardConf(testINI("H1 = 10-1")); err == nil {
		t.Fatal("descending H range was accepted")
	}
	if _, err := parseWireGuardConf(testINI("S1 = 70000")); err == nil {
		t.Fatal("S1 above 65535 was accepted")
	}
	if _, err := parseWireGuardConf(testINI("HeaderProtectionKey = not-a-key")); err == nil {
		t.Fatal("invalid header protection key was accepted")
	}
}

func TestPlainWireGuardUAPIIsUnchanged(t *testing.T) {
	conf, err := parseWireGuardConf(testINI(""))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if conf.awg.present() {
		t.Fatal("a plain config must not look like AmneziaWG")
	}
	uapi, err := buildWireGuardUAPI(conf)
	if err != nil {
		t.Fatalf("uapi: %v", err)
	}
	for _, key := range []string{"jc=", "jmin=", "h1=", "i1=", "header_protection_key="} {
		if strings.Contains(uapi, key) {
			t.Fatalf("plain WireGuard UAPI contains %q", key)
		}
	}
}

func TestNormalizeWireGuardEgress(t *testing.T) {
	if _, err := NormalizeWireGuardEgress(""); err == nil {
		t.Fatal("empty config was accepted")
	}
	normalized, err := NormalizeWireGuardEgress(testINI(""))
	if err != nil {
		t.Fatalf("raw INI: %v", err)
	}
	if !strings.Contains(normalized, "[Interface]") {
		t.Fatalf("normalised config lost its body: %q", normalized)
	}
}

func TestAWGHeaderKeyAcceptsHex(t *testing.T) {
	key := strings.Repeat("cd", 32)
	got, err := awgHeaderKeyHex(key)
	if err != nil {
		t.Fatalf("hex key: %v", err)
	}
	if got != key {
		t.Fatalf("hex key = %q, want %q", got, key)
	}
	if _, err := awgHeaderKeyHex(hex.EncodeToString([]byte("short"))); err == nil {
		t.Fatal("a short hex key was accepted")
	}
}

func TestEgressConfigDerivesWireGuardEndpoint(t *testing.T) {
	e := database.Egress{
		Kind:   database.EgressKindWireGuard,
		Config: testINI(""),
	}
	cfg := configFromEgress(e)
	if cfg.Endpoint != "203.0.113.9:51820" {
		t.Fatalf("endpoint = %q, want the peer's host:port", cfg.Endpoint)
	}
}
