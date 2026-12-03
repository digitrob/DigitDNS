package database

import (
	"fmt"
	"sort"
	"strings"

	bolt "go.etcd.io/bbolt"
)

// FilterProfile is one named adblock policy: a selection of installed lists
// plus a profile-local allowlist. The Default and No-filtering profiles are
// synthesized by the service and are not stored here.
type FilterProfile struct {
	ID          string   `json:"id"`
	Name        string   `json:"name"`
	Description string   `json:"description,omitempty"`
	Enabled     bool     `json:"enabled"`
	ListIDs     []string `json:"list_ids"`
	Allowlist   []string `json:"allowlist"`
	// AllowOnly turns the allowlist into the whole policy: a name is allowed
	// only when it matches this list (or the global allowlist), and every other
	// name is blocked regardless of the selected blocklists.
	AllowOnly bool `json:"allow_only"`
}

// Normalize trims and de-duplicates profile text. List IDs are left in the
// order supplied; the caller validates them against the installed lists.
func (p FilterProfile) Normalize() FilterProfile {
	p.ID = strings.TrimSpace(p.ID)
	p.Name = strings.TrimSpace(p.Name)
	p.Description = strings.TrimSpace(p.Description)
	seenLists := map[string]bool{}
	lists := make([]string, 0, len(p.ListIDs))
	for _, id := range p.ListIDs {
		id = strings.TrimSpace(id)
		if id == "" || seenLists[id] {
			continue
		}
		seenLists[id] = true
		lists = append(lists, id)
	}
	p.ListIDs = lists
	seenDomains := map[string]bool{}
	allow := make([]string, 0, len(p.Allowlist))
	for _, raw := range p.Allowlist {
		d := strings.TrimSuffix(strings.ToLower(strings.TrimSpace(raw)), ".")
		if d == "" || seenDomains[d] {
			continue
		}
		seenDomains[d] = true
		allow = append(allow, d)
	}
	p.Allowlist = allow
	return p
}

func (db *DB) ListFilterProfiles() ([]FilterProfile, error) {
	out := []FilterProfile{}
	err := db.bolt.View(func(tx *bolt.Tx) error {
		b := tx.Bucket(bucketFilterProfiles)
		if b == nil {
			return nil
		}
		return b.ForEach(func(_, v []byte) error {
			var p FilterProfile
			if err := db.decodeSetting(v, &p); err == nil {
				out = append(out, p.Normalize())
			}
			return nil
		})
	})
	if err != nil {
		return nil, err
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Name != out[j].Name {
			return strings.ToLower(out[i].Name) < strings.ToLower(out[j].Name)
		}
		return out[i].ID < out[j].ID
	})
	return out, nil
}

func (db *DB) GetFilterProfile(id string) (*FilterProfile, error) {
	var out FilterProfile
	found := false
	err := db.bolt.View(func(tx *bolt.Tx) error {
		b := tx.Bucket(bucketFilterProfiles)
		if b == nil {
			return nil
		}
		raw := b.Get([]byte(id))
		if raw == nil {
			return nil
		}
		found = true
		return db.decodeSetting(raw, &out)
	})
	if err != nil || !found {
		return nil, err
	}
	out = out.Normalize()
	return &out, nil
}

func (db *DB) SaveFilterProfile(p FilterProfile) error {
	if strings.TrimSpace(p.ID) == "" {
		return fmt.Errorf("filter profile id is required")
	}
	data, err := db.encodeSetting(p.Normalize())
	if err != nil {
		return err
	}
	return db.bolt.Update(func(tx *bolt.Tx) error {
		b := tx.Bucket(bucketFilterProfiles)
		if b == nil {
			return fmt.Errorf("filter profiles bucket is missing")
		}
		return b.Put([]byte(p.ID), data)
	})
}

func (db *DB) DeleteFilterProfile(id string) error {
	return db.bolt.Update(func(tx *bolt.Tx) error {
		b := tx.Bucket(bucketFilterProfiles)
		if b == nil {
			return nil
		}
		return b.Delete([]byte(id))
	})
}
