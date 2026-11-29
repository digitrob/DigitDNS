package service

import (
	"bytes"
	"compress/zlib"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"
)

// AmneziaVPN share links.
//
// The app exports a client configuration as vpn:// + base64url(qCompress(JSON)),
// where qCompress is Qt's layout: a 4-byte big-endian uncompressed length
// followed by a zlib stream. The JSON envelope carries one or more protocol
// containers; the WireGuard/AmneziaWG one holds a last_config with either a
// ready-made INI or the structured fields the app itself connects with.
//
// The standalone AmneziaWG app and some panels use the simpler form: base64url
// of the plain INI. Both are accepted, and a pasted INI still works unchanged.

const (
	amneziaLinkPrefix = "vpn://"
	amneziaMaxPayload = 1 << 20
)

// NormalizeWireGuardEgress turns a pasted vpn:// link into the INI that is
// stored: the link is decoded, and the result is parsed once so a malformed
// link fails at save time. A raw INI is returned unchanged, as before; the
// tunnel still validates it when the egress is first used, which keeps a
// half-written config from being rejected on an unrelated edit.
func NormalizeWireGuardEgress(raw string) (string, error) {
	cfg := strings.TrimSpace(raw)
	if cfg == "" {
		return "", errors.New("a WireGuard configuration is required")
	}
	if !strings.HasPrefix(strings.ToLower(cfg), amneziaLinkPrefix) {
		return cfg, nil
	}
	ini, err := ParseAmneziaLink(cfg)
	if err != nil {
		return "", err
	}
	if _, err := parseWireGuardConf(ini); err != nil {
		return "", fmt.Errorf("the Amnezia link did not produce a usable WireGuard configuration: %w", err)
	}
	return ini, nil
}

// ParseAmneziaLink decodes a vpn:// link into a wg-quick/AmneziaWG INI.
func ParseAmneziaLink(link string) (string, error) {
	raw := strings.TrimSpace(link)
	if !strings.HasPrefix(strings.ToLower(raw), amneziaLinkPrefix) {
		return "", errors.New("not a vpn:// link")
	}
	data, err := decodeAmneziaToken(raw[len(amneziaLinkPrefix):])
	if err != nil {
		return "", err
	}
	if inflated, ok := qUncompress(data); ok {
		data = inflated
	}
	data = bytes.TrimSpace(data)
	if len(data) == 0 {
		return "", errors.New("the Amnezia link is empty")
	}
	if data[0] == '{' {
		return configFromAmneziaEnvelope(data)
	}
	if bytes.Contains(data, []byte("[Interface]")) {
		return string(data), nil
	}
	return "", errors.New("unsupported Amnezia link: no WireGuard configuration found")
}

func decodeAmneziaToken(token string) ([]byte, error) {
	token = strings.Map(func(r rune) rune {
		if r == '\n' || r == '\r' || r == ' ' || r == '\t' {
			return -1
		}
		return r
	}, token)
	for _, enc := range []*base64.Encoding{
		base64.RawURLEncoding, base64.URLEncoding, base64.RawStdEncoding, base64.StdEncoding,
	} {
		if data, err := enc.DecodeString(token); err == nil {
			return data, nil
		}
	}
	return nil, errors.New("the Amnezia link is not valid base64")
}

// qUncompress reverses Qt's qCompress. It also accepts a bare zlib stream,
// because some exporters omit the length prefix.
func qUncompress(data []byte) ([]byte, bool) {
	if len(data) > 4 {
		if out, ok := inflate(data[4:]); ok {
			return out, true
		}
	}
	if len(data) > 2 && data[0] == 0x78 {
		if out, ok := inflate(data); ok {
			return out, true
		}
	}
	return nil, false
}

func inflate(data []byte) ([]byte, bool) {
	r, err := zlib.NewReader(bytes.NewReader(data))
	if err != nil {
		return nil, false
	}
	defer r.Close()
	out, err := io.ReadAll(io.LimitReader(r, amneziaMaxPayload))
	if err != nil || len(out) == 0 {
		return nil, false
	}
	return out, true
}

type amneziaEnvelope struct {
	HostName    string             `json:"hostName"`
	DNS1        string             `json:"dns1"`
	DNS2        string             `json:"dns2"`
	APIEndpoint string             `json:"api_endpoint"`
	APIKey      string             `json:"api_key"`
	Containers  []amneziaContainer `json:"containers"`
}

type amneziaContainer struct {
	Container string           `json:"container"`
	AWG       *amneziaAWGBlock `json:"awg"`
	WireGuard *amneziaAWGBlock `json:"wireguard"`
}

type amneziaAWGBlock struct {
	LastConfig json.RawMessage `json:"last_config"`
	Port       any             `json:"port"`
}

// amneziaLastConfig mirrors the fields the Amnezia app reads when connecting.
// The INI in Config is preferred; the structured fields rebuild one when a
// server export omits it.
type amneziaLastConfig struct {
	Config              string   `json:"config"`
	ClientPrivKey       string   `json:"client_priv_key"`
	ClientIP            string   `json:"client_ip"`
	ServerPubKey        string   `json:"server_pub_key"`
	PSKKey              string   `json:"psk_key"`
	AllowedIPs          []string `json:"allowed_ips"`
	MTU                 string   `json:"mtu"`
	PersistentKeepAlive string   `json:"persistent_keep_alive"`
	HostName            string   `json:"hostName"`
	Port                any      `json:"port"`

	Jc   string `json:"Jc"`
	Jmin string `json:"Jmin"`
	Jmax string `json:"Jmax"`
	S1   string `json:"S1"`
	S2   string `json:"S2"`
	S3   string `json:"S3"`
	S4   string `json:"S4"`
	H1   string `json:"H1"`
	H2   string `json:"H2"`
	H3   string `json:"H3"`
	H4   string `json:"H4"`
	I1   string `json:"I1"`
	I2   string `json:"I2"`
	I3   string `json:"I3"`
	I4   string `json:"I4"`
	I5   string `json:"I5"`

	HeaderProtectionKey    string `json:"HeaderProtectionKey"`
	ContentPaddingAddition string `json:"ContentPaddingAddition"`
	RandomTrailers         string `json:"RandomTrailers"`
	DisableCookies         string `json:"DisableCookies"`
	RekeyAfterTime         string `json:"RekeyAfterTime"`
	RekeyTimeout           string `json:"RekeyTimeout"`
	RejectAfterTime        string `json:"RejectAfterTime"`
	KeepaliveTimeout       string `json:"KeepaliveTimeout"`
	MaxHandshakeAttempts   string `json:"MaxHandshakeAttempts"`
}

func configFromAmneziaEnvelope(data []byte) (string, error) {
	var env amneziaEnvelope
	if err := json.Unmarshal(data, &env); err != nil {
		return "", errors.New("the Amnezia link does not contain a readable configuration")
	}
	if len(env.Containers) == 0 {
		if env.APIEndpoint != "" || env.APIKey != "" {
			return "", errors.New("this is an Amnezia server installation link, not a client configuration; export a client configuration from the Amnezia app and paste that link instead")
		}
		return "", errors.New("the Amnezia link has no protocol containers")
	}

	var block *amneziaAWGBlock
	for i := range env.Containers {
		c := &env.Containers[i]
		name := strings.ToLower(c.Container)
		if c.AWG != nil || c.WireGuard != nil || strings.Contains(name, "awg") || strings.Contains(name, "wireguard") {
			if c.AWG != nil {
				block = c.AWG
			} else {
				block = c.WireGuard
			}
			break
		}
	}
	if block == nil || len(block.LastConfig) == 0 {
		return "", errors.New("the Amnezia link has no WireGuard or AmneziaWG container")
	}

	last, err := parseAmneziaLastConfig(block.LastConfig)
	if err != nil {
		return "", err
	}
	if strings.TrimSpace(last.Config) != "" {
		ini := substituteAmneziaPlaceholders(last.Config, last, env)
		if strings.Contains(ini, "$WIREGUARD_CLIENT_PRIVATE_KEY") {
			return "", errors.New("the Amnezia link carries a placeholder private key and no client key; use a client export")
		}
		return ini, nil
	}
	return amneziaLastConfigINI(last, env, block), nil
}

func parseAmneziaLastConfig(raw json.RawMessage) (amneziaLastConfig, error) {
	var last amneziaLastConfig
	if len(raw) == 0 {
		return last, errors.New("the Amnezia link has an empty last_config")
	}
	// The app double-serialises this field: a JSON string holding JSON.
	var asString string
	if err := json.Unmarshal(raw, &asString); err == nil {
		raw = json.RawMessage(asString)
	}
	if err := json.Unmarshal(raw, &last); err != nil {
		return last, errors.New("the Amnezia link's last_config is not valid JSON")
	}
	return last, nil
}

// substituteAmneziaPlaceholders fills the two tokens the app leaves in the INI
// for the panel to decide: DNS and (for server exports) the client private key.
func substituteAmneziaPlaceholders(ini string, last amneziaLastConfig, env amneziaEnvelope) string {
	primary := strings.TrimSpace(env.DNS1)
	if primary == "" {
		primary = "1.1.1.1"
	}
	secondary := strings.TrimSpace(env.DNS2)
	if secondary == "" {
		secondary = "8.8.8.8"
	}
	out := strings.ReplaceAll(ini, "$PRIMARY_DNS", primary)
	out = strings.ReplaceAll(out, "$SECONDARY_DNS", secondary)
	if key := strings.TrimSpace(last.ClientPrivKey); key != "" {
		out = strings.ReplaceAll(out, "$WIREGUARD_CLIENT_PRIVATE_KEY", key)
	}
	return out
}

func amneziaLastConfigINI(last amneziaLastConfig, env amneziaEnvelope, block *amneziaAWGBlock) string {
	var b strings.Builder
	b.WriteString("[Interface]\n")
	writeIf := func(key, value string) {
		if strings.TrimSpace(value) != "" {
			fmt.Fprintf(&b, "%s = %s\n", key, strings.TrimSpace(value))
		}
	}
	writeIf("Address", last.ClientIP)
	var dns []string
	if env.DNS1 != "" {
		dns = append(dns, env.DNS1)
	}
	if env.DNS2 != "" {
		dns = append(dns, env.DNS2)
	}
	if len(dns) > 0 {
		writeIf("DNS", strings.Join(dns, ", "))
	}
	writeIf("PrivateKey", last.ClientPrivKey)
	writeIf("MTU", last.MTU)
	for _, field := range []struct{ key, value string }{
		{"Jc", last.Jc}, {"Jmin", last.Jmin}, {"Jmax", last.Jmax},
		{"S1", last.S1}, {"S2", last.S2}, {"S3", last.S3}, {"S4", last.S4},
		{"H1", last.H1}, {"H2", last.H2}, {"H3", last.H3}, {"H4", last.H4},
		{"I1", last.I1}, {"I2", last.I2}, {"I3", last.I3}, {"I4", last.I4}, {"I5", last.I5},
		{"HeaderProtectionKey", last.HeaderProtectionKey},
		{"ContentPaddingAddition", last.ContentPaddingAddition},
		{"RandomTrailers", last.RandomTrailers},
		{"DisableCookies", last.DisableCookies},
		{"RekeyAfterTime", last.RekeyAfterTime},
		{"RekeyTimeout", last.RekeyTimeout},
		{"RejectAfterTime", last.RejectAfterTime},
		{"KeepaliveTimeout", last.KeepaliveTimeout},
		{"MaxHandshakeAttempts", last.MaxHandshakeAttempts},
	} {
		writeIf(field.key, field.value)
	}

	b.WriteString("\n[Peer]\n")
	writeIf("PublicKey", last.ServerPubKey)
	writeIf("PresharedKey", last.PSKKey)
	if len(last.AllowedIPs) > 0 {
		writeIf("AllowedIPs", strings.Join(last.AllowedIPs, ", "))
	}
	host := strings.TrimSpace(last.HostName)
	if host == "" {
		host = strings.TrimSpace(env.HostName)
	}
	port := amneziaPort(last.Port)
	if port == "" {
		port = amneziaPort(block.Port)
	}
	if port == "" {
		port = "51820"
	}
	if host != "" {
		writeIf("Endpoint", net.JoinHostPort(host, port))
	}
	writeIf("PersistentKeepalive", last.PersistentKeepAlive)
	return b.String()
}

// amneziaPort accepts both spellings the app uses: a JSON string ("51820") and
// a JSON number (51820).
func amneziaPort(value any) string {
	switch v := value.(type) {
	case string:
		return strings.TrimSpace(v)
	case float64:
		if v > 0 && v < 65536 {
			return fmt.Sprintf("%.0f", v)
		}
	}
	return ""
}
