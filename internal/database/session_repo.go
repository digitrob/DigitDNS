package database

import (
	"encoding/json"
	"time"

	bolt "go.etcd.io/bbolt"
)

// SessionRecord is one persisted dashboard session. It is keyed by the SHA-256
// hash of the bearer token: the hash is enough to validate a presented token,
// and a stolen database cannot be replayed as a live session.
type SessionRecord struct {
	Expires    time.Time `json:"expires"`
	LastSeen   time.Time `json:"last_seen"`
	Remembered bool      `json:"remembered,omitempty"`
}

// SaveSession writes or replaces one session record.
func (db *DB) SaveSession(hash string, rec SessionRecord) error {
	if hash == "" {
		return nil
	}
	data, err := json.Marshal(rec)
	if err != nil {
		return err
	}
	return db.bolt.Update(func(tx *bolt.Tx) error {
		b, err := tx.CreateBucketIfNotExists(bucketSessions)
		if err != nil {
			return err
		}
		return b.Put([]byte(hash), data)
	})
}

// DeleteSession removes one persisted session.
func (db *DB) DeleteSession(hash string) error {
	if hash == "" {
		return nil
	}
	return db.bolt.Update(func(tx *bolt.Tx) error {
		b := tx.Bucket(bucketSessions)
		if b == nil {
			return nil
		}
		return b.Delete([]byte(hash))
	})
}

// LoadSessions returns every persisted session keyed by token hash.
func (db *DB) LoadSessions() (map[string]SessionRecord, error) {
	out := make(map[string]SessionRecord)
	err := db.bolt.View(func(tx *bolt.Tx) error {
		b := tx.Bucket(bucketSessions)
		if b == nil {
			return nil
		}
		return b.ForEach(func(k, v []byte) error {
			var rec SessionRecord
			if err := json.Unmarshal(v, &rec); err != nil {
				// A corrupt record must not keep the daemon from starting.
				return nil
			}
			out[string(k)] = rec
			return nil
		})
	})
	return out, err
}

// ClearSessions removes every persisted session; used after a credential change
// or a full sign-out.
func (db *DB) ClearSessions() error {
	return db.bolt.Update(func(tx *bolt.Tx) error {
		if tx.Bucket(bucketSessions) == nil {
			return nil
		}
		return tx.DeleteBucket(bucketSessions)
	})
}
