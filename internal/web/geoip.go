package web

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"strings"
	"time"

	"digitdns/internal/geoip"
	"digitdns/internal/httpx"
)

// SetGeoIP attaches the country database. A nil service is valid — the lighter
// test harnesses never set one, and the handlers then answer 503 rather than
// pretending a database exists.
func (ws *WebServer) SetGeoIP(service *geoip.Service) {
	ws.geoIP = service
}

// countryOfServer resolves the public address the settings record advertises.
// It is cheap: the database is in memory and a lookup is a prefix search.
func (ws *WebServer) countryOfServer() string {
	if ws.geoIP == nil {
		return ""
	}
	ip := net.ParseIP(strings.TrimSpace(ws.settings.GetPublicIP()))
	if ip == nil {
		return ""
	}
	return ws.geoIP.Country(ip)
}

func (ws *WebServer) geoIPStatus() geoip.Status {
	if ws.geoIP == nil {
		return geoip.Status{Error: "the GeoIP database is not available on this server"}
	}
	status := ws.geoIP.Status()
	status.Country = ws.countryOfServer()
	return status
}

// handleGeoIPStatus reports the database's age, source and the country resolved
// for the server's own address. The Settings card renders it next to the flag.
func (ws *WebServer) handleGeoIPStatus(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		httpx.WriteMethodNotAllowed(w, "GET, HEAD")
		return
	}
	if ws.geoIP == nil {
		httpx.WriteJSONError(w, http.StatusServiceUnavailable, "the GeoIP database is not available on this server")
		return
	}
	_ = json.NewEncoder(w).Encode(ws.geoIPStatus())
}

// handleGeoIPUpdate performs a manual refresh. It is the same call the daily
// loop makes; the download is bounded by a timeout so a slow mirror cannot hold
// the request open indefinitely.
func (ws *WebServer) handleGeoIPUpdate(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	if r.Method != http.MethodPost {
		httpx.WriteMethodNotAllowed(w, "POST")
		return
	}
	if ws.geoIP == nil {
		httpx.WriteJSONError(w, http.StatusServiceUnavailable, "the GeoIP database is not available on this server")
		return
	}

	// A manual refresh can outlive the browser tab that started it. Tying the
	// download to r.Context() made a navigation, a refresh or a retried click
	// abort the mirror download and surface "context canceled" to the operator.
	// The 90 s deadline is the only cancellation this refresh honours.
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	if err := ws.geoIP.Update(ctx); err != nil {
		httpx.WriteJSONError(w, http.StatusBadGateway, friendlyGeoIPUpdateError(err))
		return
	}
	_ = json.NewEncoder(w).Encode(ws.geoIPStatus())
}

// friendlyGeoIPUpdateError keeps transport plumbing out of the settings card.
// The timeout is real; the browser's cancellation is not a GeoIP failure.
func friendlyGeoIPUpdateError(err error) string {
	message := err.Error()
	if errors.Is(err, context.DeadlineExceeded) ||
		strings.Contains(message, "context deadline exceeded") ||
		strings.Contains(message, "context canceled") {
		return "the GeoIP update did not finish in time — try again"
	}
	return message
}
