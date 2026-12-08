package web

import (
	"fmt"
	"net/http"
	"net/url"
	"strings"

	"digitdns/internal/httpx"
)

// handleClientQR renders one client's subscription or registration link as an
// SVG QR. The token never reaches a URL, a log or a third-party renderer: the
// endpoint is authenticated, reads the client by id, and returns the image.
//
// secret=1 is an explicit opt-in to a provisioning QR that also carries the
// registration secret. It is a write credential, so the caller must have pressed
// the warning in the dashboard; the response is never cached.
func (ws *WebServer) handleClientQR(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		httpx.WriteMethodNotAllowed(w, "GET, HEAD")
		return
	}
	if ws.clients == nil {
		httpx.WriteJSONError(w, http.StatusServiceUnavailable, "the client roster is unavailable")
		return
	}
	id := strings.TrimSpace(r.URL.Query().Get("id"))
	if id == "" {
		httpx.WriteJSONError(w, http.StatusBadRequest, "id is required")
		return
	}
	client, err := ws.clients.GetClient(id)
	if err != nil {
		httpx.WriteClientError(w, err)
		return
	}
	kind := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("kind")))
	if kind == "" {
		kind = "sub"
	}
	if kind != "sub" && kind != "reg" {
		httpx.WriteJSONError(w, http.StatusBadRequest, "kind must be sub or reg")
		return
	}

	link := ws.subscriptionLink(client.Token)
	if kind == "reg" {
		link = ws.registerLink(client.Token)
	}
	if link == "" {
		httpx.WriteJSONError(w, http.StatusBadRequest, "the subscription origin is not configured")
		return
	}

	content := link
	if kind == "sub" && r.URL.Query().Get("secret") == "1" && client.RegisterSecret != "" {
		content = fmt.Sprintf(
			"digitdns://sub?link=%s&secret=%s",
			url.QueryEscape(link),
			url.QueryEscape(client.RegisterSecret),
		)
	}

	svg, err := qrSVG(content)
	if err != nil {
		httpx.WriteJSONError(w, http.StatusInternalServerError, "could not render the QR code")
		return
	}
	w.Header().Set("Content-Type", "image/svg+xml")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	_, _ = w.Write([]byte(svg))
}
