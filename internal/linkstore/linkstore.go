package linkstore

import (
	"crypto/rand"
	"encoding/base32"
	"strings"
	"sync"
	"time"
)

// Store keeps short-lived tokens that stand in for torrent magnets and tracker
// download links. Search results carry a token instead of the full URI; the
// download tool resolves the token back when adding — private keys and long
// magnet URIs never enter the model's context.
type Store struct {
	mu      sync.Mutex
	entries map[string]entry
	ttl     time.Duration
	max     int // 0 = unlimited
}

type entry struct {
	value   string
	name    string
	expires time.Time
}

func New(ttl time.Duration, max int) *Store {
	return &Store{entries: make(map[string]entry), ttl: ttl, max: max}
}

// Stage stores value under a fresh token like "t:8xqa1b3f9k2m" and returns it.
func (s *Store) Stage(value, name string) string {
	b := make([]byte, 7)
	_, _ = rand.Read(b)
	token := "t:" + strings.ToLower(base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(b))
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.max > 0 && len(s.entries) >= s.max {
		s.trimLocked()
	}
	s.entries[token] = entry{value: value, name: name, expires: time.Now().Add(s.ttl)}
	return token
}

// Resolve returns the URI stored under a token. Unknown and expired tokens
// both yield ok=false.
func (s *Store) Resolve(token string) (value, name string, ok bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	e, exists := s.entries[token]
	if !exists || time.Now().After(e.expires) {
		if exists {
			delete(s.entries, token)
		}
		return "", "", false
	}
	return e.value, e.name, true
}

// trimLocked drops expired entries first, then the soonest-to-expire ones.
func (s *Store) trimLocked() {
	now := time.Now()
	for k, e := range s.entries {
		if now.After(e.expires) {
			delete(s.entries, k)
		}
	}
	for s.max > 0 && len(s.entries) >= s.max {
		var oldestKey string
		var oldest time.Time
		for k, e := range s.entries {
			if oldestKey == "" || e.expires.Before(oldest) {
				oldestKey, oldest = k, e.expires
			}
		}
		delete(s.entries, oldestKey)
	}
}
