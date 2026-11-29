package service

import (
	"context"
	"crypto/tls"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"net"
	"net/netip"
	"strconv"
	"strings"
	"sync"
	"time"

	"digitdns/internal/database"
	"github.com/amnezia-vpn/amneziawg-go/v3/conn"
	"github.com/amnezia-vpn/amneziawg-go/v3/device"
	awgtun "github.com/amnezia-vpn/amneziawg-go/v3/tun"
	wgtun "golang.zx2c4.com/wireguard/tun"
	"golang.zx2c4.com/wireguard/tun/netstack"
)

// Userspace WireGuard. The hub does not create a kernel interface: wireguard-go
// runs the tunnel in process and a gVisor netstack provides the TCP dialer. That
// keeps the daemon unprivileged and portable, and it means an egress can be
// added or removed without touching the host network configuration.

const (
	// 1280 is the IPv6 minimum and the safe default. A wg-quick config that omits
	// MTU used to get 1420, which is larger than some paths (Oracle Cloud among
	// them) carry once WireGuard's overhead is added: the handshake and small
	// requests pass, but full TLS records disappear. A config that knows its path
	// can still ask for more.
	defaultWireGuardMTU = 1280
	wireGuardHandshake  = 15 * time.Second
)

// awgTUN adapts the upstream gVisor netstack to the AmneziaWG device. The two
// tun.Device interfaces are identical except for the package-local Event type
// returned by Events; a netstack never produces events, so the adapter reports
// none and the device's event loop waits forever, which is the intended idle
// state.
type awgTUN struct{ wgtun.Device }

func (awgTUN) Events() <-chan awgtun.Event { return nil }

// wireGuardTunnel is one live device created from a stored .conf.
type wireGuardTunnel struct {
	dev  *device.Device
	net  *netstack.Net
	mtu  int
	done sync.Once
}

// wireGuardConf is the subset of a wg-quick configuration the hub needs.
type wireGuardConf struct {
	privateKey string
	addresses  []netip.Addr
	dns        []netip.Addr
	mtu        int
	peers      []wireGuardPeer
	awg        awgParams
}

// awgParams are the AmneziaWG obfuscation fields. A plain WireGuard config
// leaves every field zero, and the device then behaves exactly like upstream
// WireGuard. Values are kept in their config spelling and validated before they
// reach the UAPI, which is stricter than the INI.
type awgParams struct {
	jc, jmin, jmax         int
	s1, s2, s3, s4         int
	h1, h2, h3, h4         string
	i1, i2, i3, i4, i5     string
	headerProtectionKey    string // normalised to hex for the UAPI
	contentPaddingAddition string
	randomTrailers         string // "true"/"false" after normalisation
	disableCookies         string
	rekeyAfterTime         string
	rekeyTimeout           string
	rejectAfterTime        string
	keepaliveTimeout       string
	maxHandshakeAttempts   string
}

func (a awgParams) present() bool {
	return a.jc != 0 || a.jmin != 0 || a.jmax != 0 ||
		a.s1 != 0 || a.s2 != 0 || a.s3 != 0 || a.s4 != 0 ||
		a.h1 != "" || a.h2 != "" || a.h3 != "" || a.h4 != "" ||
		a.i1 != "" || a.i2 != "" || a.i3 != "" || a.i4 != "" || a.i5 != "" ||
		a.headerProtectionKey != "" || a.contentPaddingAddition != "" ||
		a.randomTrailers != "" || a.disableCookies != "" ||
		a.rekeyAfterTime != "" || a.rekeyTimeout != "" || a.rejectAfterTime != "" ||
		a.keepaliveTimeout != "" || a.maxHandshakeAttempts != ""
}

type wireGuardPeer struct {
	publicKey    string
	presharedKey string
	endpoint     string
	allowedIPs   []string
	keepalive    string
}

// parseWireGuardConf reads the common wg-quick keys. It is intentionally
// tolerant of comments and unknown keys, but it rejects a config with no
// private key, no address or no peer: such a config cannot carry traffic.
func parseWireGuardConf(raw string) (wireGuardConf, error) {
	conf := wireGuardConf{mtu: defaultWireGuardMTU}
	section := ""
	var peer wireGuardPeer
	flushPeer := func() {
		if peer.publicKey != "" {
			conf.peers = append(conf.peers, peer)
		}
		peer = wireGuardPeer{}
	}
	for _, line := range strings.Split(raw, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, ";") {
			continue
		}
		if strings.HasPrefix(line, "[") && strings.HasSuffix(line, "]") {
			flushPeer()
			section = strings.ToLower(strings.Trim(line, "[]"))
			continue
		}
		key, value, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		key = strings.ToLower(strings.TrimSpace(key))
		value = strings.TrimSpace(value)
		switch section {
		case "interface":
			switch key {
			case "privatekey":
				conf.privateKey = value
			case "address":
				for _, part := range strings.Split(value, ",") {
					if addr, ok := parseConfAddr(part); ok {
						conf.addresses = append(conf.addresses, addr)
					}
				}
			case "dns":
				for _, part := range strings.Split(value, ",") {
					if addr, ok := parseConfAddr(part); ok {
						conf.dns = append(conf.dns, addr)
					}
				}
			case "mtu":
				if n, err := strconv.Atoi(value); err == nil && n >= 576 && n <= 9000 {
					conf.mtu = n
				}
			case "jc", "jmin", "jmax":
				n, err := parseAWGInt(key, value)
				if err != nil {
					return conf, err
				}
				switch key {
				case "jc":
					conf.awg.jc = n
				case "jmin":
					conf.awg.jmin = n
				case "jmax":
					conf.awg.jmax = n
				}
			case "s1", "s2", "s3", "s4":
				if err := validateUintRange(key, value, 65535); err != nil {
					return conf, err
				}
				n, _ := strconv.Atoi(value)
				switch key {
				case "s1":
					conf.awg.s1 = n
				case "s2":
					conf.awg.s2 = n
				case "s3":
					conf.awg.s3 = n
				case "s4":
					conf.awg.s4 = n
				}
			case "h1", "h2", "h3", "h4":
				if err := validateUintRange(key, value, 1<<32-1); err != nil {
					return conf, err
				}
				switch key {
				case "h1":
					conf.awg.h1 = value
				case "h2":
					conf.awg.h2 = value
				case "h3":
					conf.awg.h3 = value
				case "h4":
					conf.awg.h4 = value
				}
			case "i1", "i2", "i3", "i4", "i5":
				switch key {
				case "i1":
					conf.awg.i1 = value
				case "i2":
					conf.awg.i2 = value
				case "i3":
					conf.awg.i3 = value
				case "i4":
					conf.awg.i4 = value
				case "i5":
					conf.awg.i5 = value
				}
			case "headerprotectionkey":
				hexKey, err := awgHeaderKeyHex(value)
				if err != nil {
					return conf, err
				}
				conf.awg.headerProtectionKey = hexKey
			case "contentpaddingaddition":
				if err := validateUintRange(key, value, 1<<32-1); err != nil {
					return conf, err
				}
				conf.awg.contentPaddingAddition = value
			case "randomtrailers":
				flag, err := parseAWGBool("RandomTrailers", value)
				if err != nil {
					return conf, err
				}
				conf.awg.randomTrailers = flag
			case "disablecookies":
				flag, err := parseAWGBool("DisableCookies", value)
				if err != nil {
					return conf, err
				}
				conf.awg.disableCookies = flag
			case "rekeyaftertime", "rekeytimeout", "rejectaftertime", "keepalivetimeout", "maxhandshakeattempts":
				if err := validateUintRange(key, value, 1<<32-1); err != nil {
					return conf, err
				}
				switch key {
				case "rekeyaftertime":
					conf.awg.rekeyAfterTime = value
				case "rekeytimeout":
					conf.awg.rekeyTimeout = value
				case "rejectaftertime":
					conf.awg.rejectAfterTime = value
				case "keepalivetimeout":
					conf.awg.keepaliveTimeout = value
				case "maxhandshakeattempts":
					conf.awg.maxHandshakeAttempts = value
				}
			}
		case "peer":
			switch key {
			case "publickey":
				peer.publicKey = value
			case "presharedkey":
				peer.presharedKey = value
			case "endpoint":
				peer.endpoint = value
			case "allowedips":
				for _, part := range strings.Split(value, ",") {
					if part = strings.TrimSpace(part); part != "" {
						peer.allowedIPs = append(peer.allowedIPs, part)
					}
				}
			case "persistentkeepalive":
				// AmneziaWG allows a range ("25-35") here; the UAPI accepts it.
				if err := validateUintRange(key, value, 65535); err != nil {
					return conf, err
				}
				peer.keepalive = value
			}
		}
	}
	flushPeer()
	if conf.awg.jc > 128 {
		return conf, fmt.Errorf("AmneziaWG Jc (%d) is larger than the supported maximum of 128", conf.awg.jc)
	}
	if conf.awg.jmin > 0 && conf.awg.jmax > 0 && conf.awg.jmin > conf.awg.jmax {
		return conf, fmt.Errorf("AmneziaWG Jmin (%d) must not exceed Jmax (%d)", conf.awg.jmin, conf.awg.jmax)
	}
	if conf.privateKey == "" {
		return conf, fmt.Errorf("WireGuard config has no PrivateKey")
	}
	if len(conf.addresses) == 0 {
		return conf, fmt.Errorf("WireGuard config has no Address")
	}
	if len(conf.peers) == 0 {
		return conf, fmt.Errorf("WireGuard config has no Peer with a PublicKey")
	}
	return conf, nil
}

// parseAWGInt parses one of the positive integer AmneziaWG keys.
func parseAWGInt(name, raw string) (int, error) {
	n, err := strconv.Atoi(strings.TrimSpace(raw))
	if err != nil || n < 0 || n > 65535 {
		return 0, fmt.Errorf("AmneziaWG %s must be a non-negative integer", name)
	}
	return n, nil
}

// validateUintRange accepts "a" or "a-b" and bounds both ends. The device uses
// uint ranges for H1-H4, the timings and the keepalive, so a malformed value
// belongs in the save response, not in a failed handshake later.
func validateUintRange(name, raw string, max uint64) error {
	value := strings.TrimSpace(raw)
	if value == "" {
		return fmt.Errorf("AmneziaWG %s is empty", name)
	}
	parts := strings.SplitN(value, "-", 2)
	for i, part := range parts {
		n, err := strconv.ParseUint(strings.TrimSpace(part), 10, 64)
		if err != nil || n > max {
			return fmt.Errorf("AmneziaWG %s has an invalid value %q", name, value)
		}
		if i == 1 {
			first, _ := strconv.ParseUint(strings.TrimSpace(parts[0]), 10, 64)
			if first > n {
				return fmt.Errorf("AmneziaWG %s range must be ascending", name)
			}
		}
	}
	return nil
}

// parseAWGBool accepts the spellings used by the Amnezia app and by hand-written
// configs. The UAPI only understands ParseBool, so "on"/"off" must be mapped.
func parseAWGBool(name, raw string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "on", "true", "yes", "1":
		return "true", nil
	case "off", "false", "no", "0":
		return "false", nil
	default:
		return "", fmt.Errorf("AmneziaWG %s must be on or off", name)
	}
}

// awgHeaderKeyHex normalises the header protection key. `awg genkey` and the
// Amnezia app emit a base64 32-byte key; the UAPI wants hex.
func awgHeaderKeyHex(raw string) (string, error) {
	value := strings.TrimSpace(raw)
	if value == "" {
		return "", nil
	}
	if len(value) == 64 {
		if _, err := hex.DecodeString(value); err == nil {
			return strings.ToLower(value), nil
		}
	}
	key, err := base64.StdEncoding.DecodeString(value)
	if err != nil || len(key) != 32 {
		return "", fmt.Errorf("AmneziaWG HeaderProtectionKey must be a 32-byte base64 or 64-character hex key")
	}
	return hex.EncodeToString(key), nil
}

func parseConfAddr(raw string) (netip.Addr, bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return netip.Addr{}, false
	}
	if strings.Contains(raw, "/") {
		prefix, err := netip.ParsePrefix(raw)
		if err != nil {
			return netip.Addr{}, false
		}
		return prefix.Addr(), true
	}
	addr, err := netip.ParseAddr(raw)
	return addr, err == nil
}

// wireGuardHexKey converts the base64 key form used by wg-quick to the hex form
// the device UAPI expects.
func wireGuardHexKey(value string) (string, error) {
	raw, err := base64.StdEncoding.DecodeString(strings.TrimSpace(value))
	if err != nil {
		return "", fmt.Errorf("invalid WireGuard key: %w", err)
	}
	if len(raw) != 32 {
		return "", fmt.Errorf("invalid WireGuard key length %d", len(raw))
	}
	return hex.EncodeToString(raw), nil
}

func newWireGuardTunnel(cfg egressConfig) (*wireGuardTunnel, error) {
	conf, err := parseWireGuardConf(cfg.Config)
	if err != nil {
		return nil, err
	}
	dns := conf.dns
	if len(dns) == 0 {
		dns = []netip.Addr{netip.MustParseAddr("1.1.1.1"), netip.MustParseAddr("8.8.8.8")}
	}
	tun, tnet, err := netstack.CreateNetTUN(conf.addresses, dns, conf.mtu)
	if err != nil {
		return nil, fmt.Errorf("WireGuard netstack: %w", err)
	}
	dev := device.NewDevice(awgTUN{Device: tun}, conn.NewDefaultBind(), device.NewLogger(device.LogLevelError, "wg "+cfg.Name+": "))

	uapi, err := buildWireGuardUAPI(conf)
	if err != nil {
		dev.Close()
		return nil, err
	}
	if err := dev.IpcSet(uapi); err != nil {
		dev.Close()
		return nil, fmt.Errorf("WireGuard config: %w", err)
	}
	if err := dev.Up(); err != nil {
		dev.Close()
		return nil, fmt.Errorf("WireGuard device up: %w", err)
	}
	return &wireGuardTunnel{dev: dev, net: tnet, mtu: conf.mtu}, nil
}

// buildWireGuardUAPI renders the device configuration. AmneziaWG keys must be
// written before the first peer: after `public_key=` the UAPI parser switches to
// peer mode and would reject `jc` as an unknown peer key.
func buildWireGuardUAPI(conf wireGuardConf) (string, error) {
	privateKey, err := wireGuardHexKey(conf.privateKey)
	if err != nil {
		return "", err
	}
	var uapi strings.Builder
	fmt.Fprintf(&uapi, "private_key=%s\n", privateKey)
	uapi.WriteString("listen_port=0\n")
	writeAWGParams(&uapi, conf.awg)
	for _, peer := range conf.peers {
		publicKey, err := wireGuardHexKey(peer.publicKey)
		if err != nil {
			return "", err
		}
		fmt.Fprintf(&uapi, "public_key=%s\n", publicKey)
		if peer.presharedKey != "" {
			preshared, err := wireGuardHexKey(peer.presharedKey)
			if err != nil {
				return "", err
			}
			fmt.Fprintf(&uapi, "preshared_key=%s\n", preshared)
		}
		if peer.endpoint != "" {
			fmt.Fprintf(&uapi, "endpoint=%s\n", peer.endpoint)
		}
		for _, allowed := range peer.allowedIPs {
			fmt.Fprintf(&uapi, "allowed_ip=%s\n", allowed)
		}
		if peer.keepalive != "" {
			fmt.Fprintf(&uapi, "persistent_keepalive_interval=%s\n", peer.keepalive)
		}
	}
	return uapi.String(), nil
}

// writeAWGParams emits only the fields the config actually set. Zero is the
// AmneziaWG default for every numeric field, so omitting them keeps a plain
// WireGuard config byte-for-byte equivalent to the upstream behaviour.
func writeAWGParams(uapi *strings.Builder, awg awgParams) {
	if awg.jc > 0 {
		fmt.Fprintf(uapi, "jc=%d\n", awg.jc)
	}
	if awg.jmin > 0 {
		fmt.Fprintf(uapi, "jmin=%d\n", awg.jmin)
	}
	if awg.jmax > 0 {
		fmt.Fprintf(uapi, "jmax=%d\n", awg.jmax)
	}
	for _, field := range []struct {
		name  string
		value int
	}{
		{"s1", awg.s1}, {"s2", awg.s2}, {"s3", awg.s3}, {"s4", awg.s4},
	} {
		if field.value > 0 {
			fmt.Fprintf(uapi, "%s=%d\n", field.name, field.value)
		}
	}
	for _, field := range []struct {
		name  string
		value string
	}{
		{"h1", awg.h1}, {"h2", awg.h2}, {"h3", awg.h3}, {"h4", awg.h4},
		{"i1", awg.i1}, {"i2", awg.i2}, {"i3", awg.i3}, {"i4", awg.i4}, {"i5", awg.i5},
		{"header_protection_key", awg.headerProtectionKey},
		{"content_padding_addition", awg.contentPaddingAddition},
		{"random_trailers", awg.randomTrailers},
		{"disable_cookies", awg.disableCookies},
		{"rekey_after_time", awg.rekeyAfterTime},
		{"rekey_timeout", awg.rekeyTimeout},
		{"reject_after_time", awg.rejectAfterTime},
		{"keepalive_timeout", awg.keepaliveTimeout},
		{"max_handshake_attempts", awg.maxHandshakeAttempts},
	} {
		if field.value != "" {
			fmt.Fprintf(uapi, "%s=%s\n", field.name, field.value)
		}
	}
}

func (t *wireGuardTunnel) close() {
	if t == nil {
		return
	}
	t.done.Do(func() { t.dev.Close() })
}

// dial opens a TCP connection through the tunnel. addrs are the vetted
// addresses the proxy already resolved; when empty (the health probe path) the
// name is resolved inside the tunnel's own DNS.
func (t *wireGuardTunnel) dial(ctx context.Context, host string, addrs []netip.Addr, port int) (net.Conn, error) {
	if port < 1 || port > 65535 {
		return nil, fmt.Errorf("invalid WireGuard target port %d", port)
	}
	candidates := addrs
	if len(candidates) == 0 {
		ips, err := t.net.LookupHost(host)
		if err != nil {
			return nil, fmt.Errorf("resolve %s inside WireGuard: %w", host, err)
		}
		for _, raw := range ips {
			if addr, err := netip.ParseAddr(raw); err == nil {
				candidates = append(candidates, addr)
			}
		}
	}
	if len(candidates) == 0 {
		return nil, fmt.Errorf("no address for %s", host)
	}
	ctx, cancel := context.WithTimeout(ctx, wireGuardHandshake)
	defer cancel()
	var lastErr error
	for _, addr := range candidates {
		conn, err := t.net.DialContextTCPAddrPort(ctx, netip.AddrPortFrom(addr.Unmap(), uint16(port)))
		if err == nil {
			return conn, nil
		}
		lastErr = err
	}
	if lastErr == nil {
		lastErr = fmt.Errorf("no address for %s", host)
	}
	return nil, lastErr
}

// probeWireGuard verifies the tunnel by opening a TCP connection to the test
// host. The connection is closed immediately; a TLS handshake is unnecessary to
// prove the tunnel and peer are usable.
func (rt *egressRuntime) probeWireGuard(ctx context.Context) (time.Duration, error) {
	start := time.Now()
	tunnel, err := rt.wireGuardTunnel()
	if err != nil {
		return 0, err
	}
	host := strings.TrimSpace(rt.cfg.TestHost)
	if host == "" {
		host = "example.com:443"
	}
	port := 443
	if h, p, err := net.SplitHostPort(host); err == nil {
		host = h
		if parsed, err := strconv.Atoi(p); err == nil {
			port = parsed
		}
	}
	conn, err := tunnel.dial(ctx, host, nil, port)
	if err != nil {
		return 0, err
	}
	defer conn.Close()

	// A bare TCP connect proves only that the peer answers a SYN. A path that
	// drops full-size packets still completes the handshake and then loses every
	// TLS record, which is exactly how a broken tunnel reported "online". A real
	// TLS handshake makes the health verdict mean bytes flow.
	if port == 443 {
		tlsConn := tls.Client(conn, &tls.Config{
			ServerName: host,
			// Reachability, not the origin's trust chain, is under test here.
			InsecureSkipVerify: true, //nolint:gosec // connectivity probe
			MinVersion:         tls.VersionTLS12,
		})
		if err := tlsConn.HandshakeContext(ctx); err != nil {
			return 0, fmt.Errorf("TLS handshake through WireGuard: %w", err)
		}
	}
	return time.Since(start), nil
}

func (rt *egressRuntime) dialWireGuard(ctx context.Context, host string, addrs []netip.Addr, port int) (net.Conn, error) {
	tunnel, err := rt.wireGuardTunnel()
	if err != nil {
		return nil, err
	}
	return tunnel.dial(ctx, host, addrs, port)
}

// wireGuardTunnel lazily creates the device. A failure is not cached: the next
// probe or dial retries, so fixing a bad config and pressing Test works without
// a restart.
func (rt *egressRuntime) wireGuardTunnel() (*wireGuardTunnel, error) {
	rt.wgMu.Lock()
	defer rt.wgMu.Unlock()
	if rt.wg != nil {
		return rt.wg, nil
	}
	tunnel, err := newWireGuardTunnel(rt.cfg)
	if err != nil {
		return nil, err
	}
	rt.wg = tunnel
	return tunnel, nil
}

func (rt *egressRuntime) closeWireGuard() {
	rt.wgMu.Lock()
	tunnel := rt.wg
	rt.wg = nil
	rt.wgMu.Unlock()
	if tunnel != nil {
		tunnel.close()
	}
}

var _ = database.EgressKindWireGuard
