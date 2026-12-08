package service

import (
	"path/filepath"
	"testing"
	"time"

	"digitdns/internal/database"
)

func openSessionTestDB(t *testing.T) *database.DB {
	t.Helper()
	db, err := database.Open(filepath.Join(t.TempDir(), "sessions.db"), nil)
	if err != nil {
		t.Fatalf("database: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

// A deploy restarts the daemon; the browser's token must still be valid, which is
// the whole point of persisting hashes rather than keeping the map in memory.
func TestSessionSurvivesManagerRestart(t *testing.T) {
	db := openSessionTestDB(t)
	first := NewSessionManagerWithStore(time.Hour, time.Hour, db)
	token := first.Create()
	first.Close()

	second := NewSessionManagerWithStore(time.Hour, time.Hour, db)
	defer second.Close()
	if !second.Validate(token) {
		t.Fatal("a persisted session did not validate after a manager restart")
	}

	second.Delete(token)
	third := NewSessionManagerWithStore(time.Hour, time.Hour, db)
	defer third.Close()
	if third.Validate(token) {
		t.Fatal("a deleted session came back after a manager restart")
	}
}

// The remembered window is longer than the ordinary one and must survive the
// reload with its flag intact.
func TestRememberedSessionSurvivesManagerRestart(t *testing.T) {
	db := openSessionTestDB(t)
	first := NewSessionManagerWithStore(7*24*time.Hour, 24*time.Hour, db)
	token := first.CreateRemembered(true)
	first.Close()

	second := NewSessionManagerWithStore(7*24*time.Hour, 24*time.Hour, db)
	defer second.Close()
	if !second.Validate(token) {
		t.Fatal("a remembered session did not validate after a restart")
	}
}

// A corrupted or expired record must be dropped on load, not keep a dead session
// usable or prevent the daemon from starting.
func TestExpiredPersistedSessionIsDropped(t *testing.T) {
	db := openSessionTestDB(t)
	hash := hashToken(sessionPrefix + "expired")
	if err := db.SaveSession(hash, database.SessionRecord{
		Expires:  time.Now().Add(-time.Minute),
		LastSeen: time.Now().Add(-time.Minute),
	}); err != nil {
		t.Fatalf("save: %v", err)
	}
	sm := NewSessionManagerWithStore(time.Hour, time.Hour, db)
	defer sm.Close()
	if sm.Count() != 0 {
		t.Fatalf("Count = %d, want the expired record dropped", sm.Count())
	}
}
