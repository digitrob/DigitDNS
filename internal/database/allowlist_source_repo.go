package database

import (
	"fmt"
	"sort"
	"strings"
	"time"

	bolt "go.etcd.io/bbolt"
)

// AllowlistSource is one uploaded or URL-derived allowlist. Owner is empty for
// the global allowlist, or a filtering-profile ID for a profile-local list.
type AllowlistSource struct {
	ID        string    `json:"id"`
	Owner     string    `json:"owner,omitempty"`
	Name      string    `json:"name"`
	URL       string    `json:"url,omitempty"`
	Domains   []string  `json:"domains"`
	CreatedAt time.Time `json:"created_at"`
	// Disabled keeps the source stored and manageable while excluding it from
	// the matcher. False is the zero value so sources created before the toggle
	// existed stay enabled.
	Disabled bool `json:"disabled,omitempty"`
}

func (s AllowlistSource) Normalize() AllowlistSource {
	s.Owner = strings.TrimSpace(s.Owner)
	s.Name = strings.TrimSpace(s.Name)
	s.URL = strings.TrimSpace(s.URL)
	seen := map[string]bool{}
	out := make([]string, 0, len(s.Domains))
	for _, raw := range s.Domains {
		d := strings.TrimSuffix(strings.ToLower(strings.TrimSpace(raw)), ".")
		if d == "" || seen[d] {
			continue
		}
		seen[d] = true
		out = append(out, d)
	}
	s.Domains = out
	return s
}

func (db *DB) ListAllowlistSources(owner string) ([]AllowlistSource, error) {
	out := []AllowlistSource{}
	err := db.bolt.View(func(tx *bolt.Tx) error {
		b := tx.Bucket(bucketAllowlistSources)
		if b == nil {
			return nil
		}
		return b.ForEach(func(_, v []byte) error {
			var item AllowlistSource
			if err := db.decodeSetting(v, &item); err == nil && item.Owner == owner {
				out = append(out, item.Normalize())
			}
			return nil
		})
	})
	if err != nil {
		return nil, err
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

func (db *DB) GetAllowlistSource(id string) (AllowlistSource, error) {
	var item AllowlistSource
	err := db.bolt.View(func(tx *bolt.Tx) error {
		b := tx.Bucket(bucketAllowlistSources)
		if b == nil {
			return fmt.Errorf("allowlist source not found")
		}
		data := b.Get([]byte(id))
		if data == nil {
			return fmt.Errorf("allowlist source not found")
		}
		return db.decodeSetting(data, &item)
	})
	return item.Normalize(), err
}

func (db *DB) SaveAllowlistSource(item AllowlistSource) error {
	if strings.TrimSpace(item.ID) == "" {
		return fmt.Errorf("allowlist source id is required")
	}
	data, err := db.encodeSetting(item.Normalize())
	if err != nil {
		return err
	}
	return db.bolt.Update(func(tx *bolt.Tx) error {
		b := tx.Bucket(bucketAllowlistSources)
		if b == nil {
			return fmt.Errorf("allowlist sources bucket is missing")
		}
		return b.Put([]byte(item.ID), data)
	})
}

func (db *DB) DeleteAllowlistSource(id string) error {
	return db.bolt.Update(func(tx *bolt.Tx) error {
		b := tx.Bucket(bucketAllowlistSources)
		if b == nil {
			return nil
		}
		return b.Delete([]byte(id))
	})
}
