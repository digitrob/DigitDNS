package web

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"digitdns/internal/database"
	"digitdns/internal/httpx"
)

const pairTicketTTL = 2 * time.Minute

func hashPairTicket(ticket string) string {
	sum := sha256.Sum256([]byte(ticket))
	return hex.EncodeToString(sum[:])
}

// handleAuthPairTicket mints a short-lived, single-use phone-pairing credential.
// It is authenticated: only a signed-in operator can create one. The QR carries
// the ticket, the server origin and the admin path; no password or API key is
// ever encoded.
func (ws *WebServer) handleAuthPairTicket(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	if r.Method != http.MethodPost {
		httpx.WriteMethodNotAllowed(w, "POST")
		return
	}
	if ws.sessions == nil || ws.db == nil {
		httpx.WriteJSONError(w, http.StatusServiceUnavailable, "pairing is unavailable")
		return
	}
	origin := ws.panelOrigin()
	if origin == "" {
		httpx.WriteJSONError(w, http.StatusBadRequest, "the panel origin is not configured")
		return
	}

	_ = ws.db.PrunePairTickets(time.Now()) // best-effort; expired QRs are dead weight
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		httpx.WriteJSONError(w, http.StatusInternalServerError, "could not create a pairing ticket")
		return
	}
	ticket := hex.EncodeToString(raw)
	expires := time.Now().Add(pairTicketTTL)
	if err := ws.db.SavePairTicket(hashPairTicket(ticket), database.PairTicket{
		Expires:   expires,
		Origin:    origin,
		AdminPath: ws.adminPath(),
		CreatedAt: time.Now(),
	}); err != nil {
		httpx.WriteJSONError(w, http.StatusInternalServerError, "could not store the pairing ticket")
		return
	}

	uri := fmt.Sprintf(
		"digitdns://pair?o=%s&p=%s&t=%s",
		url.QueryEscape(origin),
		url.QueryEscape(ws.adminPath()),
		ticket,
	)
	svg, err := qrSVG(uri)
	if err != nil {
		httpx.WriteJSONError(w, http.StatusInternalServerError, "could not render the pairing QR")
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"ticket":     ticket,
		"expires_at": expires.UTC().Format(time.RFC3339),
		"uri":        uri,
		"qr_svg":     svg,
	})
}

// handleAuthPairStatus is polled by the dashboard after it shows the QR. It only
// reports waiting/paired/expired; a random ticket and a real one with the same
// state are indistinguishable to anyone without the authenticated session.
func (ws *WebServer) handleAuthPairStatus(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		httpx.WriteMethodNotAllowed(w, "GET, HEAD")
		return
	}
	ticket := strings.TrimSpace(r.URL.Query().Get("ticket"))
	if ticket == "" {
		httpx.WriteJSONError(w, http.StatusBadRequest, "ticket is required")
		return
	}
	state := "expired"
	var expires time.Time
	if ws.db != nil {
		if rec, ok, err := ws.db.GetPairTicket(hashPairTicket(ticket)); err == nil && ok {
			expires = rec.Expires
			switch {
			case rec.Used:
				state = "paired"
			case time.Now().After(rec.Expires):
				state = "expired"
			default:
				state = "waiting"
			}
		}
	}
	w.Header().Set("Cache-Control", "no-store")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"state":      state,
		"expires_at": expires.UTC().Format(time.RFC3339),
	})
}

// handleAuthPairExchange is the phone's half of the handshake. It is
// unauthenticated by design — the ticket is the credential — and it consumes the
// ticket atomically, so a replay after the first exchange is refused.
func (ws *WebServer) handleAuthPairExchange(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	if r.Method != http.MethodPost {
		httpx.WriteMethodNotAllowed(w, "POST")
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 8<<10)
	var req struct {
		Ticket string `json:"ticket"`
		Device string `json:"device"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		httpx.WriteJSONError(w, http.StatusBadRequest, "Invalid request payload")
		return
	}
	ticket := strings.TrimSpace(req.Ticket)
	if ticket == "" {
		httpx.WriteJSONError(w, http.StatusBadRequest, "ticket is required")
		return
	}
	out, err := ws.exchangePairTicket(ticket, req.Device)
	if err != nil {
		httpx.WriteJSONError(w, http.StatusUnauthorized, err.Error())
		return
	}
	_ = json.NewEncoder(w).Encode(out)
}

// exchangePairTicket is the shared core of the panel and v3 pairing exchanges.
// It consumes the ticket atomically and returns the session plus the connection
// coordinates the app must save.
func (ws *WebServer) exchangePairTicket(ticket, device string) (map[string]any, error) {
	ticket = strings.TrimSpace(ticket)
	if ticket == "" {
		return nil, fmt.Errorf("ticket is required")
	}
	if ws.sessions == nil || ws.db == nil {
		return nil, fmt.Errorf("pairing is unavailable")
	}
	rec, ok, err := ws.db.ConsumePairTicket(hashPairTicket(ticket))
	if err != nil || !ok {
		return nil, fmt.Errorf("this pairing code is invalid or has expired")
	}
	token := ws.sessions.CreateRemembered(true)
	adminUser, _, _ := ws.settings.AdminCredentials()
	if adminUser == "" {
		adminUser = "admin"
	}
	if device := strings.TrimSpace(device); device != "" {
		rec.Used = true
		rec.Device = device
		_ = ws.db.SavePairTicket(hashPairTicket(ticket), rec)
	}
	return map[string]any{
		"token":      token,
		"origin":     rec.Origin,
		"admin_path": rec.AdminPath,
		"username":   adminUser,
	}, nil
}
