package redact

import (
	"sync"
	"testing"
)

func TestScrubberLongestFirstAndShortIgnored(t *testing.T) {
	s := New("abc", "super-secret", "super-secret-extended")
	got := s.ScrubString("abc and super-secret-extended and super-secret")
	want := "abc and [REDACTED] and [REDACTED]"
	if got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
}

func TestScrubToolArgsMasksSecretSetAndRegistersValue(t *testing.T) {
	s := New()
	orig := map[string]any{
		"name":  "GH_TOKEN",
		"value": "ghp_canary_secret_98765",
	}
	scrubbed := s.ScrubToolArgs("secret_set", orig)
	if scrubbed["value"] != Placeholder {
		t.Fatalf("expected value redacted, got %#v", scrubbed["value"])
	}
	if orig["value"] != "ghp_canary_secret_98765" {
		t.Fatalf("expected original map untouched")
	}
	// Value should now also be registered for subsequent string scrubbing.
	if got := s.ScrubString("leaked: ghp_canary_secret_98765"); got != "leaked: [REDACTED]" {
		t.Fatalf("expected registered value scrubbed, got %q", got)
	}
}

func TestScrubberConcurrentAccess(t *testing.T) {
	s := New("initial-secret-1234")
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			for j := 0; j < 100; j++ {
				s.Add("concurrent-secret-value")
				_ = s.ScrubString("hello concurrent-secret-value and initial-secret-1234")
			}
		}(i)
	}
	wg.Wait()
}
