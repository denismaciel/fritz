package auth

import (
	"context"
	"errors"
	"os"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"fritz/internal/authstore"
	"fritz/internal/config"
	"fritz/internal/openaicodex"
	"fritz/internal/provider"
)

func TestResolverResolveGemini(t *testing.T) {
	cfg := config.Resolve(config.Sources{
		Defaults: config.DefaultSource(),
		Env:      config.Source{GeminiAPIKey: "key-123"},
	})
	auth, err := NewResolver(authstore.NewMemoryStore()).Resolve(context.Background(), cfg)
	if err != nil {
		t.Fatalf("Resolve() error = %v", err)
	}
	if auth.APIKey != "key-123" {
		t.Fatalf("APIKey = %q", auth.APIKey)
	}
}

func TestResolverResolveOpenAICodexMissing(t *testing.T) {
	cfg := config.Resolve(config.Sources{
		Defaults: config.DefaultSource(),
		Flags:    config.Source{Provider: "openai-codex"},
	})
	_, err := NewResolver(authstore.NewMemoryStore()).Resolve(context.Background(), cfg)
	if err == nil {
		t.Fatal("expected missing auth")
	}
}

func TestResolverResolveOpenAICodexPresent(t *testing.T) {
	store := authstore.NewMemoryStore()
	if err := store.PutOAuth(provider.OpenAICodex, authstore.OAuthCredential{
		AccessToken:  "access",
		RefreshToken: "refresh",
		AccountID:    "acct_123",
		ExpiresAt:    time.Date(2026, 4, 6, 12, 0, 0, 0, time.UTC),
	}); err != nil {
		t.Fatalf("PutOAuth() error = %v", err)
	}
	resolver := NewResolver(store)
	resolver.Now = func() time.Time { return time.Date(2026, 4, 6, 11, 0, 0, 0, time.UTC) }
	cfg := config.Resolve(config.Sources{
		Defaults: config.DefaultSource(),
		Flags: config.Source{
			Provider:              "openai-codex",
			OpenAICodexOriginator: "fritz-test",
		},
	})
	auth, err := resolver.Resolve(context.Background(), cfg)
	if err != nil {
		t.Fatalf("Resolve() error = %v", err)
	}
	if auth.BearerToken != "access" || auth.AccountID != "acct_123" {
		t.Fatalf("auth = %#v", auth)
	}
	if auth.Headers["originator"] != "fritz-test" {
		t.Fatalf("Headers = %#v", auth.Headers)
	}
}

func TestResolverRefreshesExpiringOpenAICodex(t *testing.T) {
	store := authstore.NewMemoryStore()
	if err := store.PutOAuth(provider.OpenAICodex, authstore.OAuthCredential{
		AccessToken:  "access-old",
		RefreshToken: "refresh-old",
		AccountID:    "acct_123",
		ExpiresAt:    time.Date(2026, 4, 6, 12, 0, 30, 0, time.UTC),
	}); err != nil {
		t.Fatalf("PutOAuth() error = %v", err)
	}
	resolver := NewResolver(store)
	resolver.Now = func() time.Time { return time.Date(2026, 4, 6, 12, 0, 0, 0, time.UTC) }
	resolver.RefreshCodexFn = func(_ context.Context, _ openaicodex.OAuthConfig, refreshToken string, accountID string) (authstore.OAuthCredential, error) {
		if refreshToken != "refresh-old" || accountID != "acct_123" {
			t.Fatalf("refresh args = %q %q", refreshToken, accountID)
		}
		return authstore.OAuthCredential{
			AccessToken:  "access-new",
			RefreshToken: "refresh-new",
			AccountID:    "acct_123",
			ExpiresAt:    time.Date(2026, 4, 6, 13, 0, 0, 0, time.UTC),
		}, nil
	}
	cfg := config.Resolve(config.Sources{
		Defaults: config.DefaultSource(),
		Flags:    config.Source{Provider: "openai-codex"},
	})
	auth, err := resolver.Resolve(context.Background(), cfg)
	if err != nil {
		t.Fatalf("Resolve() error = %v", err)
	}
	if auth.BearerToken != "access-new" {
		t.Fatalf("BearerToken = %q", auth.BearerToken)
	}
	stored, ok, err := store.Get(provider.OpenAICodex)
	if err != nil || !ok || stored.OAuth == nil || stored.OAuth.AccessToken != "access-new" {
		t.Fatalf("stored = %#v ok=%t err=%v", stored, ok, err)
	}
}

func TestResolverRefreshError(t *testing.T) {
	store := authstore.NewMemoryStore()
	_ = store.PutOAuth(provider.OpenAICodex, authstore.OAuthCredential{
		AccessToken:  "access-old",
		RefreshToken: "refresh-old",
		AccountID:    "acct_123",
		ExpiresAt:    time.Date(2026, 4, 6, 12, 0, 30, 0, time.UTC),
	})
	resolver := NewResolver(store)
	resolver.Now = func() time.Time { return time.Date(2026, 4, 6, 12, 0, 0, 0, time.UTC) }
	resolver.RefreshCodexFn = func(context.Context, openaicodex.OAuthConfig, string, string) (authstore.OAuthCredential, error) {
		return authstore.OAuthCredential{}, errors.New("boom")
	}
	cfg := config.Resolve(config.Sources{
		Defaults: config.DefaultSource(),
		Flags:    config.Source{Provider: "openai-codex"},
	})
	if _, err := resolver.Resolve(context.Background(), cfg); err == nil {
		t.Fatal("expected refresh error")
	}
}

func TestResolverDoesNotRewriteAuthJSONWhenTokenValid(t *testing.T) {
	dir := t.TempDir()
	store := authstore.NewFileStore(dir)
	if err := store.PutOAuth(provider.OpenAICodex, authstore.OAuthCredential{
		AccessToken:  "access-valid",
		RefreshToken: "refresh-valid",
		AccountID:    "acct_123",
		ExpiresAt:    time.Date(2026, 4, 6, 13, 0, 0, 0, time.UTC),
	}); err != nil {
		t.Fatalf("PutOAuth() error = %v", err)
	}

	beforeInfo, err := os.Stat(store.Path())
	if err != nil {
		t.Fatalf("Stat(before) error = %v", err)
	}
	beforeStat, ok := beforeInfo.Sys().(*syscall.Stat_t)
	if !ok {
		t.Fatalf("expected *syscall.Stat_t, got %T", beforeInfo.Sys())
	}

	resolver := NewResolver(store)
	resolver.Now = func() time.Time { return time.Date(2026, 4, 6, 12, 0, 0, 0, time.UTC) }
	cfg := config.Resolve(config.Sources{
		Defaults: config.DefaultSource(),
		Flags:    config.Source{Provider: "openai-codex"},
	})

	for i := 0; i < 3; i++ {
		got, err := resolver.Resolve(context.Background(), cfg)
		if err != nil {
			t.Fatalf("Resolve(%d) error = %v", i, err)
		}
		if got.BearerToken != "access-valid" {
			t.Fatalf("BearerToken = %q", got.BearerToken)
		}
	}

	afterInfo, err := os.Stat(store.Path())
	if err != nil {
		t.Fatalf("Stat(after) error = %v", err)
	}
	afterStat, ok := afterInfo.Sys().(*syscall.Stat_t)
	if !ok {
		t.Fatalf("expected *syscall.Stat_t, got %T", afterInfo.Sys())
	}
	if beforeStat.Ino != afterStat.Ino {
		t.Fatalf("auth.json inode changed: before=%d after=%d", beforeStat.Ino, afterStat.Ino)
	}
	if !beforeInfo.ModTime().Equal(afterInfo.ModTime()) {
		t.Fatalf("auth.json mtime changed: before=%v after=%v", beforeInfo.ModTime(), afterInfo.ModTime())
	}
}

func TestResolverDoesNotHoldFileLockDuringNetworkRefresh(t *testing.T) {
	dir := t.TempDir()
	store := authstore.NewFileStore(dir)
	if err := store.PutOAuth(provider.OpenAICodex, authstore.OAuthCredential{
		AccessToken:  "access-old",
		RefreshToken: "refresh-old",
		AccountID:    "acct_123",
		ExpiresAt:    time.Date(2026, 4, 6, 12, 0, 30, 0, time.UTC),
	}); err != nil {
		t.Fatalf("PutOAuth() error = %v", err)
	}

	refreshStarted := make(chan struct{})
	releaseRefresh := make(chan struct{})

	resolver := NewResolver(store)
	resolver.Now = func() time.Time { return time.Date(2026, 4, 6, 12, 0, 0, 0, time.UTC) }
	resolver.RefreshCodexFn = func(ctx context.Context, _ openaicodex.OAuthConfig, _ string, _ string) (authstore.OAuthCredential, error) {
		close(refreshStarted)
		select {
		case <-releaseRefresh:
			return authstore.OAuthCredential{
				AccessToken:  "access-new",
				RefreshToken: "refresh-new",
				AccountID:    "acct_123",
				ExpiresAt:    time.Date(2026, 4, 6, 13, 0, 0, 0, time.UTC),
			}, nil
		case <-ctx.Done():
			return authstore.OAuthCredential{}, ctx.Err()
		}
	}

	cfg := config.Resolve(config.Sources{
		Defaults: config.DefaultSource(),
		Flags:    config.Source{Provider: "openai-codex"},
	})

	done := make(chan error, 1)
	go func() {
		_, err := resolver.Resolve(context.Background(), cfg)
		done <- err
	}()

	<-refreshStarted

	// While refresh is in flight over the network, FileStore operations must NOT block on flock.
	getDone := make(chan error, 1)
	go func() {
		_, ok, err := store.Get(provider.OpenAICodex)
		if err == nil && !ok {
			err = errors.New("expected credential")
		}
		getDone <- err
	}()

	select {
	case err := <-getDone:
		if err != nil {
			t.Fatalf("concurrent store.Get() error = %v", err)
		}
	case <-time.After(2 * time.Second):
		close(releaseRefresh)
		t.Fatal("store.Get() blocked while OAuth refresh was in flight (lock held across network I/O)")
	}

	close(releaseRefresh)
	if err := <-done; err != nil {
		t.Fatalf("Resolve() error = %v", err)
	}
}

func TestResolverConcurrentRefreshDoesNotClobberNewerToken(t *testing.T) {
	store := authstore.NewMemoryStore()
	if err := store.PutOAuth(provider.OpenAICodex, authstore.OAuthCredential{
		AccessToken:  "access-old",
		RefreshToken: "refresh-old",
		AccountID:    "acct_123",
		ExpiresAt:    time.Date(2026, 4, 6, 12, 0, 30, 0, time.UTC),
	}); err != nil {
		t.Fatalf("PutOAuth() error = %v", err)
	}

	type roleKey struct{}
	bothStarted := make(chan struct{})
	releaseOlder := make(chan struct{})
	var startedCount atomic.Int32

	resolver := NewResolver(store)
	resolver.Now = func() time.Time { return time.Date(2026, 4, 6, 12, 0, 0, 0, time.UTC) }
	resolver.RefreshCodexFn = func(ctx context.Context, _ openaicodex.OAuthConfig, _ string, _ string) (authstore.OAuthCredential, error) {
		if startedCount.Add(1) == 2 {
			close(bothStarted)
		}
		<-bothStarted
		if ctx.Value(roleKey{}) == "older" {
			// Wait for the "newer" goroutine to persist its token first, then return an older token.
			<-releaseOlder
			return authstore.OAuthCredential{
				AccessToken:  "access-older",
				RefreshToken: "refresh-older",
				AccountID:    "acct_123",
				ExpiresAt:    time.Date(2026, 4, 6, 13, 0, 0, 0, time.UTC),
			}, nil
		}
		return authstore.OAuthCredential{
			AccessToken:  "access-newer",
			RefreshToken: "refresh-newer",
			AccountID:    "acct_123",
			ExpiresAt:    time.Date(2026, 4, 6, 14, 0, 0, 0, time.UTC),
		}, nil
	}

	cfg := config.Resolve(config.Sources{
		Defaults: config.DefaultSource(),
		Flags:    config.Source{Provider: "openai-codex"},
	})

	var wg sync.WaitGroup
	errs := make([]error, 2)
	tokens := make([]string, 2)
	wg.Add(2)
	go func() {
		defer wg.Done()
		ctx := context.WithValue(context.Background(), roleKey{}, "older")
		res, err := resolver.Resolve(ctx, cfg)
		errs[0] = err
		tokens[0] = res.BearerToken
	}()
	go func() {
		defer wg.Done()
		defer close(releaseOlder)
		ctx := context.WithValue(context.Background(), roleKey{}, "newer")
		res, err := resolver.Resolve(ctx, cfg)
		errs[1] = err
		tokens[1] = res.BearerToken
	}()
	wg.Wait()

	for i, err := range errs {
		if err != nil {
			t.Fatalf("goroutine %d Resolve() error = %v", i, err)
		}
		if tokens[i] != "access-newer" {
			t.Fatalf("goroutine %d BearerToken = %q, want access-newer", i, tokens[i])
		}
	}

	stored, ok, err := store.Get(provider.OpenAICodex)
	if err != nil || !ok || stored.OAuth == nil {
		t.Fatalf("store.Get() = %#v ok=%t err=%v", stored, ok, err)
	}
	if stored.OAuth.AccessToken != "access-newer" {
		t.Fatalf("stored AccessToken = %q, want access-newer", stored.OAuth.AccessToken)
	}
}

func TestResolverConcurrentRefreshFailureFallsBackToFreshStoredToken(t *testing.T) {
	store := authstore.NewMemoryStore()
	if err := store.PutOAuth(provider.OpenAICodex, authstore.OAuthCredential{
		AccessToken:  "access-old",
		RefreshToken: "refresh-old",
		AccountID:    "acct_123",
		ExpiresAt:    time.Date(2026, 4, 6, 12, 0, 30, 0, time.UTC),
	}); err != nil {
		t.Fatalf("PutOAuth() error = %v", err)
	}

	resolver := NewResolver(store)
	resolver.Now = func() time.Time { return time.Date(2026, 4, 6, 12, 0, 0, 0, time.UTC) }
	resolver.RefreshCodexFn = func(_ context.Context, _ openaicodex.OAuthConfig, _ string, _ string) (authstore.OAuthCredential, error) {
		// Simulate another process rotating and persisting a fresh token while our refresh fails.
		_ = store.PutOAuth(provider.OpenAICodex, authstore.OAuthCredential{
			AccessToken:  "access-rotated",
			RefreshToken: "refresh-rotated",
			AccountID:    "acct_123",
			ExpiresAt:    time.Date(2026, 4, 6, 14, 0, 0, 0, time.UTC),
		})
		return authstore.OAuthCredential{}, errors.New("invalid_grant: refresh token rotated")
	}

	cfg := config.Resolve(config.Sources{
		Defaults: config.DefaultSource(),
		Flags:    config.Source{Provider: "openai-codex"},
	})
	got, err := resolver.Resolve(context.Background(), cfg)
	if err != nil {
		t.Fatalf("Resolve() error = %v", err)
	}
	if got.BearerToken != "access-rotated" {
		t.Fatalf("BearerToken = %q, want access-rotated", got.BearerToken)
	}
}
