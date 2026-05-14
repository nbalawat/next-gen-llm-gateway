package server

import (
	"crypto/rand"
	"encoding/hex"
	"sync"
	"time"
)

// Session is a single MCP client connection's state.
type Session struct {
	ID            string
	CreatedAt     time.Time
	ClientInfo    string
	ProtocolVersion string
	// LastSeen is updated on every request.
	LastSeen time.Time
}

// SessionStore is a Redis-replaceable interface. The in-memory
// implementation is suitable for v1 single-process deployment; the
// Redis-backed version (task 46) plugs into the same interface so the
// gateway can scale horizontally.
type SessionStore interface {
	Create(s Session) error
	Get(id string) (Session, bool)
	Touch(id string) bool
	Delete(id string) error
	Count() int
}

// MemorySessionStore is the in-memory implementation.
type MemorySessionStore struct {
	mu       sync.RWMutex
	sessions map[string]Session
}

func NewMemorySessionStore() *MemorySessionStore {
	return &MemorySessionStore{sessions: map[string]Session{}}
}

func (m *MemorySessionStore) Create(s Session) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.sessions[s.ID] = s
	return nil
}

func (m *MemorySessionStore) Get(id string) (Session, bool) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	s, ok := m.sessions[id]
	return s, ok
}

func (m *MemorySessionStore) Touch(id string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	s, ok := m.sessions[id]
	if !ok {
		return false
	}
	s.LastSeen = time.Now()
	m.sessions[id] = s
	return true
}

func (m *MemorySessionStore) Delete(id string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.sessions, id)
	return nil
}

func (m *MemorySessionStore) Count() int {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return len(m.sessions)
}

// NewSessionID returns a cryptographically random 32-hex-char id.
func NewSessionID() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}
