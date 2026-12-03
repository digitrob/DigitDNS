package web

import (
	"encoding/json"
	"net/http"
	"strings"

	"digitdns/internal/database"
	"digitdns/internal/filterpresets"
	"digitdns/internal/httpx"
	"digitdns/internal/service"
)

func (ws *WebServer) filteringUnavailable(w http.ResponseWriter) bool {
	if ws.filters == nil {
		httpx.WriteJSONError(w, http.StatusServiceUnavailable, "Filtering engine is not available on this instance")
		return true
	}
	return false
}

// handleFiltering returns the policy, list metadata and compiled rule count.
func (ws *WebServer) handleFiltering(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		httpx.WriteMethodNotAllowed(w, "GET, HEAD")
		return
	}
	if ws.filteringUnavailable(w) {
		return
	}
	ws.filters.EnsurePresetCounts()
	status, err := ws.filters.Status()
	if err != nil {
		httpx.WriteJSONError(w, http.StatusInternalServerError, "Could not read filtering status")
		return
	}
	_ = json.NewEncoder(w).Encode(status)
}

func (ws *WebServer) handleFilteringSettings(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	if r.Method != http.MethodPost {
		httpx.WriteMethodNotAllowed(w, "POST")
		return
	}
	if ws.filteringUnavailable(w) {
		return
	}
	var req database.FilteringSettings
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&req); err != nil {
		httpx.WriteJSONError(w, http.StatusBadRequest, "Invalid request payload")
		return
	}
	if err := ws.filters.SaveSettings(req); err != nil {
		httpx.WriteJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	status, err := ws.filters.Status()
	if err != nil {
		httpx.WriteJSONError(w, http.StatusInternalServerError, "Settings saved, but status could not be read")
		return
	}
	_ = json.NewEncoder(w).Encode(status)
}

func (ws *WebServer) handleFilteringRefresh(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	if r.Method != http.MethodPost {
		httpx.WriteMethodNotAllowed(w, "POST")
		return
	}
	if ws.filteringUnavailable(w) {
		return
	}
	ws.filters.RefreshAll()
	_ = json.NewEncoder(w).Encode(map[string]any{"success": true})
}

// handleFilterLists adds a URL subscription or an uploaded list body.
func (ws *WebServer) handleFilterLists(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	if r.Method != http.MethodPost {
		httpx.WriteMethodNotAllowed(w, "POST")
		return
	}
	if ws.filteringUnavailable(w) {
		return
	}
	var req struct {
		Name      string `json:"name"`
		URL       string `json:"url"`
		Homepage  string `json:"homepage"`
		Content   string `json:"content"`
		ProfileID string `json:"profile_id"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 20<<20)).Decode(&req); err != nil {
		httpx.WriteJSONError(w, http.StatusBadRequest, "Invalid request payload")
		return
	}
	var list database.FilterList
	var err error
	if strings.TrimSpace(req.ProfileID) != "" {
		list, err = ws.filters.AddListForProfile(req.ProfileID, req.Name, req.URL, req.Content, req.Homepage)
	} else {
		list, err = ws.filters.AddListWithMeta(req.Name, req.URL, req.Content, req.Homepage, "", "")
	}
	if err != nil {
		httpx.WriteJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	_ = json.NewEncoder(w).Encode(list)
}

// handleFilteringPresets returns the curated catalogue, and accepts a batch of
// preset IDs to install. The catalogue is static; only the raw list URLs are
// fetched by the updater.
func (ws *WebServer) handleFilteringPresets(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	if ws.filteringUnavailable(w) {
		return
	}
	switch r.Method {
	case http.MethodGet, http.MethodHead:
		_ = json.NewEncoder(w).Encode(map[string]any{"presets": filterpresets.All()})
	case http.MethodPost:
		var req struct {
			IDs []string `json:"ids"`
		}
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&req); err != nil {
			httpx.WriteJSONError(w, http.StatusBadRequest, "Invalid request payload")
			return
		}
		if len(req.IDs) == 0 {
			httpx.WriteJSONError(w, http.StatusBadRequest, "ids is required")
			return
		}
		if len(req.IDs) > 100 {
			httpx.WriteJSONError(w, http.StatusBadRequest, "too many presets in one request")
			return
		}
		_ = json.NewEncoder(w).Encode(ws.filters.AddPresets(req.IDs))
	default:
		httpx.WriteMethodNotAllowed(w, "GET, HEAD, POST")
	}
}

func (ws *WebServer) handleFilterListItem(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	if ws.filteringUnavailable(w) {
		return
	}
	rest := strings.Trim(strings.TrimPrefix(r.URL.Path, "/api/filtering/lists/"), "/")
	if rest == "" {
		httpx.WriteJSONError(w, http.StatusBadRequest, "Missing filter list id")
		return
	}
	parts := strings.Split(rest, "/")
	id := parts[0]
	if id == "" || len(id) > 64 || strings.ContainsAny(id, " /\\") {
		httpx.WriteJSONError(w, http.StatusBadRequest, "Invalid filter list id")
		return
	}
	if len(parts) == 2 && parts[1] == "update" {
		if r.Method != http.MethodPost {
			httpx.WriteMethodNotAllowed(w, "POST")
			return
		}
		ws.filters.UpdateList(id)
		_ = json.NewEncoder(w).Encode(map[string]any{"success": true})
		return
	}
	if len(parts) != 1 {
		httpx.WriteJSONError(w, http.StatusNotFound, "Unknown filter list action")
		return
	}
	switch r.Method {
	case http.MethodDelete:
		if err := ws.filters.DeleteList(id); err != nil {
			httpx.WriteJSONError(w, http.StatusInternalServerError, "Could not delete filter list")
			return
		}
		w.WriteHeader(http.StatusNoContent)
	case http.MethodPatch, http.MethodPost:
		var req struct {
			Enabled *bool `json:"enabled"`
		}
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&req); err != nil {
			httpx.WriteJSONError(w, http.StatusBadRequest, "Invalid request payload")
			return
		}
		if req.Enabled == nil {
			httpx.WriteJSONError(w, http.StatusBadRequest, "enabled is required")
			return
		}
		if err := ws.filters.SetListEnabled(id, *req.Enabled); err != nil {
			httpx.WriteJSONError(w, http.StatusBadRequest, err.Error())
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"success": true})
	default:
		httpx.WriteMethodNotAllowed(w, "PATCH, POST, DELETE")
	}
}

// filterProfileView decorates a profile for the panel: built-ins and assignment
// counts are not stored on the editable record.
type filterProfileView struct {
	database.FilterProfile
	Builtin          bool                       `json:"builtin"`
	AllLists         bool                       `json:"all_lists,omitempty"`
	AssignedUsers    int                        `json:"assigned_users"`
	AssignedDevices  int                        `json:"assigned_devices"`
	ListNames        []string                   `json:"list_names"`
	AllowlistSources []database.AllowlistSource `json:"allowlist_sources"`
}

func (ws *WebServer) handleFilterProfiles(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	if ws.filteringUnavailable(w) {
		return
	}
	switch r.Method {
	case http.MethodGet, http.MethodHead:
		profiles, err := ws.filters.FilterProfiles()
		if err != nil {
			httpx.WriteJSONError(w, http.StatusInternalServerError, "Could not read filtering profiles")
			return
		}
		lists, err := ws.filters.Lists()
		if err != nil {
			httpx.WriteJSONError(w, http.StatusInternalServerError, "Could not read blocklists")
			return
		}
		clients, _ := ws.clients.ListClients()
		userCounts := map[string]int{}
		deviceCounts := map[string]int{}
		for _, c := range clients {
			if c.FilterProfileID != "" {
				userCounts[c.FilterProfileID]++
			}
			for _, profile := range c.DeviceProfiles {
				if profile != "" {
					deviceCounts[profile]++
				}
			}
		}
		listNames := make(map[string]string, len(lists))
		for _, list := range lists {
			listNames[list.ID] = list.Name
		}
		namesFor := func(ids []string) []string {
			out := make([]string, 0, len(ids))
			for _, id := range ids {
				if name := listNames[id]; name != "" {
					out = append(out, name)
				}
			}
			return out
		}
		views := []filterProfileView{
			{
				FilterProfile: database.FilterProfile{
					ID: service.FilterProfileDefaultID, Name: "Default", Enabled: true,
					Description: "Every enabled blocklist, the global allowlist and global custom rules.",
					ListIDs:     []string{}, Allowlist: []string{},
				},
				Builtin: true, AllLists: true,
				AllowlistSources: []database.AllowlistSource{},
				AssignedUsers:    userCounts[service.FilterProfileDefaultID] + userCounts[""],
				AssignedDevices:  deviceCounts[service.FilterProfileDefaultID],
			},
			{
				FilterProfile: database.FilterProfile{
					ID: service.FilterProfileNoneID, Name: "No filtering", Enabled: true,
					Description: "No blocklists. Global custom rules still do not apply to this profile.",
					ListIDs:     []string{}, Allowlist: []string{},
				},
				Builtin:          true,
				AllowlistSources: []database.AllowlistSource{},
				AssignedUsers:    userCounts[service.FilterProfileNoneID],
				AssignedDevices:  deviceCounts[service.FilterProfileNoneID],
			},
		}
		for _, p := range profiles {
			sources, _ := ws.db.ListAllowlistSources(p.ID)
			views = append(views, filterProfileView{
				FilterProfile:    p,
				AssignedUsers:    userCounts[p.ID],
				AssignedDevices:  deviceCounts[p.ID],
				ListNames:        namesFor(p.ListIDs),
				AllowlistSources: sources,
			})
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"profiles": views, "lists": lists, "presets": filterpresets.All()})

	case http.MethodPost:
		var req struct {
			database.FilterProfile
			PresetIDs []string `json:"preset_ids"`
		}
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&req); err != nil {
			httpx.WriteJSONError(w, http.StatusBadRequest, "Invalid request payload")
			return
		}
		profile, added, err := ws.filters.SaveFilterProfileWithPresets(req.FilterProfile, req.PresetIDs)
		if err != nil {
			httpx.WriteJSONError(w, http.StatusBadRequest, err.Error())
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"profile": profile, "added_lists": added})

	default:
		httpx.WriteMethodNotAllowed(w, "GET, HEAD, POST")
	}
}

func (ws *WebServer) handleFilterProfileDelete(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	if r.Method != http.MethodPost {
		httpx.WriteMethodNotAllowed(w, "POST")
		return
	}
	if ws.filteringUnavailable(w) {
		return
	}
	var req struct {
		ID string `json:"id"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || strings.TrimSpace(req.ID) == "" {
		httpx.WriteJSONError(w, http.StatusBadRequest, "Profile ID required")
		return
	}
	if err := ws.filters.DeleteFilterProfile(req.ID); err != nil {
		httpx.WriteJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	_ = json.NewEncoder(w).Encode(map[string]bool{"deleted": true})
}

// handleAllowlistImport stores a plain-text or AdGuard-format whitelist file as
// a separate allowlist source. Owner empty means global; otherwise the value is
// a filtering-profile ID.
func (ws *WebServer) handleAllowlistImport(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	if r.Method != http.MethodPost {
		httpx.WriteMethodNotAllowed(w, "POST")
		return
	}
	if ws.filteringUnavailable(w) {
		return
	}
	var req struct {
		ProfileID string `json:"profile_id"`
		Name      string `json:"name"`
		URL       string `json:"url"`
		Content   string `json:"content"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<20)).Decode(&req); err != nil {
		httpx.WriteJSONError(w, http.StatusBadRequest, "Invalid request payload")
		return
	}
	source, stats, err := ws.filters.AddAllowlistSource(req.ProfileID, req.Name, req.URL, req.Content)
	if err != nil {
		httpx.WriteJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	_ = json.NewEncoder(w).Encode(map[string]any{"source": source, "stats": stats})
}

// handleAllowlistSourceToggle enables or disables one imported allowlist.
func (ws *WebServer) handleAllowlistSourceToggle(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	if r.Method != http.MethodPost {
		httpx.WriteMethodNotAllowed(w, "POST")
		return
	}
	if ws.filteringUnavailable(w) {
		return
	}
	var req struct {
		ID      string `json:"id"`
		Enabled bool   `json:"enabled"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || strings.TrimSpace(req.ID) == "" {
		httpx.WriteJSONError(w, http.StatusBadRequest, "Allowlist source ID required")
		return
	}
	if err := ws.filters.SetAllowlistSourceEnabled(req.ID, req.Enabled); err != nil {
		httpx.WriteJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	_ = json.NewEncoder(w).Encode(map[string]bool{"enabled": req.Enabled})
}

func (ws *WebServer) handleAllowlistSourceDelete(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	if r.Method != http.MethodPost {
		httpx.WriteMethodNotAllowed(w, "POST")
		return
	}
	var req struct {
		ID string `json:"id"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || strings.TrimSpace(req.ID) == "" {
		httpx.WriteJSONError(w, http.StatusBadRequest, "Allowlist source ID required")
		return
	}
	if err := ws.filters.DeleteAllowlistSource(req.ID); err != nil {
		httpx.WriteJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	_ = json.NewEncoder(w).Encode(map[string]bool{"deleted": true})
}
