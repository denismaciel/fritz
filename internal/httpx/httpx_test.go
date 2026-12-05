package httpx

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestCheckRedirectStripsCredentialsCrossOrigin(t *testing.T) {
	var seenAuth, seenAPIKey, seenCookie string
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenAuth = r.Header.Get("Authorization")
		seenAPIKey = r.Header.Get("X-Goog-Api-Key")
		seenCookie = r.Header.Get("Cookie")
		w.WriteHeader(http.StatusOK)
	}))
	defer target.Close()

	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL+"/landed", http.StatusFound)
	}))
	defer origin.Close()

	req, err := http.NewRequest(http.MethodGet, origin.URL+"/start", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer top-secret")
	req.Header.Set("X-Goog-Api-Key", "AIza-secret")
	req.Header.Set("Cookie", "sid=123")

	client := NewClient(5 * time.Second)
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	resp.Body.Close()

	if seenAuth != "" || seenAPIKey != "" || seenCookie != "" {
		t.Fatalf("expected credentials scrubbed on cross-origin redirect, got auth=%q apiKey=%q cookie=%q", seenAuth, seenAPIKey, seenCookie)
	}
}

func TestCheckRedirectPreservesSameOriginCredentials(t *testing.T) {
	var seenKey string
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/start" {
			http.Redirect(w, r, srv.URL+"/final", http.StatusFound)
			return
		}
		seenKey = r.Header.Get("X-Goog-Api-Key")
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	req, err := http.NewRequest(http.MethodGet, srv.URL+"/start", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("X-Goog-Api-Key", "same-origin-key")

	resp, err := NewClient(5 * time.Second).Do(req)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	resp.Body.Close()

	if seenKey != "same-origin-key" {
		t.Fatalf("expected same-origin header preserved, got %q", seenKey)
	}
}

func TestReadAllLimited(t *testing.T) {
	got, err := ReadAllLimited(bytes.NewBufferString("hello"), 5)
	if err != nil || string(got) != "hello" {
		t.Fatalf("expected hello, got %q err=%v", got, err)
	}

	_, err = ReadAllLimited(bytes.NewBufferString("hello!"), 5)
	if !errors.Is(err, ErrBodyTooLarge) {
		t.Fatalf("expected ErrBodyTooLarge, got %v", err)
	}
}

func TestReadErrorSnippet(t *testing.T) {
	got := ReadErrorSnippet(strings.NewReader("  "+strings.Repeat("x", 100)+"  "), 10)
	if len(got) > 10 {
		t.Fatalf("expected bounded snippet <= 10 bytes, got %d", len(got))
	}
}

func TestParseRetryAfterAndDelay(t *testing.T) {
	now := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
	d, ok := ParseRetryAfter("3", now)
	if !ok || d != 3*time.Second {
		t.Fatalf("expected 3s, got %v ok=%v", d, ok)
	}
	d, ok = ParseRetryAfter(now.Add(5*time.Second).Format(http.TimeFormat), now)
	if !ok || d != 5*time.Second {
		t.Fatalf("expected 5s HTTP-date, got %v ok=%v", d, ok)
	}
	delay := RetryDelay(2, 100*time.Millisecond, 5*time.Second, "")
	if delay < 200*time.Millisecond || delay > 400*time.Millisecond {
		t.Fatalf("expected jittered delay in [200ms, 400ms], got %v", delay)
	}
}

func TestSleepContextCancel(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := SleepContext(ctx, 5*time.Second); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
}
