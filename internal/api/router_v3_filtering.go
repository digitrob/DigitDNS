package api

import (
	"encoding/json"
	"net/http"
	"strings"
)

// handleV3Filtering exposes the dashboard's filtering status on the v3 surface.
// The body is the same document the panel reads, including settings, installed
// lists, the preset catalogue and the cached preset domain counts.
func (a *API) handleV3Filtering(w http.ResponseWriter, r *http.Request) {
	if a.v3Backend == nil {
		v3BackendUnavailable(w, r)
		return
	}
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		writeProblemAt(w, r, http.StatusMethodNotAllowed, "method_not_allowed", "GET or HEAD only")
		return
	}
	resp, err := a.v3Backend.FilteringStatus(r)
	if err != nil {
		writeProblemAt(w, r, backendProblemStatus(err), "filtering_error", err.Error())
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(resp)
}

// handleV3FilteringSettings saves the policy that applies to every list. POST is
// the panel's verb; PUT is accepted because the v3 surface is otherwise a full
// replace.
func (a *API) handleV3FilteringSettings(w http.ResponseWriter, r *http.Request) {
	if a.v3Backend == nil {
		v3BackendUnavailable(w, r)
		return
	}
	if r.Method != http.MethodPost && r.Method != http.MethodPut {
		writeProblemAt(w, r, http.StatusMethodNotAllowed, "method_not_allowed", "POST or PUT only")
		return
	}
	resp, err := a.v3Backend.SaveFilteringSettings(r)
	if err != nil {
		writeProblemAt(w, r, backendProblemStatus(err), "invalid_request", err.Error())
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(resp)
}

// handleV3FilteringRefresh starts a background refresh of every enabled list.
func (a *API) handleV3FilteringRefresh(w http.ResponseWriter, r *http.Request) {
	if a.v3Backend == nil {
		v3BackendUnavailable(w, r)
		return
	}
	if r.Method != http.MethodPost {
		writeProblemAt(w, r, http.StatusMethodNotAllowed, "method_not_allowed", "POST only")
		return
	}
	resp, err := a.v3Backend.RefreshFiltering(r)
	if err != nil {
		writeProblemAt(w, r, backendProblemStatus(err), "filtering_error", err.Error())
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(resp)
}

// handleV3FilteringPresets reads the curated catalogue or installs a batch of
// preset IDs. Installation is asynchronous: the response reports which IDs were
// added, skipped as duplicates, or rejected.
func (a *API) handleV3FilteringPresets(w http.ResponseWriter, r *http.Request) {
	if a.v3Backend == nil {
		v3BackendUnavailable(w, r)
		return
	}
	if r.Method != http.MethodGet && r.Method != http.MethodHead && r.Method != http.MethodPost {
		writeProblemAt(w, r, http.StatusMethodNotAllowed, "method_not_allowed", "GET, HEAD or POST only")
		return
	}
	resp, err := a.v3Backend.FilteringPresets(r)
	if err != nil {
		writeProblemAt(w, r, backendProblemStatus(err), "invalid_request", err.Error())
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(resp)
}

// handleV3FilteringLists adds a URL subscription or an uploaded list body. The
// request body is passed through untouched: the dashboard handler owns validation
// and the 20 MB cap, so a large upload is not rejected by the v3 router first.
func (a *API) handleV3FilteringLists(w http.ResponseWriter, r *http.Request) {
	if a.v3Backend == nil {
		v3BackendUnavailable(w, r)
		return
	}
	if r.Method != http.MethodPost {
		writeProblemAt(w, r, http.StatusMethodNotAllowed, "method_not_allowed", "POST only")
		return
	}
	resp, err := a.v3Backend.AddFilteringList(r)
	if err != nil {
		writeProblemAt(w, r, backendProblemStatus(err), "invalid_request", err.Error())
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(resp)
}

// handleV3FilteringListItem owns two shapes: /lists/{id} for enable, disable and
// delete, and /lists/{id}/update for a one-list refresh.
func (a *API) handleV3FilteringListItem(w http.ResponseWriter, r *http.Request) {
	if a.v3Backend == nil {
		v3BackendUnavailable(w, r)
		return
	}
	rest := strings.Trim(strings.TrimPrefix(r.URL.Path, "/api/v3/filtering/lists/"), "/")
	if rest == "" {
		writeProblemAt(w, r, http.StatusBadRequest, "invalid_request", "missing filter list id")
		return
	}
	parts := strings.Split(rest, "/")
	if len(parts) > 2 || (len(parts) == 2 && parts[1] != "update") {
		writeProblemAt(w, r, http.StatusNotFound, "not_found", "unknown filter list action")
		return
	}
	if len(parts) == 2 {
		if r.Method != http.MethodPost {
			writeProblemAt(w, r, http.StatusMethodNotAllowed, "method_not_allowed", "POST only")
			return
		}
	} else if r.Method != http.MethodPatch && r.Method != http.MethodPost && r.Method != http.MethodDelete {
		writeProblemAt(w, r, http.StatusMethodNotAllowed, "method_not_allowed", "PATCH, POST or DELETE")
		return
	}
	resp, err := a.v3Backend.FilteringListItem(r, rest)
	if err != nil {
		writeProblemAt(w, r, backendProblemStatus(err), "invalid_request", err.Error())
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(resp)
}

// handleV3FilterTest asks the live matcher which rule would decide a name. It is
// read-only: the dashboard handler it delegates to adds, removes and recompiles
// nothing.
func (a *API) handleV3FilterTest(w http.ResponseWriter, r *http.Request) {
	if a.v3Backend == nil {
		v3BackendUnavailable(w, r)
		return
	}
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		writeProblemAt(w, r, http.StatusMethodNotAllowed, "method_not_allowed", "GET or HEAD only")
		return
	}
	resp, err := a.v3Backend.FilterTest(r)
	if err != nil {
		writeProblemAt(w, r, backendProblemStatus(err), "invalid_request", err.Error())
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(resp)
}

// handleV3IconSearch exposes the dashboard's Iconify proxy on the credentialed
// v3 surface. The panel's own route is session-only; the companion can use either
// a session or the master API key, so it needs this route rather than that one.
func (a *API) handleV3IconSearch(w http.ResponseWriter, r *http.Request) {
	if a.v3Backend == nil {
		v3BackendUnavailable(w, r)
		return
	}
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		writeProblemAt(w, r, http.StatusMethodNotAllowed, "method_not_allowed", "GET or HEAD only")
		return
	}
	resp, err := a.v3Backend.IconSearch(r)
	if err != nil {
		writeProblemAt(w, r, backendProblemStatus(err), "invalid_request", err.Error())
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(resp)
}

// handleV3FilteringProfiles exposes the named filtering profiles and the list
// metadata the Android profile editor needs. GET reads, POST saves a profile
// (including preset_ids for profile-only installs).
func (a *API) handleV3FilteringProfiles(w http.ResponseWriter, r *http.Request) {
	if a.v3Backend == nil {
		v3BackendUnavailable(w, r)
		return
	}
	if r.Method != http.MethodGet && r.Method != http.MethodHead && r.Method != http.MethodPost {
		writeProblemAt(w, r, http.StatusMethodNotAllowed, "method_not_allowed", "GET, HEAD or POST only")
		return
	}
	resp, err := a.v3Backend.FilteringProfiles(r)
	if err != nil {
		writeProblemAt(w, r, backendProblemStatus(err), "invalid_request", err.Error())
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(resp)
}

// handleV3FilteringProfileDelete removes a custom profile. Built-ins are refused
// by the dashboard handler.
func (a *API) handleV3FilteringProfileDelete(w http.ResponseWriter, r *http.Request) {
	if a.v3Backend == nil {
		v3BackendUnavailable(w, r)
		return
	}
	if r.Method != http.MethodPost {
		writeProblemAt(w, r, http.StatusMethodNotAllowed, "method_not_allowed", "POST only")
		return
	}
	resp, err := a.v3Backend.DeleteFilteringProfile(r)
	if err != nil {
		writeProblemAt(w, r, backendProblemStatus(err), "invalid_request", err.Error())
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(resp)
}

// handleV3FilteringAllowlistImport stores a global or profile allowlist file.
func (a *API) handleV3FilteringAllowlistImport(w http.ResponseWriter, r *http.Request) {
	if a.v3Backend == nil {
		v3BackendUnavailable(w, r)
		return
	}
	if r.Method != http.MethodPost {
		writeProblemAt(w, r, http.StatusMethodNotAllowed, "method_not_allowed", "POST only")
		return
	}
	resp, err := a.v3Backend.ImportFilteringAllowlist(r)
	if err != nil {
		writeProblemAt(w, r, backendProblemStatus(err), "invalid_request", err.Error())
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(resp)
}

// handleV3FilteringAllowlistDelete removes one imported allowlist source.
func (a *API) handleV3FilteringAllowlistDelete(w http.ResponseWriter, r *http.Request) {
	if a.v3Backend == nil {
		v3BackendUnavailable(w, r)
		return
	}
	if r.Method != http.MethodPost {
		writeProblemAt(w, r, http.StatusMethodNotAllowed, "method_not_allowed", "POST only")
		return
	}
	resp, err := a.v3Backend.DeleteFilteringAllowlist(r)
	if err != nil {
		writeProblemAt(w, r, backendProblemStatus(err), "invalid_request", err.Error())
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(resp)
}

// handleV3FilteringAllowlistToggle enables or disables one allowlist source.
func (a *API) handleV3FilteringAllowlistToggle(w http.ResponseWriter, r *http.Request) {
	if a.v3Backend == nil {
		v3BackendUnavailable(w, r)
		return
	}
	if r.Method != http.MethodPost {
		writeProblemAt(w, r, http.StatusMethodNotAllowed, "method_not_allowed", "POST only")
		return
	}
	resp, err := a.v3Backend.ToggleFilteringAllowlist(r)
	if err != nil {
		writeProblemAt(w, r, backendProblemStatus(err), "invalid_request", err.Error())
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(resp)
}
