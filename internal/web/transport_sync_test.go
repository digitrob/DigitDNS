package web

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"digitdns/internal/database"
)

// TestResolutionChipsDriveClientTransports proves the Upstream Resolvers
// transport chips and the Client Transports switches are one policy: a chip
// save updates the listener flags and hands the applier the new DNSSettings.
func TestResolutionChipsDriveClientTransports(t *testing.T) {
	ws, db, cleanup := setupTestWebServer(t)
	defer cleanup()

	var applied database.DNSSettings
	ws.SetTransportApplier(func(cfg database.DNSSettings, _ []string) error {
		applied = cfg
		return nil
	})

	req := httptest.NewRequest(http.MethodPost, "/api/settings/resolution", strings.NewReader(`{"transports":["dot"]}`))
	rec := httptest.NewRecorder()
	ws.handleResolutionSettings(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("resolution save = %d: %s", rec.Code, rec.Body.String())
	}

	var saved database.DNSSettings
	if err := db.GetSetting("dns", &saved); err != nil {
		t.Fatalf("GetSetting(dns): %v", err)
	}
	if !saved.PlainDNSDisabled || saved.DoTDisabled || !saved.DoHDisabled || saved.DoQEnabled || saved.DNSCryptEnabled {
		t.Errorf("saved client flags = %#v", saved)
	}
	if !saved.DoH3Disabled {
		t.Errorf("DoH3 must be off when only DoT is selected: %#v", saved)
	}
	if len(saved.Transports) != 1 || saved.Transports[0] != "dot" {
		t.Errorf("saved transports = %#v, want [dot]", saved.Transports)
	}
	if applied.DoTDisabled || applied.PlainDNSDisabled != true {
		t.Errorf("applier did not receive the chip policy: %#v", applied)
	}
}

// TestClientTransportSwitchesDriveResolutionChips is the reverse direction:
// turning DoH3 on in Settings makes the resolver chips show DoH and DoH3.
func TestClientTransportSwitchesDriveResolutionChips(t *testing.T) {
	ws, db, cleanup := setupTestWebServer(t)
	defer cleanup()

	rec := postTransportSettings(t, ws, `{"doh_enabled":true,"doh3_enabled":true}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("transport save = %d: %s", rec.Code, rec.Body.String())
	}
	var saved database.DNSSettings
	if err := db.GetSetting("dns", &saved); err != nil {
		t.Fatalf("GetSetting(dns): %v", err)
	}
	if saved.DoHDisabled || saved.DoH3Disabled {
		t.Errorf("DoH/DoH3 flags = %#v", saved)
	}
	if !contains(saved.Transports, "doh") || !contains(saved.Transports, "doh3") {
		t.Errorf("saved transports = %#v, want doh and doh3", saved.Transports)
	}

	rec = httptest.NewRecorder()
	ws.handleResolutionSettings(rec, httptest.NewRequest(http.MethodGet, "/api/settings/resolution", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("resolution read = %d", rec.Code)
	}
	if body := rec.Body.String(); !strings.Contains(body, `"doh3"`) || !strings.Contains(body, `"doh"`) {
		t.Errorf("resolution view does not carry the client switches: %s", body)
	}
}

func contains(list []string, want string) bool {
	for _, v := range list {
		if v == want {
			return true
		}
	}
	return false
}

// TestAdaptiveIntervalSaveDoesNotApplyTransports covers a record written before
// the transport chips existed (`Transports` is empty). The card must report the
// switches that are actually on, not all protocols; otherwise the next interval
// save sends DNSCrypt with the chips, the applier tries to start a listener whose
// provider keys were never generated, and the interval cannot be changed until
// DNSCrypt has been toggled once. The unchanged set must also skip the applier
// entirely, so an unrelated interval edit never rebinds a listener.
func TestAdaptiveIntervalSaveDoesNotApplyTransports(t *testing.T) {
	ws, db, cleanup := setupTestWebServer(t)
	defer cleanup()

	applied := 0
	ws.SetTransportApplier(func(cfg database.DNSSettings, _ []string) error {
		applied++
		if cfg.DNSCryptEnabled {
			return errors.New("DNSCrypt requires generated provider keys")
		}
		return nil
	})

	rec := httptest.NewRecorder()
	ws.handleResolutionSettings(rec, httptest.NewRequest(http.MethodGet, "/api/settings/resolution", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("resolution read = %d: %s", rec.Code, rec.Body.String())
	}
	var view resolutionView
	if err := json.Unmarshal(rec.Body.Bytes(), &view); err != nil {
		t.Fatalf("decode resolution view: %v", err)
	}
	if slices.Contains(view.Transports, "dnscrypt") {
		t.Fatalf("legacy record advertised DNSCrypt while its listener is off: %v", view.Transports)
	}

	payload, err := json.Marshal(map[string]any{
		"transports":                view.Transports,
		"default_strategy":          view.DefaultStrategy,
		"adaptive_interval_minutes": 15,
		"profiles":                  view.Profiles,
	})
	if err != nil {
		t.Fatalf("encode interval save: %v", err)
	}
	rec = httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/api/settings/resolution", bytes.NewReader(payload))
	ws.handleResolutionSettings(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("interval save = %d: %s", rec.Code, rec.Body.String())
	}
	if applied != 0 {
		t.Fatalf("interval save applied transports %d time(s); an unchanged set must not rebind listeners", applied)
	}

	var stored database.DNSSettings
	if err := db.GetSetting("dns", &stored); err != nil {
		t.Fatalf("read stored dns settings: %v", err)
	}
	if stored.AdaptiveIntervalMinutes != 15 {
		t.Errorf("stored interval = %d, want 15", stored.AdaptiveIntervalMinutes)
	}
	if stored.DNSCryptEnabled {
		t.Errorf("interval save enabled DNSCrypt: %#v", stored)
	}
}

// TestIntervalSaveWithBrokenDNSCryptStillSaves pins the reported symptom: a box
// whose DNSCrypt switch is on but whose provider keys were never generated could
// not change the Adaptive interval, because every resolution save re-applied the
// whole transport policy and the DNSCrypt listener refused to start. An unchanged
// set must not call the applier at all.
func TestIntervalSaveWithBrokenDNSCryptStillSaves(t *testing.T) {
	ws, db, cleanup := setupTestWebServer(t)
	defer cleanup()

	if err := db.SetSetting("dns", database.DNSSettings{
		DNSCryptEnabled: true,
		DNSCryptPort:    5443,
		Transports:      []string{"plain", "dot", "doh", "dnscrypt"},
	}); err != nil {
		t.Fatalf("seed DNSCrypt-enabled record: %v", err)
	}

	applied := 0
	ws.SetTransportApplier(func(cfg database.DNSSettings, _ []string) error {
		applied++
		if cfg.DNSCryptEnabled {
			return errors.New("DNSCrypt requires generated provider keys")
		}
		return nil
	})

	rec := httptest.NewRecorder()
	ws.handleResolutionSettings(rec, httptest.NewRequest(http.MethodGet, "/api/settings/resolution", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("resolution read = %d: %s", rec.Code, rec.Body.String())
	}
	var view resolutionView
	if err := json.Unmarshal(rec.Body.Bytes(), &view); err != nil {
		t.Fatalf("decode resolution view: %v", err)
	}
	if !slices.Contains(view.Transports, "dnscrypt") {
		t.Fatalf("view hid the enabled DNSCrypt transport: %v", view.Transports)
	}

	payload, err := json.Marshal(map[string]any{
		"transports":                view.Transports,
		"default_strategy":          view.DefaultStrategy,
		"adaptive_interval_minutes": 5,
		"profiles":                  view.Profiles,
	})
	if err != nil {
		t.Fatalf("encode interval save: %v", err)
	}
	rec = httptest.NewRecorder()
	ws.handleResolutionSettings(rec, httptest.NewRequest(http.MethodPost, "/api/settings/resolution", bytes.NewReader(payload)))
	if rec.Code != http.StatusOK {
		t.Fatalf("interval save = %d: %s", rec.Code, rec.Body.String())
	}
	if applied != 0 {
		t.Fatalf("interval save applied transports %d time(s), want 0", applied)
	}

	var stored database.DNSSettings
	if err := db.GetSetting("dns", &stored); err != nil {
		t.Fatalf("read stored dns settings: %v", err)
	}
	if stored.AdaptiveIntervalMinutes != 5 {
		t.Errorf("stored interval = %d, want 5", stored.AdaptiveIntervalMinutes)
	}
	if !stored.DNSCryptEnabled {
		t.Error("interval save disabled DNSCrypt; unrelated settings must not change it")
	}
}
