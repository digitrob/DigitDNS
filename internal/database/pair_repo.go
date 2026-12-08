package database

import (
	"encoding/json"
	"time"

	bolt "go.etcd.io/bbolt"
)

// PairTicket is one short-lived phone-pairing credential. It is keyed by the
// SHA-256 hash of the ticket shown in the QR; the ticket itself is never stored.
type PairTicket struct {
	Expires   time.Time `json:"expires"`
	Used      bool      `json:"used"`
	Origin    string    `json:"origin"`
	AdminPath string    `json:"admin_path"`
	Device    string    `json:"device,omitempty"`
	CreatedAt time.Time `json:"created_at"`
}

// SavePairTicket writes or replaces one pairing ticket.
func (db *DB) SavePairTicket(hash string, rec PairTicket) error {
	if hash == "" {
		return nil
	}
	data, err := json.Marshal(rec)
	if err != nil {
		return err
	}
	return db.bolt.Update(func(tx *bolt.Tx) error {
		b, err := tx.CreateBucketIfNotExists(bucketPairTickets)
		if err != nil {
			return err
		}
		return b.Put([]byte(hash), data)
	})
}

// ConsumePairTicket atomically marks a ticket used and returns it. ok is false
// when the ticket is missing, already used or expired — the caller must not
// distinguish those cases in a response.
func (db *DB) ConsumePairTicket(hash string) (PairTicket, bool, error) {
	var out PairTicket
	ok := false
	err := db.bolt.Update(func(tx *bolt.Tx) error {
		b := tx.Bucket(bucketPairTickets)
		if b == nil {
			return nil
		}
		raw := b.Get([]byte(hash))
		if raw == nil {
			return nil
		}
		if err := json.Unmarshal(raw, &out); err != nil {
			return nil
		}
		if out.Used || time.Now().After(out.Expires) {
			return nil
		}
		out.Used = true
		data, err := json.Marshal(out)
		if err != nil {
			return err
		}
		if err := b.Put([]byte(hash), data); err != nil {
			return err
		}
		ok = true
		return nil
	})
	return out, ok, err
}

// PrunePairTickets drops every ticket whose expiry has passed. Called when a
// new ticket is minted, so abandoned QRs cannot accumulate forever.
func (db *DB) PrunePairTickets(now time.Time) error {
	return db.bolt.Update(func(tx *bolt.Tx) error {
		b := tx.Bucket(bucketPairTickets)
		if b == nil {
			return nil
		}
		var stale [][]byte
		if err := b.ForEach(func(k, v []byte) error {
			var rec PairTicket
			if err := json.Unmarshal(v, &rec); err == nil && now.After(rec.Expires) {
				stale = append(stale, append([]byte(nil), k...))
			}
			return nil
		}); err != nil {
			return err
		}
		for _, key := range stale {
			if err := b.Delete(key); err != nil {
				return err
			}
		}
		return nil
	})
}

// GetPairTicket reads one ticket without consuming it, for the status poll.
func (db *DB) GetPairTicket(hash string) (PairTicket, bool, error) {
	var out PairTicket
	ok := false
	err := db.bolt.View(func(tx *bolt.Tx) error {
		b := tx.Bucket(bucketPairTickets)
		if b == nil {
			return nil
		}
		raw := b.Get([]byte(hash))
		if raw == nil {
			return nil
		}
		if err := json.Unmarshal(raw, &out); err != nil {
			return nil
		}
		ok = true
		return nil
	})
	return out, ok, err
}

// ClearPairTickets removes every pairing ticket; used when credentials change.
func (db *DB) ClearPairTickets() error {
	return db.bolt.Update(func(tx *bolt.Tx) error {
		if tx.Bucket(bucketPairTickets) == nil {
			return nil
		}
		return tx.DeleteBucket(bucketPairTickets)
	})
}
