package main

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"golang.org/x/term"

	"digitdns/internal/core/upstream"
	"digitdns/internal/crypto"
	"digitdns/internal/database"
	"digitdns/internal/service"
	internalWeb "digitdns/internal/web"
)

// The first-run wizard. It is the one place that decides what a fresh install
// is: a terminal prompt when someone is at a console, a token-gated web page
// when the process was started detached (a container, systemd). Both frontends
// call applyFirstRun, so they cannot disagree about validation or persistence.
//
// Existing installs never see it: a database that already carries the server
// record without a setup marker is treated as complete and the marker is
// written once.

const setupSettingKey = "setup"

type setupState struct {
	Pending  bool `json:"pending"`
	Complete bool `json:"complete"`
}

type firstRunOptions struct {
	DB        *database.DB
	Server    *database.ServerSettings
	DNS       *database.DNSSettings
	TLS       *database.TLSSettings
	Clients   *service.ClientService
	Upstreams *upstream.UpstreamPool
	// Subscription is the record seeded from the panel origin before the wizard
	// ran. SubscriptionAutoSeeded says nothing has overwritten it yet, so the
	// wizard may move its port with the panel instead of leaving the subscriber
	// portal on the port the install started with.
	Subscription           *database.SubscriptionSettings
	SubscriptionAutoSeeded bool
	SetupPort              int
	PublicIP               string
	Version                string
}

type firstRunInput struct {
	Username   string   `json:"username"`
	Password   string   `json:"password"`
	Port       int      `json:"port"`
	Exposure   string   `json:"exposure"`
	Upstreams  []string `json:"upstreams"`
	DoHPort    int      `json:"doh_port"`
	AllowAll   bool     `json:"allow_all"`
	ClientIP   string   `json:"client_ip"`
	ClientName string   `json:"client_name"`
}

// loadSetupState decides once whether this database needs the wizard. A missing
// marker on a database that already has a server record is an upgrade, not a
// fresh install: it is marked complete so an existing panel is never replaced by
// a setup page.
func loadSetupState(db *database.DB, serverWasPersisted bool) (setupState, error) {
	exists, err := db.SettingExists(setupSettingKey)
	if err != nil {
		return setupState{}, err
	}
	if !exists {
		st := setupState{Complete: serverWasPersisted, Pending: !serverWasPersisted}
		if err := db.SetSetting(setupSettingKey, st); err != nil {
			return setupState{}, err
		}
		return st, nil
	}
	var st setupState
	if err := db.GetSetting(setupSettingKey, &st); err != nil {
		return setupState{}, err
	}
	return st, nil
}

func completeSetup(db *database.DB) error {
	return db.SetSetting(setupSettingKey, setupState{Complete: true})
}

// setupHost returns the address a person can put in a browser. The detected
// public IP is preferred; when it is still the loopback default the local
// outbound address is used instead, so the logged link works on a LAN or a
// simple VPS without waiting for the public-IP probe.
func setupHost(publicIP string) string {
	ip := strings.TrimSpace(publicIP)
	if ip != "" && net.ParseIP(ip) != nil && !strings.HasPrefix(ip, "127.") && ip != "::1" {
		return ip
	}
	conn, err := net.DialTimeout("udp", "8.8.8.8:80", time.Second)
	if err == nil {
		defer conn.Close()
		if addr, ok := conn.LocalAddr().(*net.UDPAddr); ok && addr.IP != nil {
			return addr.IP.String()
		}
	}
	return "127.0.0.1"
}

func normalizeFirstRunUpstreams(raw []string) ([]string, error) {
	out := make([]string, 0, len(raw))
	seen := map[string]bool{}
	for _, entry := range raw {
		for _, part := range strings.FieldsFunc(entry, func(r rune) bool {
			return r == ',' || r == ';' || r == ' ' || r == '\t' || r == '\n'
		}) {
			canonical, ok := upstream.NormalizeUpstream(part)
			if !ok {
				return nil, fmt.Errorf("invalid upstream resolver %q", part)
			}
			if !seen[canonical] {
				seen[canonical] = true
				out = append(out, canonical)
			}
		}
	}
	if len(out) == 0 {
		return nil, errors.New("at least one upstream resolver is required")
	}
	return out, nil
}

// applyFirstRun validates one wizard submission and writes it. It runs before
// the panel and the DNS listeners start, so a half-applied setup cannot serve
// traffic.
// validateAdminIdentity is the single policy for the administrator account,
// shared by the wizard and the non-interactive flags so the two cannot drift.
func validateAdminIdentity(username, password string) error {
	if len(username) < 3 || len(username) > 64 {
		return errors.New("the administrator username must be 3 to 64 characters")
	}
	for _, r := range username {
		if !(r >= 'a' && r <= 'z') && !(r >= 'A' && r <= 'Z') &&
			!(r >= '0' && r <= '9') && r != '.' && r != '_' && r != '-' && r != '@' {
			return errors.New("the administrator username may contain letters, digits, dot, underscore, hyphen or @")
		}
	}
	if len(password) < minAdminPasswordLength {
		return fmt.Errorf("the administrator password must be at least %d characters", minAdminPasswordLength)
	}
	if password != strings.TrimSpace(password) {
		return errors.New("the administrator password must not begin or end with whitespace")
	}
	if crypto.IsWeakPassword(username, password) {
		return errors.New("that password is too predictable; choose a longer, less common one")
	}
	return nil
}

func applyFirstRun(opts firstRunOptions, in firstRunInput) (string, error) {
	username := strings.TrimSpace(in.Username)
	if err := validateAdminIdentity(username, in.Password); err != nil {
		return "", err
	}
	if in.Port < 1024 || in.Port > 65535 {
		return "", errors.New("the panel port must be between 1024 and 65535")
	}
	// A different port must be free before it is persisted: otherwise the wizard
	// succeeds and the panel fails to bind on the next line.
	if in.Port != opts.SetupPort {
		probe, err := net.Listen("tcp", net.JoinHostPort("0.0.0.0", strconv.Itoa(in.Port)))
		if err != nil {
			return "", fmt.Errorf("panel port %d is already in use", in.Port)
		}
		_ = probe.Close()
	}
	upstreams, err := normalizeFirstRunUpstreams(in.Upstreams)
	if err != nil {
		return "", err
	}
	dohPort := in.DoHPort
	if dohPort == 0 {
		dohPort = opts.DNS.DoHPort
	}
	if dohPort == 0 {
		dohPort = 8443
	}
	if dohPort < 1024 || dohPort > 65535 {
		return "", errors.New("the DNS-over-HTTPS port must be between 1024 and 65535")
	}
	if dohPort == in.Port {
		return "", errors.New("the DNS-over-HTTPS port must differ from the panel port")
	}
	// The DoH listener has not been created yet, so a port occupied by something
	// else is only discovered after setup would have claimed success. Probe it.
	if probe, err := net.Listen("tcp", net.JoinHostPort("0.0.0.0", strconv.Itoa(dohPort))); err != nil {
		return "", fmt.Errorf("DNS-over-HTTPS port %d is already in use", dohPort)
	} else {
		_ = probe.Close()
	}
	exposure := strings.ToLower(strings.TrimSpace(in.Exposure))
	if exposure != "public-http" && exposure != "loopback" {
		return "", errors.New("panel exposure must be public-http or loopback")
	}
	hashed, err := crypto.HashPassword(in.Password)
	if err != nil {
		return "", fmt.Errorf("hash the administrator password: %w", err)
	}

	opts.Server.AdminUsername = username
	opts.Server.AdminPassword = hashed
	opts.Server.AdminPasswordWeak = false
	opts.Server.AdminPath = internalWeb.GenerateAdminPath()
	opts.Server.WebPort = in.Port
	opts.Server.PanelExposure = exposure
	if exposure == "public-http" {
		opts.Server.BindHost = "0.0.0.0"
	} else {
		opts.Server.BindHost = "127.0.0.1"
	}
	if opts.TLS != nil {
		opts.TLS.PanelHTTPS = false
	}
	if err := opts.DB.SetSetting("server", opts.Server); err != nil {
		return "", fmt.Errorf("save the administrator settings: %w", err)
	}
	if err := opts.DB.SetSetting("tls", opts.TLS); err != nil {
		return "", fmt.Errorf("save the TLS settings: %w", err)
	}

	opts.DNS.Upstreams = upstreams
	opts.DNS.DoHPort = dohPort
	if err := opts.DB.SetSetting("dns", opts.DNS); err != nil {
		return "", fmt.Errorf("save the DNS settings: %w", err)
	}
	if opts.Subscription != nil && opts.SubscriptionAutoSeeded {
		opts.Subscription.Port = in.Port
		if err := opts.DB.SetSetting("subscription", opts.Subscription); err != nil {
			return "", fmt.Errorf("save the subscription settings: %w", err)
		}
	}
	if opts.Upstreams != nil {
		opts.Upstreams.SetUpstreams(upstreams)
	}

	if opts.Clients != nil {
		if err := opts.Clients.SetAllowAll(in.AllowAll); err != nil {
			return "", fmt.Errorf("save the client access mode: %w", err)
		}
		if !in.AllowAll {
			ip := strings.TrimSpace(in.ClientIP)
			if ip != "" {
				name := strings.TrimSpace(in.ClientName)
				if name == "" {
					name = "first-device"
				}
				if _, err := opts.Clients.CreateClient(name, 30, ip); err != nil {
					return "", fmt.Errorf("create the first client: %w", err)
				}
			}
		}
	}
	if err := completeSetup(opts.DB); err != nil {
		return "", fmt.Errorf("mark setup complete: %w", err)
	}

	host := setupHost(opts.PublicIP)
	if exposure == "loopback" {
		host = "127.0.0.1"
	}
	return fmt.Sprintf("http://%s/%s/login", net.JoinHostPort(host, strconv.Itoa(in.Port)), opts.Server.AdminPath), nil
}

// inContainer reports whether the process runs inside a container. It exists so
// `docker run -it` reaches the terminal wizard (the image entrypoint sets
// -daemon, which would otherwise always pick the web form) while `docker run -d`
// still gets the logged setup URL because its stdin is /dev/null.
func inContainer() bool {
	if _, err := os.Stat("/.dockerenv"); err == nil {
		return true
	}
	if _, err := os.Stat("/run/.containerenv"); err == nil {
		return true
	}
	return false
}

func randomSetupToken() (string, error) {
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		return "", err
	}
	return hex.EncodeToString(raw), nil
}

// runFirstRunSetup chooses the frontend. A terminal gets the prompt; a detached
// process gets the token URL in its log. -setup forces the terminal form and
// refuses a non-interactive stdin rather than blocking forever.
func runFirstRunSetup(ctx context.Context, opts firstRunOptions, forceTerminal, terminalAllowed bool) error {
	if forceTerminal || terminalAllowed {
		if !term.IsTerminal(int(os.Stdin.Fd())) {
			return errors.New("the setup wizard needs an interactive terminal; run without -setup to use the web setup URL")
		}
		return runTerminalSetup(opts)
	}
	return runWebSetup(ctx, opts)
}

func runTerminalSetup(opts firstRunOptions) error {
	fmt.Println()
	fmt.Println("DigitDNS first-run setup")
	fmt.Println("========================")
	fmt.Printf("Version %s · panel port %d\n", opts.Version, opts.SetupPort)
	fmt.Println()

	username := promptLine("Administrator username", "admin")
	for {
		password, err := promptPassword("Administrator password: ")
		if err != nil {
			return err
		}
		if len(password) < minAdminPasswordLength {
			fmt.Printf("  At least %d characters.\n", minAdminPasswordLength)
			continue
		}
		confirm, err := promptPassword("Confirm password: ")
		if err != nil {
			return err
		}
		if password != confirm {
			fmt.Println("  Passwords do not match.")
			continue
		}
		if crypto.IsWeakPassword(username, password) {
			fmt.Println("  That password is too predictable; choose a longer, less common one.")
			continue
		}
		port := promptPort("Panel port", opts.SetupPort)
		fmt.Println()
		fmt.Println("Panel exposure:")
		fmt.Println("  1) public HTTP  — open http://<server-ip>:" + strconv.Itoa(port) + "/… (no TLS; warned in the panel)")
		fmt.Println("  2) loopback only — reach it through an SSH tunnel")
		exposure := "public-http"
		if promptLine("Choose 1 or 2", "1") == "2" {
			exposure = "loopback"
		}
		upstreams, err := normalizeFirstRunUpstreams([]string{
			promptLine("Upstream resolvers (comma separated)", "1.1.1.1:53, 8.8.8.8:53"),
		})
		if err != nil {
			fmt.Println("  " + err.Error())
			continue
		}
		defaultDoH := opts.DNS.DoHPort
		if defaultDoH == 0 {
			defaultDoH = 8443
		}
		dohPort := promptPort("DNS-over-HTTPS port", defaultDoH)
		allowAll := strings.EqualFold(promptLine("Allow any client (open resolver)? [y/N]", "N"), "y")
		clientIP := ""
		clientName := "first-device"
		if !allowAll {
			clientIP = promptLine("First client IP (empty to skip)", setupHost(opts.PublicIP))
			clientName = promptLine("First client name", "first-device")
		}
		fmt.Println()
		fmt.Println("Review:")
		fmt.Printf("  username : %s\n  panel    : %s on port %d\n  upstreams: %s\n  DoH port : %d\n  access   : %s\n",
			username, exposure, port, strings.Join(upstreams, ", "), dohPort,
			map[bool]string{true: "any client (open resolver)", false: "first client " + clientIP}[allowAll])
		if !strings.EqualFold(promptLine("Apply these settings? [Y/n]", "Y"), "y") {
			fmt.Println("Setup cancelled.")
			return errors.New("setup cancelled")
		}
		loginURL, err := applyFirstRun(opts, firstRunInput{
			Username: username, Password: password, Port: port, Exposure: exposure,
			Upstreams: upstreams, DoHPort: dohPort, AllowAll: allowAll, ClientIP: clientIP, ClientName: clientName,
		})
		if err != nil {
			fmt.Println("  " + err.Error())
			continue
		}
		fmt.Println()
		fmt.Println("Setup complete.")
		fmt.Printf("Username: %s\n", username)
		fmt.Println("Panel: " + loginURL)
		fmt.Println("Save this URL and the administrator password now.")
		return nil
	}
}

// promptLine reads one line straight from the file descriptor, one byte at a
// time. A bufio.Reader would read ahead and swallow answers that were written to
// the terminal in one batch, which then made the next prompt appear to skip —
// and the buffered bytes would also be invisible to term.ReadPassword. The
// volume is a handful of lines per install, so the syscall count does not matter.
func promptLine(label, def string) string {
	if def != "" {
		fmt.Printf("%s [%s]: ", label, def)
	} else {
		fmt.Printf("%s: ", label)
	}
	line, _ := readLine()
	line = strings.TrimSpace(line)
	if line == "" {
		return def
	}
	return line
}

func readLine() (string, error) {
	var b []byte
	one := make([]byte, 1)
	for {
		n, err := os.Stdin.Read(one)
		if n == 1 {
			switch one[0] {
			case '\n':
				return string(b), nil
			case '\r':
				// Ignore the CR of a CRLF terminal.
			default:
				b = append(b, one[0])
			}
		}
		if err != nil {
			return string(b), err
		}
	}
}

func promptPassword(label string) (string, error) {
	fmt.Print(label)
	raw, err := term.ReadPassword(int(os.Stdin.Fd()))
	fmt.Println()
	if err != nil {
		return "", err
	}
	return string(raw), nil
}

func promptPort(label string, def int) int {
	for {
		line := promptLine(label, strconv.Itoa(def))
		port, err := strconv.Atoi(line)
		if err == nil && port >= 1024 && port <= 65535 {
			return port
		}
		fmt.Println("  Enter a port between 1024 and 65535.")
	}
}

func runWebSetup(ctx context.Context, opts firstRunOptions) error {
	token, err := randomSetupToken()
	if err != nil {
		return err
	}
	expires := time.Now().Add(time.Hour)
	done := make(chan error, 1)
	host := setupHost(opts.PublicIP)

	mux := http.NewServeMux()
	checkToken := func(w http.ResponseWriter, r *http.Request) bool {
		if time.Now().After(expires) {
			http.Error(w, "setup link expired", http.StatusGone)
			return false
		}
		got := r.Header.Get("X-Setup-Token")
		if got == "" {
			got = r.URL.Query().Get("token")
		}
		if subtle.ConstantTimeCompare([]byte(got), []byte(token)) != 1 {
			http.Error(w, "invalid setup token", http.StatusForbidden)
			return false
		}
		return true
	}
	mux.HandleFunc("/setup/", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/setup/"+token {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		_, _ = w.Write([]byte(setupPageHTML))
	})
	mux.HandleFunc("/api/setup/info", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || !checkToken(w, r) {
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"version":           opts.Version,
			"setup_port":        opts.SetupPort,
			"public_ip":         host,
			"min_password":      minAdminPasswordLength,
			"default_upstreams": []string{"1.1.1.1:53", "8.8.8.8:53"},
			"default_doh_port": func() int {
				if opts.DNS != nil && opts.DNS.DoHPort != 0 {
					return opts.DNS.DoHPort
				}
				return 8443
			}(),
		})
	})
	mux.HandleFunc("/api/setup/complete", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || !checkToken(w, r) {
			return
		}
		var in firstRunInput
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&in); err != nil {
			http.Error(w, "invalid request", http.StatusBadRequest)
			return
		}
		if in.ClientIP == "" {
			if host, _, err := net.SplitHostPort(r.RemoteAddr); err == nil {
				in.ClientIP = host
			}
		}
		loginURL, err := applyFirstRun(opts, in)
		payload := map[string]any{"ok": err == nil, "login_url": loginURL}
		if err != nil {
			payload["error"] = err.Error()
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			_ = json.NewEncoder(w).Encode(payload)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(payload)
		// Push the response out before the listener is torn down: the browser
		// needs the login URL, and closing the socket first truncated it.
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		done <- nil
	})

	ln, err := net.Listen("tcp", net.JoinHostPort("0.0.0.0", strconv.Itoa(opts.SetupPort)))
	if err != nil {
		return fmt.Errorf("start the setup listener on port %d: %w", opts.SetupPort, err)
	}
	srv := &http.Server{Handler: mux, ReadHeaderTimeout: 10 * time.Second}
	go func() { _ = srv.Serve(ln) }()
	defer func() {
		// Close the listener, not Shutdown: Shutdown waits for keep-alive
		// connections to go idle, and the browser that just finished the wizard
		// holds one open, which left the setup port bound for the whole wait.
		_ = ln.Close()
		_ = srv.Close()
	}()

	fmt.Println()
	fmt.Println("DigitDNS first-run setup is required.")
	fmt.Printf("Open: http://%s/setup/%s\n", net.JoinHostPort(host, strconv.Itoa(opts.SetupPort)), token)
	fmt.Printf("Local: http://%s/setup/%s\n", net.JoinHostPort("127.0.0.1", strconv.Itoa(opts.SetupPort)), token)
	fmt.Println("This link is single-use and expires in one hour.")
	fmt.Println()

	select {
	case err := <-done:
		return err
	case <-ctx.Done():
		return ctx.Err()
	}
}

// setupPageHTML is deliberately self-contained: the setup server runs before the
// dashboard assets exist, and a dependency on the panel bundle would make a
// failed setup look like a broken build.
const setupPageHTML = `<!doctype html>
<html lang="en"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1">
<title>DigitDNS setup</title>
<style>
:root{color-scheme:dark}body{margin:0;background:#070b14;color:#dbe6f3;font:14px/1.5 system-ui,sans-serif}
.wrap{max-width:680px;margin:6vh auto;padding:0 16px}
.card{background:#0d1524;border:1px solid #1e2c44;border-radius:16px;padding:24px;box-shadow:0 20px 60px #0008}
h1{font-size:22px;margin:0 0 4px}h2{font-size:15px;margin:0 0 14px;color:#8fb3d9}
p.muted{color:#8095ad;margin:0 0 14px}.row{display:flex;gap:10px;flex-wrap:wrap}
label{display:block;font-size:12px;color:#8fb3d9;margin:10px 0 4px}
input,select{width:100%;box-sizing:border-box;background:#070d18;border:1px solid #24344d;border-radius:8px;padding:9px 10px;color:#e6f0fb;font:inherit}
input[type=radio],input[type=checkbox]{width:auto;margin-right:6px}
button{border:0;border-radius:9px;padding:9px 16px;font:600 13px system-ui;cursor:pointer}
.primary{background:#22d3ee;color:#04111a}.ghost{background:#172439;color:#cfe2f5}
.step{display:none}.step.on{display:block}.warn{background:#3a2a0c;border:1px solid #7a5a15;color:#f6d488;border-radius:9px;padding:9px 11px;font-size:12px;margin:10px 0}
.err{color:#fca5a5;font-size:12px;min-height:18px;margin-top:8px}.ok{color:#6ee7b7}.foot{display:flex;justify-content:space-between;margin-top:18px}
code{background:#070d18;padding:1px 5px;border-radius:4px}
</style></head><body><div class="wrap"><div class="card">
<h1>DigitDNS setup</h1><p class="muted" id="sub">One minute to a working resolver.</p>
<div class="step on" id="s0"><h2>Welcome</h2><p class="muted">This server has no administrator account yet. The wizard creates it, picks the panel port and the first upstreams. Nothing is written until you press Finish.</p><div id="info" class="muted"></div></div>
<div class="step" id="s1"><h2>Administrator</h2><label>Username</label><input id="username" value="admin" autocomplete="username"><label>Password</label><input id="password" type="password" autocomplete="new-password"><label>Confirm password</label><input id="password2" type="password" autocomplete="new-password"><div class="muted" id="pwhint"></div></div>
<div class="step" id="s2"><h2>Panel access</h2><label>Port</label><input id="port" type="number" min="1024" max="65535"><label><input type="radio" name="exposure" value="public-http" checked>Public HTTP (no TLS)</label><label><input type="radio" name="exposure" value="loopback">Loopback only (SSH tunnel)</label><div class="warn">Public HTTP sends the login and password unencrypted. Use it to reach the panel from this network, then add a domain and certificate in Settings.</div></div>
<div class="step" id="s3"><h2>DNS</h2><label>Upstream resolvers (comma separated)</label><input id="upstreams"><label>DNS-over-HTTPS port</label><input id="dohport" type="number" min="1024" max="65535"><label><input type="checkbox" id="allowall">Allow any client (open resolver)</label><div class="warn" id="openwarn" style="display:none">An open resolver answers the whole internet. Only enable it when the DNS port is reachable from a trusted network.</div><label>First client IP (empty to skip)</label><input id="clientip"><label>First client name</label><input id="clientname" value="first-device"></div>
<div class="step" id="s4"><h2>Review</h2><div id="review" class="muted"></div><div class="warn" id="reviewwarn" style="display:none">The panel will be served over plain HTTP.</div></div>
<div class="step" id="s5"><h2>Done</h2><p class="ok">Setup complete. The panel is starting.</p><p>Open <a id="login" href="#" style="color:#22d3ee"></a></p><p class="muted">Save that URL: the admin path is not printed again.</p></div>
<div class="err" id="err"></div>
<div class="foot"><button class="ghost" id="back" style="visibility:hidden">Back</button><button class="primary" id="next">Start</button></div>
</div></div>
<script>
const token = location.pathname.split('/').filter(Boolean).pop();
const H = {'X-Setup-Token': token};
let step = 0, info = {version:'', setup_port:8080, public_ip:location.hostname, min_password:10, default_upstreams:['1.1.1.1:53','8.8.8.8:53'], default_doh_port:8443};
const $ = (id) => document.getElementById(id);
const show = () => { document.querySelectorAll('.step').forEach((el,i)=>el.classList.toggle('on', i===step)); $('back').style.visibility = step>0 && step<5 ? 'visible':'hidden'; $('next').textContent = step===0?'Start':(step===4?'Finish':'Continue'); $('next').style.display = step===5?'none':''; $('err').textContent=''; };
const fail = (m) => { $('err').textContent = m; };
fetch('/api/setup/info',{headers:H}).then(r=>r.json()).then(d=>{ info=Object.assign(info,d); $('info').innerHTML = 'Version <code>'+d.version+'</code> · port <code>'+d.setup_port+'</code> · address <code>'+d.public_ip+'</code>'; $('port').value=d.setup_port; $('upstreams').value=d.default_upstreams.join(', '); $('dohport').value=d.default_doh_port; $('pwhint').textContent='At least '+d.min_password+' characters.'; $('clientip').value=d.public_ip; }).catch(()=>fail('Could not load setup details. Reload the link.'));
$('allowall').addEventListener('change',()=>{ $('openwarn').style.display=$('allowall').checked?'block':'none'; $('clientip').disabled=$('allowall').checked; $('clientname').disabled=$('allowall').checked; });
$('next').addEventListener('click', async () => {
  $('err').textContent='';
  if (step===1) {
    const u=$('username').value.trim(), p=$('password').value, p2=$('password2').value;
    if (u.length<3) return fail('Username must be at least 3 characters.');
    if (p.length<info.min_password) return fail('Password must be at least '+info.min_password+' characters.');
    if (p!==p2) return fail('Passwords do not match.');
  }
  if (step===2) {
    const p=Number($('port').value);
    if (!(p>=1024&&p<=65535)) return fail('Port must be between 1024 and 65535.');
  }
  if (step===3) {
    const d=Number($('dohport').value);
    if (!(d>=1024&&d<=65535)) return fail('DoH port must be between 1024 and 65535.');
    if (d===Number($('port').value)) return fail('DoH port must differ from the panel port.');
    if (!$('allowall').checked && !$('clientip').value.trim()) return fail('Enter the first client IP or allow any client.');
  }
  if (step===4) {
    const exposure=document.querySelector('input[name=exposure]:checked').value;
    const body={username:$('username').value.trim(),password:$('password').value,port:Number($('port').value),exposure,upstreams:$('upstreams').value.split(','),doh_port:Number($('dohport').value),allow_all:$('allowall').checked,client_ip:$('clientip').value.trim(),client_name:$('clientname').value.trim()};
    $('next').disabled=true;
    const r=await fetch('/api/setup/complete',{method:'POST',headers:Object.assign({'Content-Type':'application/json'},H),body:JSON.stringify(body)});
    const d=await r.json().catch(()=>({}));
    $('next').disabled=false;
    if (!r.ok) return fail(d.error||'Setup failed.');
    $('login').textContent=d.login_url; $('login').href=d.login_url; step=5; show(); return;
  }
  if (step===0) { step=1; show(); return; }
  if (step===3) {
    const exposure=document.querySelector('input[name=exposure]:checked').value;
    const allow=$('allowall').checked;
    $('review').innerHTML='<p>Panel: <code>'+exposure+'</code> on port <code>'+$('port').value+'</code></p><p>Upstreams: <code>'+$('upstreams').value+'</code> · DoH port <code>'+$('dohport').value+'</code></p><p>Access: '+(allow?'any client':'first client '+($('clientip').value||'(none)'))+'</p>';
    $('reviewwarn').style.display=exposure==='public-http'?'block':'none';
  }
  step++; show();
});
$('back').addEventListener('click',()=>{ if(step>0&&step<5){step--;show();} });
show();
</script></body></html>`
