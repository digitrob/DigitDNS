package agent

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"digitdns/internal/core/proxy"
	"digitdns/internal/netresolve"
	"digitdns/internal/netutil"
	"digitdns/internal/safego"
)

const (
	// handshakeTimeout bounds how long a client may take to say what it wants.
	// Without it a half-open connection holds a goroutine and a slot for free.
	handshakeTimeout = 5 * time.Second
	// idleTimeout closes a relay whose two directions have both gone quiet.
	idleTimeout      = 2 * time.Minute
	handshakeBufSize = 16 * 1024
	// maxConcurrentRelays caps the public agent the same way the hub's SNI proxy
	// caps itself. Without a ceiling, a connection flood is a file-descriptor
	// exhaustion primitive against a box an operator does not control.
	maxConcurrentRelays = 2048
	// Target DNS cache. Agents relay to a small set of hosts; resolving each one
	// on every connection was a system-resolver round trip on the setup path.
	dnsCacheTTL = 60 * time.Second
	dnsCacheMax = 1024
	// Malformed-probe penalty box, mirroring the hub's.
	malformedWindow    = time.Minute
	malformedThreshold = 8
	floodCooldown      = time.Minute
	floodMapLimit      = 10000
)

// ErrNoDestination is returned when the opening bytes name no host — not TLS,
// not HTTP, or a truncated hello. Kept distinct from a refusal so the two drop
// reasons can be told apart in the log and in the counters.
var ErrNoDestination = errors.New("agent: no readable destination")

// ErrSelfTarget is returned when a hub-approved hostname resolves to one of
// this agent's own addresses. Relaying it would loop back into the agent.
var ErrSelfTarget = errors.New("agent: target resolves to this agent")

// Config is everything the agent needs to run. In the shipped binary this is
// built from the control-plane sync; on disk it is the cached copy, so a hub
// outage does not stop playback.
type Config struct {
	// Listen is a comma-separated list of bind addresses. The shipped default is
	// :80,:443 so the agent carries both plain HTTP and TLS.
	Listen string `json:"listen"`
	// Country is what this agent exits as. It is reported upstream and used to
	// label the status line; it never changes routing by itself, because the
	// host list is decided by the hub.
	Country string `json:"country"`
	// PublicIPv6 is the agent's globally routable IPv6, reported in the
	// heartbeat so the hub can answer proxied AAAA with it. Empty means the
	// agent has no usable IPv6; the hub then keeps that agent's AAAA sunk.
	PublicIPv6 string `json:"public_ipv6"`
	// PublicIPv4 is the agent's public address when it is not on the interface
	// (NAT). It feeds the self-dial guard so a hostname resolving back to this
	// agent is refused instead of relayed to itself.
	PublicIPv4 string `json:"public_ipv4"`
	// Hosts and Clients are the allowlists. Both are computed upstream from the
	// operator's domain routes; the agent applies them and nothing else.
	Hosts   []string `json:"hosts"`
	Clients []string `json:"clients"`
	// HTTPSPort is the port dialled for a TLS connection; HTTPPort for a plain
	// request. An SNI proxy substitutes the address, not the service, so the
	// port is chosen from the protocol the client spoke.
	HTTPSPort int `json:"https_port"`
	HTTPPort  int `json:"http_port"`
	// AllowPrivate disables the private-address guard. Only for local testing:
	// with it on, a name that resolves to a loopback address is relayed, which
	// is exactly what an SSRF guard exists to prevent.
	AllowPrivate bool `json:"allow_private"`
	// IPv6Enabled is the effective hub policy. When false the agent binds only
	// IPv4 listeners, skips IPv6 detection and reports no IPv6 in its heartbeat.
	// The hub per-agent switch and the global Proxy IPv6 switch both feed this.
	IPv6Enabled bool `json:"ipv6_enabled"`

	// QUICReject answers HTTP/3 attempts on UDP with a Version Negotiation
	// packet, so a client with a cached Alt-Svc/h3 hint falls back to TCP at
	// once. Nil means enabled: an older config or an upgraded agent keeps the
	// guard on without an operator action. A pointer is the explicit opt-out for
	// an agent that really runs HTTP/3 on the same UDP port.
	QUICReject *bool `json:"quic_reject,omitempty"`
}

// QUICRejectEnabled reports whether the agent should bind the UDP fast-fail
// guard. Absent configuration is the recommended, enabled default.
func (c Config) QUICRejectEnabled() bool {
	return c.QUICReject == nil || *c.QUICReject
}

// Server is the agent relay.
type Server struct {
	cfg      Config
	allow    *Allowlist
	clients  *ClientList
	counters *Counters

	listeners []net.Listener
	// listenersMu guards rebinding the relay between IPv4-only and dual-stack
	// when the hub changes the effective IPv6 policy. It also guards the QUIC
	// fast-fail socket, which is rebuilt with the listeners.
	listenersMu sync.Mutex
	ipv6Enabled bool
	// quic is the UDP companion to the HTTPS listener. Clients that learned h3
	// from a cached Alt-Svc or an HTTPS record send QUIC here; the guard answers
	// with a Version Negotiation packet so they retry over TCP immediately.
	quic     *proxy.QUICRejector
	quicConn *net.UDPConn
	// mu guards the two allowlists, which a sync may replace while connections
	// are in flight.
	mu      sync.RWMutex
	active  atomic.Int64
	total   atomic.Uint64
	refused atomic.Uint64
	nohost  atomic.Uint64
	// Refusal reasons. The card shows only the actionable ones: dial failures,
	// slot exhaustion, and (for an explicit client list) a host the hub did not
	// approve. Client-not-allowed, penalty-box, bare-IP and self-dial drops are
	// scanner or guard noise and stay in the diagnostics.
	refusedHost   atomic.Uint64
	refusedDial   atomic.Uint64
	refusedSlots  atomic.Uint64
	refusedClient atomic.Uint64
	refusedSource atomic.Uint64
	refusedSelf   atomic.Uint64
	// refusedIP counts requests whose destination was an IP literal. They can
	// never be relayed, and scanners produce a lot of them; keeping them apart
	// from the host allowlist makes the summary honest.
	refusedIP atomic.Uint64
	// selfIPs are this agent's own addresses. A hub-approved hostname that
	// resolves here must be refused, or the agent relays to itself and inflates
	// active/total with a loop.
	selfIPs  []net.IP
	refusals *refusalLog
	// slots bounds concurrent relays.
	slots chan struct{}
	// dnsMu guards the target-host cache. It is deliberately small and bounded:
	// a public agent may be asked to relay any name in its allowlist.
	dnsMu    sync.Mutex
	dnsCache map[string]dnsCacheEntry
	// resolver races every nameserver for a target lookup. The agent used to
	// call net.DefaultResolver, so a silent first nameserver could stall the
	// lookup past its five-second budget and drop the relay.
	resolver *netresolve.Resolver
	// guardMu guards the per-source malformed-probe penalty box.
	guardMu        sync.Mutex
	guard          map[string]*sourcePenalty
	guardLastSweep time.Time
}

type dnsCacheEntry struct {
	ips     []net.IP
	expires time.Time
}

type sourcePenalty struct {
	malformed    int
	windowStart  time.Time
	blockedUntil time.Time
}

// NewServer builds a relay from a config.
func NewServer(cfg Config) *Server {
	if cfg.HTTPSPort == 0 {
		cfg.HTTPSPort = 443
	}
	if cfg.HTTPPort == 0 {
		cfg.HTTPPort = 80
	}
	return &Server{
		cfg:      cfg,
		allow:    NewAllowlist(cfg.Hosts),
		clients:  NewClientList(cfg.Clients),
		counters: NewCounters(),
		refusals: newRefusalLog(time.Minute, time.Now),
		slots:    make(chan struct{}, maxConcurrentRelays),
		dnsCache: make(map[string]dnsCacheEntry),
		resolver: netresolve.NewSystem(),
		guard:    make(map[string]*sourcePenalty),
		selfIPs:  detectSelfIPs(cfg),
	}
}

// Counters exposes the per-host byte counts for the status line and heartbeat.
func (s *Server) Counters() *Counters { return s.counters }

// Allowlist exposes the matcher so a status command can report its size.
func (s *Server) Allowlist() *Allowlist { return s.allow }

// ClientList exposes the client matcher.
func (s *Server) ClientList() *ClientList { return s.clients }

// Stats returns the connection counters.
func (s *Server) Stats() (active, total, refused, nohost int64) {
	return s.active.Load(), int64(s.total.Load()), int64(s.refused.Load()), int64(s.nohost.Load())
}

// ActionableRefused is the refusal count the hub card shows. Dial failures and
// slot exhaustion are always actionable; a host outside the catalogue is only
// actionable when the client list is explicit. Scanner-only reasons (client not
// allowed, penalty box, bare IP, self-dial) are excluded.
func (s *Server) ActionableRefused() int64 {
	n := s.refusedDial.Load() + s.refusedSlots.Load()
	if !s.clients.IsAny() {
		n += s.refusedHost.Load()
	}
	return int64(n)
}

// KnownUnreadable counts no-destination connections only when the client list is
// explicit. With "any", a scanner and a real client are indistinguishable.
func (s *Server) KnownUnreadable() int64 {
	if s.clients.IsAny() {
		return 0
	}
	return int64(s.nohost.Load())
}

// RefusedSelf reports self-dial guard hits; it is diagnostic and not part of the
// hub card's Refused figure.
func (s *Server) RefusedSelf() int64 { return int64(s.refusedSelf.Load()) }

// RefusedIP returns the number of requests whose destination was a bare IP.
func (s *Server) RefusedIP() int64 { return int64(s.refusedIP.Load()) }

// Start binds the listen addresses and serves until Close.
func (s *Server) Start() error {
	if servers := s.resolver.Servers(); len(servers) > 0 {
		log.Printf("[agent] target resolution races %d nameserver(s): %s",
			len(servers), strings.Join(servers, ", "))
	} else {
		log.Printf("[agent] target resolution uses the system resolver")
	}
	s.listenersMu.Lock()
	defer s.listenersMu.Unlock()
	return s.bindListenersLocked(s.cfg.IPv6Enabled)
}

// SetIPv6Enabled applies the hub's effective IPv6 policy live. With it off the
// listeners are rebuilt from IPv4 addresses only, so the agent stops accepting
// IPv6 connections instead of merely hiding the address from DNS.
func (s *Server) SetIPv6Enabled(enabled bool) error {
	s.listenersMu.Lock()
	defer s.listenersMu.Unlock()
	if s.ipv6Enabled == enabled && len(s.listeners) > 0 {
		return nil
	}
	_ = s.closeListenersLocked()
	if err := s.bindListenersLocked(enabled); err != nil {
		return err
	}
	s.cfg.IPv6Enabled = enabled
	return nil
}

func (s *Server) bindListenersLocked(enabled bool) error {
	addrs := listenAddresses(s.cfg.Listen, enabled)
	if len(addrs) == 0 {
		return fmt.Errorf("agent: no listen address configured for IPv4-only mode")
	}
	network := "tcp"
	if !enabled {
		// A plain "tcp" bind of 0.0.0.0 can still use an IPv6 socket on some
		// platforms; tcp4 is what actually guarantees no IPv6 listener.
		network = "tcp4"
	}
	for _, addr := range addrs {
		ln, err := net.Listen(network, addr)
		if err != nil {
			_ = s.closeListenersLocked()
			return fmt.Errorf("agent: listen %s: %w", addr, err)
		}
		s.listeners = append(s.listeners, ln)
		go s.acceptLoop(ln)
	}
	s.startQUICLocked(enabled)
	s.ipv6Enabled = enabled
	return nil
}

// listenAddresses converts the configured bind list for the effective policy.
// In IPv4-only mode a wildcard (":80" or "[::]:80") becomes "0.0.0.0:80"; an
// explicit IPv6 literal is dropped because it cannot be bound as IPv4. In
// dual-stack mode the operator's list is used unchanged.
func listenAddresses(listen string, ipv6Enabled bool) []string {
	var out []string
	for _, raw := range strings.Split(listen, ",") {
		addr := strings.TrimSpace(raw)
		if addr == "" {
			continue
		}
		if ipv6Enabled {
			out = append(out, addr)
			continue
		}
		host, port, err := net.SplitHostPort(addr)
		if err != nil {
			continue
		}
		switch {
		case host == "" || host == "::" || host == "0.0.0.0":
			out = append(out, net.JoinHostPort("0.0.0.0", port))
		case strings.Contains(host, ":"):
			// Explicit IPv6 listener; no IPv4 equivalent.
			continue
		default:
			out = append(out, addr)
		}
	}
	return out
}

// Close stops every listener. Connections in flight finish on their own idle
// timeout rather than being cut, so a restart does not truncate a stream
// mid-play.
func (s *Server) Close() error {
	s.listenersMu.Lock()
	defer s.listenersMu.Unlock()
	return s.closeListenersLocked()
}

func (s *Server) closeListenersLocked() error {
	s.stopQUICLocked()
	var first error
	for _, ln := range s.listeners {
		if err := ln.Close(); err != nil && first == nil {
			first = err
		}
	}
	s.listeners = nil
	return first
}

// startQUICLocked binds the UDP fast-fail guard next to the TLS listener. A
// bind failure is a warning, never fatal: the TCP relay still works, and a
// client with no cached h3 hint is unaffected. The address is taken from the
// listen list so a test agent on an ephemeral port can bind its own guard and a
// production agent on :443 gets :443.
func (s *Server) startQUICLocked(ipv6 bool) {
	if !s.cfg.QUICRejectEnabled() {
		return
	}
	host, port, ok := quicListenAddress(s.cfg.Listen, ipv6)
	if !ok {
		return
	}
	var (
		conn *net.UDPConn
		err  error
	)
	if ipv6 {
		conn, err = proxy.ListenQUICRejector(host, port)
	} else {
		conn, err = proxy.ListenQUICRejector4(host, port)
	}
	if err != nil {
		log.Printf("[agent] Warning: QUIC fast-fail guard could not bind UDP %d: %v (QUIC clients will wait for their own timeout)", port, err)
		return
	}
	s.quicConn = conn
	s.quic = proxy.NewQUICRejector(conn)
	log.Printf("[agent] QUIC fast-fail guard listening on UDP %s", conn.LocalAddr())
	go s.quic.Run(context.Background())
}

func (s *Server) stopQUICLocked() {
	if s.quicConn != nil {
		_ = s.quicConn.Close()
		s.quicConn = nil
	}
	s.quic = nil
}

// QUICStats reports the fast-fail guard counters. They are zero when the guard
// is disabled or its bind failed.
func (s *Server) QUICStats() (rejected, ignored, limited uint64) {
	s.listenersMu.Lock()
	defer s.listenersMu.Unlock()
	if s.quic == nil {
		return 0, 0, 0
	}
	return s.quic.Stats()
}

// quicListenAddress picks the local port the guard should share with the TLS
// relay. Port 443 is the browser default and wins when present; otherwise the
// first configured listener is used, which keeps custom and test agents working.
func quicListenAddress(listen string, ipv6 bool) (host string, port int, ok bool) {
	addrs := listenAddresses(listen, ipv6)
	if len(addrs) == 0 {
		return "", 0, false
	}
	chosen := addrs[0]
	custom := ""
	for _, addr := range addrs {
		_, p, err := net.SplitHostPort(addr)
		if err != nil {
			continue
		}
		if p == "443" {
			chosen = addr
			break
		}
		// No 443 in the list: a custom TLS port is a better guess than the
		// plain-HTTP listener, which is almost always 80.
		if custom == "" && p != "80" {
			custom = addr
		}
	}
	if custom != "" {
		if _, p, err := net.SplitHostPort(chosen); err != nil || p == "80" {
			chosen = custom
		}
	}
	h, p, err := net.SplitHostPort(chosen)
	if err != nil {
		return "", 0, false
	}
	n, err := strconv.Atoi(p)
	if err != nil || n < 0 || n > 65535 {
		return "", 0, false
	}
	return h, n, true
}

// refusalLog throttles the refusal lines that a public agent attracts. A
// scanner or a bare-IP probe can produce thousands of identical lines a minute;
// the first one is useful, the next thousand are not. Keyed by source+reason
// (and host where relevant), it emits one line per minute and reports how many
// were folded into it.
type refusalLog struct {
	mu       sync.Mutex
	entries  map[string]*refusalEntry
	interval time.Duration
	maxKeys  int
	now      func() time.Time
}

type refusalEntry struct {
	last       time.Time
	suppressed int
}

func newRefusalLog(interval time.Duration, now func() time.Time) *refusalLog {
	if interval <= 0 {
		interval = time.Minute
	}
	if now == nil {
		now = time.Now
	}
	return &refusalLog{
		entries:  map[string]*refusalEntry{},
		interval: interval,
		maxKeys:  2048,
		now:      now,
	}
}

// allow reports whether this key should be logged now, and how many identical
// lines were suppressed since the previous one.
func (r *refusalLog) allow(key string) (bool, int) {
	now := r.now()
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.entries) >= r.maxKeys {
		cutoff := now.Add(-10 * r.interval)
		for k, e := range r.entries {
			if e.last.Before(cutoff) {
				delete(r.entries, k)
			}
		}
		if len(r.entries) >= r.maxKeys {
			r.entries = map[string]*refusalEntry{}
		}
	}
	e := r.entries[key]
	if e == nil {
		r.entries[key] = &refusalEntry{last: now}
		return true, 0
	}
	if now.Sub(e.last) >= r.interval {
		suppressed := e.suppressed
		e.last = now
		e.suppressed = 0
		return true, suppressed
	}
	e.suppressed++
	return false, 0
}

func (s *Server) logRefusal(key, format string, args ...any) {
	ok, suppressed := s.refusals.allow(key)
	if !ok {
		return
	}
	if suppressed > 0 {
		args = append(args, suppressed)
		log.Printf(format+" (%d similar events suppressed)", args...)
		return
	}
	log.Printf(format, args...)
}

func (s *Server) sourceBlocked(ip string, now time.Time) bool {
	s.guardMu.Lock()
	defer s.guardMu.Unlock()
	g := s.guard[ip]
	if g == nil {
		return false
	}
	if now.Before(g.blockedUntil) {
		return true
	}
	if !g.blockedUntil.IsZero() {
		g.blockedUntil = time.Time{}
		g.malformed = 0
		g.windowStart = now
	}
	return false
}

func (s *Server) noteMalformed(ip string, now time.Time) {
	s.guardMu.Lock()
	defer s.guardMu.Unlock()
	if s.guard == nil {
		s.guard = make(map[string]*sourcePenalty)
	}
	g := s.guard[ip]
	if g == nil {
		g = &sourcePenalty{windowStart: now}
		s.guard[ip] = g
	}
	if now.Sub(g.windowStart) > malformedWindow {
		g.malformed = 0
		g.windowStart = now
	}
	g.malformed++
	if g.malformed >= malformedThreshold {
		g.blockedUntil = now.Add(floodCooldown)
		g.malformed = 0
		log.Printf("[agent] blocking %s for %s after repeated malformed handshakes", ip, floodCooldown)
	}
	if now.Sub(s.guardLastSweep) < malformedWindow {
		return
	}
	s.guardLastSweep = now
	for key, entry := range s.guard {
		if now.Sub(entry.windowStart) > 2*malformedWindow && now.After(entry.blockedUntil) {
			delete(s.guard, key)
		}
	}
	for key := range s.guard {
		if len(s.guard) <= floodMapLimit {
			break
		}
		delete(s.guard, key)
	}
}

// handshakeBufPool reuses the 16 KiB opening-message buffer. A public agent
// sees a steady stream of new connections, and allocating that per connection
// was pure GC pressure on the relay itself.
var handshakeBufPool = sync.Pool{
	New: func() any {
		b := make([]byte, handshakeBufSize)
		return &b
	},
}

// relayBufPool reuses 64 KiB copy buffers. The agent has to read through
// userspace to count per-host bytes, so a larger buffer halves the syscall count
// compared with io.Copy's 32 KiB default on a busy public relay.
var relayBufPool = sync.Pool{
	New: func() any {
		b := make([]byte, 64*1024)
		return &b
	},
}

func (s *Server) acceptLoop(ln net.Listener) {
	for {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		go s.handle(conn)
	}
}

func (s *Server) handle(clientConn net.Conn) {
	defer clientConn.Close()
	defer safego.Recover("agent.handle")
	netutil.TuneTCP(clientConn)

	remoteIP, _, _ := net.SplitHostPort(clientConn.RemoteAddr().String())
	ip := net.ParseIP(remoteIP)

	if s.sourceBlocked(remoteIP, time.Now()) {
		s.refused.Add(1)
		s.refusedSource.Add(1)
		return
	}

	// The client check comes first, before a byte is read or a slot is taken: a
	// stranger who found the address costs one ParseIP and a close.
	if !s.clientList().Allows(ip) {
		s.refused.Add(1)
		s.refusedClient.Add(1)
		s.logRefusal("client|"+remoteIP, "[agent] refused %s: client not in the allowlist", remoteIP)
		return
	}

	// Bound the public relay before paying for a handshake read.
	select {
	case s.slots <- struct{}{}:
		defer func() { <-s.slots }()
	default:
		s.refused.Add(1)
		s.refusedSlots.Add(1)
		return
	}

	bufPtr := handshakeBufPool.Get().(*[]byte)
	defer handshakeBufPool.Put(bufPtr)
	buf := *bufPtr
	n, err := readHandshake(clientConn, buf)
	if err != nil || n == 0 {
		s.noteMalformed(remoteIP, time.Now())
		s.logRefusal("handshake|"+remoteIP, "[agent] %s: no handshake (%d bytes, %v)", remoteIP, n, err)
		return
	}

	host, isTLS, err := destination(buf[:n])
	if err != nil {
		s.nohost.Add(1)
		s.noteMalformed(remoteIP, time.Now())
		s.logRefusal("nohost|"+remoteIP, "[agent] %s: no readable destination in %d bytes (%v)", remoteIP, n, err)
		return
	}

	// A bare IP is not a relayable destination: the agent has no hostname to
	// forward to. Scanners hit the public address this way constantly, so count
	// it separately and keep it out of the per-host refusal log.
	if net.ParseIP(strings.Trim(host, "[]")) != nil {
		s.refusedIP.Add(1)
		s.refused.Add(1)
		s.logRefusal("ip|"+remoteIP, "[agent] refused bare IP %s from %s: no destination name", host, remoteIP)
		return
	}

	// The allowlist is the security boundary. Everything the hub did not approve
	// is dropped here, so a stolen agent address buys nothing but refused
	// connections.
	if !s.hostList().Allows(host) {
		s.refused.Add(1)
		s.refusedHost.Add(1)
		s.logRefusal("host|"+remoteIP+"|"+host, "[agent] refused %s from %s: not an approved host", host, remoteIP)
		return
	}

	targetConn, err := s.dial(host, isTLS)
	if err != nil {
		s.refused.Add(1)
		if errors.Is(err, ErrSelfTarget) {
			s.refusedSelf.Add(1)
		} else {
			s.refusedDial.Add(1)
		}
		s.logRefusal("dial|"+remoteIP+"|"+host, "[agent] refused %s from %s: %v", host, remoteIP, err)
		return
	}
	defer targetConn.Close()

	s.active.Add(1)
	s.total.Add(1)
	defer s.active.Add(-1)

	if _, err := targetConn.Write(buf[:n]); err != nil {
		return
	}
	s.counters.addOut(host, uint64(n))

	// Count as bytes move rather than when the relay ends: a 90-minute stream
	// would otherwise report zero for 90 minutes, which is precisely the window
	// in which an operator wants to see the number move.
	var connIn, connOut atomic.Uint64
	up := &countingReader{r: clientConn, add: func(n uint64) {
		connIn.Add(n)
		s.counters.addIn(host, n)
	}}
	down := &countingReader{r: targetConn, add: func(n uint64) {
		connOut.Add(n)
		s.counters.addOut(host, n)
	}}

	started := time.Now()
	done := make(chan struct{}, 2)
	go func() {
		defer func() { done <- struct{}{} }()
		defer safego.Recover("agent.relay.send")
		buf := relayBufPool.Get().(*[]byte)
		defer relayBufPool.Put(buf)
		_, _ = io.CopyBuffer(targetConn, up, *buf)
	}()
	go func() {
		defer func() { done <- struct{}{} }()
		defer safego.Recover("agent.relay.recv")
		buf := relayBufPool.Get().(*[]byte)
		defer relayBufPool.Put(buf)
		_, _ = io.CopyBuffer(clientConn, down, *buf)
	}()

	select {
	case <-done:
	case <-time.After(idleTimeout):
	}
	_ = clientConn.Close()
	_ = targetConn.Close()
	<-done

	// One line per relayed connection. This is the only place the per-host split
	// is visible on the box itself, so it carries the numbers rather than making
	// an operator wait for the next heartbeat.
	log.Printf("[agent] %s from %s · %s · up %d B · down %d B",
		host, remoteIP, time.Since(started).Round(time.Millisecond), connIn.Load(), connOut.Load())
}

// detectSelfIPs collects the addresses this agent must never dial: configured
// public addresses plus every interface address. On a public VPS the interface
// address is the public address; the config fields cover NAT.
func detectSelfIPs(cfg Config) []net.IP {
	seen := make(map[string]struct{})
	var out []net.IP
	add := func(ip net.IP) {
		if ip == nil {
			return
		}
		key := ip.String()
		if _, ok := seen[key]; ok {
			return
		}
		seen[key] = struct{}{}
		out = append(out, ip)
	}
	if ip := net.ParseIP(strings.TrimSpace(cfg.PublicIPv4)); ip != nil {
		add(ip)
	}
	if ip := net.ParseIP(strings.TrimSpace(cfg.PublicIPv6)); ip != nil {
		add(ip)
	}
	if addrs, err := net.InterfaceAddrs(); err == nil {
		for _, addr := range addrs {
			switch n := addr.(type) {
			case *net.IPNet:
				add(n.IP)
			case *net.IPAddr:
				add(n.IP)
			}
		}
	}
	return out
}

func (s *Server) isSelf(ip net.IP) bool {
	for _, self := range s.selfIPs {
		if self.Equal(ip) {
			return true
		}
	}
	return false
}

// dial connects to host on the configured port, refusing private destinations
// unless the operator turned the guard off. The name is resolved here rather
// than handed to the dialer, so a name that points at a private address (DNS
// rebinding, or simply an internal hostname in the list) cannot turn the agent
// into an SSRF pivot.
func (s *Server) dial(host string, isTLS bool) (net.Conn, error) {
	port := s.cfg.HTTPPort
	if isTLS {
		port = s.cfg.HTTPSPort
	}

	if s.cfg.AllowPrivate {
		conn, err := (&net.Dialer{Timeout: 10 * time.Second, Control: netutil.DialControl}).Dial("tcp", net.JoinHostPort(host, fmt.Sprint(port)))
		if err == nil {
			netutil.TuneTCP(conn)
		}
		return conn, err
	}

	addrs, err := s.resolveHost(host)
	if err != nil {
		return nil, err
	}
	for _, ip := range addrs {
		if s.isSelf(ip) {
			return nil, fmt.Errorf("%w: %s", ErrSelfTarget, host)
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	return dialVetted(ctx, addrs, port)
}

// resolveHost resolves a target name through the small cache. Every result is
// checked for private addresses before it is used or cached.
func (s *Server) resolveHost(host string) ([]net.IP, error) {
	if ips, ok := s.cachedIPs(host); ok {
		return ips, nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	addrs, err := s.resolver.LookupNetIP(ctx, host)
	if err != nil {
		return nil, fmt.Errorf("resolve %s: %w", host, err)
	}
	out := make([]net.IP, 0, len(addrs))
	for _, addr := range addrs {
		ip := net.IP(addr.Unmap().AsSlice())
		if isPrivate(ip) {
			return nil, fmt.Errorf("%s resolves to a private address", host)
		}
		if s.isSelf(ip) {
			return nil, fmt.Errorf("%w: %s", ErrSelfTarget, host)
		}
		out = append(out, ip)
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("resolve %s: no addresses", host)
	}
	s.storeIPs(host, out)
	return out, nil
}

func (s *Server) cachedIPs(host string) ([]net.IP, bool) {
	s.dnsMu.Lock()
	defer s.dnsMu.Unlock()
	entry, ok := s.dnsCache[host]
	if !ok {
		return nil, false
	}
	if time.Now().After(entry.expires) {
		delete(s.dnsCache, host)
		return nil, false
	}
	out := make([]net.IP, len(entry.ips))
	for i, ip := range entry.ips {
		out[i] = append(net.IP(nil), ip...)
	}
	return out, true
}

func (s *Server) storeIPs(host string, ips []net.IP) {
	s.dnsMu.Lock()
	defer s.dnsMu.Unlock()
	if len(s.dnsCache) >= dnsCacheMax {
		now := time.Now()
		for key, entry := range s.dnsCache {
			if now.After(entry.expires) {
				delete(s.dnsCache, key)
			}
		}
		for key := range s.dnsCache {
			if len(s.dnsCache) < dnsCacheMax {
				break
			}
			delete(s.dnsCache, key)
		}
	}
	copied := make([]net.IP, len(ips))
	for i, ip := range ips {
		copied[i] = append(net.IP(nil), ip...)
	}
	s.dnsCache[host] = dnsCacheEntry{ips: copied, expires: time.Now().Add(dnsCacheTTL)}
}

// dialVetted races the vetted addresses with a short stagger. Trying them
// strictly in resolver order meant an unreachable first address could hold the
// client for the full 10-second dial timeout before the second was even tried.
func dialVetted(ctx context.Context, addrs []net.IP, port int) (net.Conn, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	type result struct {
		conn net.Conn
		err  error
	}
	ch := make(chan result, len(addrs))
	for i, ip := range addrs {
		go func(index int, addr net.IP) {
			if index > 0 {
				select {
				case <-time.After(time.Duration(index) * 200 * time.Millisecond):
				case <-ctx.Done():
					return
				}
			}
			dialer := &net.Dialer{Timeout: 3 * time.Second, Control: netutil.DialControl}
			conn, err := dialer.DialContext(ctx, "tcp", net.JoinHostPort(addr.String(), fmt.Sprint(port)))
			if err != nil {
				select {
				case ch <- result{err: err}:
				case <-ctx.Done():
				}
				return
			}
			netutil.TuneTCP(conn)
			select {
			case ch <- result{conn: conn}:
			case <-ctx.Done():
				_ = conn.Close()
			}
		}(i, ip)
	}

	var firstErr error
	for range addrs {
		select {
		case res := <-ch:
			if res.err == nil {
				cancel()
				return res.conn, nil
			}
			if firstErr == nil {
				firstErr = res.err
			}
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	if firstErr == nil {
		firstErr = errors.New("no addresses")
	}
	return nil, firstErr
}

func isPrivate(ip net.IP) bool {
	return ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() ||
		ip.IsLinkLocalMulticast() || ip.IsUnspecified()
}

// destination extracts the host from the opening bytes and reports whether they
// were a TLS ClientHello, which decides how the bytes are forwarded on.
func destination(head []byte) (host string, isTLS bool, err error) {
	if len(head) > 0 && head[0] == 0x16 {
		host, err = proxy.ExtractSNI(head)
		return strings.TrimSpace(host), true, err
	}
	host, err = proxy.ExtractHTTPHost(head)
	return strings.TrimSpace(host), false, err
}

func readHandshake(conn net.Conn, buf []byte) (int, error) {
	_ = conn.SetReadDeadline(time.Now().Add(handshakeTimeout))
	defer func() { _ = conn.SetReadDeadline(time.Time{}) }()

	total := 0
	for total < len(buf) {
		n, err := conn.Read(buf[total:])
		total += n
		if total > 0 && complete(buf[:total]) {
			return total, nil
		}
		if err != nil {
			if total > 0 {
				return total, nil
			}
			return 0, err
		}
	}
	return total, nil
}

// complete reports whether the buffered bytes already contain a whole
// ClientHello or request head. Without it, readHandshake would block until the
// buffer filled, which for a short request never happens.
func complete(b []byte) bool {
	if len(b) == 0 {
		return false
	}
	if b[0] == 0x16 {
		// TLS record: 5-byte header carrying the payload length.
		if len(b) < 5 {
			return false
		}
		need := 5 + int(b[3])<<8 + int(b[4])
		return len(b) >= need
	}
	return strings.Contains(string(b), "\r\n\r\n")
}

type countingReader struct {
	r   io.Reader
	add func(uint64)
}

func (c *countingReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	if n > 0 {
		c.add(uint64(n))
	}
	return n, err
}

// UpdateAllowlists swaps the host and client allowlists in place. A resync must
// not drop connections that are already streaming, so the server keeps running
// and only the matchers are replaced. The fields are guarded because a resync
// happens on the hub's schedule, not between connections.
func (s *Server) UpdateAllowlists(hosts, clients []string) {
	allow := NewAllowlist(hosts)
	clientList := NewClientList(clients)

	s.mu.Lock()
	s.allow = allow
	s.clients = clientList
	s.mu.Unlock()
}

func (s *Server) hostList() *Allowlist {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.allow
}

func (s *Server) clientList() *ClientList {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.clients
}
