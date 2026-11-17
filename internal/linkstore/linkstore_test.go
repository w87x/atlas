package linkstore

import (
	"strings"
	"testing"
	"time"
)

func TestStageAndResolve(t *testing.T) {
	s := New(time.Hour, 0)
	tok := s.Stage("magnet:?xt=urn:btih:abc", "Some Torrent")
	if !strings.HasPrefix(tok, "t:") {
		t.Fatalf("token shape: %q", tok)
	}
	v, name, ok := s.Resolve(tok)
	if !ok || v != "magnet:?xt=urn:btih:abc" || name != "Some Torrent" {
		t.Fatalf("resolve: %q %q %v", v, name, ok)
	}
	if _, _, ok := s.Resolve("t:nope"); ok {
		t.Fatal("unknown token must not resolve")
	}
}

func TestResolveExpires(t *testing.T) {
	s := New(30*time.Millisecond, 0)
	tok := s.Stage("magnet:x", "n")
	time.Sleep(50 * time.Millisecond)
	if _, _, ok := s.Resolve(tok); ok {
		t.Fatal("expired token must not resolve")
	}
}

func TestCapacityTrimsOldest(t *testing.T) {
	s := New(time.Hour, 2)
	first := s.Stage("a", "a")
	time.Sleep(2 * time.Millisecond)
	second := s.Stage("b", "b")
	third := s.Stage("c", "c")
	if _, _, ok := s.Resolve(first); ok {
		t.Fatal("oldest entry should have been evicted")
	}
	if _, _, ok := s.Resolve(second); !ok {
		t.Fatal("second entry should survive the trim")
	}
	if v, _, ok := s.Resolve(third); !ok || v != "c" {
		t.Fatal("newest entry should resolve")
	}
}
