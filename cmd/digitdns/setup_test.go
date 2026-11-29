package main

import (
	"bytes"
	"net"
	"path/filepath"
	"strings"
	"testing"

	"digitdns/internal/crypto"
	"digitdns/internal/database"
	"digitdns/internal/service"
)

// newSetupTestDB opens an encrypted database in a temp directory, the same way
// the daemon does, so the setup tests exercise real persistence rather than a
// map of fakes.
func newSetupTestDB(t *testing.T) *database.DB {
	t.Helper()
	cipher, err := crypto.NewCipher(bytes.Repeat([]byte{0x51}, 32))
	if err != nil {
		t.Fatalf("NewCipher: %v", err)
	}
	db, err := database.Open(filepath.Join(t.TempDir(), "data.db"), cipher)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

// freePort reserves an ephemeral port and hands it back closed, so a test can
// exercise the wizard's availability probe without owning a fixed port.
func freePort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("reserve port: %v", err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	_ = ln.Close()
	return port
}

func newSetupTestOptions(t *testing.T) firstRunOptions {
	t.Helper()
	db := newSetupTestDB(t)
	server := &database.ServerSettings{WebPort: 27586, AdminUsername: "admin"}
	dnsSettings := &database.DNSSettings{DoHPort: freePort(t)}
	tlsSettings := &database.TLSSettings{}
	return firstRunOptions{
		DB:        db,
		Server:    server,
		DNS:       dnsSettings,
		TLS:       tlsSettings,
		Clients:   service.NewClientService(db, false),
		SetupPort: 27586,
		PublicIP:  "203.0.113.10",
		Version:   "test",
	}
}

func TestLoadSetupStateFreshInstallIsPending(t *testing.T) {
	db := newSetupTestDB(t)
	st, err := loadSetupState(db, false)
	if err != nil {
		t.Fatalf("loadSetupState: %v", err)
	}
	if !st.Pending || st.Complete {
		t.Fatalf("fresh install state = %+v, want pending", st)
	}
}

// An upgraded database already has a server record but never wrote the marker.
// It must read as complete, otherwise the first restart after an upgrade would
// serve the setup page over a working panel.
func TestLoadSetupStateUpgradeIsComplete(t *testing.T) {
	db := newSetupTestDB(t)
	st, err := loadSetupState(db, true)
	if err != nil {
		t.Fatalf("loadSetupState: %v", err)
	}
	if !st.Complete || st.Pending {
		t.Fatalf("upgrade state = %+v, want complete", st)
	}
	// The marker is persisted so later boots do not need the fallback.
	st2, err := loadSetupState(db, true)
	if err != nil {
		t.Fatalf("loadSetupState(second): %v", err)
	}
	if !st2.Complete || st2.Pending {
		t.Fatalf("second read = %+v, want complete", st2)
	}
}

func TestApplyFirstRunPersistsEverything(t *testing.T) {
	opts := newSetupTestOptions(t)
	loginURL, err := applyFirstRun(opts, firstRunInput{
		Username:   "operator",
		Password:   "correct-horse-battery-staple",
		Port:       27586,
		Exposure:   "public-http",
		Upstreams:  []string{"1.1.1.1, 8.8.8.8:53"},
		AllowAll:   false,
		ClientIP:   "198.51.100.7",
		ClientName: "first-device",
	})
	if err != nil {
		t.Fatalf("applyFirstRun: %v", err)
	}
	if !strings.Contains(loginURL, "203.0.113.10:27586/") || !strings.Contains(loginURL, "/login") {
		t.Fatalf("login URL = %q", loginURL)
	}
	if opts.Server.AdminUsername != "operator" {
		t.Fatalf("username = %q", opts.Server.AdminUsername)
	}
	if opts.Server.AdminPassword == "correct-horse-battery-staple" {
		t.Fatal("password stored in plaintext")
	}
	if !crypto.VerifyPassword(opts.Server.AdminPassword, "correct-horse-battery-staple") {
		t.Fatal("stored hash does not verify the submitted password")
	}
	if opts.Server.PanelExposure != "public-http" || opts.Server.BindHost != "0.0.0.0" {
		t.Fatalf("exposure = %q bind = %q", opts.Server.PanelExposure, opts.Server.BindHost)
	}
	if opts.Server.WebPort != 27586 {
		t.Fatalf("web port = %d", opts.Server.WebPort)
	}
	if in := opts.DNS.DoHPort; in == 0 || in == 8443 {
		t.Fatalf("DoH port = %d, want the fixture's chosen port", in)
	}
	if opts.Server.AdminPath == "" {
		t.Fatal("admin path was not generated")
	}
	if len(opts.DNS.Upstreams) != 2 || opts.DNS.Upstreams[0] != "1.1.1.1:53" || opts.DNS.Upstreams[1] != "8.8.8.8:53" {
		t.Fatalf("upstreams = %v", opts.DNS.Upstreams)
	}
	st, err := loadSetupState(opts.DB, true)
	if err != nil {
		t.Fatalf("loadSetupState: %v", err)
	}
	if !st.Complete {
		t.Fatalf("setup not marked complete: %+v", st)
	}
	clients, err := opts.Clients.ListClients()
	if err != nil {
		t.Fatalf("ListClients: %v", err)
	}
	if len(clients) != 1 || clients[0].Name != "first-device" {
		t.Fatalf("clients = %+v", clients)
	}
}

func TestApplyFirstRunLoopbackStaysPrivate(t *testing.T) {
	opts := newSetupTestOptions(t)
	loginURL, err := applyFirstRun(opts, firstRunInput{
		Username:  "operator",
		Password:  "correct-horse-battery-staple",
		Port:      27586,
		Exposure:  "loopback",
		Upstreams: []string{"1.1.1.1"},
	})
	if err != nil {
		t.Fatalf("applyFirstRun: %v", err)
	}
	if opts.Server.BindHost != "127.0.0.1" {
		t.Fatalf("bind = %q, want loopback", opts.Server.BindHost)
	}
	if !strings.Contains(loginURL, "127.0.0.1:27586/") {
		t.Fatalf("login URL = %q", loginURL)
	}
}

func TestApplyFirstRunRejectsBadInput(t *testing.T) {
	cases := []struct {
		name  string
		input firstRunInput
		want  string
	}{
		{
			name:  "short username",
			input: firstRunInput{Username: "ab", Password: "correct-horse-battery-staple", Port: 27586, Exposure: "loopback", Upstreams: []string{"1.1.1.1"}},
			want:  "username",
		},
		{
			name:  "username with a space",
			input: firstRunInput{Username: "ad min", Password: "correct-horse-battery-staple", Port: 27586, Exposure: "loopback", Upstreams: []string{"1.1.1.1"}},
			want:  "username",
		},
		{
			name:  "short password",
			input: firstRunInput{Username: "admin", Password: "short", Port: 27586, Exposure: "loopback", Upstreams: []string{"1.1.1.1"}},
			want:  "password",
		},
		{
			name:  "weak password",
			input: firstRunInput{Username: "admin", Password: "adminadminadmin", Port: 27586, Exposure: "loopback", Upstreams: []string{"1.1.1.1"}},
			want:  "predictable",
		},
		{
			name:  "privileged port",
			input: firstRunInput{Username: "admin", Password: "correct-horse-battery-staple", Port: 80, Exposure: "loopback", Upstreams: []string{"1.1.1.1"}},
			want:  "port",
		},
		{
			name:  "bad exposure",
			input: firstRunInput{Username: "admin", Password: "correct-horse-battery-staple", Port: 27586, Exposure: "public", Upstreams: []string{"1.1.1.1"}},
			want:  "exposure",
		},
		{
			name:  "bad upstream",
			input: firstRunInput{Username: "admin", Password: "correct-horse-battery-staple", Port: 27586, Exposure: "loopback", Upstreams: []string{"1.1.1.1:abc"}},
			want:  "upstream",
		},
		{
			name:  "no upstream",
			input: firstRunInput{Username: "admin", Password: "correct-horse-battery-staple", Port: 27586, Exposure: "loopback", Upstreams: nil},
			want:  "upstream",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			opts := newSetupTestOptions(t)
			if _, err := applyFirstRun(opts, tc.input); err == nil {
				t.Fatal("invalid input was accepted")
			} else if !strings.Contains(strings.ToLower(err.Error()), tc.want) {
				t.Fatalf("error = %q, want it to mention %q", err, tc.want)
			}
			st, err := loadSetupState(opts.DB, false)
			if err != nil {
				t.Fatalf("loadSetupState: %v", err)
			}
			if st.Complete {
				t.Fatal("a rejected submission marked setup complete")
			}
		})
	}
}

func TestNormalizeFirstRunUpstreamsDeduplicates(t *testing.T) {
	got, err := normalizeFirstRunUpstreams([]string{"1.1.1.1:53, 1.1.1.1", "8.8.8.8"})
	if err != nil {
		t.Fatalf("normalizeFirstRunUpstreams: %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("upstreams = %v", got)
	}
}
