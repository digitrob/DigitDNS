package service

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"log"
	"strings"
	"sync"
	"time"

	"digitdns/internal/database"
)

// SessionTokenPrefix is the marker every dashboard session token carries. It is
// exported so a caller that must distinguish a session from the master REST key —
// the logout route, which has a session to revoke only in the first case — reads
// the same constant the minting and validation paths use instead of re-spelling
// it.
const SessionTokenPrefix = "digitdns_session_"

const sessionPrefix = SessionTokenPrefix

// sessionTokenBytes is the entropy behind a token. 32 bytes is far past the point
// where guessing is a threat; the cost of the extra bytes is a longer header.
const sessionTokenBytes = 32

// DefaultSessionIdleTimeout is how long a session may sit unused before it is
// revoked. The absolute lifetime alone is not enough: a dashboard left open on an
// unattended machine, or a token copied out of localStorage, stays usable for the
// whole window otherwise. Two hours is long enough that an operator working
// through a settings change is never logged out mid-task.
const DefaultSessionIdleTimeout = 2 * time.Hour

// A "keep me signed in" session gets a longer absolute and idle window. The
// ordinary dashboard default is 24 h idle / 7 days absolute; the remembered one
// survives a long weekend and is the replacement for the old form that stored the
// administrator password in localStorage.
const (
	// RememberedSessionTTL is the absolute lifetime of a "keep me signed in"
	// session. Exported so the document-gate cookie can use the same window.
	RememberedSessionTTL  = 30 * 24 * time.Hour
	rememberedIdleTimeout = 7 * 24 * time.Hour
)

// sessionTouchInterval is how stale lastSeen may get before Validate writes it
// back. Without it every authenticated request would take the write lock; with
// it, a busy dashboard takes it at most once a minute per session. It is capped
// at a quarter of the idle window, so a short idle timeout still gets refreshed
// often enough to actually behave as an idle timeout rather than an absolute one.
const sessionTouchInterval = time.Minute

type session struct {
	// expires is the hard ceiling, set once at creation and never extended, so a
	// stolen token cannot be kept alive indefinitely by using it.
	expires time.Time
	// lastSeen slides forward as the session is used and drives the idle timeout.
	lastSeen time.Time
	// remembered marks a "keep me signed in" session, which uses the longer idle
	// and absolute windows.
	remembered bool
}

// SessionManager holds server-side dashboard login sessions. The map is keyed by
// the SHA-256 hash of the token, not the token itself, because the same hashes are
// what the optional database store persists. Validate hashes the presented token
// and looks the hash up.
type SessionManager struct {
	mu       sync.RWMutex
	sessions map[string]session
	ttl      time.Duration
	idleTTL  time.Duration
	// touchAfter is the resolved lastSeen write-back interval, derived from idleTTL.
	touchAfter time.Duration
	// store persists hashes so a restart or deploy does not sign every dashboard
	// out. Nil keeps the historical memory-only behaviour for tests.
	store    *database.DB
	stop     chan struct{}
	stopOnce sync.Once
}

func NewSessionManager(ttl time.Duration) *SessionManager {
	return NewSessionManagerWithIdle(ttl, DefaultSessionIdleTimeout)
}

// NewSessionManagerWithIdle builds a manager with an explicit idle timeout. An
// idle timeout longer than the absolute lifetime is clamped, since it could never
// fire.
func NewSessionManagerWithIdle(ttl, idleTTL time.Duration) *SessionManager {
	return newSessionManager(ttl, idleTTL, nil)
}

// NewSessionManagerWithStore is NewSessionManagerWithIdle plus durable session
// storage. The store holds only SHA-256 hashes, so a copied database cannot be
// replayed as a live dashboard session.
func NewSessionManagerWithStore(ttl, idleTTL time.Duration, store *database.DB) *SessionManager {
	return newSessionManager(ttl, idleTTL, store)
}

func newSessionManager(ttl, idleTTL time.Duration, store *database.DB) *SessionManager {
	if ttl <= 0 {
		ttl = 24 * time.Hour
	}
	if idleTTL <= 0 {
		idleTTL = DefaultSessionIdleTimeout
	}
	if idleTTL > ttl {
		idleTTL = ttl
	}
	touchAfter := sessionTouchInterval
	if quarter := idleTTL / 4; quarter < touchAfter {
		touchAfter = quarter
	}
	if touchAfter <= 0 {
		touchAfter = time.Millisecond
	}
	s := &SessionManager{
		sessions:   make(map[string]session),
		ttl:        ttl,
		idleTTL:    idleTTL,
		touchAfter: touchAfter,
		store:      store,
		stop:       make(chan struct{}),
	}
	s.loadPersisted()
	go s.cleanupLoop()
	return s
}

func hashToken(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

// loadPersisted restores unexpired sessions from the store. Expired records are
// removed from the store rather than merely ignored.
func (s *SessionManager) loadPersisted() {
	if s.store == nil {
		return
	}
	recs, err := s.store.LoadSessions()
	if err != nil {
		log.Printf("[Sessions] could not load persisted sessions: %v", err)
		return
	}
	now := time.Now()
	var stale []string
	s.mu.Lock()
	for hash, rec := range recs {
		idleTTL := s.idleTTL
		if rec.Remembered && rememberedIdleTimeout > idleTTL {
			idleTTL = rememberedIdleTimeout
		}
		if now.After(rec.Expires) || now.Sub(rec.LastSeen) > idleTTL {
			stale = append(stale, hash)
			continue
		}
		s.sessions[hash] = session{
			expires:    rec.Expires,
			lastSeen:   rec.LastSeen,
			remembered: rec.Remembered,
		}
	}
	s.mu.Unlock()
	for _, hash := range stale {
		_ = s.store.DeleteSession(hash)
	}
}

// Create mints a new random session token prefixed with digitdns_session_.
//
// The read from crypto/rand is not error-checked because as of Go 1.24 it cannot
// fail: rand.Read always fills the buffer and panics if the operating system's
// entropy source is broken. A silent short read — a token an attacker could
// guess — is therefore not a state this function can reach.
func (s *SessionManager) Create() string {
	return s.CreateRemembered(false)
}

// CreateRemembered mints a session with the ordinary or the "keep me signed in"
// lifetime. The token is the only credential returned; the persisted record is a
// hash of it.
func (s *SessionManager) CreateRemembered(remember bool) string {
	b := make([]byte, sessionTokenBytes)
	rand.Read(b) //nolint:errcheck // cannot fail; panics instead (Go >= 1.24)
	token := sessionPrefix + hex.EncodeToString(b)
	hash := hashToken(token)

	now := time.Now()
	ttl := s.ttl
	if remember {
		ttl = RememberedSessionTTL
	}
	sess := session{expires: now.Add(ttl), lastSeen: now, remembered: remember}

	s.mu.Lock()
	s.sessions[hash] = sess
	s.mu.Unlock()
	s.persist(hash, sess)
	return token
}

// Validate reports whether the token is a live session, and marks it as used.
// A token that is past its absolute lifetime or has been idle too long is revoked
// rather than merely rejected, so a replay cannot keep probing it.
func (s *SessionManager) Validate(token string) bool {
	if !strings.HasPrefix(token, sessionPrefix) {
		return false
	}
	hash := hashToken(token)
	s.mu.RLock()
	sess, ok := s.sessions[hash]
	idleTTL := s.idleTTL
	touchAfter := s.touchAfter
	s.mu.RUnlock()
	if !ok {
		return false
	}
	if sess.remembered && rememberedIdleTimeout > idleTTL {
		idleTTL = rememberedIdleTimeout
	}

	now := time.Now()
	if now.After(sess.expires) || now.Sub(sess.lastSeen) > idleTTL {
		s.Delete(token)
		return false
	}

	if now.Sub(sess.lastSeen) >= touchAfter {
		s.mu.Lock()
		// Re-read: the session may have been revoked while the lock was released.
		if cur, still := s.sessions[hash]; still {
			cur.lastSeen = now
			s.sessions[hash] = cur
			sess = cur
		}
		s.mu.Unlock()
		s.persist(hash, sess)
	}
	return true
}

// DeleteAll revokes all active sessions (e.g. after admin password change).
func (s *SessionManager) DeleteAll() {
	s.mu.Lock()
	s.sessions = make(map[string]session)
	s.mu.Unlock()
	if s.store != nil {
		if err := s.store.ClearSessions(); err != nil {
			log.Printf("[Sessions] could not clear persisted sessions: %v", err)
		}
	}
}

// Delete revokes a single session token (logout / expiry).
func (s *SessionManager) Delete(token string) {
	hash := hashToken(token)
	s.mu.Lock()
	delete(s.sessions, hash)
	s.mu.Unlock()
	if s.store != nil {
		_ = s.store.DeleteSession(hash)
	}
}

// Count returns the number of stored sessions, expired ones included until the
// next sweep. Used by diagnostics and tests.
func (s *SessionManager) Count() int {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return len(s.sessions)
}

// SetIdleTimeout adjusts the idle window at runtime (Phase D): the dashboard's
// settings card can tighten or relax it without a restart. The floor of one
// minute keeps a zero/negative save from turning the panel into an immediate
// log-out loop; the ceiling stays clamped to the absolute lifetime as in the
// constructor. The touch interval rides along, so a shorter window still gets
// refreshed often enough to behave as an idle timeout. Remembered sessions keep
// their longer window.
func (s *SessionManager) SetIdleTimeout(idleTTL time.Duration) {
	if idleTTL < time.Minute {
		idleTTL = time.Minute
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if idleTTL > s.ttl {
		idleTTL = s.ttl
	}
	s.idleTTL = idleTTL
	touchAfter := sessionTouchInterval
	if quarter := idleTTL / 4; quarter < touchAfter {
		touchAfter = quarter
	}
	if touchAfter <= 0 {
		touchAfter = time.Millisecond
	}
	s.touchAfter = touchAfter
}

// IdleTimeout reports the window in force, for the settings card to display.
func (s *SessionManager) IdleTimeout() time.Duration {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.idleTTL
}

// Close stops the background sweep. Safe to call more than once.
func (s *SessionManager) Close() {
	s.stopOnce.Do(func() { close(s.stop) })
}

func (s *SessionManager) persist(hash string, sess session) {
	if s.store == nil {
		return
	}
	if err := s.store.SaveSession(hash, database.SessionRecord{
		Expires:    sess.expires,
		LastSeen:   sess.lastSeen,
		Remembered: sess.remembered,
	}); err != nil {
		log.Printf("[Sessions] could not persist session: %v", err)
	}
}

func (s *SessionManager) cleanupLoop() {
	ticker := time.NewTicker(10 * time.Minute)
	defer ticker.Stop()
	for {
		select {
		case <-s.stop:
			return
		case now := <-ticker.C:
			var expired []string
			s.mu.Lock()
			for hash, sess := range s.sessions {
				idleTTL := s.idleTTL
				if sess.remembered && rememberedIdleTimeout > idleTTL {
					idleTTL = rememberedIdleTimeout
				}
				if now.After(sess.expires) || now.Sub(sess.lastSeen) > idleTTL {
					delete(s.sessions, hash)
					expired = append(expired, hash)
				}
			}
			s.mu.Unlock()
			if s.store != nil {
				for _, hash := range expired {
					_ = s.store.DeleteSession(hash)
				}
			}
		}
	}
}
