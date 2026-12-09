package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"digitdns/internal/aggregate"
	"digitdns/internal/bootstrap"
	"digitdns/internal/control"
	"digitdns/internal/core/cache"
	"digitdns/internal/core/dns"

	"digitdns/internal/core/matcher"
	"digitdns/internal/core/proxy"
	"digitdns/internal/core/resolution"
	"digitdns/internal/core/upstream"
	"digitdns/internal/crypto"
	"digitdns/internal/database"
	"digitdns/internal/geoip"
	"digitdns/internal/logbuffer"
	"digitdns/internal/netutil"
	"digitdns/internal/selfupdate"
	"digitdns/internal/service"
	"digitdns/internal/service/acme"
	"digitdns/internal/tui"
	"digitdns/internal/version"
	internalWeb "digitdns/internal/web"
	webAssets "digitdns/web"
	dnscryptlib "github.com/ameshkov/dnscrypt/v2"
)

func main() {
	dbPath := flag.String("db", "", "Path to database file (e.g. /opt/digitdns/data.db)")
	keyPath := flag.String("key", "", "Path to master encryption key (e.g. /opt/digitdns/master.key)")
	configPath := flag.String("config", "", "Path to config.json (default settings used when DB has no value)")
	bindHost := flag.String("host", "", "Override bind host IP (e.g. 0.0.0.0)")
	dnsPort := flag.Int("dns-port", 0, "Override DNS Port (e.g. 53)")
	webPort := flag.Int("web-port", 0, "Override Web Dashboard Port (e.g. 8080)")
	publicIP := flag.String("public-ip", "", "Override Server Public IP")
	daemonMode := flag.Bool("daemon", false, "Run as background server engine (for systemd)")
	serverMode := flag.Bool("server", false, "Run as background server engine")
	setupOnly := flag.Bool("setup", false, "Run the interactive first-run wizard (requires a terminal)")
	noSetup := flag.Bool("no-setup", false, "Skip the first-run wizard and generate credentials")
	adminUser := flag.String("admin-user", "", "Administrator username for a non-interactive first run (skips the wizard)")
	adminPassword := flag.String("admin-password", "", "Administrator password for a non-interactive first run (skips the wizard)")
	showVersion := flag.Bool("version", false, "Print version information")
	flag.Parse()

	// Capture the same lines the daemon writes to stderr/journald, bounded so a
	// long-running resolver cannot grow this in memory. The dashboard and app
	// read it through the authenticated system-log endpoint.
	logTail := logbuffer.New(2000, 1<<20)
	log.SetOutput(io.MultiWriter(os.Stderr, logTail))

	if *showVersion {
		_, exitCode := runPreDBCommand([]string{"-version"}, *configPath, os.Stdout, os.Stderr)
		if exitCode != 0 {
			os.Exit(exitCode)
		}
		return
	}

	if handled, exitCode := runPreDBCommand(preDBArgs(flag.Args(), *daemonMode || *setupOnly, *serverMode), *configPath, os.Stdout, os.Stderr); handled {
		if exitCode != 0 {
			os.Exit(exitCode)
		}
		return
	}

	// 1. Resolve DB and Key paths
	dPath := *dbPath
	if dPath == "" {
		if _, err := os.Stat("/opt/digitdns"); err == nil {
			dPath = "/opt/digitdns/data.db"
		} else {
			dPath = "data.db"
		}
	}

	kPath := *keyPath
	if kPath == "" {
		if _, err := os.Stat("/opt/digitdns"); err == nil {
			kPath = "/opt/digitdns/master.key"
		} else {
			kPath = "master.key"
		}
	}

	state, stateErr := bootstrap.ClassifyPaths(dPath, kPath)
	_, policyErr := storageInitializationAllowed(state, stateErr, *daemonMode || *setupOnly, *serverMode)
	if policyErr != nil {
		log.Fatalf("[Main] Refusing storage initialization: %v", policyErr)
	}

	// 2. Initialize AES-256-GCM AEAD Master Key. Reaching this call for a fresh
	// pair is authorized only by daemon/server mode above; incomplete pairs have
	// already failed without creating or replacing either file.
	cipher, err := crypto.LoadOrGenerateMasterKey(kPath)
	if err != nil {
		log.Fatalf("[Main] Failed to initialize cryptographic engine: %v", err)
	}

	// Storage maintenance needs the cipher for post-compaction validation but
	// must run before the normal exclusive open below, otherwise compact-db
	// would fail on the lock held by this same process.
	if handled, exitCode := runStorageCommand(flag.Args(), dPath, cipher, os.Stdout, os.Stderr); handled {
		if exitCode != 0 {
			os.Exit(exitCode)
		}
		return
	}

	// 3. Open the encrypted database. Existing stores are validated under the
	// same exclusive bbolt handle before any bucket or record migration can run;
	// fresh initialization uses a separate creation path.
	var db *database.DB
	if state == bootstrap.PathsComplete {
		db, err = database.OpenExisting(dPath, cipher)
	} else {
		db, err = database.Create(dPath, cipher)
	}
	if err != nil {
		// The overwhelmingly common cause is that the background daemon already
		// holds the bbolt file lock (bbolt is single-writer). `digitdns` in an SSH
		// session hits exactly this. Tell the operator what to do instead of a
		// bare "timeout" (v2.1.0 installer-feedback fix #4).
		if isLockTimeout(err) {
			log.Printf("[Main] The database at %s is locked — another DigitDNS service process owns the bbolt store.", dPath)
			log.Printf("[Main] Client commands do not need direct database access:")
			log.Printf("[Main]   1. Open the live control console: digitdns")
			log.Printf("[Main]   2. Show live status: digitdns status")
			log.Printf("[Main]   3. Flush the daemon cache: digitdns flush")
			log.Printf("[Main]   4. Use the web dashboard or inspect logs: journalctl -u digitdns -f")
			log.Fatalf("[Main] Refusing to start a second service process while the database is owned")
		}
		log.Fatalf("[Main] Failed to open database at %s: %v", dPath, err)
	}
	defer db.Close()

	// Detect mixed/stale deployments: version.json on disk vs embedded version
	checkVersionDrift(filepath.Dir(dPath))

	// 4. Load or Initialize Settings
	//
	// A hardcoded default password is a backdoor: identical on every install and
	// readable in the published source. Generate one per install instead, and
	// announce it once below if nothing else supplies a password.
	generatedAdminPassword := generateInitialPassword()
	serverSettings := &database.ServerSettings{
		PublicIP:      "127.0.0.1",
		BindHost:      "0.0.0.0",
		WebPort:       8080,
		AdminUsername: "admin",
		AdminPassword: generatedAdminPassword,
		APIKey:        crypto.GenerateAPIKey(),
		APIBind:       "127.0.0.1",
	}

	dnsSettings := &database.DNSSettings{
		Enabled:       true,
		Port:          53,
		DoTPort:       853,
		DoHPort:       8443,
		DoQPort:       853,
		DoQAuth:       "ip",
		Upstreams:     []string{"1.1.1.1:53", "8.8.8.8:53", "9.9.9.9:53", "1.0.0.1:53"},
		CacheSize:     20000,
		CacheMinTTL:   60,
		CacheMaxTTL:   86400,
		QueryTimeout:  2 * time.Second,
		FastestRacing: true,
		// Thirty seconds of grace past expiry: long enough to ride out an upstream
		// hiccup, short enough that nobody connects to an address that moved a
		// minute ago.
		ServeStaleSeconds: 30,
		// Withhold HTTPS/SVCB for proxied names so clients cannot discover QUIC
		// or origin address hints. Recommended on; the dashboard can opt out.
		ProxyLeakProtection: true,
	}

	sniSettings := &database.SNIProxySettings{
		Enabled:   true,
		HTTPPort:  80,
		HTTPSPort: 443,
		// The four extra game listeners (v2.2.0: settings, no longer literals in
		// the relay). These are the historical hardcoded values; a config file or
		// a persisted record overrides them field by field, and 0 disables one.
		GameChatTLSPort:     5223,
		GameChatXMPPPort:    5222,
		RiotRTMPort:         2099,
		RiotPatcherPort:     8393,
		Timeout:             120 * time.Second,
		EnableFragmentation: true,
		FragmentSize:        2,
		FragmentDelayMs:     5,
	}

	tlsSettings := &database.TLSSettings{
		Domain:        "",
		CertPath:      "certs/cert.pem",
		KeyPath:       "certs/key.pem",
		AutoRenewACME: false,
	}

	subscriptionSettings := &database.SubscriptionSettings{}
	authSettings := &database.AuthSettings{}
	certSettings := database.DefaultCertificateSettings()

	// Apply defaults from config.json if provided (values already stored in the
	// database always take precedence over these file defaults).
	var fileAccess *AccessConfig
	if *configPath != "" {
		warnExampleJWTSecret(*configPath)
		fileAccess = applyConfigFile(*configPath, serverSettings, dnsSettings, sniSettings, tlsSettings)
	}

	// Persisted database settings (if any) override file defaults. Load every
	// authoritative record before any bootstrap write or service construction.
	serverWasPersisted, err := db.SettingExists("server")
	if err != nil {
		log.Fatalf("[Main] Could not inspect persisted server settings: %v", err)
	}
	// The first-run wizard is a separate marker, not the presence of a server
	// record: a fresh install persists defaults early, and a database that dies
	// mid-wizard must come back to the wizard rather than to a panel with no
	// administrator. An upgraded database without the marker is complete.
	setupSt, err := loadSetupState(db, serverWasPersisted)
	if err != nil {
		log.Fatalf("[Main] Could not inspect the first-run state: %v", err)
	}
	if setupSt.Pending && !setupSt.Complete && *noSetup {
		if err := completeSetup(db); err != nil {
			log.Fatalf("[Main] Could not close the first-run state: %v", err)
		}
		setupSt.Complete = true
	}
	setupPending := setupSt.Pending && !setupSt.Complete
	// v2.2.0: an unknown source is refused by default. The file seed can still
	// say true, and a persisted record always wins (see MigrateDefaultAllowAll
	// below for how an upgrade converges), but the out-of-the-box contract is
	// whitelist — the product sells per-client accounts, and a resolver that
	// answers strangers was serving the product's non-paying half for free.
	allowAll := false
	if fileAccess != nil && fileAccess.PresentAllowAll {
		allowAll = fileAccess.AllowAll
	}
	var accessSettings struct {
		DoHTokens []string `json:"doh_tokens"`
		DoQTokens []string `json:"doq_tokens"`
	}
	if err := bootstrap.LoadPresentSettings(db,
		bootstrap.SettingSpec{Key: "server", Target: serverSettings},
		bootstrap.SettingSpec{Key: "dns", Target: dnsSettings},
		bootstrap.SettingSpec{Key: "sniproxy", Target: sniSettings},
		bootstrap.SettingSpec{Key: "tls", Target: tlsSettings},
		bootstrap.SettingSpec{Key: "certificates", Target: certSettings},
		bootstrap.SettingSpec{Key: "subscription", Target: subscriptionSettings},
		bootstrap.SettingSpec{Key: "auth", Target: authSettings},
		bootstrap.SettingSpec{Key: "allow_all", Target: &allowAll},
		bootstrap.SettingSpec{Key: "access", Target: &accessSettings},
	); err != nil {
		log.Fatalf("[Main] Refusing to start with unreadable persisted settings: %v", err)
	}
	// Non-interactive credentials from flags win over the config file and count
	// as a completed setup, so container platforms that inject secrets never see
	// the wizard.
	if *adminUser != "" || *adminPassword != "" {
		user := serverSettings.AdminUsername
		if *adminUser != "" {
			user = strings.TrimSpace(*adminUser)
		}
		password := serverSettings.AdminPassword
		if *adminPassword != "" {
			password = *adminPassword
		}
		if err := validateAdminIdentity(user, password); err != nil {
			log.Fatalf("[Main] Refusing the supplied administrator credentials: %v", err)
		}
		serverSettings.AdminUsername = user
		serverSettings.AdminPassword = password
	}
	if setupPending && serverSettings.AdminPassword != "" &&
		serverSettings.AdminPassword != exampleConfigPasswordPlaceholder &&
		serverSettings.AdminPassword != generatedAdminPassword {
		// Credentials supplied by the operator (an unattended installer, a
		// hand-written config) are a deliberate setup: do not replace them with a
		// wizard. Only a database with neither a server record nor a usable
		// password is a fresh install.
		if err := completeSetup(db); err != nil {
			log.Fatalf("[Main] Could not close the first-run state: %v", err)
		}
		setupPending = false
	}
	if setupPending {
		// The wizard creates the administrator; a generated password printed now
		// would be replaced a line later and only confuse the operator.
		serverSettings.AdminPassword = ""
	}

	// Retired strategy spellings ("", "fastest") become the explicit strategy
	// this release runs. Persist the migration once so every later read agrees
	// with the pool, and so the panel does not keep showing a value it no longer
	// offers.
	if dnsSettings.NormalizeResolution() {
		if err := db.SetSetting("dns", dnsSettings); err != nil {
			log.Printf("[Main] Warning: could not persist the resolution strategy migration: %v", err)
		}
	}

	// One-time v2.2.0 convergence: an upgrading database lands on the whitelist
	// default. The load above already ran and holds the pre-migration value; the
	// migration writes allow_all=false only when its marker is absent, so the
	// re-read below picks up either that fresh false or the operator's own
	// record — the DB wins over the file seed for this and every later boot.
	// A first boot with an explicit config.json value has no legacy record to
	// converge; the migration must not overwrite what the operator wrote.
	fileSeededAccess := !serverWasPersisted && fileAccess != nil && fileAccess.PresentAllowAll
	bootstrap.MigrateDefaultAllowAll(db, fileSeededAccess)
	if dbRecorded, err := db.SettingExists("allow_all"); err != nil {
		log.Fatalf("[Main] Could not inspect the persisted access mode: %v", err)
	} else if dbRecorded {
		if err := db.GetSetting("allow_all", &allowAll); err != nil {
			log.Fatalf("[Main] Could not read the persisted access mode: %v", err)
		}
	}

	// Local-plaintext hygiene (v2.1.0 A-04 remediation): a backup of the master
	// key left beside the live key, or a raw data.db copy, is exactly what a
	// leaked-backup incident is made of. The daemon cannot delete an operator's
	// files, but it must say why it objects.
	if _, err := os.Stat(filepath.Join(filepath.Dir(kPath), "master.key.bak")); err == nil {
		log.Printf("[Main] SECURITY WARNING: %s/master.key.bak exists. A plaintext key backup beside the live key is the whole database in readable form — move it offline (encrypted) and delete it.", filepath.Dir(kPath))
	}
	if _, err := os.Stat(filepath.Join(filepath.Dir(dPath), "data.db.bak")); err == nil {
		log.Printf("[Main] SECURITY WARNING: %s/data.db.bak exists. Combined with the key, that copy is every subscriber's plaintext — remove it once any needed restore is done.", filepath.Dir(dPath))
	}

	// Install the trusted-proxy allowlist BEFORE any listener can accept a
	// request: ClientIP refuses forwarding headers from an undeclared peer, so
	// with the default empty list every client is its own peer and a reverse
	// proxy must be declared here to be believed. Doing this after the listeners
	// come up would leave a window in which a spoofable header decides the
	// login-lockout key (v2.1.0 A-01 remediation).
	netutil.SetTrustedProxies(serverSettings.TrustedProxyCIDRs)
	if len(serverSettings.TrustedProxyCIDRs) > 0 {
		log.Printf("[Main] Trusted proxies: %v (forwarding headers believed from these only)", serverSettings.TrustedProxyCIDRs)
	} else {
		log.Printf("[Main] No trusted proxies configured; forwarding headers are ignored (set trusted_proxy_cidrs to enable)")
	}

	// An empty password means "log in with nothing", and the placeholder shipped in
	// the public config.example.json is a password everyone can read. Both are
	// treated as "no password supplied", so the generated one takes over and gets
	// announced and persisted below.
	if !setupPending && (serverSettings.AdminPassword == "" || serverSettings.AdminPassword == exampleConfigPasswordPlaceholder) {
		log.Printf("[Main] config.json carries no usable admin password (%q); generating one instead.", serverSettings.AdminPassword)
		serverSettings.AdminPassword = generatedAdminPassword
	}
	// A weak password is the era's real finding (audit #2): the tagged history
	// carries a live install whose admin_password was a five-digit number. A
	// short password silently weakens every secret that protects it, so refuse
	// it at boot with the fix in the message rather than booting a panel whose
	// credential can be guessed.
	if !setupPending && len(serverSettings.AdminPassword) < minAdminPasswordLength {
		log.Printf("[Main] Refusing to start: server.admin_password is shorter than %d characters. Set a strong one in config.json (or clear the field to have one generated and printed once).", minAdminPasswordLength)
		os.Exit(1)
	}
	if serverSettings.AdminUsername == "" {
		serverSettings.AdminUsername = "admin"
	}

	// Explicit CLI flags are the highest precedence override
	if *bindHost != "" {
		serverSettings.BindHost = *bindHost
	}
	if *dnsPort > 0 {
		dnsSettings.Port = *dnsPort
	}
	if *webPort > 0 {
		serverSettings.WebPort = *webPort
	}
	publicIPOverridden := false
	if *publicIP != "" && serverSettings.PublicIP != *publicIP {
		serverSettings.PublicIP = *publicIP
		publicIPOverridden = true
	}

	// settingsDirty collects every reason the "server" record needs rewriting, so
	// the daemon persists once, at the end, after the password has been hashed.
	// Writing earlier would put the plaintext on disk on the very first run.
	settingsDirty := !serverWasPersisted || publicIPOverridden

	// A missing master API key is not the same failure as a wrong one, and it used
	// to look identical from outside — see ensureAPIKey.
	if ensureAPIKey(serverSettings) {
		settingsDirty = true
	}

	// A database carried over by the installer's in-place migration still holds a
	// key stamped with HyperDNS's old marker, which this build's auth gate no
	// longer recognises. Rewrite the marker so the credential the operator
	// already has keeps working — see migrateAPIKeyPrefix.
	if migrateAPIKeyPrefix(serverSettings) {
		log.Printf("[Main] Master API key prefix migrated to %q; the secret itself is unchanged. Read the current key from Settings, the console's option 7, or Settings → REST API Gateway.", crypto.APIKeyPrefix)
		settingsDirty = true
	}

	// Auto-detect the public IPv4 when it is still a placeholder. The DNS handler
	// answers proxied domains with this address, so a loopback value silently
	// breaks every redirect.
	if isPlaceholderPublicIP(serverSettings.PublicIP) {
		if detected := detectPublicIP(); detected != "" {
			log.Printf("[Main] Auto-detected public IP: %s (was %q)", detected, serverSettings.PublicIP)
			serverSettings.PublicIP = detected
			settingsDirty = true
		} else {
			log.Printf("[Main] Warning: public IP is %q and auto-detection failed; proxied domains will not redirect correctly. Set it in Settings or with -public-ip.", serverSettings.PublicIP)
		}
	}

	// First run with no supplied password: the generated one is the only way in,
	// so print it once. This has to happen before the hashing step below, which
	// is the point at which the plaintext stops being recoverable.
	//
	// The plaintext goes to STDOUT ONLY (fmt.Println), never through the log
	// package (v2.1.0 A-04 remediation): log output is what systemd/journald and
	// the digitdns_out.log the service wrapper captures persist, and a rotating
	// log file is readable by anything that can read the box's logs. The banner
	// lines around it still go through log.Printf so they show up wherever the
	// operator looks; only the credential itself is stdout-only.
	if !setupPending && serverSettings.AdminPassword == generatedAdminPassword {
		log.Printf("[Main] No admin password was configured. Generated one for this install — printed to STDOUT below, NOT to this log.")
		log.Printf("[Main]     username : %s", serverSettings.AdminUsername)
		fmt.Println("──────────────────────────────────────────────────────────")
		fmt.Printf("  DigitDNS first-run credentials (save them now — shown once)\n")
		fmt.Printf("    username : %s\n", serverSettings.AdminUsername)
		fmt.Printf("    password : %s\n", generatedAdminPassword)
		fmt.Println("──────────────────────────────────────────────────────────")
	}

	// Migrate the admin password to a hash. Releases before v1.5.0 stored it as
	// plaintext, and config.json can only ever supply plaintext, so both cases
	// arrive here and are converted in place. Nothing else about the record
	// changes, which is what makes this safe to run against a live database.
	if migrateAdminPassword(serverSettings) {
		settingsDirty = true
	}

	// Generate the hidden admin path on the very first run, or when a database
	// migrated from a pre-v2.1 release has none. The path is a 16-character
	// lowercase hex string chosen by the CSPRNG; it is stored immediately so it
	// stays constant across restarts. It is a locator rather than a credential,
	// so the log is an acceptable place for it — and the operator needs it in
	// the same place the credentials were announced, which is the console.
	if !setupPending && ensureAdminPath(serverSettings) {
		log.Printf("[Main] ──────────────────────────────────────────────────────────")
		log.Printf("[Main] Generated admin panel path for this install:")
		log.Printf("[Main]     https://<domain>/%s/dash/login", serverSettings.AdminPath)
		log.Printf("[Main] Save it now — it is not printed again. Regenerate it in Settings.")
		log.Printf("[Main] ──────────────────────────────────────────────────────────")
		settingsDirty = true
	}

	// Seed the subscription record once. A database from before v2.1 has no
	// "subscription" record; the panel's own domain and port are exactly what
	// the subscriber links named before a separate origin existed, so they are
	// the seed. The presence of the record stops a later restart from
	// overwriting whatever the operator changed.
	subscriptionAutoSeeded := false
	if seeded, err := database.EnsureSubscriptionDefaults(subscriptionSettings, tlsSettings.Domain, serverSettings.WebPort, func(s *database.SubscriptionSettings) error {
		return db.SetSetting("subscription", s)
	}); err != nil {
		log.Printf("[Main] Warning: could not persist subscription settings: %v", err)
	} else if seeded {
		subscriptionAutoSeeded = true
		log.Printf("[Main] Subscription settings seeded from the panel origin (domain %q, port %d)", subscriptionSettings.Domain, subscriptionSettings.Port)
	}

	// Port-drift reconciliation (v2.2.0): the seed copies the panel port into
	// the subscription record, and a panel-port change made before this fix
	// updated only the server record. The stale copy then differed from
	// WebPort, which the listener logic read as a DELIBERATE separate portal
	// port — binding a subscriber listener on the port the operator had just
	// moved away from, served with the subscription record's certificate
	// (field report: ERR_CERT_COMMON_NAME_INVALID on the old dashboard URL).
	// repairSubscriptionPortDrift re-points the copy when the record still
	// carries the untouched-seed signature; a deliberately separate portal
	// port (different domain or its own certificate) is left alone.
	if repaired := repairSubscriptionPortDrift(subscriptionSettings, tlsSettings.Domain, serverSettings.WebPort, func(s *database.SubscriptionSettings) error {
		return db.SetSetting("subscription", s)
	}); repaired {
		log.Printf("[Main] Subscription record's port copy re-pointed to the panel port %d", serverSettings.WebPort)
	}

	if settingsDirty {
		if err := db.SetSetting("server", serverSettings); err != nil {
			log.Printf("[Main] Warning: could not persist server settings: %v", err)
		}
	}
	if isPlaceholderPublicIP(serverSettings.GetPublicIP()) {
		go retryPublicIPDetection(db, serverSettings)
	}
	// 5. Initialize Core Engine & Services
	c := cache.NewCache(dnsSettings.CacheSize, dnsSettings.CacheMinTTL, dnsSettings.CacheMaxTTL)
	// Serve-stale is only ever engaged once a refresher is installed (see
	// dns.NewHandler below), so setting the window here is safe even at zero.
	c.SetStaleWindow(time.Duration(dnsSettings.ServeStaleSeconds) * time.Second)
	if dnsSettings.ServeStaleSeconds > 0 {
		log.Printf("[Main] Cache serve-stale window: %ds", dnsSettings.ServeStaleSeconds)
	} else {
		log.Printf("[Main] Cache serve-stale: disabled (prefetch still active)")
	}
	m := matcher.NewMatcher()
	u := upstream.NewUpstreamPoolWithBootstrap(dnsSettings.Upstreams, dnsSettings.QueryTimeout, dnsSettings.FastestRacing, dnsSettings.ECSClientIP, dnsSettings.BootstrapDNS)
	// The first query after a restart should use the order the previous run
	// measured, before the startup benchmark has a chance to run.
	u.SetLatencySeedPath(filepath.Join(filepath.Dir(dPath), "upstream-latency.json"))
	if len(dnsSettings.BootstrapDNS) > 0 {
		log.Printf("[Upstream] Bootstrap DNS: %s", strings.Join(dnsSettings.BootstrapDNS, ", "))
	}
	keepCtx, keepCancel := context.WithCancel(context.Background())
	defer keepCancel()
	u.SetPolicy(upstream.Policy{
		Transport:       dnsSettings.EffectiveTransport(),
		Transports:      dnsSettings.Transports,
		DefaultUpstream: dnsSettings.DefaultUpstream,
		DefaultStrategy: dnsSettings.DefaultStrategy,
		AdaptiveCurrent: dnsSettings.AdaptiveCurrent,
		Profiles:        dnsSettings.Profiles,
	})
	u.SetAdvancedPolicy(upstream.AdvancedPolicy{
		KeepWarm:        dnsSettings.EffectiveKeepWarmMode(),
		KeepWarmEvery:   time.Duration(dnsSettings.EffectiveKeepWarmSeconds()) * time.Second,
		Hedge:           dnsSettings.EffectiveHedgeMode(),
		CircuitCooldown: time.Duration(dnsSettings.EffectiveCircuitCooldownSeconds()) * time.Second,
		Fallback:        dnsSettings.FallbackDNS,
	})
	u.StartKeepWarm(keepCtx)
	// The pool is deliberately not probed here. The constructor only seeds an
	// empty estimate, and a benchmark issued during boot competes with ACME, TLS
	// setup and the panel's own initialization — its figures describe that
	// contention, not the resolvers. The first probe is scheduled once the
	// listeners are up, below.
	// Keep probe health fresh and turn a quiet degradation into one log line,
	// without adding a probe to the query path.
	stopUpstreamHealth := u.RunHealthMonitor(0)
	defer stopUpstreamHealth()

	// Access mode was resolved with every other authoritative setting before any
	// bootstrap write; constructing services cannot turn a read failure into a
	// default value.
	clientService := service.NewClientService(db, allowAll)
	log.Printf("[Main] Access mode: allow_all=%v", allowAll)

	sniServer := proxy.NewServer(*sniSettings, serverSettings.BindHost, tlsSettings.Domain, clientService)
	sniServer.SetPublicAddrs(serverSettings.PublicIP, serverSettings.PublicIPv6)

	statsService := service.NewStatsService(db, sniServer.GetStats, c.GetStats)
	statsService.SetProxiedStatsSource(sniServer.GetProxiedStats)
	statsService.SetAgentRelayStatsSource(func() (int64, uint64, uint64, uint64) {
		agents, err := db.ListAgents()
		if err != nil {
			return 0, 0, 0, 0
		}
		now := time.Now()
		var active int64
		var total, refused, unreadable uint64
		for _, a := range agents {
			if !a.Enabled || a.LastSeen.IsZero() || now.Sub(a.LastSeen) > service.AgentOnlineFor {
				continue
			}
			active += a.ActiveRelays
			total += a.TotalRelays
			refused += a.RelaysRefused
			unreadable += a.RelaysUnreadable
		}
		return active, total, refused, unreadable
	})
	filterService := service.NewFilterService(db, m)
	queryLogService := service.NewQueryLogService(db, filepath.Join(filepath.Dir(dPath), "querylog.db"))
	queryLogService.Start()
	defer queryLogService.Stop()

	// 90-day aggregates live in their own bbolt file. A failure here must not
	// stop the resolver: the live log and everything else still work, and the
	// operator gets a clear log line instead of a daemon that will not boot.
	statsSettings, statsSettingsErr := db.LoadStatsSettings()
	if statsSettingsErr != nil {
		log.Printf("[Stats] could not read aggregate settings; using defaults: %v", statsSettingsErr)
		statsSettings = database.DefaultStatsSettings()
	}
	if statsSettings.Enabled {
		statsCfg := aggregate.DefaultConfig()
		statsCfg.RetentionDays = statsSettings.RetentionDays
		statsCfg.TopDomains = statsSettings.TopDomains
		statsCfg.TopClients = statsSettings.TopClients
		statsCfg.AnonymizeClients = statsSettings.AnonymizeClients
		statsCfg.ExcludeClients = statsSettings.ExcludeClients
		if agg, err := aggregate.Open(filepath.Join(filepath.Dir(dPath), "stats.db"), statsCfg); err != nil {
			log.Printf("[Stats] 90-day aggregate store disabled: %v", err)
		} else {
			statsService.SetAggregator(agg)
			log.Printf("[Stats] 90-day aggregate store: %s (retention=%dd, top=%d/%d, anonymize=%v)",
				agg.Path(), statsCfg.RetentionDays, statsCfg.TopDomains, statsCfg.TopClients, statsCfg.AnonymizeClients)
		}
	} else {
		log.Printf("[Stats] 90-day aggregate store disabled by settings")
	}

	// Both of these own a ticker goroutine, and both shutdown paths below (the TUI's
	// [0] Exit and the signal handler) leave through a return, so the defers run on
	// either one. Registered after the deferred db.Close() and therefore ahead of it:
	// the telemetry loop reads counters, not the database, but stopping the samplers
	// before the store they might reach for is the order that cannot be wrong.
	defer c.Close()
	defer statsService.Close()
	defer filterService.Close()

	// Custom rule state lives only in the database: the restore lands after every
	// other source so the operator's dashboard-saved lists win over anything
	// earlier, and they survive a restart unchanged.
	loadPersistedRules(db, m)

	// Named custom policy groups (v2.3): loaded after the flat rules so the
	// matcher's stored custom state is complete before the first query. The
	// service keeps the matcher and the database in sync on every edit.
	customGroupService := service.NewCustomGroupService(db, m)

	// Phase D: the operator's configured idle window wins when present, and it
	// is re-applied live from the dashboard (SessionManager.SetIdleTimeout).
	// The idle window is what the flowchart calls "active session in the last N
	// minutes"; the 7-day absolute ceiling caps a token that keeps being used
	// (and a stolen one) without forcing a fresh login every day.
	sessionManager := service.NewSessionManagerWithStore(7*24*time.Hour, 24*time.Hour, db)
	if idleMin := serverSettings.GetSessionIdleMinutes(); idleMin > 0 {
		sessionManager.SetIdleTimeout(time.Duration(idleMin) * time.Minute)
	}
	_ = sessionManager

	// Geo relay agents: the DNS handler needs the live assignment map on the hot
	// path, and the web layer keeps it current after every rules or agent change.
	relayRouter := service.NewRelayRouter()
	if err := relayRouter.Reload(db); err != nil {
		log.Printf("[Main] Warning: could not load relay agents: %v", err)
	}
	// Hub-side egress: SOCKS5 and WireGuard paths the relay can dial through.
	// The registry is loaded before any listener starts, and its health loop
	// keeps the DNS and SNI decisions current without touching the DB hot path.
	egressRegistry := service.NewEgressRegistry(db)
	if err := egressRegistry.Reload(); err != nil {
		log.Printf("[Main] Warning: could not load egress options: %v", err)
	}
	egressRegistry.Start(context.Background())
	defer egressRegistry.Stop()
	relayRouter.SetEgressRegistry(egressRegistry)
	// Local proxying is a property of this instance's routing rules, not of
	// relay mode. The predicate is installed before any listener accepts so the
	// dashboard's proxied-connection counters work with zero hubs configured.
	localProxied := func(host string) bool {
		action, _, _ := m.MatchDetailLower(host)
		return action == matcher.ActionProxy
	}
	sniServer.SetLocalProxyPredicate(localProxied)
	// Full-instance relay mode: this server can act as an agent for another
	// DigitDNS hub while keeping its own local proxying on the same listeners.
	relayModeManager := service.NewRelayModeManager(
		db, sniServer, sniSettings.HTTPSPort,
		func() string {
			snap := serverSettings.Snapshot()
			if !snap.ProxyIPv6Enabled {
				return ""
			}
			return snap.PublicIPv6
		},
		localProxied,
	)
	if err := relayModeManager.Start(context.Background()); err != nil {
		log.Printf("[Main] Warning: relay mode did not start: %v", err)
	}
	defer relayModeManager.Stop()
	relayRouter.SetClientEgressLookup(func(ip string) string {
		if c, ok := clientService.IsIPAllowed(ip); ok && c != nil {
			return c.DefaultEgress
		}
		return ""
	})
	// Alerts: evaluate relay/egress/client/upstream transitions on a timer and
	// deliver them through the configured channels. The checks are closures over
	// the live services, so no query path is instrumented and nothing blocks DNS.
	alertManager := service.NewAlertManager(db)
	alertManager.AddSource(func() []service.AlertEvent {
		agents, err := db.ListAgents()
		if err != nil {
			return nil
		}
		var out []service.AlertEvent
		limit := time.Duration(alertManager.Thresholds().AgentOfflineMinutes) * time.Minute
		for _, a := range agents {
			if !a.Enabled || a.LastSeen.IsZero() {
				continue
			}
			if time.Since(a.LastSeen) > limit {
				out = append(out, service.AlertEvent{
					Key: "agent:" + a.ID, Type: "agents", Severity: "warning",
					Title:   "Relay agent offline: " + a.Name,
					Message: fmt.Sprintf("%s (%s) has not heartbeated for %s.", a.Name, a.Country, time.Since(a.LastSeen).Round(time.Minute)),
				})
			}
		}
		return out
	})
	alertManager.AddSource(func() []service.AlertEvent {
		var out []service.AlertEvent
		for _, e := range egressRegistry.Views() {
			if !e.Enabled || e.Health != "offline" {
				continue
			}
			out = append(out, service.AlertEvent{
				Key: "egress:" + e.ID, Type: "egresses", Severity: "warning",
				Title:   "Egress offline: " + e.Name,
				Message: fmt.Sprintf("%s %s is offline: %s", e.Kind, e.Name, e.LastError),
			})
		}
		return out
	})
	alertManager.AddSource(func() []service.AlertEvent {
		v := relayModeManager.Status()
		if !v.Enabled || v.Online {
			return nil
		}
		return []service.AlertEvent{{
			Key: "relay-mode", Type: "relay_mode", Severity: "warning",
			Title:   "This server is not syncing with its relay hub",
			Message: fmt.Sprintf("Hub %s is offline or rejected the heartbeat: %s", v.HubURL, v.LastError),
		}}
	})
	alertManager.AddSource(func() []service.AlertEvent {
		clients, err := clientService.ListClientViews()
		if err != nil {
			return nil
		}
		var out []service.AlertEvent
		now := time.Now()
		for _, c := range clients {
			if !c.Enabled {
				continue
			}
			if c.QuotaExceeded {
				out = append(out, service.AlertEvent{
					Key: "client:" + c.ID + ":quota", Type: "clients", Severity: "warning",
					Title:   "Quota exhausted: " + c.Name,
					Message: fmt.Sprintf("%s has used its traffic allowance.", c.Name),
				})
			}
			if !c.ExpiresAt.IsZero() && now.After(c.ExpiresAt) {
				out = append(out, service.AlertEvent{
					Key: "client:" + c.ID + ":expired", Type: "clients", Severity: "warning",
					Title:   "Account expired: " + c.Name,
					Message: fmt.Sprintf("%s expired on %s.", c.Name, c.ExpiresAt.Format("2006-01-02")),
				})
			}
		}
		return out
	})
	alertManager.AddSource(func() []service.AlertEvent {
		return service.CertificateExpiryEvents(tlsSettings, certSettings, alertManager.Thresholds().CertExpiryDays)
	})
	alertManager.AddSource(func() []service.AlertEvent {
		if u == nil {
			return nil
		}
		var out []service.AlertEvent
		limit := alertManager.Thresholds().UpstreamErrorPercent
		for _, st := range u.GetUpstreamStats() {
			degraded := st.CircuitOpen || (st.RecentSamples >= 10 && st.RecentErrorRate*100 >= float64(limit))
			if !degraded {
				continue
			}
			out = append(out, service.AlertEvent{
				Key: "upstream:" + st.Address, Type: "upstreams", Severity: "warning",
				Title:   "Upstream circuit open: " + st.Address,
				Message: fmt.Sprintf("%s is failing repeatedly: %s", st.Address, st.LastError),
			})
		}
		return out
	})
	alertManager.Start(context.Background())

	sniServer.SetRelayTarget(func(hostname, clientIP string) proxy.RelayDialTarget {
		target, _ := relayRouter.LookupFor(hostname, clientIP)
		return proxy.RelayDialTarget{
			Kind: target.Kind, EgressID: target.EgressID, EgressName: target.EgressName,
			EgressKind: target.EgressKind, FailClosed: target.FailClosed, Healthy: target.Healthy,
		}
	}, egressRegistry)
	dnsHandler := dns.NewHandler(clientService, c, m, u, statsService, serverSettings.PublicIP)
	dnsHandler.SetQueryLogSink(queryLogService.Push, queryLogService.Enabled)
	dnsHandler.SetEngineEnabled(!dnsSettings.EngineDisabled)
	sniServer.SetEngineEnabled(dnsHandler.EngineEnabled)
	// DNSSEC validation is opt-in and startup-only. With it off, the upstream's
	// AD bit is passed through exactly as before; with it on, only an answer this
	// hub validated itself can carry AD.
	if dnsSettings.DNSSECValidation {
		if err := dnsHandler.EnableDNSSEC(dnsSettings.DNSSECTrustAnchors); err != nil {
			log.Printf("[DNS] DNSSEC validation disabled: %v", err)
		} else {
			log.Printf("[DNS] DNSSEC validation enabled (root trust anchors, NSEC/NSEC3 denial)")
		}
	} else {
		log.Printf("[DNS] DNSSEC validation: off (upstream AD is passed through)")
	}
	dnsHandler.SetProxyLeakProtection(dnsSettings.ProxyLeakProtection)
	dnsHandler.SetBlockPolicy(filterService.BlockPolicy)
	dnsHandler.SetRelayLookup(func(domain, clientIP string) dns.RelayTarget {
		target, _ := relayRouter.LookupFor(domain, clientIP)
		out := dns.RelayTarget{
			Kind: target.Kind, AgentID: target.AgentID, AgentName: target.Name,
			Country: target.Country, EgressID: target.EgressID, EgressName: target.EgressName,
			EgressKind: target.EgressKind, FailClosed: target.FailClosed, Healthy: target.Healthy,
			FallbackReason: target.FallbackReason,
		}
		if target.Kind == "agent" {
			out.IPv4, out.IPv6 = target.IPv4, target.IPv6
		}
		return out
	})
	// v2.5: publish the server's IPv6 for proxied AAAA when one is configured, so
	// IPv6 clients reach the SNI proxy over v6 instead of being forced to IPv4.
	dnsHandler.SetPublicIPv6(serverSettings.PublicIPv6)
	dnsHandler.SetProxyIPv6Enabled(serverSettings.ProxyIPv6Enabled)
	if serverSettings.ProxyIPv6Enabled && strings.TrimSpace(serverSettings.PublicIPv6) == "" {
		log.Printf("[Main] Warning: proxy IPv6 is enabled but public_ipv6 is empty; proxied AAAA stays sunk")
	}
	// v2.6 self-service reachability: teach the resolver its own service names
	// (panel domain, the DoH/DoT host, and the subscriber-portal domain) so it
	// answers them with the public IP ahead of the access whitelist. Without this,
	// a subscriber whose IP changed — and has therefore fallen off the whitelist —
	// gets REFUSED for the very portal link they need to re-register from.
	// RFC 9462 resolver discovery: advertise this server's own DoH endpoint so
	// a device upgrades to us instead of discovering an upstream resolver and
	// bypassing the policy engine. The certificate name wins over the configured
	// DoT domain when a BYO pair records one, because that is the name the
	// listener actually serves.
	ddrHostFor := func(tlsDomain, dotDomain string) string {
		if c := certSettings.Get(database.CertPurposeDoT).Domain; strings.TrimSpace(c) != "" {
			return c
		}
		if strings.TrimSpace(dotDomain) != "" {
			return dotDomain
		}
		return tlsDomain
	}
	applySelfDomains := func(tlsDomain, dotDomain, subDomain string) {
		dnsHandler.SetSelfDomains([]string{tlsDomain, dotDomain, subDomain})
		dnsHandler.SetDDRHost(ddrHostFor(tlsDomain, dotDomain))
	}
	dnsHandler.SetDDRTransport(!dnsSettings.DoHDisabled, dnsSettings.DoHPort,
		dnsSettings.DoH3Enabled && !dnsSettings.DoH3Disabled && !dnsSettings.DoHDisabled)
	applySelfDomains(tlsSettings.Domain, tlsSettings.DoTDomain, subscriptionSettings.Domain)
	dohHandler := dns.NewDoHHandler(dnsHandler)

	// DoH bearer tokens (v2.1.0 B-07 remediation): config.json's access block
	// used to parse doh_tokens and drop them on the floor, while the dashboard's
	// DoH Secret Tokens card wrote the same list into the "access" record that
	// nothing read. Now: config values seed the record, and the DoH handler
	// enforces it — a non-empty list makes ?token= mandatory.
	var dohTokens []string
	{
		dohTokens = accessSettings.DoHTokens
		if fileAccess != nil && len(fileAccess.DoHTokens) > 0 {
			// config.json wins for a fresh install; the dashboard's saved list
			// is the runtime surface afterwards.
			if len(dohTokens) == 0 {
				dohTokens = fileAccess.DoHTokens
				if err := db.SetSetting("access", map[string]any{
					"doh_tokens": dohTokens,
					"doq_tokens": accessSettings.DoQTokens,
				}); err != nil {
					log.Printf("[Main] Warning: could not seed DoH tokens into the access record: %v", err)
				} else {
					log.Printf("[Main] Seeded %d DoH token(s) from config.json into the access record", len(dohTokens))
				}
			} else {
				log.Printf("[Main] Warning: config.json doh_tokens ignored — the access record already holds %d token(s) from the dashboard", len(dohTokens))
			}
		}
		if len(dohTokens) > 0 {
			dohHandler.SetDoHTokens(dohTokens)
			log.Printf("[Main] DoH token enforcement: %d token(s) active", len(dohTokens))
		}
	}
	if fileAccess != nil && (len(fileAccess.AllowedIPs) > 0 || len(fileAccess.BlockedIPs) > 0) {
		log.Printf("[Main] Warning: config.json access.allowed_ips/blocked_ips are not implemented in this build and are ignored — the access model is subscriber accounts (allowed_ips) plus allow_all, not a global IP list.")
	}

	// Per-source query rate limit. The key is honoured even when set to 0, which
	// is how an operator turns limiting off; absent from the file leaves the
	// built-in default, because allow_all defaults to true and an unmetered
	// resolver amplifies whatever source address a flood claims to come from.
	if fileAccess != nil && fileAccess.PresentRateLimit {
		dnsHandler.SetRateLimit(fileAccess.RateLimitQPS)
		if fileAccess.RateLimitQPS > 0 {
			log.Printf("[Main] DNS rate limit: %d qps per source", fileAccess.RateLimitQPS)
		} else {
			log.Printf("[Main] DNS rate limit: disabled by config")
		}
	}

	// The limiter drops a UDP flood without replying, so nothing in the panel would
	// otherwise show that it fired. Wired after SetRateLimit so the reported limit
	// is the one actually in force.
	statsService.SetGuardStatsSource(func() (uint64, int) {
		return dnsHandler.RateLimited(), dnsHandler.RateLimitQPS()
	})

	// Serve-stale hides a dead upstream from clients on purpose, which also hides it
	// from the operator. These counters are the only place that failure is visible
	// before the grace window closes and names start going dark.
	statsService.SetPrefetchStatsSource(c.PrefetchStats)

	// The proxy's two non-relay outcomes. A connection that names no destination
	// never becomes a relay, so it appears in none of the relay figures — and it is
	// exactly the shape a proxied name whose traffic this relay cannot carry takes
	// on the wire.
	statsService.SetProxyGuardDetailSource(func() service.ProxyGuardStats {
		d := sniServer.GuardStatsDetail()
		return service.ProxyGuardStats{
			Refused:         d.Refused,
			Unreadable:      d.Unreadable,
			UnreadableKnown: d.UnreadableKnown,
			Malformed:       d.Malformed,
			Blocked:         d.Blocked,
			Self:            d.Self,
			Quota:           d.Quota,
			TableFull:       d.TableFull,
			ResolveFailed:   d.ResolveFailed,
			RelayHost:       d.RelayHost,
			Flood:           d.Flood,
			QUICRejected:    d.QUICRejected,
			QUICIgnored:     d.QUICIgnored,
			QUICLimited:     d.QUICLimited,
		}
	})

	webServer := internalWeb.NewWebServer(
		db,
		clientService,
		statsService,
		c,
		m,
		u,
		dohHandler,
		serverSettings,
		tlsSettings,
		dnsSettings,
		sessionManager,
		webAssets.StaticFS,
	)
	webServer.SetSubscriptionSettings(subscriptionSettings)
	webServer.SetCertificateSettings(certSettings)
	// The live SSE stream pushes this compact snapshot once a second; the HTTP
	// poll remains the fallback and still serves other latency ranges.
	statsService.SetStatsSnapshotSource(webServer.StatsSnapshot)
	// The DNSSEC card compares this startup snapshot with the saved record to
	// report whether a restart is pending. It is set before listeners start.
	webServer.SetDNSSECStatus(dnsHandler.DNSSECEnabled(), dnsSettings.DNSSECTrustAnchors)
	webServer.SetDNSSECApplier(dnsHandler.SetDNSSEC)
	webServer.SetProxyLeakProtectionSetter(dnsHandler.SetProxyLeakProtection)
	webServer.SetDDRTransportApplier(dnsHandler.SetDDRTransport)
	webServer.SetIPv6PolicySetter(func(enabled bool, address string) {
		dnsHandler.SetPublicIPv6(address)
		dnsHandler.SetProxyIPv6Enabled(enabled)
	})
	webServer.SetFilterService(filterService)
	filterService.Start()

	// Server-location flag support: a GeoLite2-format database kept in the data
	// directory, refreshed in the background. A missing or unreadable file costs
	// nothing but the flag, and the download is scheduled off the startup path.
	geoIP := geoip.New(filepath.Dir(dPath), geoip.DefaultSource)
	if err := geoIP.Load(); err != nil {
		log.Printf("[GeoIP] %v — continuing without a database until the next update", err)
	}
	geoIP.StartUpdater(context.Background())
	webServer.SetGeoIP(geoIP)
	dnsHandler.SetGeoIPCountry(geoIP.Country)
	webServer.SetAuthSettings(authSettings)
	webServer.SetCustomGroupService(customGroupService)
	webServer.SetRelayRouter(relayRouter)
	webServer.SetAlertManager(alertManager)
	webServer.SetEgressRegistry(egressRegistry)
	dnsQueryHost := strings.TrimSpace(serverSettings.BindHost)
	if dnsQueryHost == "" || dnsQueryHost == "0.0.0.0" || dnsQueryHost == "::" {
		dnsQueryHost = "127.0.0.1"
	}
	webServer.SetDNSQueryAddr(net.JoinHostPort(dnsQueryHost, strconv.Itoa(dnsSettings.Port)))
	webServer.SetQueryLogService(queryLogService)
	webServer.SetRelayModeManager(relayModeManager)
	webServer.SetEngineSetter(dnsHandler.SetEngineEnabled)
	webServer.SetEngineState(dnsHandler.EngineEnabled)
	webServer.SetSystemLog(logTail)
	// v2.8: a runtime domain change re-applies the resolver's self-name set, so a
	// retired operator domain stops answering and the new one starts (audit
	// needs-validation fix — before, only the startup set existed).
	webServer.SetSelfDomainRefresher(func(tlsDomain, dotDomain, subDomain string) {
		applySelfDomains(tlsDomain, dotDomain, subDomain)
		log.Printf("[Main] Self-service DNS names refreshed (panel %q, DoT %q, portal %q)", tlsDomain, dotDomain, subDomain)
	})

	// v2.6 self-update: let the dashboard check the main-branch version and apply
	// a SHA256-verified binary swap + restart. It is handed the running binary and
	// the data files to snapshot before any swap; those files are otherwise never
	// touched, which is what keeps an update from losing subscribers or the admin
	// credential (the pre-update backup lands in <data-dir>/backups).
	if exePath, exeErr := os.Executable(); exeErr == nil {
		cfgForBackup := *configPath
		if cfgForBackup == "" {
			cfgForBackup = filepath.Join(filepath.Dir(dPath), "config.json")
		}
		backupDir := filepath.Join(filepath.Dir(dPath), "backups")
		webServer.SetUpdater(selfupdate.New(exePath, []string{dPath, kPath, cfgForBackup}, backupDir))
	} else {
		log.Printf("[Main] Self-update disabled: could not resolve the running binary path: %v", exeErr)
	}

	// v2.2.0: the embedded ACME client replaces certbot/acme.sh. It ships in
	// the binary (an offline install can issue the moment it has internet,
	// with no packages to install) and serves HTTP-01 out of the port-80
	// listener that is already running, so issuance no longer stops the
	// service. The account key persists like any other setting, encrypted.
	var acmeAccountKey []byte
	var acmeState struct {
		AccountKeyPEM []byte `json:"account_key"`
	}
	if err := db.GetSetting("acme", &acmeState); err == nil && len(acmeState.AccountKeyPEM) > 0 {
		acmeAccountKey = acmeState.AccountKeyPEM
	}
	acmeDir := "/opt/digitdns/certs/acme"
	if _, err := os.Stat("/opt/digitdns"); err != nil {
		acmeDir = "certs/acme" // a non-installed (dev) run keeps its tree local
	}
	_, acmeContactEmail := tlsSettings.ACMEContact()
	acmeManager := acme.NewManager("", acmeContactEmail, acmeDir, acmeAccountKey)
	webServer.SetACMEManager(acmeManager)
	// The SNI proxy serves the challenges on its port-80 listener; when the
	// proxy is disabled and a domain is configured, the manager binds :80 for
	// itself inside Issue (challenge-only).
	sniServer.SetChallengeResponder(acmeManager)

	// The web panel and local control protocol must operate on the same benchmark
	// gate and login-attempt tracker. Separate copies would let the two management
	// surfaces disagree about a running benchmark or cleared lockout.
	benchmarkRunner := service.NewBenchmarkRunner(u.BenchmarkAll)
	loginAttempts := service.NewLoginAttemptTracker()
	webServer.SetControlState(benchmarkRunner, loginAttempts)

	controlAdapter := &daemonControl{
		db:        db,
		clients:   clientService,
		stats:     statsService,
		cache:     c,
		upstreams: u,
		settings:  serverSettings,
		auth:      authSettings,
		sessions:  sessionManager,
		lockouts:  loginAttempts,
		benchmark: benchmarkRunner,
		audit:     log.Default(),
		dnsCfg:    dnsSettings,
		sniCfg:    sniSettings,
		tlsCfg:    tlsSettings,
		subs:      subscriptionSettings,
	}
	controlOps := control.NewDaemonOperations(control.DaemonDependencies{
		Status:    controlAdapter,
		Clients:   controlAdapter,
		Cache:     c,
		Benchmark: benchmarkRunner,
		Settings:  controlAdapter,
	})

	// 6. Handle the one remaining pre-listener local utility. Informational and
	// daemon-client commands were dispatched before storage access above.
	args := flag.Args()
	if len(args) > 0 && strings.ToLower(args[0]) == "uninstall" {
		tui.UninstallDigitDNS()
		return
	}

	// Panel certificate first-run issuance (installer contract: panel is
	// HTTPS-only on a domain).
	//
	// v2.2.0 ORDER REVERSAL: listeners first, issuance second. The embedded
	// client serves the HTTP-01 challenge out of the SNI proxy's port-80
	// listener, which has to be accepting before the CA's validator connects —
	// the exact opposite of the v2.1 certbot constraint (certbot needed to
	// bind :80 itself, so it had to run before the proxy did).
	//
	// The control socket is also up by this point, and the DNS resolver is
	// either started or fatally failed, so an issuance that takes a minute
	// delays only the TLS-bearing listeners — port 53 is already answering.
	if setupPending {
		setupOpts := firstRunOptions{
			DB: db, Server: serverSettings, DNS: dnsSettings, TLS: tlsSettings,
			Clients: clientService, Upstreams: u,
			Subscription: subscriptionSettings, SubscriptionAutoSeeded: subscriptionAutoSeeded,
			SetupPort: serverSettings.WebPort, PublicIP: serverSettings.PublicIP,
			Version: version.Get().Display,
		}
		terminal := *setupOnly || (!*daemonMode && stdinIsInteractive(os.Stdin)) || (inContainer() && stdinIsInteractive(os.Stdin))
		if err := runFirstRunSetup(context.Background(), setupOpts, *setupOnly, terminal); err != nil {
			log.Fatalf("[Setup] %v", err)
		}
		if *setupOnly {
			log.Printf("[Setup] Complete; the service will serve the panel on port %d", serverSettings.WebPort)
			return
		}
		log.Printf("[Setup] Complete; starting the panel on port %d", serverSettings.WebPort)
	} else if *setupOnly {
		log.Printf("[Setup] This installation is already configured; nothing to do.")
		return
	}

	if sniSettings.Enabled {
		if err := sniServer.Start(); err != nil {
			log.Printf("[Main] Warning: SNI Proxy: %v", err)
		}
	}
	webServer.StartACMEIfNeeded()

	tlsConfig, err := service.LoadOrGenerateTLSConfig(tlsSettings, certSettings.Get(database.CertPurposePanel).AllowSelfSigned)
	if err != nil {
		// With a domain configured this is the "no trusted certificate" case:
		// the panel listener below refuses to start for the same reason, so
		// the daemon exits with a clear journal. DoT and the DoH/8443 listener
		// simply stay down (a nil config skips them) — port 53 keeps answering
		// for as long as the process lives.
		log.Printf("[Main] TLS configuration error: %v", err)
	}

	// The DoT/DoH listeners can carry a certificate of their own (the custom
	// DoH/DoT domain, v2.2.0). The holder is created before the DNS server so
	// the source is wired at construction; a later issue for that name
	// hot-swaps through it without touching the listeners. No pair / no
	// domain = nil source = the transports ride the panel certificate.
	var dotHolder *internalWeb.CertHolder
	dotCfg := certSettings.Get(database.CertPurposeDoT)
	d := tlsSettings.GetDoTDomain()
	if dotCfg.Domain != "" {
		d = dotCfg.Domain
	}
	if d != "" {
		crt := filepath.Join(acmeDir, d+".crt")
		key := filepath.Join(acmeDir, d+".key")
		// A BYO or wildcard pair is recorded with its actual paths. The
		// ACME-directory convention only applies when no pair is recorded.
		if dotCfg.CertPath != "" && dotCfg.KeyPath != "" {
			crt, key = dotCfg.CertPath, dotCfg.KeyPath
		}
		validateErr := internalWeb.ValidatePanelCertificate(crt, key, d)
		if dotCfg.AllowSelfSigned {
			validateErr = internalWeb.ValidateCertificateForDomain(crt, key, d, true)
		}
		if validateErr != nil {
			log.Printf("[TLS] Configured DoH/DoT domain %s has no valid certificate yet (%v) — the transports serve the panel certificate; issue one from Settings", d, validateErr)
		} else {
			dotHolder = internalWeb.NewCertHolderLoading(crt, key)
			log.Printf("[TLS] DoT/DoH listeners will serve the certificate for %s", d)
		}
	}
	// The DoH listener gets the restricted surface, not BuildHandler: the DoH
	// port answers /dns-query and the public portal routes, and never the
	// admin namespace (Mantis v2.1.0 finding #1).
	dnsServer := dns.NewServer(dnsHandler, tlsConfig, webServer.BuildDoHHandler(), dohHandler, serverSettings.BindHost, dns.TransportConfig{
		Port:             dnsSettings.Port,
		DoTPort:          dnsSettings.DoTPort,
		DoHPort:          dnsSettings.DoHPort,
		DoQPort:          dnsSettings.DoQPort,
		DoQEnabled:       dnsSettings.DoQEnabled,
		DoQAuth:          dnsSettings.DoQAuth,
		DoQTokenDomain:   dnsSettings.DoQTokenDomain,
		DoH3Enabled:      dnsSettings.DoH3Active(),
		PlainDNSDisabled: dnsSettings.PlainDNSDisabled,
		DoHDisabled:      dnsSettings.DoHDisabled,
		DoTDisabled:      dnsSettings.DoTDisabled,
		DoTAuth:          dnsSettings.DoTAuth,
		DoTTokenDomain:   dnsSettings.DoTTokenDomain,
		MTLSEnabled:      dnsSettings.MTLSEnabled,
		MTLSCAPEM:        dnsSettings.MTLSCAPEM,
		DNSCryptEnabled:  dnsSettings.DNSCryptEnabled,
		DNSCryptPort:     dnsSettings.DNSCryptPort,
	})
	// Tokens are enforced per connection, but the listener must see them before
	// Start or a boot with DoQ already enabled would refuse every connection.
	// The dashboard applier keeps them current after this initial seed.
	dnsServer.SetDoQTokens(accessSettings.DoQTokens)
	dnsServer.SetDoTTokens(dnsSettings.DoTTokens)
	if dotHolder != nil {
		dnsServer.SetDOTCertSource(dotHolder)
	}
	// The rebind hook carries the source to install, not just a signal: a
	// dedicated domain's first issuance constructs its holder mid-process and
	// lands it here, and a cleared domain lands nil so the transports fall
	// back to the panel pair. Set + rebind under the DNS server's own lock is
	// what keeps the stored record and the live listeners the same fact.
	webServer.SetDOTCertHolder(dotHolder, func(src *internalWeb.CertHolder) error {
		// src is *certHolder-typed, so a cleared dedicated domain arrives as a
		// typed nil. Passing it straight through made the interface non-nil and
		// installed a method value on a nil receiver — a panic on the next DoT
		// handshake. The DNS server also normalises this now; converting here
		// keeps the call site honest.
		if src == nil {
			dnsServer.SetDOTCertSource(nil)
		} else {
			dnsServer.SetDOTCertSource(src)
		}
		return dnsServer.RebindTLS()
	})
	// The transport card applies DoQ/DoH3 changes to the running server. Tokens
	// are carried separately so the DoQ listener can install them without
	// rebuilding the DoH3 listener.
	webServer.SetTransportApplier(func(cfg database.DNSSettings, tokens []string) error {
		dnsServer.SetDoQTokens(tokens)
		dnsServer.SetDoTTokens(cfg.DoTTokens)
		return dnsServer.ApplyTransports(dns.TransportConfig{
			Port:             cfg.Port,
			DoTPort:          cfg.DoTPort,
			DoHPort:          cfg.DoHPort,
			DoQPort:          cfg.DoQPort,
			DoQEnabled:       cfg.DoQEnabled,
			DoQAuth:          cfg.DoQAuth,
			DoQTokenDomain:   cfg.DoQTokenDomain,
			DoH3Enabled:      cfg.DoH3Active(),
			PlainDNSDisabled: cfg.PlainDNSDisabled,
			DoHDisabled:      cfg.DoHDisabled,
			DoTDisabled:      cfg.DoTDisabled,
			DoTAuth:          cfg.DoTAuth,
			DoTTokenDomain:   cfg.DoTTokenDomain,
			MTLSEnabled:      cfg.MTLSEnabled,
			MTLSCAPEM:        cfg.MTLSCAPEM,
			DNSCryptEnabled:  cfg.DNSCryptEnabled,
			DNSCryptPort:     cfg.DNSCryptPort,
		})
	})
	webServer.SetDNSCryptApplier(func(rc *dnscryptlib.ResolverConfig, cert *dnscryptlib.Cert) error {
		dnsServer.SetDNSCryptConfig(rc, cert)
		return nil
	})
	webServer.SetDNSCryptStatusSource(dnsServer.DNSCryptStatus)
	webServer.SetTransportStatusSource(dnsServer.TransportStatus)
	webServer.SetTransportListenerSource(func() internalWeb.TransportListeners {
		doh3, doq, _ := dnsServer.TransportStatus()
		dnscryptListening, _, _ := dnsServer.DNSCryptStatus()
		return internalWeb.TransportListeners{
			PlainDNS: dnsServer.PlainDNSListening(),
			DoT:      dnsServer.DoTListening(),
			DoH:      dnsServer.DoHListening(),
			DoH3:     doh3,
			DoQ:      doq,
			DNSCrypt: dnscryptListening,
		}
	})
	webServer.SetTransportMetricsSource(func() internalWeb.TransportMetrics {
		m := dnsServer.TransportMetrics()
		return internalWeb.TransportMetrics{
			DoH3Requests:         m.DoH3Requests,
			DoH3Connections:      m.DoH3Connections,
			DoH3ConnectionsTotal: m.DoH3ConnectionsTotal,
			DoH3HandshakeRejects: m.DoH3HandshakeRejects,
			DoQQueries:           m.DoQQueries,
			DoQConnections:       m.DoQConnections,
			DoQConnectionsTotal:  m.DoQConnectionsTotal,
			DoQAuthFailures:      m.DoQAuthFailures,
			DoQProtocolErrors:    m.DoQProtocolErrors,
			DoQHandshakeRejects:  m.DoQHandshakeRejects,
			DNSCryptQueries:      m.DNSCryptQueries,
			DNSCryptErrors:       m.DNSCryptErrors,
		}
	})

	// Only explicit service modes reach runtime ownership. A bare invocation was
	// already dispatched to the storage-free control client above.
	fmt.Print(bannerText())
	log.Printf("[Main] DigitDNS %s engine starting", version.Get().Display)
	log.Printf("[Main] Starting DigitDNS Engine (Public IP: %s)...", serverSettings.PublicIP)

	// The daemon owns the only control socket. Start it after all shared services
	// exist and before public listeners are announced ready. Bare `digitdns` is a
	// client process and never reaches this branch.
	controlServer, err := startDaemonControl(*daemonMode, *serverMode, func() localControlServer {
		return control.NewServer(control.DefaultSocketPath, control.NewHandler(controlOps))
	})
	if controlStartupFatal(err) {
		log.Fatalf("[Main] Failed to start local control server: %v", err)
	}
	if err != nil {
		// Linux-only by design: the transport authorizes its peer with
		// SO_PEERCRED and there is deliberately no TCP fallback. A host without
		// it still runs the resolver, the relay and the dashboard; only the
		// `digitdns` console and `digitdns flush` need the socket.
		log.Printf("[Main] Local control console unavailable on this platform: %v", err)
		log.Printf("[Main] The resolver, relay and dashboard are unaffected; `digitdns` client commands require a Linux host.")
	}

	if dnsSettings.Enabled {
		if dnsSettings.DNSCryptEnabled {
			if err := webServer.PrepareDNSCrypt(dnsSettings.DNSCryptProviderName); err != nil {
				log.Printf("[DNS] DNSCrypt keys unavailable: %v", err)
			}
		}
		if err := dnsServer.Start(); err != nil {
			cleanupControlAfterStartupFailure(controlServer)
			log.Fatalf("[Main] Failed to start DNS Server: %v", err)
		}
	}

	// The relay already started above, before StartACMEIfNeeded — the port-80
	// challenge path has to be live for the issuance that follows it.

	if err := webServer.Start(); err != nil {
		cleanupControlAfterStartupFailure(controlServer)
		log.Fatalf("[Main] Failed to start Web Server: %v", err)
	}
	// The Adaptive strategy's one scheduler. It is independent of a browser
	// session: an install with the panel closed still re-benchmarks and moves.
	webServer.StartAdaptiveScheduler()

	// Warm the cache from history after the listeners are up. This is a
	// background convenience: a fresh install has no history, a failed read only
	// costs the log line, and a warm name never delays a client because the
	// resolver answers from the cache or races normally.
	if dnsSettings.WarmCacheOnStart() && dnsHandler != nil {
		if agg := statsService.Aggregate(); agg != nil {
			top := dnsSettings.EffectiveWarmCacheTop()
			go func() {
				topDomains, err := agg.Top(aggregate.Range24h, "domain", top)
				if err != nil {
					log.Printf("[Resolution] Startup cache warm skipped: %v", err)
					return
				}
				names := make([]string, 0, len(topDomains.Items))
				for _, item := range topDomains.Items {
					names = append(names, item.Value)
				}
				if len(names) == 0 {
					return
				}
				start := time.Now()
				warmed := dnsHandler.WarmCache(names, top)
				log.Printf("[Resolution] Startup cache warm: %d/%d names cached in %s",
					warmed, len(names), time.Since(start).Round(time.Millisecond))
			}()
		}
	}

	// First benchmark, now that every listener is up and the startup burst is
	// over. Adaptive mode does not schedule one here: its scheduler runs a single
	// forced selection after the same delay, so the pool is probed once rather
	// than twice.
	if resolution.NormalizeStrategy(dnsSettings.DefaultStrategy) != resolution.StrategyAdaptive {
		startupBenchmark := time.AfterFunc(upstream.StartupBenchmarkDelay, func() {
			benchmarkRunner.Start()
		})
		defer startupBenchmark.Stop()
	}

	stopWatcher := clientService.StartExpirationWatcher(1 * time.Minute)
	defer close(stopWatcher)

	// Registered after the deferred db.Close() and therefore run before it, so the
	// final flush still has a database to write to. 0 selects the package default
	// flush interval.
	stopFlusher := clientService.StartTrafficFlusher(0)
	defer stopFlusher()

	// Certificate renewal (v2.2.0): one check a day, covering every surface
	// that carries its own certificate — the panel domain, the subscription
	// portal's own pair, and the DoH/DoT transports' pair. NeedsRenewal reads
	// each pair's leaf; when fewer than 30 days remain (or the pair is
	// missing, e.g. a boot issuance that failed), one single-flighted issuance
	// runs through the same path as the dashboard's Save — including the live
	// hot-swap, so a renewal lands without a restart and never at a moment
	// the operator has to be watching.
	stopRenewal := startACMERenewalLoop(acmeManager, db,
		webServer.RenewIfDue,
		webServer.RenewSubscriptionIfDue,
		webServer.RenewDOTIfDue,
	)
	defer func() { close(stopRenewal) }()

	// Graceful-stop path shared by signals and service shutdown. Stop the private
	// control endpoint first so no new mutation races with public listener drain.
	shutdownDone := make(chan struct{})
	gracefulStop := func() {
		log.Println("[Main] Shutting down DigitDNS gracefully...")
		shutdownDaemonRuntime(controlServer, dnsServer.Stop, sniServer.Stop, webServer.Stop)
		log.Println("[Main] DigitDNS stopped successfully.")
	}
	sigChan := make(chan os.Signal, 1)
	signal.Notify(sigChan, syscall.SIGINT, syscall.SIGTERM)
	go func() {
		<-sigChan
		gracefulStop()
		close(shutdownDone)
	}()

	listenHost := serverSettings.BindHost
	if listenHost == "" {
		listenHost = "0.0.0.0"
	}
	for _, line := range summaryLines(serverSettings, dnsSettings, sniSettings, tlsSettings) {
		log.Println(line)
	}

	// Non-interactive mode: park until the signal goroutine completes the
	// graceful stop, then return through main so every defer — the traffic
	// flusher's final flush and db.Close among them — runs in its intended
	// order. os.Exit here would skip them, which is the original defect.
	<-shutdownDone
}

// bannerText is the wordmark the daemon prints to stdout at startup. The join
// in tui.Banner leaves no trailing newline — fine for the console, where the
// palette prints `… + "\n"` after it — but not for a pipe: Docker's log reader
// emits an entry only once a line ends, so a unterminated final line sits in
// the reader's buffer for the daemon's whole lifetime and docker logs shows
// the banner minus its last lines while the process runs. The newline is part
// of the write, not an afterthought.
func bannerText() string {
	return tui.Banner(version.Get().Display) + "\n"
}

// summaryLines builds the service summary printed right after the listeners
// come up. Every address it names is the reachable one — the host a browser,
// a device or a subscriber's config actually opens — not the bind wildcard:
// a line reading "0.0.0.0:27586/dash" cannot be clicked, and logs are the only
// place the daemon ever spells out where its services live. The host each
// line shows is resolved with a fixed preference:
//
//	panel domain (tlsSettings.Domain) — the name of the ACME certificate
//	                                  and what all HTTPS panel links serve
//	public IP — the blank-domain install reaching the world by address
//	bind host — last resort (loopback-only / SSH-tunnel deployments)
//
// The DoH and DoT lines additionally honour the dedicated DoT domain: when
// one is set, that name is the only one those listeners' certificate pair is
// guaranteed to cover, so it outranks the panel host — the same chain the
// dashboard's subscription origin applies.
func summaryLines(srv *database.ServerSettings, dns *database.DNSSettings, sni *database.SNIProxySettings, tls *database.TLSSettings) []string {
	bind := srv.BindHost
	if bind == "" {
		bind = "0.0.0.0"
	}
	publicIP, _ := srv.Endpoint()

	var panelDomain, doTDomain string
	if tls != nil {
		panelDomain = strings.TrimSpace(tls.GetDomain())
		doTDomain = strings.TrimSpace(tls.GetDoTDomain())
	}

	// Anything riding the panel's own identity: domain, else public IP, else
	// the bind host.
	reachable := panelDomain
	if reachable == "" {
		reachable = publicIP
	}
	if reachable == "" {
		reachable = bind
	}
	// The DoH/DoT listeners certify the dedicated domain when one is set, so
	// it outranks the panel host; below it the same chain as `reachable`.
	doTHost := doTDomain
	if doTHost == "" {
		doTHost = reachable
	}

	scheme := "http"
	if tls != nil && tls.PanelHTTPS {
		scheme = "https"
	}

	lines := []string{
		"================================================================",
		// The dashboard URL carries the hidden admin namespace: the panel has
		// not lived at /dashboard since v2.1, and a banner that printed the
		// retired route would send the operator to a 404.
		fmt.Sprintf(" DigitDNS Dashboard : %s://%s/%s/dash/", scheme,
			net.JoinHostPort(reachable, strconv.Itoa(srv.WebPort)), srv.AdminPath),
	}
	if dns.PlainDNSDisabled {
		lines = append(lines, " Standard DNS       : disabled")
	} else {
		plainPort := dns.Port
		if plainPort == 0 {
			plainPort = 53
		}
		lines = append(lines, fmt.Sprintf(" Standard DNS       : %s (UDP/TCP)", net.JoinHostPort(reachable, strconv.Itoa(plainPort))))
	}
	if dns.DoTDisabled {
		lines = append(lines, " DNS-over-TLS (DoT) : disabled")
	} else {
		dotPort := dns.DoTPort
		if dotPort == 0 {
			dotPort = 853
		}
		lines = append(lines, fmt.Sprintf(" DNS-over-TLS (DoT) : %s (TCP/TLS)", net.JoinHostPort(doTHost, strconv.Itoa(dotPort))))
	}
	// Port 443 is the scheme default, so carrying it in the URL would be noise
	// — the same suppression the dashboard's doh_url field applies.
	dohPort := dns.DoHPort
	if dohPort == 0 {
		dohPort = 8443
	}
	doh := "https://" + net.JoinHostPort(doTHost, strconv.Itoa(dohPort)) + "/dns-query"
	if dohPort == 443 {
		doh = "https://" + doTHost + "/dns-query"
	}
	if dns.DoHDisabled {
		lines = append(lines, " DNS-over-HTTPS     : disabled")
	} else {
		lines = append(lines, fmt.Sprintf(" DNS-over-HTTPS     : %s", doh))
	}
	if dns.DoQEnabled {
		doqPort := dns.DoQPort
		if doqPort == 0 {
			doqPort = 853
		}
		lines = append(lines, fmt.Sprintf(" DNS-over-QUIC      : quic://%s (UDP)", net.JoinHostPort(doTHost, strconv.Itoa(doqPort))))
	} else {
		lines = append(lines, " DNS-over-QUIC      : disabled")
	}
	// DoH3 shares the DoH port and is always on.
	lines = append(lines, fmt.Sprintf(" DNS-over-HTTPS/3   : %s (HTTP/3, UDP %d)", doh, dohPort))
	if dns.DNSCryptEnabled {
		dnscryptPort := dns.DNSCryptPort
		if dnscryptPort == 0 {
			dnscryptPort = 5443
		}
		lines = append(lines, fmt.Sprintf(" DNSCrypt           : %s (UDP/TCP)", net.JoinHostPort(reachable, strconv.Itoa(dnscryptPort))))
	} else {
		lines = append(lines, " DNSCrypt           : disabled")
	}
	if dns.MTLSEnabled {
		lines = append(lines, " Client mTLS        : enforced (DoT, DoH, DoQ)")
	} else {
		lines = append(lines, " Client mTLS        : off")
	}

	if sni.Enabled {
		lines = append(lines, fmt.Sprintf(" SNI Proxy Relays   : Ports %d (HTTP) and %d (HTTPS)", sni.HTTPPort, sni.HTTPSPort))
	} else {
		lines = append(lines, " SNI Proxy Relays   : disabled")
	}
	return append(lines, "================================================================")
}

// isLockTimeout reports whether err is bbolt's "database is locked" timeout —
// the shape a second process hits while the daemon holds the file.
func isLockTimeout(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "timeout") && strings.Contains(msg, "database")
}

// stdinIsInteractive reports whether f is a console a human could answer the
// menu on.
//
// The test used to be `fi.Mode()&os.ModeCharDevice != 0` and nothing more, which
// is wrong in exactly the case that matters: /dev/null is a character device too.
// It is what `docker run -d`, `docker compose up -d`, cron, and systemd's default
// StandardInput=null all hand a process, so all of them started the interactive
// console, hit EOF on the first prompt and exited. The container in CI came up
// cleanly, printed the menu, and was gone inside a second — with the resolver,
// DoT, DoH, the relay and the dashboard inside it.
//
// os.SameFile compares device and inode on Unix, so /dev/null is caught however
// it was opened. On Windows the handle-based stat carries no path for SameFile to
// re-open, so it answers false there and a NUL stdin would still read as
// interactive; that is the safe direction (a desktop console keeps its menu), and
// no DigitDNS service runs headless on Windows.
func stdinIsInteractive(f *os.File) bool {
	if f == nil {
		return false
	}
	fi, err := f.Stat()
	if err != nil {
		return false
	}
	// Pipes, regular files and sockets: `echo 1 | digitdns`, `digitdns < answers`.
	if fi.Mode()&os.ModeCharDevice == 0 {
		return false
	}
	if devNull, err := os.Stat(os.DevNull); err == nil && os.SameFile(fi, devNull) {
		return false
	}
	return true
}

// exampleConfigPasswordPlaceholder is the admin password shipped in the repository's
// public config.example.json. Anyone can read it, so it must never survive as a
// working login — see the guard in main().
const exampleConfigPasswordPlaceholder = "CHANGE-ME-BEFORE-FIRST-RUN"

// minAdminPasswordLength is the shortest admin password the daemon will boot
// with (audit finding #2): a weak credential neutralises every other secret the
// install holds, and the tagged history shows a live install whose admin
// password was a five-digit number. A shorter value is refused with the fix in
// the message; clearing the field entirely still generates and prints a strong
// one.
const minAdminPasswordLength = 12

// exampleConfigJWTSecretPlaceholder is the era default that shipped in the
// repository's public config files (`jwt_secret` in the v1.x config.json). A
// jwt_secret equal to it is forgeable session material. Nothing in the current
// build reads a config-file jwt_secret, so the value is inert — but a
// deployment that carried an old config forward must not leave it sitting there,
// and the install/startup path now says so out loud.
const exampleConfigJWTSecretPlaceholder = "hyperdns-super-secret-key-change-me"

// warnExampleJWTSecret notes a legacy config that still carries the placeholder
// jwt_secret. Informational by design: the field is not read by this build, so
// refusing to boot over it would take a working resolver down for a value it
// never uses.
func warnExampleJWTSecret(configPath string) {
	if configPath == "" {
		return
	}
	raw, err := os.ReadFile(configPath)
	if err != nil {
		return
	}
	var probe struct {
		Server map[string]any `json:"server"`
	}
	if json.Unmarshal(raw, &probe) != nil {
		return
	}
	if v, ok := probe.Server["jwt_secret"].(string); ok && v == exampleConfigJWTSecretPlaceholder {
		log.Printf("[Main] Warning: %s still carries the placeholder jwt_secret. This build does not read it, but remove the field so a future one cannot.", configPath)
	}
}

// generateInitialPassword returns a random admin password for a first run where
// neither config.json nor the database supplied one. crypto/rand only: a
// predictable admin password is no better than no password at all.
//
// The error is discarded because crypto/rand.Read is documented never to return
// one — it fills b entirely or crashes the process — and this file targets Go 1.26.
// The check that used to be here was a log.Fatalf on a branch nothing could reach,
// which read as "this can fail" to everyone after. database.GenerateUUID already
// ignores it for the same reason.
func generateInitialPassword() string {
	b := make([]byte, 12)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// ensureAPIKey fills in a missing master API key and reports whether it did.
//
// Both authentication paths refuse to match against an empty stored key, and
// they have to: comparing a caller's credential against "" would otherwise
// authorise everybody. The consequence was that an install whose key was blank
// answered 401 to every REST call, while Settings showed an empty field and
// nothing in the log connected the two — a missing key and a wrong key were
// indistinguishable from the outside.
//
// The state is anticipated rather than hypothetical: the installers' seeder
// exists to repair exactly it (`if "api_key" not in data["server"] or not
// data["server"]["api_key"]`), and a hand-written config.json can arrive with
// the field present and blank.
//
// Only emptiness is repaired. A key that is merely short or predictable is left
// alone, because replacing one would revoke a credential the operator chose and
// may have distributed — the same reason a legacy admin password keeps working.
func ensureAPIKey(s *database.ServerSettings) bool {
	if s == nil || s.APIKey != "" {
		return false
	}
	s.APIKey = crypto.GenerateAPIKey()
	log.Printf("[Main] No master API key was configured; generated one. Read it from Settings, the console's option 7, or Settings → REST API Gateway.")
	return true
}

// migrateAPIKeyPrefix rewrites a master API key minted before the HyperDNS →
// DigitDNS rename to the current visible marker, and reports whether it changed
// anything.
//
// The rename changed crypto.APIKeyPrefix from "hdns_live_" to "digitdns_live_",
// but the installer migrates a HyperDNS box in place, so its database still
// holds a key carrying the OLD marker. Both authentication paths dispatch on
// that marker (see internal/web/auth.go), which means the key stops
// authenticating the moment the daemon starts: every request it signed answers
// 401, and nothing distinguishes that from the operator having mistyped it.
//
// Rewriting the marker in place — the random tail is byte-for-byte untouched —
// keeps the credential the operator already holds and may have distributed,
// rather than silently revoking it, while converging the stored record to what
// this build mints. Only the exact legacy marker is recognised; an empty key is
// left to ensureAPIKey, and a key the operator set by hand is never touched, so
// the pass is idempotent and cannot replace a credential it does not know.
func migrateAPIKeyPrefix(s *database.ServerSettings) bool {
	if s == nil || !strings.HasPrefix(s.APIKey, crypto.LegacyAPIKeyPrefix) {
		return false
	}
	s.APIKey = crypto.APIKeyPrefix + strings.TrimPrefix(s.APIKey, crypto.LegacyAPIKeyPrefix)
	return true
}

// ensureAdminPath fills in the hidden admin path when the record has none, and
// reports whether it changed anything.
//
// An empty path means the record predates v2.1 (or is a genuine first run), so
// one is generated and the operator is told to save it; it is persisted in the
// same pass that writes the settings back. A path that is already present is
// left exactly as it is, so restarts — which reload the stored path — are
// idempotent and the operator's bookmark keeps working. Only emptiness is
// repaired, never a path the operator may have deliberately regenerated, just as
// ensureAPIKey never replaces a key the operator chose.
func ensureAdminPath(s *database.ServerSettings) bool {
	if s == nil || s.AdminPath != "" {
		return false
	}
	s.AdminPath = internalWeb.GenerateAdminPath()
	return true
}

// migrateAdminPassword replaces a plaintext admin password with a PBKDF2 hash,
// and re-hashes one that was stored at a weaker cost. It reports whether it
// changed anything.
//
// This is the automatic, non-destructive migration required for the live server:
// nothing else in the record is touched, the operator's existing password keeps
// working, and no action is needed on their part. An already-hashed value at the
// current cost is left exactly as it is, so restarts are idempotent.
//
// A failure to hash is deliberately not fatal. Refusing to start would take a
// working resolver offline over a storage-format upgrade; the plaintext still
// authenticates, so the daemon keeps serving and complains loudly instead.
func migrateAdminPassword(s *database.ServerSettings) bool {
	if s == nil || s.AdminPassword == "" {
		return false
	}

	if crypto.IsPasswordHash(s.AdminPassword) {
		if !crypto.NeedsRehash(s.AdminPassword) {
			return false
		}
		// The plaintext is not recoverable from a hash, so an under-cost hash can
		// only be upgraded the next time the operator types the password. Say so
		// rather than pretending it was handled.
		log.Printf("[Main] Notice: the stored admin password hash uses an older work factor; it will be upgraded next time the password is changed.")
		return false
	}

	// Evaluate strength while the plaintext is still available — after hashing,
	// this can never be determined again.
	weak := crypto.IsWeakPassword(s.AdminUsername, s.AdminPassword)

	hashed, err := crypto.HashPassword(s.AdminPassword)
	if err != nil {
		log.Printf("[Main] Warning: could not hash the admin password (%v); it stays in plaintext for now.", err)
		return false
	}

	s.AdminPassword = hashed
	s.AdminPasswordWeak = weak
	log.Printf("[Main] Admin password converted to a PBKDF2-SHA256 hash; the plaintext is no longer stored.")
	if weak {
		log.Printf("[Main] Warning: that password does not meet the minimum policy (%d+ characters, not a common word). Change it in Settings.", crypto.MinPasswordLength)
	}
	return true
}

// checkVersionDrift logs a warning when a version.json next to the binary or in
// the working directory does not match the version this binary was built with.
func checkVersionDrift(workDir string) {
	candidates := []string{
		filepath.Join(workDir, "version.json"),
		"version.json",
	}
	for _, path := range candidates {
		data, err := os.ReadFile(path)
		if err != nil {
			continue
		}
		if err := version.CheckDiskFile(data); err != nil {
			if vd, ok := err.(*version.DriftError); ok {
				log.Printf("[Main] ⚠ %v", vd)
			} else {
				log.Printf("[Main] ⚠ version.json check: %v", err)
			}
		}
		break
	}
}

// loadPersistedRules re-applies the custom rule lists that were saved in the
// policies bucket, so they survive daemon restarts.
func loadPersistedRules(db *database.DB, m *matcher.Matcher) {
	if db == nil || m == nil {
		return
	}
	policies, err := db.ListPolicies()
	if err != nil {
		return
	}

	var customProxied, customBlocked, customDirect []string
	customRecords := map[string]string{}

	for _, p := range policies {
		switch p.Key {
		case "custom_proxied":
			customProxied = p.CustomDomains
		case "custom_blocked":
			customBlocked = p.CustomDomains
		case "custom_direct":
			customDirect = p.CustomDomains
		case "custom_records":
			for _, entry := range p.CustomDomains {
				if d, ip, ok := strings.Cut(entry, "="); ok {
					customRecords[strings.TrimSpace(d)] = strings.TrimSpace(ip)
				}
			}
		}
	}

	m.SetCustomRules(customProxied, customBlocked, customDirect, customRecords)
	log.Printf("[Main] Restored custom rule lists from database")
}

// detectPublicIP probes well-known echo services for this host's public IPv4.
// Bounded by a total budget so a hung endpoint cannot delay daemon start.
func detectPublicIP() string {
	// 1.1.1.1/cdn-cgi/trace is first on purpose: it is an IP literal, so a host
	// whose system resolver is slow, filtered, or still coming up (containers
	// start alongside their network) can still answer. The DNS-based echo
	// services below were the only probes before, and a resolver timeout at boot
	// left 127.0.0.1 in the record until the next restart.
	type probe struct {
		url    string
		prefix string
	}
	probes := []probe{
		{"https://1.1.1.1/cdn-cgi/trace", "ip="},
		{"https://api.ipify.org", ""},
		{"https://ifconfig.me/ip", ""},
		{"https://icanhazip.com", ""},
		{"https://checkip.amazonaws.com", ""},
	}
	client := &http.Client{Timeout: 4 * time.Second}
	deadline := time.Now().Add(12 * time.Second)
	for _, p := range probes {
		if time.Now().After(deadline) {
			break
		}
		resp, err := client.Get(p.url)
		if err != nil {
			continue
		}
		buf, readErr := io.ReadAll(io.LimitReader(resp.Body, 512))
		_ = resp.Body.Close()
		if readErr != nil || resp.StatusCode != http.StatusOK {
			continue
		}
		ipStr := strings.TrimSpace(string(buf))
		if p.prefix != "" {
			ipStr = ""
			for _, line := range strings.Split(string(buf), "\n") {
				if strings.HasPrefix(line, p.prefix) {
					ipStr = strings.TrimSpace(strings.TrimPrefix(line, p.prefix))
					break
				}
			}
		}
		if parsed := net.ParseIP(ipStr); parsed != nil && parsed.To4() != nil && !parsed.IsLoopback() && !parsed.IsPrivate() {
			return ipStr
		}
	}
	return ""
}

// retryPublicIPDetection fills in a placeholder public IPv4 after boot. The
// first probe runs before a container's network is necessarily routable, so a
// pass that failed once used to leave 127.0.0.1 in the record until the operator
// restarted the daemon by hand. A value the operator sets in the dashboard (or
// with -public-ip) is never overwritten: the loop stops the moment the stored
// address is no longer a placeholder.
func retryPublicIPDetection(db *database.DB, s *database.ServerSettings) {
	for attempt := 0; attempt < 30; attempt++ {
		time.Sleep(time.Minute)
		if !isPlaceholderPublicIP(s.GetPublicIP()) {
			return
		}
		ip := detectPublicIP()
		if ip == "" {
			continue
		}
		err := s.UpdateAndPersist(
			func(m *database.MutableSettings) { m.PublicIP = ip },
			func(cur *database.ServerSettings) error { return db.SetSetting("server", cur) },
		)
		if err != nil {
			log.Printf("[Main] Detected public IP %s but could not persist it: %v", ip, err)
			continue
		}
		log.Printf("[Main] Auto-detected public IP after boot: %s", ip)
		return
	}
}

// isPlaceholderPublicIP reports whether the configured public IP is a value that
// cannot work for DNS-based redirection (unset, loopback, wildcard, sample).
func isPlaceholderPublicIP(ip string) bool {
	switch strings.TrimSpace(strings.ToLower(ip)) {
	case "", "127.0.0.1", "0.0.0.0", "localhost", "::1", "example.com", "your.server.ip":
		return true
	}
	return false
}
