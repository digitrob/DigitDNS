package web

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"net"
	"net/http"
	"net/url"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"digitdns/internal/aggregate"
	"digitdns/internal/api"
	"digitdns/internal/core/cache"
	"digitdns/internal/core/matcher"
	"digitdns/internal/core/resolution"
	"digitdns/internal/core/rewrite"
	"digitdns/internal/core/upstream"
	"digitdns/internal/database"
	"digitdns/internal/geoip"
	"digitdns/internal/httpx"
	"digitdns/internal/logbuffer"
	"digitdns/internal/netutil"
	"digitdns/internal/selfupdate"
	"digitdns/internal/service"
	"digitdns/internal/service/acme"
	"digitdns/internal/version"
	dnscryptlib "github.com/ameshkov/dnscrypt/v2"
)

type WebServer struct {
	db           *database.DB
	clients      *service.ClientService
	stats        *service.StatsService
	filters      *service.FilterService
	cache        *cache.Cache
	matcher      *matcher.Matcher
	customGroups *service.CustomGroupService
	// relayRouter is the live geo-agent assignment map shared with the DNS
	// handler. Nil in the lighter test harnesses.
	relayRouter *service.RelayRouter
	// egressRegistry is the live hub-side egress list shared with the DNS and
	// SNI paths. Nil in the lighter test harnesses.
	egressRegistry *service.EgressRegistry
	// engineSetter/engineState bridge the dashboard's engine switch to the DNS
	// handler. Nil in harnesses, where the switch is persistence-only.
	engineSetter func(bool)
	engineState  func() bool
	// systemLog is the bounded in-process log tail. Nil in harnesses.
	systemLog *logbuffer.Buffer
	// alerts evaluates relay/egress/client conditions and delivers transitions.
	alerts *service.AlertManager
	// dnsQueryAddr is this server's own resolver, used by the Tools lookup.
	dnsQueryAddr string
	// queryLog is the optional persistent query history.
	queryLog *service.QueryLogService
	// relayMode lets this full instance act as a relay agent for another hub.
	relayMode  *service.RelayModeManager
	upstreams  *upstream.UpstreamPool
	dohHandler http.Handler
	updater    *selfupdate.Updater
	// updateCheck caches the last GitHub version check. The dashboard asks on
	// every boot; without a cache a slow or blocked GitHub turns each page load
	// into a 15 s wait, and a request cancelled mid-flight must not replace a
	// good answer with an error.
	updateCheckMu   sync.Mutex
	updateCheckAt   time.Time
	updateCheckSt   selfupdate.Status
	updateCheckErr  error
	updateCheckBusy bool
	updateCheckDone chan struct{}
	// updateCheckFn is the check implementation. Nil means ws.updater.Check;
	// tests substitute a stub so they never reach GitHub.
	updateCheckFn func(context.Context) (selfupdate.Status, error)
	settings      *database.ServerSettings
	tlsSettings   *database.TLSSettings
	certSettings  *database.CertificateSettings
	dnsCfg        *database.DNSSettings
	subSettings   *database.SubscriptionSettings
	authSettings  *database.AuthSettings
	// geoIP resolves the server's public address to a country. Nil in the
	// lighter test harnesses, where the settings card simply shows no flag.
	geoIP *geoip.Service
	// diagSettings holds the operator-owned diagnostic target list (v3.1.0). It
	// is loaded lazily from the "diagnostics" settings record on first use and
	// reused after, so a constructor that does not know about it — the lighter
	// test harnesses — still gets a working (empty) list. diagMu serialises the
	// load-then-cache step and every read-modify-persist the add/remove handlers
	// do, so two browser tabs editing at once cannot lose an entry.
	diagSettings *database.DiagnosticSettings
	diagMu       sync.Mutex
	sessions     *service.SessionManager
	staticFS     fs.FS
	// migrateAnalyses holds the normalized, secret-free bundle a dashboard
	// preview is looking at. It is memory-only and short-lived: a restart drops
	// every pending analysis, and an apply consumes the token so a double click
	// cannot import the same source twice.
	migrateMu       sync.Mutex
	migrateAnalyses map[string]*migrateAnalysis
	migrateUndos    map[string]*migrateUndo
	// adguardSyncMu serialises the source/provenance read-modify-write. Two
	// tabs previewing is fine; two tabs applying at once is not.
	adguardSyncMu  sync.Mutex
	httpServer     *http.Server
	redirectServer *http.Server
	// subServer is the dedicated subscriber listener, bound when the
	// Subscription Portal record names a port different from the panel's. It
	// serves the public portal routes only — see subscriberSurface.
	subServer *http.Server
	// subListenMu serializes (re)binding of the subscriber listener. A save can
	// arrive while Start is still binding, and closing-then-listening on the same
	// port without a lock races the socket against itself.
	subListenMu   sync.Mutex
	stopServerCtx context.CancelFunc
	api           *api.API
	loginLimiter  *service.LoginAttemptTracker
	benchmark     *service.BenchmarkRunner
	// adaptiveCancel stops the one background Adaptive scheduler. adaptiveWake
	// is a conflated nudge used when a save changes the strategy or interval, so
	// the operator does not wait for the next periodic check.
	adaptiveMu     sync.Mutex
	adaptiveCancel context.CancelFunc
	adaptiveWake   chan struct{}
	// adaptiveForcedAt is the last Force click. A scheduled benchmark that was
	// already running when it landed must not persist a choice that overwrites
	// the operator's immediate one.
	adaptiveForcedAt atomic.Int64
	sseTickets       *sseTicketStore
	// statsCache shares one encoded /api/stats document between every open
	// dashboard for a second. The payload is identical for all of them, and the
	// dashboard polls it every couple of seconds.
	statsCache *httpx.ResponseCache
	// Agent control-plane revision and long-poll broadcaster. Every catalogue
	// response carries the revision as its ETag; a config change bumps it and
	// wakes the agents waiting on the broadcaster.
	agentRev         atomic.Uint64
	agentNotify      *agentConfigNotifier
	agentCatRequests atomic.Uint64
	agentCatNotMod   atomic.Uint64
	agentCatBuilds   atomic.Uint64
	agentCatParked   atomic.Int64
	// agentCatBodies caches the encoded catalogue per agent and revision. The
	// global inputs are already shared; this removes the per-agent assignment
	// walk and JSON encode when several agents poll the same revision.
	agentCatBodyMu sync.Mutex
	agentCatBodies map[string][]byte
	// agentInputs caches the two global inputs to every agent catalogue (rules
	// and the panel client list) for one control-plane revision. Without it, a
	// single config change woke N agents and made each one re-read both from the
	// database, turning an O(1) change into O(N) scans.
	agentInputsMu sync.Mutex
	agentInputs   *agentCatalogueInputs
	// agentFleet caches the online/total counts for a few seconds. A scrape is
	// cheap, but ListAgents walks every agent; a 5 s cache keeps a 15 s Prometheus
	// scrape from turning into a DB read per scrape.
	agentFleetMu     sync.Mutex
	agentFleetAt     time.Time
	agentFleetOnline int
	agentFleetTotal  int
	// agentListBody caches the panel's agent list for two seconds. The agents tab
	// polls it, and ListAgents walks the bucket while each view computes online
	// and sync age. Mutations clear it so a create/delete is visible at once.
	agentListMu   sync.Mutex
	agentListAt   time.Time
	agentListBody []byte
	// metricsBody caches the Prometheus scrape for one second. A scrape is not
	// hot, but several monitors hitting the same panel should not rebuild the
	// same text each time.
	metricsMu   sync.Mutex
	metricsAt   time.Time
	metricsBody []byte

	// kdfGate bounds how many password verifications run at once. Verification is
	// deliberately expensive and reachable without authentication, so without a
	// bound a burst of login attempts is a CPU-exhaustion lever against the
	// resolver sharing the box — and the resolver's latency is the product.
	kdfGate chan struct{}

	// acmeRunning is the single-flight gate for certificate issuance. Two Saves must
	// not become two ACME orders: Let's Encrypt allows five duplicate certificates
	// per name per week, and both orders would answer the same challenge tokens,
	// so the second would race the first for no gain.
	acmeRunning atomic.Bool

	// acmeManager is the embedded ACME client (nil in test harnesses). Set
	// through SetACMEManager, like the other post-construction seams.
	acmeManager *acme.Manager

	// certHolder is the hot-swappable TLS certificate source behind every
	// listener's GetCertificate; nil in harnesses that never serve TLS.
	// certHolderMu only guards the field itself (Start and SetCertHolder can
	// race during tests); the holder's internal lock does the real work.
	certHolder   *certHolder
	certHolderMu sync.Mutex

	// dotCertHolder is the hot-swap source for the DoT (853) and DoH (8443)
	// listeners' dedicated certificate — the custom DoH/DoT domain's pair.
	// nil when the transports ride the panel certificate. It is created at
	// boot when a valid pair already exists, and mid-process by the first
	// successful dot-purpose issuance otherwise (dotHolderMu guards exactly
	// that construction; the holder's own lock does the hot-swap work).
	dotCertHolder *certHolder
	dotHolderMu   sync.Mutex
	// dnsRebind installs a new dedicated DoT/DoH certificate source and
	// rebuilds the listeners that carry it — the holder when a dedicated
	// domain is newly wired, nil when it is cleared. Renewals of the same
	// name hot-swap through the holder and never call it. The error is the
	// rebuild's: a listener that did not come back up is a failed save.
	dnsRebind func(src *certHolder) error
	// selfDomainsRefresh re-applies the resolver's self-name set after a
	// runtime domain change (v2.8, audit needs-validation fix). Installed by
	// main; nil in the lighter test harnesses, where refreshSelfDomains is a
	// no-op.
	selfDomainsRefresh func(tlsDomain, dotDomain, subDomain string)

	// ddrTransport re-applies the resolver-discovery endpoint after the
	// transports card changes the DoH switch, port or DoH3 state. Installed by
	// main; nil in the lighter test harnesses, where the startup value stays.
	ddrTransport func(enabled bool, port int, h3 bool)

	// totpReplay makes validated TOTP codes single-use across every gated
	// endpoint (login included) — one observed code must not authorise every
	// gated call in its validity window. Guard methods live in auth2fa.go.
	totpReplay *totpReplayGuard

	// dnsMu guards every mutation of dnsCfg. Adding an upstream is a
	// read-modify-persist over a slice inside a struct two requests can reach at
	// once, so without this two browser tabs saving at the same moment could lose
	// one of the two entries or write a half-updated "dns" record.
	dnsMu sync.Mutex

	// dnssecActive is what this process actually installed at startup, and
	// dnssecAnchors is the anchor list it was built from. The settings card
	// compares them with the saved record to tell the operator whether a restart
	// is still pending; both are startup-only, so writes happen before listeners.
	dnssecActive  atomic.Bool
	dnssecAnchors atomic.Pointer[[]string]
	// dnssecApplier applies a saved policy to the running validator. Nil in test
	// harnesses, where a save remains a persisted-only change.
	dnssecApplier func(enabled bool, anchors []string) error

	// proxyLeakSetter applies a proxy leak-protection change to the running
	// resolver. Installed during startup; nil leaves the card read-only in the
	// lighter test harnesses.
	proxyLeakSetter func(bool)

	// transportApplier applies DoQ/DoH3 settings to the running DNS server.
	// Installed during startup once the listeners exist; nil in test harnesses,
	// where the save is persistence-only.
	transportApplier func(database.DNSSettings, []string) error
	// transportStatus reports whether the QUIC listeners are actually serving,
	// plus the reason one that is enabled is not. Nil in harnesses that never
	// build a DNS server.
	transportStatus func() (doh3 bool, doq bool, listenerErr string)
	// transportListeners reports every transport listener, including the plain,
	// DoT and DoH listeners the older status source did not cover.
	transportListeners func() TransportListeners
	// transportMetrics reports the QUIC listener counters. Nil means all zero.
	transportMetrics func() TransportMetrics
	// dnscryptApplier installs the generated provider keys on the running DNS
	// server. Nil in test harnesses, where only persistence is exercised.
	dnscryptApplier func(*dnscryptlib.ResolverConfig, *dnscryptlib.Cert) error
	// dnscryptStatus reports the live DNSCrypt listener and certificate expiry.
	dnscryptStatus func() (listening bool, certNotAfter int64, listenerErr string)
	// transportSaveMu serializes transport saves so a rapid switch toggle cannot
	// interleave two apply/persist transactions.
	transportSaveMu sync.Mutex
	// transportErrMu guards transportLastError, the persistent reason shown by
	// the card after a failed apply.
	transportErrMu     sync.Mutex
	transportLastError string

	// ipv6Setter applies the live proxied-IPv6 policy to the running resolver.
	// Installed during startup; nil leaves the API persistence-only in the
	// lighter test harnesses.
	ipv6Setter func(enabled bool, address string)

	// static holds the embedded dashboard, hashed and pre-compressed. Preparing it
	// costs one pass over every asset, so it is built on first use and reused: the
	// files came out of the binary and cannot change while the process runs, and
	// BuildHandler is called again by parts of the test suite.
	static     *staticServer
	staticOnce sync.Once

	// fallbackAdminPath covers a settings record that reached the web server
	// without an admin path — a nil settings pointer in a test harness, or a
	// record that skipped the startup migration. It is drawn once per process
	// from the CSPRNG, so an operator who somehow reaches the panel over such a
	// record still gets a hidden namespace instead of a fixed guessable one.
	// Production never lands here: main.go's ensureAdminPath generates and
	// persists the path before the web server is constructed.
	fallbackAdminPath string
	fallbackPathOnce  sync.Once
}

// staticHandler returns the prepared asset server, building it once.
func (ws *WebServer) staticHandler() *staticServer {
	ws.staticOnce.Do(func() {
		ws.static = newStaticServer(ws.staticFS)
	})
	return ws.static
}

func NewWebServer(
	db *database.DB,
	clients *service.ClientService,
	stats *service.StatsService,
	cache *cache.Cache,
	matcher *matcher.Matcher,
	upstreams *upstream.UpstreamPool,
	dohHandler http.Handler,
	settings *database.ServerSettings,
	tlsSettings *database.TLSSettings,
	dnsCfg *database.DNSSettings,
	sessions *service.SessionManager,
	staticFS fs.FS,
) *WebServer {
	apiInst := api.NewAPI(db, clients, stats, cache, matcher, upstreams, settings, tlsSettings, sessions)

	ws := &WebServer{
		db:              db,
		clients:         clients,
		stats:           stats,
		cache:           cache,
		matcher:         matcher,
		upstreams:       upstreams,
		dohHandler:      dohHandler,
		settings:        settings,
		tlsSettings:     tlsSettings,
		certSettings:    database.DefaultCertificateSettings(),
		dnsCfg:          dnsCfg,
		sessions:        sessions,
		staticFS:        staticFS,
		api:             apiInst,
		sseTickets:      newSSETicketStore(),
		migrateAnalyses: make(map[string]*migrateAnalysis),
		migrateUndos:    make(map[string]*migrateUndo),
		kdfGate:         make(chan struct{}, kdfConcurrency()),
		totpReplay:      newTOTPReplayGuard(),
		statsCache:      httpx.NewResponseCache(time.Second, 2),
		agentNotify:     newAgentConfigNotifier(),
		adaptiveWake:    make(chan struct{}, 1),
	}
	// Resume the persisted control-plane counter. The ETag also carries the
	// build hash, so an upgrade invalidates it while a plain restart does not —
	// a restart with unchanged config now answers 304 instead of forcing every
	// agent to pull a full catalogue at once.
	ws.agentRev.Store(loadAgentRevision(db))
	ws.loginLimiter = service.NewLoginAttemptTracker()
	ws.benchmark = service.NewBenchmarkRunner(func() {
		if ws.upstreams != nil {
			ws.upstreams.BenchmarkAll()
		}
	})
	// The v1 router's credential-changing POSTs face the same second factor
	// the dashboard's equivalents run: with 2FA on, a hijacked session must
	// not be able to rotate the REST key through the settings route when
	// /api/settings/regenerate-api-key would demand the code.
	apiInst.SetTOTPGate(ws.totpRequestGate)
	// The v3 router's dashboard-coupled routes delegate back into this server's
	// own handlers, so "full parity" means the same implementation the panel
	// uses — not a re-implementation that could drift.
	apiInst.SetV3Backend(NewV3Backend(ws))
	// A live re-selection moves the pool's Adaptive choice between scheduled
	// benchmarks; persist it so a restart and the settings card agree with the
	// resolver that is actually in use.
	if upstreams != nil {
		upstreams.SetAdaptiveSwitchHook(ws.persistAutoAdaptive)
	}
	return ws
}

// persistAutoAdaptive writes a live re-selection to the DNS record. It runs in
// the upstream pool's sampling goroutine, not the query path.
func (ws *WebServer) persistAutoAdaptive(addr string) {
	ws.dnsMu.Lock()
	cfg := ws.mutableDNSLocked()
	if cfg.AdaptiveCurrent == addr {
		ws.dnsMu.Unlock()
		return
	}
	cfg.AdaptiveCurrent = addr
	cfg.AdaptiveLastNote = "auto-switched to " + addr + " after a sustained slowdown"
	err := ws.db.SetSetting("dns", cfg)
	ws.dnsMu.Unlock()
	if err != nil {
		log.Printf("[Web] Could not persist the automatic Adaptive switch: %v", err)
	}
}

// SetControlState attaches the daemon-owned mutable state shared by the web
// panel and root-local control plane. Main calls this before any listener starts.
// SetFilterService attaches the blocklist engine. Nil keeps the filtering API
// unavailable in the lighter test harnesses.
func (ws *WebServer) SetFilterService(filters *service.FilterService) {
	ws.filters = filters
}

func (ws *WebServer) SetControlState(benchmark *service.BenchmarkRunner, lockouts *service.LoginAttemptTracker) {
	if ws == nil {
		return
	}
	if benchmark != nil {
		ws.benchmark = benchmark
	}
	if lockouts != nil {
		ws.loginLimiter = lockouts
	}
}

// StartAdaptiveScheduler starts the one goroutine that re-benchmarks the pool
// for the Adaptive strategy. It is explicit rather than a constructor side
// effect: the lighter test harnesses never start it, and main starts it only
// once every settings source and the benchmark gate are installed.
func (ws *WebServer) StartAdaptiveScheduler() {
	if ws == nil || ws.upstreams == nil {
		return
	}
	ws.adaptiveMu.Lock()
	defer ws.adaptiveMu.Unlock()
	if ws.adaptiveCancel != nil {
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	ws.adaptiveCancel = cancel
	go ws.adaptiveLoop(ctx)
}

func (ws *WebServer) stopAdaptiveScheduler() {
	if ws == nil {
		return
	}
	ws.adaptiveMu.Lock()
	cancel := ws.adaptiveCancel
	ws.adaptiveCancel = nil
	ws.adaptiveMu.Unlock()
	if cancel != nil {
		cancel()
	}
}

// nudgeAdaptive wakes the scheduler after a settings save. The channel is
// conflated: ten rapid saves produce one extra check, not ten benchmarks.
func (ws *WebServer) nudgeAdaptive() {
	if ws == nil || ws.adaptiveWake == nil {
		return
	}
	select {
	case ws.adaptiveWake <- struct{}{}:
	default:
	}
}

const (
	// adaptiveBusyRetry is how soon a run that lost the shared benchmark gate is
	// retried. Without it the next due check would be immediate (lastRun did not
	// advance) and the scheduler would spin against a manual benchmark.
	adaptiveBusyRetry = 5 * time.Second
	// adaptiveIdleCheck is the slow tick used when the strategy is not Adaptive.
	// It keeps a strategy switch noticed even if the settings save that made it
	// never reached nudgeAdaptive.
	adaptiveIdleCheck = 30 * time.Second
	// adaptiveForceWait bounds how long a Force click waits for an in-flight
	// benchmark before selecting from the measurements it already has. A full
	// benchmark is bounded by four probe timeouts per resolver, so this stays
	// below the Android client's 20-second read timeout.
	adaptiveForceWait = 12 * time.Second
)

func (ws *WebServer) adaptiveLoop(ctx context.Context) {
	// The first run waits for the daemon to settle: probes issued during boot
	// measure startup contention, not the resolvers. In Adaptive mode this run
	// is also the startup benchmark — it performs one forced selection and starts
	// the interval timer from that selection.
	first := true
	next := upstream.StartupBenchmarkDelay
	for {
		timer := time.NewTimer(next)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-ws.adaptiveWake:
			timer.Stop()
			if first {
				// A save during boot does not shorten the settle delay.
				continue
			}
			err := ws.runAdaptiveIfDue(ctx)
			next = ws.nextAdaptiveDelay()
			if errors.Is(err, errAdaptiveBusy) {
				next = adaptiveBusyRetry
			}
			continue
		case <-timer.C:
		}

		if first {
			first = false
			err := ws.runAdaptiveStartup(ctx)
			next = ws.nextAdaptiveDelay()
			if errors.Is(err, errAdaptiveBusy) {
				next = adaptiveBusyRetry
			}
			continue
		}

		err := ws.runAdaptiveIfDue(ctx)
		next = ws.nextAdaptiveDelay()
		if errors.Is(err, errAdaptiveBusy) {
			next = adaptiveBusyRetry
		}
	}
}

// runAdaptiveStartup is the one forced selection after boot. It ignores the
// hysteresis that protects interval runs, so a restart always lands on the
// fastest healthy resolver, and runAdaptiveNow records the run time so the
// interval timer restarts from this moment rather than from the previous run.
func (ws *WebServer) runAdaptiveStartup(ctx context.Context) error {
	if ctx.Err() != nil {
		return nil
	}
	_, err := ws.runAdaptiveNow(true)
	switch {
	case err == nil, errors.Is(err, errAdaptiveNotSelected):
		return nil
	case errors.Is(err, errAdaptiveBusy):
		return err
	default:
		log.Printf("[Resolution] Adaptive startup selection failed: %v", err)
		return err
	}
}

// nextAdaptiveDelay is the wait before the next scheduler check. After a run it
// is the configured interval measured from that run; while Adaptive is not the
// selected strategy it falls back to a slow idle check.
func (ws *WebServer) nextAdaptiveDelay() time.Duration {
	ws.dnsMu.Lock()
	cfg := ws.mutableDNSLocked()
	strategy := resolution.NormalizeStrategy(cfg.DefaultStrategy)
	interval := time.Duration(resolution.NormalizeAdaptiveInterval(cfg.AdaptiveIntervalMinutes)) * time.Minute
	lastRun := parseAdaptiveLastRun(cfg.AdaptiveLastRun)
	ws.dnsMu.Unlock()

	if strategy != resolution.StrategyAdaptive {
		return adaptiveIdleCheck
	}
	if lastRun.IsZero() {
		// Never run: due now, but check again shortly rather than spinning.
		return time.Second
	}
	if remaining := time.Until(lastRun.Add(interval)); remaining > time.Second {
		return remaining
	}
	return time.Second
}

var (
	errAdaptiveNotSelected = errors.New("adaptive strategy is not selected")
	errAdaptiveBusy        = errors.New("a benchmark is already in progress")
)

// runAdaptiveNow performs one complete Adaptive cycle: benchmark the pool, pick
// the fastest healthy resolver, install it, and persist the result. It is shared
// by the scheduler and the panel/app "Force" button. The benchmark runs outside
// dnsMu so a slow resolver cannot block a settings save; the record is re-read
// afterwards so a strategy change during the probe wins.
//
// Force means "find the fastest resolver now", so it must not select from stale
// numbers. A previous implementation did exactly that — it reused the last probe
// whenever any resolver had ever been measured — and the button appeared to do
// nothing until the interval run replaced the choice. Force now takes a fresh
// full benchmark. If another benchmark already holds the shared gate, Force waits
// for that run instead of failing with "busy"; its measurements are only seconds
// old and are the ones the operator asked for.
func (ws *WebServer) runAdaptiveNow(force bool) (upstream.AdaptiveDecision, error) {
	if ws == nil || ws.upstreams == nil || ws.db == nil {
		return upstream.AdaptiveDecision{}, errAdaptiveNotSelected
	}

	ws.dnsMu.Lock()
	cfg := ws.mutableDNSLocked()
	if resolution.NormalizeStrategy(cfg.DefaultStrategy) != resolution.StrategyAdaptive {
		ws.dnsMu.Unlock()
		return upstream.AdaptiveDecision{}, errAdaptiveNotSelected
	}
	current := cfg.AdaptiveCurrent
	ws.dnsMu.Unlock()

	// Both paths take measurements before selecting. The scheduler runs the full
	// benchmark synchronously under the shared gate; Force does the same, but when
	// another benchmark owns the gate it waits for that run rather than rejecting
	// the click.
	var benchmarkStarted time.Time
	if force {
		benchmarkStarted = time.Now()
		if ws.benchmark != nil {
			if !ws.benchmark.Run() {
				// A scheduled or manual benchmark already owns the gate. Wait for
				// it when it is close to done, then select from what it measured;
				// a Force click must still answer rather than fail as "busy".
				ws.benchmark.Wait(adaptiveForceWait)
			}
		} else {
			ws.upstreams.BenchmarkAll()
		}
		ws.adaptiveForcedAt.Store(time.Now().UnixNano())
	} else {
		benchmarkStarted = time.Now()
		if ws.benchmark != nil {
			if !ws.benchmark.Run() {
				return upstream.AdaptiveDecision{}, errAdaptiveBusy
			}
		} else {
			ws.upstreams.BenchmarkAll()
		}
	}

	ws.dnsMu.Lock()
	cfg = ws.mutableDNSLocked()
	if resolution.NormalizeStrategy(cfg.DefaultStrategy) != resolution.StrategyAdaptive {
		ws.dnsMu.Unlock()
		return upstream.AdaptiveDecision{}, errAdaptiveNotSelected
	}
	// A save during the benchmark may have changed the persisted choice.
	current = cfg.AdaptiveCurrent
	ws.dnsMu.Unlock()

	// A Force click that landed while this scheduled benchmark was running has
	// already persisted its immediate choice. Do not overwrite it with a selection
	// made from the same run a few seconds later; the next due run re-evaluates.
	if !force && ws.adaptiveForcedAt.Load() > benchmarkStarted.UnixNano() {
		return upstream.AdaptiveDecision{Current: current, Note: "a forced check superseded this run"}, nil
	}

	var decision upstream.AdaptiveDecision
	if force {
		decision = ws.upstreams.SelectAdaptiveFastestForced(current)
	} else {
		decision = ws.upstreams.SelectAdaptiveFastest(current, 0)
	}
	ws.upstreams.SetAdaptiveCurrent(decision.Current)

	now := time.Now().UTC()
	ws.dnsMu.Lock()
	cfg = ws.mutableDNSLocked()
	if resolution.NormalizeStrategy(cfg.DefaultStrategy) != resolution.StrategyAdaptive {
		ws.dnsMu.Unlock()
		return decision, errAdaptiveNotSelected
	}
	cfg.AdaptiveCurrent = decision.Current
	cfg.AdaptiveLastRun = now.Format(time.RFC3339)
	cfg.AdaptiveLastLatencyMs = float64(decision.CurrentLatency) / 1e6
	cfg.AdaptiveLastNote = decision.Note
	err := ws.db.SetSetting("dns", cfg)
	ws.dnsMu.Unlock()
	if err != nil {
		return decision, err
	}

	chosen := decision.Current
	if chosen == "" {
		chosen = "none"
	}
	log.Printf("[Resolution] Adaptive benchmark: using %s (%.1f ms) — %s",
		chosen, float64(decision.CurrentLatency)/1e6, decision.Note)
	return decision, nil
}

// runAdaptiveIfDue is one scheduler tick. The due check is separate from the
// run so a forced check can reuse the same implementation without waiting.
func (ws *WebServer) runAdaptiveIfDue(ctx context.Context) error {
	if ws == nil || ws.upstreams == nil || ws.db == nil {
		return nil
	}

	ws.dnsMu.Lock()
	cfg := ws.mutableDNSLocked()
	strategy := resolution.NormalizeStrategy(cfg.DefaultStrategy)
	interval := time.Duration(resolution.NormalizeAdaptiveInterval(cfg.AdaptiveIntervalMinutes)) * time.Minute
	lastRun := parseAdaptiveLastRun(cfg.AdaptiveLastRun)
	ws.dnsMu.Unlock()

	if strategy != resolution.StrategyAdaptive {
		return nil
	}
	if !lastRun.IsZero() && time.Since(lastRun) < interval {
		return nil
	}
	if ctx.Err() != nil {
		return nil
	}
	_, err := ws.runAdaptiveNow(false)
	if err != nil && !errors.Is(err, errAdaptiveBusy) {
		log.Printf("[Resolution] Adaptive run failed: %v", err)
	}
	return err
}

func parseAdaptiveLastRun(value string) time.Time {
	if value == "" {
		return time.Time{}
	}
	if t, err := time.Parse(time.RFC3339, value); err == nil {
		return t
	}
	if t, err := time.Parse(time.RFC3339Nano, value); err == nil {
		return t
	}
	return time.Time{}
}

// SetSubscriptionSettings attaches the subscription record after construction.
// It exists for the test harness, which builds servers without a database
// record; main passes it in through the same call.
// SetDNSSECApplier installs the live validator hook. Call it during startup,
// after the DNS handler exists.
func (ws *WebServer) SetDNSSECApplier(fn func(enabled bool, anchors []string) error) {
	if ws == nil {
		return
	}
	ws.dnssecApplier = fn
}

// SetDNSSECStatus records what the running process actually installed. The
// DNSSEC settings card compares this snapshot with the saved record so it can
// say "restart required" instead of implying a live toggle. Call it during
// startup, before the web listener begins accepting requests.
func (ws *WebServer) SetDNSSECStatus(active bool, anchors []string) {
	if ws == nil {
		return
	}
	ws.dnssecActive.Store(active)
	copied := append([]string(nil), anchors...)
	ws.dnssecAnchors.Store(&copied)
}

// SetProxyLeakProtectionSetter installs the live-resolver hook used by the
// Proxy Leak Protection card. Call it during startup.
func (ws *WebServer) SetProxyLeakProtectionSetter(fn func(bool)) {
	if ws == nil {
		return
	}
	ws.proxyLeakSetter = fn
}

// SetTransportApplier installs the hook that applies DoQ/DoH3 settings to the
// running DNS server. Call it during startup, after the listener exists.
func (ws *WebServer) SetTransportApplier(fn func(database.DNSSettings, []string) error) {
	if ws == nil {
		return
	}
	ws.transportApplier = fn
}

// SetTransportStatusSource installs the read-only listener state used by the
// transport card. Call it during startup, after the DNS server exists.
func (ws *WebServer) SetTransportStatusSource(fn func() (doh3 bool, doq bool, listenerErr string)) {
	if ws == nil {
		return
	}
	ws.transportStatus = fn
}

// TransportListeners is the live listener state shown on the transport card.
type TransportListeners struct {
	PlainDNS bool
	DoT      bool
	DoH      bool
	DoH3     bool
	DoQ      bool
	DNSCrypt bool
}

// SetTransportListenerSource installs the full listener-state source. Call it
// during startup, after the DNS server exists.
func (ws *WebServer) SetTransportListenerSource(fn func() TransportListeners) {
	if ws == nil {
		return
	}
	ws.transportListeners = fn
}

// SetTransportMetricsSource installs the QUIC counter source. Call it during
// startup, after the DNS server exists.
func (ws *WebServer) SetTransportMetricsSource(fn func() TransportMetrics) {
	if ws == nil {
		return
	}
	ws.transportMetrics = fn
}

// SetDNSCryptApplier installs the hook that loads generated DNSCrypt keys into
// the running DNS server. Call it during startup, before the first save.
func (ws *WebServer) SetDNSCryptApplier(fn func(*dnscryptlib.ResolverConfig, *dnscryptlib.Cert) error) {
	if ws == nil {
		return
	}
	ws.dnscryptApplier = fn
}

// SetDNSCryptStatusSource installs the live DNSCrypt listener/certificate state.
func (ws *WebServer) SetDNSCryptStatusSource(fn func() (bool, int64, string)) {
	if ws == nil {
		return
	}
	ws.dnscryptStatus = fn
}

// SetIPv6PolicySetter installs the live-resolver hook used by the server
// settings save for public_ipv6 and proxy_ipv6_enabled. Call it during startup.
func (ws *WebServer) SetIPv6PolicySetter(fn func(enabled bool, address string)) {
	if ws == nil {
		return
	}
	ws.ipv6Setter = fn
}

func (ws *WebServer) SetSubscriptionSettings(s *database.SubscriptionSettings) {
	ws.subSettings = s
}

// SetCertificateSettings installs the persisted certificate-source policy. It
// is called once during startup; test harnesses that never call it keep the
// ACME/HTTP-01 default the constructor installs.
func (ws *WebServer) SetCertificateSettings(s *database.CertificateSettings) {
	if ws == nil {
		return
	}
	if s == nil {
		s = database.DefaultCertificateSettings()
	}
	s.Normalize()
	ws.certSettings = s
}

func (ws *WebServer) certConfig(purpose string) database.CertificateConfig {
	if ws == nil || ws.certSettings == nil {
		return database.CertificateConfig{
			Source:    database.CertSourceACME,
			Challenge: database.CertChallengeHTTP01,
			AutoRenew: true,
		}
	}
	return ws.certSettings.Get(purpose)
}

// validateConfiguredCertificate applies the operator's self-signed opt-in.
// Public deployments keep the strict validator; a private CA or LAN install
// can deliberately accept a self-signed pair.
func validateConfiguredCertificate(cfg database.CertificateConfig, certPath, keyPath, domain string) error {
	if cfg.AllowSelfSigned {
		return ValidateCertificateForDomain(certPath, keyPath, domain, true)
	}
	return ValidatePanelCertificate(certPath, keyPath, domain)
}

// setCertificateConfig persists one surface's certificate policy. A nil
// settings pointer means a test harness that never wired the record; it is
// upgraded in place so the caller still sees its choice.
func (ws *WebServer) setCertificateConfig(purpose string, cfg database.CertificateConfig) error {
	if ws == nil {
		return nil
	}
	if ws.certSettings == nil {
		ws.certSettings = database.DefaultCertificateSettings()
	}
	return ws.certSettings.Set(purpose, cfg, func(s *database.CertificateSettings) error {
		if ws.db == nil {
			return nil
		}
		return ws.db.SetSetting("certificates", s)
	})
}

// SetSelfDomainRefresher wires the resolver's self-name set refresher. When the
// operator changes the panel/subscriber/DoT domain at runtime, the listener set
// and certificates are re-bound already — the self-name set (which names this
// server's own service names so a locked-out subscriber can still resolve the
// portal link) was only installed at startup, so a domain change left the RETIRED
// name answering and the new one refusing. main installs a refresh function here
// (audit needs-validation fix, v2.8).
func (ws *WebServer) SetSelfDomainRefresher(fn func(tlsDomain, dotDomain, subDomain string)) {
	ws.selfDomainsRefresh = fn
}

// SetDDRTransportApplier installs the live hook that keeps the RFC 9462
// resolver-discovery answer in step with the transports card. main wires it to
// the DNS handler; nil leaves the startup endpoint in place.
func (ws *WebServer) SetDDRTransportApplier(fn func(enabled bool, port int, h3 bool)) {
	ws.ddrTransport = fn
}

// refreshSelfDomains re-applies the resolver's self-name set from the live
// settings, so a runtime domain change takes effect without a restart. A nil
// refresher (test harness) is a no-op.
func (ws *WebServer) refreshSelfDomains() {
	if ws.selfDomainsRefresh == nil {
		return
	}
	var tlsDomain, dotDomain string
	if ws.tlsSettings != nil {
		tlsDomain = ws.tlsSettings.Domain
		dotDomain = ws.tlsSettings.DoTDomain
	}
	subDomain := ""
	if ws.subSettings != nil {
		subDomain = ws.subSettings.Snapshot().Domain
	}
	ws.selfDomainsRefresh(tlsDomain, dotDomain, subDomain)
}

// SetCustomGroupService wires the named-custom-policy-group manager. Set by the
// daemon after construction, like the subscription and auth settings, so the
// zero WebServer used in the lighter tests carries no dependency on it.
func (ws *WebServer) SetCustomGroupService(s *service.CustomGroupService) {
	ws.customGroups = s
}

// SetAlertManager installs the alert evaluator and delivery manager.
func (ws *WebServer) SetAlertManager(m *service.AlertManager) {
	ws.alerts = m
}

// SetRelayRouter installs the live assignment map shared with the DNS handler.
func (ws *WebServer) SetRelayRouter(r *service.RelayRouter) {
	ws.relayRouter = r
}

// refreshRelayAssignments pushes a just-saved rules payload into the hot-path
// router. The agent snapshot is refreshed too, because an agent may have been
// enrolled or deleted between two rules saves.
func (ws *WebServer) refreshRelayAssignments(domainAgents, serviceAgents, domainServices map[string]string) {
	if ws.relayRouter == nil {
		return
	}
	if agents, err := ws.db.ListAgents(); err == nil {
		ws.relayRouter.SetAgents(agents)
	}
	ws.relayRouter.SetAssignments(domainAgents, serviceAgents, domainServices)
	ws.agentConfigChanged()
}

// refreshRelayAgents refreshes only the agent snapshot after enable/disable,
// enrolment or delete. Assignments did not change. It notifies catalogue
// waiters; the heartbeat path updates one agent instead so a routine beat does
// not wake every agent.
func (ws *WebServer) refreshRelayAgents() {
	if ws.relayRouter == nil {
		return
	}
	if agents, err := ws.db.ListAgents(); err == nil {
		ws.relayRouter.SetAgents(agents)
	}
	ws.agentConfigChanged()
}

// serverSettingsView is the shape of ServerSettings that leaves the process.
//
// The point of hashing the admin password is that the verifier stays where it is
// verified. Serialising it into every /api/config response put it in browser
// memory, in devtools, and in anything that caches a dashboard response — where
// a stored-XSS payload could lift it and crack it offline at leisure. The
// dashboard never had a use for it: it renders the username, and asks for a new
// password when admin_password_weak is set.
//
// api_key is deliberately still here. Unlike the password verifier it is a
// bearer credential the operator has to be able to read — the API page shows it,
// masked until clicked, and builds the copy-paste curl snippets from it — and
// there is no other route that hands it back.
type serverSettingsView struct {
	PublicIP          string `json:"public_ip"`
	PublicIPv6        string `json:"public_ipv6"`
	ProxyIPv6Enabled  bool   `json:"proxy_ipv6_enabled"`
	Country           string `json:"country"`
	BindHost          string `json:"bind_host"`
	WebPort           int    `json:"web_port"`
	PanelExposure     string `json:"panel_exposure,omitempty"`
	AdminUsername     string `json:"admin_username"`
	AdminPasswordWeak bool   `json:"admin_password_weak"`
	APIKey            string `json:"api_key"`
	APIBind           string `json:"api_bind"`
	// APIBindList is the multi-CIDR REST exposure rule (v3.1.0); when non-empty it
	// outranks APIBind. The settings page edits it and the REST gate reads it.
	APIBindList []string `json:"api_bind_list"`
	// SessionIdleMinutes is the live dashboard idle window (Phase D): the
	// settings card shows what is in force and POSTs a replacement.
	SessionIdleMinutes int `json:"session_idle_minutes"`
	// HideLANReverseLogs suppresses private reverse-DNS noise from the system log.
	HideLANReverseLogs bool `json:"hide_lan_reverse_logs"`
	// AdminPath is the hidden namespace the operator is logged into. It is a
	// locator, not a credential, and this is the authenticated operator's own
	// view of their server — the settings page has to display it for the
	// regenerate workflow to be usable at all. It still never reaches a public
	// page: /api/config sits entirely inside the admin namespace.
	AdminPath string `json:"admin_path"`
}

// settingsView snapshots the server settings for a response. The snapshot is
// taken under the settings lock so a concurrent change cannot be observed
// half-applied, and it deliberately carries no password verifier to copy.
func (ws *WebServer) settingsView() serverSettingsView {
	s := ws.settings.Snapshot()
	return serverSettingsView{
		PublicIP:           s.PublicIP,
		PublicIPv6:         s.PublicIPv6,
		ProxyIPv6Enabled:   s.ProxyIPv6Enabled,
		Country:            ws.countryOfServer(),
		BindHost:           s.BindHost,
		WebPort:            s.WebPort,
		PanelExposure:      s.PanelExposure,
		AdminUsername:      s.AdminUsername,
		AdminPasswordWeak:  s.AdminPasswordWeak,
		APIKey:             s.APIKey,
		APIBind:            s.APIBind,
		APIBindList:        s.APIBindList,
		SessionIdleMinutes: database.NormalizeSessionIdleMinutes(s.SessionIdleMinutes),
		HideLANReverseLogs: s.HideLANReverseLogs,
		AdminPath:          s.AdminPath,
	}
}

// spaLookup normalises a request path the way the dashboard's own router does before it
// is matched against the SPA route table.
//
// handleRouteFromURL in web/js/app.js reads the address bar as
//
//	pathname.toLowerCase().replace(/\/$/, '')
//
// so the front end has always treated /Clients and /clients/ as the clients tab. The
// server matched the raw path exactly, so both returned "404 page not found" — a trailing
// slash is one keystroke, and it is what a link written by hand or a proxy that normalises
// directories tends to produce.
//
// That snippet is an indented block rather than inline backticks because gofmt reformats
// doc comment prose and applies the TeX quoting convention to it, which rewrites a pair of
// straight single quotes into a closing typographic quote. Indented blocks are copied
// through untouched.
//
// Only the SPA table is looked up through here. Asset paths keep their original case and
// slash, because an embedded file name is matched exactly and /js/App.js is not /js/app.js.
func spaLookup(path string) string {
	p := strings.ToLower(path)
	if len(p) > 1 {
		p = strings.TrimSuffix(p, "/")
	}
	return p
}

// withRequestReadDeadline bounds how long a client may take to deliver a full
// request on the panel listener, closing the slow-body gap that ReadHeaderTimeout
// leaves open once the headers are parsed: after that a client can otherwise
// dribble a JSON body one byte at a time and hold a goroutine and a socket
// indefinitely on every decoding endpoint (/api/auth/login, /api/auth/unlock,
// the config writers).
//
// It is applied per request instead of as a server-wide ReadTimeout because the
// SSE stream (/api/stream/queries) deliberately holds its connection open and
// watches r.Context(): a server ReadTimeout would fire mid-stream, cancel that
// context, and kill the dashboard's live feed. The stream path is therefore
// exempt; every other request gets a 30s ceiling. Best-effort — a transport that
// cannot set the deadline (unlikely here) just keeps prior behaviour.
func (ws *WebServer) withRequestReadDeadline(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/stream/queries" {
			rc := http.NewResponseController(w)
			_ = rc.SetReadDeadline(time.Now().Add(30 * time.Second))
		}
		next.ServeHTTP(w, r)
	})
}

func (ws *WebServer) BuildHandler() http.Handler {
	inner := ws.buildAdminMux()

	// The public face of the panel. Everything the world may touch is matched
	// here by hand rather than by a mux, for one reason: the admin namespace is
	// not a fixed string. A ServeMux pins its patterns at registration time, so
	// a path generated at first install — and regenerable by an authenticated
	// operator while the daemon runs — cannot be a mux pattern without making
	// regeneration a restart. Routing on a per-request prefix read keeps the
	// boundary exact: the old namespace dies with the request that regenerated
	// the path, and nothing ever has to match "the path the server started with".
	//
	// The order is the security policy. Public routes are matched first and
	// explicitly; the admin prefix is matched after them; everything else —
	// including the /api/..., /home and /js/... routes this server answered at
	// the root for its whole life before v2.1 — falls through to the same plain
	// not-found a random path gets. There is no redirect from an old route to
	// the hidden one: a redirect would publish the path to whoever asked.
	return ws.withSecurityHeaders(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Clean the path exactly the way ServeMux would before matching it, so a
		// traversal such as /sub/../api/stats cannot smuggle a dot-segment past
		// the prefix checks and produce a redirect that rewrites the request into
		// the admin namespace one hop later. Unclean paths that survive cleaning
		// simply miss every match and are answered 404 like any other stranger.
		p := cleanRequestPath(r.URL.Path)

		// 1. Public root: the Matrix landing page (landing.go). Nothing about the
		//    panel is linked from here.
		if p == "/" {
			ws.serveLandingPage(w, r)
			return
		}

		// 2. Subscriber portal and 1-click registration, public by design. The
		//    token in the path is the credential; these must stay reachable
		//    without knowing anything about the admin namespace.
		if strings.HasPrefix(p, "/sub/") || strings.HasPrefix(p, "/ip/") || strings.HasPrefix(p, "/api/sub/") {
			inner.ServeHTTP(w, r)
			return
		}

		// 2.5 Liveness probe, deliberately unauthenticated and contentless.
		//
		// The container healthcheck used to hit the versioned API, which lives
		// under the generated admin path. That path is a locator an operator can
		// regenerate from the panel, so the check broke the moment it was rotated -
		// and the container was reported unhealthy while the resolver was fine. A
		// probe must not depend on a credential-shaped path, and it must not be able
		// to leak one: this answers "the HTTP stack is up" and nothing else.
		if p == "/healthz" {
			if r.Method != http.MethodGet && r.Method != http.MethodHead {
				w.Header().Set("Allow", "GET, HEAD")
				http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Cache-Control", "no-store")
			_, _ = w.Write([]byte(`{"status":"ok"}`))
			return
		}

		// 3. DNS-over-HTTPS, a service endpoint rather than a web page.
		if p == "/dns-query" && ws.dohHandler != nil {
			ws.dohHandler.ServeHTTP(w, r)
			return
		}

		// 4. The deliberately public asset namespace. The portal pages reference
		//    exactly two stylesheets/scripts by absolute path, and both CSS files
		//    self-host the fonts through /fonts/. These stay at the root so a
		//    subscriber's browser never needs the admin path; every dashboard
		//    asset (/js/app.js, /css/style.css, the vendored libraries) is
		//    reachable only below the admin prefix.
		if p == "/css/portal.css" || p == "/js/portal.js" || strings.HasPrefix(p, "/fonts/") {
			ws.staticHandler().ServeHTTP(w, r)
			return
		}

		// 5. The admin namespace below the generated path. /<p> and /<p>/dash
		//    redirect to the dashboard root for an operator who typed the bare
		//    path; /<p>/login serves the standalone sign-in document (Phase A):
		//    a self-contained page that never loads the dashboard bundle, so
		//    the whole admin front-end is no longer readable pre-auth. The
		//    retired /<p>/dash/login — which used to serve the full SPA shell
		//    with an overlay — redirects here, keeping older bookmarks alive
		//    without publishing anything the new page does not already show.
		//    /<p>/dash/ and below strip only the /dash segment and hit the SPA
		//    route table; every other admin URL strips the whole prefix and
		//    reaches the API and asset handlers. /<p>/api/v2/... lands on the
		//    versioned external API exactly as /api/v2/... used to sit at the
		//    root.
		ap := "/" + ws.adminPath()
		if p == ap || p == ap+"/dash" {
			http.Redirect(w, r, ap+"/dash/", http.StatusFound)
			return
		}
		if p == ap+"/login" {
			if !ws.staticHandler().serveLogin(w, r, ws.adminPath()) {
				http.Error(w, "login page not found", http.StatusNotFound)
			}
			return
		}
		if p == ap+"/dash/login" {
			http.Redirect(w, r, ap+"/login", http.StatusFound)
			return
		}
		if strings.HasPrefix(p, ap+"/dash/") {
			http.StripPrefix(ap+"/dash", inner).ServeHTTP(w, r)
			return
		}
		if strings.HasPrefix(p, ap+"/") {
			http.StripPrefix(ap, inner).ServeHTTP(w, r)
			return
		}

		// 6. Everything else. http.NotFound writes the same "404 page not found"
		//    body the inner mux would, so a wrong admin prefix and a random path
		//    are byte-for-byte indistinguishable.
		http.NotFound(w, r)
	}))
}

// cleanRequestPath mirrors net/http's own path cleaning: dot segments resolved,
// a trailing slash preserved, an empty path promoted to "/". Running it before
// the outer routing keeps the traversal behaviour a mux would have provided
// without giving the mux a chance to answer a cleaned path with a redirect that
// escapes the namespace the request originally named.
func cleanRequestPath(p string) string {
	if p == "" {
		return "/"
	}
	if p[0] != '/' {
		p = "/" + p
	}
	np := path.Clean(p)
	if p[len(p)-1] == '/' && np != "/" {
		np += "/"
	}
	return np
}

// adminPath returns the admin path segment in force right now, reading the
// settings each time so a regeneration takes effect on the next request. The
// fallback only exists for records that never had one generated; see the
// fallbackAdminPath field comment.
func (ws *WebServer) adminPath() string {
	if p := ws.settings.GetAdminPath(); p != "" {
		return p
	}
	ws.fallbackPathOnce.Do(func() {
		ws.fallbackAdminPath = GenerateAdminPath()
	})
	return ws.fallbackAdminPath
}

// AdminPath exposes the effective admin path for tests and the startup banner.
func (ws *WebServer) AdminPath() string {
	return ws.adminPath()
}

// buildAdminHandler is the admin namespace on its own, without the public
// routing layer: every /api/... route, the subscriber portal, DoH and the SPA
// mounted exactly where they lived before v2.1 moved the root. BuildHandler
// wraps this behind the generated admin prefix, and the test suite uses it
// directly so handler-level tests keep speaking the same URLs the handlers
// themselves match on.
func (ws *WebServer) buildAdminHandler() http.Handler {
	return ws.withSecurityHeaders(ws.buildAdminMux())
}

// subscriberSurface is the handler for the dedicated subscriber listener.
//
// The Subscription Portal setting advertises a port in every generated link
// (see subscriptionOrigin), and until this existed nothing ever listened on it:
// an operator who set a portal port handed their subscribers a URL that refused
// the connection. The record is a port the daemon is expected to serve, not a
// label for someone else's reverse proxy.
//
// The allow-list is the whole security model here, and it is deliberately a
// list of what IS served rather than what is not. The panel listener answers
// this same handler set behind the generated admin path; on a public port the
// admin namespace, every /api/... route, DoH and the SPA must be unreachable,
// so a request that does not match one of the four public prefixes gets the
// same bare 404 a stranger gets on the panel. In particular /api/sub/ is listed
// on its own rather than letting the /api/ prefix through, so adding an
// endpoint to the dashboard cannot silently widen this surface.
func (ws *WebServer) subscriberSurface() http.Handler {
	inner := ws.buildAdminMux()
	return ws.withSecurityHeaders(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p := cleanRequestPath(r.URL.Path)
		if strings.HasPrefix(p, "/sub/") ||
			strings.HasPrefix(p, "/ip/") ||
			strings.HasPrefix(p, "/api/sub/") ||
			p == "/css/portal.css" ||
			p == "/js/portal.js" ||
			strings.HasPrefix(p, "/fonts/") {
			inner.ServeHTTP(w, r)
			return
		}
		http.NotFound(w, r)
	}))
}

// BuildDoHHandler is the handler the DNS-over-HTTPS listener (the DoH port)
// serves. It is deliberately NOT BuildHandler.
//
// The DoH listener answered with the complete dashboard handler — the login
// page, the admin namespace, every /api route — so any network that could
// reach the DoH port could reach the panel's admin surface too, whether or
// not the operator thought of that port as exposed (Mantis v2.1.0 finding #1,
// re-confirmed unchanged by the v2.2.0 pass). The DoH listener serves exactly
// two things: the DoH endpoint itself, and the same public subscriber surface
// the portal links name. Everything else gets the bare 404 a stranger gets.
func (ws *WebServer) BuildDoHHandler() http.Handler {
	inner := ws.buildAdminMux()
	return ws.withSecurityHeaders(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p := cleanRequestPath(r.URL.Path)
		if p == "/dns-query" ||
			strings.HasPrefix(p, "/sub/") ||
			strings.HasPrefix(p, "/ip/") ||
			strings.HasPrefix(p, "/api/sub/") ||
			p == "/css/portal.css" ||
			p == "/js/portal.js" ||
			strings.HasPrefix(p, "/fonts/") {
			inner.ServeHTTP(w, r)
			return
		}
		http.NotFound(w, r)
	}))
}

// subscriberTLSConfig resolves the certificate the subscriber listener serves.
//
// TLS follows the panel listener, deliberately, because subscriptionOrigin()
// builds every generated link from that same flag: serving the portal over a
// scheme the links do not name would hand the subscriber a URL that fails the
// handshake. So a panel on plain HTTP means a plain-HTTP portal, and a panel on
// subscriberHTTPS reports whether the subscriber surface serves TLS. A
// distinct subscription domain is HTTPS by construction (its ACME pair
// exists before the domain can apply, so the links and the listener agree).
// "Distinct" mirrors the panel comparison, including the no-panel-domain
// case where an IP-named origin is the same origin the panel always used.
// Every other shape follows the panel's scheme.
func (ws *WebServer) subscriberHTTPS() bool {
	if ws.subSettings != nil {
		if d := strings.TrimSpace(ws.subSettings.GetDomain()); d != "" {
			panel := ws.effectivePanelDomain()
			if panel == "" {
				panel = ws.settings.GetPublicIP()
			}
			if panel == "" || !strings.EqualFold(d, panel) {
				return true
			}
		}
	}
	return ws.panelHTTPS()
}

// subscriberTLSConfig loads the certificate the subscriber listener serves.
//
// v2.2.0 precedence: a subscription domain distinct from the panel's is
// served by its ACME pair under certs/acme/<domain>/ — located from the
// live record, not from a form field, so the certificate always matches the
// name the links carry. A missing pair is a hard error rather than a
// fallback to the panel certificate: serving the panel's certificate for a
// foreign name is exactly the "Not Secure" the field report described. Any
// other shape (empty or panel-named domain) rides the panel pair as before.
func (ws *WebServer) subscriberTLSConfig() (*tls.Config, error) {
	if ws.subSettings == nil {
		return nil, nil
	}
	snap := ws.subSettings.Snapshot()
	certPath, keyPath := "", ""

	panel := ws.effectivePanelDomain()
	if panel == "" {
		panel = ws.settings.GetPublicIP()
	}
	if domain := strings.TrimSpace(snap.Domain); domain != "" && (panel == "" || !strings.EqualFold(domain, panel)) {
		cfg := ws.certConfig(database.CertPurposeSubscription)
		if cfg.CertPath != "" && cfg.KeyPath != "" {
			certPath, keyPath = cfg.CertPath, cfg.KeyPath
		} else {
			certName := strings.TrimSpace(cfg.CertName)
			if certName == "" {
				certName = domain
			}
			certName = strings.ReplaceAll(certName, "*", "_wildcard")
			certPath = filepath.Join(ws.acmeDir(), certName+".crt")
			keyPath = filepath.Join(ws.acmeDir(), certName+".key")
		}
		if err := validateConfiguredCertificate(cfg, certPath, keyPath, domain); err != nil {
			return nil, fmt.Errorf("the subscription domain %s has no valid certificate under %s — use Let's Encrypt beside the domain field (%w)", domain, ws.acmeDir(), err)
		}
	} else {
		if !ws.panelHTTPS() || ws.tlsSettings == nil {
			return nil, nil
		}
		certPath, keyPath = ws.tlsSettings.CertPath, ws.tlsSettings.KeyPath
	}
	if certPath == "" || keyPath == "" {
		return nil, fmt.Errorf("the subscriber listener needs a certificate: either reuse the panel's or issue one for the subscription domain")
	}
	cert, err := tls.LoadX509KeyPair(certPath, keyPath)
	if err != nil {
		return nil, fmt.Errorf("subscriber listener certificate could not be loaded: %w", err)
	}
	return &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS12}, nil
}

// panelCertificatePair resolves the certificate the PANEL listener serves.
//
// Precedence: the stored CertPath/KeyPath when they name a pair valid for the
// configured domain; otherwise the ACME pair for that domain under
// certs/acme/<domain>/; an error naming the fix when neither exists.
//
// The second step is the healing half of the v2.2.0 field report: renaming the
// panel domain saved the new name immediately (SetACME writes Domain/Email
// only) while the certificate swap ran as a best-effort background goroutine —
// so a rename whose issuance failed, or a restart in the window, left
// CertPath pointing at the OLD domain's pair while Domain named the new one,
// and every reader that trusted the stored path served a certificate browsers
// rejected as ERR_CERT_COMMON_NAME_INVALID. Resolving by the live domain —
// the same rule the subscription listener already used — makes the stale
// stored path harmless: the right pair is found where the ACME client puts
// it, with no write and no operator action.
func (ws *WebServer) panelCertificatePair() (string, string, error) {
	// Read the whole record under one lock. The fields are a set: Domain decides
	// which name the pair must cover, and CertPath/KeyPath are the pair. Reading
	// them through separate accessors let a concurrent SetCertPaths land between
	// the two reads, so the validator saw a domain from one moment and a pair
	// from another — and the race detector flagged the bare CertPath read
	// against the locked write. Snapshot is one locked copy of all of them.
	snap := ws.tlsSettings.Snapshot()
	domain := strings.TrimSpace(snap.Domain)
	if domain == "" {
		return "", "", fmt.Errorf("no panel domain is configured")
	}
	// The certificate-source record wins when it names a usable pair. This is
	// what makes a BYO or DNS-01 wildcard certificate survive a restart even
	// when the ACME directory does not contain a pair under the served name.
	cfg := ws.certConfig(database.CertPurposePanel)
	if cfg.CertPath != "" && cfg.KeyPath != "" {
		if err := validateConfiguredCertificate(cfg, cfg.CertPath, cfg.KeyPath, domain); err == nil {
			return cfg.CertPath, cfg.KeyPath, nil
		}
	}
	if snap.CertPath != "" && snap.KeyPath != "" {
		if err := ValidatePanelCertificate(snap.CertPath, snap.KeyPath, domain); err == nil {
			return snap.CertPath, snap.KeyPath, nil
		}
	}
	certName := strings.TrimSpace(cfg.CertName)
	if certName == "" {
		certName = domain
	}
	certName = strings.ReplaceAll(certName, "*", "_wildcard")
	certPath := filepath.Join(ws.acmeDir(), certName+".crt")
	keyPath := filepath.Join(ws.acmeDir(), certName+".key")
	if err := ValidatePanelCertificate(certPath, keyPath, domain); err == nil {
		return certPath, keyPath, nil
	}
	return "", "", fmt.Errorf("no valid certificate covers the panel domain %s — issue one with Let's Encrypt in the SSL settings (and check the domain's A record and port 80)", domain)
}

func (ws *WebServer) buildAdminMux() *http.ServeMux {
	mux := http.NewServeMux()

	// 1. Attach REST API v1
	ws.api.RegisterRoutes(mux)

	// 2. DNS-over-HTTPS (DoH) endpoint
	if ws.dohHandler != nil {
		mux.Handle("/dns-query", ws.dohHandler)
	}

	// 3. Real-time Server-Sent Events (SSE) log stream. These two are the only
	// routes that accept ?token=, because EventSource cannot set headers.
	mux.HandleFunc("/events/stream", ws.requireAuthStream(ws.stats.ServeSSE))
	mux.HandleFunc("/api/stream/queries", ws.requireAuthStream(ws.stats.ServeSSE))
	// The Clear button empties the daemon's ring too. A client-only clear was
	// undone by the next reconnect, which replayed the history the operator had
	// just dismissed; this is the write half of that button.
	mux.HandleFunc("/api/stream/clear", ws.requireAuth(ws.handleStreamClear))

	// 4. Shecan/Shelter style 1-Click IP auto-registration & Subscriber Portal (public by design)
	// Phase B: /sub/<token> is the read-only portal page; /ip/<token> is the
	// secret-gated registration API (POST) with a GET page explaining it; the
	// JSON overview keeps its old /api/sub/<token>[.]/sync shape for existing
	// bookmarks but no longer writes.
	// Phase B: /sub/<token> is the read-only portal page; /ip/<token> is the
	// secret-gated registration API (POST) whose GET serves an explainer page
	// for old bookmarks; the JSON overview keeps its /api/sub/<token> shape but
	// no longer writes.
	mux.HandleFunc("/sub/", ws.handleSubscriptionPage)
	mux.HandleFunc("/ip/", ws.handleRegisterIPAPI)
	mux.HandleFunc("/api/sub/", ws.handleSubDataAPI)

	// 5. Authentication & Config Endpoints
	mux.HandleFunc("/api/auth/login", ws.handleAuthLogin)
	mux.HandleFunc("/api/auth/logout", ws.requireAuth(ws.handleAuthLogout))
	// Phone pairing: minting and status are authenticated, exchange is ticket-gated.
	mux.HandleFunc("/api/auth/pair", ws.requireAuth(ws.handleAuthPairTicket))
	mux.HandleFunc("/api/auth/pair/status", ws.requireAuth(ws.handleAuthPairStatus))
	mux.HandleFunc("/api/auth/pair/exchange", ws.handleAuthPairExchange)
	// Unlock keeps the master-key path (requireAuthWithMasterKey): it is the
	// lockout RECOVERY route — the operator who fat-fingers the dashboard five
	// times reaches it through the root-local TUI, whose control client has no
	// dashboard session. Everything else on this mux refuses the REST key
	// (v2.2.0 scoping); a recovery route that refused its only caller would
	// make the lockout permanent short of an SSH restart.
	mux.HandleFunc("/api/auth/unlock", ws.requireAuthWithMasterKey(ws.handleAuthUnlock))
	mux.HandleFunc("/api/auth/me", ws.requireAuth(ws.handleAuthMe))
	mux.HandleFunc("/api/config", ws.requireAuth(ws.handleConfig))
	mux.HandleFunc("/api/config/export", ws.requireAuth(ws.handleConfigExport))
	mux.HandleFunc("/api/config/rules", ws.requireAuth(ws.handleConfigRules))
	mux.HandleFunc("/api/config/access", ws.requireAuth(ws.handleConfigAccess))
	mux.HandleFunc("/api/config/server", ws.requireAuth(ws.handleConfigServer))
	// Self-update (v2.6): check the main-branch version, apply a verified update,
	// and poll its progress. All admin-gated.
	mux.HandleFunc("/api/update/check", ws.requireAuth(ws.handleUpdateCheck))
	mux.HandleFunc("/api/update/apply", ws.requireAuth(ws.handleUpdateApply))
	mux.HandleFunc("/api/update/status", ws.requireAuth(ws.handleUpdateStatus))
	mux.HandleFunc("/api/update/mode", ws.requireAuth(ws.handleUpdateMode))

	// Prometheus scrape surface. The master REST key (or a live dashboard
	// session) may read it; unlike the dashboard routes, the API key is accepted
	// because a scraper has no browser session to present.
	mux.HandleFunc("/api/metrics", ws.requireAuthWithMasterKey(ws.handleMetrics))

	// 6. Internal Dashboard Ajax APIs (all authenticated)
	mux.HandleFunc("/api/icons/search", ws.requireAuth(ws.handleIconSearch))
	mux.HandleFunc("/api/dashboard/layout", ws.requireAuth(ws.handleDashboardLayout))
	mux.HandleFunc("/api/onboarding", ws.requireAuth(ws.handleOnboarding))
	// Relay agents: panel routes require an admin session, the agent-facing
	// routes require an agent key. They intentionally share no middleware.
	mux.HandleFunc("/api/agents", ws.requireAuth(ws.handleAgents))
	mux.HandleFunc("/api/agents/", ws.requireAuth(ws.handleAgentByID))
	mux.HandleFunc("/api/egresses", ws.requireAuth(ws.handleEgresses))
	mux.HandleFunc("/api/egresses/", ws.requireAuth(ws.handleEgressByID))
	mux.HandleFunc("/api/engine", ws.requireAuth(ws.handleEngine))
	mux.HandleFunc("/api/explain", ws.requireAuth(ws.handleExplain))
	mux.HandleFunc("/api/tools/check", ws.requireAuth(ws.handleToolsCheck))
	mux.HandleFunc("/api/tools/dns", ws.requireAuth(ws.handleToolsDNS))
	mux.HandleFunc("/api/tools/whois", ws.requireAuth(ws.handleToolsWhois))
	mux.HandleFunc("/api/query-log", ws.requireAuth(ws.handleQueryLog))
	mux.HandleFunc("/api/query-log/settings", ws.requireAuth(ws.handleQueryLogSettings))
	mux.HandleFunc("/api/query-log/export", ws.requireAuth(ws.handleQueryLogExport))
	mux.HandleFunc("/api/query-log/clear", ws.requireAuth(ws.handleQueryLogClear))
	mux.HandleFunc("/api/alerts", ws.requireAuth(ws.handleAlerts))
	mux.HandleFunc("/api/alerts/test", ws.requireAuth(ws.handleAlertsTest))
	mux.HandleFunc("/api/relay-mode", ws.requireAuth(ws.handleRelayMode))
	mux.HandleFunc("/api/relay-mode/global", ws.requireAuth(ws.handleRelayModeGlobal))
	mux.HandleFunc("/api/relay-mode/", ws.requireAuth(ws.handleRelayModeByID))
	mux.HandleFunc("/api/relay-mode/test", ws.requireAuth(ws.handleRelayModeTest))
	mux.HandleFunc("/api/system-log", ws.requireAuth(ws.handleSystemLog))
	mux.HandleFunc("/api/system-log/export", ws.requireAuth(ws.handleSystemLogExport))
	mux.HandleFunc("/agent/enrol", ws.handleAgentEnrol)
	mux.HandleFunc("/agent/catalogue", ws.handleAgentCatalogue)
	mux.HandleFunc("/agent/heartbeat", ws.handleAgentHeartbeat)
	mux.HandleFunc("/api/diagnostics/run", ws.requireAuth(ws.handleDiagnosticsRun))
	mux.HandleFunc("/api/diagnostics/targets", ws.requireAuth(ws.handleDiagnosticsTargets))
	mux.HandleFunc("/api/stats", ws.requireAuth(ws.handleStats))
	mux.HandleFunc("/api/stream/recent", ws.requireAuth(ws.handleStreamRecent))
	mux.HandleFunc("/api/stats/settings", ws.requireAuth(ws.handleStatsSettings))
	mux.HandleFunc("/api/filtering", ws.requireAuth(ws.handleFiltering))
	mux.HandleFunc("/api/filtering/settings", ws.requireAuth(ws.handleFilteringSettings))
	mux.HandleFunc("/api/filtering/refresh", ws.requireAuth(ws.handleFilteringRefresh))
	mux.HandleFunc("/api/filtering/presets", ws.requireAuth(ws.handleFilteringPresets))
	mux.HandleFunc("/api/filtering/lists", ws.requireAuth(ws.handleFilterLists))
	mux.HandleFunc("/api/filter/test", ws.requireAuth(ws.handleFilterTest))
	mux.HandleFunc("/api/filtering/lists/", ws.requireAuth(ws.handleFilterListItem))
	mux.HandleFunc("/api/filtering/profiles", ws.requireAuth(ws.handleFilterProfiles))
	mux.HandleFunc("/api/filtering/profiles/delete", ws.requireAuth(ws.handleFilterProfileDelete))
	mux.HandleFunc("/api/filtering/allowlist/import", ws.requireAuth(ws.handleAllowlistImport))
	mux.HandleFunc("/api/filtering/allowlist/delete", ws.requireAuth(ws.handleAllowlistSourceDelete))
	mux.HandleFunc("/api/filtering/allowlist/toggle", ws.requireAuth(ws.handleAllowlistSourceToggle))
	mux.HandleFunc("/api/migrate/analyze", ws.requireAuth(ws.handleMigrateAnalyze))
	mux.HandleFunc("/api/migrate/apply", ws.requireAuth(ws.handleMigrateApply))
	mux.HandleFunc("/api/migrate/undo", ws.requireAuth(ws.handleMigrateUndo))
	mux.HandleFunc("/api/migrate/report", ws.requireAuth(ws.handleMigrateReport))
	mux.HandleFunc("/api/clients", ws.requireAuth(ws.agentMutation(ws.handleClients)))
	mux.HandleFunc("/api/clients/qr", ws.requireAuth(ws.handleClientQR))
	mux.HandleFunc("/api/clients/query_counts", ws.requireAuth(ws.handleClientsQueryCounts))
	mux.HandleFunc("/api/clients/devices", ws.requireAuth(ws.handleClientDevices))
	mux.HandleFunc("/api/clients/device_name", ws.requireAuth(ws.handleClientDeviceName))
	mux.HandleFunc("/api/clients/device_profile", ws.requireAuth(ws.handleClientDeviceProfile))
	mux.HandleFunc("/api/clients/device_kind", ws.requireAuth(ws.handleClientDeviceKind))
	mux.HandleFunc("/api/clients/icon", ws.requireAuth(ws.handleClientIcon))
	mux.HandleFunc("/api/clients/add", ws.requireAuth(ws.agentMutation(ws.handleClientsAdd)))
	mux.HandleFunc("/api/clients/delete", ws.requireAuth(ws.agentMutation(ws.handleClientsDelete)))
	mux.HandleFunc("/api/clients/add_ip", ws.requireAuth(ws.agentMutation(ws.handleClientsAddIP)))
	mux.HandleFunc("/api/clients/assign_ip", ws.requireAuth(ws.agentMutation(ws.handleClientsAssignIP)))
	mux.HandleFunc("/api/clients/remove_ip", ws.requireAuth(ws.agentMutation(ws.handleClientsRemoveIP)))
	mux.HandleFunc("/api/clients/renew", ws.requireAuth(ws.agentMutation(ws.handleClientsRenew)))
	mux.HandleFunc("/api/clients/toggle", ws.requireAuth(ws.agentMutation(ws.handleClientsToggle)))
	mux.HandleFunc("/api/access/mode", ws.requireAuth(ws.handleAccessMode))
	mux.HandleFunc("/api/clients/", ws.requireAuth(ws.agentMutation(ws.handleClientAction)))
	mux.HandleFunc("/api/policies", ws.requireAuth(ws.handlePolicies))
	mux.HandleFunc("/api/custom-groups", ws.requireAuth(ws.handleCustomGroups))
	mux.HandleFunc("/api/custom-groups/", ws.requireAuth(ws.handleCustomGroupByID))
	mux.HandleFunc("/api/cache/flush", ws.requireAuth(ws.handleFlushCache))
	mux.HandleFunc("/api/settings", ws.requireAuth(ws.handleSettings))
	mux.HandleFunc("/api/settings/regenerate-api-key", ws.requireAuth(ws.handleRegenerateAPIKey))
	mux.HandleFunc("/api/settings/regenerate-admin-path", ws.requireAuth(ws.handleRegenerateAdminPath))
	mux.HandleFunc("/api/settings/subscription", ws.requireAuth(ws.handleSubscriptionSettings))
	mux.HandleFunc("/api/settings/geoip", ws.requireAuth(ws.handleGeoIPStatus))
	mux.HandleFunc("/api/settings/geoip/update", ws.requireAuth(ws.handleGeoIPUpdate))
	mux.HandleFunc("/api/auth/2fa/status", ws.requireAuth(ws.handleAuth2FAStatus))
	mux.HandleFunc("/api/auth/2fa/setup", ws.requireAuth(ws.handleAuth2FASetup))
	mux.HandleFunc("/api/auth/2fa/enable", ws.requireAuth(ws.handleAuth2FAEnable))
	mux.HandleFunc("/api/auth/2fa/disable", ws.requireAuth(ws.handleAuth2FADisable))
	mux.HandleFunc("/api/auth/2fa/cancel", ws.requireAuth(ws.handleAuth2FACancel))
	mux.HandleFunc("/api/auth/sse-ticket", ws.requireAuth(ws.handleSSETicket))
	mux.HandleFunc("/api/benchmark", ws.requireAuth(ws.handleBenchmark))
	mux.HandleFunc("/api/upstreams/presets", ws.requireAuth(ws.handleUpstreamPresets))
	mux.HandleFunc("/api/upstreams/add", ws.requireAuth(ws.handleUpstreamsAdd))
	mux.HandleFunc("/api/settings/resolution", ws.requireAuth(ws.handleResolutionSettings))
	mux.HandleFunc("/api/settings/resolution/run-adaptive", ws.requireAuth(ws.handleResolutionAdaptiveRun))
	mux.HandleFunc("/api/settings/dnssec", ws.requireAuth(ws.handleDNSSECSettings))
	mux.HandleFunc("/api/settings/transports", ws.requireAuth(ws.handleTransportSettings))
	mux.HandleFunc("/api/settings/proxy-leak", ws.requireAuth(ws.handleProxyLeakSettings))
	mux.HandleFunc("/api/upstreams/delete", ws.requireAuth(ws.handleUpstreamsDelete))
	mux.HandleFunc("/api/tls/issue", ws.requireAuth(ws.handleTLSSettings))
	mux.HandleFunc("/api/tls/cert", ws.requireAuth(ws.handleTLSCert))
	mux.HandleFunc("/api/tls/auto-renew", ws.requireAuth(ws.handleTLSAutoRenew))
	mux.HandleFunc("/api/tls/acme/status", ws.requireAuth(ws.handleACMEStatus))

	// 7. Embedded Offline SPA Static Assets & Clean Routes
	//
	// staticServer replaces http.FileServer here. FileServer cannot produce a
	// validator for an embedded file — embed.FS reports a zero modification time,
	// ServeContent omits Last-Modified for it, and no ETag is generated — so every
	// reload of the panel re-downloaded every asset in full and uncompressed. The
	// replacement hashes and gzips each file once at startup.
	//
	// Since v2.1 Phase 3 this mux lives below the generated admin prefix: the SPA
	// is mounted at /<admin-path>/dash/... and everything else at
	// /<admin-path>/..., so the paths matched here are the prefix-stripped forms
	// (see BuildHandler). "/" inside this mux is the dashboard document itself,
	// not the public root — the landing page lives outside, on the bare "/".
	assets := ws.staticHandler()
	spaHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Clean SPA direct routes. These are the paths the dashboard's own router
		// owns; a browser that lands on one directly, or reloads on one, must get
		// index.html rather than a 404, and the JS then renders the right tab.
		//
		// This set has to be exactly the key set of routeTabs in web/js/app.js, and
		// three keys used to be missing from it: /policy, /stream and /connect, the
		// aliases the front-end router accepts alongside /rules, /logs and /guide.
		// Typing or bookmarking one of those three returned "404 page not found",
		// even though the JS would have rendered the right tab had it ever been
		// handed index.html. Nothing pushes them — switchTab pushes the tabRoutes
		// value — so the only way to reach one is by hand, which is exactly the case
		// nobody clicks through while testing. dashboardRoutesMatchSPARoutes in
		// dashboard_ids_test.go now fails if the two lists drift again.
		//
		// "/" is in the table on purpose here: after the admin prefix and the /dash
		// segment are stripped, "/" is /<admin-path>/dash/, the dashboard document
		// an operator who follows the login link actually asked for.
		spaRoutes := map[string]bool{
			"/":           true,
			"/dashboard":  true,
			"/panel":      true,
			"/home":       true,
			"/proxied":    true,
			"/filters":    true,
			"/clients":    true,
			"/rules":      true,
			"/policy":     true,
			"/logs":       true,
			"/stream":     true,
			"/system-log": true,
			"/agents":     true,
			"/tools":      true,
			"/api":        true,
			"/resolvers":  true,
			"/settings":   true,
			"/guide":      true,
			"/connect":    true,
			// /login is the address the plan names for the hidden sign-in page and
			// the one the regeneration flow sends the operator to. There is no
			// separate login document: unauthenticated, the dashboard shell shows
			// the sign-in overlay on any tab, so /login renders that shell.
			"/login": true,
		}

		if spaRoutes[spaLookup(r.URL.Path)] {
			if r.Method != http.MethodGet && r.Method != http.MethodHead {
				w.Header().Set("Allow", "GET, HEAD")
				http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
				return
			}
			// The shell is served only to an authenticated navigation. /login is
			// the one exception — it is the page an unauthenticated operator is
			// meant to reach — and it renders the standalone sign-in document, not
			// the dashboard bundle. Every other SPA route redirects to /login when
			// the document-gate cookie is missing or dead, so the dashboard shell
			// never reaches an unauthenticated browser and there is no pre-auth
			// flash of panel content.
			if spaLookup(r.URL.Path) != "/login" && !ws.documentSessionValid(r) {
				http.Redirect(w, r, "/"+ws.adminPath()+"/login", http.StatusFound)
				return
			}
			if !assets.serveIndex(w, r, ws.adminPath()) {
				http.Error(w, "index.html not found", http.StatusNotFound)
			}
			return
		}

		// Static assets
		assets.ServeHTTP(w, r)
	})

	mux.Handle("/", spaHandler)
	return mux
}

// maxRequestBody bounds every request body this server accepts. 1 MiB is the figure
// the REST API and the login handler already used by hand, and it is far more than
// any dashboard payload needs: the largest of them is the rules blob, and 1 MiB holds
// some tens of thousands of domains.
const maxRequestBody = 1 << 20

// withSecurityHeaders is the outer middleware every response passes through,
// public and admin alike. It used to wrap the single root mux; since v2.1 it
// wraps both layers (the public router and the admin namespace) so a response
// cannot lose the headers by being routed differently.
func (ws *WebServer) withSecurityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Frame-Options", "DENY")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("X-XSS-Protection", "1; mode=block")
		w.Header().Set("Referrer-Policy", "strict-origin-when-cross-origin")
		// HSTS only on a request that actually arrived over TLS. It must never be
		// sent on the plain HTTP listener: a browser that records the policy from
		// an http:// response upgrades every future visit to https://, so a host
		// still served over HTTP for a reason would be locked out. Preload and
		// includeSubDomains are deliberately absent — both change behaviour for
		// every subdomain and are an explicit deployment decision, not a default.
		if r.TLS != nil {
			w.Header().Set("Strict-Transport-Security", "max-age=31536000")
		}
		w.Header().Set("Content-Security-Policy", ws.cspFor(r))
		// Default every dynamic response to uncacheable and unindexable, and let the
		// two kinds of response that want otherwise say so themselves.
		//
		// Without a Cache-Control header a cache is free to store a 200 on its own
		// heuristics, and what this server returns is a client list, a settings blob,
		// or a subscriber's IP, UUID, token and quota. The portal is the sharp case:
		// it is plain http on a VPS address, opened from mobile networks where a
		// transparent proxy in the path is routine, so a stored copy is one
		// subscriber's account page handed to whoever requests that URL next.
		//
		// X-Robots-Tag is the same argument for crawlers. A subscription URL *is* the
		// credential, so indexing one publishes it; the portal page also carries a
		// <meta name="robots">, but the JSON endpoint cannot, and a crawler that only
		// reads headers never sees the meta tag anyway.
		//
		// staticServer.write overwrites Cache-Control with "no-cache" for embedded
		// assets, which is what keeps /css/portal.css and /js/portal.js revalidating
		// into 304s instead of being re-sent on every visit. Handler-set values win
		// because this middleware runs first.
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("X-Robots-Tag", "noindex, nofollow")

		// Every request body on every route is bounded here rather than in each
		// handler. Fifteen decoders in this package read r.Body with no limit at all,
		// and an unbounded decode is one request away from an allocation the size of
		// whatever the sender feels like sending: json.Decode on a 4 GB string field
		// allocates 4 GB, and the process that dies for it is the resolver. Being
		// authenticated is not a defence — the caller holding a session token is
		// exactly the caller those handlers are reachable by.
		//
		// One wrap in the middleware rather than fifteen written by hand, because a
		// per-handler cap is a thing to forget in the sixteenth handler. A handler
		// that wants a tighter bound still sets its own — handleSettings uses 64 KiB —
		// and wrapping an already-wrapped body simply leaves the tighter limit in
		// force. An oversized body then fails that handler's own decode and comes back
		// as its 400, which is why no route needs to learn about this.
		r.Body = http.MaxBytesReader(w, r.Body, maxRequestBody)

		next.ServeHTTP(w, r)
	})
}

// contentSecurityPolicy is built in csp.go: it is the base policy plus the
// SHA-256 of every inline script in the served dashboard document. script-src no
// longer carries 'unsafe-inline', so an injected <script> is refused even if it
// reaches the markup. login.html is hashed per admin path in serveLogin because
// its block contains the spliced namespace.
//
// It applies to the portal too, which is worth stating because the portal is the
// one page served to a stranger: a subscription URL is public by construction, so
// /sub/, /ip/ and /api/sub/ are the routes an attacker can reach without
// credentials.
//
// connect-src includes ws:/wss: because the log stream may be upgraded from SSE.
// frame-ancestors duplicates X-Frame-Options for browsers that dropped the latter.

// cspFor returns the response's Content-Security-Policy. It is the static policy
// above, with one portal-specific widening: when the operator's custom portal
// theme comes from a URL source, the stylesheet is a cross-origin <link>, which
// style-src 'self' would silently block — the v2.4 source never loaded a single
// byte. The configured origin is appended on the portal routes only, so the
// dashboard and the API keep the strict static policy (v2.7 fix).
func (ws *WebServer) cspFor(r *http.Request) string {
	p := r.URL.Path
	isPortalPage := strings.HasPrefix(p, "/sub/") || strings.HasPrefix(p, "/ip/") ||
		strings.HasPrefix(p, "/api/sub/") || p == "/sub" || p == "/ip"
	if !isPortalPage {
		return contentSecurityPolicy
	}
	origin := ws.portalThemeStyleOrigin()
	if origin == "" {
		return contentSecurityPolicy
	}
	return strings.Replace(contentSecurityPolicy,
		"style-src 'self' 'unsafe-inline';",
		"style-src 'self' 'unsafe-inline' "+origin+";", 1)
}

// portalThemeStyleOrigin returns the scheme://host of the operator's configured
// theme CSS URL, or "" when the theme is not URL-sourced. Read from a snapshot,
// so a live settings save cannot race the header build.
func (ws *WebServer) portalThemeStyleOrigin() string {
	if ws.subSettings == nil {
		return ""
	}
	snap := ws.subSettings.Snapshot()
	if snap.ThemeCSSSource != "url" || snap.ThemeCSSURL == "" {
		return ""
	}
	u, err := url.Parse(snap.ThemeCSSURL)
	if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
		return ""
	}
	return u.Scheme + "://" + u.Host
}

// panelListenAddress is the exposure policy in one place: where the dashboard
// binds for a given domain and wizard choice.
//
//   - No domain and no deliberate choice: loopback only (the v2.1.0 policy).
//   - A panel domain: dual-stack wildcard, because the certificate makes it
//     HTTPS and a v6-only visitor to a v4-only bind gets connection refused.
//   - Public HTTP chosen in the first-run wizard: the same wildcard, over plain
//     HTTP, and Start logs a standing warning.
//
// An explicit BindHost other than 0.0.0.0 is always honoured.
func panelListenAddress(domain string, settings *database.ServerSettings) (addr string, publicHTTP bool) {
	if settings == nil {
		return "127.0.0.1:0", false
	}
	publicHTTP = domain == "" && settings.PanelExposure == "public-http"
	bindHost := settings.BindHost
	if (domain != "" || publicHTTP) && (bindHost == "" || bindHost == "0.0.0.0") {
		// Dual-stack on the wildcard: "::" accepts IPv4 and IPv6.
		bindHost = "::"
	}
	addr = net.JoinHostPort(bindHost, strconv.Itoa(settings.WebPort))
	if domain == "" && !publicHTTP {
		addr = fmt.Sprintf("127.0.0.1:%d", settings.WebPort)
	}
	return addr, publicHTTP
}

func (ws *WebServer) Start() error {
	// Panel exposure policy (v2.1.0 remediation, installer contract): the
	// dashboard is an ADMIN surface and must not be reachable as a bare
	// IP:port over plain HTTP.
	//   - A configured domain → the panel serves HTTPS (forced here, so a
	//     config that only names the domain cannot accidentally come up as
	//     http://panel) and binds the configured address.
	//   - No domain → the panel FAILS CLOSED to loopback only: the operator
	//     can still reach it via an SSH tunnel on the same box, but the
	//     internet cannot open an unencrypted login page on the VPS IP.
	domain := ""
	if ws.tlsSettings != nil {
		domain = strings.TrimSpace(ws.tlsSettings.GetDomain())
	}
	if domain != "" {
		ws.tlsSettings.PanelHTTPS = true
	}
	// The first-run wizard can deliberately choose public HTTP. That is the one
	// documented exception to the loopback-only policy; a configured domain still
	// forces HTTPS, and an install that never ran the wizard keeps the old
	// fail-closed behaviour.
	https := domain != "" && ws.tlsSettings != nil && ws.tlsSettings.PanelHTTPS
	addr, publicHTTP := panelListenAddress(domain, ws.settings)
	if domain == "" && !publicHTTP {
		log.Printf("[Web] SECURITY: no panel domain configured — the dashboard is bound to %s (loopback only). "+
			"Reach it via an SSH tunnel (ssh -L %d:127.0.0.1:%d user@server) or set the panel domain to expose HTTPS.",
			addr, ws.settings.WebPort, ws.settings.WebPort)
	}
	if publicHTTP {
		log.Printf("[Web] WARNING: the dashboard is exposed over plain HTTP on %s because the first-run wizard chose it. "+
			"Add a panel domain and certificate in Settings to switch to HTTPS.", addr)
	}

	// serverCtx is cancelled by Stop() (v2.1.0 B-22 remediation). http.Server.
	// Shutdown does not cancel active request contexts, and the SSE loop's only
	// other exit was client disconnect — so a daemon stop with a panel open
	// burned the whole drain timeout and abandoned the stream. Cancelling the
	// base context reaches every handler's r.Context(), and the SSE loop
	// returns on it immediately.
	serverCtx, stopServerCtx := context.WithCancel(context.Background())
	ws.stopServerCtx = stopServerCtx
	ws.httpServer = &http.Server{
		Addr:              addr,
		Handler:           ws.withRequestReadDeadline(ws.BuildHandler()),
		ReadHeaderTimeout: 10 * time.Second,
		// WriteTimeout must stay 0: the SSE event stream (/api/stream/queries)
		// holds connections open indefinitely and would be killed by a
		// short write deadline every few seconds.
		WriteTimeout: 0,
		IdleTimeout:  60 * time.Second,
		BaseContext:  func(net.Listener) context.Context { return serverCtx },
	}

	scheme := "http"
	if https {
		// Fail closed. When HTTPS is required, a certificate that cannot load,
		// does not match its key, is not currently usable, or does not cover the
		// configured domain must stop the daemon rather than serve a panel that
		// no modern browser will accept. The error propagates to main, which in
		// service mode logs it as a fatal startup failure.
		// Fail closed. When HTTPS is required, a certificate that cannot load,
		// does not match its key, is not currently usable, does not cover the
		// configured domain, or is self-signed must stop the daemon rather
		// than serve a panel that no modern browser will accept. The error
		// propagates to main, which in service mode logs it as a fatal startup
		// failure.
		if err := ValidatePanelCertificate(ws.tlsSettings.CertPath, ws.tlsSettings.KeyPath, ws.tlsSettings.GetDomain()); err != nil {
			// The stored pair no longer covers the domain (a rename whose
			// issuance never landed). The resolver checks the ACME pair for
			// the live domain before failing: a rename back to a previously
			// issued name — or the window after a fresh issue — boots straight
			// to the right certificate instead of failing closed here.
			resolvedCert, resolvedKey, resErr := ws.panelCertificatePair()
			if resErr != nil {
				return fmt.Errorf("panel HTTPS certificate is not usable: %w — verify the domain's A record points here and port 80 is reachable, then use Dashboard → Settings → Issue SSL (the built-in ACME client); a self-signed fallback is never served for a configured domain", err)
			}
			ws.tlsSettings.CertPath, ws.tlsSettings.KeyPath = resolvedCert, resolvedKey
		}
		cert, err := tls.LoadX509KeyPair(ws.tlsSettings.CertPath, ws.tlsSettings.KeyPath)
		if err != nil {
			return fmt.Errorf("panel HTTPS certificate could not be loaded: %w", err)
		}
		// v2.2.0: handshakes go through the hot-swappable holder instead of a
		// static pair, so the embedded ACME renewal promotes a new certificate
		// without restarting the daemon. The pair loaded here is only the
		// initial one the holder was primed with — same file, same validator.
		ws.certHolderMu.Lock()
		if ws.certHolder == nil {
			ws.certHolder = newCertHolder(&cert)
		}
		holder := ws.certHolder
		ws.certHolderMu.Unlock()
		ws.httpServer.TLSConfig = &tls.Config{
			GetCertificate: holder.GetCertificate,
			MinVersion:     tls.VersionTLS12,
			// Serve the panel over HTTP/1.1 only. The live-log stream
			// (/api/stream/queries) holds one response open for the whole
			// dashboard session, and an HTTP/2 connection — or an h2-capable
			// intermediary in front of the panel — resets such long-lived
			// streams (RST_STREAM/GOAWAY) far more readily than HTTP/1.1,
			// surfacing in the browser as ERR_HTTP2_PROTOCOL_ERROR. The panel
			// is a low-traffic admin UI, so the multiplexing HTTP/2 offers
			// buys nothing here and the reset class it introduces costs the
			// live feed. Pinning NextProtos to http/1.1 makes the negotiation
			// explicit and stable.
			NextProtos: []string{"http/1.1"},
		}
		scheme = "https"
	}

	// Bind the panel listener synchronously. Binding inside the serving goroutine
	// would turn a port conflict into a log line from a goroutine that is already
	// dead, and it would leave the caller holding a Start that "succeeded" with no
	// listener. Binding here means a conflict is a Start error, and it means the
	// port is actually accepting connections by the time Start returns.
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return fmt.Errorf("panel listener: %w", err)
	}

	// The redirect listener is strictly additional: it answers plain HTTP with a
	// one-hop redirect to the HTTPS panel. Zero leaves it unbound. Its listener is
	// likewise bound here, so a conflict on the redirect port is a Start error and
	// does not leave the panel up with no way to reach it over plain HTTP.
	var redirLn net.Listener
	if https && ws.tlsSettings.RedirectPort > 0 {
		redirAddr := fmt.Sprintf("%s:%d", ws.settings.BindHost, ws.tlsSettings.RedirectPort)
		if ws.settings.BindHost == "" {
			redirAddr = fmt.Sprintf("0.0.0.0:%d", ws.tlsSettings.RedirectPort)
		}
		redirLn, err = net.Listen("tcp", redirAddr)
		if err != nil {
			_ = ln.Close()
			return fmt.Errorf("redirect listener: %w", err)
		}
		ws.redirectServer = &http.Server{
			Addr:              redirAddr,
			Handler:           http.HandlerFunc(ws.handleHTTPSRedirect),
			ReadHeaderTimeout: 10 * time.Second,
			// ReadTimeout bounds the whole request: this listener has no SSE stream
			// to keep open, so a slow-body client cannot pin a connection here.
			ReadTimeout: 30 * time.Second,
			IdleTimeout: 60 * time.Second,
		}
	}

	// The URL must be the live one (v2.1.0 B-21 remediation): printing the
	// retired /dashboard route sent a freshly started operator to a 404 their
	// own daemon produced.
	log.Printf("[Web] %s Dashboard running at %s://%s/%s/dash/", strings.ToUpper(scheme), scheme, addr, ws.adminPath())
	if https {
		go func() {
			if err := ws.httpServer.ServeTLS(ln, "", ""); err != nil && err != http.ErrServerClosed {
				log.Printf("[Web] Server error: %v", err)
			}
		}()
	} else {
		go func() {
			if err := ws.httpServer.Serve(ln); err != nil && err != http.ErrServerClosed {
				log.Printf("[Web] Server error: %v", err)
			}
		}()
	}

	if ws.redirectServer != nil {
		go func() {
			if err := ws.redirectServer.Serve(redirLn); err != nil && err != http.ErrServerClosed {
				log.Printf("[Web] HTTP redirect listener error: %v", err)
			}
		}()
	}

	// The dedicated subscriber listener. Before this existed the Subscription
	// Portal's port field only changed the text of the links it generated, so an
	// operator who set a portal port published a URL nothing answered on. The
	// panel listener already serves these routes below its admin prefix, so the
	// second listener is bound only when the record asks for a port the panel is
	// not already on — same port means the panel is the subscriber surface, and
	// rebinding it here would fail the start for no gain.
	//
	// A bind failure is fatal rather than logged. The operator has just told the
	// daemon to serve subscribers on that port, and links naming it are already
	// being handed out; coming up without it would quietly re-create the dead
	// link this listener exists to fix.
	if err := ws.bindSubscriberListener(serverCtx, true); err != nil {
		_ = ln.Close()
		if redirLn != nil {
			_ = redirLn.Close()
		}
		return err
	}

	return nil
}

// failSubscriberBind is the failure path shared by every bind attempt: at
// startup the error stops the daemon (the operator asked for this listener and
// silent absence is the bug), and on a live save the record is already
// persisted so the conflict is reported to the operator instead.
func failSubscriberBind(fatal bool, err error) error {
	if fatal {
		return err
	}
	log.Printf("[Web] Subscriber portal listener could not be started: %v", err)
	return err
}

// bindSubscriberListener (re)binds the dedicated subscriber listener so it
// matches the current subscription record. It is called once from Start and
// again after every save of the Subscription Portal settings, which is what
// makes the port field take effect without a restart.
func (ws *WebServer) bindSubscriberListener(ctx context.Context, fatal bool) error {
	ws.subListenMu.Lock()
	defer ws.subListenMu.Unlock()

	if ws.subSettings == nil || !ws.subSettings.IsEnabled() {
		// Disabled: the dedicated listener is not wanted, so the old one is
		// retired here rather than after the early return below.
		if ws.subServer != nil {
			shutdownCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			_ = ws.subServer.Shutdown(shutdownCtx)
			cancel()
			ws.subServer = nil
		}
		return nil
	}
	subPort := ws.subSettings.GetPort()
	if subPort <= 0 || subPort == ws.settings.WebPort {
		// Zero means "the panel's own port", which the panel already serves.
		return nil
	}

	subAddr := fmt.Sprintf("%s:%d", ws.settings.BindHost, subPort)
	if ws.settings.BindHost == "" {
		subAddr = fmt.Sprintf("0.0.0.0:%d", subPort)
	}

	// Acquire the replacement BEFORE retiring the current one. The old order —
	// shutdown, then bind — left a window with no subscriber listener at all:
	// a bind that failed (a port another process already holds, or a TLS pair
	// that does not validate) returned having already closed the socket every
	// existing subscriber link points at, and nothing restored it. The settings
	// were already persisted, so the operator's links kept pointing at a dark
	// port until the daemon was restarted. Binding first means a failed
	// replacement leaves the working listener exactly where it was.
	subLn, err := net.Listen("tcp", subAddr)
	if err != nil {
		return failSubscriberBind(fatal, fmt.Errorf("subscriber listener on port %d: %w", subPort, err))
	}
	subTLS, tlsErr := ws.subscriberTLSConfig()
	if tlsErr != nil {
		_ = subLn.Close()
		return failSubscriberBind(fatal, fmt.Errorf("subscriber listener on port %d: %w", subPort, tlsErr))
	}

	if ws.subServer != nil {
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		_ = ws.subServer.Shutdown(shutdownCtx)
		cancel()
		ws.subServer = nil
	}

	ws.subServer = &http.Server{
		Addr:              subAddr,
		Handler:           ws.subscriberSurface(),
		ReadHeaderTimeout: 10 * time.Second,
		// The subscriber surface serves only short portal pages and JSON binds —
		// no SSE stream — so ReadTimeout can bound the whole request and keep a
		// slow-body client from pinning a connection on the public listener.
		ReadTimeout:  30 * time.Second,
		WriteTimeout: 0,
		IdleTimeout:  60 * time.Second,
		BaseContext:  func(net.Listener) context.Context { return ctx },
	}
	subScheme := "http"
	if subTLS != nil {
		ws.subServer.TLSConfig = subTLS
		subScheme = "https"
	}
	log.Printf("[Web] Subscriber portal listening on %s://%s/ (public routes only)", strings.ToUpper(subScheme), subAddr)
	if subTLS != nil {
		go func() {
			if err := ws.subServer.ServeTLS(subLn, "", ""); err != nil && err != http.ErrServerClosed {
				log.Printf("[Web] Subscriber listener error: %v", err)
			}
		}()
	} else {
		go func() {
			if err := ws.subServer.Serve(subLn); err != nil && err != http.ErrServerClosed {
				log.Printf("[Web] Subscriber listener error: %v", err)
			}
		}()
	}
	return nil
}

// panelHTTPS reports whether the panel listener is serving TLS, which is the
// single flag both the generated subscription links and the subscriber listener
// take their scheme from. A configured domain forces it on, exactly as Start
// does, so a record that only names a domain cannot come up as plain HTTP.
func (ws *WebServer) panelHTTPS() bool {
	if ws.tlsSettings == nil {
		return false
	}
	if strings.TrimSpace(ws.tlsSettings.GetDomain()) != "" {
		return true
	}
	return ws.tlsSettings.PanelHTTPS
}

func (ws *WebServer) Stop() {
	ws.stopAdaptiveScheduler()
	// Cancel the server base context FIRST (v2.1.0 B-22 remediation): SSE
	// handlers watch r.Context() and return the moment it is cancelled, so
	// Shutdown's drain no longer waits on streams that would otherwise only
	// end at client disconnect.
	if ws.stopServerCtx != nil {
		ws.stopServerCtx()
	}
	if ws.httpServer != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = ws.httpServer.Shutdown(ctx)
	}
	if ws.redirectServer != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = ws.redirectServer.Shutdown(ctx)
	}
	if ws.subServer != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = ws.subServer.Shutdown(ctx)
	}
}

// handleHTTPSRedirect answers the plain-HTTP listener. It only redirects safe
// (GET/HEAD) requests, preserving the path and query; a non-safe method is
// answered 405 because redirecting a POST with 301/302 collapses it into a GET
// and silently loses the body and semantics.
//
// The destination host is never taken raw from the client. The configured panel
// domain is preferred; falling back to SafeRedirectHost means a Host header
// carrying a scheme, userinfo, path or query cannot steer the redirect to an
// attacker-controlled origin.
func (ws *WebServer) handleHTTPSRedirect(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	host := ""
	if ws.tlsSettings != nil {
		host = ws.tlsSettings.GetDomain()
	}
	if host == "" {
		host = SafeRedirectHost(r.Host)
	}
	if host == "" {
		http.Error(w, "unknown host", http.StatusBadRequest)
		return
	}
	port := ""
	if ws.settings.WebPort != 0 && ws.settings.WebPort != 443 {
		port = fmt.Sprintf(":%d", ws.settings.WebPort)
	}
	target := r.URL.RequestURI()
	if target == "" {
		target = "/"
	}
	// An IPv6 host must be re-bracketed for the Location URL (v2.1.0 B-15
	// remediation): SafeRedirectHost deliberately strips the brackets, and
	// reassembly without them produced https://2001:db8::1:8443/ — an
	// unparseable URL the browser refuses. net.JoinHostPort brackets only
	// when the host is an IP literal, which is exactly the rule.
	location := fmt.Sprintf("https://%s%s%s", redirectHost(host), port, target)
	http.Redirect(w, r, location, http.StatusTemporaryRedirect)
}

// redirectHost re-brackets a bare IPv6 literal for URL assembly (v2.1.0 B-15
// remediation). SafeRedirectHost deliberately strips brackets so a Host header
// can be compared and validated as an address; a Location header needs them
// back, or https://2001:db8::1:8443/ is an unparseable URL the browser
// refuses. Hostnames pass through untouched.
func redirectHost(host string) string {
	if ip := net.ParseIP(host); ip != nil && ip.To4() == nil {
		return "[" + host + "]"
	}
	return host
}

// dedupeDomains drops repeated and empty entries, preserving order. A live
// install can carry the same domain twice (a bulk paste that repeats a line, or
// a move between lists that added instead of replaced). Duplicates rendered twice
// in the panel, and — worse — gave the Android Domains list two LazyColumn rows
// with the same key, which crashes that tab on open. One entry per domain is
// what the operator means.
func dedupeDomains(in []string) []string {
	// A record saved before the Add box split pasted lists can hold many names in
	// one string; flatten it before de-duplicating so the UI and the matcher see
	// the same individual domains.
	in = matcher.SplitDomainEntries(in)
	if len(in) < 2 {
		return in
	}
	seen := make(map[string]bool, len(in))
	out := make([]string, 0, len(in))
	for _, d := range in {
		if d == "" || seen[d] {
			continue
		}
		seen[d] = true
		out = append(out, d)
	}
	return out
}

func domainSet(in []string) map[string]bool {
	set := make(map[string]bool, len(in))
	for _, d := range in {
		set[d] = true
	}
	return set
}

func removeDomain(in []string, pattern string) []string {
	out := in[:0]
	for _, d := range in {
		if d != pattern {
			out = append(out, d)
		}
	}
	return out
}

// loadRulesConfig builds the effective rules state: the four custom lists, then
// any persisted values from the policies bucket.
func (ws *WebServer) loadRulesConfig() map[string]any {
	rules := map[string]any{}
	rules["custom_proxied"] = []string{}
	// custom_proxied_disabled carries the proxied domains the operator switched
	// off. It is display state only: the matcher is never handed this list, so a
	// disabled domain simply stops being proxied and resolves normally.
	rules["custom_proxied_disabled"] = []string{}
	rules["custom_blocked"] = []string{}
	rules["custom_direct"] = []string{}
	rules["custom_records"] = map[string]string{}
	rules["custom_domain_added"] = map[string]string{}
	// manual_overrides marks the domains the operator acted on from the live log.
	// It is deliberately separate from the routing lists: the marker makes the
	// decision outrank blocklists, custom records and broader rules, while the
	// list membership still says which action it is.
	rules["manual_overrides"] = []string{}
	// Services are organisational: services maps id -> name, domain_services maps
	// a domain to that id, service_icons maps an id to an optional icon URL. None
	// of them changes how anything is routed; they exist so a group of domains can
	// be found and filtered as one thing.
	rules["services"] = map[string]string{}
	rules["domain_services"] = map[string]string{}
	rules["service_icons"] = map[string]string{}
	// Relay assignments are routing data: a domain pattern can point at an
	// agent directly, or inherit one from its service. Patterns, not just exact
	// hosts, so a wildcard rule can point at an agent too.
	rules["domain_agents"] = map[string]string{}
	rules["service_agents"] = map[string]string{}
	// relay_agents is display metadata for clients that show an agent badge
	// (currently Android). The assignment maps above remain the source of truth.
	rules["relay_agents"] = map[string]map[string]string{}

	policies, err := ws.db.ListPolicies()
	if err != nil {
		return rules
	}
	for _, p := range policies {
		switch p.Key {
		case "custom_proxied", "custom_proxied_disabled", "custom_blocked", "custom_direct", "manual_overrides":
			if p.CustomDomains != nil {
				rules[p.Key] = dedupeDomains(p.CustomDomains)
			}
		case "services", "domain_services", "service_icons", "domain_agents", "service_agents":
			m := map[string]string{}
			for _, entry := range p.CustomDomains {
				if k, v, ok := strings.Cut(entry, "="); ok {
					k, v = strings.TrimSpace(k), strings.TrimSpace(v)
					if k != "" && v != "" {
						m[k] = v
					}
				}
			}
			rules[p.Key] = m
		case "custom_records":
			recs := map[string]string{}
			for _, entry := range p.CustomDomains {
				if k, v, ok := strings.Cut(entry, "="); ok {
					recs[strings.TrimSpace(k)] = strings.TrimSpace(v)
				}
			}
			rules["custom_records"] = recs
		case "custom_domain_added":
			added := map[string]string{}
			for _, entry := range p.CustomDomains {
				if k, v, ok := strings.Cut(entry, "="); ok {
					added[strings.TrimSpace(k)] = strings.TrimSpace(v)
				}
			}
			rules["custom_domain_added"] = added
		}
	}
	// Seed timestamps for domains that predate the added-at policy: every custom
	// domain still listed without a stored stamp gets one now and the map is
	// persisted, so the UI never renders a blank date column. Pre-existing rows
	// cannot report their true first-seen time, so their seed is the stamp's
	// activation moment — the same value a rules save would have written.
	added, _ := rules["custom_domain_added"].(map[string]string)
	now := time.Now().UTC().Format(time.RFC3339)
	missing := false
	for _, key := range []string{"custom_proxied", "custom_proxied_disabled", "custom_blocked", "custom_direct"} {
		domains, _ := rules[key].([]string)
		for _, d := range domains {
			if d == "" {
				continue
			}
			if _, ok := added[d]; !ok {
				added[d] = now
				missing = true
			}
		}
	}
	if agents, err := ws.db.ListAgents(); err == nil {
		meta := make(map[string]map[string]string, len(agents))
		for _, a := range agents {
			meta[a.ID] = map[string]string{
				"name":    a.Name,
				"country": a.Country,
			}
		}
		rules["relay_agents"] = meta
	}
	if missing {
		entries := make([]string, 0, len(added))
		for d, ts := range added {
			entries = append(entries, d+"="+ts)
		}
		if err := ws.db.SavePolicy(database.Policy{
			Key:           "custom_domain_added",
			Name:          "Custom Domain Added Times",
			Category:      "custom",
			Enabled:       true,
			CustomDomains: entries,
		}); err != nil {
			// Non-fatal: the map stays seeded for this request even if the
			// write fails; the next rules load retries.
			return rules
		}
	}
	return rules
}

func (ws *WebServer) handleConfig(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	// Read-only: it assembles the settings, TLS, version, access and rules views and
	// hands them back. There was no guard here at all, so it answered POST, PUT and
	// DELETE with 200 and the whole blob — an endpoint agreeing to verbs it has no
	// code for, and the one response that is meant to say "use GET" was never sent.
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		httpx.WriteMethodNotAllowed(w, "GET, HEAD")
		return
	}
	_ = json.NewEncoder(w).Encode(map[string]any{
		"server":       ws.settingsView(),
		"tls":          ws.tlsSettings.Snapshot(),
		"certificates": ws.certSettings.Snapshot(),
		"version":      version.Get(),
		"access":       ws.loadAccessConfig(),
		"rules":        ws.loadRulesConfig(),
		// The dashboard arrangement is install-wide, not browser-local: an
		// operator who rearranges the cards on one machine should see the same
		// order on the next.
		"dashboard_layout": ws.loadDashboardLayout(),
		// The subscription record is display-only data (no secrets), so it can
		// ride the same response the settings page already renders from.
		"subscription": ws.subSettings.Snapshot(),
		// The certificate the portal serves, so the dashboard can show its
		// validity window and rename the Let's Encrypt button to Renew when it
		// has expired. Nil when the portal is plain HTTP or the pair will not
		// load.
		"subscription_cert": ws.subscriptionCertDetails(),
		// The certificates the SSL/TLS Manager card reports on: the DoH/DoT
		// listeners' pair (falling back to the panel's when no custom Private
		// DNS name is set) and the ADMIN PANEL row's own pair. Same rendering
		// contract as subscription_cert — nil means "none to show".
		"dot_cert":   ws.dotCertDetails(),
		"panel_cert": ws.panelCertDetails(),
		// The origin the daemon will actually hand subscribers — scheme, host and
		// port as the listener serves them. The dashboard builds its Reg Link and
		// Bot Card URLs from this rather than reconstructing it, because the
		// scheme is not always the panel's: a record with its own certificate
		// pair is HTTPS even when the panel itself is plain HTTP.
		"subscription_origin": ws.subscriptionOrigin(),
		// The DoH endpoint as the daemon serves it — its own port, https, and
		// the configured domain in preference to the public IP. The Connect
		// Guide used to rebuild this from the web port and got all three wrong.
		"doh_url": ws.dohURL(),
		// The DoQ endpoint uses the same host preference and its own UDP port.
		"doq_url": ws.doqURL(),
		// The client-facing QUIC transports. Both are opt-in and live-applied;
		// the card reads and writes them through /api/settings/transports.
		"transports": ws.transportSettingsView(),
		// Auth state for the settings panel's 2FA prompts: the snapshot type
		// structurally cannot carry the TOTP secret.
		"auth": ws.authSettings.Snapshot(),
	})
}

// accessConfig holds optional DoH bearer tokens managed from the dashboard.
// accessConfig is the persisted "access" record. allow_all is part of it (the
// same record the access-mode switch writes), so the GET side can report the
// live mode to the dashboard without a second endpoint.
//
// AllowedIPs is the server-wide resolver allowlist (v3.1.0): source ranges served
// as an anonymous "Public" account while whitelist mode is on. It is stored as
// canonical CIDR strings and re-parsed by the client service on save.
type accessConfig struct {
	AllowAll   bool     `json:"allow_all"`
	DoHTokens  []string `json:"doh_tokens"`
	DoQTokens  []string `json:"doq_tokens"`
	AllowedIPs []string `json:"allowed_ips"`
}

func (ws *WebServer) loadAccessConfig() accessConfig {
	acc := accessConfig{AllowAll: ws.clients.IsAllowAll(), DoHTokens: []string{}, DoQTokens: []string{}}
	_ = ws.db.GetSetting("access", &acc)
	// allow_all is persisted under its own key by the dedicated /api/access/mode
	// route. The "access" record may still carry an older copy from before that
	// split; letting it win made the dashboard report one mode while the live
	// client service enforced the other. The live value is authoritative.
	acc.AllowAll = ws.clients.IsAllowAll()
	if acc.DoHTokens == nil {
		acc.DoHTokens = []string{}
	}
	if acc.DoQTokens == nil {
		acc.DoQTokens = []string{}
	}
	// The client service owns the parsed allowlist; report its canonical form so a
	// hand-edited or legacy record is shown exactly as the resolver sees it.
	acc.AllowedIPs = ws.clients.ResolverAllowCIDRs()
	return acc
}

func (ws *WebServer) handleConfigAccess(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	switch r.Method {
	case http.MethodGet:
		_ = json.NewEncoder(w).Encode(ws.loadAccessConfig())
	case http.MethodPost:
		var acc accessConfig
		if err := json.NewDecoder(r.Body).Decode(&acc); err != nil {
			httpx.WriteJSONError(w, http.StatusBadRequest, "Invalid request")
			return
		}
		if acc.DoHTokens == nil {
			acc.DoHTokens = []string{}
		}
		// DoQ tokens are managed by the transport card. A DoH-token save that
		// omits them must not wipe them, so keep whatever the store already
		// holds unless the caller sent an explicit list.
		if acc.DoQTokens == nil {
			acc.DoQTokens = ws.loadAccessConfig().DoQTokens
		}
		if acc.AllowedIPs == nil {
			acc.AllowedIPs = []string{}
		}
		// allow_all is written by the dedicated /api/access/mode route and is
		// persisted there; keep the value the store already holds so this
		// handler cannot silently flip the access mode as a side effect of
		// saving tokens (the record covers both fields).
		acc.AllowAll = ws.clients.IsAllowAll()
		// The server-wide allowlist is parsed and installed through the client
		// service so the live resolver index and the stored record stay in step.
		// It canonicalises the entries and writes the "access" record, preserving
		// the token list it finds on disk.
		canon, err := ws.clients.SetResolverAllowCIDRs(acc.AllowedIPs)
		if err != nil {
			httpx.WriteJSONErrorFor(w, http.StatusBadRequest, err)
			return
		}
		// Now persist the DoH tokens on top, in their canonical form, so the
		// record holds both fields the caller sent. Persist first, and only claim
		// success if the write landed: the previous code discarded this error and
		// answered {"success":true} even when the save failed.
		acc.AllowedIPs = canon
		if err := ws.db.SetSetting("access", acc); err != nil {
			httpx.WriteJSONError(w, http.StatusInternalServerError, "Could not save access settings")
			return
		}
		// Then propagate to the LIVE DoH gate. Without this the saved token list
		// only reached the handler at the next restart: a first-enabled gate
		// stayed open and a revoked token kept working until then. The handler is
		// held as an http.Handler; the concrete *dns.DoHHandler satisfies this
		// narrow interface.
		if gate, ok := ws.dohHandler.(interface{ SetDoHTokens([]string) }); ok {
			gate.SetDoHTokens(acc.DoHTokens)
		}
		ws.agentConfigChanged()
		_ = json.NewEncoder(w).Encode(map[string]bool{"success": true})
	default:
		httpx.WriteMethodNotAllowed(w, "GET, POST")
	}
}

// toStringSlice normalises a domain list from either shape it arrives in: []any
// when it was decoded from a request body, []string when it came back from
// loadRulesConfig.
//
// Accepting only the first shape is what made the "start from the persisted
// state" fallback in handleConfigRules a no-op. A Go type assertion is exact, so
// val.([]any) fails on every []string, and the three lists were reset to nil
// before the request was even inspected — meaning a payload carrying just one
// rule change saved three empty lists over the operator's custom domains.
func toStringSlice(val any) []string {
	add := func(out []string, s string) []string {
		for _, d := range matcher.SplitDomainEntries([]string{s}) {
			if d = strings.ToLower(strings.TrimSpace(d)); d != "" {
				out = append(out, d)
			}
		}
		return out
	}
	switch raw := val.(type) {
	case []string:
		out := make([]string, 0, len(raw))
		for _, v := range raw {
			out = add(out, v)
		}
		return out
	case []any:
		out := make([]string, 0, len(raw))
		for _, v := range raw {
			out = add(out, fmt.Sprint(v))
		}
		return out
	default:
		return nil
	}
}

// handleConfigRules persists dashboard rule toggles & custom domain lists to
// the database and applies them to the live matcher immediately.
func (ws *WebServer) handleConfigRules(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	// PUT is what /api/v3/rules advertises (operationId putRules) and what the
	// v3 handler forwards. Accepting only POST made every documented PUT fail
	// with a 400 "Method not allowed" before the body was even read.
	if r.Method != http.MethodPost && r.Method != http.MethodPut {
		httpx.WriteMethodNotAllowed(w, "POST, PUT")
		return
	}
	var req map[string]any
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		httpx.WriteJSONError(w, http.StatusBadRequest, "Invalid request payload")
		return
	}

	var customProxied, customProxiedDisabled, customBlocked, customDirect []string
	var manualOverrides []string
	customRecords := map[string]string{}
	recordsProvided := false
	services := map[string]string{}
	domainServices := map[string]string{}
	serviceIcons := map[string]string{}
	domainAgents := map[string]string{}
	serviceAgents := map[string]string{}

	// Start from the persisted state so a partial update never wipes the saved
	// custom domain lists.
	persisted := ws.loadRulesConfig()
	customProxied = toStringSlice(persisted["custom_proxied"])
	customProxiedDisabled = toStringSlice(persisted["custom_proxied_disabled"])
	customBlocked = toStringSlice(persisted["custom_blocked"])
	customDirect = toStringSlice(persisted["custom_direct"])
	manualOverrides = toStringSlice(persisted["manual_overrides"])
	if m, ok := persisted["custom_records"].(map[string]string); ok {
		customRecords = m
	}
	// Services are labels, not routing lists, but a partial save must preserve
	// them exactly like the other maps: without these three the next domain
	// toggle would write empty service policies and silently delete every label.
	if m, ok := persisted["services"].(map[string]string); ok {
		services = m
	}
	if m, ok := persisted["domain_services"].(map[string]string); ok {
		domainServices = m
	}
	if m, ok := persisted["service_icons"].(map[string]string); ok {
		serviceIcons = m
	}
	if m, ok := persisted["domain_agents"].(map[string]string); ok {
		domainAgents = m
	}
	if m, ok := persisted["service_agents"].(map[string]string); ok {
		serviceAgents = m
	}
	customAdded := map[string]string{}
	if m, ok := persisted["custom_domain_added"].(map[string]string); ok {
		customAdded = m
	}

	for key, val := range req {
		switch key {
		case "custom_proxied":
			customProxied = toStringSlice(val)
		case "custom_proxied_disabled":
			customProxiedDisabled = toStringSlice(val)
		case "custom_blocked":
			customBlocked = toStringSlice(val)
		case "custom_direct":
			customDirect = toStringSlice(val)
		case "manual_overrides":
			manualOverrides = toStringSlice(val)
		case "custom_domain_added":
			// The dashboard owns these stamps and sends the full map. Accepting it
			// lets a scope rename (a.b.c -> *.a.b.c) keep its "Added" position
			// instead of being stamped now and jumping to the top. Values must parse
			// as RFC3339; unknown keys are dropped with the rest of the map below.
			if m, ok := val.(map[string]any); ok {
				for d, ts := range m {
					d = strings.TrimSuffix(strings.ToLower(strings.TrimSpace(d)), ".")
					tsStr := strings.TrimSpace(fmt.Sprint(ts))
					if d == "" || tsStr == "" {
						continue
					}
					if _, err := time.Parse(time.RFC3339, tsStr); err != nil {
						continue
					}
					customAdded[d] = tsStr
				}
			}
		case "services":
			// Replace, like every other map key: the dashboard owns the full set, so
			// a renamed or deleted service is simply absent from the payload.
			if m, ok := val.(map[string]any); ok {
				services = make(map[string]string, len(m))
				for id, name := range m {
					key := strings.TrimSpace(fmt.Sprint(id))
					label := strings.TrimSpace(fmt.Sprint(name))
					if key != "" && label != "" {
						services[key] = label
					}
				}
			}
		case "domain_services":
			if m, ok := val.(map[string]any); ok {
				domainServices = make(map[string]string, len(m))
				for d, id := range m {
					domain := strings.TrimSuffix(strings.ToLower(strings.TrimSpace(fmt.Sprint(d))), ".")
					label := strings.TrimSpace(fmt.Sprint(id))
					if domain != "" && label != "" {
						domainServices[domain] = label
					}
				}
			}
		case "service_icons":
			if m, ok := val.(map[string]any); ok {
				serviceIcons = make(map[string]string, len(m))
				for id, u := range m {
					key := strings.TrimSpace(fmt.Sprint(id))
					url := strings.TrimSpace(fmt.Sprint(u))
					if key != "" && url != "" {
						serviceIcons[key] = url
					}
				}
			}
		case "domain_agents":
			if m, ok := val.(map[string]any); ok {
				domainAgents = make(map[string]string, len(m))
				for d, id := range m {
					domain := strings.TrimSuffix(strings.ToLower(strings.TrimSpace(fmt.Sprint(d))), ".")
					agent := strings.TrimSpace(fmt.Sprint(id))
					if domain != "" && agent != "" {
						domainAgents[domain] = agent
					}
				}
			}
		case "service_agents":
			if m, ok := val.(map[string]any); ok {
				serviceAgents = make(map[string]string, len(m))
				for id, agent := range m {
					key := strings.TrimSpace(fmt.Sprint(id))
					val := strings.TrimSpace(fmt.Sprint(agent))
					if key != "" && val != "" {
						serviceAgents[key] = val
					}
				}
			}
		case "custom_records":
			// Replace rather than merge. Merging into the persisted map meant a
			// record could be added but never removed: the UI sends the full
			// desired set, so a domain the operator deleted was simply absent
			// from the payload and survived every save. The three list keys above
			// already replace, so this also makes the four behave alike.
			if m, ok := val.(map[string]any); ok {
				recordsProvided = true
				customRecords = make(map[string]string, len(m))
				for d, ip := range m {
					// Normalized the same way the matcher keys its index, so the
					// persisted state and the live rule set agree on "pin.example."
					d = strings.TrimSuffix(strings.ToLower(strings.TrimSpace(d)), ".")
					ipStr := strings.TrimSpace(fmt.Sprint(ip))
					if d != "" && ipStr != "" {
						customRecords[d] = ipStr
					}
				}
			}
		}
	}

	// Validate the whole rewrite map before anything is persisted or applied.
	// The value decides the record type (A, AAAA, CNAME, TXT or a synthetic
	// rcode), and a loop is a property of several entries, so this is the only
	// place that can reject "a -> b" plus "b -> a" as one edit. A partial save
	// that did not carry the key keeps the persisted map untouched.
	if recordsProvided {
		normalized, problems := rewrite.NormalizeMap(customRecords)
		if len(problems) > 0 {
			httpx.WriteJSONError(w, http.StatusBadRequest, "Invalid DNS rewrite: "+strings.Join(problems, "; "))
			return
		}
		customRecords = normalized
	}

	// Persist custom lists (encoded inside Policy.CustomDomains). Every error is
	// checked and the first failure answers 500 BEFORE the live matcher is
	// touched (audit fix, v2.8): applying a rule that did not persist, while
	// telling the operator it saved, hides the failure until a restart reverts it.
	// Store one entry per domain per list. The panel tolerates duplicates but the
	// Android Domains list keys its rows by status+domain, so a duplicate crashes
	// that screen when it opens.
	customProxied = dedupeDomains(customProxied)
	customProxiedDisabled = dedupeDomains(customProxiedDisabled)
	customBlocked = dedupeDomains(customBlocked)
	customDirect = dedupeDomains(customDirect)

	// A manual marker means "the operator chose this from the live log". Keep it
	// only while the pattern is still in a routing list, and make sure it names
	// exactly one action: the matcher derives the action from list membership, so
	// a stale marker or a duplicate across lists would be ambiguous. Proxy wins
	// first, then block, then direct, matching the order the live-log menu uses.
	manualOverrides = dedupeDomains(manualOverrides)
	inProxied := domainSet(customProxied)
	inBlocked := domainSet(customBlocked)
	inDirect := domainSet(customDirect)
	keptManual := manualOverrides[:0]
	for _, pattern := range manualOverrides {
		switch {
		case inProxied[pattern]:
			customBlocked = removeDomain(customBlocked, pattern)
			customDirect = removeDomain(customDirect, pattern)
		case inBlocked[pattern]:
			customDirect = removeDomain(customDirect, pattern)
		case inDirect[pattern]:
		default:
			continue
		}
		keptManual = append(keptManual, pattern)
	}
	manualOverrides = keptManual
	// Removing a duplicate can leave the other list empty of that pattern; rebuild
	// the membership sets before the added-at pass below.
	allDomains := map[string]bool{}
	for _, d := range customProxied {
		allDomains[d] = true
	}
	for _, d := range customProxiedDisabled {
		allDomains[d] = true
	}
	for _, d := range customBlocked {
		allDomains[d] = true
	}
	for _, d := range customDirect {
		allDomains[d] = true
	}

	// Recompute the added-at map: every domain still present keeps its timestamp
	// (or gets one now if it is new); domains no longer in any list are dropped.
	now := time.Now().UTC().Format(time.RFC3339)
	for d := range allDomains {
		if _, ok := customAdded[d]; !ok {
			customAdded[d] = now
		}
	}
	for d := range customAdded {
		if !allDomains[d] {
			delete(customAdded, d)
		}
	}
	addedEntries := make([]string, 0, len(customAdded))
	for d, ts := range customAdded {
		addedEntries = append(addedEntries, d+"="+ts)
	}

	customSaves := []database.Policy{
		{Key: "custom_proxied", Name: "Custom Proxied Domains", Category: "custom", Enabled: true, CustomDomains: customProxied},
		// Disabled proxied domains are persisted alongside the active list but not
		// applied to the matcher: switching one off removes it from the proxy set
		// without losing the operator's entry.
		{Key: "custom_proxied_disabled", Name: "Disabled Proxied Domains", Category: "custom", Enabled: true, CustomDomains: customProxiedDisabled},
		{Key: "custom_blocked", Name: "Custom Blocked Domains", Category: "custom", Enabled: true, CustomDomains: customBlocked},
		{Key: "custom_direct", Name: "Custom Direct Domains", Category: "custom", Enabled: true, CustomDomains: customDirect},
		{Key: "manual_overrides", Name: "Manual Live-Log Overrides", Category: "custom", Enabled: true, CustomDomains: manualOverrides},
	}
	recordEntries := make([]string, 0, len(customRecords))
	for d, ip := range customRecords {
		recordEntries = append(recordEntries, d+"="+ip)
	}
	customSaves = append(customSaves, database.Policy{Key: "custom_records", Name: "Custom A Records", Category: "custom", Enabled: true, CustomDomains: recordEntries})

	// A label means something only for a domain that still exists, and only for a
	// service that still does; an icon means something only for a service that
	// still does. Pruning all three here stops the panel filtering against ghosts.
	for d := range domainServices {
		if !allDomains[d] {
			delete(domainServices, d)
			continue
		}
		if _, ok := services[domainServices[d]]; !ok {
			delete(domainServices, d)
		}
	}
	for id := range serviceIcons {
		if _, ok := services[id]; !ok {
			delete(serviceIcons, id)
		}
	}
	// A relay assignment means something only for a domain that still exists and
	// a service that still exists. Prune both maps here, like the service labels.
	for d := range domainAgents {
		if !allDomains[d] {
			delete(domainAgents, d)
		}
	}
	for id := range serviceAgents {
		if _, ok := services[id]; !ok {
			delete(serviceAgents, id)
		}
	}
	serviceEntries := make([]string, 0, len(services))
	for id, name := range services {
		serviceEntries = append(serviceEntries, id+"="+name)
	}
	linkEntries := make([]string, 0, len(domainServices))
	for d, id := range domainServices {
		linkEntries = append(linkEntries, d+"="+id)
	}
	iconEntries := make([]string, 0, len(serviceIcons))
	for id, u := range serviceIcons {
		iconEntries = append(iconEntries, id+"="+u)
	}
	domainAgentEntries := make([]string, 0, len(domainAgents))
	for d, id := range domainAgents {
		domainAgentEntries = append(domainAgentEntries, d+"="+id)
	}
	serviceAgentEntries := make([]string, 0, len(serviceAgents))
	for id, agent := range serviceAgents {
		serviceAgentEntries = append(serviceAgentEntries, id+"="+agent)
	}
	customSaves = append(customSaves,
		database.Policy{Key: "services", Name: "Services", Category: "custom", Enabled: true, CustomDomains: serviceEntries},
		database.Policy{Key: "domain_services", Name: "Domain Service Labels", Category: "custom", Enabled: true, CustomDomains: linkEntries},
		database.Policy{Key: "service_icons", Name: "Service Icons", Category: "custom", Enabled: true, CustomDomains: iconEntries},
		database.Policy{Key: "domain_agents", Name: "Domain Relay Agents", Category: "custom", Enabled: true, CustomDomains: domainAgentEntries},
		database.Policy{Key: "service_agents", Name: "Service Relay Agents", Category: "custom", Enabled: true, CustomDomains: serviceAgentEntries},
	)
	customSaves = append(customSaves, database.Policy{Key: "custom_domain_added", Name: "Custom Domain Added Times", Category: "custom", Enabled: true, CustomDomains: addedEntries})
	if err := ws.db.SavePolicies(customSaves); err != nil {
		httpx.WriteJSONError(w, http.StatusInternalServerError, "Could not save the policy settings")
		return
	}

	// Apply custom lists and live-log markers to the live matcher together, so a
	// save publishes one snapshot with the new action and its override marker.
	if ws.matcher != nil {
		ws.matcher.SetCustomRulesAndManualOverrides(customProxied, customBlocked, customDirect, customRecords, manualOverrides)
	}
	// A rule can only belong to a proxied domain: dropping that domain (or
	// removing it from the list) takes its resolution rule with it.
	allowed := map[string]bool{}
	for _, d := range append(append([]string{}, customProxied...), customProxiedDisabled...) {
		if n, ok := normalizeProfileKey(d); ok {
			allowed[n] = true
		}
	}
	profilesChanged := ws.pruneResolutionProfiles(allowed)
	if profilesChanged {
		ws.applyResolutionPolicy()
		// Only a resolution-profile change makes cached answers stale: the
		// matcher and custom-record checks run before the cache, so a plain
		// direct/proxy/block edit cannot be bypassed by an existing entry.
		// Flushing on every save used to cold-start the whole cache after a
		// one-domain edit.
		if ws.cache != nil {
			ws.cache.Flush()
		}
	}
	ws.refreshRelayAssignments(domainAgents, serviceAgents, domainServices)

	// Echo the normalised state so the live-log client can repaint from what was
	// actually persisted instead of from its optimistic local copy. That removes
	// the "clicked, saw success, then the row reverted on reload" failure mode.
	_ = json.NewEncoder(w).Encode(map[string]any{
		"success": true,
		"rules": map[string]any{
			"custom_proxied":          customProxied,
			"custom_proxied_disabled": customProxiedDisabled,
			"custom_blocked":          customBlocked,
			"custom_direct":           customDirect,
			"custom_records":          customRecords,
			"custom_domain_added":     customAdded,
			"manual_overrides":        manualOverrides,
			"services":                services,
			"domain_services":         domainServices,
			"service_icons":           serviceIcons,
			"domain_agents":           domainAgents,
			"service_agents":          serviceAgents,
		},
	})
}

// buildStatsPayload assembles the live telemetry document. handleStats uses it
// for the HTTP poll; the SSE stats event uses the same builder so a pushed
// snapshot and a fetched one cannot drift apart.
func (ws *WebServer) buildStatsPayload(compactMode, rangeKey string) map[string]any {
	st := ws.stats.GetLiveStatsForRange(rangeKey)

	// GetUpstreamStats on a nil pool panics, and the panic would land on the
	// dashboard's 2-second poll — one misconfigured start would then look like the
	// whole panel being down.
	var upstreamStats any = []struct{}{}
	var upstreamMetrics any = upstream.UpstreamMetrics{}
	if ws.upstreams != nil {
		upstreamStats = ws.upstreams.GetUpstreamStats()
		upstreamMetrics = ws.upstreams.Metrics()
	}
	if compactMode == "2" {
		if full, ok := upstreamStats.([]upstream.UpstreamStat); ok {
			upstreamStats = compactUpstreamStats(full)
		}
	}

	resp := map[string]any{
		// Legacy & generic fields
		"qps":                st.QPS,
		"total_queries":      st.TotalQueries,
		"cache_entries":      st.CacheItems,
		"cache_hits":         st.CacheHits,
		"cache_misses":       st.CacheMisses,
		"cache_hit_ratio":    st.CacheHitRate,
		"cache_hit_rate":     st.CacheHitRate,
		"active_proxy_conns": st.ProxiedActive,
		"total_proxy_conns":  st.ProxiedTotal,
		"proxied_active":     st.ProxiedActive,
		"proxied_total":      st.ProxiedTotal,
		"active_relays":      st.ActiveRelays,
		"total_relays":       st.TotalRelays,
		"bytes_sent":         st.BytesSent,
		"bytes_recv":         st.BytesRecv,
		"ram_usage_mb":       st.RAMUsageMB,
		"cpu_usage":          st.CPUUsage,
		// Extended runtime telemetry (dashboard cards)
		"alloc_memory_mb":         st.AllocMemoryMB,
		"sys_memory_mb":           st.SysMemoryMB,
		"cpu_usage_percent":       st.CPUUsagePercent,
		"num_cpu":                 st.NumCPU,
		"num_goroutines":          st.NumGoroutines,
		"speed_in_kbps":           st.SpeedInKBps,
		"speed_out_kbps":          st.SpeedOutKBps,
		"total_bytes_transferred": st.BytesSent + st.BytesRecv,

		"uptime_sec":     st.UptimeSec,
		"rate_limited":   st.RateLimited,
		"rate_limit_qps": st.RateLimitQPS,
		"panics_total":   st.PanicsTotal,

		// Agent control-plane health. Catalogue 304s are the expected steady
		// state; a rising request count with no 304s means agents keep seeing a
		// changed revision (or an old hub).
		"agent_catalogue_requests":     ws.agentCatRequests.Load(),
		"agent_catalogue_not_modified": ws.agentCatNotMod.Load(),
		"agent_config_revision":        ws.agentRevision(),

		// Machine-wide load (internal/sysmetrics): the whole server's CPU and
		// RAM, as opposed to the daemon-process figures above. Negative values
		// mean the platform cannot answer — the UI renders a dash.
		"system_cpu_percent":  st.SystemCPUPercent,
		"system_mem_used_mb":  st.SystemMemUsedMB,
		"system_mem_total_mb": st.SystemMemTotalMB,
		"system_mem_percent":  st.SystemMemPercent,

		// Cache background-refresh health. See LiveStatsResponse for why an operator
		// needs stale_served and refresh_failed side by side.
		"stale_served":    st.StaleServed,
		"refresh_started": st.RefreshStarted,
		"refresh_failed":  st.RefreshFailed,
		"refresh_dropped": st.RefreshDropped,

		// SNI proxy connections that never became relays. relays_unreadable is the
		// diagnostic one: it means a name is answered with this server's address and
		// the client then speaks something the relay cannot read a destination out of.
		"relays_refused":            st.RelaysRefused,
		"relays_unreadable":         st.RelaysUnreadable,
		"relays_refused_malformed":  st.RelaysRefusedMalformed,
		"relays_refused_blocked":    st.RelaysRefusedBlocked,
		"relays_refused_self":       st.RelaysRefusedSelf,
		"relays_refused_quota":      st.RelaysRefusedQuota,
		"relays_refused_table_full": st.RelaysRefusedTableFull,
		"relays_refused_resolve":    st.RelaysRefusedResolve,
		"relays_refused_flood":      st.RelaysRefusedFlood,
		// QUIC attempts the relay answered at once with a Version Negotiation
		// packet, so the client retried over TCP instead of waiting out its own
		// handshake timeout. Limited counts replies the rate limiter suppressed.
		"relays_quic_rejected": st.RelaysQUICRejected,
		"relays_quic_ignored":  st.RelaysQUICIgnored,
		"relays_quic_limited":  st.RelaysQUICLimited,

		// Query service time. latency covers everything the resolver answered;
		// latency_uncached drops the cache hits, which is the only one of the two
		// that moves when an upstream gets slow.
		"latency":          st.Latency,
		"latency_uncached": st.LatencyUncached,
		"latency_range":    st.LatencyRange,
		"upstreams":        upstreamStats,
		"upstream_metrics": upstreamMetrics,
	}
	// compact=1 is the legacy delete-list form used by older clients. compact=2
	// is the dashboard's whitelist heartbeat: it omits both the slow fields and
	// the diagnostic aliases the panel never paints. The full document every
	// fifth poll remains unchanged.
	switch compactMode {
	case "1":
		for _, key := range []string{
			"ram_usage_mb", "cpu_usage", "alloc_memory_mb", "sys_memory_mb",
			"cpu_usage_percent", "num_cpu", "num_goroutines", "uptime_sec",
			"panics_total", "agent_catalogue_requests",
			"agent_catalogue_not_modified", "agent_config_revision",
			"system_cpu_percent", "system_mem_used_mb", "system_mem_total_mb",
			"system_mem_percent",
		} {
			delete(resp, key)
		}
	case "2":
		resp = compactStatsV2(resp)
	}
	return resp
}

// StatsSnapshot returns the compact telemetry document the live SSE stream
// pushes. It reuses the same one-second response cache as the HTTP handler, so
// several dashboards watching the stream cause one build per second rather than
// one per subscriber.
func (ws *WebServer) StatsSnapshot() any {
	const cacheKey = "web/stats:5m:compact2"
	if entry, ok := ws.statsCache.Get(cacheKey); ok {
		return json.RawMessage(entry.Body)
	}
	resp := ws.buildStatsPayload("2", "5m")
	body, err := json.Marshal(resp)
	if err != nil {
		return nil
	}
	ws.statsCache.Set(cacheKey, body, "application/json")
	return json.RawMessage(body)
}

func (ws *WebServer) handleStats(w http.ResponseWriter, r *http.Request) {
	// The dashboard polls this with GET every two seconds and nothing in it writes,
	// so GET and HEAD are the whole set. It had no guard either.
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		httpx.WriteMethodNotAllowed(w, "GET, HEAD")
		return
	}
	compactMode := r.URL.Query().Get("compact")
	// The range chips change every latency window in the document, so each range
	// gets its own one-second cache entry. An unknown value falls back to 5m
	// instead of producing an empty card.
	rangeKey := service.NormalizeLatencyRange(r.URL.Query().Get("range"))
	cacheKey := "web/stats:" + rangeKey
	switch compactMode {
	case "1":
		cacheKey += ":compact"
	case "2":
		cacheKey += ":compact2"
	}
	if entry, ok := ws.statsCache.Get(cacheKey); ok {
		httpx.WriteCached(w, r, entry)
		return
	}
	resp := ws.buildStatsPayload(compactMode, rangeKey)
	var buf bytes.Buffer
	if err := json.NewEncoder(&buf).Encode(resp); err != nil {
		httpx.WriteJSONErrorFor(w, http.StatusInternalServerError, err)
		return
	}
	const contentType = "application/json"
	ws.statsCache.Set(cacheKey, buf.Bytes(), contentType)
	if entry, ok := ws.statsCache.Get(cacheKey); ok {
		httpx.WriteCached(w, r, entry)
		return
	}
	httpx.WriteCached(w, r, httpx.CachedResponse{Body: buf.Bytes(), ContentType: contentType})
}

func (ws *WebServer) handleStreamRecent(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		httpx.WriteMethodNotAllowed(w, "GET, HEAD")
		return
	}
	// The polling fallback is a live-log reader too: keep answer capture on for
	// the grace window even though it does not hold an SSE connection.
	ws.stats.NoteLiveLogViewer()
	logs := ws.stats.GetRecentLogs()
	if logs == nil {
		logs = []database.QueryLogItem{}
	}
	body, err := json.Marshal(map[string]any{"queries": logs})
	if err != nil {
		httpx.WriteJSONError(w, http.StatusInternalServerError, "could not encode recent queries")
		return
	}
	// The fallback poll runs every two seconds for as long as the SSE stream is
	// unavailable, and the ring is usually unchanged between ticks. An ETag lets
	// the browser skip the body and the JSON parse entirely on a 304.
	sum := sha256.Sum256(body)
	etag := `"` + hex.EncodeToString(sum[:16]) + `"`
	w.Header().Set("ETag", etag)
	// This is a fallback for a buffered/blocked SSE stream; a shared cache must
	// never serve an older ring than the direct connection would have. A
	// conditional request is still revalidated against the live ring.
	w.Header().Set("Cache-Control", "no-store")
	if match := r.Header.Get("If-None-Match"); match != "" {
		for _, candidate := range strings.Split(match, ",") {
			if strings.TrimSpace(candidate) == etag || strings.TrimSpace(candidate) == "*" {
				w.WriteHeader(http.StatusNotModified)
				return
			}
		}
	}
	httpx.WriteJSONBytes(w, r, http.StatusOK, body, "application/json")
}

// clientDeviceRow is one LAN device as the panel shows it.
type clientDeviceRow struct {
	IP      string `json:"ip"`
	Name    string `json:"name"`
	Queries uint64 `json:"queries"`
}

// handleClientDevices lists the named and observed LAN children of one account.
// Device identities are the DNS source addresses; the aggregate supplies the
// selected range's query counts, while the account record holds the names.
func (ws *WebServer) handleClientDevices(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		httpx.WriteMethodNotAllowed(w, "GET, HEAD")
		return
	}
	id := strings.TrimSpace(r.URL.Query().Get("id"))
	if id == "" {
		httpx.WriteJSONError(w, http.StatusBadRequest, "id is required")
		return
	}
	window := strings.TrimSpace(r.URL.Query().Get("range"))
	if window == "" {
		window = "24h"
	}
	client, err := ws.clients.GetClient(id)
	if err != nil {
		httpx.WriteClientError(w, err)
		return
	}
	unavailable := false
	agg := ws.stats.Aggregate()
	if agg == nil || agg.ClientCountsAnonymized() {
		unavailable = true
	}
	var top aggregate.Top
	if !unavailable {
		top, err = agg.TopClients(window)
		if err != nil {
			httpx.WriteJSONError(w, http.StatusBadRequest, err.Error())
			return
		}
	}
	devices := ws.clients.DescribeClientDevices(client, top, unavailable, window)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"id":                           client.ID,
		"name":                         client.Name,
		"range":                        devices.Range,
		"tracking":                     devices.Tracking,
		"eligible":                     devices.Eligible,
		"devices":                      devices.Devices,
		"seen":                         devices.Seen,
		"approximate":                  devices.Approximate,
		"unavailable":                  devices.Unavailable,
		"proxied_traffic_account_only": true,
	})
}

// handleClientDeviceName sets or clears one device's friendly name.
func (ws *WebServer) handleClientDeviceName(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	if r.Method != http.MethodPost {
		httpx.WriteMethodNotAllowed(w, "POST")
		return
	}
	var req struct {
		ID   string `json:"id"`
		IP   string `json:"ip"`
		Name string `json:"name"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || strings.TrimSpace(req.ID) == "" {
		httpx.WriteJSONError(w, http.StatusBadRequest, "Invalid request payload")
		return
	}
	client, err := ws.clients.SetDeviceName(strings.TrimSpace(req.ID), req.IP, req.Name)
	if err != nil {
		httpx.WriteJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	_ = json.NewEncoder(w).Encode(ws.clients.ViewClient(client))
}

// handleClientDeviceProfile sets or clears one LAN device's filtering-profile
// override. Empty profile restores inheritance from the account.
func (ws *WebServer) handleClientDeviceProfile(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	if r.Method != http.MethodPost {
		httpx.WriteMethodNotAllowed(w, "POST")
		return
	}
	var req struct {
		ID      string `json:"id"`
		IP      string `json:"ip"`
		Profile string `json:"profile"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || strings.TrimSpace(req.ID) == "" {
		httpx.WriteJSONError(w, http.StatusBadRequest, "Invalid request payload")
		return
	}
	if ws.filters != nil && !ws.filters.FilterProfileExists(req.Profile) {
		httpx.WriteJSONError(w, http.StatusBadRequest, "Filtering profile not found")
		return
	}
	client, err := ws.clients.SetDeviceProfile(strings.TrimSpace(req.ID), req.IP, req.Profile)
	if err != nil {
		httpx.WriteJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	_ = json.NewEncoder(w).Encode(ws.clients.ViewClient(client))
}

// handleClientDeviceKind sets or clears one LAN device's pictogram. Empty kind
// restores the generic device icon.
func (ws *WebServer) handleClientDeviceKind(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	if r.Method != http.MethodPost {
		httpx.WriteMethodNotAllowed(w, "POST")
		return
	}
	var req struct {
		ID   string `json:"id"`
		IP   string `json:"ip"`
		Kind string `json:"kind"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || strings.TrimSpace(req.ID) == "" {
		httpx.WriteJSONError(w, http.StatusBadRequest, "Invalid request payload")
		return
	}
	client, err := ws.clients.SetDeviceKind(strings.TrimSpace(req.ID), req.IP, req.Kind)
	if err != nil {
		httpx.WriteJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	_ = json.NewEncoder(w).Encode(ws.clients.ViewClient(client))
}

// handleClientIcon sets or clears the pictogram beside an account in the Users
// roster. Empty restores the default person icon.
func (ws *WebServer) handleClientIcon(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	if r.Method != http.MethodPost {
		httpx.WriteMethodNotAllowed(w, "POST")
		return
	}
	var req struct {
		ID   string `json:"id"`
		Icon string `json:"icon"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || strings.TrimSpace(req.ID) == "" {
		httpx.WriteJSONError(w, http.StatusBadRequest, "Invalid request payload")
		return
	}
	client, err := ws.clients.SetClientIcon(strings.TrimSpace(req.ID), req.Icon)
	if err != nil {
		httpx.WriteJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	_ = json.NewEncoder(w).Encode(ws.clients.ViewClient(client))
}

// handleClientsQueryCounts returns per-account query totals for one of the
// historical ranges. The aggregate stores a bounded client leaderboard per
// bucket; QueryCountsByClient maps it to account IDs and reports when the tail
// was clipped, so the roster can mark a figure approximate instead of claiming
// an exact zero.
func (ws *WebServer) handleClientsQueryCounts(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		httpx.WriteMethodNotAllowed(w, "GET, HEAD")
		return
	}
	window := strings.TrimSpace(r.URL.Query().Get("range"))
	if window == "" {
		window = "24h"
	}
	agg := ws.stats.Aggregate()
	if agg == nil {
		httpx.WriteJSONError(w, http.StatusServiceUnavailable, "historical statistics are not available on this instance")
		return
	}
	top, err := agg.TopClients(window)
	if err != nil {
		httpx.WriteJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	if agg.ClientCountsAnonymized() {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"range":         window,
			"counts":        map[string]uint64{},
			"device_counts": map[string]int{},
			"approximate":   false,
			"unavailable":   true,
		})
		return
	}
	counts, approximate := ws.clients.QueryCountsByClient(top)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"range":         window,
		"counts":        counts,
		"device_counts": ws.clients.DeviceCountsByClient(top),
		"approximate":   approximate,
		"unavailable":   false,
	})
}

func (ws *WebServer) handleClients(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	switch r.Method {
	case http.MethodGet:
		// Views rather than stored records: the panel used to recompute "is this
		// account over its quota" and "when does the allowance come back" in
		// JavaScript, so the dashboard carried its own copy of the enforcement rule
		// and of the clamped-month arithmetic. A copy that drifts tells an operator a
		// subscriber has traffic left while the resolver is already refusing them.
		list, err := ws.clients.ListClientViews()
		if err != nil {
			httpx.WriteJSONErrorFor(w, http.StatusInternalServerError, err)
			return
		}

		pubIP := ws.settings.GetPublicIP()
		if pubIP == "" || pubIP == "127.0.0.1" || pubIP == "0.0.0.0" {
			reqHost := r.Host
			if h, _, err := net.SplitHostPort(r.Host); err == nil {
				reqHost = h
			}
			if reqHost != "" && reqHost != "127.0.0.1" && reqHost != "localhost" && reqHost != "0.0.0.0" {
				pubIP = reqHost
			}
		}

		_ = json.NewEncoder(w).Encode(map[string]any{
			"clients":   list,
			"allow_all": ws.clients.IsAllowAll(),
			"public_ip": pubIP,
		})

	case http.MethodPost:
		var req struct {
			Name        string `json:"name"`
			Days        int    `json:"days"`
			ExpiresDays int    `json:"expires_days"`
			IP          string `json:"ip"`
			InitialIP   string `json:"initial_ip"`

			// The full allowed-address list the create form may attach in the same
			// request (v3.1.0): a mix of host addresses and operator CIDRs, each
			// normalised by ProvisionClient. When present it wins over the single
			// IP/InitialIP fields, which the legacy front-ends still send.
			IPs []string `json:"ips"`

			// The absolute expiry the panel's picker answers. A pointer, so an omitted
			// field means "not chosen" rather than the zero time; RFC 3339, which is
			// what Date.toISOString() on the other end emits.
			ExpiresAt *time.Time `json:"expires_at"`

			// The rest of the plan, settable in the same request so a reseller does not
			// have to create the account and then reopen it in the edit modal to sell it a
			// quota. An unsupported cycle is refused before anything is written.
			TrafficLimitGB    float64  `json:"traffic_limit_gb"`
			TrafficResetCycle string   `json:"traffic_reset_cycle"`
			CustomPolicies    []string `json:"custom_policies"`
			MaxDevices        int      `json:"max_devices"`
			DefaultEgress     string   `json:"default_egress"`
			DeviceTracking    string   `json:"device_tracking"`
			FilterProfileID   string   `json:"filter_profile_id"`
			Note              string   `json:"note"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Name == "" {
			httpx.WriteJSONError(w, http.StatusBadRequest, "Invalid request payload")
			return
		}
		days := req.Days
		if days == 0 && req.ExpiresDays != 0 {
			days = req.ExpiresDays
		}
		ip := req.IP
		if ip == "" {
			ip = req.InitialIP
		}
		// '0001-01-01T00:00:00Z' is what the panel sends for "no expiry chosen"; on
		// the wire it is a valid timestamp, so it arrives as a non-nil pointer to
		// the zero time and is treated as unset here rather than honoured as a
		// plan that expired two millennia ago.
		var expiresAt time.Time
		if req.ExpiresAt != nil && !req.ExpiresAt.IsZero() {
			expiresAt = *req.ExpiresAt
		}
		client, err := ws.clients.ProvisionClient(service.CreateClientRequest{
			Name: req.Name,
			Days: days,
			IP:   ip,
			IPs:  req.IPs,

			ExpiresAt: expiresAt,

			TrafficLimitGB:    req.TrafficLimitGB,
			TrafficResetCycle: req.TrafficResetCycle,
			CustomPolicies:    req.CustomPolicies,
			MaxDevices:        req.MaxDevices,
			DefaultEgress:     req.DefaultEgress,
			DeviceTracking:    req.DeviceTracking,
			FilterProfileID:   req.FilterProfileID,

			Note: req.Note,
		})
		if err != nil {
			httpx.WriteClientError(w, err)
			return
		}
		_ = json.NewEncoder(w).Encode(ws.clients.ViewClient(client))

	default:
		httpx.WriteMethodNotAllowed(w, "GET, POST")
	}
}

// handleClientsAdd is the path the dashboard posts a new subscriber to. It still
// delegates the work to handleClients, but only for a POST: the delegate also
// serves GET, so a GET to a route named "add" used to answer with the entire
// client list. Nothing was leaked — the caller is already authenticated and
// /api/clients returns the same list — but a route whose name promises a write and
// whose GET returns a collection is one an integrator has to read the source to
// understand, and it is one more verb the auth gate has to be right about.
func (ws *WebServer) handleClientsAdd(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		httpx.WriteMethodNotAllowed(w, "POST")
		return
	}
	ws.handleClients(w, r)
}

func (ws *WebServer) handleClientsDelete(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	if r.Method != http.MethodPost && r.Method != http.MethodDelete {
		httpx.WriteMethodNotAllowed(w, "POST, DELETE")
		return
	}
	var req struct {
		ID string `json:"id"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.ID == "" {
		httpx.WriteJSONError(w, http.StatusBadRequest, "Client ID required")
		return
	}
	if err := ws.clients.DeleteClient(req.ID); err != nil {
		httpx.WriteClientError(w, err)
		return
	}
	_ = json.NewEncoder(w).Encode(map[string]bool{"deleted": true})
}

func (ws *WebServer) handleClientsAddIP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	if r.Method != http.MethodPost {
		httpx.WriteMethodNotAllowed(w, "POST")
		return
	}
	var req struct {
		ID string `json:"id"`
		IP string `json:"ip"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.ID == "" || req.IP == "" {
		httpx.WriteJSONError(w, http.StatusBadRequest, "Client ID and IP required")
		return
	}
	// Append rather than replace: the detail card's "Add IP / CIDR" action is a
	// list edit, and a CIDR is one entry in that list. AssignClientIP applies the
	// same host-device cap and cross-account conflict checks as the live log.
	target, _, err := ws.clients.AssignClientIP(req.ID, req.IP, false)
	if err != nil {
		var conflict *service.IPConflictError
		if errors.As(err, &conflict) {
			w.WriteHeader(http.StatusConflict)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"error": conflict.Error(),
				"owner": map[string]string{"id": conflict.OwnerID, "name": conflict.OwnerName},
			})
			return
		}
		httpx.WriteClientError(w, err)
		return
	}
	_ = json.NewEncoder(w).Encode(map[string]any{"success": true, "client": ws.clients.ViewClient(target)})
}

// handleClientsAssignIP appends an observed address to a user, or moves it from
// the account that currently owns it. It is the live log's create/assign path.
// The service performs the two-account move in one bbolt transaction.
func (ws *WebServer) handleClientsAssignIP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	if r.Method != http.MethodPost {
		httpx.WriteMethodNotAllowed(w, "POST")
		return
	}
	var req struct {
		ID   string `json:"id"`
		IP   string `json:"ip"`
		Move bool   `json:"move"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.ID == "" || req.IP == "" {
		httpx.WriteJSONError(w, http.StatusBadRequest, "Client ID and IP required")
		return
	}
	target, previous, err := ws.clients.AssignClientIP(req.ID, req.IP, req.Move)
	if err != nil {
		var conflict *service.IPConflictError
		if errors.As(err, &conflict) {
			w.WriteHeader(http.StatusConflict)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"error": conflict.Error(),
				"owner": map[string]string{"id": conflict.OwnerID, "name": conflict.OwnerName},
			})
			return
		}
		httpx.WriteClientError(w, err)
		return
	}
	out := map[string]any{
		"success": true,
		"client":  ws.clients.ViewClient(target),
	}
	if previous != nil && previous.ID != target.ID {
		out["moved_from"] = ws.clients.ViewClient(previous)
	}
	_ = json.NewEncoder(w).Encode(out)
}

func (ws *WebServer) handleClientsRemoveIP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	if r.Method != http.MethodPost {
		httpx.WriteMethodNotAllowed(w, "POST")
		return
	}
	var req struct {
		ID string `json:"id"`
		IP string `json:"ip"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.ID == "" {
		httpx.WriteJSONError(w, http.StatusBadRequest, "Client ID required")
		return
	}
	if err := ws.clients.RemoveClientIP(req.ID, req.IP); err != nil {
		httpx.WriteClientError(w, err)
		return
	}
	_ = json.NewEncoder(w).Encode(map[string]bool{"success": true})
}

func (ws *WebServer) handleClientsRenew(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	if r.Method != http.MethodPost {
		httpx.WriteMethodNotAllowed(w, "POST")
		return
	}
	var req struct {
		ID         string `json:"id"`
		ExtendDays int    `json:"extend_days"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.ID == "" {
		httpx.WriteJSONError(w, http.StatusBadRequest, "Client ID required")
		return
	}
	// v2.1.0 B-19 remediation: extend_days <= 0 used to silently become a
	// 30-day renewal with a 200 — the opposite of the v1 contract, where
	// days_to_add <= 0 is ignored. A caller that sends zero (meaning "no
	// extension") got a full month of free subscription confirmed as success.
	if req.ExtendDays <= 0 {
		httpx.WriteJSONError(w, http.StatusBadRequest, "extend_days must be a positive number of days")
		return
	}
	days := req.ExtendDays
	if err := ws.clients.RenewClient(req.ID, days); err != nil {
		httpx.WriteClientError(w, err)
		return
	}
	_ = json.NewEncoder(w).Encode(map[string]bool{"success": true})
}

func (ws *WebServer) handleClientsToggle(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	if r.Method != http.MethodPost {
		httpx.WriteMethodNotAllowed(w, "POST")
		return
	}
	var req struct {
		ID      string `json:"id"`
		Enabled bool   `json:"enabled"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.ID == "" {
		httpx.WriteJSONError(w, http.StatusBadRequest, "Client ID required")
		return
	}
	if _, err := ws.clients.ToggleClient(req.ID, req.Enabled); err != nil {
		httpx.WriteClientError(w, err)
		return
	}
	_ = json.NewEncoder(w).Encode(map[string]bool{"success": true})
}

func (ws *WebServer) handleAccessMode(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	if r.Method != http.MethodPost {
		httpx.WriteMethodNotAllowed(w, "POST")
		return
	}
	var req struct {
		AllowAll bool `json:"allow_all"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		httpx.WriteJSONError(w, http.StatusBadRequest, "Invalid request")
		return
	}
	// Persist first, apply second, answer honestly (audit fix, v2.8): the DoH
	// gate's handler already follows this pattern. A failed store write must not
	// read back as a confirmed switch — especially here, where a restart with an
	// unwritten allow_all silently reopens the resolver to the public.
	if err := ws.clients.SetAllowAll(req.AllowAll); err != nil {
		httpx.WriteJSONError(w, http.StatusInternalServerError, "Could not save the access mode")
		return
	}
	_ = json.NewEncoder(w).Encode(map[string]bool{"allow_all": req.AllowAll})
}

func (ws *WebServer) handleClientAction(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimPrefix(r.URL.Path, "/api/clients/")
	id = strings.TrimSpace(strings.TrimSuffix(id, "/"))

	w.Header().Set("Content-Type", "application/json")

	// Both sub-actions mutate state, so they are POST-only: reached by GET they
	// would fire from anything that can make the browser issue a request.
	if clientID, ok := strings.CutSuffix(id, "/regenerate-uuid"); ok {
		if r.Method != http.MethodPost {
			httpx.WriteMethodNotAllowed(w, "POST")
			return
		}
		newUUID, err := ws.clients.RegenerateUUID(clientID)
		if err != nil {
			// Not a blanket 404: this reached the database, and a bbolt write
			// failure answering "no such client" sends the operator hunting for a
			// client that is sitting right there in the list.
			httpx.WriteClientError(w, err)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]string{"uuid": newUUID})
		return
	}

	// Phase B: the out-of-band registration secret dies with this call, so the
	// operator is expected to re-deliver the new value. The old one stops
	// binding addresses the moment this returns.
	if clientID, ok := strings.CutSuffix(id, "/regenerate-register-secret"); ok {
		if r.Method != http.MethodPost {
			httpx.WriteMethodNotAllowed(w, "POST")
			return
		}
		newSecret, err := ws.clients.RegenerateRegisterSecret(clientID)
		if err != nil {
			httpx.WriteClientError(w, err)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]string{"register_secret": newSecret})
		return
	}

	if clientID, ok := strings.CutSuffix(id, "/reset-traffic"); ok {
		if r.Method != http.MethodPost {
			httpx.WriteMethodNotAllowed(w, "POST")
			return
		}
		if err := ws.clients.ResetClientTraffic(clientID); err != nil {
			httpx.WriteClientError(w, err)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]bool{"success": true})
		return
	}

	switch r.Method {
	case http.MethodGet:
		client, err := ws.clients.GetClient(id)
		if err != nil {
			httpx.WriteJSONError(w, http.StatusNotFound, "Client not found")
			return
		}
		// A view, so the edit modal reads the same usage figure the resolver enforces
		// against — GetClient returns what is on disk, which lags by up to a flush
		// interval.
		_ = json.NewEncoder(w).Encode(ws.clients.ViewClient(client))

	case http.MethodPut:
		var req service.UpdateClientRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			httpx.WriteJSONError(w, http.StatusBadRequest, "Invalid JSON payload")
			return
		}
		if req.FilterProfileID != nil && ws.filters != nil && !ws.filters.FilterProfileExists(*req.FilterProfileID) {
			httpx.WriteJSONError(w, http.StatusBadRequest, "Filtering profile not found")
			return
		}
		updated, err := ws.clients.UpdateClient(id, req)
		if err != nil {
			httpx.WriteClientError(w, err)
			return
		}
		// Decorated for the same reason, and because changing the cycle moves the next
		// reset: the panel should not have to guess the new boundary from the cycle
		// name it just sent.
		_ = json.NewEncoder(w).Encode(ws.clients.ViewClient(updated))

	case http.MethodDelete:
		if err := ws.clients.DeleteClient(id); err != nil {
			httpx.WriteClientError(w, err)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]bool{"deleted": true})

	default:
		httpx.WriteMethodNotAllowed(w, "GET, PUT, DELETE")
	}
}

func (ws *WebServer) handlePolicies(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	switch r.Method {
	case http.MethodGet:
		policies, err := ws.db.ListPolicies()
		if err != nil {
			httpx.WriteJSONErrorFor(w, http.StatusInternalServerError, err)
			return
		}
		// The catalogue stays in the response so clients that read it keep a
		// well-formed (now empty) list. This build ships no presets, so there is
		// nothing selectable to advertise.
		_ = json.NewEncoder(w).Encode(map[string]any{
			"policies": policies,
			"catalog":  []any{},
		})

	case http.MethodPost:
		var p database.Policy
		if err := json.NewDecoder(r.Body).Decode(&p); err != nil || p.Key == "" {
			httpx.WriteJSONError(w, http.StatusBadRequest, "Invalid request payload")
			return
		}
		if err := ws.db.SavePolicy(p); err != nil {
			httpx.WriteJSONErrorFor(w, http.StatusInternalServerError, err)
			return
		}
		_ = json.NewEncoder(w).Encode(p)

	default:
		httpx.WriteMethodNotAllowed(w, "GET, POST")
	}
}

// handleFlushCache empties the DNS cache. POST only: it destroys every cached
// answer, which is a side effect no safe verb may have.
//
// It had no guard, so a GET flushed the cache — and a GET is what a browser
// prefetch, a link-preview fetcher, an operator pasting the URL into the address
// bar, or a stray retry sends. The REST equivalent, POST /api/v2/cache/flush,
// has always been POST-only, so the two surfaces disagreed about the same action.
func (ws *WebServer) handleFlushCache(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		httpx.WriteMethodNotAllowed(w, "POST")
		return
	}
	if ws.cache != nil {
		ws.cache.Flush()
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]bool{"flushed": true})
}

// handleSettings reads and updates the two server settings the dashboard is
// allowed to change directly. Credentials are deliberately not reachable here:
// they go through /api/config/server, which re-authenticates first.
func (ws *WebServer) handleSettings(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	switch r.Method {
	case http.MethodGet:
		view := ws.settingsView()
		if ws.sessions != nil {
			view.SessionIdleMinutes = int(ws.sessions.IdleTimeout() / time.Minute)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"server": view,
			"tls":    ws.tlsSettings.Snapshot(),
		})
	case http.MethodPost:
		r.Body = http.MaxBytesReader(w, r.Body, 64<<10)
		var req struct {
			PublicIP           string    `json:"public_ip"`
			PublicIPv6         *string   `json:"public_ipv6"`
			ProxyIPv6Enabled   *bool     `json:"proxy_ipv6_enabled"`
			APIBind            string    `json:"api_bind"`
			APIBindList        *[]string `json:"api_bind_list"`
			SessionIdleMinutes *int      `json:"session_idle_minutes"`
			HideLANReverseLogs *bool     `json:"hide_lan_reverse_logs"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			// Swallowing this used to make a malformed body look like a successful
			// no-op, which is how the API-bind toggle managed to report success
			// while changing nothing.
			httpx.WriteJSONError(w, http.StatusBadRequest, "Invalid request body")
			return
		}

		// Phase D: the idle window applies live on the manager and persists with
		// the server record, clamped to the accessor's rules. The clamp is computed
		// before any validation can still reject the request, and applied only
		// after it: a save that 400s on public_ip or 500s on the persist used to
		// leave the live timeout already moved, which is a change the operator was
		// told failed.
		var idleMinutes int
		if req.SessionIdleMinutes != nil {
			idleMinutes = database.NormalizeSessionIdleMinutes(*req.SessionIdleMinutes)
		}

		publicIP := strings.TrimSpace(req.PublicIP)
		if publicIP != "" && net.ParseIP(publicIP) == nil {
			httpx.WriteJSONError(w, http.StatusBadRequest, "public_ip must be an IP address")
			return
		}

		// The IPv6 fields are optional on the wire: absent means "leave this one
		// alone", while an explicit empty public_ipv6 clears the stored address.
		// The toggle may not be turned on without a usable address, otherwise the
		// panel would report IPv6 enabled while every proxied AAAA stayed sunk.
		current := ws.settings.Snapshot()
		publicIPv6 := strings.TrimSpace(current.PublicIPv6)
		if req.PublicIPv6 != nil {
			publicIPv6 = strings.TrimSpace(*req.PublicIPv6)
		}
		if publicIPv6 != "" {
			parsed, ok := netutil.ParsePublicIPv6(publicIPv6)
			if !ok {
				httpx.WriteJSONError(w, http.StatusBadRequest, "public_ipv6 must be a global IPv6 address")
				return
			}
			publicIPv6 = parsed.String()
		}
		proxyIPv6Enabled := current.ProxyIPv6Enabled
		if req.ProxyIPv6Enabled != nil {
			proxyIPv6Enabled = *req.ProxyIPv6Enabled
		}
		if proxyIPv6Enabled && publicIPv6 == "" {
			httpx.WriteJSONError(w, http.StatusBadRequest, "public_ipv6 is required when proxy IPv6 is enabled")
			return
		}

		apiBind := strings.TrimSpace(req.APIBind)
		// The value is load-bearing: it is the rule netutil.APIBindAllowsPeer
		// matches the REST API's immediate peer against. An unvalidated string
		// here (a typo, or "100.64.0.0/1o") would leave the gate in a state that
		// reads as "restricted" while the operator believed the API was reachable,
		// or the reverse — so accept only shapes ParseAPIBind understands: a bare
		// IP, a CIDR block, or the 127.0.0.1 / 0.0.0.0 sentinels.
		if apiBind != "" {
			if _, err := netutil.ParseAPIBind(apiBind); err != nil {
				httpx.WriteJSONError(w, http.StatusBadRequest, "api_bind must be an IP address or CIDR block (e.g. 127.0.0.1, 0.0.0.0, 100.64.0.0/10)")
				return
			}
		}

		// api_bind_list is the multi-CIDR rule (v3.1.0). It is validated the same
		// way the single field is and for the same reason: it is the rule the REST
		// gate matches the peer against, so a typo silently stored would leave the
		// gate reading "restricted" while the operator believed the API reachable,
		// or the reverse. Blank lines are dropped, not rejected, so a textarea entry
		// with a stray newline still saves.
		var apiBindList []string
		apiBindListSet := req.APIBindList != nil
		if apiBindListSet {
			apiBindList = netutil.NormalizeAPIBindList(*req.APIBindList)
			if _, err := netutil.ParseAPIBindList(apiBindList); err != nil {
				httpx.WriteJSONError(w, http.StatusBadRequest, "api_bind_list must be a list of IP addresses or CIDR blocks (e.g. 100.64.0.0/10, 203.0.113.5)")
				return
			}
		}

		// prevBind is read before the update so the log line below can report an
		// actual transition rather than "set to X" on every save.
		_, prevBind := ws.settings.Endpoint()
		prevList := ws.settings.GetAPIBindList()
		// The values read back from the record under the write lock are the ones
		// the running resolver must receive. They also avoid clobbering a
		// concurrent IPv6 save when this request only changed api_bind.
		finalPublicIPv6 := current.PublicIPv6
		finalProxyIPv6Enabled := current.ProxyIPv6Enabled
		if err := ws.settings.UpdateAndPersist(
			func(m *database.MutableSettings) {
				// An empty field means "leave this one alone", so a bind-only save
				// must not blank out the advertised IP.
				if publicIP != "" {
					m.PublicIP = publicIP
				}
				// Only write the IPv6 fields this request actually carried, so an
				// unrelated save cannot revert a concurrent IPv6 change.
				if req.PublicIPv6 != nil {
					m.PublicIPv6 = publicIPv6
				}
				if req.ProxyIPv6Enabled != nil {
					m.ProxyIPv6Enabled = proxyIPv6Enabled
				}
				// The list wins over the single field when both are set. A save that
				// carries the list is the multi-CIDR editor: storing a non-empty list
				// returns the single field to its loopback default so a later reader
				// cannot apply a stale single rule alongside the list, and storing an
				// empty list clears the list so the single field becomes authoritative
				// again — which is how the editor expresses "localhost only".
				if apiBindListSet {
					m.APIBindList = apiBindList
					if len(apiBindList) > 0 {
						m.APIBind = "127.0.0.1"
					}
				}
				if apiBind != "" {
					m.APIBind = apiBind
					m.APIBindList = nil
				}
				// The clamped value, not the raw request: the accessor clamps for
				// a reason, and storing the raw number would hand the next boot an
				// idle window the live manager never actually ran.
				if req.SessionIdleMinutes != nil {
					m.SessionIdleMinutes = idleMinutes
				}
				if req.HideLANReverseLogs != nil {
					m.HideLANReverseLogs = *req.HideLANReverseLogs
				}
			},
			func(s *database.ServerSettings) error {
				finalPublicIPv6 = s.PublicIPv6
				finalProxyIPv6Enabled = s.ProxyIPv6Enabled
				return ws.db.SetSetting("server", s)
			},
		); err != nil {
			log.Printf("[Web] Could not persist the server settings: %v", err)
			httpx.WriteJSONError(w, http.StatusInternalServerError, "Could not save settings")
			return
		}
		if ws.ipv6Setter != nil {
			ws.ipv6Setter(finalProxyIPv6Enabled, finalPublicIPv6)
		}
		if finalProxyIPv6Enabled != current.ProxyIPv6Enabled || finalPublicIPv6 != current.PublicIPv6 {
			ws.agentConfigChanged()
			log.Printf("[Web] Proxy IPv6 policy: enabled=%t public_ipv6=%q", finalProxyIPv6Enabled, finalPublicIPv6)
		}
		if req.SessionIdleMinutes != nil && ws.sessions != nil {
			ws.sessions.SetIdleTimeout(time.Duration(idleMinutes) * time.Minute)
			log.Printf("[Web] Dashboard session idle timeout set to %d minute(s)", idleMinutes)
		}
		if apiBindListSet && !slices.Equal(apiBindList, prevList) {
			if len(apiBindList) > 0 {
				log.Printf("[Web] REST API access gate set to list %v", apiBindList)
			} else {
				log.Printf("[Web] REST API access gate list cleared (single rule applies)")
			}
		} else if apiBind != "" && apiBind != prevBind {
			log.Printf("[Web] REST API access gate set to %s", apiBind)
		}
		_ = json.NewEncoder(w).Encode(ws.settingsView())
	default:
		httpx.WriteMethodNotAllowed(w, "GET, POST")
	}
}

// mutableDNSLocked returns the DNS settings for in-place mutation, materialising
// them from the database when this server was constructed without them.
//
// The nil guard used to substitute a blank struct, which the caller then
// persisted: adding a single upstream would overwrite the live "dns" record's
// ports, cache sizes and serve-stale window with zeros. Reading what is on disk
// first keeps an upstream edit to the upstream list.
// ws.dnsMu must be held.
func (ws *WebServer) mutableDNSLocked() *database.DNSSettings {
	if ws.dnsCfg == nil {
		cfg := &database.DNSSettings{}
		_ = ws.db.GetSetting("dns", cfg)
		ws.dnsCfg = cfg
	}
	return ws.dnsCfg
}

// PersistUpstreams writes the pool's current list into the DNS settings. The v3
// router mutates the pool directly, and the resolution view reads this record —
// without the write, a resolver added from Android never enables the encrypted
// transport or appears in the pickers until the daemon restarts.
func (ws *WebServer) PersistUpstreams(list []string) error {
	ws.dnsMu.Lock()
	defer ws.dnsMu.Unlock()
	cfg := ws.mutableDNSLocked()
	cfg.Upstreams = slices.Clone(list)
	if cfg.AdaptiveCurrent != "" && !slices.Contains(cfg.Upstreams, cfg.AdaptiveCurrent) {
		cfg.AdaptiveCurrent = ""
	}
	return ws.db.SetSetting("dns", cfg)
}

// addUpstream appends addr to the persisted upstream list and returns the new
// list. A failed write is rolled back so the running pool never runs ahead of
// what is on disk, and the lock is released before the caller answers the client.
func (ws *WebServer) addUpstream(addr string) (list []string, errMsg string, status int) {
	ws.dnsMu.Lock()
	defer ws.dnsMu.Unlock()

	cfg := ws.mutableDNSLocked()
	if slices.Contains(cfg.Upstreams, addr) {
		return nil, "Upstream already exists", http.StatusConflict
	}
	cfg.Upstreams = append(cfg.Upstreams, addr)
	if err := ws.db.SetSetting("dns", cfg); err != nil {
		cfg.Upstreams = cfg.Upstreams[:len(cfg.Upstreams)-1]
		return nil, "Could not persist the upstream list", http.StatusInternalServerError
	}
	return slices.Clone(cfg.Upstreams), "", 0
}

// removeUpstream drops addr from the persisted upstream list. The last resolver
// cannot be removed — an empty list fails every query that is not already cached.
func (ws *WebServer) removeUpstream(addr string) (list []string, errMsg string, status int) {
	ws.dnsMu.Lock()
	defer ws.dnsMu.Unlock()

	cfg := ws.mutableDNSLocked()
	remaining := make([]string, 0, len(cfg.Upstreams))
	removed := false
	for _, u := range cfg.Upstreams {
		if u == addr {
			removed = true
			continue
		}
		remaining = append(remaining, u)
	}
	if !removed {
		return nil, "Upstream not found", http.StatusNotFound
	}
	if len(remaining) == 0 {
		return nil, "Cannot remove the last upstream resolver", http.StatusBadRequest
	}
	previous := cfg.Upstreams
	previousAdaptive := cfg.AdaptiveCurrent
	cfg.Upstreams = remaining
	if cfg.AdaptiveCurrent == addr {
		cfg.AdaptiveCurrent = ""
	}
	if err := ws.db.SetSetting("dns", cfg); err != nil {
		cfg.Upstreams = previous
		cfg.AdaptiveCurrent = previousAdaptive
		return nil, "Could not persist the upstream list", http.StatusInternalServerError
	}
	return slices.Clone(remaining), "", 0
}

// handleUpstreamPresets serves the curated public-resolver catalogue used by
// the web and Android add-resolver browsers. It is read-only and deliberately
// keeps the provider logos out of the response: each client maps the stable
// provider ID to a bundled asset, so no third-party favicon request is made.
func (ws *WebServer) handleUpstreamPresets(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		httpx.WriteMethodNotAllowed(w, "GET, HEAD")
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"providers": upstream.PresetProviders()})
}

// handleUpstreamsAdd registers a new upstream DNS resolver at runtime
// (persists to the DNS settings bucket and hot-reloads the racing pool).
//
// POST only. It had no guard, so a GET with a body — or any other verb — added a
// resolver to the pool every query is then raced against. The dashboard has always
// sent POST; nothing needed to change on the client side for this.
func (ws *WebServer) handleUpstreamsAdd(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	if r.Method != http.MethodPost {
		httpx.WriteMethodNotAllowed(w, "POST")
		return
	}
	var req struct {
		Address string `json:"address"`
		IP      string `json:"ip"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		httpx.WriteJSONError(w, http.StatusBadRequest, "Invalid request")
		return
	}
	addr := strings.TrimSpace(req.Address)
	if addr == "" {
		addr = strings.TrimSpace(req.IP)
	}
	if addr == "" {
		httpx.WriteJSONError(w, http.StatusBadRequest, "Upstream address required (host:port)")
		return
	}
	// Normalize bare IPs to host:port. net.JoinHostPort is what brackets an
	// IPv6 literal (v2.1.0 B-06 remediation): string concatenation turned
	// 2001:db8::1 into 2001:db8::1:53, which parses as a DIFFERENT host, got
	// persisted, and pointed the resolver at a machine that was never chosen.
	// Accept a bare host, host:port, tls://host[:port] (DNS-over-TLS) or an
	// https:// URL (DNS-over-HTTPS). Normalising to the pool's canonical form
	// here means what gets persisted and de-duplicated is exactly the string the
	// pool keys its stats on — so a DoT/DoH entry round-trips through the
	// dashboard and can be removed by the same string.
	canonical, ok := upstream.NormalizeUpstream(addr)
	if !ok {
		httpx.WriteJSONError(w, http.StatusBadRequest, "Invalid upstream address (use host, host:port, tls://host, or https://host/dns-query — a port belongs after the host, not at the end of the path)")
		return
	}
	addr = canonical
	list, errMsg, status := ws.addUpstream(addr)
	if status != 0 {
		httpx.WriteJSONError(w, status, errMsg)
		return
	}
	ws.upstreams.SetUpstreams(list)
	// Give a newly added resolver a latency before the next poll paints it as
	// unmeasured. The probe is asynchronous so an unreachable address does not
	// hold the add response for the full probe timeout.
	go ws.upstreams.BenchmarkUpstream(addr)
	_ = json.NewEncoder(w).Encode(map[string]any{"success": true, "upstreams": list})
}

// handleUpstreamsDelete removes an upstream DNS resolver at runtime.
//
// POST only, like its counterpart above and for the same reason: removing the pool's
// last working resolver is not something a safe verb may do. The address arrives in
// the body, which is also why DELETE is not advertised — the dashboard sends POST,
// and a DELETE carrying a body is legal but nothing here asks for one.
func (ws *WebServer) handleUpstreamsDelete(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	if r.Method != http.MethodPost {
		httpx.WriteMethodNotAllowed(w, "POST")
		return
	}
	var req struct {
		Address string `json:"address"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Address == "" {
		httpx.WriteJSONError(w, http.StatusBadRequest, "Upstream address required")
		return
	}
	list, errMsg, status := ws.removeUpstream(strings.TrimSpace(req.Address))
	if status != 0 {
		httpx.WriteJSONError(w, status, errMsg)
		return
	}
	ws.upstreams.SetUpstreams(list)
	_ = json.NewEncoder(w).Encode(map[string]any{"success": true, "upstreams": list})
}

// handleBenchmark kicks off a latency probe of every configured upstream and
// returns immediately. The probe used to run inline and answer {"started":true}
// once it had in fact already finished, which held the request open for as long
// as the slowest unreachable resolver took to time out — and told the dashboard
// a lie that the dashboard then acted on by polling for results that were
// already stale.
//
// The daemon-owned benchmark runner collapses concurrent runs: the operator
// leaning on the button and root-local control receive one shared probe.
func (ws *WebServer) handleBenchmark(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	if r.Method != http.MethodPost {
		httpx.WriteMethodNotAllowed(w, "POST")
		return
	}
	if ws.upstreams == nil {
		httpx.WriteJSONError(w, http.StatusServiceUnavailable, "No upstream pool configured")
		return
	}
	if ws.benchmark == nil || !ws.benchmark.Start() {
		w.WriteHeader(http.StatusConflict)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"started": false,
			"running": true,
			"message": "A benchmark is already in progress",
		})
		return
	}

	w.WriteHeader(http.StatusAccepted)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"started": true,
		"running": true,
		"message": "Benchmark started; upstream latencies refresh as probes land",
	})
}

// diagnosticSettings returns the operator's diagnostic target record, loading it
// from the "diagnostics" settings key on first use and caching it after. It is
// safe on a WebServer built without a database (the lighter harnesses): the record
// is created in memory and edits persist nowhere, which is what those harnesses
// want.
//
// ws.diagMu must be held by the caller.
func (ws *WebServer) diagnosticSettings() *database.DiagnosticSettings {
	if ws.diagSettings == nil {
		rec := &database.DiagnosticSettings{}
		if ws.db != nil {
			_ = ws.db.GetSetting("diagnostics", rec)
		}
		ws.diagSettings = rec
	}
	return ws.diagSettings
}

// handleDiagnosticsTargets is the CRUD surface for the operator-owned diagnostic
// endpoints (v3.1.0). The built-in game presets were removed: the operator adds
// the servers they actually want to measure, and a run dials that list.
//
//	GET    — the current list
//	POST   — add or replace a target ({"name","host"}; an id-match replaces)
//	DELETE — remove a target (?host= or a JSON body {"host"})
//
// Every write validates through netutil.NormalizeDiagnosticHost so the stored
// address is the dial-ready host:port, then persists the whole record. The
// record is small, so a whole-record write is simpler than a per-entry bucket and
// cannot leave a half-written list.
func (ws *WebServer) handleDiagnosticsTargets(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")

	switch r.Method {
	case http.MethodGet:
		ws.diagMu.Lock()
		defer ws.diagMu.Unlock()
		_ = json.NewEncoder(w).Encode(ws.diagnosticSettings().Snapshot())

	case http.MethodPost:
		r.Body = http.MaxBytesReader(w, r.Body, 16<<10)
		var req struct {
			Name string `json:"name"`
			Host string `json:"host"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			httpx.WriteJSONError(w, http.StatusBadRequest, "Invalid request body")
			return
		}
		name := strings.TrimSpace(req.Name)
		if name == "" {
			httpx.WriteJSONError(w, http.StatusBadRequest, "name is required")
			return
		}
		host, err := netutil.NormalizeDiagnosticHost(req.Host)
		if err != nil {
			httpx.WriteJSONError(w, http.StatusBadRequest, err.Error())
			return
		}

		ws.diagMu.Lock()
		defer ws.diagMu.Unlock()
		rec := ws.diagnosticSettings()
		current := rec.GetTargets()
		// Replace an existing entry that names the same address; otherwise
		// append. Matching on the dial-ready host keeps a re-add of the same
		// server an edit rather than a duplicate.
		targets := make([]database.DiagnosticTarget, 0, len(current)+1)
		replaced := false
		for _, t := range current {
			if t.Host == host {
				targets = append(targets, database.DiagnosticTarget{Name: name, Host: host})
				replaced = true
				continue
			}
			targets = append(targets, t)
		}
		if !replaced {
			targets = append(targets, database.DiagnosticTarget{Name: name, Host: host})
		}
		if err := ws.persistDiagnosticTargetsLocked(rec, targets); err != nil {
			log.Printf("[Web] Could not persist diagnostic targets: %v", err)
			httpx.WriteJSONError(w, http.StatusInternalServerError, "Could not save the diagnostic target")
			return
		}
		_ = json.NewEncoder(w).Encode(rec.Snapshot())

	case http.MethodDelete:
		host := strings.TrimSpace(r.URL.Query().Get("host"))
		if host == "" {
			r.Body = http.MaxBytesReader(w, r.Body, 16<<10)
			var req struct {
				Host string `json:"host"`
			}
			if err := json.NewDecoder(r.Body).Decode(&req); err == nil {
				host = strings.TrimSpace(req.Host)
			}
		}
		if host == "" {
			httpx.WriteJSONError(w, http.StatusBadRequest, "host is required")
			return
		}
		// Accept either the operator's raw input or the stored dial-ready form:
		// the panel sends what it displayed, which is the normalised value, but a
		// hand-written curl often sends the bare host.
		normalized := host
		if h, err := netutil.NormalizeDiagnosticHost(host); err == nil {
			normalized = h
		}

		ws.diagMu.Lock()
		defer ws.diagMu.Unlock()
		rec := ws.diagnosticSettings()
		current := rec.GetTargets()
		targets := make([]database.DiagnosticTarget, 0, len(current))
		removed := false
		for _, t := range current {
			if t.Host == normalized || t.Host == host {
				removed = true
				continue
			}
			targets = append(targets, t)
		}
		if !removed {
			httpx.WriteJSONError(w, http.StatusNotFound, "No diagnostic target matches that host")
			return
		}
		if err := ws.persistDiagnosticTargetsLocked(rec, targets); err != nil {
			log.Printf("[Web] Could not persist diagnostic targets: %v", err)
			httpx.WriteJSONError(w, http.StatusInternalServerError, "Could not remove the diagnostic target")
			return
		}
		_ = json.NewEncoder(w).Encode(rec.Snapshot())

	default:
		httpx.WriteMethodNotAllowed(w, "GET, POST, DELETE")
	}
}

// persistDiagnosticTargetsLocked stores targets in the record and, when a
// database is attached, persists the whole record. On a persist failure the
// in-memory list is rolled back to what it was, so a failed save is never
// followed by a run that dials a list the operator was told was not saved.
//
// ws.diagMu must be held.
func (ws *WebServer) persistDiagnosticTargetsLocked(rec *database.DiagnosticSettings, targets []database.DiagnosticTarget) error {
	previous := rec.GetTargets()
	if _, err := rec.SetTargets(targets); err != nil {
		return err
	}
	if ws.db == nil {
		return nil
	}
	if err := ws.db.SetSetting("diagnostics", rec); err != nil {
		_, _ = rec.SetTargets(previous)
		return err
	}
	return nil
}

// handleDiagnosticsRun measures the server's own reachability to the operator's
// configured endpoints. POST only: one call opens a TLS/TCP connection per target
// to hosts outside this machine, and a verb the specification calls safe is one a
// browser may prefetch, repeat on a back-button, or fire from an <img src>. The
// session gate makes that mostly harmless — the token travels in a header an <img>
// cannot set — but that would leave the gate as the only thing between a page the
// operator is looking at and a burst of outbound dials.
func (ws *WebServer) handleDiagnosticsRun(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	if r.Method != http.MethodPost {
		httpx.WriteMethodNotAllowed(w, "POST")
		return
	}

	ws.diagMu.Lock()
	configured := ws.diagnosticSettings().GetTargets()
	ws.diagMu.Unlock()

	report := service.RunDiagnostics(configured)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"overall_score":   report.OverallScore,
		"overall_quality": report.OverallQuality,
		"avg_latency_ms":  report.AvgLatencyMs,
		"reachable":       report.Reachable,
		"total":           report.Total,
		"results":         report.Results,
		"timestamp":       report.Timestamp,
	})
}
