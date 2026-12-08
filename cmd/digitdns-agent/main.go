// Command digitdns-agent is the geo agent: a relay that runs on a public IP in
// the country it serves.
//
// It is deliberately not a second DigitDNS. It has no panel, no database and no
// DNS server; it receives a host and client allowlist from the hub, applies it,
// and reports what it carried. Keeping it this small is what makes it safe to
// leave running unattended in a foreign datacentre.
package main

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"math/rand/v2"
	"net"
	"net/http"
	"net/url"

	"golang.org/x/net/http2"
	"os"
	"os/signal"
	"sort"
	"strings"
	"syscall"
	"time"

	"digitdns/internal/agent"
	"digitdns/internal/netutil"
	"digitdns/internal/version"
)

func main() {
	var (
		configPath   = flag.String("config", "", "path to a JSON config file (cached hub config)")
		listen       = flag.String("listen", "", "comma-separated listen addresses, e.g. :80,:443 (default from config, else :80,:443)")
		country      = flag.String("country", "", "country this agent exits as, e.g. DE")
		publicIPv6   = flag.String("public-ipv6", "", "globally routable IPv6 this agent publishes for proxied AAAA (auto-detected when empty)")
		publicIPv4   = flag.String("public-ip", "", "public IPv4 this agent uses for its self-dial guard (interface addresses are always checked)")
		hosts        = flag.String("hosts", "", "comma-separated host allowlist (overrides config)")
		clients      = flag.String("clients", "", "comma-separated client IP/CIDR allowlist (overrides config)")
		httpsPort    = flag.Int("port", 0, "TLS port dialled on the far side (default 443)")
		httpPort     = flag.Int("http-port", 0, "plain HTTP port dialled on the far side (default 80)")
		allowPrivate = flag.Bool("allow-private", false, "relay to private addresses too - TESTING ONLY")
		quicReject   = flag.Bool("quic-reject", true, "answer HTTP/3/QUIC attempts on UDP with a fast-fail Version Negotiation so clients retry over TCP")
		writeDefault = flag.String("write-config", "", "write the effective config to this path and exit")
		hubURL       = flag.String("hub", "", "control plane base URL, e.g. https://hub.example:8080")
		token        = flag.String("token", "", "one-time enrolment token (first run only)")
		key          = flag.String("key", "", "agent key from the panel (id:secret); skips enrolment")
		statePath    = flag.String("state", "agent-state.json", "where the issued key and last catalogue are cached")
		showVersion  = flag.Bool("version", false, "print the version and exit")
	)
	flag.Parse()

	if *showVersion {
		fmt.Printf("digitdns-agent %s\n", version.Display())
		return
	}

	hubURLs, err := parseHubURLs(*hubURL)
	if err != nil {
		log.Fatalf("[agent] %v", err)
	}

	cfg, err := loadConfig(*configPath)
	if err != nil {
		log.Fatalf("[agent] %v", err)
	}
	if cfg.QUICReject == nil {
		enabled := true
		cfg.QUICReject = &enabled
	}
	if flagWasSet("quic-reject") {
		cfg.QUICReject = quicReject
	}

	if *listen != "" {
		cfg.Listen = *listen
	}
	if cfg.Listen == "" {
		cfg.Listen = ":80,:443"
	}
	if *country != "" {
		cfg.Country = *country
	}
	if *publicIPv6 != "" {
		cfg.PublicIPv6 = strings.TrimSpace(*publicIPv6)
	}
	if *publicIPv4 != "" {
		cfg.PublicIPv4 = strings.TrimSpace(*publicIPv4)
	}
	if cfg.PublicIPv4 != "" {
		if ip := net.ParseIP(cfg.PublicIPv4); ip == nil || ip.To4() == nil {
			log.Fatalf("[agent] -public-ip %q is not an IPv4 address", cfg.PublicIPv4)
		}
	}
	if cfg.PublicIPv6 != "" {
		ip, ok := netutil.ParsePublicIPv6(cfg.PublicIPv6)
		if !ok {
			log.Fatalf("[agent] -public-ipv6 %q is not a globally routable IPv6 address", cfg.PublicIPv6)
		}
		cfg.PublicIPv6 = ip.String()
	}
	if *hosts != "" {
		cfg.Hosts = splitList(*hosts)
	}
	if *clients != "" {
		cfg.Clients = splitList(*clients)
	}
	if *httpsPort != 0 {
		cfg.HTTPSPort = *httpsPort
	}
	if *httpPort != 0 {
		cfg.HTTPPort = *httpPort
	}
	if *allowPrivate {
		cfg.AllowPrivate = true
	}
	if cfg.HTTPSPort == 0 {
		cfg.HTTPSPort = 443
	}
	if cfg.HTTPPort == 0 {
		cfg.HTTPPort = 80
	}

	if *writeDefault != "" {
		if err := writeConfig(*writeDefault, cfg); err != nil {
			log.Fatalf("[agent] %v", err)
		}
		return
	}

	// Identity first: a cached key lets a restart serve without the enrolment
	// token, which is spent after the first run.
	state, err := agent.LoadState(*statePath)
	if err != nil {
		log.Fatalf("[agent] %v", err)
	}
	// The cached hub policy is the fallback while the hub is unreachable. A
	// zero value from an old state file means IPv4-only, which is the safe
	// default for an upgraded agent.
	if state.AgentID != "" {
		cfg.IPv6Enabled = state.IPv6Enabled
	}
	if *key != "" {
		id, secret, ok := strings.Cut(strings.TrimSpace(*key), ":")
		if !ok || id == "" || secret == "" {
			log.Fatalf("[agent] -key must be the id:secret value shown when the agent was added")
		}
		state.AgentID = id
		state.Key = strings.TrimSpace(*key)
	}

	// One key can be registered on several hubs. Each hub keeps its own cached
	// catalogue; the agent applies their union so clients from any hub can use
	// the same relay instance.
	if len(hubURLs) > 1 && state.Key == "" {
		log.Fatalf("[agent] multiple -hub URLs require -key (or a cached key): enrolment mints a key on only one hub")
	}
	state.MigrateLegacyHub(firstHubURL(hubURLs))
	hubs := make([]*agent.Hub, 0, len(hubURLs))
	for _, u := range hubURLs {
		hubs = append(hubs, agent.NewHub(u))
	}

	switch {
	case len(hubs) == 1 && state.Key == "" && *token != "":
		enr, err := hubs[0].Enrol(*token, version.Display())
		if err != nil {
			log.Fatalf("[agent] enrolment failed: %v", err)
		}
		state.AgentID = enr.AgentID
		state.Key = enr.Key
		state.Country = enr.Country
		if cfg.Country == "" {
			cfg.Country = enr.Country
		}
		log.Printf("[agent] enrolled as %s (%s)", enr.AgentID, enr.Country)
	case len(hubs) > 0 && state.Key == "":
		log.Fatalf("[agent] no key cached and no -token given: enrol once with -hub and -token")
	}

	if len(hubs) > 0 && state.Key != "" {
		for i, hub := range hubs {
			u := hubURLs[i]
			hs := state.Hubs[u]
			// An ETag with no cached catalogue (an old or hand-edited state file)
			// would make the hub answer 304 and leave the agent with an empty
			// allowlist. Force one full fetch in that case.
			if hs.CatalogueETag != "" && len(hs.Hosts) == 0 && len(hs.Clients) == 0 {
				hs.CatalogueETag = ""
			}
			cat, etag, notModified, err := hub.FetchConditional(context.Background(), state.Key, hs.CatalogueETag, 0)
			switch {
			case err != nil:
				// One hub being down must not stop playback for the others.
				log.Printf("[agent] catalogue fetch failed for %s (%v) - serving its cached list", u, err)
			case notModified:
				log.Printf("[agent] catalogue unchanged for %s at %s", u, hs.CatalogueETag)
			default:
				hs.Hosts = cat.Hosts
				hs.Clients = cat.Clients
				hs.SyncedAt = time.Now().UTC()
				if etag != "" {
					hs.CatalogueETag = etag
				}
				if cat.IPv6Enabled != nil {
					hs.IPv6Enabled = cat.IPv6Enabled
				}
				if cat.Country != "" && state.Country == "" {
					state.Country = cat.Country
				}
				log.Printf("[agent] catalogue synced from %s: %d hosts, %d clients", u, len(cat.Hosts), len(cat.Clients))
			}
			state.Hubs[u] = hs
		}
	}

	mergedHosts, mergedClients := state.Hosts, state.Clients
	if len(hubs) > 0 {
		var policy *bool
		var conflict bool
		mergedHosts, mergedClients, policy, conflict = agent.MergeHubStates(state.Hubs)
		if conflict {
			log.Printf("[agent] hubs disagree on IPv6 policy; keeping the current policy")
		} else if policy != nil {
			cfg.IPv6Enabled = *policy
		}
	}

	// Flags win over the synced list, so a local test can pin a single host
	// without editing the state file.
	if len(cfg.Hosts) == 0 {
		cfg.Hosts = mergedHosts
	}
	if len(cfg.Clients) == 0 {
		cfg.Clients = mergedClients
	}
	if cfg.Country == "" {
		cfg.Country = state.Country
	}
	state.IPv6Enabled = cfg.IPv6Enabled
	if len(hubs) > 0 {
		state.LegacyFromHub(hubURLs[0])
		state.IPv6Enabled = cfg.IPv6Enabled
	}

	// Auto-detect only after the hub policy is known. A disabled agent must not
	// probe for IPv6 at all; an enabled one probes once if it has no manual
	// address.
	if cfg.IPv6Enabled && cfg.PublicIPv6 == "" {
		if detected := detectPublicIPv6(); detected != "" {
			cfg.PublicIPv6 = detected
			log.Printf("[agent] auto-detected public IPv6: %s", detected)
		} else {
			log.Printf("[agent] no public IPv6 detected; proxied AAAA for this agent stays sunk")
		}
	}
	if !cfg.IPv6Enabled {
		log.Printf("[agent] IPv6 disabled by the hub; listening IPv4-only and reporting no IPv6")
	}
	if err := agent.SaveState(*statePath, state); err != nil {
		log.Printf("[agent] could not write state: %v", err)
	}

	srv := agent.NewServer(cfg)

	// applyIPv6Policy is the live hub control. It rebinds the listeners before
	// updating the reported policy, so "off" really stops accepting IPv6
	// connections rather than only hiding the address from DNS.
	applyIPv6Policy := func(enabled bool) {
		if enabled == cfg.IPv6Enabled {
			return
		}
		if err := srv.SetIPv6Enabled(enabled); err != nil {
			log.Printf("[agent] could not apply hub IPv6 policy %s: %v", onOff(enabled), err)
			return
		}
		cfg.IPv6Enabled = enabled
		if enabled && cfg.PublicIPv6 == "" {
			if detected := detectPublicIPv6(); detected != "" {
				cfg.PublicIPv6 = detected
				log.Printf("[agent] auto-detected public IPv6: %s", detected)
			} else {
				log.Printf("[agent] no public IPv6 detected; proxied AAAA for this agent stays sunk")
			}
		}
		state.IPv6Enabled = enabled
		for u := range state.Hubs {
			v := enabled
			hs := state.Hubs[u]
			hs.IPv6Enabled = &v
			state.Hubs[u] = hs
		}
		if len(hubs) > 0 {
			state.LegacyFromHub(hubURLs[0])
			state.IPv6Enabled = enabled
		}
		if err := agent.SaveState(*statePath, state); err != nil {
			log.Printf("[agent] could not write state: %v", err)
		}
		log.Printf("[agent] hub set IPv6 %s", onOff(enabled))
	}

	// The startup line is the whole configuration in one place. An agent that
	// refuses everything because it synced an empty list looks identical to one
	// that is working until you read these counts, so they are printed, not
	// inferred.
	displayIPv6 := "-"
	if cfg.IPv6Enabled {
		displayIPv6 = orDash(cfg.PublicIPv6)
	}
	log.Printf("[agent] %s · country %s · IPv6 %s · public IPv6 %s · QUIC guard %s · listening %s · dialling http :%d / https :%d",
		version.Display(), orDash(cfg.Country), onOff(cfg.IPv6Enabled),
		displayIPv6, onOff(cfg.QUICRejectEnabled()), cfg.Listen, cfg.HTTPPort, cfg.HTTPSPort)
	log.Printf("[agent] %d hosts allowed · %d client entries · private guard %s",
		srv.Allowlist().Len(), srv.ClientList().Len(), guardState(cfg.AllowPrivate))
	if srv.Allowlist().Len() == 0 {
		log.Printf("[agent] WARNING: empty host allowlist - every connection will be refused")
	}
	if srv.ClientList().Len() == 0 {
		log.Printf("[agent] WARNING: empty client allowlist - every connection will be refused")
	}

	if err := srv.Start(); err != nil {
		log.Fatalf("[agent] %v", err)
	}

	// Catalogue control plane. Every hub owns one long-poll worker and its own
	// backoff, but only the main loop writes state/cfg. A worker sends a result
	// and waits for the re-arm command, so a slow hub cannot stall the others.
	type hubSyncResult struct {
		index       int
		cat         agent.Catalogue
		etag        string
		notModified bool
		err         error
		// dropped marks a transport-level end to an established long-poll (hub
		// restart, idle proxy). It is not a rejection or a 5xx, so the next poll
		// can re-arm immediately instead of serving out the full backoff.
		dropped bool
	}
	type hubSyncCommand struct {
		etag  string
		delay time.Duration
	}

	syncCtx, cancelSync := context.WithCancel(context.Background())
	defer cancelSync()
	syncRes := make(chan hubSyncResult, len(hubs))
	syncCmds := make([]chan hubSyncCommand, len(hubs))
	agentKey := state.Key
	for i, h := range hubs {
		cmds := make(chan hubSyncCommand, 1)
		syncCmds[i] = cmds
		go func(i int, h *agent.Hub, initial agent.HubState, cmds <-chan hubSyncCommand) {
			etag := initial.CatalogueETag
			// An ETag with no cached catalogue would make the hub answer 304 and
			// leave this hub's allowlist empty. Force one full fetch in that case.
			if etag != "" && len(initial.Hosts) == 0 && len(initial.Clients) == 0 {
				etag = ""
			}
			lastFull := time.Now()
			timer := time.NewTimer(0)
			defer timer.Stop()
			for {
				select {
				case <-syncCtx.Done():
					return
				case <-timer.C:
					reqEtag := etag
					// A full fetch every half hour is the backstop for a hub-side
					// change whose notifier and revision bump were both missed.
					if time.Since(lastFull) >= agentFullSyncInterval {
						reqEtag = ""
						lastFull = time.Now()
					}
					cat, nextETag, notModified, err := h.FetchConditional(syncCtx, agentKey, reqEtag, 25*time.Second)
					dropped := err != nil && isTransportDrop(err)
					select {
					case syncRes <- hubSyncResult{
						index: i, cat: cat, etag: nextETag, notModified: notModified,
						err: err, dropped: dropped,
					}:
					case <-syncCtx.Done():
						return
					}
					select {
					case cmd := <-cmds:
						etag = cmd.etag
						timer.Reset(cmd.delay)
					case <-syncCtx.Done():
						return
					}
				}
			}
		}(i, h, state.Hubs[hubURLs[i]], cmds)
	}

	applyMergedCatalogues := func() {
		// Applied in place rather than rebuilding the server: a resync must not
		// drop connections that are mid-stream. A shared agent uses the union of
		// every hub's allowlists, so clients from either hub can reach it.
		hosts, clients, policy, conflict := agent.MergeHubStates(state.Hubs)
		srv.UpdateAllowlists(hosts, clients)
		state.Hosts, state.Clients = hosts, clients
		var latest time.Time
		for _, hs := range state.Hubs {
			if hs.SyncedAt.After(latest) {
				latest = hs.SyncedAt
			}
		}
		if !latest.IsZero() {
			state.SyncedAt = latest
		}
		if conflict {
			log.Printf("[agent] hubs disagree on IPv6 policy; keeping the current policy")
		} else if policy != nil {
			applyIPv6Policy(*policy)
		}
		if len(hubs) > 0 {
			state.LegacyFromHub(hubURLs[0])
			state.IPv6Enabled = cfg.IPv6Enabled
		}
		if err := agent.SaveState(*statePath, state); err != nil {
			log.Printf("[agent] could not write state: %v", err)
		}
		log.Printf("[agent] catalogue merged: %d hosts, %d client entries · IPv6 %s",
			srv.Allowlist().Len(), srv.ClientList().Len(), onOff(cfg.IPv6Enabled))
	}

	stop := make(chan os.Signal, 1)
	signal.Notify(stop, os.Interrupt, syscall.SIGTERM)

	// A periodic snapshot makes the per-host split visible without waiting for a
	// heartbeat, which matters when the hub is not running yet.
	ticker := time.NewTicker(60 * time.Second)
	defer ticker.Stop()

	var beatTimer *time.Timer
	var beatTick <-chan time.Time
	if len(hubs) > 0 && agentKey != "" {
		beatTimer = time.NewTimer(jitteredInterval(agentHeartbeatBase, 0))
		beatTick = beatTimer.C
		defer beatTimer.Stop()
	}
	syncFailures := make([]int, len(hubs))
	heartbeatFailures := make([]int, len(hubs))

	for {
		select {
		case <-stop:
			_ = srv.Close()
			logSummary(srv)
			return

		case <-ticker.C:
			logSummary(srv)

		case <-beatTick:
			if agentKey != "" {
				in, out := srv.Counters().Totals()
				publicIPv6 := ""
				if cfg.IPv6Enabled {
					publicIPv6 = cfg.PublicIPv6
				}
				active, total, _, _ := srv.Stats()
				quicRejected, quicIgnored, quicLimited := srv.QUICStats()
				relayStats := agent.RelayStats{
					Active:       active,
					Total:        uint64(total),
					Refused:      uint64(srv.ActionableRefused()),
					Unreadable:   uint64(srv.KnownUnreadable()),
					QUICRejected: quicRejected,
					QUICIgnored:  quicIgnored,
					QUICLimited:  quicLimited,
				}
				worst := 0
				for i, h := range hubs {
					revision := state.Hubs[hubURLs[i]].CatalogueETag
					hb, err := h.HeartbeatStats(agentKey, version.Display(), advertisedPort(cfg.Listen), in, out, relayStats, publicIPv6, revision)
					if err != nil {
						// Logged, never fatal: one hub being down cannot be allowed
						// to stop a relay that is working for the others.
						heartbeatFailures[i]++
						if heartbeatFailures[i] > worst {
							worst = heartbeatFailures[i]
						}
						log.Printf("[agent] heartbeat failed for %s: %v", hubURLs[i], err)
						continue
					}
					heartbeatFailures[i] = 0
					if hb.IPv6Enabled != nil {
						applyIPv6Policy(*hb.IPv6Enabled)
					}
					_, _, _, _ = srv.Stats()
				}
				if beatTimer != nil {
					beatTimer.Reset(jitteredIntervalCapped(agentHeartbeatBase, worst, agentHeartbeatMaxBackoff))
				}
			}

		case res := <-syncRes:
			u := hubURLs[res.index]
			hs := state.Hubs[u]
			delay := time.Duration(0)
			if res.err != nil {
				syncFailures[res.index]++
				if !res.dropped {
					delay = jitteredInterval(agentSyncBase, syncFailures[res.index])
				}
				log.Printf("[agent] catalogue resync failed for %s (%v) - keeping its cached list", u, res.err)
			} else {
				syncFailures[res.index] = 0
				if !res.notModified {
					hs.Hosts = res.cat.Hosts
					hs.Clients = res.cat.Clients
					hs.SyncedAt = time.Now().UTC()
					if res.etag != "" {
						hs.CatalogueETag = res.etag
					}
					if res.cat.IPv6Enabled != nil {
						hs.IPv6Enabled = res.cat.IPv6Enabled
					}
					if res.cat.Country != "" && state.Country == "" {
						state.Country = res.cat.Country
					}
					state.Hubs[u] = hs
					applyMergedCatalogues()
				}
				// An old hub has no ETag: fall back to the periodic pull rather
				// than re-fetching the same document in a hot loop.
				if res.etag == "" {
					delay = jitteredInterval(agentSyncBase, 0)
				}
			}
			select {
			case syncCmds[res.index] <- hubSyncCommand{etag: state.Hubs[u].CatalogueETag, delay: delay}:
			case <-syncCtx.Done():
			}
		}
	}
}

// isTransportDrop reports whether an error ended an established long-poll
// rather than rejecting the request. Those are the cases a heartbeat can safely
// retry at once; HTTP rejections and 5xx keep the exponential backoff.
func isTransportDrop(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		return true
	}
	var goAway http2.GoAwayError
	if errors.As(err, &goAway) {
		return true
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "connection reset") ||
		strings.Contains(msg, "goaway") ||
		strings.Contains(msg, "use of closed network connection")
}

const (
	agentHeartbeatBase       = 15 * time.Second
	agentHeartbeatMaxBackoff = 90 * time.Second
	agentFullSyncInterval    = 30 * time.Minute
	agentSyncBase            = 60 * time.Second
	agentSyncMaxBackoff      = 5 * time.Minute
	agentSyncMaxShift        = 6
)

// jitteredInterval spreads heartbeats and catalogue pulls by ±20%, and backs
// off exponentially after a failure. Without the jitter, every agent that was
// running when the hub restarted reconnects on the same tick and the control
// plane sees a self-inflicted stampede.
func jitteredInterval(base time.Duration, failures int) time.Duration {
	return jitteredIntervalCapped(base, failures, agentSyncMaxBackoff)
}

// jitteredIntervalCapped is the same jitter/backoff curve with a caller-specific
// ceiling. The catalogue can back off to five minutes because the cached list
// keeps serving, but heartbeats must retry sooner: after a long hub outage an
// agent should reappear within a minute of the hub coming back, not five.
func jitteredIntervalCapped(base time.Duration, failures int, max time.Duration) time.Duration {
	d := base
	if failures > 0 {
		shift := failures
		if shift > agentSyncMaxShift {
			shift = agentSyncMaxShift
		}
		d = base << shift
		if d > max {
			d = max
		}
	}
	spread := d / 5
	if spread <= 0 {
		return d
	}
	return d - spread + rand.N(2*spread+1)
}

// detectPublicIPv6 asks an IPv6-only echo endpoint for this host's address. The
// dialer is forced to tcp6, so an agent with no IPv6 route fails quickly rather
// than silently reporting an IPv4 answer as if it were IPv6. The total budget is
// short because this runs at startup and must not hold the relay down.
func detectPublicIPv6() string {
	endpoints := []string{
		"https://api6.ipify.org",
		"https://ipv6.icanhazip.com",
		"https://ipv6.ifconfig.co",
	}
	dialer := &net.Dialer{Timeout: 3 * time.Second}
	client := &http.Client{
		Timeout: 4 * time.Second,
		Transport: &http.Transport{
			DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
				return dialer.DialContext(ctx, "tcp6", addr)
			},
			TLSClientConfig: &tls.Config{MinVersion: tls.VersionTLS12},
		},
	}
	deadline := time.Now().Add(6 * time.Second)
	for _, ep := range endpoints {
		if time.Now().After(deadline) {
			break
		}
		resp, err := client.Get(ep)
		if err != nil {
			continue
		}
		body, readErr := io.ReadAll(io.LimitReader(resp.Body, 128))
		_ = resp.Body.Close()
		if readErr != nil || resp.StatusCode != http.StatusOK {
			continue
		}
		if ip, ok := netutil.ParsePublicIPv6(string(body)); ok {
			return ip.String()
		}
	}
	return ""
}

// advertisedPort is the relay port the hub should dial for its connection test.
// Prefer 443 when the agent binds it; otherwise use the first configured port.
// A local test agent listening on 18443 therefore reports the port it actually
// uses, not a production assumption.
func advertisedPort(listen string) int {
	ports := []int{}
	for _, addr := range strings.Split(listen, ",") {
		addr = strings.TrimSpace(addr)
		i := strings.LastIndex(addr, ":")
		if i < 0 || i == len(addr)-1 {
			continue
		}
		port := 0
		for _, c := range addr[i+1:] {
			if c < '0' || c > '9' {
				port = 0
				break
			}
			port = port*10 + int(c-'0')
		}
		if port > 0 {
			ports = append(ports, port)
		}
	}
	for _, p := range ports {
		if p == 443 {
			return 443
		}
	}
	if len(ports) > 0 {
		return ports[0]
	}
	return 443
}

func logSummary(srv *agent.Server) {
	active, total, refused, nohost := srv.Stats()
	refusedIP := srv.RefusedIP()
	in, out := srv.Counters().Totals()
	log.Printf("[agent] connections: %d active · %d total · %d refused · %d bare-IP · %d unreadable · traffic up %s down %s",
		active, total, refused, refusedIP, nohost, humanBytes(in), humanBytes(out))
	for _, h := range srv.Counters().Snapshot() {
		log.Printf("[agent]   %-40s %s", h.Host, humanBytes(h.Bytes))
	}
}

// flagWasSet reports whether the operator named this flag explicitly. The
// config file is authoritative when a flag is left at its default; without this
// check a stored "quic_reject": false would be overwritten by the flag's true
// default on every restart.
func flagWasSet(name string) bool {
	set := false
	flag.Visit(func(f *flag.Flag) {
		if f.Name == name {
			set = true
		}
	})
	return set
}

func loadConfig(path string) (agent.Config, error) {
	var cfg agent.Config
	if path == "" {
		return cfg, nil
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return cfg, fmt.Errorf("read config: %w", err)
	}
	if err := json.Unmarshal(raw, &cfg); err != nil {
		return cfg, fmt.Errorf("parse config %s: %w", path, err)
	}
	return cfg, nil
}

func writeConfig(path string, cfg agent.Config) error {
	raw, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, append(raw, '\n'), 0o600)
}

func splitList(s string) []string {
	parts := strings.Split(s, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	sort.Strings(out)
	return out
}

// parseHubURLs accepts one hub URL or a comma-separated list. The same agent
// key can be registered on several hubs, so one relay process can report to all
// of them. Duplicates are dropped without changing the operator's order.
func parseHubURLs(raw string) ([]string, error) {
	parts := strings.Split(raw, ",")
	out := make([]string, 0, len(parts))
	seen := make(map[string]struct{}, len(parts))
	for _, part := range parts {
		u := strings.TrimSpace(part)
		if u == "" {
			continue
		}
		parsed, err := url.Parse(u)
		if err != nil || parsed.Host == "" || (parsed.Scheme != "http" && parsed.Scheme != "https") {
			return nil, fmt.Errorf("-hub %q must be an http or https URL", u)
		}
		if parsed.RawQuery != "" || parsed.Fragment != "" {
			return nil, fmt.Errorf("-hub %q must not contain a query or fragment", u)
		}
		parsed.RawPath = ""
		normalized := strings.TrimRight(parsed.String(), "/")
		if _, ok := seen[normalized]; ok {
			continue
		}
		seen[normalized] = struct{}{}
		out = append(out, normalized)
	}
	if len(out) == 0 {
		return nil, nil
	}
	return out, nil
}

func firstHubURL(hubs []string) string {
	if len(hubs) == 0 {
		return ""
	}
	return hubs[0]
}

func onOff(v bool) string {
	if v {
		return "on"
	}
	return "off"
}

func guardState(allowPrivate bool) string {
	if allowPrivate {
		return "OFF (testing)"
	}
	return "on"
}

func orDash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}

func humanBytes(n uint64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	div, exp := uint64(unit), 0
	for v := n / unit; v >= unit; v /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %ciB", float64(n)/float64(div), "KMGTPE"[exp])
}
