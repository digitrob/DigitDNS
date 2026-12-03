package service

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"time"

	"digitdns/internal/blocklist"
	"digitdns/internal/database"
	"digitdns/internal/filterpresets"
)

const (
	// FilterProfileDefaultID is the built-in policy: every enabled blocklist,
	// the global allowlist and the global custom rules. Existing clients with no
	// explicit profile resolve here.
	FilterProfileDefaultID = "default"
	// FilterProfileNoneID is the built-in no-adblock policy.
	FilterProfileNoneID = "none"

	maxFilterProfileName        = 80
	maxFilterProfileDescription = 500
	maxFilterProfileAllowlist   = 10000
)

// FilterProfiles returns the stored custom profiles. The two built-ins are
// synthesized by the web/API layer because they have no editable record.
func (s *FilterService) FilterProfiles() ([]database.FilterProfile, error) {
	return s.db.ListFilterProfiles()
}

// FilterProfileExists reports whether id names the Default profile, the
// no-filtering profile, or a stored custom profile.
func (s *FilterService) FilterProfileExists(id string) bool {
	switch strings.TrimSpace(id) {
	case "", FilterProfileDefaultID, FilterProfileNoneID:
		return true
	}
	p, err := s.db.GetFilterProfile(strings.TrimSpace(id))
	return err == nil && p != nil
}

// SaveFilterProfile validates and stores one custom profile, then rebuilds the
// matcher so assignments take effect on the next query.
func (s *FilterService) SaveFilterProfile(p database.FilterProfile) (database.FilterProfile, error) {
	p = p.Normalize()
	if p.ID == "" {
		p.ID = newFilterProfileID()
	}
	if p.ID == FilterProfileDefaultID || p.ID == FilterProfileNoneID {
		return database.FilterProfile{}, fmt.Errorf("%q is a reserved profile", p.ID)
	}
	if p.Name == "" {
		return database.FilterProfile{}, fmt.Errorf("profile name is required")
	}
	if len(p.Name) > maxFilterProfileName {
		return database.FilterProfile{}, fmt.Errorf("profile name must be %d characters or fewer", maxFilterProfileName)
	}
	if len(p.Description) > maxFilterProfileDescription {
		return database.FilterProfile{}, fmt.Errorf("profile description must be %d characters or fewer", maxFilterProfileDescription)
	}
	if len(p.Allowlist) > maxFilterProfileAllowlist {
		return database.FilterProfile{}, fmt.Errorf("profile allowlist cannot contain more than %d entries", maxFilterProfileAllowlist)
	}
	installed, err := s.db.ListFilterLists()
	if err != nil {
		return database.FilterProfile{}, err
	}
	known := make(map[string]bool, len(installed))
	for _, list := range installed {
		known[list.ID] = true
	}
	for _, id := range p.ListIDs {
		if !known[id] {
			return database.FilterProfile{}, fmt.Errorf("blocklist %q is not installed", id)
		}
	}
	if err := s.db.SaveFilterProfile(p); err != nil {
		return database.FilterProfile{}, err
	}
	s.async(s.rebuild)
	return p, nil
}

// DeleteFilterProfile removes a custom profile. Accounts and devices still
// pointing at it resolve through the Default fallback; the UI reports the
// assignment count before deletion so the operator can move them first.
func (s *FilterService) DeleteFilterProfile(id string) error {
	id = strings.TrimSpace(id)
	if id == "" || id == FilterProfileDefaultID || id == FilterProfileNoneID {
		return fmt.Errorf("built-in profiles cannot be deleted")
	}
	if sources, err := s.db.ListAllowlistSources(id); err == nil {
		for _, source := range sources {
			_ = s.db.DeleteAllowlistSource(source.ID)
		}
	}
	if err := s.db.DeleteFilterProfile(id); err != nil {
		return err
	}
	s.async(s.rebuild)
	return nil
}

func newFilterProfileID() string {
	var b [6]byte
	_, _ = rand.Read(b[:])
	return "fp_" + hex.EncodeToString(b[:])
}

// SaveFilterProfileWithPresets stages preset catalogue entries for a profile.
// A missing preset is installed disabled-for-Default: it is downloaded and
// available to this profile, but it does not join the Default policy until the
// operator enables it on the Blocklists page.
func (s *FilterService) SaveFilterProfileWithPresets(p database.FilterProfile, presetIDs []string) (database.FilterProfile, []database.FilterList, error) {
	added := []database.FilterList{}
	if len(presetIDs) > 0 {
		lists, err := s.db.ListFilterLists()
		if err != nil {
			return database.FilterProfile{}, nil, err
		}
		byPreset := map[string]database.FilterList{}
		byURL := map[string]database.FilterList{}
		for _, list := range lists {
			if list.PresetID != "" {
				byPreset[list.PresetID] = list
			}
			if list.URL != "" {
				byURL[list.URL] = list
			}
		}
		seen := map[string]bool{}
		for _, listID := range p.ListIDs {
			seen[listID] = true
		}
		for _, presetID := range presetIDs {
			presetID = strings.TrimSpace(presetID)
			if presetID == "" {
				continue
			}
			preset, ok := filterpresets.ByID(presetID)
			if !ok {
				return database.FilterProfile{}, nil, fmt.Errorf("unknown blocklist preset %q", presetID)
			}
			if list, ok := byPreset[presetID]; ok {
				if !seen[list.ID] {
					p.ListIDs = append(p.ListIDs, list.ID)
					seen[list.ID] = true
				}
				continue
			}
			if list, ok := byURL[preset.URL]; ok {
				if !seen[list.ID] {
					p.ListIDs = append(p.ListIDs, list.ID)
					seen[list.ID] = true
				}
				continue
			}
			list, err := s.addListWithMeta(preset.Name, preset.URL, "", preset.Homepage, preset.License, preset.ID, false)
			if err != nil {
				if !errors.Is(err, ErrDuplicateFilterList) {
					return database.FilterProfile{}, nil, fmt.Errorf("install preset %s: %w", preset.Name, err)
				}
				// A concurrent install won the race; use its record.
				fresh, listErr := s.db.ListFilterLists()
				if listErr != nil {
					return database.FilterProfile{}, nil, listErr
				}
				for _, candidate := range fresh {
					if candidate.URL == preset.URL || candidate.PresetID == preset.ID {
						if !seen[candidate.ID] {
							p.ListIDs = append(p.ListIDs, candidate.ID)
							seen[candidate.ID] = true
						}
						break
					}
				}
				continue
			}
			p.ListIDs = append(p.ListIDs, list.ID)
			seen[list.ID] = true
			added = append(added, list)
		}
	}
	saved, err := s.SaveFilterProfile(p)
	if err != nil {
		return database.FilterProfile{}, added, err
	}
	return saved, added, nil
}

// AddListForProfile installs an uploaded or URL list as disabled-for-Default
// and attaches it to one custom filtering profile.
func (s *FilterService) AddListForProfile(profileID, name, listURL, content, homepage string) (database.FilterList, error) {
	profileID = strings.TrimSpace(profileID)
	if profileID == "" || profileID == FilterProfileDefaultID || profileID == FilterProfileNoneID {
		return database.FilterList{}, fmt.Errorf("uploading into a built-in profile is not supported")
	}
	profile, err := s.db.GetFilterProfile(profileID)
	if err != nil || profile == nil {
		return database.FilterList{}, fmt.Errorf("filter profile not found")
	}
	list, err := s.addListWithMeta(name, listURL, content, homepage, "", "", false)
	if err != nil && !errors.Is(err, ErrDuplicateFilterList) {
		return database.FilterList{}, err
	}
	profile.ListIDs = append(profile.ListIDs, list.ID)
	// Mutate the loaded record instead of rebuilding it: a new FilterProfile
	// field must not be silently dropped every time a list is attached.
	if err := s.db.SaveFilterProfile(*profile); err != nil {
		return database.FilterList{}, err
	}
	s.async(s.rebuild)
	return list, nil
}

// AddAllowlistSource parses a plain/AdGuard whitelist file and stores it as a
// separate allowlist source. Owner is empty for global, or a custom profile ID.
func (s *FilterService) AddAllowlistSource(owner, name, listURL, content string) (database.AllowlistSource, blocklist.AllowlistStats, error) {
	owner = strings.TrimSpace(owner)
	if owner != "" && owner != FilterProfileDefaultID {
		if profile, err := s.db.GetFilterProfile(owner); err != nil || profile == nil {
			return database.AllowlistSource{}, blocklist.AllowlistStats{}, fmt.Errorf("filter profile not found")
		}
	}
	domains, stats := blocklist.ParseAllowlist(content)
	if len(domains) == 0 {
		return database.AllowlistSource{}, stats, fmt.Errorf("no valid allowlist domains found")
	}
	name = strings.TrimSpace(name)
	if name == "" {
		name = "Allowlist"
	}
	if len(name) > maxFilterProfileName {
		name = name[:maxFilterProfileName]
	}
	source := database.AllowlistSource{
		ID: newAllowlistSourceID(), Owner: owner, Name: name,
		URL: strings.TrimSpace(listURL), Domains: domains, CreatedAt: time.Now(),
	}
	if err := s.db.SaveAllowlistSource(source); err != nil {
		return database.AllowlistSource{}, stats, err
	}
	s.async(s.rebuild)
	return source, stats, nil
}

// SetAllowlistSourceEnabled switches one imported allowlist on or off. A
// disabled source stays stored (and visible in the panel) but contributes no
// domains to the matcher in any mode.
func (s *FilterService) SetAllowlistSourceEnabled(id string, enabled bool) error {
	id = strings.TrimSpace(id)
	if id == "" {
		return fmt.Errorf("allowlist source id is required")
	}
	source, err := s.db.GetAllowlistSource(id)
	if err != nil {
		return err
	}
	source.Disabled = !enabled
	if err := s.db.SaveAllowlistSource(source); err != nil {
		return err
	}
	s.async(s.rebuild)
	return nil
}

func (s *FilterService) DeleteAllowlistSource(id string) error {
	id = strings.TrimSpace(id)
	if id == "" {
		return fmt.Errorf("allowlist source id is required")
	}
	if err := s.db.DeleteAllowlistSource(id); err != nil {
		return err
	}
	s.async(s.rebuild)
	return nil
}

func newAllowlistSourceID() string {
	var b [6]byte
	_, _ = rand.Read(b[:])
	return "al_" + hex.EncodeToString(b[:])
}
